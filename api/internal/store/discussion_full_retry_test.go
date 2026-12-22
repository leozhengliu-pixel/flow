package store

import (
	"context"
	"errors"
	"testing"
)

func TestDiscussionFullRecoveryRace(t *testing.T) {
	for _, mode := range []string{"advance", "pruned", "second-race", "cancel-delta", "checkpoint", "ordinary"} {
		t.Run(mode, func(t *testing.T) {
			f, writer, view, ws := completeProjectInsertFixture(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if mode == "checkpoint" {
				ctx = context.WithValue(ctx, archiveCheckpointKey{}, true)
			}
			initial, initialHead, ok := view.residentStamp(ws)
			if !ok {
				t.Fatal("missing initial policy")
			}
			forgetColdPublications(view.metadataResidency, ws)
			add := func(id string) {
				t.Helper()
				if err := pointProjectAdd(ContextWithActor(t.Context(), f.data.Viewer), writer, ws, id, "peer-"+id, nil); err != nil {
					t.Fatal(err)
				}
			}
			add("ci-project-05")
			checkInitial := func() {
				t.Helper()
				if stamp, head, ok := view.residentStamp(ws); !ok || stamp != initial || head != initialHead {
					t.Fatal("published a raced policy")
				}
				if known, ok := knownColdPublication(coldLabelCacheKey{view.metadataResidency, ws}); ok {
					known.source.Release()
					t.Fatal("exposed a private recovery")
				}
			}
			builds := 0
			hook := func() {
				builds++
				checkInitial()
				if builds == 1 {
					add("ci-project-08")
					if mode == "pruned" {
						if _, err := f.db.ExecContext(ctx, "UPDATE workspace_record_journal_heads SET pruned=head WHERE workspace_id=?", initial.workspaceID); err != nil {
							t.Fatal(err)
						}
					}
				} else if builds == 2 {
					switch mode {
					case "second-race":
						add("ci-project-11")
					case "cancel-delta":
						cancel()
					}
				} else {
					t.Fatal("unbounded refresh attempts")
				}
			}
			old := residentReloadBeforeInstall.Swap(&hook)
			defer residentReloadBeforeInstall.Store(old)
			var trace WorkspaceReloadTrace
			var err error
			call := WithWorkspaceReloadTrace(ctx, &trace)
			if mode == "ordinary" {
				err = view.refreshCoordinatedSource(call, ws)
			} else {
				err = view.refreshDiscussionCreation(call, ws)
			}
			residentReloadBeforeInstall.Store(nil)
			if mode == "advance" {
				if err != nil {
					t.Fatal(err)
				}
				var peer WorkspaceReloadTrace
				if err := view.ReloadWorkspace(WithWorkspaceReloadTrace(WithPeerInstall(ctx), &peer), ws); err != nil {
					t.Fatal(err)
				}
				t.Logf("writer full=%d delta=%d peer full=%d delta=%d", trace.FullAttempts, trace.DeltaAttempts, peer.FullAttempts, peer.DeltaAttempts)
				if peer.FullAttempts != 0 || peer.LockedReload != 0 {
					t.Fatal("peer needed another full build")
				}
				coldIncrementalAssertExact(t, f, view, ws, mode)
			} else {
				checkInitial()
			}
			var want error
			wantBuilds, wantDelta := 2, 1
			switch mode {
			case "ordinary":
				want, wantBuilds, wantDelta = errResidentReloadRace, 1, 0
			case "checkpoint":
				wantBuilds, wantDelta = 1, 0
			case "pruned":
				wantBuilds = 1
			case "cancel-delta":
				want = context.Canceled
			}
			if !errors.Is(err, want) || trace.FullAttempts != 1 || trace.DeltaAttempts != wantDelta || builds != wantBuilds || trace.LockedReload != 0 {
				t.Fatalf("builds=%d trace=%+v err=%v", builds, trace, err)
			}
		})
	}
}
