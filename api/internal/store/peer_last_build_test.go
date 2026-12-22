package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestPeerInstallLastBuildOffLock(t *testing.T) {
	testLastBuildOffLock(t, true)
}

func TestOrdinaryLastBuildOffLock(t *testing.T) {
	testLastBuildOffLock(t, false)
}

func testLastBuildOffLock(t *testing.T, peerInstall bool) {
	for _, mode := range []string{"stable", "conflict", "cancel", "full-stable", "full-conflict", "full-cancel", "generation"} {
		t.Run(mode, func(t *testing.T) {
			peer, view, ws := coldIncrementalFixture(t)
			start, head, _ := view.residentStamp(ws)
			full := strings.HasPrefix(mode, "full-")
			if full {
				forgetColdPublications(view.metadataResidency, ws)
			}
			change := func(n int) {
				t.Helper()
				raw := fmt.Appendf(nil, `{"id":"ci-key-1","name":"Peer %d","prefix":"flw_1","scopes":["read"],"teamIds":[]}`, n)
				if _, err := peer.db.ExecContext(t.Context(), "UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field='apiKeys' AND record_key='ci-key-1'", raw, ws); err != nil {
					t.Fatal(err)
				}
			}
			change(0)
			if mode == "generation" {
				var initial string
				if err := peer.db.QueryRowContext(t.Context(), "SELECT generation FROM record_journal_mode WHERE id=1").Scan(&initial); err != nil {
					t.Fatal(err)
				}
				defer func() {
					if _, err := peer.db.ExecContext(t.Context(), "UPDATE record_journal_mode SET generation=? WHERE id=1", initial); err != nil {
						t.Fatal(err)
					}
				}()
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var scans, locked, builds int
			hook := func() {
				builds++
				if !view.writeMu.TryLock() {
					t.Fatal("prepared while holding the local write lock")
				}
				view.writeMu.Unlock()
				if builds <= 2 || strings.HasSuffix(mode, "conflict") && builds == 3 {
					change(builds)
				} else if strings.HasSuffix(mode, "cancel") {
					cancel()
				} else if mode == "generation" {
					if _, err := peer.db.ExecContext(t.Context(), "UPDATE record_journal_mode SET generation='rjg-third-race' WHERE id=1"); err != nil {
						t.Fatal(err)
					}
				}
			}
			residentReloadBeforeInstall.Store(&hook)
			defer residentReloadBeforeInstall.Store(nil)
			ctx = WithSQLStatementObserver(ctx, func(query string) {
				if !strings.Contains(query, "FROM workspace_metadata_records r LEFT JOIN record_versions v") {
					return
				}
				scans++
				if !view.writeMu.TryLock() {
					locked++
					return
				}
				view.writeMu.Unlock()
			})
			var trace WorkspaceReloadTrace
			if peerInstall {
				ctx = WithPeerInstall(ctx)
			}
			err := view.ReloadWorkspace(WithWorkspaceReloadTrace(ctx, &trace), ws)
			residentReloadBeforeInstall.Store(nil)
			t.Logf("builds=%d scans=%d locked=%d deltas=%d full=%d err=%v", builds, scans, locked, trace.DeltaAttempts, trace.FullAttempts, err)
			if builds != 3 || locked != 0 || trace.LockedReload != 0 {
				t.Fatal("last attempt must prepare off lock")
			}
			if !full && (scans != 3 || trace.FullAttempts != 0 || trace.DeltaAttempts != 3) {
				t.Fatal("unexpected incremental work")
			}
			if full && (trace.DeltaAttempts != 0 || trace.FullAttempts < 2 || trace.FullAttempts > 3) {
				t.Fatal("last attempt must prepare off lock")
			}
			if strings.HasSuffix(mode, "stable") {
				if err != nil {
					t.Fatal(err)
				}
				coldIncrementalAssertExact(t, peer, view, ws, "last optimistic attempt")
				return
			}
			if (strings.HasSuffix(mode, "conflict") || mode == "generation") && !errors.Is(err, errResidentReloadRace) || strings.HasSuffix(mode, "cancel") && !errors.Is(err, context.Canceled) {
				t.Fatalf("unexpected result: %v", err)
			}
			if now, applied, _ := view.residentStamp(ws); now != start || applied != head {
				t.Fatal("failed reload advanced the local generation")
			}
			if !peerInstall && !strings.HasSuffix(mode, "cancel") && (!errors.Is(err, ErrConcurrentWrite) || !errors.Is(err, ErrDatabaseWriteBusy)) {
				t.Fatalf("ordinary conflict not retryable: %v", err)
			}
			if mode == "generation" {
				return
			}
			if err := view.ReloadWorkspace(WithPeerInstall(t.Context()), ws); err != nil {
				t.Fatal(err)
			}
			coldIncrementalAssertExact(t, peer, view, ws, "recovery after rejected install")
		})
	}
}
