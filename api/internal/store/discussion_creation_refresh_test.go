package store

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestDiscussionCreationRefreshShared(t *testing.T) {
	peer, view, ws := coldIncrementalFixture(t)
	forgetColdPublications(view.metadataResidency, ws)
	writerPeerChange(t, peer, ws, 1)

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	entered, resume := make(chan struct{}, 2), make(chan struct{})
	hook := func() {
		select {
		case entered <- struct{}{}:
		case <-ctx.Done():
			return
		}
		select {
		case <-resume:
		case <-ctx.Done():
		}
	}
	prev := residentReloadBeforeInstall.Swap(&hook)
	var workers sync.WaitGroup
	defer func() {
		cancel()
		workers.Wait()
		residentReloadBeforeInstall.Store(prev)
	}()
	type result struct {
		trace WorkspaceReloadTrace
		err   error
	}
	done := make(chan result, 2)
	start := func() {
		workers.Go(func() {
			var got result
			got.err = view.refreshDiscussionCreation(WithWorkspaceReloadTrace(ctx, &got.trace), ws)
			done <- got
		})
	}
	start()
	select {
	case <-entered:
	case got := <-done:
		t.Fatal("first refresh did not reach installation", got)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}

	// With no known base, the first refresh is preparing a full replacement.
	// The other request must queue before starting another build.
	start()
	builds := &view.metadataResidency.reloadBuilds
	for {
		builds.mu.Lock()
		b := builds.locks[ws]
		queued := b != nil && b.waiters == 2
		builds.mu.Unlock()
		if queued {
			break
		}
		select {
		case <-entered:
			t.Fatal("overlapping full builds")
		case got := <-done:
			t.Fatal("early refresh return", got)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(time.Millisecond):
		}
	}
	close(resume)
	attempts := 0
	for range 2 {
		got := <-done
		if got.err != nil || got.trace.LockedReload != 0 {
			t.Fatal(got)
		}
		attempts += got.trace.FullAttempts
	}
	if attempts != 1 || len(entered) != 0 {
		t.Fatalf("full attempts=%d extra installs=%d", attempts, len(entered))
	}
	residentReloadBeforeInstall.Store(prev)
	coldIncrementalAssertExact(t, peer, view, ws, "shared comment refresh")
}

func TestDiscussionCreationRefreshCoverage(t *testing.T) {
	peer, view, ws := coldIncrementalFixture(t)
	before, head, _ := view.residentStamp(ws)
	writerPeerChange(t, peer, ws, 1)
	installs := 0
	hook := func() {
		installs++
		if installs == 1 {
			if _, err := peer.db.ExecContext(t.Context(), `INSERT INTO record_journal_coverage(workspace_key,phase,last_field,last_key) VALUES(?,0,'','')`, ws); err != nil {
				t.Fatal(err)
			}
		}
	}
	defer func() {
		if _, err := peer.db.ExecContext(t.Context(), `DELETE FROM record_journal_coverage WHERE workspace_key=?`, ws); err != nil {
			t.Error(err)
		}
	}()
	prev := residentReloadBeforeInstall.Swap(&hook)
	defer residentReloadBeforeInstall.Store(prev)
	var trace WorkspaceReloadTrace
	err := view.refreshDiscussionCreation(WithWorkspaceReloadTrace(t.Context(), &trace), ws)
	if !errors.Is(err, ErrRecordJournalCoverage) || installs != 1 || trace.FullAttempts != 0 || trace.DeltaAttempts != 1 {
		t.Fatalf("withdrawn coverage triggered recovery: %v installs=%d trace=%+v", err, installs, trace)
	}
	if stamp, applied, ok := view.residentStamp(ws); !ok || stamp != before || applied != head {
		t.Fatal("advanced after coverage was withdrawn")
	}
}

func TestDiscussionCreationRefreshTimestamp(t *testing.T) {
	f, issue := scaleIssuePersistenceFixture(t, []domain.Project{{ID: "p21-project", Name: "Before"}}, nil)
	ws := f.data.Workspace.URLKey
	if report, err := f.PrepareBoundedMetadata(t.Context()); err != nil || !report.Ready {
		t.Fatalf("prepare: %+v %v", report, err)
	}
	view := coldIncrementalReloadedView(t, f, ws)
	renameStoredProject(t, f.SQLiteStore, ws, issue.Project.ID, "Peer")
	var trace WorkspaceReloadTrace
	ctx := WithWorkspaceReloadTrace(ContextWithActor(scaleResourceOutputContext(t), f.data.Viewer), &trace)
	ctx, timestamps := view.WithMetadataTimestampInputs(ctx)
	const timestamp = "2026-12-20T09:00:00Z"
	input := domain.CommentCreateInput{Body: "timestamp"}
	callbacks := 0
	err := view.MutateIssueCommentCreation(ctx, ws, issue.ID, input, input, func(data *domain.Bootstrap) error {
		callbacks++
		if _, err := timestamps.ParseRFC3339(timestamp); err != nil {
			t.Fatal("unbound callback", err)
		}
		return ErrNoMutation
	})
	if err != nil || callbacks != 1 || trace.DeltaAttempts != 1 || trace.FullAttempts != 0 || trace.LockedReload != 0 {
		t.Fatalf("comment refresh err=%v callbacks=%d trace=%+v", err, callbacks, trace)
	}
	if _, err := timestamps.ParseRFC3339(timestamp); !errors.Is(err, ErrMetadataRecordQuery) {
		t.Fatal("timestamp binding outlived the callback", err)
	}
}
