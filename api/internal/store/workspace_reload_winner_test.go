package store

import (
	"context"
	"errors"
	"testing"
)

// While a peer reload is building a full snapshot, a local point write
// commits and installs a partial image that still lacks the peer's change.
// Only the private full snapshot can serve as the base for a delta.
func TestWorkspaceReloadWinner(t *testing.T) {
	for _, mode := range []string{"advance", "cancel", "pruned", "second-winner"} {
		t.Run(mode, func(t *testing.T) {
			f, peer, view, ws := completeProjectInsertFixture(t)
			ctx, cancel := context.WithCancel(WithPeerInstall(t.Context()))
			defer cancel()
			key := coldLabelCacheKey{view.metadataResidency, ws}
			forgetColdPublications(view.metadataResidency, ws)
			add := func(s *SQLiteStore, id string) {
				t.Helper()
				if err := pointProjectAdd(ContextWithActor(t.Context(), f.data.Viewer), s, ws, id, "link-"+id, nil); err != nil {
					t.Fatal(err)
				}
			}
			add(peer, "ci-project-05")
			prepared, err := readMetadataStamp(t.Context(), f.db, ws)
			if err != nil {
				t.Fatal(err)
			}
			var winner *metadataLogicalSource
			var policy copyStamp
			var applied int64
			checkWinner := func() {
				t.Helper()
				if saved, ok := knownColdPublication(key); ok {
					saved.source.Release()
					t.Fatal("uninstalled snapshot escaped the private retry")
				}
				if winner != nil {
					current, err := view.retainMetadataLogicalSource(t.Context(), ws)
					if err != nil {
						t.Fatal(err)
					}
					defer current.Release()
					if now, head, ok := view.residentStamp(ws); !ok || now != policy || head != applied || current != winner || !current.behind.Load() {
						t.Fatal("retry changed the local installation before validation")
					}
				}
			}
			replace := func(id string) {
				t.Helper()
				add(view, id)
				local, err := view.retainMetadataLogicalSource(t.Context(), ws)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(local.Release)
				if local == winner || !local.behind.Load() || local.Stamp().revision >= 0 || !metadataStampPrecedes(prepared, local.committedStamp()) {
					t.Fatal("expected a newer partial local installation")
				}
				var ok bool
				policy, applied, ok = view.residentStamp(ws)
				if !ok {
					t.Fatal("missing local policy")
				}
				winner = local
				prepared = local.committedStamp()
			}

			var trace WorkspaceReloadTrace
			builds := 0
			hook := func() {
				if !view.writeMu.TryLock() {
					t.Fatal("hook ran under the installation lock")
				}
				view.writeMu.Unlock()
				checkWinner()
				builds++
				switch builds {
				case 1:
					replace("ci-project-08")
					if mode == "pruned" {
						if _, err := f.db.ExecContext(t.Context(), "UPDATE workspace_record_journal_heads SET pruned=head WHERE workspace_id=?", prepared.workspaceID); err != nil {
							t.Fatal(err)
						}
					}
				case 2:
					switch mode {
					case "cancel":
						cancel()
					case "second-winner":
						replace("ci-project-09")
					}
				}
			}
			old := residentReloadBeforeInstall.Swap(&hook)
			defer residentReloadBeforeInstall.Store(old)
			err = view.ReloadWorkspace(WithWorkspaceReloadTrace(ctx, &trace), ws)
			residentReloadBeforeInstall.Store(nil)
			wantBuilds, wantFull := 2, 1
			switch mode {
			case "pruned":
				wantFull = 2
			case "second-winner":
				wantBuilds, wantFull = 3, 2
			}
			if builds != wantBuilds || trace.FullAttempts != wantFull || trace.DeltaAttempts != 1 || trace.LockedReload != 0 {
				t.Fatalf("builds=%d trace=%+v err=%v", builds, trace, err)
			}
			if mode == "cancel" {
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("cancelled retry: %v", err)
				}
				checkWinner()
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			coldIncrementalAssertExact(t, f, view, ws, mode)
		})
	}
}
