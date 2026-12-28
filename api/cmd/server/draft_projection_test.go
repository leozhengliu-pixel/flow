package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

// Restore the original full projection on the request's authorization
// facade before the handler reads the body. Keep the same mux patterns.
func draftWriteStack(t *testing.T, s *server, original bool, afterAuth func(http.HandlerFunc, *http.Request)) http.Handler {
	mux := http.NewServeMux()
	register := func(pattern string, next http.HandlerFunc) {
		if original && pattern == "DELETE /api/drafts/{id}" {
			next = func(w http.ResponseWriter, r *http.Request) { draftDiscardOriginal(s, w, r) }
		}
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodDelete {
				read, _ := r.Context().Value(coldAuthorizationReadKey{}).(*store.ColdMetadataRead)
				if read == nil || read.Store() == nil {
					t.Fatal("draft authorization lost the request's cold read")
				}
				if original {
					_, err := read.Store().PagedWorkspaceMetadata(r.Context(), workspaceKey(r), authUser(r).ID)
					personalCheck(t, err)
				}
			}
			if afterAuth != nil {
				afterAuth(next, r)
				return
			}
			next(w, r)
		})
	}
	register("POST /api/drafts", s.createDraft)
	register("PATCH /api/drafts/{id}", s.updateDraft)
	register("DELETE /api/drafts/{id}", s.deleteDraft)
	return s.withColdMetadataRouteMux(mux, s.authenticate(mux))
}

func TestDraftSaveDifferential(t *testing.T) {
	for driver, repo := range scaleServerTestStores(t) {
		t.Run(driver, func(t *testing.T) {
			f := resourceAccessScaleFixture(t, repo)
			base, seed := draftWriteSeed(t, f)
			// Both sides run without the outer error envelope.
			original, current := draftWriteStack(t, f.service, true, nil), draftWriteStack(t, f.service, false, nil)
			for _, tc := range []struct {
				suffix string
				status int
			}{
				{"", 201}, {"own", 200}, {"foreign", 404}, {"gone", 404}, {"issue", 400}, {"project", 400},
			} {
				run := func(handler http.Handler) any {
					seed()
					method, path := "POST", "/api/drafts"
					if tc.suffix != "" {
						method, path = "PATCH", path+"/"+base+tc.suffix
					}
					r := draftRequest(t.Context(), f, f.admin, method, path, `{"title":"Revised","body":"Saved","metadata":{"formValues":{"steps":"Answer"}}}`)
					r.Header.Set("X-Client-ID", "draft-tab")
					return draftWriteEffects(t, f, handler, r, tc.status)
				}
				if !reflect.DeepEqual(run(original), run(current)) {
					t.Errorf("save effects changed for %q", tc.suffix)
				}
			}
		})
	}
}

func TestDraftWriteAfterTeamRemoval(t *testing.T) {
	cfg := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo := openScaleServerTestStore(t, cfg)
	f := resourceAccessScaleFixture(t, repo)
	ws := f.data.Workspace
	team := createReferenceTeam(t, f, "DRF", true)
	member, user := resourceAccessScaleJoin(t, f, "Draft editor", idgen.New("draft-")+"@example.test", "member", team.ID)
	project := authRequest[domain.Project](t, f.admin, "POST", f.host.URL+"/api/projects", map[string]any{"name": "Private", "teamIds": []string{team.ID}}, ws.URLKey, 201)
	input := map[string]string{"type": "project_update", "resourceId": project.ID}
	draft := authRequest[domain.Draft](t, member, "POST", f.host.URL+"/api/drafts", input, ws.URLKey, 201)
	peer := openScaleServerTestStore(t, cfg)
	personalCheck(t, peer.ReloadWorkspaceFromSQLForTesting(t.Context(), ws.URLKey))
	for _, method := range []string{"POST", "PATCH", "DELETE"} {
		run := func(original bool) any {
			var result any
			path, body := "/api/drafts", fmt.Sprintf(`{"type":"project_update","resourceId":%q}`, project.ID)
			want := 400
			switch method {
			case "PATCH":
				path += "/" + draft.ID
				body = `{"body":"New text"}`
			case "DELETE":
				// Discard needs ownership even when the linked project is no longer visible.
				path += "/" + draft.ID
				body, want = "", 204
				personalCheck(t, repo.MutateWorkspace(workspaceFixtureContext(t.Context()), ws.URLKey, "test.drafts", "", nil, func(data *domain.Bootstrap) error {
					data.Drafts = []domain.Draft{draft}
					return nil
				}))
			}
			h := draftWriteStack(t, f.service, original, func(next http.HandlerFunc, r *http.Request) {
				// Remove the viewer after admission. Start the observations
				// after the peer's own journal entry has committed.
				personalCheck(t, peer.SetTeamMembership(t.Context(), ws.ID, team.ID, user.ID, "member", false))
				result = draftWriteEffects(t, f, next, r, want)
			})
			h.ServeHTTP(httptest.NewRecorder(), draftRequest(t.Context(), f, member, method, path, body))
			if result == nil {
				t.Fatal("team removal did not run after admission")
			}
			personalCheck(t, peer.SetTeamMembership(t.Context(), ws.ID, team.ID, user.ID, "member", true))
			return result
		}
		if !reflect.DeepEqual(run(true), run(false)) {
			t.Errorf("%s changed after team removal", method)
		}
	}
}

func TestDraftWriteStatements(t *testing.T) {
	for _, size := range []struct{ issues, projects, members, drafts int }{{10, 5, 5, 20}, {20000, 2500, 800, 1000}} {
		t.Run(fmt.Sprintf("%d-issues", size.issues), func(t *testing.T) {
			repo := scaleServerStore(t)
			f := resourceAccessScaleFixture(t, repo)
			ctx, ws, team := t.Context(), f.data.Workspace, f.data.Teams[0]
			repo.SeedAgentBudgetMembersForTesting(t, ws.URLKey, ws.ID, size.members-1)
			members, err := repo.ListMembers(ctx, ws.ID)
			personalCheck(t, err)
			if len(members) != size.members {
				t.Fatalf("seeded %d members", len(members))
			}
			repairFixtureJournal(t, repo)
			at := time.Now().UTC()
			personalCheck(t, repo.MutateWorkspace(workspaceFixtureContext(ctx), ws.URLKey, "test.drafts", "", nil, func(d *domain.Bootstrap) error {
				d.Members, d.Users = members, nil
				for _, m := range members {
					d.Users = append(d.Users, m.User)
				}
				for i := range size.projects {
					id := fmt.Sprintf("project_%d", i)
					d.Projects = append(d.Projects, domain.Project{ID: id, SlugID: id, Name: id, TeamIDs: []string{team.ID}, Status: f.data.ProjectStatuses[0], CreatedAt: at, UpdatedAt: at})
				}
				for i := range size.drafts {
					d.Drafts = append(d.Drafts, domain.Draft{ID: fmt.Sprintf("draft_%d", i), UserID: f.data.Viewer.ID, Type: "issue", CreatedAt: at, UpdatedAt: at})
				}
				return nil
			}))
			state := statesForTeam(&f.data, team.ID)[0]
			for offset := 0; offset < size.issues; offset += 1000 {
				batch := make([]domain.Issue, min(1000, size.issues-offset))
				for i := range batch {
					n := offset + i + 1
					id := fmt.Sprintf("issue_%d", n)
					batch[i] = domain.Issue{ID: id, Identifier: fmt.Sprintf("%s-%d", team.Key, n), Number: n, Title: id, Team: team, State: state, Creator: f.data.Viewer, Version: 1, CreatedAt: at, UpdatedAt: at}
				}
				personalCheck(t, repo.ImportIssues(store.WithColdTool(ctx), ws.URLKey, batch))
			}
			// Finish any coverage deferred by the final seed before counting request SQL.
			report, err := repo.PrepareBoundedMetadata(ctx)
			personalCheck(t, err)
			if !report.Ready {
				for {
					remaining, err := repo.RepairRecordJournal(ctx, ws.ID)
					personalCheck(t, err)
					if !remaining {
						break
					}
				}
				report, err = repo.PrepareBoundedMetadata(ctx)
				personalCheck(t, err)
				if !report.Ready {
					t.Fatalf("draft fixture not ready: incomplete collections=%d uncovered workspaces=%d", report.IncompleteCollections, report.UncoveredWorkspaces)
				}
			}
			personalCheck(t, repo.ReloadWorkspaceFromSQLForTesting(ctx, ws.URLKey))
			personalCheck(t, repo.RefreshInstalledMetadataSource(ctx, ws.URLKey))
			for _, q := range []struct {
				method, path, body string
				status             int
				directories        int64
			}{
				{"POST", "/api/drafts", `{"type":"issue","title":"Create"}`, 201, 1},
				{"PATCH", "/api/drafts/draft_0", `{"body":"Revision"}`, 200, 1},
				{"DELETE", "/api/drafts/draft_1", "", 204, 0},
			} {
				var total, dirs atomic.Int64
				measured := store.WithSQLStatementObserver(ctx, func(sql string) {
					total.Add(1)
					// SelectedMembers lists the directory once per viewer projection.
					if strings.Contains(sql, "ORDER BY lower(u.display_name),u.id") {
						dirs.Add(1)
					}
				})
				w := httptest.NewRecorder()
				f.host.Config.Handler.ServeHTTP(w, draftRequest(measured, f, f.admin, q.method, q.path, q.body))
				t.Logf("%s HTTP %d statements=%d member lists=%d", q.method, w.Code, total.Load(), dirs.Load())
				if w.Code != q.status || total.Load() == 0 || dirs.Load() != q.directories {
					t.Errorf("%s want HTTP %d and %d directory statements", q.method, q.status, q.directories)
				}
			}
		})
	}
}
