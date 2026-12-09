package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

type projectPointReadOutcome struct {
	Allowed bool
	Code    int
	Body    any
}

// TestScaleProjectPointReadsDifferential compares project detail, updates
// (plain, windowed pages and windowed update fragments) and history through
// the real authorization middleware and handlers in three ways: the legacy
// store, the bounded store as served now, and the bounded store with the
// point authorization's authority withheld from the handler, which is the
// path that resolves access again. Every owner, admin, member, guest and
// private-team principal is paired with session, unrestricted, selected-empty
// and selected-team credentials over public, mixed, private and nested-team
// projects. Responses must be identical. A final case revokes the authority
// between authorization and handler.
func TestScaleProjectPointReadsDifferential(t *testing.T) {

	t.Setenv("FLOW_CONNECTOR_SECRET_KEY", base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{43}, 32)))
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	t.Run(config.Driver, func(t *testing.T) {
		repo := openScaleServerTestStore(t, config)
		f := setupPolicyDifferential(t, repo)
		if err := f.service.stopDeliveryScheduler(t.Context()); err != nil {
			t.Fatal(err)
		}
		workspace := f.data.Workspace.URLKey
		prefix := idgen.New("point-reads-")
		public, mixed, private, nested := prefix+"public", prefix+"mixed", prefix+"private", prefix+"nested"
		visibleRef, hiddenRef := prefix+"visible-ref", prefix+"hidden-ref"
		visibleInitiative, hiddenInitiative := prefix+"visible-initiative", prefix+"hidden-initiative"
		at := time.Date(2026, 11, 20, 8, 0, 0, 0, time.UTC)
		var privateTeam, childTeam string
		if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "scale_p21.point_reads_seed", "", nil, func(data *domain.Bootstrap) error {
			for _, project := range data.Projects {
				if project.ID == "m2-unrelated" {
					privateTeam = project.TeamIDs[0]
				}
			}
			for _, team := range data.Teams {
				if privateTeam != "" && data.TeamSettings[team.ID].ParentTeamID == privateTeam {
					childTeam = team.ID
				}
			}
			if privateTeam == "" || childTeam == "" {
				t.Fatal("fixture lacks the private team or its child")
			}
			status := data.ProjectStatuses[0]
			lead := data.Viewer
			data.Projects = append(data.Projects,
				domain.Project{ID: public, Name: "Public point project", SlugID: "public-point-0123456789", TeamIDs: []string{f.public}, Status: status, Lead: &lead, Description: "Public description"},
				domain.Project{ID: mixed, Name: "Mixed point project", TeamIDs: []string{f.public, privateTeam}, Status: status},
				domain.Project{ID: private, Name: "Private point project", TeamIDs: []string{privateTeam}, Status: status},
				domain.Project{ID: nested, Name: "Nested point project", TeamIDs: []string{childTeam}, Status: status},
				domain.Project{ID: visibleRef, Name: "Visible reference", TeamIDs: []string{f.public}, Status: status},
				domain.Project{ID: hiddenRef, Name: "Hidden reference", TeamIDs: []string{privateTeam}, Status: status},
			)
			data.Initiatives = append(data.Initiatives,
				domain.Initiative{ID: visibleInitiative, Name: "Visible initiative", ProjectIDs: []string{visibleRef}},
				domain.Initiative{ID: hiddenInitiative, Name: "Hidden initiative", ProjectIDs: []string{hiddenRef}},
			)
			actor := domain.User{ID: prefix + "actor", Name: "Application actor", App: true, OAuthClientID: "point-reads-client", AppTeamIDs: []string{f.public, privateTeam, childTeam}}
			diff := &domain.PulseDiff{
				Status:        &domain.PulseValueChange{From: "Planned", To: "Started"},
				Projects:      &domain.PulseProjectsChange{Added: []domain.PulseRef{{ID: visibleRef}, {ID: hiddenRef}, {ID: "missing"}}, Removed: []domain.PulseRef{{ID: hiddenRef}}},
				Initiatives:   &domain.PulseProjectsChange{Added: []domain.PulseRef{{ID: visibleInitiative}, {ID: hiddenInitiative}}},
				ProgressSince: &domain.PulseProgressChange{Date: at, From: 10, To: 40},
				Milestones:    []domain.PulseMilestoneChange{{ID: "milestone", Name: "Milestone", To: 50}},
			}
			for _, id := range []string{public, mixed, private, nested} {
				data.ProjectUpdates[id] = []domain.ProjectUpdate{
					{ID: id + "-first", ProjectID: id, Body: strings.Repeat("First update. ", 200), Health: "onTrack", User: actor, CreatedAt: at, Diff: diff,
						Snapshot: &domain.PulseSnapshot{Status: "Started", Lead: strings.Repeat("Snapshot lead. ", 200)},
						Comments: []domain.Comment{{ID: id + "-comment", Body: "Update comment", User: actor}}, Reactions: map[string][]string{"like": {actor.ID}}},
					{ID: id + "-second", ProjectID: id, Body: "Second update", Health: "atRisk", User: data.Viewer, CreatedAt: at.Add(-time.Hour),
						Diff: &domain.PulseDiff{Projects: &domain.PulseProjectsChange{Removed: []domain.PulseRef{}}}},
					{ID: id + "-third", ProjectID: id, Body: "Third update", User: actor, CreatedAt: at.Add(-2 * time.Hour), Snapshot: &domain.PulseSnapshot{Status: "Planned"}},
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		for _, id := range []string{public, mixed, private, nested} {
			if err := repo.AppendAuditEntries(t.Context(), f.data.Workspace.ID, domain.AuditLogEntry{ID: id + "-audit", Actor: f.data.Viewer, Action: "updated", ResourceType: "project", ResourceID: id, Metadata: map[string]any{"title": "Point history"}, CreatedAt: at}); err != nil {
				t.Fatal(err)
			}
		}
		tokens := map[string]string{}
		for _, principal := range f.principals {
			_, token, err := repo.Login(t.Context(), principal.user.Email, "p03-fixture-password")
			if err != nil {
				t.Fatal(err)
			}
			tokens[principal.user.ID] = token
		}
		// Compare the handoff and compatibility paths on an installed SQL
		// generation. The stale-source regression exercises recovery separately.
		if err := f.probe.ReloadWorkspace(t.Context(), workspace); err != nil {
			t.Fatal(err)
		}

		const (
			legacyMode   = "legacy"
			boundedMode  = "bounded"
			resolvedMode = "bounded-resolved"
		)
		// authorize runs the authorization middleware and returns the request
		// the handler receives, or the refusal.
		authorize := func(t *testing.T, mode string, user domain.User, key *domain.APIKey, target string) (*http.Request, *httptest.ResponseRecorder, bool, func(), *int) {
			t.Helper()
			source := repo
			if mode != legacyMode {
				source = f.probe
			}
			request := f.literalRequest(user, key, nil)
			request.Method = http.MethodGet
			var err error
			if request.URL, err = url.Parse(target); err != nil {
				t.Fatal(err)
			}
			request.AddCookie(&http.Cookie{Name: sessionCookieName, Value: tokens[user.ID]})
			request, release := beginRequestResourceReads(request)
			statements := new(int)
			request = request.WithContext(store.WithSQLStatementObserver(request.Context(), func(string) { *statements++ }))
			w := httptest.NewRecorder()
			allowed := (&server{store: source}).authorizeWorkspaceRequest(w, request, user)
			return request, w, allowed, release, statements
		}
		serve := func(t *testing.T, mode string, request *http.Request, w *httptest.ResponseRecorder, window bool) projectPointReadOutcome {
			t.Helper()
			source := repo
			if mode != legacyMode {
				source = f.probe
			}
			if mode == resolvedMode {
				ctx := context.WithValue(request.Context(), pointResourceAuthorityKey{}, (*pointResourceAuthority)(nil))
				request = request.WithContext(context.WithValue(ctx, projectPointReadKey{}, (*projectPointRead)(nil)))
			}
			service := &server{store: source}
			mux := http.NewServeMux()
			mux.HandleFunc("GET /api/projects/{id}", service.getProjectRecord)
			mux.HandleFunc("GET /api/projects/{id}/updates", service.listProjectUpdates)
			mux.HandleFunc("GET /api/projects/{id}/history", service.projectHistory)
			mux.ServeHTTP(w, request)
			var body any
			if w.Body.Len() > 0 {
				if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
					t.Fatalf("%s response is not JSON: %d %.200s", request.URL, w.Code, w.Body.String())
				}
			}
			if object, ok := body.(map[string]any); ok && window {
				if next, _ := object["nextCursor"].(string); next != "" {
					// Sealed cursors carry a nonce; every mode consumes the
					// legacy cursor below.
					object["nextCursor"] = "<cursor>"
				}
			}
			return projectPointReadOutcome{true, w.Code, body}
		}
		call := func(t *testing.T, mode string, user domain.User, key *domain.APIKey, target string) (projectPointReadOutcome, string, int) {
			t.Helper()
			request, w, allowed, release, statements := authorize(t, mode, user, key, target)
			defer release()
			if !allowed {
				return projectPointReadOutcome{false, w.Code, nil}, "", *statements
			}
			window := strings.Contains(target, "window=1")
			raw := w
			got := serve(t, mode, request, raw, window)
			next := ""
			if window {
				var page struct {
					NextCursor string `json:"nextCursor"`
				}
				_ = json.Unmarshal(raw.Body.Bytes(), &page)
				next = page.NextCursor
			}
			release()
			if mode != legacyMode && (f.probe.MetadataWorkUsedForTesting() != 0 || f.probe.WorkspaceMetadataDecodes() != 0) {
				t.Fatalf("%s %s retained metadata work or decoded the whole workspace", mode, target)
			}
			return got, next, *statements
		}
		successes, refusals, historyRows, authorityReuses := 0, 0, 0, 0
		compare := func(t *testing.T, user domain.User, key *domain.APIKey, target string) (projectPointReadOutcome, string) {
			t.Helper()
			legacy, next, _ := call(t, legacyMode, user, key, target)
			bounded, _, boundedSQL := call(t, boundedMode, user, key, target)
			resolved, _, resolvedSQL := call(t, resolvedMode, user, key, target)
			if !reflect.DeepEqual(legacy, bounded) {
				t.Fatalf("%s legacy and bounded differ: %s", target, policyFirstDifference(legacy, bounded))
			}
			if !reflect.DeepEqual(resolved, bounded) {
				t.Fatalf("%s bounded with re-resolved access and bounded with the handed-off authority differ: %s", target, policyFirstDifference(resolved, bounded))
			}
			if legacy.Allowed {
				successes++
				if strings.HasSuffix(target, "/history") && legacy.Code == http.StatusOK {
					if boundedSQL >= resolvedSQL {
						t.Fatalf("%s history did not reuse the authorization's authority: %d SQL statements, %d when resolving again", target, boundedSQL, resolvedSQL)
					}
					authorityReuses++
					if total, _ := legacy.Body.(map[string]any)["total"].(float64); total > 0 {
						historyRows++
					}
				}
			} else {
				refusals++
			}
			return legacy, next
		}
		f.matrix(t, func(t *testing.T, user domain.User, key *domain.APIKey) {
			for _, project := range []string{public, mixed, private, nested} {
				base := "/api/projects/" + project
				compare(t, user, key, base)
				compare(t, user, key, base+"/history")
				compare(t, user, key, base+"/updates")
				compare(t, user, key, base+"/updates?window=1&update="+url.QueryEscape(project+"-first"))
				compare(t, user, key, base+"/updates?window=1&update=missing-update")
				query := url.Values{"window": {"1"}, "limit": {"1"}}
				for page := 0; ; page++ {
					got, next := compare(t, user, key, base+"/updates?"+query.Encode())
					if !got.Allowed || got.Code != http.StatusOK || next == "" {
						break
					}
					if page > 3 {
						t.Fatal("update window did not terminate")
					}
					query.Set("cursor", next)
				}
			}
		})
		if successes == 0 || refusals == 0 || historyRows == 0 || authorityReuses == 0 {
			t.Fatal("matrix lost its allowed, refused or admin history controls", successes, refusals, historyRows, authorityReuses)
		}
		t.Logf("compared %d allowed and %d refused requests; %d histories reused the authorization's authority", successes, refusals, authorityReuses)
		t.Run("stale", func(t *testing.T) {
			database := &scaleDatabase{config: config, key: workspace}
			t.Cleanup(func() { _ = database.sqlDB(t).Close() })
			metadataReloadSourceExec(t, database, `UPDATE workspace_cache_revisions SET revision=revision+1 WHERE workspace_key=? AND kind='metadata'`, workspace)
			member := f.principals[2].user
			parentMember := f.principals[4].user
			key := &domain.APIKey{TeamRestriction: "selected", TeamIDs: []string{f.public}, Scopes: []string{"read"}}
			for _, test := range []struct {
				ref, suffix string
				user        domain.User
				credential  *domain.APIKey
			}{
				{mixed, "/updates", member, key},
				{nested, "/updates", parentMember, nil},
				{private, "/history", member, nil},
				{"public-point-0123456789", "/updates", member, nil},
				{"0123456789", "/history", member, nil},
			} {
				target := "/api/projects/" + test.ref + test.suffix
				want, _, _ := call(t, legacyMode, test.user, test.credential, target)
				got, _, _ := call(t, boundedMode, test.user, test.credential, target)
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("%s stale read differs: %s", target, policyFirstDifference(want, got))
				}
			}
			if err := f.probe.ReloadWorkspace(t.Context(), workspace); err != nil {
				t.Fatal(err)
			}
		})

		t.Run("revocation", func(t *testing.T) {
			admin := f.principals[1].user
			targets := []string{"/api/projects/" + private + "/history", "/api/projects/" + private + "/updates?window=1&limit=1"}
			before, _, _ := call(t, boundedMode, admin, nil, targets[0])
			if total, _ := before.Body.(map[string]any)["total"].(float64); before.Code != http.StatusOK || total != 1 {
				t.Fatal("admin history control missing before revocation", before)
			}
			type held struct {
				request *http.Request
				release func()
			}
			// Authorize everything first; the handlers run after revocation.
			authorized := map[string][]held{}
			for _, stage := range []string{"demoted", "suspended"} {
				for _, target := range targets {
					for _, mode := range []string{boundedMode, resolvedMode} {
						request, w, allowed, release, _ := authorize(t, mode, admin, nil, target)
						if !allowed {
							release()
							t.Fatalf("admin was refused %s before revocation: %d", target, w.Code)
						}
						t.Cleanup(release)
						authorized[stage+mode+target] = append(authorized[stage+mode+target], held{request, release})
					}
				}
			}
			for _, stage := range []string{"demoted", "suspended"} {
				var err error
				if stage == "demoted" {
					err = repo.UpdateMemberRole(t.Context(), f.data.Workspace.ID, admin.ID, "member")
				} else {
					err = repo.SuspendMember(t.Context(), f.data.Workspace.ID, admin.ID)
				}
				if err != nil {
					t.Fatal(err)
				}
				for _, target := range targets {
					window := strings.Contains(target, "window=1")
					// Window negotiation checks the epoch before the handler can finish.
					staleStatus := http.StatusServiceUnavailable
					if window {
						staleStatus = http.StatusForbidden
					}
					outcomes := map[string]projectPointReadOutcome{}
					for _, mode := range []string{boundedMode, resolvedMode} {
						entry := authorized[stage+mode+target][0]
						w := httptest.NewRecorder()
						outcomes[mode] = serve(t, mode, entry.request, w, window)
						entry.release()
						retryAfter := w.Header().Get("Retry-After")
						if mode == boundedMode && (w.Code != staleStatus || staleStatus == http.StatusServiceUnavailable && retryAfter == "") {
							t.Fatalf("%s %s stale authority answered %d with Retry-After %q, want %d: %v", stage, target, w.Code, retryAfter, staleStatus, outcomes[mode].Body)
						}
					}
					if strings.HasSuffix(target, "/history") {
						resolved := outcomes[resolvedMode]
						page, _ := resolved.Body.(map[string]any)
						if total, _ := page["total"].(float64); resolved.Code == http.StatusOK && total != 0 {
							t.Fatalf("%s admin still read audit history after revocation: %+v", stage, resolved)
						}
					}
					if stage == "suspended" && outcomes[resolvedMode].Code == http.StatusOK {
						t.Fatalf("suspended member still read %s: %+v", target, outcomes[resolvedMode])
					}
					request, w, allowed, release, _ := authorize(t, boundedMode, admin, nil, target)
					fresh := projectPointReadOutcome{Allowed: allowed, Code: w.Code}
					if allowed {
						fresh = serve(t, boundedMode, request, w, window)
					}
					release()
					if stage == "suspended" {
						if fresh.Allowed || fresh.Code != http.StatusForbidden {
							t.Fatalf("fresh authorization for suspended member on %s: %+v", target, fresh)
						}
					} else {
						if !fresh.Allowed || fresh.Code != http.StatusOK {
							t.Fatalf("team member lost project access on %s after demotion: %+v", target, fresh)
						}
						if strings.HasSuffix(target, "/history") {
							page, _ := fresh.Body.(map[string]any)
							if total, ok := page["total"].(float64); !ok || total != 0 {
								t.Fatalf("demoted member still read audit history: %+v", fresh)
							}
						}
					}
				}
			}
		})
	})
}
