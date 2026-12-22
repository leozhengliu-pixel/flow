package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
	"flow/api/internal/telemetry"

	traces "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/protobuf/proto"
)

func TestScaleAgentTaskPollingCredentialMatrix(t *testing.T) {
	documentReadAuthorityEnv(t)
	for _, repo := range scaleServerTestStores(t) {
		fixture := setupPolicyDifferential(t, repo)
		workspace := fixture.data.Workspace
		issue := authRequest[domain.Issue](t, fixture.admin, http.MethodPost, fixture.host.URL+"/api/issue-records", map[string]string{"title": "Polling fixture", "teamId": fixture.public}, workspace.URLKey, http.StatusCreated)
		for _, name := range []string{"suspended", "removed"} {
			_, user := resourceAccessScaleJoin(t, fixture.scalePlatformFixture, name, idgen.New("task-poll-")+"@example.test", "member")
			fixture.principals = append(fixture.principals, policyFixturePrincipal{name, user})
		}
		tokens := make(map[string]string)
		for _, principal := range fixture.principals {
			_, token, err := repo.Login(t.Context(), principal.user.Email, "p03-fixture-password")
			if err != nil {
				t.Fatal(principal.name, err)
			}
			tokens[principal.user.ID] = token
		}
		secrets := make(map[string]string)
		if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace.URLKey, "agent_tasks.poll_credentials", "", nil, func(data *domain.Bootstrap) error {
			documentAuthRoutesCredentials(fixture, func(name string, user domain.User, key *domain.APIKey) {
				if key == nil {
					return
				}
				secrets[name] = idgen.New("task-poll-key-")
				key.ID, key.CreatorID, key.SecretHash = idgen.New("key-"), user.ID, secretHash(secrets[name])
				data.APIKeys = append(data.APIKeys, *key)
			})
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if err := repo.SuspendMember(t.Context(), workspace.ID, fixture.principals[5].user.ID); err != nil {
			t.Fatal(err)
		}
		if err := repo.RemoveMember(t.Context(), workspace.ID, fixture.principals[6].user.ID); err != nil {
			t.Fatal(err)
		}
		handler := fixture.host.Config.Handler
		documentAuthRoutesCredentials(fixture, func(name string, user domain.User, _ *domain.APIKey) {
			t.Run(name, func(t *testing.T) {
				call := func(old bool) (int, any) {
					r := httptest.NewRequest(http.MethodGet, "/api/agent-tasks?issueId="+issue.ID, nil)
					r.Header.Set("X-Workspace-Key", workspace.URLKey)
					r.AddCookie(&http.Cookie{Name: sessionCookieName, Value: tokens[user.ID]})
					if secret := secrets[name]; secret != "" {
						r.Header.Set("Authorization", "Bearer "+secret)
					}
					if old {
						r = r.WithContext(context.WithValue(r.Context(), legacyAgentTaskCredentialsKey{}, true))
					}
					w := httptest.NewRecorder()
					handler.ServeHTTP(w, r)
					var body any
					if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
						t.Fatal(err)
					}
					if fields, ok := body.(map[string]any); ok {
						delete(fields, "requestId")
					}
					return w.Code, body
				}
				before, beforeBody := call(true)
				after, afterBody := call(false)
				if before != after || !reflect.DeepEqual(beforeBody, afterBody) {
					t.Fatalf("credential parity: before=%d after=%d", before, after)
				}
				if (strings.HasPrefix(name, "suspended/") || strings.HasPrefix(name, "removed/")) && after < 400 {
					t.Fatalf("inactive membership accepted: %d", after)
				}
				if strings.HasPrefix(name, "admin/") && !strings.HasSuffix(name, "/selected-empty") && after != http.StatusOK {
					t.Fatalf("active admin refused: %d", after)
				}
			})
		})
	}
}

func TestAgentTaskPollingCredentialsMatchAndRevoke(t *testing.T) {
	repo, err := store.OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "poll.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { repo.Close() })
	data := repo.Bootstrap()
	_, token, err := repo.Login(t.Context(), "admin@example.test", "test-password")
	if err != nil {
		t.Fatal(err)
	}
	service := &server{store: repo}
	handler := newTestHandler(t, service)
	call := func(method, path, secret string, old bool, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("X-Workspace-Key", data.Workspace.URLKey)
		r.Header.Set("Content-Type", "application/json")
		r.AddCookie(&http.Cookie{Name: sessionCookieName, Value: token})
		if secret != "" {
			r.Header.Set("Authorization", "Bearer "+secret)
		}
		if old {
			r = r.WithContext(context.WithValue(r.Context(), legacyAgentTaskCredentialsKey{}, true))
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}
	created := call(http.MethodPost, "/api/api-keys", "", false, `{"name":"Task poll","scopes":["read"]}`)
	var key struct {
		Key    domain.APIKey
		Secret string
	}
	if created.Code != http.StatusCreated || json.Unmarshal(created.Body.Bytes(), &key) != nil || key.Secret == "" {
		t.Fatalf("create key: %d", created.Code)
	}
	path := "/api/agent-tasks?issueId=" + data.Issues[0].ID
	compare := func(secret string, status int) {
		t.Helper()
		before, after := call(http.MethodGet, path, secret, true, ""), call(http.MethodGet, path, secret, false, "")
		body := func(w *httptest.ResponseRecorder) any {
			var value any
			if err := json.Unmarshal(w.Body.Bytes(), &value); err != nil {
				t.Fatal(err)
			}
			if fields, ok := value.(map[string]any); ok {
				delete(fields, "requestId")
			}
			return value
		}
		if before.Code != status || after.Code != status || !reflect.DeepEqual(body(before), body(after)) {
			t.Fatalf("credential parity: before=%d, after=%d, want=%d", before.Code, after.Code, status)
		}
	}
	compare("", http.StatusOK)
	compare(key.Secret, http.StatusOK)
	revoked := call(http.MethodDelete, "/api/api-keys/"+key.Key.ID, "", false, "")
	if revoked.Code != http.StatusNoContent {
		t.Fatalf("revoke key: %d", revoked.Code)
	}
	compare(key.Secret, http.StatusUnauthorized)
	if err := repo.Logout(t.Context(), token); err != nil {
		t.Fatal(err)
	}
	compare("", http.StatusUnauthorized)
}

func TestScaleAgentTaskAppPollWork(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		f := resourceAccessScaleFixture(t, repo)
		if err := f.service.stopDeliveryScheduler(t.Context()); err != nil {
			t.Fatal(err)
		}
		workspace := f.data.Workspace.URLKey
		team := f.data.Teams[0].ID
		app, token := agentTaskPollCredential(t, repo, workspace, f.data.Viewer.ID, idgen.New("poll-"), []string{team})
		f.resources.appUsers = append(f.resources.appUsers, struct{ workspace, id string }{workspace, app.UserID})
		if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "test.app_poll", "", nil, func(data *domain.Bootstrap) error {
			for i := range 411 {
				id := fmt.Sprintf("other-%04d", i)
				data.Teams = append(data.Teams, domain.Team{ID: id, Key: fmt.Sprintf("T%04d", i), Name: id})
				data.TeamSettings[id] = domain.TeamSettings{TeamID: id, Access: "public"}
				data.OAuthApplications = append(data.OAuthApplications, domain.OAuthApplication{ID: id, ClientID: id, Name: id})
			}
			data.OAuthApplications = append(data.OAuthApplications, domain.OAuthApplication{ID: "poll-app", ClientID: app.ClientID, Name: "Poll app", Scopes: []string{"read"}})
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		// The serving store publishes its own use of the credential. A partial
		// test view would keep the older copy and read every team from SQL.
		if err := repo.ReloadWorkspace(t.Context(), workspace); err != nil {
			t.Fatal(err)
		}
		service := &server{store: repo}
		mux := http.NewServeMux()
		mux.HandleFunc("GET /api/agent-tasks", service.listApplicationAgentTasks)
		admissions := make(chan int64, 2)
		collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var batch traces.ExportTraceServiceRequest
			if raw, err := io.ReadAll(r.Body); err != nil || proto.Unmarshal(raw, &batch) != nil {
				t.Error("could not decode poll trace")
				return
			}
			for _, resource := range batch.ResourceSpans {
				for _, scope := range resource.ScopeSpans {
					for _, span := range scope.Spans {
						if span.Name == "metadata.work.admission" {
							for _, attr := range span.Attributes {
								if attr.Key == "flow.stage.count" {
									admissions <- attr.Value.GetIntValue()
								}
							}
						}
					}
				}
			}
		}))
		defer collector.Close()
		rec, err := telemetry.New(telemetry.Options{Enabled: true, SampleRate: 1, Routes: []string{"/api/agent-tasks"},
			Targets: [3]telemetry.Target{{}, {URL: collector.URL + "/v1/traces", Interval: 20 * time.Millisecond}}})
		if err != nil {
			t.Fatal(err)
		}
		rec.Start()
		defer rec.Close(t.Context())
		handler := telemetryHandler(rec, mux, service.authenticate(mux), false)
		for poll := range 2 {
			reads := 0
			req := agentTaskPollRequest(http.MethodGet, workspace, "", token, "")
			req = req.WithContext(store.WithSQLStatementObserver(req.Context(), func(query string) {
				if strings.Contains(query, "FROM application_installations WHERE user_id=?") {
					reads++
				}
			}))
			repo.MetadataWorkPeakForTesting()
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, req)
			if w.Code != http.StatusOK {
				t.Fatalf("app poll: HTTP %d", w.Code)
			}
			peak := repo.MetadataWorkPeakForTesting()
			select {
			case count := <-admissions:
				t.Logf("poll=%d installation reads=%d admissions=%d peak admitted bytes=%d", poll, reads, count, peak)
				if reads != 1 || count > 12 || peak > 2<<20 {
					t.Errorf("expected one installation read, at most 12 admissions and 2 MiB of admitted work")
				}
			case <-time.After(5 * time.Second):
				t.Fatal("missing poll admission trace")
			}
			if err := repo.DrainCredentialActivity(t.Context()); err != nil {
				t.Fatal(err)
			}
		}
	}
}
