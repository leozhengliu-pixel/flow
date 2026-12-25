package store

import (
	"context"
	"errors"
	"strings"
	"testing"

	"flow/api/internal/domain"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestOAuthRefreshOutsideLocks(t *testing.T) {
	for _, mode := range []string{"current", "delta", "no-base", "coordinator-race", "rollback-race", "cancel", "callback"} {
		t.Run(mode, func(t *testing.T) {
			f, writer, ws := projectHistoryFixture(t)
			view := coldIncrementalReloadedView(t, f, ws)
			write := func(value string) {
				t.Helper()
				if err := editSummary(summaryEditContext(t.Context(), f.data.Viewer), writer, ws, value, nil); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "delta" || mode == "no-base" || mode == "cancel" {
				write("new summary")
			}
			if mode == "no-base" || mode == "current" || mode == "cancel" {
				forgetColdPublications(view.metadataResidency, ws)
			}
			callbacks, scans, locked, attempts := 0, 0, 0, 0
			coordinated := false
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			ctx = WithSQLStatementObserver(ctx, func(q string) {
				if !strings.Contains(q, "FROM workspace_metadata_records r LEFT JOIN record_versions v") {
					return
				}
				scans++
				if !view.writeMu.TryLock() {
					locked++
				} else {
					view.writeMu.Unlock()
				}
				if coordinated {
					locked++
				}
				if mode == "cancel" {
					cancel()
				}
			})
			view.SetWorkspaceCoordinator(scaleColdWriteCoordinator(func(_ context.Context, key string, apply func() error) error {
				attempts++
				if key != ws {
					t.Fatal("workspace changed")
				}
				if mode == "coordinator-race" && attempts == 1 {
					write("between preflight and lock")
				}
				coordinated = true
				defer func() { coordinated = false }()
				return apply()
			}))
			err := view.boundedOAuthMetadataTransaction(ctx, ws, func(tx *sqlTx, _ string, current domain.Bootstrap) (domain.Bootstrap, error) {
				callbacks++
				if !coordinated || current.Workspace.ID != f.data.Workspace.ID {
					t.Fatal("uncoordinated callback")
				}
				state, ok := oauthMetadataBoundedTxs.Load(tx)
				if !ok {
					t.Fatal("no callback state")
				}
				stamp, err := readMetadataStamp(ctx, tx, ws)
				if err != nil || state.(*oauthMetadataBoundedTx).inputs.source.Stamp() != stamp {
					t.Fatal("stale callback", err)
				}
				if mode == "rollback-race" && callbacks == 1 {
					if err := tx.Rollback(); err != nil {
						t.Fatal(err)
					}
					write("peer after rollback")
					return current, &pgconn.PgError{Code: "40P01"}
				}
				if mode == "callback" {
					return current, errOAuthMetadataStale
				}
				return current, nil
			})
			if locked != 0 {
				t.Fatalf("%d locked directory observations in %d scans", locked, scans)
			}
			if mode == "cancel" {
				if !errors.Is(err, context.Canceled) || callbacks != 0 || attempts != 0 {
					t.Fatalf("cancel: err=%v callbacks=%d attempts=%d", err, callbacks, attempts)
				}
				return
			}
			if mode == "callback" {
				if !errors.Is(err, errOAuthMetadataStale) {
					t.Fatalf("callback error lost: %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if mode == "rollback-race" {
				if callbacks != 2 || attempts != 2 {
					t.Fatalf("callbacks=%d coordinator attempts=%d", callbacks, attempts)
				}
				return
			}
			if callbacks != 1 {
				t.Fatalf("callback ran %d times", callbacks)
			}
			if mode == "coordinator-race" && attempts != 2 {
				t.Fatalf("coordinator attempts=%d", attempts)
			}
			if mode == "current" && scans != 0 {
				t.Fatal("recovered an exact source")
			}
			if (mode == "no-base" || mode == "delta" || mode == "coordinator-race") && scans == 0 {
				t.Fatal("missed rebuild observation")
			}
		})
	}
}

func TestOAuthRefreshUnknownWorkspace(t *testing.T) {
	_, view, ws := coldIncrementalFixture(t)
	view.SetWorkspaceCoordinator(scaleColdWriteCoordinator(func(_ context.Context, _ string, apply func() error) error { return apply() }))
	err := view.boundedOAuthMetadataTransaction(t.Context(), ws+"-missing", func(*sqlTx, string, domain.Bootstrap) (domain.Bootstrap, error) {
		t.Fatal("unexpected callback")
		return domain.Bootstrap{}, nil
	})
	if !errors.Is(err, ErrAuthForbidden) {
		t.Fatalf("missing workspace: %v", err)
	}
}

func TestOAuthRefreshInstallRace(t *testing.T) {
	peer, view, ws := coldIncrementalFixture(t)
	writerPeerChange(t, peer, ws, 1)
	installs, callbacks := 0, 0
	hook := func() {
		installs++
		if installs <= 2 {
			writerPeerChange(t, peer, ws, installs+1)
		}
	}
	previous := residentReloadBeforeInstall.Swap(&hook)
	defer residentReloadBeforeInstall.Store(previous)
	view.SetWorkspaceCoordinator(scaleColdWriteCoordinator(func(_ context.Context, _ string, apply func() error) error { return apply() }))
	err := view.boundedOAuthMetadataTransaction(t.Context(), ws, func(_ *sqlTx, _ string, current domain.Bootstrap) (domain.Bootstrap, error) {
		callbacks++
		return current, nil
	})
	if err != nil || callbacks != 1 || installs != 3 {
		t.Fatalf("refresh installs=%d callbacks=%d: %v", installs, callbacks, err)
	}
}
