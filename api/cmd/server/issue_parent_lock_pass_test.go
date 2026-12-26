package main

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// A batch that gives issues another parent locks the ancestors and the family
// in one pass. A sub-issue added before that pass is granted restarts the batch.
func TestIssueParentChangeLocksOnce(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	if config.Driver == "sqlite" {
		t.Skip("SQLite has no row locks: the transaction excludes other writers")
	}
	f := resourceAccessScaleFixture(t, openScaleServerTestStore(t, config))
	// The first server's batch holds its own write lock.
	peer := httptest.NewServer(newTestHandler(t, &server{store: openScaleServerTestStore(t, config), uploadPath: t.TempDir()}))
	t.Cleanup(peer.Close)
	workspace, team := f.data.Workspace.URLKey, f.data.Teams[0].ID
	createAt := func(host, title string, parent *domain.Issue) domain.Issue {
		t.Helper()
		input := map[string]any{"title": title, "teamId": team}
		if parent != nil {
			input["parentId"] = parent.ID
		}
		return authRequest[domain.Issue](t, f.admin, http.MethodPost, host+"/api/issue-records", input, workspace, http.StatusCreated)
	}
	create := func(title string, parent *domain.Issue) domain.Issue {
		t.Helper()
		return createAt(f.host.URL, title, parent)
	}
	root := create("Root", nil)
	old := create("Old parent", &root)
	child, sibling := create("Child", &old), create("Sibling", &old)
	below := create("Sub-issue", &child)
	target := create("New parent", nil)
	nephew := create("Sub-issue of the new parent", &target)
	family := []string{root.ID, old.ID, child.ID, sibling.ID, below.ID, target.ID, nephew.ID}

	for _, test := range []struct {
		name, parent string
		passes       int
		meanwhile    func()
	}{
		{"alone", target.ID, 1, func() {}},
		{"sub-issue added meanwhile", old.ID, 2, func() { family = append(family, createAt(peer.URL, "Added", &child).ID) }},
	} {
		t.Run(test.name, func(t *testing.T) {
			passes, first := 0, []string{}
			ctx := store.WithSQLStatementArgsObserverForTesting(t.Context(), func(query string, args []any) {
				if !strings.Contains(query, "FROM issue_records") || !strings.Contains(query, "FOR UPDATE") {
					return
				}
				ids := []string{}
				for _, arg := range args {
					if id, ok := arg.(string); ok && slices.Contains(family, id) {
						ids = append(ids, id)
					}
				}
				if strings.HasPrefix(query, "SELECT id,COALESCE(parent_id,'')") {
					if passes++; passes == 1 {
						test.meanwhile()
					}
					first = ids
					if !slices.IsSorted(ids) {
						t.Errorf("the pass is not sorted: %v", ids)
					}
					return
				}
				if strings.Contains(query, "parent_id=?") {
					t.Errorf("the family is locked in a second pass: %s", query)
				}
				for _, id := range ids {
					if !slices.Contains(first, id) {
						t.Errorf("%s is locked after the pass", id)
					}
				}
			})
			r := httptest.NewRequestWithContext(ctx, http.MethodPost, f.host.URL+"/api/issue-records/batch", strings.NewReader(`{"issueIds":["`+child.ID+`"],"update":{"parentId":"`+test.parent+`"}}`))
			r.Header.Set("X-Workspace-Key", workspace)
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("Origin", f.host.URL)
			for _, cookie := range f.admin.Jar.Cookies(r.URL) {
				r.AddCookie(cookie)
			}
			w := httptest.NewRecorder()
			f.host.Config.Handler.ServeHTTP(w, r)
			if w.Code != http.StatusOK || passes != test.passes {
				t.Fatalf("answer %d after %d passes, want %d: %s", w.Code, passes, test.passes, w.Body)
			}
			for _, id := range family {
				if !slices.Contains(first, id) {
					t.Errorf("the pass misses %s", id)
				}
			}
		})
	}
}

func TestBatchReparentRejectsDeepCycle(t *testing.T) {
	f := resourceAccessScaleFixture(t, openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t)))
	workspace := f.data.Workspace.URLKey
	var root, parent string
	for _, title := range []string{"Root", "Second", "Third", "Fourth", "Fifth"} {
		input := map[string]any{"title": title, "teamId": f.data.Teams[0].ID}
		if parent != "" {
			input["parentId"] = parent
		}
		parent = authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records", input, workspace, http.StatusCreated).ID
		if root == "" {
			root = parent
		}
	}
	result := authRequest[map[string]any](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records/batch", map[string]any{
		"issueIds": []string{root}, "update": map[string]string{"parentId": parent},
	}, workspace, http.StatusBadRequest)
	if message, _ := result["error"].(string); !strings.Contains(message, "cycle") {
		t.Fatalf("expected cycle error, got %v", result)
	}
}
