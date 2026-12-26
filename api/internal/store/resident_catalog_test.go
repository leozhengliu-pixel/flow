package store

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"flow/api/internal/idgen"
)

// Inject a writer at the end of the catalog snapshot. This works even on
// a one-connection SQLite database: the hook runs after SQL commit.
func TestResidentCatalogInstallRace(t *testing.T) {
	for _, mode := range []string{"committed", "handoff", "independent", "busy", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			f, view, ws := coldIncrementalFixture(t)
			type catalogMarker struct{}
			ctx, cancel := context.WithCancel(context.WithValue(t.Context(), catalogMarker{}, true))
			defer cancel()
			audits, locked, attempts := 0, 0, 0
			ctx = WithSQLStatementArgsObserverForTesting(ctx, func(query string, args []any) {
				if strings.Contains(query, residentBackfillAuditProbe) && slices.Contains(args, any(ws)) {
					audits++
					if mode == "handoff" && audits == 1 {
						if !view.writeMu.TryLock() {
							locked++
							return
						}
						view.writeMu.Unlock()
					}
				}
			})
			before := reflect.ValueOf(view.workspaces).Pointer()
			if mode == "busy" || mode == "cancel" {
				writerPeerChange(t, f, ws, 1)
			}
			previous := f.db.commitHooks.Swap(&commitHooks{afterCommit: func(tx *sqlTx) {
				if tx.context().Value(catalogMarker{}) != true {
					return
				}
				attempts++
				if attempts != 1 && mode != "busy" {
					return
				}
				switch mode {
				case "handoff":
					return
				case "cancel":
					cancel()
				case "independent":
					// No writeMu, and no SQL stamp change. The candidate
					// still must not supersede a different installed image.
					source, err := view.retainMetadataLogicalSource(t.Context(), ws)
					if err != nil {
						t.Fatal(err)
					}
					defer source.Release()
					next, err := cloneMetadataLogicalSnapshot(t.Context(), source)
					if err != nil {
						t.Fatal(err)
					}
					view.installLogicalCandidate(ws, next, source, nil)
				default:
					if !view.writeMu.TryLock() {
						locked++
						return
					}
					defer view.writeMu.Unlock()
					if mode == "committed" {
						writerPeerChange(t, f, ws, 2)
						if err := view.reloadResidentWorkspace(t.Context(), ws); err != nil {
							t.Fatal(err)
						}
					}
				}
			}})
			defer f.db.commitHooks.Store(previous)
			err := view.ReloadAllWorkspaces(ctx)
			f.db.commitHooks.Store(previous)
			want := 2
			switch mode {
			case "busy":
				want = 3
				if !errors.Is(err, ErrConcurrentWrite) || !errors.Is(err, ErrDatabaseWriteBusy) {
					t.Fatalf("expected a retryable refusal, got %v", err)
				}
			case "cancel":
				want = 1
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("expected cancellation, got %v", err)
				}
			default:
				if err != nil {
					t.Fatal(err)
				}
			}
			if attempts != want || audits != want || locked != 0 || view.metadataResidency.work.used != 0 {
				t.Fatalf("attempts=%d audits=%d locked=%d work=%d", attempts, audits, locked, view.metadataResidency.work.used)
			}
			if err != nil {
				if before != reflect.ValueOf(view.workspaces).Pointer() {
					t.Fatal("failed reload replaced the catalog")
				}
				if err := view.ReloadAllWorkspaces(t.Context()); err != nil {
					t.Fatal("could not recover after race", err)
				}
			}
			coldIncrementalAssertExact(t, f, view, ws, "catalog installed from SQL")
		})
	}
}

func TestResidentCatalogRecoversBehindAndDropsDeleted(t *testing.T) {
	f, view, ws := coldIncrementalFixture(t)
	ctx := t.Context()
	original, err := view.retainMetadataLogicalSource(ctx, ws)
	if err != nil {
		t.Fatal(err)
	}
	defer original.Release()
	original.behind.Store(true)
	if err := view.ReloadAllWorkspaces(ctx); err != nil {
		t.Fatal(err)
	}
	current, err := view.retainMetadataLogicalSource(ctx, ws)
	if err != nil {
		t.Fatal(err)
	}
	defer current.Release()
	if current == original || current.behind.Load() || current.Stamp() != original.Stamp() {
		t.Fatal("same revision reused a source known to be behind")
	}

	key := idgen.New("catalog-")
	_, err = f.CreateWorkspace(ContextWithActor(ctx, f.data.Viewer), "Retired catalog entry", key, "us")
	if err != nil {
		t.Fatal(err)
	}
	deleted := false
	defer func() {
		if !deleted {
			_ = f.DeleteWorkspace(context.WithoutCancel(ctx), key)
		}
	}()
	if err := view.ReloadAllWorkspaces(ctx); err != nil {
		t.Fatal(err)
	}
	old, err := view.retainMetadataLogicalSource(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	defer old.Release()
	if !view.coldPublicationKnown(key) {
		t.Fatal("missing initial known publication")
	}
	if err := f.DeleteWorkspace(ctx, key); err != nil {
		t.Fatal(err)
	}
	deleted = true
	if err := view.ReloadAllWorkspaces(ctx); err != nil {
		t.Fatal(err)
	}
	if view.coldPublicationKnown(key) || view.InstalledWorkspaceForTesting(key) {
		t.Fatal("deleted workspace still has a publication")
	}
	if err := old.Retain(); err != nil {
		t.Fatal("independently retained generation closed early", err)
	}
	old.Release()
	if view.metadataResidency.work.used != 0 {
		t.Fatal("catalog work leaked")
	}
}

func TestResidentCatalogSingleAdmission(t *testing.T) {
	f, view, ws := coldIncrementalFixture(t)
	for _, limit := range []int{194 << 20, 210 << 20} {
		restore := view.SetMetadataWorkLimitForTesting(limit)
		err := view.ReloadAllWorkspaces(t.Context())
		restore()
		if err != nil || view.MetadataWorkUsedForTesting() != 0 {
			t.Fatalf("limit=%d retained=%d err=%v", limit, view.MetadataWorkUsedForTesting(), err)
		}
		coldIncrementalAssertExact(t, f, view, ws, "single admission")
	}
}
