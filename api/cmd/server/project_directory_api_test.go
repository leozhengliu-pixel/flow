package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func TestProjectDirectoryAPIAndBootstrapProjection(t *testing.T) {
	repository, err := store.OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repository.Close()
	handler := newHandler(&server{store: repository, uploadPath: t.TempDir(), authDisabled: true})
	page := requestJSON[store.ProjectRecordPage](t, handler, http.MethodGet, "/api/projects?limit=1&includeTotal=true", nil, http.StatusOK)
	if page.Total < 1 || len(page.Items) != 1 || page.Items[0].Description != "" {
		t.Fatalf("project directory=%#v", page)
	}
	requestJSON[map[string]any](t, handler, http.MethodGet, "/api/projects?filter=%5B%7B%22field%22%3A%22unknown%22%2C%22operator%22%3A%22is%22%2C%22values%22%3A%5B%22x%22%5D%7D%5D", nil, http.StatusBadRequest)

	request := httptest.NewRequest(http.MethodGet, "/api/bootstrap", nil)
	request.Header.Set("X-Flow-Projection", "project-list")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("bootstrap status=%d body=%s", response.Code, response.Body.String())
	}
	var data domain.Bootstrap
	if err := json.Unmarshal(response.Body.Bytes(), &data); err != nil {
		t.Fatal(err)
	}
	if !data.IssueCollectionPaged || len(data.Issues) != 0 || len(data.Projects) != 0 {
		t.Fatalf("project bootstrap leaked details: issues=%d projects=%#v", len(data.Issues), data.Projects)
	}
}

func TestProjectDirectoryRecoversPeerWrites(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo, err := store.OpenDatabase(config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	f := resourceAccessScaleFixture(t, repo)
	workspace, public := f.data.Workspace.URLKey, f.data.Teams[0].ID
	_, member := resourceAccessScaleJoin(t, f, "Project reader", idgen.New("project-reader-")+"@example.test", "member", public)
	const projectID, private = "directory-peer-project", "directory-peer-private"
	const milestoneID = "directory-peer-milestone"
	if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "test.project_directory_peer_seed", projectID, nil, func(data *domain.Bootstrap) error {
		data.Teams = append(data.Teams, domain.Team{ID: private, Key: "PRV", Private: true})
		data.TeamSettings[private] = domain.TeamSettings{TeamID: private, Access: "private"}
		data.Projects = []domain.Project{{ID: projectID, Name: "Installed project name", TeamIDs: []string{public},
			Milestones: []domain.ProjectMilestone{{ID: milestoneID, ProjectID: projectID, Name: "Installed milestone name"}}}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	bounded, err := repo.BoundedMetadataViewForWorkspacesForTesting(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	peer, err := store.OpenDatabase(config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = peer.Close() })
	for _, update := range []struct {
		name, team string
		visible    bool
	}{
		{"Updated project name", public, true},
		{"Private project name", private, false},
	} {
		milestoneName := update.name + " milestone"
		if err := peer.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "test.project_directory_peer_edit", projectID, nil, func(data *domain.Bootstrap) error {
			data.Projects[0].Name, data.Projects[0].TeamIDs = update.name, []string{update.team}
			data.Projects[0].Milestones[0].Name = milestoneName
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		for _, source := range []*store.SQLiteStore{repo, bounded} {
			service := &server{store: source}
			actor := mcpActor{WorkspaceKey: workspace, User: member}
			result, err := service.runFlowTool(t.Context(), actor, "get_project", map[string]any{"query": update.name})
			project, found := result.(domain.Project)
			if update.visible && (err != nil || !found || project.ID != projectID || project.Name != update.name) || !update.visible && (err == nil || found) {
				t.Errorf("MCP project lookup: bounded=%v visible=%v found=%v err=%v", source.BoundedMetadataEnabled(), update.visible, found, err)
			}
			for _, key := range []*domain.APIKey{nil, {ID: "selected", TeamRestriction: "selected", TeamIDs: []string{public}}, {ID: "application", Actor: "app"}} {
				for _, read := range []struct {
					handler               http.HandlerFunc
					path, id, name, stale string
				}{
					{service.listProjectRecords, "/api/projects", projectID, update.name, "Installed project name"},
					{service.listProjectsConnection, "/api/projects", projectID, update.name, "Installed project name"},
					{service.listProjectMilestonesConnection, "/api/project-milestones?projectId=" + projectID, milestoneID, milestoneName, "Installed milestone name"},
				} {
					r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, read.path, nil)
					r.Header.Set("X-Workspace-Key", workspace)
					ctx := context.WithValue(r.Context(), authUserContextKey{}, member)
					if key != nil {
						ctx = context.WithValue(ctx, apiKeyContextKey{}, *key)
					}
					w := httptest.NewRecorder()
					read.handler(w, r.WithContext(ctx))
					if w.Code != http.StatusOK || strings.Contains(w.Body.String(), read.id) != update.visible ||
						strings.Contains(w.Body.String(), read.name) != update.visible || strings.Contains(w.Body.String(), read.stale) {
						t.Errorf("peer project update: path=%s bounded=%v key=%v visible=%v status=%d body=%s", read.path, source.BoundedMetadataEnabled(), key != nil, update.visible, w.Code, w.Body)
					}
				}
			}
		}
	}
}

func TestMCPProjectLookupRechecksAccessAfterProjection(t *testing.T) {
	for driver, repo := range scaleServerTestStores(t) {
		t.Run(driver, func(t *testing.T) {
			f := setupPolicyDifferential(t, repo)
			workspace := f.data.Workspace
			member := f.data.Viewer
			const name = "MCP project by name"
			if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace.URLKey, "test.mcp_project_lookup", "lookup-project", nil, func(data *domain.Bootstrap) error {
				data.Projects = []domain.Project{{ID: "lookup-project", Name: name, TeamIDs: []string{f.public}}}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := f.probe.RefreshInstalledMetadataViewForTesting(t.Context(), repo, workspace.URLKey); err != nil {
				t.Fatal(err)
			}
			for _, source := range []*store.SQLiteStore{repo, f.probe} {
				service := &server{store: source}
				actor := mcpActor{WorkspaceKey: workspace.URLKey, User: member}
				lookup := func(ctx context.Context) (any, error) {
					return service.runFlowTool(ctx, actor, "get_project", map[string]any{"query": name})
				}
				if result, err := lookup(t.Context()); err != nil || result.(domain.Project).ID != "lookup-project" {
					t.Fatalf("friendly-name fixture: bounded=%v err=%v", source.BoundedMetadataEnabled(), err)
				}
				revoked := false
				ctx := store.WithSQLStatementObserver(t.Context(), func(query string) {
					if !revoked && strings.Contains(query, "workspace_authz_epochs") && strings.Contains(query, "WHERE w.workspace_id=") {
						revoked = true
						if err := repo.SuspendMember(t.Context(), workspace.ID, member.ID); err != nil {
							t.Fatal(err)
						}
					}
				})
				result, err := lookup(ctx)
				if revoked {
					if err := repo.ResumeMember(t.Context(), workspace.ID, member.ID); err != nil {
						t.Fatal(err)
					}
				}
				if !revoked || !errors.Is(err, store.ErrAuthForbidden) || result != nil {
					t.Fatalf("friendly-name lookup survived revocation: bounded=%v revoked=%v err=%v", source.BoundedMetadataEnabled(), revoked, err)
				}
			}
		})
	}
}

func TestLegacyMilestoneConnectionRechecksAccessAfterProjection(t *testing.T) {
	for driver, repo := range scaleServerTestStores(t) {
		t.Run(driver, func(t *testing.T) {
			f := setupPolicyDifferential(t, repo)
			workspace, member := f.data.Workspace, f.data.Viewer
			const projectID, milestoneID = "milestone-policy-project", "milestone-policy-detail"
			if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace.URLKey, "test.milestone_connection", projectID, nil, func(data *domain.Bootstrap) error {
				data.Projects = []domain.Project{{ID: projectID, Name: "Milestone project", TeamIDs: []string{f.public},
					Milestones: []domain.ProjectMilestone{{ID: milestoneID, ProjectID: projectID, Name: "Milestone detail"}}}}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			read := func(ctx context.Context) *httptest.ResponseRecorder {
				r := httptest.NewRequestWithContext(context.WithValue(ctx, authUserContextKey{}, member), http.MethodGet, "/api/project-milestones?projectId="+projectID, nil)
				r.Header.Set("X-Workspace-Key", workspace.URLKey)
				w := httptest.NewRecorder()
				(&server{store: repo}).listProjectMilestonesConnection(w, r)
				return w
			}
			if w := read(t.Context()); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), milestoneID) {
				t.Fatalf("milestone fixture status=%d", w.Code)
			}
			revoked := false
			w := read(store.WithSQLStatementObserver(t.Context(), func(query string) {
				if !revoked && strings.Contains(query, "ORDER BY lower(u.display_name),u.id") {
					revoked = true
					if err := repo.SuspendMember(t.Context(), workspace.ID, member.ID); err != nil {
						t.Fatal(err)
					}
				}
			}))
			if !revoked || w.Code != http.StatusForbidden || strings.Contains(w.Body.String(), milestoneID) {
				t.Fatalf("milestone delivered across policy change: revoked=%v status=%d", revoked, w.Code)
			}
		})
	}
}

func TestProjectDirectoryRechecksAccessAfterCustomerRead(t *testing.T) {
	repo, err := store.OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	workspace := repo.Bootstrap().Workspace
	viewer, _, err := repo.Register(t.Context(), "Directory member", "project-directory@example.test", "test-password")
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.EnsureWorkspaceMembership(t.Context(), workspace.ID, viewer.ID); err != nil {
		t.Fatal(err)
	}
	const projectID, customerID = "directory-policy-project", "directory-policy-customer"
	ctx := workspaceFixtureContext(t.Context())
	if err := repo.MutateWorkspace(workspaceFixtureContext(ctx), workspace.URLKey, "test.project_directory_policy", projectID, nil, func(data *domain.Bootstrap) error {
		data.Projects = append(data.Projects, domain.Project{ID: projectID, Name: "Directory policy project", TeamIDs: []string{data.Teams[0].ID}})
		data.Customers = append(data.Customers, domain.Customer{ID: customerID, Name: "Directory policy customer"})
		data.CustomerRequests = append(data.CustomerRequests, domain.CustomerRequest{ID: "directory-policy-request", ProjectID: projectID, CustomerID: customerID})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	read := func(ctx context.Context) *httptest.ResponseRecorder {
		r := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/projects?q=Directory+policy+project", nil)
		r.Header.Set("X-Workspace-Key", workspace.URLKey)
		r = r.WithContext(context.WithValue(r.Context(), authUserContextKey{}, viewer))
		w := httptest.NewRecorder()
		(&server{store: repo}).listProjectRecords(w, r)
		return w
	}
	w := read(t.Context())
	var page projectCustomerPage
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &page) != nil || len(page.Customers) != 1 || page.Customers[0].ID != customerID {
		t.Fatalf("customer detail fixture failed: status %d, customers %d", w.Code, len(page.Customers))
	}
	stopped := false
	cancelCtx, cancel := context.WithCancel(t.Context())
	defer cancel()
	w = read(store.WithSQLStatementObserver(cancelCtx, func(query string) {
		if strings.Contains(query, "SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='customers' AND record_key IN") {
			stopped = true
			cancel()
		}
	}))
	if !stopped || strings.Contains(w.Body.String(), projectID) || strings.Contains(w.Body.String(), customerID) {
		t.Fatal("canceled customer lookup returned a partial page")
	}
	revoked := false
	w = read(store.WithSQLStatementObserver(t.Context(), func(query string) {
		if !revoked && strings.Contains(query, "SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='customers' AND record_key IN") {
			revoked = true
			if err := repo.SuspendMember(t.Context(), workspace.ID, viewer.ID); err != nil {
				t.Fatal(err)
			}
		}
	}))
	if !revoked || w.Code != http.StatusForbidden || strings.Contains(w.Body.String(), projectID) || strings.Contains(w.Body.String(), customerID) {
		t.Fatalf("late revocation was not enforced: revoked=%v status=%d", revoked, w.Code)
	}
}

func TestPagedProjectBootstrapIncludesStarterTeamMembership(t *testing.T) {
	repo, err := store.OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	handler := newTestHandler(t, &server{store: repo, authDisabled: true, uploadPath: t.TempDir()})
	workspace := requestJSON[domain.Bootstrap](t, handler, http.MethodPost, "/api/workspaces", map[string]any{
		"name": "Planning", "urlKey": "planning", "tutorial": false,
	}, http.StatusCreated)
	request := httptest.NewRequest(http.MethodGet, "/api/issue-records/bootstrap?projection=project-list", nil)
	request.Header.Set("X-Workspace-Key", workspace.Workspace.URLKey)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	var data domain.Bootstrap
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &data) != nil {
		t.Fatalf("paged project bootstrap status=%d", response.Code)
	}
	if len(data.TeamMembers) != 1 || data.TeamMembers[0].TeamID != workspace.Teams[0].ID || data.TeamMembers[0].UserID != workspace.Viewer.ID || data.TeamMembers[0].Role != "owner" {
		t.Fatalf("starter team membership missing from projection: %+v", data.TeamMembers)
	}
	if !data.IssueCollectionPaged || len(data.Members) != 0 || len(data.Issues) != 0 {
		t.Fatal("paged project bootstrap returned the full workspace")
	}
}

func TestPlanningBootstrapScopesIssueDetails(t *testing.T) {
	database := newScaleDatabase(t)
	repository := database.repo
	handler := database.handler(t, true)
	path := "/api/bootstrap"
	initial := requestJSON[domain.Bootstrap](t, handler, http.MethodGet, path, nil, http.StatusOK)
	team := initial.Teams[0].ID
	project := requestJSON[domain.Project](t, handler, http.MethodPost, "/api/projects", map[string]any{
		"name": "Planning", "teamIds": []string{team}, "description": "Project description",
	}, http.StatusCreated)
	initiative := requestJSON[domain.Initiative](t, handler, http.MethodPost, "/api/initiatives", map[string]any{
		"name": "Roadmap", "projectIds": []string{project.ID},
	}, http.StatusCreated)
	requestJSON[domain.ProjectUpdate](t, handler, http.MethodPost, "/api/projects/"+project.ID+"/updates", map[string]any{
		"body": "Project update", "health": "onTrack",
	}, http.StatusCreated)
	requestJSON[domain.InitiativeUpdate](t, handler, http.MethodPost, "/api/initiatives/"+initiative.ID+"/updates", map[string]any{
		"body": "Initiative update", "health": "onTrack",
	}, http.StatusCreated)
	makeIssue := func(name, projectID string) domain.Issue {
		issue := requestJSON[domain.Issue](t, handler, http.MethodPost, "/api/issues", map[string]any{
			"title": name, "description": name + " body", "teamId": team, "projectId": projectID,
		}, http.StatusCreated)
		requestJSON[domain.Comment](t, handler, http.MethodPost, "/api/issues/"+issue.ID+"/comments", map[string]string{"body": name + " comment"}, http.StatusCreated)
		return issue
	}
	other := makeIssue("Other issue", "")
	focus := makeIssue("Project issue", project.ID)
	favorite := makeIssue("Favorite issue", "")
	requestJSON[domain.Favorite](t, handler, http.MethodPut, "/api/favorites/issue/"+favorite.ID, nil, http.StatusOK)
	full := requestJSON[domain.Bootstrap](t, handler, http.MethodGet, path, nil, http.StatusOK)
	issueIDs := func(issues []domain.Issue) []string {
		ids := make([]string, 0, len(issues))
		for _, issue := range issues {
			ids = append(ids, issue.ID)
		}
		return ids
	}
	for _, test := range []struct {
		name       string
		projection string
		focusBody  bool
	}{
		{"project", "project-detail:previous-name-" + domain.SlugSuffix(project.SlugID), true},
		{"initiative", "initiative-detail", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodGet, path, nil)
			request.Header.Set("X-Flow-Projection", test.projection)
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			var projected domain.Bootstrap
			if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &projected) != nil {
				t.Fatalf("planning bootstrap status=%d", response.Code)
			}
			if projected.IssueCollectionPaged || !slices.Equal(issueIDs(full.Issues), issueIDs(projected.Issues)) {
				t.Fatal("planning bootstrap changed the complete issue directory or its ordering")
			}
			for _, issue := range projected.Issues {
				if issue.ID != other.ID && issue.ID != focus.ID && issue.ID != favorite.ID {
					continue
				}
				detailed := issue.ID == favorite.ID || issue.ID == focus.ID && test.focusBody
				if issue.IsSummary == detailed || (issue.Description != "") != detailed ||
					(len(projected.Comments[issue.ID]) > 0) != detailed || (len(projected.Activities[issue.ID]) > 0) != detailed {
					t.Fatal("planning bootstrap returned the wrong issue detail or history scope")
				}
			}
			index := slices.IndexFunc(projected.Projects, func(item domain.Project) bool { return item.ID == project.ID })
			if index < 0 || projected.Projects[index].Description != project.Description ||
				len(projected.ProjectUpdates[project.ID]) != 1 || len(projected.InitiativeUpdates[initiative.ID]) != 1 {
				t.Fatal("planning bootstrap omitted project or initiative details")
			}
			if strings.Contains(response.Body.String(), other.Description) {
				t.Fatal("unrelated issue body was serialized")
			}
		})
	}

	t.Run("export", func(t *testing.T) {
		job := domain.ExportJob{ID: "planning-export", UserID: full.Viewer.ID, Format: "json", Status: "completed"}
		if err := repository.MutateWorkspace(workspaceFixtureContext(t.Context()), full.Workspace.URLKey, "test.seed", "", nil, func(data *domain.Bootstrap) error {
			data.ExportJobs = append(data.ExportJobs, job)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodGet, "/api/exports/"+job.ID+"/download", nil)
		req.Header.Set("X-Flow-Projection", "initiative-detail")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, req)
		var exported domain.Bootstrap
		if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &exported) != nil {
			t.Fatalf("workspace export status=%d", response.Code)
		}
		if !slices.ContainsFunc(exported.Issues, func(issue domain.Issue) bool {
			return issue.ID == other.ID && issue.Description == other.Description
		}) || len(exported.Comments[other.ID]) == 0 {
			t.Fatal("workspace export lost issue details")
		}
	})
}

func TestPlanningBootstrapPreservesOutlineOrderAcrossBatches(t *testing.T) {
	database := newScaleDatabase(t)
	repo, workspace := database.repo, database.key
	ctx := t.Context()
	bodies := map[string]string{}
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	if err := repo.MutateWorkspace(workspaceFixtureContext(ctx), workspace, "test.seed", "", nil, func(data *domain.Bootstrap) error {
		team := data.Teams[0]
		for i := range 518 {
			id := fmt.Sprintf("%s-issue-%03d", workspace, i)
			body := "Details for " + id
			data.Issues = append(data.Issues, domain.Issue{
				ID: id, Identifier: fmt.Sprintf("%s-%d", team.Key, i+1000), Number: i + 1000,
				Title: id, Description: body, Team: team, State: data.States[0], Creator: data.Viewer,
				Version: 1, CreatedAt: at, UpdatedAt: at,
			})
			if i%40 != 0 {
				bodies[id] = body
				data.Favorites = append(data.Favorites, domain.Favorite{
					ID: id + "-favorite", UserID: data.Viewer.ID, ResourceType: "issue", ResourceID: id, CreatedAt: at,
				})
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	read, err := repo.BeginGeneralBootstrapRead(ctx, workspace, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	data := read.Data
	data.Issues = slices.Clone(data.Issues)
	slices.Reverse(data.Issues)
	var detailIDs []string
	for _, issue := range data.Issues {
		if _, ok := bodies[issue.ID]; ok {
			detailIDs = append(detailIDs, issue.ID)
		}
	}
	if len(detailIDs) != len(bodies) || len(detailIDs) <= 500 {
		t.Fatalf("outline contains %d of %d seeded details", len(detailIDs), len(bodies))
	}
	// The first two details share a batch. The last detail comes from a later batch.
	orderWitness := []string{detailIDs[0], detailIDs[1], detailIDs[len(detailIDs)-1]}
	var walked []string
	query := store.IssueRecordQuery{Workspace: workspace, Archived: "all", RestrictToIssueIDs: true, IssueIDs: orderWitness}
	if err := read.WalkIssueRecords(ctx, query, func(issue domain.Issue) error {
		walked = append(walked, issue.ID)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	slices.Reverse(orderWitness)
	if !slices.Equal(walked, orderWitness) {
		t.Fatalf("walk order is %v, want %v", walked, orderWitness)
	}
	request := httptest.NewRequestWithContext(read.Context(ctx), http.MethodGet, "/api/bootstrap", nil)
	request.Header.Set("X-Flow-Projection", "initiative-detail")
	response := httptest.NewRecorder()
	service := &server{store: repo, authDisabled: true}
	service.writeGeneralBootstrapBounded(response, request, data, read, nil)
	var got domain.Bootstrap
	if response.Code != http.StatusOK {
		t.Fatalf("planning bootstrap status=%d", response.Code)
	}
	if err := json.Unmarshal(response.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Issues) != len(data.Issues) {
		t.Fatalf("got %d issues for %d outlines", len(got.Issues), len(data.Issues))
	}
	for index, issue := range got.Issues {
		want := data.Issues[index].ID
		if issue.ID != want {
			t.Fatalf("issue %d is %q, want %q", index, issue.ID, want)
		}
		body, detailed := bodies[want]
		if issue.Description != body || issue.IsSummary == detailed {
			t.Fatalf("issue %q has wrong detail scope", want)
		}
	}
}

func TestProjectListBootstrapStreamsFavoriteIssueHistory(t *testing.T) {
	repository, err := store.OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repository.Close()
	handler := newHandler(&server{store: repository, uploadPath: t.TempDir(), authDisabled: true})
	data := requestJSON[domain.Bootstrap](t, handler, http.MethodGet, "/api/bootstrap", nil, http.StatusOK)
	const description = "Favorite detail"
	favorite := requestJSON[domain.Issue](t, handler, http.MethodPost, "/api/issues", map[string]any{
		"title": "Favorite", "description": description, "teamId": data.Teams[0].ID,
	}, http.StatusCreated)
	other := requestJSON[domain.Issue](t, handler, http.MethodPost, "/api/issues", map[string]any{
		"title": "Other", "teamId": data.Teams[0].ID,
	}, http.StatusCreated)
	requestJSON[domain.Favorite](t, handler, http.MethodPut, "/api/favorites/issue/"+favorite.ID, nil, http.StatusOK)
	comment := requestJSON[domain.Comment](t, handler, http.MethodPost, "/api/issues/"+favorite.ID+"/comments", map[string]string{"body": "First favorite comment"}, http.StatusCreated)
	requestJSON[domain.Comment](t, handler, http.MethodPost, "/api/issues/"+other.ID+"/comments", map[string]string{"body": "Other comment"}, http.StatusCreated)
	projected := requestJSON[domain.Bootstrap](t, handler, http.MethodGet, "/api/bootstrap?projection=project-list", nil, http.StatusOK)
	if len(projected.Issues) != 1 || projected.Issues[0].ID != favorite.ID || projected.Issues[0].Description != description || projected.Issues[0].IsSummary {
		t.Fatal("project-list bootstrap changed the favorite issue body")
	}
	history := projected.Comments[favorite.ID]
	if len(history) != 1 || history[0].ID != comment.ID || len(projected.Activities[favorite.ID]) == 0 {
		t.Fatal("project-list bootstrap omitted favorite history")
	}
	if len(projected.Comments[other.ID]) != 0 || len(projected.Activities[other.ID]) != 0 {
		t.Fatal("project-list bootstrap included unrelated history")
	}
}
