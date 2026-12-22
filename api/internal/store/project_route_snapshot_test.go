package store

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestProjectRouteSnapshotStamp(t *testing.T) {
	f, view, ws := coldIncrementalFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	user := f.data.Viewer.ID
	before := view.MetadataWorkUsedForTesting()
	open := func() *IssueReadSnapshot {
		t.Helper()
		read, err := view.BeginIssueReadSnapshot(ctx, ws)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(read.Close)
		return read
	}
	read := open()
	pinned := read.Context()
	original := pinned.Value(issueRecordSQLSnapshotKey{}).(issueReadBinding)
	check := func(in context.Context, want *IssueReadSnapshot, queries int) {
		t.Helper()
		stamps := 0
		observed := WithSQLStatementObserver(in, func(q string) {
			if strings.Contains(q, "workspace_cache_revisions") && strings.Contains(q, "workspace_authz_epochs") {
				stamps++
			}
		})
		point, allowed, err := view.BeginProjectRouteAuthorization(observed, ws, user, nil, "ci-project-03", false)
		if point != nil {
			defer point.Close()
		}
		if err != nil || point == nil || !allowed {
			t.Fatalf("project grant=%v err=%v", allowed, err)
		}
		binding := want.Context().Value(issueRecordSQLSnapshotKey{}).(issueReadBinding)
		if point.policy.stamp != binding.stamp || point.policy.epoch != want.epoch || stamps != queries {
			t.Fatalf("stamp match=%t epoch match=%t version queries=%d want=%d", point.policy.stamp == binding.stamp, point.policy.epoch == want.epoch, stamps, queries)
		}
	}
	check(pinned, read, 0)
	altered := original
	altered.stamp.revision++
	check(context.WithValue(pinned, issueRecordSQLSnapshotKey{}, altered), read, 1)
	check(context.WithValue(pinned, issueRecordSQLSnapshotKey{}, nil), read, 1)
	expired, stop := context.WithCancel(pinned)
	stop()
	if point, allowed, err := view.BeginProjectRouteAuthorization(expired, ws, user, nil, "ci-project-03", false); point != nil || allowed || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled project grant=%v err=%v", allowed, err)
	}
	if _, err := read.End(); err != nil {
		t.Fatal(err)
	}
	read.Close()
	if _, err := f.db.ExecContext(ctx, "UPDATE workspace_authz_epochs SET epoch=epoch+1 WHERE workspace_id=?", f.data.Workspace.ID); err != nil {
		t.Fatal(err)
	}
	if err := read.Validate(); !errors.Is(err, ErrResourceAccessChanged) {
		t.Fatalf("live epoch changed: %v", err)
	}
	next := open()
	if next.epoch == read.epoch {
		t.Fatal("expected a new authorization epoch")
	}
	// Even when the workspace and metadata stamp match, the old context
	// cannot supply its epoch to a replacement transaction.
	replaced := context.WithValue(pinned, workspaceReadKey{}, next.Context().Value(workspaceReadKey{}))
	check(replaced, next, 1)
	check(next.Context(), next, 0)
	next.Close()
	if got := view.MetadataWorkUsedForTesting(); got != before {
		t.Fatalf("retained work %d, want %d", got, before)
	}
}
