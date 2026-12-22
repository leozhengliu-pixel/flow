package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/coordination"
	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"

	"github.com/alicebob/miniredis/v2"
)

func TestIssueLifecycleSQLHTTPDuringPeerLag(t *testing.T) {
	exerciseIssueLifecycleHTTP(t, false, false)
}

func TestIssueLifecycleSQLHTTPPolicyRestart(t *testing.T) {
	exerciseIssueLifecycleHTTP(t, true, false)
}

func TestIssueLifecycleSQLHTTPOutages(t *testing.T) {
	exerciseIssueLifecycleHTTP(t, false, true)
}

func exerciseIssueLifecycleHTTP(t *testing.T, race, outages bool) {
	t.Setenv("FLOW_RECORD_PEER_SYNC", "off")
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	writer := openScaleServerTestStore(t, config)
	f := apiKeyScopeFixture(t, writer)
	ws := f.data.Workspace.URLKey
	key := scaleKey(t, f, []string{"read", "write"}, []string{"scope-public"})
	redis := miniredis.RunT(t)
	coordinator, err := coordination.Open(t.Context(), coordination.Config{
		Mode: "standalone", Addrs: []string{redis.Addr()}, Prefix: idgen.New("issue-lag"), ConnectTimeout: time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = coordinator.Close() })
	reader := openScaleServerTestStore(t, config)
	var refreshes, locks atomic.Int64
	peer := &server{store: reader, coordinator: coordinator, uploadPath: t.TempDir(),
		reloadWorkspaceFn: func(context.Context, string) error {
			refreshes.Add(1)
			return errors.New("unexpected workspace refresh")
		},
	}
	peer.coordinationStarted.Store(true)
	handler := newTestHandler(t, peer)
	if err := peer.stopDeliveryScheduler(t.Context()); err != nil {
		t.Fatal(err)
	}
	reader.SetWorkspaceCoordinator(integrationOwnershipCoordinator(func(context.Context, string, func() error) error {
		locks.Add(1)
		return errors.New("unexpected workspace lock")
	}))
	defer reader.SetWorkspaceCoordinator(nil)
	const project = "scope-allowed-project"
	authRequest[domain.Project](t, f.admin, http.MethodPatch, f.host.URL+"/api/projects/"+project, map[string]string{"name": "Current SQL project"}, ws, http.StatusOK)
	if _, err := coordinator.CacheIncr(t.Context(), peer.workspaceVersionKey(ws)); err != nil {
		t.Fatal(err)
	}
	type issuedKey struct {
		Key    domain.APIKey
		Secret string
	}
	keys := f.host.URL + "/api/api-keys"
	issueKey := func() issuedKey {
		return authRequest[issuedKey](t, f.admin, http.MethodPost, keys, map[string]any{
			"name": idgen.New("race"), "scopes": []string{"read", "write"},
		}, ws, http.StatusCreated)
	}
	db := scaleDatabase{config: config}
	if race || outages {
		defer db.sqlDB(t).Close()
	}
	epochUpdate := "UPDATE workspace_authz_epochs SET epoch=epoch+1 WHERE workspace_id=?"
	if config.Driver == "postgres" || config.Driver == "postgresql" {
		epochUpdate = "UPDATE workspace_authz_epochs SET epoch=epoch+1 WHERE workspace_id=$1"
	}
	send := func(ctx context.Context, method, path, token string, input any) *httptest.ResponseRecorder {
		t.Helper()
		var body bytes.Buffer
		if input != nil {
			if err := json.NewEncoder(&body).Encode(input); err != nil {
				t.Fatal(err)
			}
		}
		r := httptest.NewRequestWithContext(ctx, method, f.host.URL+"/api/"+path, &body)
		r.Header.Set("X-Workspace-Key", ws)
		r.Header.Set("Content-Type", "application/json")
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		} else {
			for _, cookie := range f.admin.Jar.Cookies(r.URL) {
				r.AddCookie(cookie)
			}
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}
	request := func(method, path, token string, input any, status int, result any) {
		t.Helper()
		ctx := t.Context()
		attempts := 0
		if outages && status < 300 && path != "issue-records" {
			checkLifecycleOutages(t, &db, ws, method+" "+path, func(ctx context.Context) *httptest.ResponseRecorder {
				return send(ctx, method, path, token, input)
			})
		}
		if race && status < 300 {
			// Revoke after admission but before the issue writer takes
			// shared locks also required by the key management endpoint.
			victim := issueKey()
			revoked := send(store.WithIssueLifecycleAdmissionHookForTesting(ctx, func() {
				attempts++
				authRequest[any](t, f.admin, http.MethodDelete, keys+"/"+victim.Key.ID, nil, ws, http.StatusNoContent)
			}), method, path, victim.Secret, input)
			if attempts != 1 || revoked.Code != 401 && revoked.Code != 403 {
				t.Fatalf("%s %s revoked status=%d attempts=%d", method, path, revoked.Code, attempts)
			}
			move := func() {
				attempts++
				// An unrelated policy change touches only the epoch here.
				// The writer already holds account and issue locks.
				if _, err := db.sqlDB(t).ExecContext(ctx, epochUpdate, f.data.Workspace.ID); err != nil {
					t.Fatal(err)
				}
			}
			attempts = 0
			busy := send(store.WithIssueLifecycleFenceHookForTesting(ctx, move), method, path, token, input)
			if attempts != 2 || busy.Code != 503 || busy.Header().Get("Retry-After") == "" {
				t.Fatalf("%s %s churn status=%d attempts=%d", method, path, busy.Code, attempts)
			}
			attempts = 0
			ctx = store.WithIssueLifecycleFenceHookForTesting(ctx, func() {
				if attempts == 0 {
					move()
				} else {
					attempts++
				}
			})
		}
		w := send(ctx, method, path, token, input)
		if race && status < 300 && attempts != 2 {
			t.Fatalf("%s %s status=%d attempts=%d", method, path, w.Code, attempts)
		}
		if w.Code != status || refreshes.Load() != 0 || locks.Load() != 0 {
			t.Fatalf("%s %s status=%d refreshes=%d locks=%d", method, path, w.Code, refreshes.Load(), locks.Load())
		}
		if result != nil && json.Unmarshal(w.Body.Bytes(), result) != nil {
			t.Fatal("invalid response", method, path)
		}
		state, err := reader.WorkspacePeerState(t.Context(), ws)
		if err != nil || state.Current {
			t.Fatalf("request did not leave the installation behind: %v", err)
		}
	}
	var first, second domain.Issue
	request("POST", "issue-records", "", map[string]string{"title": "First", "teamId": "scope-public", "projectId": project}, 201, &first)
	request("POST", "issue-records", key, map[string]string{"title": "Second", "teamId": "scope-public"}, 201, &second)
	if first.Project == nil || first.Project.Name != "Current SQL project" || first.Number >= second.Number {
		t.Fatal("stale creation receipt or duplicate issue number")
	}
	var child domain.Issue
	request("POST", "issue-records", "", map[string]string{"title": "Child", "teamId": "scope-public", "parentId": first.ID}, 201, &child)
	if child.ParentID == nil || *child.ParentID != first.ID || child.Number <= second.Number {
		t.Fatal("creation lost its parent or allocated a stale number")
	}
	request("POST", "issue-records", key, map[string]string{"title": "Forbidden", "teamId": "scope-private"}, 403, nil)
	for _, archived := range []bool{true, false} {
		var result []domain.Issue
		request("POST", "issue-records/batch", "", domain.BatchIssueUpdateInput{
			IssueIDs: []string{first.ID, second.ID}, Update: domain.IssueUpdateInput{Archived: &archived},
		}, 200, &result)
		if len(result) != 2 || (result[0].ArchivedAt != nil) != archived || (result[1].ArchivedAt != nil) != archived {
			t.Fatal("wrong batch archive state")
		}
	}
	var link domain.IssueRelation
	relations := "issue-records/" + first.ID + "/relations"
	request("POST", relations, "", domain.RelationCreateInput{Type: "blocks", RelatedIssueID: second.ID}, 201, &link)
	request("DELETE", relations+"/"+link.ID, "", nil, 204, nil)
	request("PUT", "subscriptions/issue/"+second.ID, "", map[string]any{"events": []string{"issue.updated"}}, 200, nil)
	request("DELETE", "subscriptions/issue/"+second.ID, "", nil, 204, nil)
	request("DELETE", "issue-records/"+second.ID, "", nil, 204, nil)
	snapshot, err := reader.BeginIssueReadSnapshot(t.Context(), ws)
	if err != nil {
		t.Fatal(err)
	}
	defer snapshot.Close()
	read, err := reader.IssueLifecycleAccess(snapshot.Context(), f.data.Viewer.ID, nil, store.IssueRecordQuery{Workspace: ws}, store.IssueLifecycleTargets{TrashedIssue: second.ID})
	if err != nil {
		t.Fatal(err)
	}
	var trashID string
	for _, entry := range read.Data.Trash {
		if entry.ResourceID == second.ID {
			trashID = entry.ID
		}
	}
	read.Close()
	snapshot.Close()
	if trashID == "" {
		t.Fatal("missing trash entry")
	}
	var restored domain.Issue
	request("POST", "trash/"+trashID+"/restore", "", nil, 200, &restored)
	if restored.ID != second.ID || restored.Number != second.Number {
		t.Fatal("restore changed issue identity")
	}
}

func TestIssueLifecycleSQLHTTPSessionRestart(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	f := apiKeyScopeFixture(t, openScaleServerTestStore(t, config))
	ws := f.data.Workspace.URLKey
	if f.service.coordinator != nil {
		t.Fatal("expected single-server admission")
	}
	request := func(method, path, body string, status int) string {
		t.Helper()
		attempts := 0
		ctx := store.WithIssueLifecycleFenceHookForTesting(t.Context(), func() {
			attempts++
			if attempts == 1 {
				scaleKey(t, f, []string{"read"}, nil)
			}
		})
		r := httptest.NewRequestWithContext(ctx, method, f.host.URL+"/api/issue-records"+path, bytes.NewBufferString(body))
		r.Header.Set("X-Workspace-Key", ws)
		r.Header.Set("Content-Type", "application/json")
		for _, cookie := range f.admin.Jar.Cookies(r.URL) {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		f.host.Config.Handler.ServeHTTP(w, r)
		if w.Code != status || attempts != 2 {
			t.Fatalf("%s status=%d attempts=%d", method, w.Code, attempts)
		}
		var issue domain.Issue
		if method == http.MethodPost && (json.Unmarshal(w.Body.Bytes(), &issue) != nil || issue.ID == "") {
			t.Fatal("missing issue receipt")
		}
		return issue.ID
	}
	id := request(http.MethodPost, "", `{"title":"Policy restart","teamId":"scope-public"}`, http.StatusCreated)
	request(http.MethodDelete, "/"+id, "", http.StatusNoContent)
}

func TestIssueLifecycleSQLSessionProjectEpoch(t *testing.T) {
	f := resourceAccessScaleFixture(t, openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t)))
	ws, team := f.data.Workspace.URLKey, f.data.Teams[0].ID
	for _, churn := range []bool{false, true} {
		attempts := 0
		ctx := store.WithIssueLifecycleFenceHookForTesting(t.Context(), func() {
			attempts++
			if !churn && attempts > 1 {
				return
			}
			before, err := f.repository.AuthzEpoch(t.Context(), f.data.Workspace.ID)
			if err != nil {
				t.Fatal(err)
			}
			authRequest[domain.Project](t, f.admin, http.MethodPost, f.host.URL+"/api/projects", map[string]any{
				"name": idgen.New("Concurrent"), "teamIds": []string{team},
			}, ws, http.StatusCreated)
			after, err := f.repository.AuthzEpoch(t.Context(), f.data.Workspace.ID)
			if err != nil || after == before {
				t.Fatalf("project did not change the epoch: %v", err)
			}
		})
		body := `{"title":"Concurrent issue","teamId":"` + team + `"}`
		r := httptest.NewRequestWithContext(ctx, http.MethodPost, f.host.URL+"/api/issue-records", strings.NewReader(body))
		r.Header.Set("X-Workspace-Key", ws)
		r.Header.Set("Content-Type", "application/json")
		for _, cookie := range f.admin.Jar.Cookies(r.URL) {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		f.host.Config.Handler.ServeHTTP(w, r)
		if attempts != 2 || !churn && w.Code != http.StatusCreated || churn && (w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "") {
			t.Fatalf("churn=%v attempts=%d status=%d %.240s", churn, attempts, w.Code, w.Body.String())
		}
	}
}

// Stall a single SQL statement after admission at each stage of the write.
// The same request must then succeed once without the injected deadline.
func checkLifecycleOutages(t *testing.T, db *scaleDatabase, ws, route string, send func(context.Context) *httptest.ResponseRecorder) {
	t.Helper()
	state := func() string {
		var data bytes.Buffer
		for _, query := range []string{
			"SELECT data FROM issue_records WHERE workspace_key=? ORDER BY id",
			"SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field IN ('subscriptions','trash','projects') ORDER BY field,record_key",
		} {
			rows := db.query(t, query, ws)
			for rows.Next() {
				var raw []byte
				if err := rows.Scan(&raw); err != nil {
					t.Fatal(err)
				}
				data.Write(raw)
			}
			if err := errors.Join(rows.Err(), rows.Close()); err != nil {
				t.Fatal(err)
			}
		}
		return data.String()
	}
	before, counts := state(), outageMutationCounts(t, db.sqlDB(t))
	for _, stage := range []string{"snapshot", "account", "issues", "fence", "mutation", "event"} {
		t.Run(route+"/"+stage, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
			defer cancel()
			var admitted, reached atomic.Bool
			ctx = store.WithIssueLifecycleAdmissionHookForTesting(ctx, func() { admitted.Store(true) })
			ctx = store.WithSQLStatementObserver(ctx, func(query string) {
				if !admitted.Load() || reached.Load() {
					return
				}
				match := false
				switch stage {
				case "snapshot":
					match = strings.Contains(query, "SELECT role,status FROM workspace_memberships")
				case "account":
					match = strings.Contains(query, "FROM auth_users WHERE id=")
				case "issues":
					match = strings.Contains(query, "FROM issue_records ") && outageInWriter("headers")
				case "fence":
					match = strings.Contains(query, "FROM workspace_authz_epochs ") && outageInWriter("lockWriteAuthority")
				case "mutation":
					write := strings.HasPrefix(query, "INSERT ") || strings.HasPrefix(query, "UPDATE ") || strings.HasPrefix(query, "DELETE ")
					match = write && (strings.Contains(query, "issue_records") || strings.Contains(query, "workspace_metadata_records"))
				case "event":
					match = strings.HasPrefix(query, "INSERT INTO domain_events(")
				}
				if match && reached.CompareAndSwap(false, true) {
					<-ctx.Done()
				}
			})
			w := send(ctx)
			if !reached.Load() {
				t.Fatalf("status %d before statement", w.Code)
			}
			if state() != before || outageMutationCounts(t, db.sqlDB(t)) != counts {
				t.Fatal("failed request changed stored issues, links, content, journal or events")
			}
			assertDatabaseOutage(t, w)
		})
	}
}
