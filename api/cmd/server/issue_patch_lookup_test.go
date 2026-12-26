package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"flow/api/internal/coordination"
	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"

	"github.com/alicebob/miniredis/v2"
)

func TestIssuePatchTargetPointLookup(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	t.Run(config.Driver, func(t *testing.T) {
		repo := openScaleServerTestStore(t, config)
		f := resourceAccessScaleFixture(t, repo)
		ws, team := f.data.Workspace.URLKey, f.data.Teams[0].ID
		member, user := resourceAccessScaleJoin(t, f, "Issue editor", idgen.New("patch-editor-")+"@example.test", "member", team)
		private := authRequest[domain.Team](t, f.admin, http.MethodPost, f.host.URL+"/api/workspaces/"+ws+"/teams",
			map[string]any{"name": "Private source", "key": "PVT", "private": true}, ws, http.StatusCreated)
		base := f.host.URL + "/api/issue-records"
		create := func(title string) domain.Issue {
			t.Helper()
			return authRequest[domain.Issue](t, f.admin, http.MethodPost, base,
				map[string]string{"title": title, "teamId": private.ID}, ws, http.StatusCreated)
		}
		hidden := create("Private issue")
		before := create("Moved issue")
		moved := authRequest[domain.Issue](t, f.admin, http.MethodPatch, base+"/"+before.ID,
			map[string]string{"teamId": team}, ws, http.StatusOK)
		if moved.Identifier == before.Identifier || moved.ID != before.ID {
			t.Fatal("move did not retain the ID and change the identifier")
		}
		key := scaleKey(t, f, []string{"read", "write"}, []string{private.ID})
		// Use a real cold peer with an exact installed revision. A selected
		// test view can share an older logical source after moving the issue.
		view := openScaleServerTestStore(t, config)
		if state, err := view.WorkspacePeerState(t.Context(), ws); err != nil || !state.Current {
			t.Fatalf("patch fixture must start current: %+v err=%v", state, err)
		}
		redis := miniredis.RunT(t)
		cache, err := coordination.Open(t.Context(), coordination.Config{Mode: "standalone", Addrs: []string{redis.Addr()}, Prefix: "patch-target"})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = cache.Close() })
		view.SetWorkspaceCoordinator(cache)
		handler := newTestHandler(t, &server{store: view, uploadPath: t.TempDir()})
		origin, err := url.Parse(f.host.URL)
		if err != nil {
			t.Fatal(err)
		}

		// A stale entity of the *same* version would deny this editor.
		// The target's SQL row must supply the permissions as well as the body.
		stale := moved
		stale.Permissions = []domain.IssuePermission{{IssueID: moved.ID, SubjectType: "user", SubjectID: user.ID, Role: "viewer"}}
		if err := cache.CacheSet(t.Context(), cache.CacheKey(ws, "issue", moved.ID), mustJSON(t, stale), 0); err != nil {
			t.Fatal(err)
		}
		for _, tc := range []struct {
			name, ref, title string
			client           *http.Client
			token            string
			want             int
		}{
			{"anonymous", moved.ID, moved.Title, nil, "", http.StatusUnauthorized},
			{"private", hidden.ID, moved.Title, member, "", http.StatusForbidden},
			{"wrong key scope", moved.ID, moved.Title, nil, key, http.StatusForbidden},
			{"wrong team filter", moved.ID + "?teamId=" + private.ID, moved.Title, member, "", http.StatusNotFound},
			{"canonical ID", moved.ID, moved.Title, member, "", http.StatusOK},
			{"current identifier", moved.Identifier, moved.Title, member, "", http.StatusOK},
			{"previous identifier", strings.ToLower(before.Identifier), "Edited after moving", member, "", http.StatusOK},
		} {
			t.Run(tc.name, func(t *testing.T) {
				point, collection := 0, 0
				ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
					// Count only target payload reads, excluding authorization headers
					// and independent reference visibility checks.
					if strings.Contains(q, "WITH RECURSIVE shared_issues") && strings.Contains(q, "SELECT i.data,") {
						collection++
					}
					if strings.Contains(q, "WITH RECURSIVE issue_ancestors") && strings.Contains(q, "SELECT i.data FROM issue_records i") {
						point++
					}
				})
				r := httptest.NewRequestWithContext(ctx, http.MethodPatch, "/api/issue-records/"+tc.ref,
					bytes.NewReader(mustJSON(t, map[string]string{"title": tc.title})))
				r.Header.Set("Content-Type", "application/json")
				r.Header.Set("X-Workspace-Key", ws)
				if tc.client != nil {
					for _, cookie := range tc.client.Jar.Cookies(origin) {
						r.AddCookie(cookie)
					}
				}
				if tc.token != "" {
					r.Header.Set("Authorization", "Bearer "+tc.token)
				}
				w := httptest.NewRecorder()
				handler.ServeHTTP(w, r)
				if w.Code != tc.want {
					t.Fatalf("PATCH status=%d want=%d point=%d collection=%d", w.Code, tc.want, point, collection)
				}
				if tc.want != http.StatusOK {
					if point != 0 {
						t.Fatalf("out-of-scope PATCH used the point lookup %d times", point)
					}
					return
				}
				var got domain.Issue
				wantVersion := moved.Version
				if tc.title != moved.Title {
					wantVersion++
				}
				if json.Unmarshal(w.Body.Bytes(), &got) != nil || got.ID != moved.ID || got.Title != tc.title || got.Version != wantVersion {
					t.Fatalf("wrong issue receipt, version=%d want=%d", got.Version, wantVersion)
				}
				if point != 1 || collection != 0 {
					t.Fatalf("target reads point=%d collection=%d, want one authorized point read", point, collection)
				}
			})
		}
	})
}
