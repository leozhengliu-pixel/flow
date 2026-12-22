package store

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestProjectProgressRefreshOutsideLock(t *testing.T) {
	for _, mode := range []string{"delta", "no-base", "cancel", "install-race"} {
		t.Run(mode, func(t *testing.T) {
			// The loaded projects have missing histories. Invalidate their
			// generation between startup admission and the first backfill.
			peer, view, ws := coldIncrementalFixture(t)
			stamp, head, _ := view.residentStamp(ws)
			if mode != "delta" {
				forgetColdPublications(view.metadataResidency, ws)
			}
			change := func(name string) {
				t.Helper()
				raw := []byte(`{"id":"ci-key-1","name":"` + name + `","prefix":"flw_1","scopes":["read"],"teamIds":[]}`)
				if _, err := peer.db.ExecContext(t.Context(), "UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field='apiKeys' AND record_key='ci-key-1'", raw, ws); err != nil {
					t.Fatal(err)
				}
			}
			change("First")

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var trace WorkspaceReloadTrace
			var scans, locked, prepared int
			ctx = WithSQLStatementObserver(ctx, func(q string) {
				if !strings.Contains(q, "FROM workspace_metadata_records r LEFT JOIN record_versions v") {
					return
				}
				scans++
				if !view.writeMu.TryLock() {
					locked++
					return
				}
				view.writeMu.Unlock()
			})
			hook := func() {
				prepared++
				switch mode {
				case "cancel":
					cancel()
				case "install-race":
					change("Second")
				}
			}
			residentReloadBeforeInstall.Store(&hook)
			defer residentReloadBeforeInstall.Store(nil)
			err := view.backfillInstalledProjectProgress(WithWorkspaceReloadTrace(ctx, &trace), ws)
			residentReloadBeforeInstall.Store(nil)
			if scans == 0 || locked != 0 || prepared != 1 || view.MetadataWorkUsedForTesting() != 0 {
				t.Fatalf("scans=%d locked=%d prepared=%d work=%d err=%v", scans, locked, prepared, view.MetadataWorkUsedForTesting(), err)
			}
			if mode == "cancel" || mode == "install-race" {
				if mode == "cancel" && !errors.Is(err, context.Canceled) ||
					mode == "install-race" && (!errors.Is(err, errResidentReloadRace) || !errors.Is(err, ErrConcurrentWrite)) {
					t.Fatalf("unexpected refresh result: %v", err)
				}
				if now, applied, _ := view.residentStamp(ws); now != stamp || applied != head {
					t.Fatal("failed preparation advanced the local generation")
				}
				return
			}
			if !errors.Is(err, ErrConcurrentWrite) {
				t.Fatalf("expected a fresh pending check on the background retry, got %v", err)
			}
			if mode == "delta" && (trace.DeltaAttempts != 1 || trace.FullAttempts != 0) ||
				mode == "no-base" && trace.FullAttempts != 1 {
				t.Fatalf("unexpected recovery: %+v", trace)
			}
			coldIncrementalAssertExact(t, peer, view, ws, "after startup refresh")
		})
	}
}
