package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func TestCommentDeletionOwnAndForeign(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo := openScaleServerTestStore(t, config)
	f := apiKeyScopeFixture(t, repo)
	db := replayLimitDB(t, &scaleDatabase{config: config, repo: repo})
	defer db.Close()
	member, _ := resourceAccessScaleJoin(t, f, "Author", idgen.New("author-")+"@example.test", "member", "scope-public")
	ws := f.data.Workspace.URLKey
	issue := authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records",
		map[string]string{"title": "Discussion", "teamId": "scope-public"}, ws, http.StatusCreated)
	for _, family := range []string{"issue-records", "issues"} {
		t.Run(family, func(t *testing.T) {
			url := f.host.URL + "/api/" + family + "/" + issue.ID + "/comments"
			root := authRequest[domain.Comment](t, member, http.MethodPost, url, map[string]string{"body": "Root"}, ws, http.StatusCreated)
			reply := authRequest[domain.Comment](t, f.admin, http.MethodPost, url, map[string]string{"body": "Reply", "parentId": root.ID}, ws, http.StatusCreated)
			sub := authRequest[domain.ThreadSubscription](t, f.admin, http.MethodPut, url+"/"+reply.ID+"/subscription", map[string]string{"state": "muted"}, ws, http.StatusOK)
			if sub.CommentID != root.ID || sub.ID == "" {
				t.Fatal("subscription did not select the root")
			}
			check := func(comments, subscriptions int) {
				t.Helper()
				var c, s int
				if err := db.QueryRow("SELECT COUNT(*) FROM workspace_content_records WHERE workspace_key=? AND kind='comment' AND resource_id=? AND id IN (?,?)", ws, issue.ID, root.ID, reply.ID).Scan(&c); err != nil {
					t.Fatal(err)
				}
				if err := db.QueryRow("SELECT COUNT(*) FROM workspace_metadata_records WHERE workspace_key=? AND field='threadSubscriptions' AND record_key=?", ws, sub.ID).Scan(&s); err != nil {
					t.Fatal(err)
				}
				if c != comments || s != subscriptions {
					t.Fatalf("comments=%d subscriptions=%d, want %d and %d", c, s, comments, subscriptions)
				}
			}
			remove := func(id string, status int) {
				t.Helper()
				writer := false
				ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
					if strings.Contains(q, "_flowCollections") && strings.HasSuffix(q, " FROM workspace_states WHERE workspace_key=?") {
						writer = true
					}
					if strings.Contains(q, "kind='notification' AND resource_id=? AND status='unread'") {
						t.Error("delete read the issue inbox")
					}
				})
				r := httptest.NewRequestWithContext(ctx, http.MethodDelete, url+"/"+id, nil)
				r.Header.Set("X-Workspace-Key", ws)
				for _, cookie := range member.Jar.Cookies(r.URL) {
					r.AddCookie(cookie)
				}
				w := httptest.NewRecorder()
				f.host.Config.Handler.ServeHTTP(w, r)
				if w.Code != status || status == http.StatusNoContent && !writer {
					t.Fatalf("delete status=%d want=%d record writer=%t", w.Code, status, writer)
				}
			}
			remove(reply.ID, http.StatusForbidden)
			check(2, 1)
			remove(root.ID, http.StatusNoContent)
			remove(root.ID, http.StatusNotFound)
			check(0, 0)
		})
	}
}
