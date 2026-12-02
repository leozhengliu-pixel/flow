package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestProjectProgressHistoryAuthorization(t *testing.T) {
	t.Setenv("FLOW_BOUNDED_METADATA", "off")
	t.Setenv("FLOW_RECORD_HYDRATION", "on")
	t.Setenv("FLOW_RECORD_JOURNAL", "on")
	for driver, repo := range scaleServerTestStores(t) {
		t.Run(driver, func(t *testing.T) {
			f := issueBootstrapRoutesSeed(t, repo)
			workspace := f.data.Workspace.URLKey
			date := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
			points := []domain.ProjectProgressHistoryPoint{{Date: date, Value: 3}, {Date: date.AddDate(0, 0, 7), Value: 4}}
			const shared = "project-shared-history"
			if err := repo.MutateWorkspace(t.Context(), workspace, "test.progress_grants", "", nil, func(data *domain.Bootstrap) error {
				for i := range data.Projects {
					if data.Projects[i].ID == f.project || data.Projects[i].ID == "m2-unrelated" {
						data.Projects[i].ProgressHistory = points
						data.Projects[i].Progress = 0.5
					}
					if data.Projects[i].ID == "m2-unrelated" {
						data.Projects = append(data.Projects, domain.Project{ID: shared, Name: "Shared", TeamIDs: append([]string{f.public}, data.Projects[i].TeamIDs...), ProgressHistory: points})
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			view, err := repo.BoundedMetadataViewForWorkspacesForTesting(t.Context(), workspace)
			if err != nil {
				t.Fatal(err)
			}
			sessions := make([]*http.Cookie, 4)
			for i := range sessions {
				_, token, err := repo.Login(t.Context(), f.principals[i].user.Email, "p03-fixture-password")
				if err != nil {
					t.Fatal(err)
				}
				sessions[i] = &http.Cookie{Name: sessionCookieName, Value: token}
			}
			client := authClient(t)
			origin, err := url.Parse(f.host.URL)
			if err != nil {
				t.Fatal(err)
			}
			client.Jar.SetCookies(origin, []*http.Cookie{sessions[1]})
			key := createAPIKey(t, f.host, client, workspace, map[string]any{"name": "Progress reads", "scopes": []string{"read"}, "teamIds": []string{f.public}})
			writeOnly := createAPIKey(t, f.host, client, workspace, map[string]any{"name": "Progress denied", "scopes": []string{"create_issues"}})
			handler := newTestHandler(t, &server{store: view, uploadPath: t.TempDir()})
			get := func(path string, user int, token string) *httptest.ResponseRecorder {
				r := httptest.NewRequest(http.MethodGet, path, nil)
				r.Header.Set("X-Workspace-Key", workspace)
				if token != "" {
					r.Header.Set("Authorization", "Bearer "+token)
				} else if user >= 0 {
					r.AddCookie(sessions[user])
				}
				w := httptest.NewRecorder()
				handler.ServeHTTP(w, r)
				return w
			}
			for _, test := range []struct {
				name, project string
				user          int
				key           string
				status, count int
			}{
				{"anonymous", f.project, -1, "", 401, 0},
				{"owner", f.project, 0, "", 200, 1},
				{"private member", "m2-unrelated", 1, "", 200, 1},
				{"member", f.project, 2, "", 200, 1},
				{"guest", f.project, 3, "", 200, 1},
				{"private outsider", "m2-unrelated", 0, "", 404, 0},
				{"guest denied", "m2-unrelated", 3, "", 404, 0},
				{"selected public", f.project, 1, key, 200, 1},
				{"selected private denied", "m2-unrelated", 1, key, 403, 0},
				{"selected shared redacted", shared, 1, key, 200, 0},
				{"scope denied", f.project, 1, writeOnly, 401, 0},
			} {
				t.Run(test.name, func(t *testing.T) {
					w := get("/api/projects/"+test.project+"/progress-history?limit=1", test.user, test.key)
					if w.Code != test.status {
						t.Fatalf("history status %d, expected %d: %.200s", w.Code, test.status, w.Body.String())
					}
					if w.Code != 200 {
						return
					}
					var result domain.ProjectProgressHistory
					if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || len(result.ProgressHistory) != test.count {
						t.Fatalf("history result: %v %.200s", err, w.Body.String())
					}
					if test.count == 1 && (result.ProgressHistory[0] != points[1] || result.Before != "2026-11-08") {
						t.Fatal("incorrect newest sample or cursor", result)
					}
				})
			}
			for _, query := range []string{"limit=257", "limit=abc", "from=bad", "from=2026-02-01&to=2026-01-01"} {
				w := get("/api/projects/"+f.project+"/progress-history?"+query, 0, "")
				if w.Code != 400 {
					t.Fatalf("%s returned %d", query, w.Code)
				}
			}
			legacy := &server{store: repo, authDisabled: true}
			r := f.literalRequest(f.data.Viewer, nil, nil)
			r.Method, r.URL.Path = http.MethodGet, "/api/projects/"+f.project
			r.SetPathValue("id", f.project)
			w := httptest.NewRecorder()
			legacy.getProjectRecord(w, r)
			if w.Code != 200 || !strings.Contains(w.Body.String(), `"progressHistory":[]`) || !strings.Contains(w.Body.String(), `"progress":0.5`) {
				t.Fatalf("legacy detail compatibility: %d %.200s", w.Code, w.Body.String())
			}
		})
	}
}
