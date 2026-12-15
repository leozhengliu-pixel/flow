package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

type extendedPointFixture struct {
	documentReadAuthorityFixture
	sessions                                  map[string]string
	issue, privateIssue, childIssue, formerID string
}

func seedExtendedPointFixture(t *testing.T, repo *store.SQLiteStore) extendedPointFixture {
	t.Helper()
	d := seedDocumentReadAuthority(t, repo, 1024)
	f := extendedPointFixture{documentReadAuthorityFixture: d, sessions: map[string]string{}, formerID: "PA-419"}
	f.issue, f.privateIssue, f.childIssue = d.prefix+"issue", d.prefix+"private-issue", d.prefix+"child-issue"
	workspace := f.data.Workspace.URLKey
	publicTeam := f.policyDifferentialFixture.public
	for _, name := range []string{"suspended", "removed"} {
		_, user := resourceAccessScaleJoin(t, f.scalePlatformFixture, name, idgen.New("point-routes-user-")+"@example.test", "member")
		f.principals = append(f.principals, policyFixturePrincipal{name, user})
	}
	stamp := time.Date(2026, time.February, 1, 8, 0, 0, 0, time.UTC)
	if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "point_routes.seed", "", nil, func(data *domain.Bootstrap) error {
		public, private, child := domain.Team{}, domain.Team{}, domain.Team{}
		for _, team := range data.Teams {
			switch {
			case team.ID == publicTeam:
				public = team
			case strings.HasPrefix(team.ID, "m2-private-"):
				private = team
			case strings.HasPrefix(team.ID, "m2-child-"):
				child = team
			}
		}
		state := domain.WorkflowState{ID: d.prefix + "backlog", Type: "backlog", TeamID: public.ID}
		data.States = append(data.States, state)
		settings := data.TeamSettings[public.ID]
		settings.TeamID, settings.TriageEnabled = public.ID, true
		data.TeamSettings[public.ID] = settings
		data.WorkspaceSettings.FeatureFlags["triage-intelligence"] = true
		data.Issues = append(data.Issues,
			domain.Issue{ID: f.issue, Identifier: "PA-420", PreviousIdentifiers: []string{f.formerID}, Title: "Public triage issue", Creator: f.principals[2].user, Team: public, State: state, SuggestionsGeneratedAt: &stamp, SuggestionsSource: "heuristic", UpdatedAt: stamp},
			domain.Issue{ID: f.privateIssue, Identifier: "PA-421", Title: "Private issue", Creator: f.principals[1].user, Team: private, State: state, Permissions: []domain.IssuePermission{{SubjectType: "user", SubjectID: f.principals[3].user.ID, Role: "editor"}}},
			domain.Issue{ID: f.childIssue, Identifier: "PA-422", Title: "Child issue", Creator: f.principals[1].user, Team: child, State: state, ParentID: &f.privateIssue},
		)
		data.Labels = append(data.Labels,
			domain.IssueLabel{ID: d.prefix + "workspace-label", Name: "Workspace label", Scope: "workspace"},
			domain.IssueLabel{ID: d.prefix + "private-label", Name: "Private label", Scope: private.ID},
		)
		data.IssueSuggestions = append(data.IssueSuggestions,
			domain.IssueSuggestion{ID: d.prefix + "self-suggestion", IssueID: f.issue, State: "active", Type: "similarIssue", SuggestedIssueID: f.issue},
			domain.IssueSuggestion{ID: d.prefix + "related", IssueID: f.issue, State: "active", Type: "relatedIssue", SuggestedIssueID: f.childIssue},
			domain.IssueSuggestion{ID: d.prefix + "project-suggestion", IssueID: f.issue, State: "active", Type: "project", SuggestedProjectID: d.prefix + "project-private"},
			domain.IssueSuggestion{ID: d.prefix + "team-suggestion", IssueID: f.issue, State: "active", Type: "team", SuggestedTeamID: private.ID},
			domain.IssueSuggestion{ID: d.prefix + "dismissed", IssueID: f.issue, State: "dismissed", Type: "team", SuggestedTeamID: public.ID},
		)
		for _, target := range []string{"workspace-label", "private-label", "missing-label"} {
			data.IssueSuggestions = append(data.IssueSuggestions, domain.IssueSuggestion{
				ID: d.prefix + target + "-suggestion", IssueID: f.issue, State: "active", Type: "label", SuggestedLabelID: d.prefix + target,
			})
		}
		for i := range data.Projects {
			if data.Projects[i].ID == d.prefix+"project-public" {
				data.Projects[i].PreviousSlugIDs = []string{d.prefix + "former-project"}
				data.Projects[i].Customers = []string{d.prefix + "customer"}
				data.Projects[i].Resources = append(data.Projects[i].Resources, domain.ProjectResource{ID: d.prefix + "project-embedded", Type: "document", Title: "Embedded project document"})
			}
		}
		data.Customers = append(data.Customers, domain.Customer{ID: d.prefix + "customer", Name: "Point customer"})
		data.Initiatives = append(data.Initiatives, domain.Initiative{
			ID: d.prefix + "initiative", LeadTeamID: publicTeam, ProjectIDs: []string{d.prefix + "project-public"},
			Resources: []domain.InitiativeResource{{ID: d.prefix + "initiative-resource", DocumentID: d.prefix + "initiative-embedded", Type: "document", Title: "Embedded initiative document"}},
		})
		data.ReleasePipelines = append(data.ReleasePipelines, domain.ReleasePipeline{ID: d.prefix + "pipeline", TeamIDs: []string{private.ID}})
		data.Releases = append(data.Releases,
			domain.Release{ID: d.prefix + "release", ProjectIDs: []string{d.prefix + "project-private"}, IssueIDs: []string{f.childIssue}},
			domain.Release{ID: d.prefix + "pipeline-release", PipelineID: d.prefix + "pipeline"},
		)
		data.SavedViews = append(data.SavedViews,
			domain.SavedView{ID: d.prefix + "view", Scope: "personal", OwnerID: f.principals[2].user.ID},
			domain.SavedView{ID: d.prefix + "team-view", Scope: "team", TeamID: private.ID, ProjectID: d.prefix + "project-private"},
		)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, principal := range f.principals {
		_, token, err := repo.Login(t.Context(), principal.user.Email, "p03-fixture-password")
		if err != nil {
			t.Fatal(principal.name, err)
		}
		f.sessions[principal.user.ID] = token
	}
	if err := repo.SuspendMember(t.Context(), f.data.Workspace.ID, f.principals[5].user.ID); err != nil {
		t.Fatal(err)
	}
	if err := repo.RemoveMember(t.Context(), f.data.Workspace.ID, f.principals[6].user.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.probe.RefreshInstalledMetadataViewForTesting(t.Context(), repo, workspace); err != nil {
		t.Fatal(err)
	}
	return f
}

func TestScaleExtendedPointRoutesDifferential(t *testing.T) {
	documentReadAuthorityEnv(t)

	for name, repo := range scaleServerTestStores(t) {
		t.Run(name, func(t *testing.T) {
			f := seedExtendedPointFixture(t, repo)
			project := "/api/projects/" + f.prefix + "project-public"
			doc := "/api/documents/"
			issue := "/api/issue-records/"
			routes := []documentAuthRoutesRoute{
				{"project-detail", "GET", project, nil},
				{"project-old-slug", "GET", "/api/projects/" + f.prefix + "former-project", nil},
				{"project-private", "GET", "/api/projects/" + f.prefix + "project-private", nil},
				{"project-updates", "GET", project + "/updates", nil},
				{"project-history", "GET", project + "/history", nil},
				{"issue-labels", "GET", "/api/issue-labels?first=13", nil},
				{"presence-issue", "POST", "/api/realtime/presence", map[string]any{"clientId": "point-matrix", "issueId": f.childIssue}},
				{"presence-document", "POST", "/api/realtime/presence", map[string]any{"clientId": "point-matrix", "documentId": f.inherited}},
				{"presence-inactive", "POST", "/api/realtime/presence", map[string]any{"clientId": "point-matrix", "active": false}},
				{"attachment", "POST", doc + f.public + "/attachments", nil},
				{"attachment-inherited", "POST", doc + f.inherited + "/attachments", nil},
				{"trash", "DELETE", doc + f.private, nil},
				{"trash-previous-slug", "DELETE", doc + f.prefix + "public-old", nil},
				{"triage", "GET", issue + f.issue + "/suggestions", nil},
				{"triage-alias", "GET", issue + f.formerID + "/suggestions", nil},
				{"triage-legacy-denial", "GET", "/api/issues/" + f.issue + "/suggestions", nil},
				{"triage-refresh", "POST", issue + f.formerID + "/suggestions/refresh", nil},
				{"triage-refresh-inherited", "POST", issue + f.childIssue + "/suggestions/refresh", nil},
				{"agent-task-poll", "GET", "/api/agent-tasks?issueId=" + f.issue, nil},
			}
			for _, pair := range []struct{ kind, id string }{
				{"issue", f.privateIssue}, {"project", f.prefix + "project-private"}, {"initiative", f.prefix + "initiative"},
				{"member", f.principals[1].user.ID}, {"document", f.inherited}, {"customer", f.prefix + "customer"},
				{"document", f.prefix + "project-embedded"}, {"document", f.prefix + "initiative-embedded"},
				{"release", f.prefix + "release"}, {"release", f.prefix + "pipeline-release"},
				{"view", f.prefix + "view"}, {"view", f.prefix + "team-view"}, {"project", "missing"},
			} {
				routes = append(routes, documentAuthRoutesRoute{"recent-" + pair.kind + "-" + pair.id, "POST", "/api/recent", map[string]string{"type": pair.kind, "id": pair.id}})
			}
			documentAuthRoutesCredentials(f.policyDifferentialFixture, func(name string, user domain.User, key *domain.APIKey) {
				for _, route := range routes {
					t.Run(name+"/"+route.name, func(t *testing.T) {
						old := extendedPointRouteCall(t, f, key, user, route, true)
						got := extendedPointRouteCall(t, f, key, user, route, false)
						if route.name == "triage" || route.name == "triage-alias" {
							for _, outcome := range []documentAuthRoutesOutcome{old, got} {
								if bytes.Contains(outcome.Body, []byte(f.prefix+"self-suggestion")) {
									t.Fatal("triage reader returned a stored self-target")
								}
							}
						}
						if old.Code != got.Code || !reflect.DeepEqual(old.Body, got.Body) {
							if route.path == "/api/realtime/presence" && old.Code == http.StatusOK && got.Code == old.Code {
								t.Fatalf("roster: before=%v after=%v", pointRosterClients(old.Body), pointRosterClients(got.Body))
							}
							t.Fatalf("before=%d %.600s after=%d %.600s", old.Code, old.Body, got.Code, got.Body)
						}
					})
				}
			})
			t.Logf("compared %d routes across seven principals and five credential shapes", len(routes))
		})
	}
}

func pointRosterClients(body []byte) []string {
	var roster []domain.Presence
	_ = json.Unmarshal(body, &roster)
	clients := make([]string, 0, len(roster))
	for _, item := range roster {
		clients = append(clients, item.ClientID)
	}
	return clients
}

func extendedPointRouteCall(t *testing.T, f extendedPointFixture, key *domain.APIKey, user domain.User, route documentAuthRoutesRoute, old bool) documentAuthRoutesOutcome {
	t.Helper()
	r := f.literalRequest(user, key, route.body)
	target := httptest.NewRequest(route.method, route.path, r.Body)
	target.Header = r.Header.Clone()
	target.Header.Set("X-Flow-Issue-Collection", "paged")
	ctx := r.Context()
	if old {
		ctx = context.WithValue(ctx, legacyPointRouteKey{}, true)
		ctx = context.WithValue(ctx, legacyAgentTaskCredentialsKey{}, true)
		if recentPointRequest(target) {
			var scope *store.ColdScope
			ctx, scope = store.WithColdScope(ctx, "POST /api/recent")
			defer scope.Close()
		}
	}
	target = target.WithContext(ctx)
	req, release := beginRequestResourceReads(target)
	defer release()
	s := &server{store: f.probe, realtime: newRealtimeHub()}
	if presencePointRequest(target) {
		roster := make(map[string]domain.Presence)
		seen := time.Now().Add(-time.Minute / 2)
		for i, item := range []struct{ client, issue, document string }{
			{"public-issue", f.issue, ""}, {"another-public-issue", f.issue, ""}, {"private-issue", f.privateIssue, ""},
			{"public-document", "", f.public}, {"inherited-document", "", f.inherited}, {"guest-granted-document", "", f.granted},
		} {
			roster[item.client] = domain.Presence{ClientID: item.client, User: f.principals[1].user, IssueID: item.issue, DocumentID: item.document, LastSeenAt: seen.Add(time.Duration(i) * time.Second)}
		}
		s.realtime.presence[f.data.Workspace.URLKey] = roster
	}
	w := httptest.NewRecorder()
	mux := http.NewServeMux()
	if route.method == http.MethodGet {
		mux.HandleFunc("GET /api/projects/{id}", s.getProjectRecord)
		mux.HandleFunc("GET /api/projects/{id}/updates", s.listProjectUpdates)
		mux.HandleFunc("GET /api/projects/{id}/history", s.projectHistory)
		mux.HandleFunc("GET /api/issue-labels", func(w http.ResponseWriter, r *http.Request) {
			if old {
				(&server{store: f.repository}).listIssueLabelsConnection(w, r)
			} else {
				s.listIssueLabelsConnection(w, r)
			}
		})
		mux.HandleFunc("GET /api/issue-records/{id}/suggestions", s.listIssueSuggestions)
		mux.HandleFunc("GET /api/issues/{id}/suggestions", s.listIssueSuggestions)
		mux.HandleFunc("GET /api/agent-tasks", s.listApplicationAgentTasks)
	} else {
		mux.HandleFunc("POST /api/recent", s.recordRecentResource)
		mux.HandleFunc("POST /api/realtime/presence", s.updatePresence)
	}
	var next http.Handler = mux
	if strings.HasPrefix(route.name, "attachment") || strings.HasPrefix(route.name, "trash") || strings.HasPrefix(route.name, "triage-refresh") {
		// Compare authorization before a mutation or background generation.
		next = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	}
	if key == nil {
		req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: f.sessions[user.ID]})
		s.authenticate(next).ServeHTTP(w, req)
	} else if !apiKeyAllowsRequest(req, *key) {
		writeError(w, http.StatusUnauthorized, "Invalid authorization credentials")
	} else if s.authorizeWorkspaceRequest(w, req, user) {
		next.ServeHTTP(w, req)
	}
	body := slices.Clone(w.Body.Bytes())
	if route.path == "/api/realtime/presence" && w.Code == http.StatusOK {
		var roster []domain.Presence
		if err := json.Unmarshal(body, &roster); err != nil {
			t.Fatal(err)
		}
		for i := range roster {
			roster[i].LastSeenAt = time.Time{}
		}
		body, _ = json.Marshal(roster)
	}
	return documentAuthRoutesOutcome{Code: w.Code, Body: bytes.TrimSpace(body)}
}

func TestRecentStalePointDifferential(t *testing.T) {
	documentReadAuthorityEnv(t)
	for name, repo := range scaleServerTestStores(t) {
		t.Run(name, func(t *testing.T) {
			f := seedExtendedPointFixture(t, repo)
			workspace := f.data.Workspace.URLKey
			if err := f.probe.ReloadWorkspace(t.Context(), workspace); err != nil {
				t.Fatal(err)
			}
			if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "test.recent_peer", "", "", func(data *domain.Bootstrap) error {
				data.Customers = append(data.Customers, domain.Customer{ID: f.prefix + "peer"})
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			fresh, err := repo.BoundedMetadataViewForWorkspacesForTesting(t.Context(), workspace)
			if err != nil {
				t.Fatal(err)
			}
			if err := fresh.ReloadWorkspace(t.Context(), workspace); err != nil {
				t.Fatal(err)
			}
			documentAuthRoutesCredentials(f.policyDifferentialFixture, func(name string, user domain.User, key *domain.APIKey) {
				for _, pair := range []struct{ kind, id string }{
					{"issue", f.privateIssue}, {"project", f.prefix + "project-private"}, {"initiative", f.prefix + "initiative"},
					{"member", f.principals[1].user.ID}, {"customer", f.prefix + "peer"}, {"document", f.inherited},
					{"document", f.granted}, {"document", f.private}, {"document", f.prefix + "project-embedded"},
					{"document", f.prefix + "initiative-embedded"}, {"document", "missing"}, {"release", f.prefix + "release"},
					{"release", f.prefix + "pipeline-release"}, {"view", f.prefix + "view"}, {"view", f.prefix + "team-view"},
				} {
					check := func(view *store.SQLiteStore) (bool, error) {
						point, allowed, err := view.BeginRecentAuthorization(t.Context(), workspace, user.ID, key, pair.kind, pair.id)
						if err != nil {
							return false, err
						}
						defer point.Close()
						return allowed, point.Validate(t.Context())
					}
					want, wantErr := check(fresh)
					got, err := check(f.probe)
					if got != want || !errors.Is(err, wantErr) {
						t.Fatalf("%s %s %s: stale=%v/%v installed=%v/%v", name, pair.kind, pair.id, got, err, want, wantErr)
					}
				}
			})
		})
	}
}
