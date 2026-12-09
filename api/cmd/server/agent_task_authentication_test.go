package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"

	"flow/api/internal/store"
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
