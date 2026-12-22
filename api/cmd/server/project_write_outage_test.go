package main

import (
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"flow/api/internal/domain"
)

// A database that stops answering before COMMIT stored nothing. The client
// learns that it may try again, whichever statement was the last.
func TestProjectWriteDatabaseOutage(t *testing.T) {
	f := resourceAccessScaleFixture(t, openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t)))
	team := f.data.Teams[0].ID
	project := authRequest[domain.Project](t, f.admin, http.MethodPost, f.host.URL+"/api/projects", map[string]any{"name": "Outage", "teamIds": []string{team}}, f.data.Workspace.URLKey, http.StatusCreated)
	state := func() string {
		data, ok := f.repository.BootstrapForContext(workspaceFixtureContext(t.Context()), f.data.Workspace.URLKey)
		if !ok {
			t.Fatal("workspace is missing")
		}
		for _, item := range data.Projects {
			if item.ID == project.ID {
				return fmt.Sprintf("%d projects, %d links, summary %q", len(data.Projects), len(item.Resources), item.Summary)
			}
		}
		t.Fatal("project is missing")
		return ""
	}
	for _, write := range []struct{ name, method, path, body string }{
		{"summary", http.MethodPatch, "/api/projects/" + project.ID, `{"summary":"VALUE"}`},
		{"link", http.MethodPost, "/api/projects/" + project.ID + "/resources", `{"title":"VALUE","url":"https://example.test/plan"}`},
		{"create", http.MethodPost, "/api/projects", `{"name":"VALUE","teamIds":["` + team + `"]}`},
	} {
		t.Run(write.name, func(t *testing.T) {
			before, refused := state(), 0
			var fenced atomic.Bool
			var last string
			for at := int64(1); ; at++ {
				if at > 400 {
					t.Fatal("the request never finished")
				}
				response, failed := projectOutage(t, f, f.admin, at, write.method, write.path, strings.ReplaceAll(write.body, "VALUE", fmt.Sprintf("Outage %d", at)), func(query string) {
					last = query
					if strings.HasPrefix(query, "SELECT m.generation,") && strings.Contains(query, "e.epoch") {
						fenced.Store(true)
					}
				})
				after := state()
				if response.Code < 300 {
					if after == before {
						t.Fatalf("statement %d: answered %d and stored nothing", at, response.Code)
					}
					before = after
				} else {
					refused++
					if after != before {
						t.Fatalf("statement %d: answered %d and stored %s, had %s", at, response.Code, after, before)
					}
					if response.Code != http.StatusServiceUnavailable || response.Header().Get("Retry-After") == "" {
						t.Fatalf("statement %d: status=%d Retry-After=%q %s; last statement %s", at, response.Code, response.Header().Get("Retry-After"), response.Body, last)
					}
				}
				if !failed {
					break
				}
			}
			if refused < 5 || !fenced.Load() {
				t.Fatalf("%d outages refused, point writer used: %t", refused, fenced.Load())
			}
		})
	}
}
