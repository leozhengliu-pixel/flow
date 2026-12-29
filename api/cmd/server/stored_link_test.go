package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	appconfig "flow/api/internal/config"
	"flow/api/internal/domain"
)

func storedLinkPage(t *testing.T, h http.Handler, path string) {
	t.Helper()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "/assets/app.js") {
		t.Errorf("GET %s: want the application page, got %d", path, w.Code)
	}
}

func TestStoredLinkLabel(t *testing.T) {
	h := newTestHandler(t, &server{store: selectedFixtureStore(t), authDisabled: true, staticPath: webBuild(t, "app.js")})
	for _, tc := range []struct{ kind, name, ref string }{
		{"issue", "100%ab", "100%25ab"},
		{"project", "100%done", "100%25done"},
		{"initiative", "R&D%20QA", "R%26D%2520QA"},
		{"issue", ".", "name/~."},
		{"issue", "..", "name/~.."},
		{"project", "v2.", "v2."},
		{"issue", "O'Brien; UX", "O'Brien%3B%20UX"},
	} {
		t.Run(tc.ref, func(t *testing.T) {
			label := requestJSON[domain.IssueLabel](t, h, "POST", "/api/labels", map[string]string{"name": tc.name, "resourceType": tc.kind}, 201)
			if label.Name != tc.name || label.ID == "" {
				t.Fatalf("label was not stored as %q", tc.name)
			}
			base := "/test-workspace/" + tc.kind + "-label/"
			storedLinkPage(t, h, base+"id/"+label.ID)
			storedLinkPage(t, h, base+tc.ref)
		})
	}
}

func TestStoredLinkAttachment(t *testing.T) {
	h := newTestHandler(t, &server{store: selectedFixtureStore(t), authDisabled: true, uploadPath: t.TempDir()})
	issue := requestJSON[domain.Issue](t, h, "POST", "/api/issues", map[string]string{"title": "Attachment links"}, 201)
	for _, name := range []string{"50%de.pdf", "100%.txt", "notes.", "O'Brien;budget.txt"} {
		t.Run(name, func(t *testing.T) {
			const body = "attachment contents"
			file := upload(t, h, issue.ID, name, []byte(body))
			// Multipart records contain the storage key. Escape it once for HTTP.
			path := "/uploads/" + url.PathEscape(file.ID+"_"+name)
			if uploadNameFromURL(path) != strings.TrimPrefix(file.URL, "/uploads/") {
				t.Fatal("download URL does not name the stored object")
			}
			check := func(kind, target string) {
				t.Helper()
				w := httptest.NewRecorder()
				h.ServeHTTP(w, httptest.NewRequest("GET", target, nil))
				if w.Code != 200 || w.Body.String() != body {
					t.Errorf("%s download: want original bytes, got status %d", kind, w.Code)
				}
			}
			check("direct", path)
			result := requestJSON[struct{ Files []signedFile }](t, h, "GET", "/api/files/sign?url="+url.QueryEscape(path), nil, 200)
			if len(result.Files) != 1 {
				t.Fatal("expected one signed URL")
			}
			link, err := url.Parse(result.Files[0].SignedURL)
			if err != nil || link.Path != "/api/files/signed/"+file.ID+"_"+name {
				t.Fatal("signed link changed the object name")
			}
			check("signed", link.RequestURI())
		})
	}
}

func TestStoredLinkDirectory(t *testing.T) {
	f, db := scimAuditDatabase(t)
	for i, ref := range []string{"staff%de", "O'Brien;\"HQ\"", "staff%done", "staff."} {
		for _, kind := range []string{"Users", "Groups"} {
			t.Run(kind+"/"+ref, func(t *testing.T) {
				base := "/scim/v2/" + db.key + "/" + kind
				input := map[string]string{"externalId": ref, "displayName": fmt.Sprintf("Directory %d", i)}
				if kind == "Users" {
					input["userName"] = fmt.Sprintf("%s-link-%d@example.test", db.key, i)
				}
				item := f.call(t, "POST", base, input, 201)
				if kind == "Users" {
					db.trackSCIMUser(t, item)
				}
				for _, key := range []string{item["id"].(string), ref} {
					got := f.call(t, "GET", base+"/"+url.PathEscape(key), nil, 200)
					if got["id"] != item["id"] || got["externalId"] != ref {
						t.Fatalf("%s did not resolve %q", kind, key)
					}
				}
			})
		}
	}
}

func TestStoredLinkTeam(t *testing.T) {
	h := newTestHandler(t, &server{store: selectedFixtureStore(t), authDisabled: true, staticPath: webBuild(t, "app.js")})
	for i, key := range []string{"R%AD", "D'EV", "OPS."} {
		t.Run(key, func(t *testing.T) {
			team := requestJSON[domain.Team](t, h, "POST", "/api/workspaces/test-workspace/teams", map[string]string{"name": fmt.Sprintf("Group %d", i), "key": key}, 201)
			issue := requestJSON[domain.Issue](t, h, "POST", "/api/issues", map[string]string{"teamId": team.ID, "title": "Check links"}, 201)
			if team.Key != key || !strings.HasPrefix(issue.Identifier, key+"-") {
				t.Fatal("unexpected team or issue identifier")
			}
			ref := url.PathEscape(team.Key)
			storedLinkPage(t, h, "/test-workspace/team/"+ref+"/overview")
			storedLinkPage(t, h, "/test-workspace/settings/teams/"+ref)
			page := notificationIssueURL("/test-workspace", issue.Identifier, domain.Notification{})
			storedLinkPage(t, h, page)
			storedLinkPage(t, h, page+"/check-links")
			t.Run("team", func(t *testing.T) {
				got := requestJSON[domain.Team](t, h, "GET", "/api/teams/"+ref, nil, 200)
				if got.ID != team.ID {
					t.Fatal("wrong team")
				}
			})
			t.Run("issue", func(t *testing.T) {
				got := requestJSON[domain.Issue](t, h, "GET", "/api/issue-records/"+url.PathEscape(issue.Identifier), nil, 200)
				if got.ID != issue.ID {
					t.Fatal("wrong issue")
				}
			})
		})
	}
}

func TestStoredLinkConnector(t *testing.T) {
	s, h, data, _ := applicationFixture(t)
	setTestConnectors(t, s.store)
	const id = "docs%20west"
	item := requestJSON[applicationPolicy](t, h, "PUT", "/api/application-policies", map[string]any{
		"id": id, "kind": "mcp", "name": "Documents", "url": "http://127.0.0.1:9/mcp",
		"shared": true, "status": "approved", "codingSessions": true,
	}, 200)
	if item.ID != id {
		t.Fatal("connector ID changed")
	}
	t.Run("bootstrap", func(t *testing.T) {
		session := domain.CodingSession{WorkspaceKey: data.Workspace.URLKey, CreatorID: data.Viewer.ID}
		links := s.codingMCPServers(t.Context(), session, "")
		if len(links) != 1 {
			t.Fatalf("got %d connector links", len(links))
		}
		mux := http.NewServeMux()
		mux.HandleFunc("POST /internal/coding-runtime/mcp/{server}", func(w http.ResponseWriter, r *http.Request) {
			if r.PathValue("server") != id {
				t.Error("runtime connector ID changed")
			}
			w.WriteHeader(204)
		})
		s.coding = &codingServices{config: appconfig.CodingConfig{RuntimeAddr: "127.0.0.1:0"}}
		runtime, _, err := s.serveCodingRuntime(mux)
		if err != nil || runtime == nil {
			t.Fatalf("runtime listener: %v", err)
		}
		defer s.drainHTTP(runtime)
		w := httptest.NewRecorder()
		runtime.Handler.ServeHTTP(w, httptest.NewRequest("POST", links[0].URL, nil))
		if w.Code != 204 {
			t.Errorf("bootstrap connector URL: got %d", w.Code)
		}
	})
	requestJSON[any](t, h, "DELETE", "/api/application-policies/"+url.PathEscape(id), nil, 204)
}

func TestStoredLinkSavedSlug(t *testing.T) {
	h := newTestHandler(t, &server{store: selectedFixtureStore(t), authDisabled: true, staticPath: webBuild(t, "app.js")})
	project := requestJSON[domain.Project](t, h, "POST", "/api/projects", map[string]any{"name": "Planning", "teamIds": []string{"team_test"}}, 201)
	suffix := domain.SlugSuffix(project.SlugID)
	if suffix == "" {
		t.Fatal("project has no stable suffix")
	}
	// Stale title prefixes are optional. The normal generator emits a clean slug.
	for _, prefix := range []string{"planning", "planning%20draft"} {
		t.Run(prefix, func(t *testing.T) {
			ref := url.PathEscape(prefix + "-" + suffix)
			storedLinkPage(t, h, "/test-workspace/project/"+ref+"/overview")
			got := requestJSON[domain.Project](t, h, "GET", "/api/projects/"+ref, nil, 200)
			if got.ID != project.ID {
				t.Fatal("wrong project")
			}
		})
	}
}
