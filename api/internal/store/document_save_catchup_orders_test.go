package store

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// Hold the notified work until both writers have finished their install steps.
// A store without a listener leaves the installed copy as the writers left it.
func queuedSaveCatchUp(t *testing.T, view *SQLiteStore, ws string) func(context.Context) bool {
	t.Helper()
	var run func(context.Context) bool
	view.SetSaveCatchUpSink(func(workspace string) {
		if workspace != ws {
			t.Errorf("unexpected catch-up for %q", workspace)
		}
		run = func(ctx context.Context) bool { return view.TrySaveCatchUp(ctx, workspace) }
	}, nil)
	return func(ctx context.Context) bool { return run != nil && run(ctx) }
}

func TestDocumentSaveCatchUpOrders(t *testing.T) {
	for _, order := range []string{"key first", "save first", "first session", "second session"} {
		t.Run(order, withSavePeerClock(order == "save first", func(t *testing.T) {
			f, view, ws := coldIncrementalFixture(t)
			run := queuedSaveCatchUp(t, view, ws)
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			sessions := []string{scaleSessionFor(t, f.SQLiteStore, f.data.Viewer), scaleSessionFor(t, f.SQLiteStore, f.data.Viewer)}
			save := func(ctx context.Context, i int, title string) {
				t.Helper()
				ref := []string{"ci-doc-1", "ci-doc-2"}[i]
				ctx = WithMetadataOutputOwner(withMutationAggregateID(ContextWithActor(ctx, f.data.Viewer), ref), func(release func()) bool { t.Cleanup(release); return true })
				req := DocumentUpdateWriteRequest{Ref: ref, EditorSave: true, InstalledCopy: true, EditorSessionToken: sessions[i]}
				out := &residentWriteOutcome{}
				handled, err := view.writeResidentDocument(ctx, ws, "document.updated", nil, &documentUpdateImageProfile{request: req}, func(data *domain.Bootstrap) (string, error) {
					data.Documents[0].Title = title
					return ref, nil
				}, false, out)
				if err != nil || !handled || !out.written {
					t.Fatalf("%s: handled %t written %t: %v", title, handled, out.written, err)
				}
			}
			at := time.Now().UTC()
			use := func(ctx context.Context) {
				t.Helper()
				if err := view.writeAPIKeyUse(ctx, apiKeyUse{workspace: ws, keyID: "ci-key-1", at: at}); err != nil {
					t.Fatal(err)
				}
			}
			first := func(ctx context.Context) { save(ctx, 0, "One") }
			second := func(ctx context.Context) { save(ctx, 1, "Two") }
			key := order == "key first" || order == "save first"
			if key {
				second = use
			}
			if order == "second session" || order == "key first" {
				first, second = second, first
			}
			met := false
			between := func() {
				if !met {
					met = true
					second(ctx)
				}
			}
			if key && view.dialect != "sqlite" {
				// Pause the save after its stamp fence, or the use after its
				// base read. Neither writer has changed a shared counter yet.
				prefix := "SELECT field,record_key,version,deleted FROM record_versions WHERE "
				if order == "key first" {
					prefix = "UPDATE workspace_metadata_records SET data="
				}
				first(WithSQLStatementObserver(ctx, func(q string) {
					if strings.HasPrefix(q, prefix) && (order == "key first" || strings.Contains(q, "FOR UPDATE")) {
						between()
					}
				}))
			} else {
				// SQLite has one writer. Overlap the installs, as for two sessions.
				old := f.db.commitHooks.Swap(&commitHooks{afterCommit: func(tx *sqlTx) {
					if tx.metadataCommitStamps[ws] != nil {
						between()
					}
				}})
				defer f.db.commitHooks.Store(old)
				first(ctx)
				f.db.commitHooks.Store(old)
			}
			if !met {
				t.Fatal("writers did not meet")
			}
			var trace WorkspaceReloadTrace
			if !run(WithWorkspaceReloadTrace(ctx, &trace)) || view.WorkspaceUnpublished(ws) || trace.DeltaAttempts != 1 || trace.FullAttempts != 0 {
				t.Fatalf("marked %t, deltas %d, full %d", view.WorkspaceUnpublished(ws), trace.DeltaAttempts, trace.FullAttempts)
			}
			got := scaleColdTeamNative(t, view, ws)
			for i, title := range []string{"One", "Two"} {
				if i == 1 && key {
					if !slices.ContainsFunc(got.APIKeys, func(k domain.APIKey) bool { return k.ID == "ci-key-1" && k.LastUsedAt != nil && k.LastUsedAt.Equal(at) }) {
						t.Fatal("key use missing from copy")
					}
				} else if !slices.ContainsFunc(got.Documents, func(d domain.Document) bool { return d.ID == []string{"ci-doc-1", "ci-doc-2"}[i] && d.Title == title }) {
					t.Fatalf("missing title %q", title)
				}
			}
			before := ResidentWriteStatsForTesting()["installed-copy.used"]
			save(ctx, 0, "Next")
			if ResidentWriteStatsForTesting()["installed-copy.used"] != before+1 {
				t.Fatal("next save did not use the installed copy")
			}
		}))
	}
}

func TestDocumentSaveCatchUpLostKeyAnswer(t *testing.T) {
	f, view, ws := coldIncrementalFixture(t)
	wakes := 0
	view.SetSaveCatchUpSink(func(workspace string) {
		wakes++
		if workspace != ws || !view.WorkspaceUnpublished(ws) {
			t.Errorf("expected a mark for %q before catch-up", ws)
		}
	}, nil)
	old := f.db.commitHooks.Swap(&commitHooks{beforeCommit: func(tx *sqlTx) {
		if tx.metadataCommitStamps[ws] != nil {
			tx.ctx = &lostCommitAnswer{tx.context(), tx}
		}
	}})
	defer f.db.commitHooks.Store(old)
	err := view.writeAPIKeyUse(t.Context(), apiKeyUse{workspace: ws, keyID: "ci-key-1", at: time.Now().UTC()})
	f.db.commitHooks.Store(old)
	if !errors.Is(err, sql.ErrTxDone) || wakes != 0 {
		t.Fatalf("commit answer %v, catch-up requests %d", err, wakes)
	}
	if !view.WorkspaceUnpublished(ws) || !view.TrySaveCatchUp(t.Context(), ws) || !view.WorkspaceUnpublished(ws) {
		t.Fatal("unknown outcome must stay passive until a read")
	}
	if err := view.RefreshUnpublishedWorkspace(t.Context(), ws); err != nil || wakes != 0 || view.WorkspaceUnpublished(ws) {
		t.Fatalf("reader wake count %d, error %v", wakes, err)
	}
	if !view.TrySaveCatchUp(t.Context(), ws) || view.WorkspaceUnpublished(ws) {
		t.Fatal("unexpected worker after exact refresh")
	}
	coldIncrementalAssertExact(t, f, view, ws, "after passive key use")
}

func TestDocumentSaveCatchUpKeyUse(t *testing.T) {
	for _, mode := range []string{"published", "behind", "newer mark", "evicted"} {
		t.Run(mode, func(t *testing.T) {
			f, view, ws := coldIncrementalFixture(t)
			run := queuedSaveCatchUp(t, view, ws)
			if mode != "published" {
				writerPeerChange(t, f, ws, 1)
			}
			checked := false
			old := f.db.commitHooks.Swap(&commitHooks{afterSequence: func(tx *sqlTx) {
				if stamp := tx.metadataCommitStamps[ws]; stamp != nil {
					checked = true
					if mode == "published" {
						if !stamp.ready || view.checkResidentMutationCopy(t.Context(), ws) != nil || view.WorkspaceUnpublished(ws) {
							t.Error("key use was not installed before sequencing finished")
						}
					} else if !view.WorkspaceUnpublished(ws) {
						t.Error("committed key use was not marked before sequencing finished")
					}
				}
			}})
			defer f.db.commitHooks.Store(old)
			err := view.writeAPIKeyUse(t.Context(), apiKeyUse{workspace: ws, keyID: "ci-key-1", at: time.Now().UTC()})
			f.db.commitHooks.Store(old)
			if err != nil || !checked {
				t.Fatalf("key use checked %t: %v", checked, err)
			}
			if mode == "published" {
				return
			}
			var newer any
			hook := func() {
				if mode == "newer mark" {
					view.markUnpublished(ws)
					newer, _ = view.metadataResidency.unpublished.Load(ws)
				}
			}
			residentReloadBeforeInstall.Store(&hook)
			defer residentReloadBeforeInstall.Store(nil)
			if mode == "evicted" {
				view.writeMu.Lock()
				view.dropResidentWorkspace(ws)
				view.writeMu.Unlock()
			}
			var trace WorkspaceReloadTrace
			ok := run(WithWorkspaceReloadTrace(t.Context(), &trace))
			mark, marked := view.metadataResidency.unpublished.Load(ws)
			if trace.FullAttempts != 0 || !ok || marked != (mode == "newer mark") ||
				mode == "newer mark" && (newer == nil || mark != newer) || mode == "evicted" && view.InstalledWorkspaceForTesting(ws) {
				t.Fatalf("catch-up %t, marked %t, full %d", ok, marked, trace.FullAttempts)
			}
		})
	}
}

func TestDocumentSaveCatchUpBusyKey(t *testing.T) {
	f, view, ws := coldIncrementalFixture(t)
	run := queuedSaveCatchUp(t, view, ws)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	unlock := view.HoldWriteLockForTesting()
	defer unlock()
	sequenced := false
	defer f.db.commitHooks.Store(f.db.commitHooks.Swap(&commitHooks{afterSequence: func(tx *sqlTx) {
		if tx.metadataCommitStamps[ws] != nil {
			sequenced = ctx.Err() == nil && view.WorkspaceUnpublished(ws)
		}
	}}))
	err := view.writeAPIKeyUse(ctx, apiKeyUse{workspace: ws, keyID: "ci-key-1", at: time.Now().UTC()})
	if err != nil || !sequenced || run(ctx) {
		t.Fatalf("busy publication, sequenced %t, err %v", sequenced, err)
	}
	unlock()
	edit := residentDocumentEdit{store: view, workspace: ws}
	if source, err := edit.takeSaveCopy(ctx); err != errMutationCopyStale || source != nil {
		if source != nil {
			source.Release()
		}
		t.Errorf("save must use SQL while the key use is pending, got %v", err)
	}
	var trace WorkspaceReloadTrace
	read := WithWorkspaceReloadTrace(t.Context(), &trace)
	func() {
		defer coldIncrementalDisabled.Store(coldIncrementalDisabled.Swap(true))
		for range 20 {
			if err := view.RefreshUnpublishedWorkspace(read, ws); err != nil || !view.WorkspaceUnpublished(ws) || trace.FullAttempts != 0 || trace.DeltaAttempts != 0 {
				t.Fatalf("key-only reader, trace %+v, err %v", trace, err)
			}
		}
	}()
	if !run(read) || trace.FullAttempts != 0 || view.WorkspaceUnpublished(ws) {
		t.Fatalf("key refresh failed, full %d", trace.FullAttempts)
	}
	coldIncrementalAssertExact(t, f, view, ws, "after busy key use")
	view.markSaveUnpublished(ws, f.data.Workspace.ID, false)
	view.markUnpublished(ws)
	view.markSaveUnpublished(ws, f.data.Workspace.ID, false)
	assertUnpublishedThenRefreshed(t, f, view, ws)
}

func TestDocumentSaveCatchUpRemoved(t *testing.T) {
	for _, purge := range []bool{false, true} {
		f, view, ws := coldIncrementalFixture(t)
		view.markUnpublished(ws)
		if purge {
			if err := view.removeWorkspaceFromCatalog(t.Context(), WorkspacePurgeTarget{Key: ws, ID: f.data.Workspace.ID}, map[string]int64{}); err != nil {
				t.Fatal(err)
			}
		} else {
			view.writeMu.Lock()
			view.dropResidentWorkspace(ws)
			view.writeMu.Unlock()
		}
		if view.WorkspaceUnpublished(ws) {
			t.Errorf("mark retained after removal, purge %t", purge)
		}
		view.SetSaveCatchUpSink(func(string) { t.Error("worker for missing workspace") }, nil)
		if !purge {
			if err := view.writeAPIKeyUse(t.Context(), apiKeyUse{workspace: ws, keyID: "ci-key-1", at: time.Now().UTC()}); err != nil {
				t.Fatal(err)
			}
		}
		if view.WorkspaceUnpublished(ws) {
			t.Fatal("key use marked absent workspace")
		}
		// With the row gone, the background check can retire the mark at once.
		view.markUnpublished(ws)
		if !purge && !view.WorkspaceUnpublished(ws) {
			t.Fatal("general mark missing before first load")
		}
		canceled, cancel := context.WithCancel(t.Context())
		cancel()
		if err := view.RefreshUnpublishedWorkspace(canceled, ws); err == nil || !purge && !view.WorkspaceUnpublished(ws) {
			t.Fatalf("canceled refresh must keep the mark, got %v", err)
		}
		err := view.RefreshUnpublishedWorkspace(t.Context(), ws)
		if purge && !errors.Is(err, sql.ErrNoRows) || !purge && err != nil || view.WorkspaceUnpublished(ws) {
			t.Fatalf("purge %t mark after refresh %t err %v", purge, view.WorkspaceUnpublished(ws), err)
		}
	}
}

func TestDocumentSaveCatchUpSource(t *testing.T) {
	_, view, ws := coldIncrementalFixture(t)
	ctx := t.Context()
	base, err := view.retainMetadataLogicalSource(ctx, ws)
	if err != nil {
		t.Fatal(err)
	}
	defer base.Release()
	fork := func() *metadataLogicalSource {
		candidate, err := base.Transform(ctx, func(_ string, node metadataLogicalNode) (metadataAggregateNode, bool, error) {
			return metadataAggregateStoredNode{node}, false, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := candidate.setStamp(base.Stamp()); err != nil {
			t.Fatal(err)
		}
		return candidate
	}
	winner, late := fork(), fork()
	swapped := false
	err = view.checkResidentMutationCopy(WithSQLStatementObserver(ctx, func(string) {
		if !swapped {
			swapped = true
			view.installMetadataLogicalSource(ws, winner)
		}
	}), ws)
	if !swapped || !errors.Is(err, errMutationCopyStale) {
		t.Errorf("source changed during stamp read, swapped %t err %v", swapped, err)
	}
	view.installLogicalCandidate(ws, late, base, nil)
	if !view.WorkspaceUnpublished(ws) || !winner.behind.Load() {
		t.Fatal("a writer at the same revision needs a refresh")
	}
}
