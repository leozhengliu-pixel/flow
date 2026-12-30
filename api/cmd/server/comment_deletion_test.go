package main

import (
	"encoding/json"
	"maps"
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
	f := resourceAccessScaleFixture(t, repo)
	team := f.data.Teams[0].ID
	db := replayLimitDB(t, &scaleDatabase{config: config, repo: repo})
	defer db.Close()
	member, _ := resourceAccessScaleJoin(t, f, "Author", idgen.New("author-")+"@example.test", "member", team)
	ws := f.data.Workspace.URLKey
	issue := authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records",
		map[string]string{"title": "Discussion", "teamId": team}, ws, http.StatusCreated)
	key := authRequest[struct{ Secret string }](t, member, http.MethodPost, f.host.URL+"/api/api-keys",
		map[string]any{"name": "Discussion", "scopes": []string{"read", "write"}}, ws, http.StatusCreated)
	for _, tc := range []struct {
		name, family, ref string
		bearer            bool
	}{
		{"issue-records", "issue-records", issue.ID, false},
		{"issues", "issues", issue.ID, false},
		{"key", "issue-records", issue.ID, true},
		{"identifier", "issue-records", issue.Identifier, false},
		{"key and identifier", "issue-records", issue.Identifier, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ordinary := tc.bearer || tc.ref != issue.ID
			url := f.host.URL + "/api/" + tc.family + "/" + tc.ref + "/comments"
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
				holds := commentAuthorityDiscussionHolds()
				writer := false
				ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
					if status != http.StatusNoContent && strings.HasPrefix(q, "SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='threadSubscriptions'") {
						t.Error("refused or repeated delete read thread subscriptions")
					}
					if strings.Contains(q, "_flowCollections") && strings.HasSuffix(q, " FROM workspace_states WHERE workspace_key=?") {
						writer = true
					}
					if strings.Contains(q, "kind='notification' AND resource_id=? AND status='unread'") {
						t.Error("delete read the issue inbox")
					}
				})
				r := httptest.NewRequestWithContext(ctx, http.MethodDelete, url+"/"+id, nil)
				r.Header.Set("X-Workspace-Key", ws)
				if tc.bearer {
					r.Header.Set("Authorization", "Bearer "+key.Secret)
				} else {
					for _, cookie := range member.Jar.Cookies(r.URL) {
						r.AddCookie(cookie)
					}
				}
				w := httptest.NewRecorder()
				f.host.Config.Handler.ServeHTTP(w, r)
				delta := commentAuthorityDiscussionHolds() - holds
				wantOrdinary := ordinary && status == http.StatusNoContent
				if w.Code != status || (delta > 0) != wantOrdinary || !ordinary && status == http.StatusNoContent && !writer {
					t.Fatalf("delete status=%d want=%d record writer=%t ordinary holds=%d", w.Code, status, writer, delta)
				}
			}
			remove(reply.ID, http.StatusForbidden)
			check(2, 1)
			remove(root.ID, http.StatusNoContent)
			if ordinary {
				// The installed resource gate refuses a missing comment.
				remove(root.ID, http.StatusForbidden)
			} else {
				remove(root.ID, http.StatusNotFound)
			}
			check(0, 0)
			other := authRequest[domain.Comment](t, member, http.MethodPost, url, map[string]string{"body": "Another root"}, ws, http.StatusCreated)
			authRequest[any](t, f.admin, http.MethodDelete, url+"/"+other.ID, nil, ws, http.StatusNoContent)
		})
	}
	t.Run("notifications", func(t *testing.T) {
		join := func() domain.User {
			_, user := resourceAccessScaleJoin(t, f, "Morgan", idgen.New("reader-")+"@example.test", "member", team)
			return user
		}
		a, b := join(), join()
		url := f.host.URL + "/api/issue-records/" + issue.ID + "/comments"
		root := authRequest[domain.Comment](t, member, http.MethodPost, url, map[string]string{"body": "Original"}, ws, http.StatusCreated)
		if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.discussion_readers", "", nil, func(data *domain.Bootstrap) error {
			target, err := issueByID(data, issue.ID)
			if err != nil {
				return err
			}
			data.Users = append(data.Users, domain.User{ID: "erased", Deleted: true})
			target.SubscriberIDs = []string{f.data.Viewer.ID, "erased"}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		read := func() map[string]int {
			t.Helper()
			counts := map[string]int{}
			rows, err := db.Query("SELECT data FROM workspace_content_records WHERE workspace_key=? AND resource_id=? AND kind='notification'", ws, issue.ID)
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			for rows.Next() {
				var raw []byte
				var n domain.Notification
				if err := rows.Scan(&raw); err != nil {
					t.Fatal(err)
				}
				if err := json.Unmarshal(raw, &n); err != nil {
					t.Fatal(err)
				}
				counts[n.RecipientID+"/"+n.Category] += n.OccurrenceCount
			}
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
			return counts
		}
		want := read()
		check := func(method, suffix string, body any, recipients ...string) {
			t.Helper()
			authRequest[domain.Comment](t, member, method, url+"/"+root.ID+suffix, body, ws, http.StatusOK)
			for _, recipient := range recipients {
				want[recipient]++
			}
			if got := read(); !maps.Equal(got, want) {
				t.Fatalf("notification counts %v, want %v", got, want)
			}
		}
		check(http.MethodPatch, "", map[string]string{"body": "Hello @Morgan"}, a.ID+"/mentions", b.ID+"/mentions")
		check(http.MethodPatch, "", map[string]bool{"resolved": true}, a.ID+"/mentions", b.ID+"/mentions", f.data.Viewer.ID+"/comments")
		check(http.MethodPost, "/reactions", map[string]string{"emoji": "like"})
		// Address the same row through the ordinary writer and compare the
		// committed increments, including merges into the existing groups.
		url = f.host.URL + "/api/issue-records/" + issue.Identifier + "/comments"
		check(http.MethodPatch, "", map[string]string{"body": "Again @Morgan"}, a.ID+"/mentions", b.ID+"/mentions")
		check(http.MethodPatch, "", map[string]bool{"resolved": false}, a.ID+"/mentions", b.ID+"/mentions", f.data.Viewer.ID+"/comments")
		check(http.MethodPost, "/reactions", map[string]string{"emoji": "like"})
		check(http.MethodPatch, "", map[string]string{"body": "Plain"})
	})
}
