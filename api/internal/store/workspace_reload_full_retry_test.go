package store

import (
	"context"
	"errors"
	"testing"
)

func TestWorkspaceReloadFullRetry(t *testing.T) {
	for _, mode := range []string{"peer", "ordinary", "pruned", "cancel", "second-race", "checkpoint", "cancel-delta"} {
		t.Run(mode, func(t *testing.T) {
			f, writer, view, ws := completeProjectInsertFixture(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if mode != "ordinary" {
				ctx = WithPeerInstall(ctx)
			}
			if mode == "checkpoint" {
				ctx = context.WithValue(ctx, archiveCheckpointKey{}, true)
			}
			before, initialHead, ok := view.residentStamp(ws)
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
			var disk, descriptors int64
			var work int
			var trace WorkspaceReloadTrace
			var builds int
			hook := func() {
				builds++
				if current, head, ok := view.residentStamp(ws); !ok || current != before || head != initialHead {
					t.Fatal("published intermediate policy")
				}
				if known, ok := knownColdPublication(coldLabelCacheKey{view.metadataResidency, ws}); ok {
					known.source.Release()
					t.Fatal("leaked uninstalled full snapshot")
				}
				if builds == 2 && mode == "cancel-delta" {
					cancel()
				}
				if builds == 2 && mode == "second-race" {
					add("ci-project-11")
				}
				if builds == 1 && mode == "cancel-delta" {
					// A direct SQL write keeps writer-side spool accounting stable.
					raw := []byte(`{"id":"ci-key-1","name":"Peer 8","prefix":"flw_1","scopes":["read"],"teamIds":[]}`)
					if _, err := f.db.ExecContext(ctx,
						`UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field='apiKeys' AND record_key='ci-key-1'`, raw, ws); err != nil {
						t.Fatal(err)
					}
					return
				}
				if builds == 1 {
					add("ci-project-08")
					switch mode {
					case "cancel":
						cancel()
					case "pruned":
						if _, err := f.db.ExecContext(ctx, "UPDATE workspace_record_journal_heads SET pruned=head WHERE workspace_id=?", before.workspaceID); err != nil {
							t.Fatal(err)
						}
					}
				}
			}
			if mode == "cancel-delta" {
				disk, descriptors = metadataLogicalDiskUsed.Load(), metadataLogicalDescriptorsUsed.Load()
				work = view.MetadataWorkUsedForTesting()
			}
			old := residentReloadBeforeInstall.Swap(&hook)
			defer residentReloadBeforeInstall.Store(old)
			err := view.ReloadWorkspace(WithWorkspaceReloadTrace(ctx, &trace), ws)
			residentReloadBeforeInstall.Store(nil)
			if mode == "cancel-delta" {
				if !errors.Is(err, context.Canceled) || builds != 2 || trace.FullAttempts != 1 || trace.DeltaAttempts != 1 {
					t.Fatalf("cancel after transfer: builds=%d trace=%+v err=%v", builds, trace, err)
				}
				if view.MetadataWorkUsedForTesting() != work || metadataLogicalDiskUsed.Load() != disk || metadataLogicalDescriptorsUsed.Load() != descriptors {
					t.Fatal("private retry leaked resources")
				}
				return
			}
			if mode == "cancel" {
				if !errors.Is(err, context.Canceled) || builds != 1 || trace.FullAttempts != 1 {
					t.Fatalf("cancel: builds=%d trace=%+v err=%v", builds, trace, err)
				}
				return
			}
			wantBuilds, wantFull, wantDelta := 2, 2, 0
			switch mode {
			case "peer":
				wantFull, wantDelta = 1, 1
			case "pruned":
				wantDelta = 1
			case "second-race":
				wantBuilds, wantDelta = 3, 1
			}
			if err != nil || builds != wantBuilds || trace.FullAttempts != wantFull || trace.DeltaAttempts != wantDelta || trace.LockedReload != 0 {
				t.Fatalf("builds=%d trace=%+v err=%v", builds, trace, err)
			}
			coldIncrementalAssertExact(t, f, view, ws, mode)
		})
	}
}

func TestWorkspaceReloadFullRetryLimits(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	for _, err := range []error{ErrMetadataWorkBudget, errMetadataWorkContended, errMutationCopyStale, errColdPublishInexact} {
		if fullRetryResult(ctx, err) != errResidentReloadRace {
			t.Fatalf("lost final recovery after %v", err)
		}
	}
	for _, err := range []error{nil, context.DeadlineExceeded, ErrRecordJournalCoverage, ErrDatabaseWriteBusy} {
		if fullRetryResult(ctx, err) != err {
			t.Fatalf("unexpected fallback after %v", err)
		}
	}
	cancel()
	if fullRetryResult(ctx, ErrMetadataWorkBudget) != context.Canceled {
		t.Fatal("retried canceled recovery")
	}
}
