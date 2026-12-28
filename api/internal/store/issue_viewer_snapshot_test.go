package store

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
)

func TestIssueViewerSnapshotQueries(t *testing.T) {
	f, view, ws := coldIncrementalFixture(t)
	ctx, id := t.Context(), f.data.Workspace.ID
	member, _ := rotationMember(t, f, false)
	outsider := scaleUser(t, f.SQLiteStore)
	profile, err := f.authUserByID(ctx, member.ID)
	if err != nil {
		t.Fatal(err)
	}
	check := func(t *testing.T, ctx context.Context, pinned bool) {
		t.Helper()
		var statements []string
		traced := WithSQLStatementObserver(ctx, func(q string) {
			statements = append(statements, q)
		})
		user, membership, err := view.issueQueryViewer(traced, ws, id, member.ID)
		if err != nil || !reflect.DeepEqual(user, profile) || membership.Role != "member" || len(membership.Teams) != 1 {
			t.Fatalf("viewer match=%v membership=%+v err=%v", reflect.DeepEqual(user, profile), membership, err)
		}
		team := membership.Teams[0]
		if team.TeamID != f.data.Teams[0].ID || team.UserID != member.ID || team.Role != "member" {
			t.Fatalf("unexpected team membership %+v", team)
		}
		if view.dialect == "sqlite" {
			want := []string{"FROM workspace_memberships ", "FROM auth_users ", "FROM team_memberships "}
			if pinned {
				want = []string{"JOIN auth_users ", "FROM team_memberships "}
			}
			if len(statements) != len(want) {
				t.Fatalf("viewer statements=%d want=%d", len(statements), len(want))
			}
			for i, part := range want {
				if !strings.Contains(statements[i], part) || i == 0 && strings.Contains(statements[i], "team_memberships") {
					t.Fatalf("unexpected viewer statement %d: %s", i, statements[i])
				}
			}
		} else if len(statements) != 1 || !strings.Contains(statements[0], "FROM workspace_memberships ") ||
			!strings.Contains(statements[0], "JOIN auth_users ") || !strings.Contains(statements[0], "UNION ALL") ||
			!strings.Contains(statements[0], "FROM team_memberships ") {
			t.Fatalf("expected one profile and separate team rows: %v", statements)
		}
		if view.pinnedIssueViewer(ctx, ws, id) != pinned {
			t.Fatal("unexpected viewer snapshot binding")
		}
	}

	t.Run("unbound", func(t *testing.T) {
		check(t, ctx, false)
	})
	open := func(t *testing.T) *IssueReadSnapshot {
		t.Helper()
		read, err := view.BeginIssueReadSnapshot(ctx, ws)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(read.Close)
		return read
	}
	t.Run("pinned", func(t *testing.T) {
		read := open(t)
		check(t, read.Context(), true)
		if _, _, err := view.issueQueryViewer(read.Context(), ws, id, outsider.ID); !errors.Is(err, ErrAuthForbidden) {
			t.Fatalf("missing membership: %v", err)
		}
	})
	t.Run("replaced reader", func(t *testing.T) {
		read := open(t)
		pinned := read.Context()
		// Release the first connection before opening the replacement, even
		// on single-connection SQLite. Keep the original issue binding.
		if _, err := read.End(); err != nil {
			t.Fatal(err)
		}
		replacement := open(t)
		held := replacement.Context().Value(workspaceReadKey{}).(workspaceRead)
		check(t, context.WithValue(pinned, workspaceReadKey{}, held), false)
	})
	t.Run("suspended", func(t *testing.T) {
		if _, err := f.db.ExecContext(ctx, "UPDATE workspace_memberships SET status='suspended' WHERE workspace_id=? AND user_id=?", id, member.ID); err != nil {
			t.Fatal(err)
		}
		read := open(t)
		if _, _, err := view.issueQueryViewer(read.Context(), ws, id, member.ID); !errors.Is(err, ErrAuthForbidden) {
			t.Fatalf("suspended membership: %v", err)
		}
	})
}
