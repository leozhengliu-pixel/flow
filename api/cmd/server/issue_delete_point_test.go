package main

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestIssueDeleteDescendantEndpointEdit(t *testing.T) {
	for driver, repo := range scaleServerTestStores(t) {
		t.Run(driver, func(t *testing.T) {
			base := resourceAccessScaleFixture(t, repo)
			ws := base.data.Workspace.URLKey
			f := parentRelationFixture{initiativeLinkFixture: initiativeLinkFixture{
				scalePlatformFixture: base, key: ws, public: base.data.Teams[0].ID,
			}}
			parent := f.issue(t, f.admin, "Parent", nil)
			child := f.issue(t, f.admin, "Child", map[string]any{"parentId": parent})
			other := f.issue(t, f.admin, "Outside", nil)
			f.relate(t, child, "related", other)
			doc := authRequest[domain.Document](t, f.admin, http.MethodPost, f.host.URL+"/api/documents",
				map[string]string{"title": "Linked", "issueId": child}, ws, http.StatusCreated)
			if doc.IssueID != child {
				t.Fatal("expected a document linked to the child")
			}
			repo.SetWorkspaceCoordinator(integrationOwnershipCoordinator(func(_ context.Context, _ string, apply func() error) error {
				return apply()
			}))
			defer repo.SetWorkspaceCoordinator(nil)

			// Commit after discovery, just before the sorted lock pass. SQLite
			// instead retries the read snapshot at its first write after planning.
			const title = "Edited during deletion"
			ids := []string{parent, child, other}
			slices.Sort(ids)
			reads, locks, plans := 0, 0, 0
			edited := false
			var order []string
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			ctx = store.WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
				if strings.Contains(q, ",collection_order,") && strings.Contains(q, " FROM issue_records ") && len(args) == 3 && args[2] == other {
					reads++
				}
				lock := strings.HasPrefix(q, "SELECT id,data FROM issue_records ") && strings.HasSuffix(q, " FOR UPDATE NOWAIT")
				if lock {
					locks++
					if !slices.Equal(args, []any{ws, ids[0], ids[1], ids[2]}) {
						t.Fatal("expected one ordered lock pass over the family and endpoint")
					}
				}
				plan := q == "SELECT COUNT(*) FROM workspace_metadata_records WHERE workspace_key=? AND field=?" && len(args) == 2 && args[1] == "documents"
				if plan {
					plans++
				}
				if reads == 2 {
					switch {
					case strings.HasPrefix(q, "SELECT epoch FROM workspace_authz_epochs WHERE workspace_id=?"):
						order = append(order, "policy")
					case strings.HasPrefix(q, "DELETE FROM issue_permission_records WHERE"):
						order = append(order, "grants")
					case strings.HasPrefix(q, "DELETE FROM issue_records WHERE"):
						order = append(order, "family")
					case strings.HasPrefix(q, "SELECT id,collection_order,data FROM issue_records ") && slices.Contains(args, any(other)):
						order = append(order, "history")
					case strings.HasPrefix(q, "INSERT INTO issue_records("):
						order = append(order, "endpoint")
					}
				}
				if !edited && (lock || driver == "sqlite" && plan) {
					if reads != 1 {
						t.Fatalf("endpoint reads before edit=%d", reads)
					}
					edited = true
					f.patch(t, "/api/issue-records/"+other, map[string]any{"title": title})
				}
			})
			r := scaleSmallReadRequest(base, "/api/issue-records/"+parent).WithContext(ctx)
			r.Method = http.MethodDelete
			w := httptest.NewRecorder()
			f.host.Config.Handler.ServeHTTP(w, r)
			wantLocks, wantPlans := 2, 1
			if driver == "sqlite" {
				wantLocks, wantPlans = 0, 2
			}
			if w.Code != http.StatusNoContent || !edited || reads != 2 || locks != wantLocks || plans != wantPlans {
				t.Fatalf("status=%d edited=%t endpoint reads=%d locks=%d document plans=%d", w.Code, edited, reads, locks, plans)
			}
			if !slices.Equal(order, []string{"policy", "grants", "family", "history", "endpoint"}) {
				t.Fatalf("family write order=%v", order)
			}
			for _, id := range []string{parent, child} {
				if _, err := repo.IssueRecord(ctx, ws, id); !errors.Is(err, sql.ErrNoRows) {
					t.Fatalf("expected %s to be deleted: %v", id, err)
				}
			}
			if saved, err := repo.IssueRecord(ctx, ws, other); err != nil || saved.Title != title || len(saved.Relations) != 0 {
				t.Fatalf("outside title=%q relations=%v err=%v", saved.Title, saved.Relations, err)
			}
			if saved := authRequest[domain.Document](t, f.admin, http.MethodGet, f.host.URL+"/api/documents/"+doc.ID, nil, ws, http.StatusOK); saved.IssueID != "" {
				t.Fatal("document still linked to the child")
			}
		})
	}
}

func TestIssueDeleteSessionHTTP(t *testing.T) {
	for driver, repo := range scaleServerTestStores(t) {
		t.Run(driver, func(t *testing.T) {
			f := resourceAccessScaleFixture(t, repo)
			origin, err := url.Parse(f.host.URL)
			if err != nil {
				t.Fatal(err)
			}
			workspace := f.data.Workspace.URLKey
			repo.SetWorkspaceCoordinator(integrationOwnershipCoordinator(func(ctx context.Context, key string, apply func() error) error { return apply() }))
			defer repo.SetWorkspaceCoordinator(nil)
			if !repo.SmallRecordWritesEnabled() || !repo.RecordJournalReady() {
				t.Fatal("missing bounded journal")
			}
			for _, base := range []string{"/api/issue-records/", "/api/issues/"} {
				issue := authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records", domain.IssueCreateInput{Title: "Delete this issue", TeamID: f.data.Teams[0].ID}, workspace, http.StatusCreated)
				if issue.ID == "" {
					t.Fatal("missing created issue")
				}
				r := httptest.NewRequest(http.MethodDelete, base+issue.ID, nil)
				r.Header.Set("X-Workspace-Key", workspace)
				for _, cookie := range f.admin.Jar.Cookies(origin) {
					r.AddCookie(cookie)
				}
				var rechecked, point bool
				r = r.WithContext(store.WithSQLStatementObserver(r.Context(), func(q string) {
					if strings.Contains(q, "SELECT expires_at FROM auth_sessions WHERE token_hash=? AND user_id=?") {
						rechecked = true
					}
					if strings.Contains(q, "SELECT 1 FROM issue_permission_records WHERE workspace_key=? AND issue_id=? LIMIT 1") {
						point = true
					}
				}))
				w := httptest.NewRecorder()
				f.host.Config.Handler.ServeHTTP(w, r)
				if w.Code != http.StatusNoContent || !rechecked || !point {
					t.Fatalf("%s status=%d rechecked=%t point=%t", base, w.Code, rechecked, point)
				}
				after := resourceAccessScaleRead(t, f, f.admin, "", http.MethodGet, "/api/issue-records/"+issue.ID, workspace)
				if after.Code != http.StatusNotFound {
					t.Fatalf("after delete status=%d", after.Code)
				}
			}
		})
	}
}

func TestIssueDeleteSessionEpochRetry(t *testing.T) {
	for driver, repo := range scaleServerTestStores(t) {
		t.Run(driver, func(t *testing.T) {
			f := resourceAccessScaleFixture(t, repo)
			ws, team := f.data.Workspace.URLKey, f.data.Teams[0].ID
			other, _ := resourceAccessScaleJoin(t, f, "Other member", "delete-"+ws+"@example.test", "member", team)
			token := sessionTokenOf(t, other, f.host.URL)
			issue := authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records", domain.IssueCreateInput{Title: "Retry delete", TeamID: team}, ws, http.StatusCreated)
			attempts := 0
			repo.SetWorkspaceCoordinator(integrationOwnershipCoordinator(func(ctx context.Context, key string, apply func() error) error {
				attempts++
				if attempts == 1 {
					if err := repo.Logout(ctx, token); err != nil {
						return err
					}
				}
				return apply()
			}))
			defer repo.SetWorkspaceCoordinator(nil)
			w := resourceAccessScaleRead(t, f, f.admin, "", http.MethodDelete, "/api/issues/"+issue.ID, ws)
			if w.Code != http.StatusNoContent || attempts != 2 {
				t.Fatalf("delete status=%d attempts=%d", w.Code, attempts)
			}
		})
	}
}

// A policy change after link planning needs another editor decision and
// another plan within this same request.
func TestIssueDeletePreparedSessionRetry(t *testing.T) {
	for driver, repo := range scaleServerTestStores(t) {
		t.Run(driver, func(t *testing.T) {
			f := resourceAccessScaleFixture(t, repo)
			ws, team := f.data.Workspace.URLKey, f.data.Teams[0].ID
			other, _ := resourceAccessScaleJoin(t, f, "Other member", "repeat-"+ws+"@example.test", "member", team)
			token := sessionTokenOf(t, other, f.host.URL)
			issue := authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records",
				domain.IssueCreateInput{Title: "Delete with links", TeamID: team}, ws, http.StatusCreated)
			doc := authRequest[domain.Document](t, f.admin, http.MethodPost, f.host.URL+"/api/documents",
				map[string]string{"title": "Linked", "issueId": issue.ID}, ws, http.StatusCreated)
			if doc.IssueID != issue.ID {
				t.Fatal("expected a linked document")
			}
			planned := false
			repo.SetWorkspaceCoordinator(integrationOwnershipCoordinator(func(_ context.Context, _ string, apply func() error) error {
				planned = false
				return apply()
			}))
			defer repo.SetWorkspaceCoordinator(nil)
			r := httptest.NewRequest(http.MethodDelete, "/api/issues/"+issue.ID, nil)
			r.Header.Set("X-Workspace-Key", ws)
			origin, err := url.Parse(f.host.URL)
			if err != nil {
				t.Fatal(err)
			}
			for _, cookie := range f.admin.Jar.Cookies(origin) {
				r.AddCookie(cookie)
			}
			plans, changed := 0, false
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			r = r.WithContext(store.WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
				if !planned && strings.HasPrefix(q, "SELECT epoch FROM workspace_authz_epochs WHERE workspace_id=?") {
					t.Fatal("epoch locked before link planning")
				}
				if q == "SELECT COUNT(*) FROM workspace_metadata_records WHERE workspace_key=? AND field=?" && len(args) == 2 && args[1] == "documents" {
					planned = true
					plans++
				}
				if !changed && strings.Contains(q, "THEN record_key ELSE NULL END,collection_order FROM workspace_metadata_records WHERE") {
					changed = true
					if err := repo.Logout(ctx, token); err != nil {
						t.Fatal(err)
					}
				}
			}))
			w := httptest.NewRecorder()
			f.host.Config.Handler.ServeHTTP(w, r)
			if w.Code != http.StatusNoContent || !changed || plans != 2 {
				t.Fatalf("delete status=%d document point checks=%d", w.Code, plans)
			}
		})
	}
}

func TestIssueDeleteDescendantEndpointNotifications(t *testing.T) {
	for driver, repo := range scaleServerTestStores(t) {
		t.Run(driver, func(t *testing.T) {
			base := resourceAccessScaleFixture(t, repo)
			ws := base.data.Workspace.URLKey
			f := parentRelationFixture{initiativeLinkFixture: initiativeLinkFixture{
				scalePlatformFixture: base, key: ws, public: base.data.Teams[0].ID,
			}}
			parent := f.issue(t, f.admin, "Parent", nil)
			child := f.issue(t, f.admin, "Child", map[string]any{"parentId": parent})
			other := f.issue(t, f.admin, "Outside", nil)
			f.relate(t, child, "related", other)
			ctx := workspaceFixtureContext(t.Context())
			const notice = "shared-notice"
			if err := repo.MutateWorkspace(ctx, ws, "test.links", child, nil, func(d *domain.Bootstrap) error {
				for _, id := range []string{child, other} {
					d.Notifications = append(d.Notifications, domain.Notification{ID: notice, IssueID: id,
						SourceType: "issue", SourceID: id, RecipientID: d.Viewer.ID, Actor: d.Viewer, CreatedAt: time.Now().UTC()})
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			check := func(want ...string) domain.Bootstrap {
				t.Helper()
				d, ok := repo.BootstrapForContext(ctx, ws)
				var got []string
				for _, item := range d.Notifications {
					if item.ID == notice {
						got = append(got, item.IssueID)
					}
				}
				slices.Sort(got)
				slices.Sort(want)
				if !ok || !slices.Equal(got, want) {
					t.Fatalf("notification resources %v, want %v", got, want)
				}
				return d
			}
			check(child, other)
			seen := false
			request := store.WithSQLStatementArgsObserverForTesting(t.Context(), func(q string, args []any) {
				if !strings.Contains(q, "workspace_content_records") {
					return
				}
				for _, arg := range args {
					if b, ok := arg.([]byte); ok {
						arg = string(b)
					}
					if arg == other {
						t.Errorf("outside issue in content statement %s", q)
					}
					seen = seen || arg == child
				}
			})
			r := scaleSmallReadRequest(base, "/api/issue-records/"+parent).WithContext(request)
			r.Method = http.MethodDelete
			w := httptest.NewRecorder()
			f.host.Config.Handler.ServeHTTP(w, r)
			if w.Code != http.StatusNoContent || !seen {
				t.Fatalf("delete status=%d observed child content=%t", w.Code, seen)
			}
			d := check(other)
			var root string
			saved := false
			for _, entry := range d.Trash {
				switch entry.ResourceID {
				case parent:
					root = entry.ID
				case child:
					saved = entry.Links != nil && slices.ContainsFunc(entry.Links.Notifications, func(n domain.Notification) bool {
						return n.ID == notice && n.IssueID == child
					})
				}
			}
			if root == "" || !saved {
				t.Fatal("missing family trash or child notification")
			}
			authRequest[any](t, f.admin, http.MethodPost, f.host.URL+"/api/trash/"+root+"/restore", nil, ws, http.StatusOK)
			check(child, other)

			// Detaching a kept child changes its parentId checkpoint.
			checkpoint := false
			request = store.WithSQLStatementArgsObserverForTesting(t.Context(), func(q string, args []any) {
				if strings.Contains(q, "workspace_content_records") && slices.Contains(args, any(child)) {
					if !slices.Contains(args, any("issue_field_history")) {
						t.Errorf("kept child in content statement %s", q)
					}
					checkpoint = checkpoint || strings.HasPrefix(q, "INSERT INTO workspace_content_records")
				}
			})
			r = scaleSmallReadRequest(base, "/api/issue-records/"+parent+"?subIssues=keep").WithContext(request)
			r.Method = http.MethodDelete
			w = httptest.NewRecorder()
			f.host.Config.Handler.ServeHTTP(w, r)
			if w.Code != http.StatusNoContent || !checkpoint {
				t.Fatalf("keep status=%d parent checkpoint=%t", w.Code, checkpoint)
			}
			check(child, other)
		})
	}
}
