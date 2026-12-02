package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

// publicDirectoryRoutes are the team, user and workflow-state directories
// with the queries each comparison sends: filters, archive switches, both
// pagination directions and the orderings they accept.
var publicDirectoryRoutes = []struct {
	pattern string
	path    string
	handler func(*server) http.HandlerFunc
}{
	{"GET /api/teams", "/api/teams", func(s *server) http.HandlerFunc { return s.listTeamsConnection }},
	{"GET /api/users", "/api/users", func(s *server) http.HandlerFunc { return s.listUsersConnection }},
	{"GET /api/workflow-states", "/api/workflow-states", func(s *server) http.HandlerFunc { return s.listWorkflowStatesConnection }},
}

// seedPublicDirectory adds workflow states with sub-team inheritance, a team
// parent, an archived team and a retired team to the policy fixture.
func seedPublicDirectory(t *testing.T, f policyDifferentialFixture, prefix string) (private, child string) {
	t.Helper()
	at := time.Date(2025, 4, 5, 6, 7, 8, 9, time.UTC)
	if err := f.repository.MutateWorkspace(t.Context(), f.data.Workspace.URLKey, "public_directory.fixture", "", nil, func(data *domain.Bootstrap) error {
		for _, team := range data.Teams {
			switch {
			case strings.HasPrefix(team.ID, "m2-private-"):
				private = team.ID
			case strings.HasPrefix(team.ID, "m2-child-"):
				child = team.ID
			}
		}
		settings := data.TeamSettings[child]
		settings.InheritWorkflowStatuses = true
		data.TeamSettings[child] = settings
		if data.TeamParents == nil {
			data.TeamParents = map[string]string{}
		}
		data.TeamParents[child] = private
		data.Teams = append(data.Teams,
			domain.Team{ID: prefix + "archived", Key: prefix + "archived", Name: "Archived team", ArchivedAt: &at, CreatedAt: &at},
			domain.Team{ID: prefix + "retired", Key: prefix + "retired", Name: "Retired team", RetiredAt: &at, UpdatedAt: &at},
		)
		for index, team := range []string{f.public, private, child} {
			for position, kind := range []string{"backlog", "started", "completed"} {
				data.States = append(data.States, domain.WorkflowState{
					ID: fmt.Sprintf("%s%d-%s", prefix, index, kind), TeamID: team, Name: strings.ToUpper(kind[:1]) + kind[1:],
					Color: "#123456", Type: kind, Position: float64(3 - position),
				})
			}
		}
		// A child state is shadowed by inheritance; equal positions order by name.
		data.States = append(data.States, domain.WorkflowState{ID: prefix + "tie", TeamID: f.public, Name: "Another", Type: "started", Position: 2})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if private == "" || child == "" {
		t.Fatal("policy fixture has no private or child team")
	}
	return private, child
}

func publicDirectoryQueries(path, public, private, child string) []string {
	switch path {
	case "/api/teams":
		return []string{"", "includeArchived=true", "first=2", "last=2&orderBy=updatedAt", "filter=" + url.QueryEscape(`{"private":{"eq":true}}`), "filter=" + url.QueryEscape(`{"parent":{"id":{"eq":"`+private+`"}}}`), "first=0"}
	case "/api/users":
		return []string{"", "includeDisabled=true", "first=2", "last=1", "filter=" + url.QueryEscape(`{"isMe":{"eq":true}}`), "filter=" + url.QueryEscape(`{"admin":{"eq":true}}`), "filter=bad"}
	default:
		return []string{"", "teamId=" + child, "teamId=" + public + "," + private, "first=3", "last=2", "filter=" + url.QueryEscape(`{"type":{"eq":"started"}}`), "orderBy=updatedAt"}
	}
}

// TestScalePublicDirectoryDifferential compares the bounded team, user and
// workflow-state directories with the legacy whole-workspace projection
// byte for byte, for an owner, an admin, a member, a guest and a private
// sub-team member under every credential shape, with handoffs, refusals,
// cancellation, development mode and a reloaded source.
func TestScalePublicDirectoryDifferential(t *testing.T) {
	t.Setenv("FLOW_BOUNDED_METADATA", "off")
	t.Setenv("FLOW_RECORD_HYDRATION", "on")
	t.Setenv("FLOW_RECORD_JOURNAL", "on")
	for _, repo := range scaleServerTestStores(t) {
		f := setupPolicyDifferential(t, repo)
		workspace, prefix := f.data.Workspace.URLKey, idgen.New("public-directory-")
		private, child := seedPublicDirectory(t, f, prefix)
		type requestCase struct {
			name, workspace string
			user            domain.User
			key             *domain.APIKey
			development     bool
			handoff         bool
			cancelled       bool
			refused         bool
		}
		var cases []requestCase
		for _, principal := range f.principals {
			for _, credential := range []struct {
				name string
				key  *domain.APIKey
			}{
				{"session", nil},
				{"unrestricted", &domain.APIKey{ID: prefix + "all", Scopes: []string{"read"}}},
				{"selected-empty", &domain.APIKey{ID: prefix + "empty", Scopes: []string{"read"}, TeamRestriction: "selected", TeamIDs: []string{}}},
				{"selected-child", &domain.APIKey{ID: prefix + "child", Scopes: []string{"read"}, TeamRestriction: "selected", TeamIDs: []string{child}}},
				{"selected-set", &domain.APIKey{ID: prefix + "selected", Scopes: []string{"read"}, TeamRestriction: "selected", TeamIDs: []string{f.public, private}}},
				{"app", &domain.APIKey{ID: prefix + "app", Actor: "app", Scopes: []string{"read"}, TeamRestriction: "selected", TeamIDs: []string{f.public}}},
			} {
				cases = append(cases, requestCase{name: principal.name + "/" + credential.name, workspace: workspace, user: principal.user, key: credential.key})
			}
		}
		cases = append(cases,
			requestCase{name: "missing-workspace", workspace: prefix + "missing", user: f.data.Viewer},
			requestCase{name: "missing-binding", user: f.data.Viewer},
			requestCase{name: "projection-refused", workspace: workspace, user: f.data.Viewer, refused: true},
			requestCase{name: "existing-handoff", workspace: workspace, user: f.principals[3].user, handoff: true},
			requestCase{name: "canceled", workspace: workspace, user: f.data.Viewer, cancelled: true},
			requestCase{name: "development", workspace: workspace, user: f.principals[3].user, development: true},
			requestCase{name: "development-default", user: f.data.Viewer, development: true},
			requestCase{name: "development-canceled", workspace: workspace, user: f.data.Viewer, development: true, cancelled: true},
			requestCase{name: "development-missing", workspace: prefix + "missing", user: f.data.Viewer, development: true},
		)
		comparisons, nonempty := 0, 0
		for _, state := range []string{"warm", "reloaded"} {
			if state == "reloaded" {
				if err := repo.ReloadWorkspace(t.Context(), workspace); err != nil {
					t.Fatal(err)
				}
			}
			if err := f.probe.RefreshInstalledMetadataViewForTesting(t.Context(), repo, workspace); err != nil {
				t.Fatal(err)
			}
			for _, route := range publicDirectoryRoutes {
				for _, query := range publicDirectoryQueries(route.path, f.public, private, child) {
					for _, test := range cases {
						serve := func(selected *store.SQLiteStore) *scalePublicResourceRecordWriter {
							service := &server{store: selected, authDisabled: test.development}
							r := f.literalRequest(test.user, test.key, nil)
							r.Method, r.URL.Path, r.URL.RawQuery = http.MethodGet, route.path, query
							r.Header.Set("X-Workspace-Key", test.workspace)
							r.SetPathValue("workspaceKey", test.workspace)
							r.SetPathValue("workspace", test.workspace)
							if test.handoff {
								data, err := repo.PagedWorkspaceMetadata(r.Context(), workspace, test.user.ID)
								if err != nil {
									t.Fatal(err)
								}
								for index := range data.Teams {
									data.Teams[index].Name = "Earlier handoff team"
								}
								for index := range data.Users {
									data.Users[index].Name = "Earlier handoff user"
								}
								for index := range data.States {
									data.States[index].Name = "Earlier handoff state"
								}
								handOffPagedMetadata(r, workspace, test.user.ID, data)
							}
							if test.cancelled {
								ctx, cancel := context.WithCancel(r.Context())
								cancel()
								r = r.WithContext(ctx)
							}
							if test.refused {
								r = r.WithContext(context.WithValue(r.Context(), projectionHoldKey{}, &projectionHold{gate: &metadataReadGate{}, retryAfter: time.Second}))
							}
							w := &scalePublicResourceRecordWriter{ResponseRecorder: httptest.NewRecorder(), repo: selected}
							route.handler(service)(w, r)
							return w
						}
						decodes := f.probe.WorkspaceMetadataDecodes()
						want, got := serve(repo), serve(f.probe)
						if got.Code != want.Code || got.Header().Get("Content-Type") != want.Header().Get("Content-Type") || got.Header().Get("Retry-After") != want.Header().Get("Retry-After") || got.Body.String() != want.Body.String() {
							t.Fatalf("directory state=%s route=%s query=%q case=%s\nlegacy=%d %s\nbounded=%d %s", state, route.path, query, test.name, want.Code, want.Body.String(), got.Code, got.Body.String())
						}
						if got.Code == http.StatusOK && !test.handoff && got.held == 0 {
							t.Fatalf("%s %s: directory output was released before encoding", route.path, test.name)
						}
						if f.probe.MetadataWorkUsedForTesting() != 0 || f.probe.WorkspaceMetadataDecodes() != decodes {
							t.Fatalf("%s %s: directory leaked work or decoded full metadata", route.path, test.name)
						}
						if got.Code == http.StatusOK && !strings.Contains(got.Body.String(), `"nodes":[]`) {
							nonempty++
						}
						comparisons++
					}
				}
			}
		}
		if nonempty < comparisons/3 {
			t.Fatalf("only %d of %d comparisons returned nodes", nonempty, comparisons)
		}
		t.Logf("exact team/user/workflow-state directory comparisons=%d (with nodes %d)", comparisons, nonempty)
	}
}

// TestScalePublicDirectoryDevelopmentBeyondRecordBatch compares the
// development-mode directories with the legacy accessor byte for byte in a
// workspace whose teams, team settings and workflow states (sub-team
// inheritance included) together exceed one metadata record batch
// (store.MetadataRecordBatchMaxKeys): a directory reads whole collections,
// so the bounded reader must not answer 503 where the legacy one answers.
func TestScalePublicDirectoryDevelopmentBeyondRecordBatch(t *testing.T) {
	t.Setenv("FLOW_BOUNDED_METADATA", "off")
	t.Setenv("FLOW_RECORD_HYDRATION", "on")
	t.Setenv("FLOW_RECORD_JOURNAL", "on")
	for _, repo := range scaleServerTestStores(t) {
		f := setupPolicyDifferential(t, repo)
		workspace, prefix := f.data.Workspace.URLKey, idgen.New("public-directory-batch-")
		_, child := seedPublicDirectory(t, f, prefix)
		const teams = store.MetadataRecordBatchMaxKeys/3 + 1
		if err := repo.MutateWorkspace(t.Context(), workspace, "public_directory.batch", "", nil, func(data *domain.Bootstrap) error {
			for index := range teams {
				id := fmt.Sprintf("%steam-%03d", prefix, index)
				data.Teams = append(data.Teams, domain.Team{ID: id, Key: fmt.Sprintf("B%03d", index), Name: "Batch team " + id})
				data.TeamSettings[id] = domain.TeamSettings{TeamID: id, ParentTeamID: f.public, InheritWorkflowStatuses: index%2 == 0}
				for position, kind := range []string{"backlog", "started", "completed"} {
					data.States = append(data.States, domain.WorkflowState{ID: id + "-" + kind, TeamID: id, Name: kind, Type: kind, Position: float64(position)})
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		comparisons := 0
		for _, state := range []string{"warm", "reloaded"} {
			if state == "reloaded" {
				if err := repo.ReloadWorkspace(t.Context(), workspace); err != nil {
					t.Fatal(err)
				}
			}
			if err := f.probe.RefreshInstalledMetadataViewForTesting(t.Context(), repo, workspace); err != nil {
				t.Fatal(err)
			}
			for _, route := range publicDirectoryRoutes {
				for _, query := range []string{"", "first=250", "includeArchived=true", "teamId=" + child} {
					for _, selected := range []string{workspace, ""} {
						serve := func(source *store.SQLiteStore) *scalePublicResourceRecordWriter {
							r := f.literalRequest(f.data.Viewer, nil, nil)
							r.Method, r.URL.Path, r.URL.RawQuery = http.MethodGet, route.path, query
							r.Header.Set("X-Workspace-Key", selected)
							r.SetPathValue("workspaceKey", selected)
							r.SetPathValue("workspace", selected)
							w := &scalePublicResourceRecordWriter{ResponseRecorder: httptest.NewRecorder(), repo: source}
							route.handler(&server{store: source, authDisabled: true})(w, r)
							return w
						}
						decodes := f.probe.WorkspaceMetadataDecodes()
						want, got := serve(repo), serve(f.probe)
						if want.Code != http.StatusOK || got.Code != want.Code || got.Header().Get("Content-Type") != want.Header().Get("Content-Type") || got.Body.String() != want.Body.String() {
							t.Fatalf("development directory state=%s route=%s query=%q workspace=%q\nlegacy=%d %.300s\nbounded=%d %.300s", state, route.path, query, selected, want.Code, want.Body.String(), got.Code, got.Body.String())
						}
						if got.held == 0 {
							t.Fatalf("%s %q: directory output was released before encoding", route.path, query)
						}
						if f.probe.MetadataWorkUsedForTesting() != 0 || f.probe.WorkspaceMetadataDecodes() != decodes {
							t.Fatalf("%s %q: directory leaked work or decoded full metadata", route.path, query)
						}
						comparisons++
					}
				}
			}
		}
		t.Logf("exact development directory comparisons beyond one record batch=%d", comparisons)
	}
}

// TestScalePublicDirectoriesIgnoreLegacyViewLane serves the three
// directories in a large synthetic workspace through the production
// HOT/COLD route classifier while the legacy-view lane is held: they answer
// 200 at once, without a whole-workspace decode, refused wait or retained
// work, and their SQL statement count does not grow with the workspace.
func TestScalePublicDirectoriesIgnoreLegacyViewLane(t *testing.T) {
	t.Setenv("FLOW_BOUNDED_METADATA", "off")
	t.Setenv("FLOW_RECORD_HYDRATION", "on")
	t.Setenv("FLOW_RECORD_JOURNAL", "on")
	for _, repo := range scaleServerTestStores(t) {
		f := setupPolicyDifferential(t, repo)
		workspace, prefix := f.data.Workspace.URLKey, idgen.New("public-directory-lane-")
		seedPublicDirectory(t, f, prefix)
		for _, route := range publicDirectoryRoutes {
			if !scaleRouteHot(route.pattern) {
				t.Fatalf("%s is classified %q, want hot", route.pattern, scaleRouteTemperature[route.pattern])
			}
		}
		service := &server{store: f.probe}
		mux := http.NewServeMux()
		for _, route := range publicDirectoryRoutes {
			mux.HandleFunc(route.pattern, route.handler(service))
		}
		handler := service.withColdMetadataRouteMux(mux, mux)
		const laneTimeout = 3 * time.Second
		f.probe.SetLegacyViewQueueForTesting(64, laneTimeout)
		t.Cleanup(func() { f.probe.SetLegacyViewQueueForTesting(64, 15*time.Second) })
		type measurement struct {
			statements int64
			elapsed    time.Duration
			allocated  uint64
		}
		measure := func(phase string) map[string]measurement {
			t.Helper()
			if err := f.probe.RefreshInstalledMetadataViewForTesting(t.Context(), repo, workspace); err != nil {
				t.Fatal(err)
			}
			release := f.probe.HoldLegacyViewLaneForTesting()
			defer release()
			refusals, decodes := store.LegacyViewRefusalsForTesting(), f.probe.WorkspaceMetadataDecodes()
			result := map[string]measurement{}
			for _, principal := range []policyFixturePrincipal{f.principals[0], f.principals[3], f.principals[4]} {
				for _, route := range publicDirectoryRoutes {
					var statements atomic.Int64
					r := f.literalRequest(principal.user, nil, nil)
					r.Method, r.URL.Path, r.URL.RawQuery = http.MethodGet, route.path, "first=50"
					r = r.WithContext(store.WithSQLStatementObserver(r.Context(), func(string) { statements.Add(1) }))
					recorder := httptest.NewRecorder()
					elapsed, allocated, _ := measureRequest(func() { handler.ServeHTTP(recorder, r) })
					if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), `"pageInfo"`) {
						t.Fatalf("%s %s %s with the legacy-view lane held: %d after %v %.300s", phase, principal.name, route.path, recorder.Code, elapsed, recorder.Body.String())
					}
					if elapsed >= laneTimeout {
						t.Fatalf("%s %s %s waited %v with the legacy-view lane held", phase, principal.name, route.path, elapsed)
					}
					name := principal.name + " " + route.path
					result[name] = measurement{statements: statements.Load(), elapsed: elapsed, allocated: allocated}
					t.Logf("%s %-28s %-22s 200 in %8.1f ms, %3d SQL statements, %7.1f KB allocated", phase, principal.name, route.path, float64(elapsed.Microseconds())/1000, statements.Load(), float64(allocated)/1024)
				}
			}
			if store.LegacyViewRefusalsForTesting() != refusals || f.probe.WorkspaceMetadataDecodes() != decodes || f.probe.LegacyViewWaitingForTesting() != 0 {
				t.Fatalf("%s: a directory waited on or decoded the legacy view", phase)
			}
			if used := f.probe.MetadataWorkUsedForTesting(); used != 0 {
				t.Fatalf("%s: %d bytes of metadata work retained", phase, used)
			}
			return result
		}
		small := measure("small")
		// Grow every collection the directories do not read by orders of
		// magnitude, and the ones they do read by hundreds of records.
		const teams, batches, perBatch = 300, 3, 400
		body := strings.Repeat("unrelated synthetic body ", 240)
		for batch := range batches {
			if err := repo.MutateWorkspace(t.Context(), workspace, "public_directory.scale", "", nil, func(data *domain.Bootstrap) error {
				if batch == 0 {
					for index := range teams {
						id := fmt.Sprintf("%steam-%04d", prefix, index)
						data.Teams = append(data.Teams, domain.Team{ID: id, Key: fmt.Sprintf("S%04d", index), Name: "Scale team " + id, Private: index%3 == 0})
						for _, kind := range []string{"backlog", "unstarted", "started", "completed", "canceled"} {
							data.States = append(data.States, domain.WorkflowState{ID: id + "-" + kind, TeamID: id, Name: kind, Type: kind, Position: float64(len(kind))})
						}
					}
				}
				for index := range perBatch {
					id := fmt.Sprintf("%s%d-%05d", prefix, batch, index)
					data.Projects = append(data.Projects, domain.Project{ID: id + "-project", Name: "Scale project", TeamIDs: []string{f.public}, Description: body})
					data.Documents = append(data.Documents, domain.Document{ID: id + "-document", Title: "Scale document", Content: body})
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
		large := measure("large")
		for name, before := range small {
			after := large[name]
			if after.statements != before.statements {
				t.Errorf("%s ran %d SQL statements in the large workspace, %d in the small one", name, after.statements, before.statements)
			}
			if after.statements > 32 {
				t.Errorf("%s ran %d SQL statements, budget 32", name, after.statements)
			}
			// The unread collections hold about 14 MB of bodies; one
			// directory read stays far below a single copy of them.
			if after.allocated > 8<<20 {
				t.Errorf("%s allocated %d bytes in the large workspace", name, after.allocated)
			}
		}
	}
}
