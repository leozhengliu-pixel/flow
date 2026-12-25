package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestRecentProjectRetryDuringPeerLag(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	writer := openScaleServerTestStore(t, config)
	f := issueBootstrapRoutesSeed(t, writer)
	key := f.data.Workspace.URLKey
	peer := openScaleServerTestStore(t, config)

	for _, test := range []struct {
		name, role string
		user       domain.User
		remove     bool
		want       int
	}{
		{"visible", "admin", f.data.Viewer, false, http.StatusNoContent},
		{"removed", "member", f.principals[2].user, true, http.StatusForbidden},
	} {
		t.Run(test.name, func(t *testing.T) {
			if err := peer.ReloadWorkspace(t.Context(), key); err != nil {
				t.Fatal(err)
			}
			r := f.literalRequest(test.user, nil, map[string]string{"type": "project", "id": f.project})
			r.URL.Path = "/api/recent"
			ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
			defer cancel()
			reads := 0
			r = r.WithContext(store.WithSQLStatementObserver(ctx, func(query string) {
				if !strings.Contains(query, "workspace_authz_epochs") || !strings.Contains(query, "record_journal_mode") {
					return
				}
				reads++
				if reads != 2 {
					return
				}
				// Commit between the resource check and its live validation.
				if err := writer.MutateWorkspace(workspaceFixtureContext(t.Context()), key, "test.project", "", nil, func(data *domain.Bootstrap) error {
					for i, project := range data.Projects {
						if project.ID == f.project {
							if test.remove {
								data.Projects = append(data.Projects[:i], data.Projects[i+1:]...)
							} else {
								data.Projects[i].Name = "Updated project"
							}
							return nil
						}
					}
					t.Fatal("missing project")
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				if err := writer.UpdateMemberRole(t.Context(), f.data.Workspace.ID, f.principals[4].user.ID, test.role); err != nil {
					t.Fatal(err)
				}
			}))
			unlock := peer.HoldWriteLockForTesting()
			defer unlock()
			w := httptest.NewRecorder()
			(&server{store: peer}).recordRecentResource(w, r)
			if w.Code != test.want || reads < 3 {
				t.Fatalf("recent returned %d after %d authorization reads", w.Code, reads)
			}
			recent, err := writer.RecentResources(t.Context(), f.data.Workspace.ID, test.user.ID, 10)
			if err != nil || test.remove && len(recent) != 0 || !test.remove && (len(recent) != 1 || recent[0].ResourceID != f.project) {
				t.Fatalf("unexpected recent projects: %v, err=%v", recent, err)
			}
			if state, err := peer.WorkspacePeerState(t.Context(), key); err != nil || state.Current {
				t.Fatalf("retry should leave the installed copy behind, current=%t err=%v", state.Current, err)
			}
		})
	}
}
