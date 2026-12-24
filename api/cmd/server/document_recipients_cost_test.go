package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// Exercise both requests on a fresh document so that each edit starts
// a revision and each subscriber receives both notices.
func TestDocumentRecipientsCostMeasured(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	const people = 200
	reader := scaleDatabase{config: platformDatabaseFixtureScaleDatabaseConfig(t), repo: f.repository}
	db := reader.sqlDB(t)
	t.Cleanup(func() { _ = db.Close() })
	// Both servers are already running, so membership writes must go through the journal.
	ids := make([]string, 0, people)
	for i := 1; i <= people; i++ {
		user := reader.register(t, fmt.Sprintf("Recipient %03d", i))
		f.resources.users = append(f.resources.users, user)
		invite, err := f.repository.Invite(t.Context(), f.data.Workspace.ID, f.data.Viewer.ID, user.Email, "member", []string{f.public})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.repository.AcceptInvitation(t.Context(), invite.Token, user.ID); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, user.ID)
	}
	handler := f.host.Config.Handler
	origin, err := url.Parse(f.host.URL)
	if err != nil {
		t.Fatal(err)
	}
	for sample := 0; sample <= 5; sample++ {
		var doc domain.Document
		if !t.Run(fmt.Sprintf("create-%d", sample), func(t *testing.T) {
			logs := captureServerLogs(t)
			t.Cleanup(func() {
				if !t.Failed() {
					return
				}
				for line := range strings.SplitSeq(logs.String(), "\n") {
					if strings.Contains(line, "level=ERROR") && strings.Contains(line, "path=/api/documents ") {
						t.Logf("document creation: %.420s", line)
					}
				}
			})
			doc = authRequest[domain.Document](t, f.admin, http.MethodPost, f.host.URL+"/api/documents", map[string]any{"title": "Plan", "content": "Initial", "teamIds": []string{f.public}}, f.key, http.StatusCreated)
		}) {
			t.FailNow()
		}
		path := "/api/documents/" + doc.ID
		if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), f.key, "test.subscribers", doc.ID, nil, func(data *domain.Bootstrap) error {
			d, err := documentByID(data, doc.ID)
			if err != nil {
				return err
			}
			d.SubscriberIDs = ids
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		for _, step := range []struct{ name, method, path, body, kind string }{
			{"comment", http.MethodPost, path + "/comments", `{"body":"New comment"}`, notificationDocumentNewComment},
			{"edit", http.MethodPatch, path, `{"content":"Edited"}`, notificationDocumentChanges},
		} {
			var count atomic.Int64
			r := httptest.NewRequest(step.method, step.path, strings.NewReader(step.body))
			r = r.WithContext(store.WithSQLStatementObserver(t.Context(), func(string) { count.Add(1) }))
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("X-Workspace-Key", f.key)
			for _, cookie := range f.admin.Jar.Cookies(origin) {
				r.AddCookie(cookie)
			}
			w := httptest.NewRecorder()
			start := time.Now()
			handler.ServeHTTP(w, r)
			elapsed := time.Since(start)
			if w.Code < 200 || w.Code >= 300 {
				t.Fatalf("%s: %d %.160s", step.name, w.Code, w.Body)
			}
			recipients := map[string]bool{}
			rows := reader.query(t, `SELECT data FROM workspace_content_records WHERE kind='notification' AND resource_id=?`, doc.ID)
			for rows.Next() {
				var raw []byte
				var notice domain.Notification
				if err := rows.Scan(&raw); err != nil {
					rows.Close()
					t.Fatal(err)
				}
				if err := json.Unmarshal(raw, &notice); err != nil {
					rows.Close()
					t.Fatal(err)
				}
				if notice.Type == step.kind && notice.SourceID == doc.ID {
					recipients[notice.RecipientID] = true
				}
			}
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
			if len(recipients) != people {
				t.Fatalf("%s recipients = %d, want %d", step.name, len(recipients), people)
			}
			if sample > 0 {
				t.Logf("SAMPLE %s %d %d", step.name, elapsed.Microseconds(), count.Load())
			}
		}
	}
}
