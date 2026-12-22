package store

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestIssueCommentCreationKeepsInstalledMetadata(t *testing.T) {
	f, issue := scaleIssuePersistenceFixture(t, []domain.Project{{ID: "p21-project", Name: "Selected"}}, nil)
	workspace, actor := f.data.Workspace.URLKey, f.data.Viewer
	if report, err := f.PrepareBoundedMetadata(t.Context()); err != nil || !report.Ready {
		t.Fatalf("prepare bounded metadata: %+v, %v", report, err)
	}
	view := coldIncrementalReloadedView(t, f, workspace)
	// Keep the old generation alive across the write. With no other writers,
	// a different source means we installed a redundant metadata image.
	before, err := view.retainMetadataLogicalSource(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer before.Release()
	base, err := readMetadataStamp(t.Context(), view.db, workspace)
	if err != nil || before.Stamp() != base || before.behind.Load() {
		t.Fatalf("expected current metadata: installed=%v base=%v err=%v", before.Stamp(), base, err)
	}
	head, err := view.WorkspaceChangeHead(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	var hooks []domain.DomainEvent
	var realtime []domain.RealtimeEvent
	view.SetWebhookSink(func(_ string, event domain.DomainEvent) { hooks = append(hooks, event) })
	view.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) { realtime = append(realtime, event) })
	const id = "comment_content_only"
	input := domain.CommentCreateInput{Body: "Content only"}
	payload := map[string]string{"commentId": id, "body": input.Body}
	ctx := ContextWithActor(scaleResourceOutputContext(t), actor)
	var calls, locked int
	err = view.MutateIssueCommentCreation(ctx, workspace, issue.ID, input, payload, func(data *domain.Bootstrap) error {
		calls++
		if view.writeMu.TryLock() {
			view.writeMu.Unlock()
		} else {
			locked++
		}
		data.Comments[issue.ID] = append(data.Comments[issue.ID], domain.Comment{
			ID: id, Version: 1, Body: input.Body, User: data.Viewer, CreatedAt: time.Now().UTC(),
		})
		return nil
	})
	if err != nil || calls != 1 {
		t.Fatalf("comment creation ran %d callbacks: %v", calls, err)
	}
	t.Logf("callbacks under writeMu: %d/%d", locked, calls)
	checkDiscussionWriterCommit(t, view, workspace, head, hooks, realtime, "comment.created", issue.ID, actor.ID, []string{"comment.created"})
	var count int
	err = view.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM workspace_content_records
		WHERE workspace_key=? AND kind='comment' AND resource_id=? AND id=?`, workspace, issue.ID, id).Scan(&count)
	if err != nil || count != 1 {
		t.Fatalf("stored comments=%d: %v", count, err)
	}
	after, err := view.retainMetadataLogicalSource(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer after.Release()
	if after != before || after.Stamp() != base || after.behind.Load() {
		t.Fatalf("content-only comment replaced or invalidated metadata: replaced=%t base=%v after=%v behind=%t",
			after != before, base, after.Stamp(), after.behind.Load())
	}
}

func TestIssueCommentCreationPostCommitUnlock(t *testing.T) {
	f, issue := scaleIssuePersistenceFixture(t, []domain.Project{{ID: "p21-project", Name: "Selected"}}, nil)
	workspace, actor := f.data.Workspace.URLKey, f.data.Viewer
	if report, err := f.PrepareBoundedMetadata(t.Context()); err != nil || !report.Ready {
		t.Fatalf("prepare bounded metadata: %+v, %v", report, err)
	}
	view := coldIncrementalReloadedView(t, f, workspace)
	head, err := view.WorkspaceChangeHead(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(ContextWithActor(scaleResourceOutputContext(t), actor))
	defer cancel()
	var order, locked []string
	checkUnlocked := func(stage string) {
		if view.writeMu.TryLock() {
			view.writeMu.Unlock()
		} else {
			locked = append(locked, stage)
		}
	}
	var attempts, calls, numberingSQL int
	var committed *sqlTx
	ctx = WithSQLStatementObserver(ctx, func(string) {
		if committed != nil {
			numberingSQL++
			checkUnlocked("numbering SQL")
		}
	})
	// Fail once before SQL commit, then cancel the request immediately after
	// the real commit. Only the first failure can run the callback again.
	previous := f.db.commitHooks.Load()
	defer f.db.commitHooks.Store(previous)
	f.db.commitHooks.Store(&commitHooks{
		beforeCommit: func(tx *sqlTx) {
			if tx.writtenBytes == 0 {
				return
			}
			attempts++
			if attempts == 1 {
				tx.writeErr = ErrConcurrentWrite
			}
		},
		afterCommit: func(tx *sqlTx) {
			if tx.writtenBytes == 0 {
				return
			}
			order = append(order, "commit")
			committed = tx
			cancel()
		},
		afterSequence: func(tx *sqlTx) {
			if tx == committed {
				committed = nil
				order = append(order, "sequence")
				checkUnlocked("sequence")
			}
		},
	})
	var hooks []domain.DomainEvent
	var realtime []domain.RealtimeEvent
	view.SetWebhookSink(func(_ string, event domain.DomainEvent) {
		order = append(order, "webhook")
		checkUnlocked("webhook")
		hooks = append(hooks, event)
	})
	capture := func(_ string, event domain.RealtimeEvent) {
		order = append(order, event.Type)
		checkUnlocked(event.Type)
		realtime = append(realtime, event)
	}
	// The SQL owner sends notification signals. The bounded view publishes
	// the primary comment event.
	f.SetRealtimeSink(capture)
	defer f.SetRealtimeSink(nil)
	view.SetRealtimeSink(capture)
	const id = "comment_after_commit"
	input := domain.CommentCreateInput{Body: "Commit and cancel"}
	payload := map[string]string{"commentId": id, "body": input.Body}
	err = view.MutateIssueCommentCreation(ctx, workspace, issue.ID, input, payload, func(data *domain.Bootstrap) error {
		calls++
		now := time.Now().UTC()
		data.Comments[issue.ID] = append(data.Comments[issue.ID], domain.Comment{
			ID: id, Version: 1, Body: input.Body, User: data.Viewer, CreatedAt: now,
		})
		data.Notifications = append(data.Notifications, domain.Notification{
			ID: "notification_after_commit", RecipientID: issue.Creator.ID, IssueID: issue.ID, CommentID: id,
			Actor: data.Viewer, Type: "comment", OccurrenceCount: 1, CreatedAt: now, UpdatedAt: now,
		})
		return nil
	})
	f.db.commitHooks.Store(previous)
	if err != nil || calls != 2 || attempts != 2 || ctx.Err() != context.Canceled {
		t.Fatalf("callbacks=%d attempts=%d cancellation=%v err=%v", calls, attempts, ctx.Err(), err)
	}
	want := []string{"commit", "sequence", "notification.created", "webhook", "comment.created"}
	if !slices.Equal(order, want) {
		t.Fatalf("publication order %v, want %v", order, want)
	}
	checkDiscussionWriterCommit(t, view, workspace, head, hooks, realtime, "comment.created", issue.ID, actor.ID, []string{"notification.created", "comment.created"})
	if view.dialect != "sqlite" && numberingSQL == 0 {
		t.Error("did not observe post-commit numbering SQL")
	}
	if len(locked) != 0 {
		t.Fatalf("post-commit work under writeMu: %v (numbering statements=%d)", locked, numberingSQL)
	}
}

func TestIssueCommentCreationCommitStampGuard(t *testing.T) {
	f, issue := scaleIssuePersistenceFixture(t, []domain.Project{{ID: "p21-project", Name: "Selected"}}, nil)
	workspace := f.data.Workspace.URLKey
	if report, err := f.PrepareBoundedMetadata(t.Context()); err != nil || !report.Ready {
		t.Fatalf("prepare bounded metadata: %+v, %v", report, err)
	}
	view := coldIncrementalReloadedView(t, f, workspace)
	before := businessRows(t, view, workspace, issue.ID)
	events := eventIDs(t, view, workspace)
	base, err := readMetadataStamp(t.Context(), view.db, workspace)
	if err != nil {
		t.Fatal(err)
	}
	previous := f.db.commitHooks.Load()
	defer f.db.commitHooks.Store(previous)
	var attempts, calls, published int
	f.db.commitHooks.Store(&commitHooks{beforeCommit: func(tx *sqlTx) {
		if tx.writtenBytes == 0 {
			return
		}
		attempts++
		// Advance the stored revision before Commit samples its own queued
		// changes. The final stamp check must reject the mismatch, even on
		// single-writer SQLite. The extra revision rolls back with the attempt.
		tx.queueCacheRevision(workspace, cacheKindMetadata)
		tx.writeErr = tx.flushCacheRevisions()
	}})
	view.SetWebhookSink(func(string, domain.DomainEvent) { published++ })
	view.SetRealtimeSink(func(string, domain.RealtimeEvent) { published++ })
	input := domain.CommentCreateInput{Body: "Must roll back"}
	ctx := ContextWithActor(scaleResourceOutputContext(t), f.data.Viewer)
	err = view.MutateIssueCommentCreation(ctx, workspace, issue.ID, input, input, func(data *domain.Bootstrap) error {
		calls++
		if calls > 1 {
			return ErrIssueQuery
		}
		data.Comments[issue.ID] = append(data.Comments[issue.ID], domain.Comment{
			ID: "comment_conflict", Version: 1, Body: input.Body, User: data.Viewer, CreatedAt: time.Now().UTC(),
		})
		return nil
	})
	f.db.commitHooks.Store(previous)
	if !errors.Is(err, ErrIssueQuery) || calls != 2 || attempts != 1 || published != 0 {
		t.Fatalf("callbacks=%d attempted commits=%d publications=%d err=%v", calls, attempts, published, err)
	}
	after, err := readMetadataStamp(t.Context(), view.db, workspace)
	if err != nil || after != base || len(newEvents(t, view, workspace, events)) != 0 ||
		!reflect.DeepEqual(before, businessRows(t, view, workspace, issue.ID)) {
		t.Fatalf("rejected comment changed the stored workspace: before=%v after=%v err=%v", base, after, err)
	}
}
