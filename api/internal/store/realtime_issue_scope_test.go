package store

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

func TestRealtimeIssueScopeRead(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, ws := t.Context(), f.data.Workspace.URLKey
	simple, shared := labelBurstIssue(f, 0), labelBurstIssue(f, 1)
	child, related := labelBurstIssue(f, 2), labelBurstIssue(f, 3)
	shared.Permissions = []domain.IssuePermission{
		{SubjectType: "user", SubjectID: "first", Role: "viewer"},
		{SubjectType: "user", SubjectID: "second", Role: "editor"},
	}
	child.ParentID = &shared.ID
	related.SuggestedRelatedIDs = []string{shared.ID}
	if err := f.ImportIssues(ctx, ws, []domain.Issue{simple, shared, child, related}); err != nil {
		t.Fatal(err)
	}
	v, err := f.RealtimeSourceVersion(ctx, ws)
	if err != nil {
		t.Fatal(err)
	}
	// A repeated ID takes the original batch path but hydrates only once.
	// Its source (including the scope charge) must match the point read.
	read := func(t *testing.T, store *SQLiteStore, ctx context.Context, v EventSourceVersion, ids ...string) (*RealtimeIssueSource, int, int) {
		t.Helper()
		var total, joins int
		ctx = WithSQLStatementObserver(ctx, func(q string) {
			total++
			if strings.Contains(q, "LEFT JOIN issue_permission_records") {
				joins++
			}
		})
		source, err := store.ReadRealtimeIssueSource(ctx, ws, ids, v)
		if err != nil {
			t.Fatal(err)
		}
		return source, total, joins
	}
	checkSimple := func(t *testing.T, store *SQLiteStore, ctx context.Context, version EventSourceVersion, wantQueries int) {
		t.Helper()
		point, count, joins := read(t, store, ctx, version, simple.ID)
		batch, baseline, original := read(t, store, ctx, version, simple.ID, simple.ID)
		if !reflect.DeepEqual(point, batch) || point.AuthorizationFingerprint() != batch.AuthorizationFingerprint() || point.scopes[simple.ID].team != simple.Team.ID {
			t.Fatal("single issue scope, authorization or byte cost changed")
		}
		if count != wantQueries || count+1 != baseline || joins != 0 || original != 1 {
			t.Errorf("point queries=%d joins=%d, batch queries=%d joins=%d, want one fewer scope query", count, joins, baseline, original)
		}
	}
	t.Run("live", func(t *testing.T) {
		checkSimple(t, f.SQLiteStore, ctx, v, 3) // body with scope, references, live revision
	})
	t.Run("pinned", func(t *testing.T) {
		view := prepareLabelBurstView(t, f)
		snapshot, err := view.BeginIssueReadSnapshot(ctx, ws)
		if err != nil {
			t.Fatal(err)
		}
		defer snapshot.Close()
		pinned, access, err := view.ResolveSyncChangesAccess(snapshot.Context(), ws, f.data.Viewer.ID, nil)
		if err != nil {
			t.Fatal(err)
		}
		version := access.SourceVersion()
		checkSimple(t, view, pinned, version, 2)
		version.Issues++
		if src, err := view.ReadRealtimeIssueSource(pinned, ws, []string{simple.ID}, version); src != nil || !errors.Is(err, ErrPeerSnapshotRequired) {
			t.Fatalf("wrong pinned version accepted, err=%v", err)
		}
	})
	t.Run("fallback", func(t *testing.T) {
		for _, id := range []string{shared.ID, child.ID, related.ID, strings.ToUpper(simple.ID), "missing"} {
			source, _, joins := read(t, f.SQLiteStore, ctx, v, id)
			if joins == 0 {
				t.Fatal("missing original scope lookup")
			}
			if id != shared.ID && id != child.ID && id != related.ID {
				if source.Visible(IssueRecordQuery{Workspace: ws}, id) {
					t.Fatal("noncanonical or absent ID acquired a scope")
				}
				continue
			}
			if len(source.scopes[shared.ID].grants) != 2 {
				t.Fatal("lost grants on the issue, ancestor or related issue")
			}
			for _, user := range []string{"first", "second", "outside"} {
				q := IssueRecordQuery{Workspace: ws, Access: &IssueRecordAccess{UserID: user}}
				if source.Visible(q, id) != (user != "outside" && id != related.ID) {
					t.Fatal("direct, inherited or unrelated visibility changed")
				}
			}
		}
	})
	t.Run("write after body", func(t *testing.T) {
		// Commit between the issue SELECT and its first reference lookup.
		changed := false
		traced := WithSQLStatementObserver(ctx, func(q string) {
			if !changed && strings.Contains(q, "FROM workspace_metadata_records") {
				changed = true
				edit := simple
				edit.Version++
				edit.Priority++
				if err := f.ImportIssues(ctx, ws, []domain.Issue{edit}); err != nil {
					t.Fatal(err)
				}
			}
		})
		source, err := f.ReadRealtimeIssueSource(traced, ws, []string{simple.ID}, v)
		if !changed || source != nil || !errors.Is(err, ErrAuthForbidden) {
			t.Fatalf("source survived concurrent write, changed=%v err=%v", changed, err)
		}
	})
}

func TestRealtimeIssueScopeBytes(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, ws := t.Context(), f.data.Workspace.URLKey
	issue := labelBurstIssue(f, 0)
	if (len(issue.ID)+len(issue.Team.ID))%2 != 0 {
		issue.ID += "x"
	}
	charge := len(issue.ID) + len(issue.Team.ID) + 256
	issue.Description = "x"
	raw, err := issueRecordDetail(issue)
	if err != nil {
		t.Fatal(err)
	}
	issue.Description += strings.Repeat("x", ((2<<20)-charge-512)/2-len(raw))
	for extra := range 2 {
		if err := f.ImportIssues(ctx, ws, []domain.Issue{issue}); err != nil {
			t.Fatal(err)
		}
		v, err := f.RealtimeSourceVersion(ctx, ws)
		if err != nil {
			t.Fatal(err)
		}
		source, err := f.ReadRealtimeIssueSource(ctx, ws, []string{issue.ID}, v)
		if extra == 0 {
			if err != nil || source.Bytes() != 2<<20 {
				t.Fatalf("exact scope budget rejected or mischarged, err=%v", err)
			}
		} else if source != nil || !errors.Is(err, ErrEventSourceBudget) {
			t.Fatalf("scope charge escaped the byte limit, err=%v", err)
		}
		issue.Description += "x"
		issue.Version++
	}
}
