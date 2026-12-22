package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

// A tool edits an issue whose team its caller belongs to. A grant on the issue
// or on one of its parents decides before the membership does, so a viewer
// grant on the grandparent leaves the caller only reading. That grant, or a
// move below such a grandparent, happens on another server between the tool's
// check and the commit. The edit is refused and stores nothing, or the change
// waits until the edit is committed.
func TestToolIssueEditKeepsInheritedAccess(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo := openScaleServerTestStore(t, config)
	f := resourceAccessScaleFixture(t, repo)
	peer := httptest.NewServer(newTestHandler(t, &server{store: openScaleServerTestStore(t, config), uploadPath: t.TempDir()}))
	t.Cleanup(peer.Close)
	workspace := f.data.Workspace.URLKey
	team := createReferenceTeam(t, f, "INH", true)
	client, member := resourceAccessScaleJoin(t, f, "Tool user", idgen.New("inherited-access-")+"@example.test", "member", team.ID)
	token := authRequest[struct{ Secret string }](t, client, http.MethodPost, f.host.URL+"/api/api-keys",
		map[string]any{"name": "Inherited access", "scopes": []string{"read", "write"}}, workspace, http.StatusCreated).Secret
	database := &scaleDatabase{config: config}
	t.Cleanup(func() {
		if database.reader != nil {
			_ = database.reader.Close()
		}
	})
	create := func(t *testing.T, title string, parent *domain.Issue) domain.Issue {
		t.Helper()
		input := map[string]any{"title": title, "teamId": team.ID}
		if parent != nil {
			input["parentId"] = parent.ID
		}
		return authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records", input, workspace, http.StatusCreated)
	}
	restrict := func(t *testing.T, issue domain.Issue) {
		t.Helper()
		authRequest[[]domain.IssuePermission](t, f.admin, http.MethodPut, peer.URL+"/api/issues/"+issue.ID+"/permissions",
			map[string]any{"permissions": []map[string]string{{"subjectType": "user", "subjectId": member.ID, "role": "viewer"}}}, workspace, http.StatusOK)
	}
	edit := func(ctx context.Context, t *testing.T, issue, title string) (refused bool, answer map[string]any) {
		t.Helper()
		answer = callMCPReceipt(t, ctx, f.host.Config.Handler, token, "", "save_issue", map[string]any{"id": issue, "title": title})
		result, _ := answer["result"].(map[string]any)
		return result == nil || result["isError"] == true, answer
	}
	role := func(query string) bool {
		return strings.HasPrefix(query, "SELECT role,status FROM workspace_memberships WHERE workspace_id=")
	}
	lock := func(query string) bool {
		return strings.Contains(query, "FROM issue_records") && strings.Contains(query, "FOR UPDATE")
	}
	viewOnly := func(t *testing.T, root, _, _, _ domain.Issue) { restrict(t, root) }
	move := func(t *testing.T, issue, parent domain.Issue) {
		authRequest[domain.Issue](t, f.admin, http.MethodPatch, peer.URL+"/api/issue-records/"+issue.ID, map[string]any{"parentId": parent.ID}, workspace, http.StatusOK)
	}
	for _, test := range []struct {
		name   string
		locks  bool // Change just before the first row lock, else before the transaction.
		change func(t *testing.T, root, middle, child, other domain.Issue)
	}{
		{"unchanged", false, func(*testing.T, domain.Issue, domain.Issue, domain.Issue, domain.Issue) {}},
		{"grandparent restricted after the check", false, viewOnly},
		{"grandparent restricted before the lock", true, viewOnly},
		{"parent moved before the lock", true, func(t *testing.T, _, middle, _, other domain.Issue) { move(t, middle, other) }},
		{"issue moved before the lock", true, func(t *testing.T, _, _, child, other domain.Issue) { move(t, child, other) }},
	} {
		t.Run(test.name, func(t *testing.T) {
			if test.locks && config.Driver == "sqlite" {
				t.Skip("SQLite has no row locks: the transaction excludes other writers")
			}
			root, other := create(t, "Shared root", nil), create(t, "Other root", nil)
			middle := create(t, "Parent", &root)
			child := create(t, "Before", &middle)
			restrict(t, other)
			// The writer reads the caller's role last before its transaction.
			reads := 0
			if refused, answer := edit(store.WithSQLStatementObserver(t.Context(), func(query string) {
				if role(query) {
					reads++
				}
			}), t, child.ID, "Allowed"); refused || reads == 0 {
				t.Fatalf("edit of a team member after %d role reads: %v", reads, answer)
			}
			changed := false
			ctx := store.WithSQLStatementObserver(t.Context(), func(query string) {
				if role(query) {
					reads--
				}
				if !changed && (test.locks && lock(query) || !test.locks && reads == 0) {
					changed = true
					test.change(t, root, middle, child, other)
				}
			})
			refused, answer := edit(ctx, t, child.ID, "After")
			stored, err := repo.IssueRecord(t.Context(), workspace, child.ID)
			if err != nil || !changed {
				t.Fatalf("changed %t: %v", changed, err)
			}
			if strings.Contains(string(mustJSON(t, answer)), "don't have permission to edit") {
				t.Fatal("the edit was refused before the writer checked the parents")
			}
			if want := test.name != "unchanged"; refused != want || (stored.Title == "After") == want {
				t.Fatalf("refused %t, stored title %q: %v", refused, stored.Title, answer)
			}
		})
	}
	// Once the callback has checked the grants, the parents stay locked.
	t.Run("grandparent restricted before the commit", func(t *testing.T) {
		if config.Driver == "sqlite" {
			t.Skip("SQLite has no row locks: the transaction excludes other writers")
		}
		root := create(t, "Shared root", nil)
		middle := create(t, "Parent", &root)
		child := create(t, "Before", &middle)
		waits, kind := "SELECT COUNT(*) FROM performance_schema.data_lock_waits WHERE ENGINE=?", "INNODB"
		if strings.HasPrefix(config.Driver, "postgres") {
			waits, kind = "SELECT COUNT(*) FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type=?", "Lock"
		}
		waiting := func() (count int) {
			rows := database.query(t, waits, kind)
			defer rows.Close()
			for rows.Next() {
				if err := rows.Scan(&count); err != nil {
					t.Fatal(err)
				}
			}
			return count
		}
		restricted, started := make(chan struct{}), false
		ctx := store.WithSQLStatementObserver(t.Context(), func(query string) {
			if started || !strings.HasPrefix(query, "UPDATE issue_records") && !strings.HasPrefix(query, "INSERT INTO issue_records") {
				return
			}
			started = true
			go func() {
				defer close(restricted)
				restrict(t, root)
			}()
			for deadline := time.Now().Add(20 * time.Second); waiting() == 0; time.Sleep(10 * time.Millisecond) {
				select {
				case <-restricted:
					t.Error("the grandparent was restricted between the check and the commit")
					return
				default:
				}
				if time.Now().After(deadline) {
					t.Error("the restriction never reached a lock")
					return
				}
			}
		})
		refused, answer := edit(ctx, t, child.ID, "During")
		if !started || refused {
			t.Fatalf("the edit that came first: started %t: %v", started, answer)
		}
		<-restricted
		if refused, answer := edit(t.Context(), t, child.ID, "Too late"); !refused {
			t.Fatalf("edit below a restricted grandparent: %v", answer)
		}
		if stored, err := repo.IssueRecord(t.Context(), workspace, child.ID); err != nil || stored.Title != "During" {
			t.Fatalf("stored title %q: %v", stored.Title, err)
		}
	})
}
