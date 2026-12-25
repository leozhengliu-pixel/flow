package store

import (
	"context"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestDocumentReloadWinner(t *testing.T) {
	checkDocumentReloadWinner(t, false, false)
}

func TestBackgroundRepairFollowedSave(t *testing.T) {
	t.Run("confirmed", func(t *testing.T) { checkDocumentReloadWinner(t, true, true) })
	t.Run("unconfirmed", func(t *testing.T) { checkDocumentReloadWinner(t, true, false) })
}

func checkDocumentReloadWinner(t *testing.T, followed, confirm bool) {
	t.Helper()
	f, _, view, ws := completeProjectInsertFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	const ref = "ci-doc-0"
	const title = "peer saw the editor commit"
	write := context.WithValue(ctx, pausedCommitKey{}, true)
	write = WithMetadataOutputOwner(withMutationAggregateID(ContextWithActor(write, f.data.Viewer), ref), func(close func()) bool {
		t.Cleanup(close)
		return true
	})
	wakes := 0
	if followed {
		view.SetSaveCatchUpSink(func(string) { wakes++ }, func() bool { return true })
	}
	profile := &documentUpdateImageProfile{request: DocumentUpdateWriteRequest{Ref: ref, EditorSave: true, CopyFollowed: followed}}
	calls, commits := 0, 0
	var winner *metadataLogicalSource
	var final copyStamp
	var head int64
	old := f.db.commitHooks.Swap(&commitHooks{afterCommit: func(tx *sqlTx) {
		capture := tx.metadataCommitStamps[ws]
		if capture == nil || tx.context().Value(pausedCommitKey{}) == nil {
			return
		}
		commits++
		if !capture.recordFenced || capture.base == nil || capture.ownAdvance != 1 || capture.value.revision != capture.base.revision+1 {
			t.Fatal("expected a guarded editor commit advancing one revision")
		}
		if confirm {
			tx.checkCommittedMetadata(ws, capture)
			if !capture.confirmed {
				t.Fatal("missing post-commit confirmation")
			}
		}
		final = capture.value
		// SQL is visible, but the editor has yet to publish its candidate.
		// A peer can finish numbering and trigger a reload in this gap.
		if f.dialect != "sqlite" {
			if err := f.db.sequenceWorkspaceEvents(ctx, f.data.Workspace.ID, nil); err != nil {
				t.Fatal(err)
			}
		}
		var trace WorkspaceReloadTrace
		if err := view.ReloadWorkspace(WithWorkspaceReloadTrace(WithPeerInstall(ctx), &trace), ws); err != nil || trace.DeltaAttempts != 1 || trace.FullAttempts != 0 {
			t.Fatalf("peer during editor commit: %+v %v", trace, err)
		}
		var err error
		winner, err = view.retainMetadataLogicalSource(ctx, ws)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(winner.Release)
		stamp, applied, ok := view.residentStamp(ws)
		head = applied
		boundary := winner.projectBoundary.Load()
		if !ok || stamp != final || winner.Stamp() != final || winner.behind.Load() || winner.fenceState.Load() == nil ||
			boundary == nil || boundary.projectPhase != projectSplitComplete || boundary.stamp != final || !boundary.settledProjectJournal(head) || boundary.journal.head != head {
			t.Fatalf("peer did not install the verified editor revision: stamp=%v final=%v head=%d", stamp, final, head)
		}
	}})
	defer f.db.commitHooks.Store(old)
	outcome := &residentWriteOutcome{}
	handled, err := view.writeResidentDocument(write, ws, "document.updated", nil, profile, func(data *domain.Bootstrap) (string, error) {
		calls++
		data.Documents[0].Title = title
		return ref, nil
	}, false, outcome)
	if !handled || err != nil || !outcome.written || calls != 1 || commits != 1 {
		t.Fatalf("handled=%v err=%v written=%v calls=%d commits=%d", handled, err, outcome.written, calls, commits)
	}
	if followed {
		want := 0
		if !confirm && f.dialect != "sqlite" {
			want = 1
		}
		if wakes != want || view.WorkspaceUnpublished(ws) != (want == 1) {
			t.Fatalf("got %d repair wakes, want %d", wakes, want)
		}
	}
	source, err := view.retainMetadataLogicalSource(ctx, ws)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Release()
	if source != winner || winner.behind.Load() {
		t.Error("late editor publication displaced the verified same-revision reload")
	}

	// No intervening writes. A second peer notification must be cheap.
	var trace WorkspaceReloadTrace
	if err := view.ReloadWorkspace(WithWorkspaceReloadTrace(WithPeerInstall(ctx), &trace), ws); err != nil || trace.DeltaAttempts != 1 || trace.FullAttempts != 0 || trace.LockedReload != 0 {
		t.Errorf("idle peer after editor publication: %+v %v", trace, err)
	}
	if stamp, applied, ok := view.residentStamp(ws); !ok || stamp != final || applied != head {
		t.Errorf("idle peer changed stamp or journal head: %v/%d want %v/%d", stamp, applied, final, head)
	}
	var events int
	if err := f.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND event_type='document.updated' AND aggregate_id=?", f.data.Workspace.ID, ref).Scan(&events); err != nil || events != 1 {
		t.Fatalf("document events=%d err=%v", events, err)
	}
	got := coldIncrementalAssertExact(t, f, view, ws, "after late editor publication")
	for _, doc := range got.Documents {
		if doc.ID == ref && doc.Title == title {
			return
		}
	}
	t.Fatal("missing committed document title")
}
