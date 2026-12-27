package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// Two first pages have different clocks. Compare the complete keyset cursor,
// including its filter scope, after checking each clock separately.
func issueCatalogPage(t *testing.T, result any) map[string]any {
	t.Helper()
	page := result.(map[string]any)
	if token := page["nextCursor"].(string); token != "" {
		raw, err := base64.RawURLEncoding.DecodeString(token)
		var cursor mcpIssuePageCursor
		if err != nil || json.Unmarshal(raw, &cursor) != nil || cursor.Anchor.IsZero() || cursor.Cursor == "" {
			t.Fatal("missing issue page anchor or keyset")
		}
		page["nextCursor"] = cursor.Cursor
	}
	return page
}

func TestMCPIssueCatalogRows(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo := openScaleServerTestStore(t, config)
	db := openOutageVerificationDB(t, config)
	f := setupPolicyDifferential(t, repo)
	ws := f.data.Workspace.URLKey
	team := domain.Team{ID: f.public, Key: f.public}
	label := domain.IssueLabel{ID: "catalog-label", Name: "Catalog label", Scope: f.public}
	project := domain.Project{ID: "catalog-project", Name: "Catalog project", PreviousSlugIDs: []string{"earlier-project"}, TeamIDs: []string{f.public}}
	var state domain.WorkflowState
	if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.issue_catalog", "", nil, func(data *domain.Bootstrap) error {
		state = statesForTeam(data, team.ID)[0]
		data.Labels = append(data.Labels, label)
		for i := len(data.Projects); i < 2499; i++ {
			id := fmt.Sprintf("catalog-other-%d", i)
			data.Projects = append(data.Projects, domain.Project{ID: id, Name: id, TeamIDs: project.TeamIDs})
		}
		data.Projects = append(data.Projects, project)
		data.IssueSuggestions = append(data.IssueSuggestions,
			domain.IssueSuggestion{ID: "catalog-suggestion", IssueID: "catalog-item-0", State: "active", Type: "project", SuggestedProjectID: project.ID},
			domain.IssueSuggestion{ID: "catalog-second", IssueID: "catalog-item-0", State: "active", Type: "project", SuggestedProjectID: "catalog-other-2498"},
			domain.IssueSuggestion{ID: "catalog-team", IssueID: "catalog-item-0", State: "active", Type: "team", SuggestedTeamID: f.public},
		)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	count := func() int {
		var n int
		if err := db.QueryRow(pinnedRequestRebind(config.Driver, "SELECT COUNT(*) FROM issue_records WHERE workspace_key=?"), ws).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	ctx := store.WithColdTool(t.Context())
	s := &server{store: f.probe}
	initial := count()
	for _, size := range []int{300, 20000} {
		for start := count(); start < size; start += 1000 {
			var batch []domain.Issue
			for i := start; i < min(start+1000, size); i++ {
				user := f.principals[(i-initial)%4].user
				now := time.Date(2027, 1, 1, 0, 0, initial-i, 0, time.UTC)
				issue := domain.Issue{ID: fmt.Sprintf("catalog-item-%d", i-initial), Identifier: fmt.Sprintf("CAT-%d", i+1), Number: i + 1000,
					Team: team, Title: "Catalog example", State: state, Creator: f.data.Viewer, Assignee: &user, CreatedAt: now, UpdatedAt: now, Version: 1}
				if (i-initial)%3 == 0 {
					issue.Project = &domain.ProjectSummary{ID: project.ID, Name: project.Name}
					issue.Labels = []domain.IssueLabel{label}
				}
				batch = append(batch, issue)
			}
			if err := repo.ImportIssues(ctx, ws, batch); err != nil {
				t.Fatal(err)
			}
		}
		if n := count(); n != size {
			t.Fatalf("seeded %d issues, want %d", n, size)
		}
		// Install the SQL generation with its stamp and project index.
		if err := f.probe.ReloadWorkspace(ctx, ws); err != nil {
			t.Fatal(err)
		}
		// The last caller uses the owner's key restricted to the public team.
		for _, who := range []int{1, 2, 3, 0} {
			person := f.principals[who]
			actor := mcpActor{WorkspaceKey: ws, User: person.user, APIKey: domain.APIKey{Scopes: []string{"read"}}}
			if who == 0 {
				actor.APIKey.TeamRestriction, actor.APIKey.TeamIDs = "selected", []string{f.public}
			}
			t.Run(fmt.Sprintf("%d/%s/projectChoices", size, person.name), func(t *testing.T) {
				args := map[string]any{"project": "no such project"}
				small, err := s.mcpWorkspaceDataForTool(ctx, actor, "list_issues", args)
				if err != nil || len(small.Projects) != 12 {
					t.Fatalf("choice headers=%d, err=%v", len(small.Projects), err)
				}
				full, err := s.mcpWorkspaceDataForTool(ctx, actor, "count_issues", args)
				if err != nil {
					t.Fatal(err)
				}
				_, got := s.pagedMCPIssues(ctx, actor, small, args)
				_, want := s.pagedMCPIssues(ctx, actor, full, args)
				if got == nil || want == nil || got.Error() != want.Error() {
					t.Fatalf("choices changed: %v, want %v", got, want)
				}
				args = map[string]any{"project": project.ID, "label": label.Name, "fields": []any{"triageIntel", "title"}}
				page, err := s.callFlowTool(ctx, actor, "list_issues", args)
				if err != nil {
					t.Fatal(err)
				}
				reference, err := s.pagedMCPIssues(ctx, actor, full, args)
				if err != nil || !reflect.DeepEqual(issueCatalogPage(t, page), issueCatalogPage(t, reference)) {
					t.Fatalf("suggestions changed for a project and label filter: %v", err)
				}
			})
			t.Run(fmt.Sprintf("%d/%s/detail", size, person.name), func(t *testing.T) {
				args := map[string]any{"id": "catalog-item-0"}
				data, err := s.mcpWorkspaceDataForTool(ctx, actor, "get_issue", args)
				if err != nil {
					t.Fatal(err)
				}
				if len(data.Labels)+len(data.Users)+len(data.Members)+len(data.CycleSettings)+len(data.IssueSuggestions)+len(data.Projects)+len(data.Releases) != 0 {
					t.Error("detail loaded unrelated catalogs")
				}
				full, err := s.mcpWorkspaceDataForTool(ctx, actor, "count_issues", args)
				if err != nil {
					t.Fatal(err)
				}
				want, err := s.getMCPIssue(ctx, actor, full, args)
				if err != nil {
					t.Fatal(err)
				}
				got, err := s.callFlowTool(ctx, actor, "get_issue", args)
				if err != nil || !reflect.DeepEqual(got, want) {
					t.Fatalf("detail differs: %v", err)
				}
			})
			for _, tc := range []struct {
				name    string
				args    map[string]any
				catalog string
			}{
				{"all", map[string]any{}, ""},
				{"mine", map[string]any{"assignee": "me"}, ""},
				{"workflow", map[string]any{"team": f.public, "state": state.Name}, ""},
				{"project", map[string]any{"project": project.Name}, "projects"},
				{"alias", map[string]any{"project": "/project/earlier-project"}, "projects"},
				{"label", map[string]any{"label": label.Name}, "labels"},
				{"text", map[string]any{"query": "Catalog"}, ""},
				{"triage", map[string]any{"fields": []any{"triageIntel", "status", "assigneeId", "projectId", "labels"}}, "issueSuggestions"},
			} {
				t.Run(fmt.Sprintf("%d/%s/%s", size, person.name, tc.name), func(t *testing.T) {
					var mu sync.Mutex
					var reads []taskIssueSelect
					observed := store.WithSQLStatementArgsObserverForTesting(ctx, func(query string, args []any) {
						query = strings.TrimSpace(query)
						if (strings.HasPrefix(query, "SELECT ") || strings.HasPrefix(query, "WITH ")) && (strings.Contains(query, "issue_records") || strings.Contains(query, "workspace_metadata_records")) {
							mu.Lock()
							reads = append(reads, taskIssueSelect{query, slices.Clone(args)})
							mu.Unlock()
						}
					})
					before := store.ColdAccessorReadsForTesting()
					got, err := s.callFlowTool(observed, actor, "list_issues", tc.args)
					if err != nil {
						t.Fatal(err)
					}
					views := store.ColdAccessorReadsForTesting() - before
					mu.Lock()
					queries := slices.Clone(reads)
					mu.Unlock()
					var rows int
					for _, read := range queries {
						rows += read.markedRows(t, db, config.Driver, "")
					}
					if rows == 0 || rows > 100 {
						t.Errorf("issue and reference queries returned %d rows for a 50-item page", rows)
					}
					data, err := s.mcpWorkspaceDataForTool(ctx, actor, "list_issues", tc.args)
					if err != nil {
						t.Fatal(err)
					}
					catalogs := map[string]int{"users": len(data.Users), "members": len(data.Members), "labels": len(data.Labels), "cycles": len(data.Cycles), "cycleSettings": len(data.CycleSettings), "projects": len(data.Projects), "releases": len(data.Releases), "issueSuggestions": len(data.IssueSuggestions)}
					t.Logf("issue and reference SQL rows=%d views=%d catalog rows=%v", rows, views, catalogs)
					for field, n := range catalogs {
						if field != tc.catalog && n != 0 || field == tc.catalog && n == 0 || (field == "projects" || field == "labels") && n > 1 {
							t.Errorf("%s projected %d rows, requested catalog %q", field, n, tc.catalog)
						}
					}
					var wantViews int64
					if tc.name == "workflow" || tc.name == "triage" {
						wantViews = 1
					}
					if views != wantViews {
						t.Errorf("catalog reads=%d, want %d", views, wantViews)
					}
					// count_issues retains the original list projection for these arguments.
					full, err := s.mcpWorkspaceDataForTool(ctx, actor, "count_issues", tc.args)
					if err != nil {
						t.Fatal(err)
					}
					if len(full.Labels) == 0 || tc.catalog == "projects" && len(full.Projects) < 2000 {
						t.Fatal("incomplete reference projection")
					}
					want, err := s.pagedMCPIssues(ctx, actor, full, tc.args)
					if err != nil {
						t.Fatal(err)
					}
					if !reflect.DeepEqual(issueCatalogPage(t, got), issueCatalogPage(t, want)) {
						t.Fatal("page, order or cursor changed")
					}
					if reflect.ValueOf(got.(map[string]any)["items"]).Len() != 50 {
						t.Fatal("expected a full comparison page")
					}
				})
			}
		}
	}
}

func TestMCPIssueListsAdmitWrite(t *testing.T) {
	s, actor := toolWaitFixture(t)
	s.toolCallLimiter = newToolCallLimiter(4)
	entered, resume := make(chan struct{}, 4), make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	defer release()
	lists := make(chan error, 4)
	for range 4 {
		pause := sync.OnceFunc(func() { entered <- struct{}{}; <-resume })
		ctx := store.WithSQLStatementObserver(t.Context(), func(string) { pause() })
		go func() { _, err := s.callFlowTool(ctx, actor, "list_issues", map[string]any{}); lists <- err }()
	}
	for range 4 {
		select {
		case <-entered:
		case err := <-lists:
			t.Fatalf("list returned before reaching SQL: %v", err)
		}
	}
	ctx, _ := store.WithInteractiveWrite(mcpRouteContext(t.Context(), actor), time.Time{}, s.store)
	waiter := &reloadWaitContext{Context: ctx, waiting: make(chan struct{})}
	write := make(chan error, 1)
	go func() {
		_, err := s.callFlowTool(waiter, actor, "save_document", map[string]any{"title": "Queued save"})
		write <- err
	}()
	select {
	case <-waiter.waiting:
	case err := <-write:
		t.Fatalf("save returned before a slot opened: %v", err)
	}
	// Leave the other three lists in their slots through the save.
	resume <- struct{}{}
	if err := <-write; err != nil {
		t.Error(err)
	}
	if n := len(s.toolCalls().slots); n != 3 {
		t.Errorf("save finished with %d list slots held, want 3", n)
	}
	release()
	for range 4 {
		if err := <-lists; err != nil {
			t.Error(err)
		}
	}
	if n := len(s.toolCalls().slots); n != 0 {
		t.Errorf("%d slots still held", n)
	}
}

func TestMCPIssueCatalogFields(t *testing.T) {
	for _, tc := range []struct {
		args map[string]any
		want []string
	}{
		{map[string]any{"assignee": "@Me", "delegate": nil}, nil},
		{map[string]any{"assignee": "null", "delegate": "me"}, nil},
		{map[string]any{"assignee": "Alex", "delegate": "Sam"}, []string{"users"}},
		{map[string]any{"delegate": "user-id", "cycle": "Next", "release": "Summer"}, []string{"users", "cycles", "releases"}},
		{map[string]any{"fields": []any{"project", "labels", "cycleId", "createdBy", "assignee"}}, nil},
	} {
		all := []string{"users", "members", "labels", "cycles", "cycleSettings", "projects", "releases", "issueSuggestions"}
		if got := internalIssueToolFields("list_issues", tc.args, all); !slices.Equal(got, tc.want) {
			t.Errorf("catalogs for %v = %v, want %v", tc.args, got, tc.want)
		}
	}
}

func TestMCPIssueCatalogConsistency(t *testing.T) {
	repo := openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t))
	f := setupPolicyDifferential(t, repo)
	ws := f.data.Workspace
	actor := mcpActor{WorkspaceKey: ws.URLKey, User: f.principals[2].user, APIKey: domain.APIKey{Scopes: []string{"read"}}}
	s := &server{store: f.probe}
	ctx := store.WithColdTool(t.Context())
	mutate := func(t *testing.T, edit func(*domain.Bootstrap)) {
		t.Helper()
		if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), ws.URLKey, "test.catalog_projection", "", nil, func(data *domain.Bootstrap) error {
			edit(data)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if err := f.probe.ReloadWorkspace(ctx, ws.URLKey); err != nil {
			t.Fatal(err)
		}
	}
	const private = "catalog-private"
	mutate(t, func(data *domain.Bootstrap) {
		data.Teams = append(data.Teams, domain.Team{ID: private, Key: private, Private: true})
		data.TeamSettings[private] = domain.TeamSettings{TeamID: private, Access: "private"}
		data.Labels = append(data.Labels, domain.IssueLabel{ID: "catalog-bug", Name: "Catalog bug", Scope: f.public})
		data.Projects = []domain.Project{
			{ID: "private-first", Name: "Roadmap", TeamIDs: []string{private}},
			{ID: "public-second", Name: "Roadmap", TeamIDs: []string{f.public}},
			{ID: "upper", Name: "Current", SlugID: "new-ABCDEF123456", TeamIDs: []string{f.public}},
			{ID: "former", Name: "Former", PreviousSlugIDs: []string{"old-abcdef123456"}, TeamIDs: []string{f.public}},
			{ID: "rename", Name: "Before", TeamIDs: []string{f.public}},
		}
		for i := range 12 {
			id := fmt.Sprintf("visible-%d", i)
			data.Projects = append(data.Projects, domain.Project{ID: id, Name: id, TeamIDs: []string{f.public}})
		}
	})
	// The project policy stamp follows the issue's own membership read.
	atStamp := func(t *testing.T, change func()) context.Context {
		fired := false
		t.Cleanup(func() {
			if !fired {
				t.Error("project policy stamp was not read")
			}
		})
		return store.WithSQLStatementObserver(ctx, func(q string) {
			if !fired && strings.Contains(q, "SUM(revision)") && strings.Contains(q, "FROM workspace_states") {
				fired = true
				change()
			}
		})
	}
	project := func(ctx context.Context, ref string) (domain.Bootstrap, error) {
		return s.mcpWorkspaceDataForTool(ctx, actor, "list_issues", map[string]any{"project": ref})
	}
	t.Run("one generation", func(t *testing.T) {
		read := atStamp(t, func() {
			mutate(t, func(data *domain.Bootstrap) {
				for i := range data.Labels {
					if data.Labels[i].ID == "catalog-bug" {
						data.Labels[i].Name = "Renamed"
					}
				}
				for i := range data.Projects {
					if data.Projects[i].ID == "rename" {
						data.Projects[i].Name = "Apollo"
					}
				}
			})
		})
		data, err := s.mcpWorkspaceDataForTool(read, actor, "list_issues", map[string]any{"label": "Catalog bug", "project": "Apollo"})
		if err != nil || len(data.Projects) != 1 || data.Projects[0].ID != "rename" || len(data.Labels) != 0 {
			t.Fatalf("joint lookup returned %d projects and %d labels: %v", len(data.Projects), len(data.Labels), err)
		}
	})
	t.Run("label and release", func(t *testing.T) {
		label := domain.IssueLabel{ID: "summer-label", Name: "Summer bug", Scope: f.public}
		mutate(t, func(data *domain.Bootstrap) {
			data.Labels = append(data.Labels, label)
		})
		issue := authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records",
			map[string]any{"title": "Summer issue", "teamId": f.public, "labelIds": []string{label.ID}}, ws.URLKey, http.StatusCreated)
		// Publish the rename and release together just before the catalog read.
		changed := false
		defer f.probe.SetSkeletalReadObserverForTesting(nil)
		f.probe.SetSkeletalReadObserverForTesting(func(accessor string) {
			if changed || !strings.HasPrefix(accessor, "WorkspaceMetadataFields(") {
				return
			}
			changed = true
			mutate(t, func(data *domain.Bootstrap) {
				for i := range data.Labels {
					if data.Labels[i].ID == label.ID {
						data.Labels[i].Name = "Summer fix"
					}
				}
				// The old name still resolves, but its new label has no issues.
				data.Labels = append(data.Labels, domain.IssueLabel{ID: "summer-other", Name: label.Name, Scope: f.public})
				data.Releases = append(data.Releases, domain.Release{ID: "summer", Name: "Summer", IssueIDs: []string{issue.ID}})
			})
		})
		for _, name := range []string{label.Name, "Summer fix"} {
			page, err := s.callFlowTool(ctx, actor, "list_issues", map[string]any{"label": name, "release": "summer", "fields": []any{"title"}})
			if err != nil || !changed {
				t.Fatalf("catalog changed=%t, err=%v", changed, err)
			}
			items := issueCatalogPage(t, page)["items"].([]map[string]any)
			if name == label.Name && len(items) != 0 || name != label.Name && (len(items) != 1 || items[0]["id"] != issue.ID) {
				t.Fatalf("unexpected release matches for %q: %d", name, len(items))
			}
		}
	})
	for _, ref := range []string{"Roadmap", "missing"} {
		t.Run("issue scope/"+ref, func(t *testing.T) {
			set := func(member bool) {
				// Cleanup runs after the test context is canceled.
				if err := repo.SetTeamMembership(context.WithoutCancel(t.Context()), ws.ID, private, actor.User.ID, "member", member); err != nil {
					t.Fatal(err)
				}
				if err := f.probe.ReloadWorkspace(ctx, ws.URLKey); err != nil {
					t.Fatal(err)
				}
			}
			data, err := project(atStamp(t, func() { set(true); t.Cleanup(func() { set(false) }) }), ref)
			want := 1
			if ref == "missing" {
				want = 12
			}
			if err != nil || len(data.Projects) != want || data.Projects[0].ID != "public-second" {
				t.Fatalf("issue scope returned %d project headers, want %d starting with public-second: %v", len(data.Projects), want, err)
			}
		})
	}
	t.Run("policy retry", func(t *testing.T) {
		for _, tc := range []struct {
			name, user string
			revoke     bool
		}{
			{"unrelated", f.principals[3].user.ID, false}, {"revoked", actor.User.ID, true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				checks := 0
				read := store.WithSQLStatementObserver(ctx, func(q string) {
					if strings.Contains(q, "workspace_authz_epochs") && strings.Contains(q, "WHERE w.workspace_id=") {
						checks++
						if checks == 1 {
							if err := repo.SuspendMember(t.Context(), ws.ID, tc.user); err != nil {
								t.Fatal(err)
							}
							t.Cleanup(func() {
								if err := repo.ResumeMember(context.WithoutCancel(t.Context()), ws.ID, tc.user); err != nil {
									t.Error(err)
								}
							})
						}
					}
				})
				page, err := s.callFlowTool(read, actor, "list_issues", map[string]any{"project": "Roadmap"})
				if tc.revoke {
					if checks != 1 || page != nil || err == nil || err.Error() != "workspace access denied" {
						t.Fatalf("revoked member: checks=%d err=%v", checks, err)
					}
				} else if checks != 2 || page == nil || err != nil {
					t.Fatalf("unrelated change: checks=%d err=%v", checks, err)
				}
			})
		}
	})
	t.Run("classified cancellation", func(t *testing.T) {
		read, cancel := context.WithCancel(ctx)
		defer cancel()
		read = store.WithSQLStatementObserver(read, func(q string) {
			if strings.Contains(q, "m.role,m.status,t.team_id,t.role") {
				cancel()
			}
		})
		_, err := project(read, "Roadmap")
		var projection workspaceProjectionError
		if !errors.As(err, &projection) || !errors.Is(err, context.Canceled) || err.Error() != (workspaceProjectionError{cause: context.Canceled}).Error() {
			t.Fatalf("project projection cancellation: %v", err)
		}
	})
	t.Run("former slug", func(t *testing.T) {
		const ref = "/project/old-abcdef123456"
		data, err := project(ctx, ref)
		if err != nil {
			t.Fatal(err)
		}
		item, err := mcpFindProject(data, ref)
		if err != nil || item.ID != "former" {
			t.Fatalf("former slug resolved to %q: %v", item.ID, err)
		}
	})
}

func issueToolProjectionFixture(t *testing.T, seed func(*domain.Bootstrap, *domain.Issue)) (*server, mcpActor, domain.Issue) {
	t.Helper()
	repo := openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t))
	f := setupPolicyDifferential(t, repo)
	ws := f.data.Workspace.URLKey
	now := time.Now().UTC()
	issue := domain.Issue{ID: "projection-issue", Identifier: "CAT-440", Number: 440, Title: "Projection",
		Team: domain.Team{ID: f.public, Key: f.public}, Creator: f.data.Viewer, CreatedAt: now, UpdatedAt: now, Version: 1}
	if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.issue_projection", "", nil, func(data *domain.Bootstrap) error {
		issue.State = statesForTeam(data, f.public)[0]
		seed(data, &issue)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := repo.ImportIssues(t.Context(), ws, []domain.Issue{issue}); err != nil {
		t.Fatal(err)
	}
	if err := f.probe.ReloadWorkspace(store.WithColdTool(t.Context()), ws); err != nil {
		t.Fatal(err)
	}
	return &server{store: f.probe}, mcpActor{WorkspaceKey: ws, User: f.data.Viewer, APIKey: domain.APIKey{Scopes: []string{"read"}}}, issue
}

func TestMCPIssueCustomerRequestCount(t *testing.T) {
	s, actor, issue := issueToolProjectionFixture(t, func(data *domain.Bootstrap, issue *domain.Issue) {
		data.Customers = append(data.Customers, domain.Customer{ID: "customer", Name: "Customer"})
		data.CustomerRequests = append(data.CustomerRequests,
			domain.CustomerRequest{ID: "first", IssueID: issue.ID, CustomerID: "customer"},
			domain.CustomerRequest{ID: "second", IssueID: issue.ID, CustomerID: "customer"},
			domain.CustomerRequest{ID: "past", IssueID: issue.ID, ArchivedAt: &issue.CreatedAt})
	})
	page, err := s.callFlowTool(store.WithColdTool(t.Context()), actor, "list_issues", map[string]any{
		"hasCustomerRequests": true, "fields": []any{"customerRequestCount"},
	})
	if err != nil {
		t.Fatal(err)
	}
	items := mcpItems(t, page.(map[string]any))
	if !slices.ContainsFunc(items, func(row map[string]any) bool {
		return row["id"] == issue.ID && row["customerRequestCount"] == float64(2)
	}) {
		t.Fatalf("want two active requests on %s, got %v", issue.ID, items)
	}
}

func issueMilestoneFixture(t *testing.T) (*server, mcpActor, domain.Issue) {
	t.Helper()
	return issueToolProjectionFixture(t, func(data *domain.Bootstrap, issue *domain.Issue) {
		project := domain.Project{ID: "roadmap", Name: "Roadmap", TeamIDs: []string{issue.Team.ID}}
		milestone := domain.ProjectMilestone{ID: "launch", ProjectID: project.ID, Name: "Launch"}
		store.ChildrenOf(&project).AddMilestone(milestone)
		data.Projects = append(data.Projects, project)
		issue.Project = &domain.ProjectSummary{ID: project.ID, Name: project.Name}
		issue.ProjectMilestoneID = &milestone.ID
	})
}

func TestMCPIssueDetailMilestone(t *testing.T) {
	s, actor, issue := issueMilestoneFixture(t)
	detail, err := s.callFlowTool(store.WithColdTool(t.Context()), actor, "get_issue", map[string]any{"id": issue.ID})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"id": "launch", "name": "Launch"}
	if got := detail.(map[string]any)["projectMilestone"]; !reflect.DeepEqual(got, want) {
		t.Errorf("detail milestone = %v, want %v", got, want)
	}
}

func TestMCPIssueListMilestone(t *testing.T) {
	s, actor, issue := issueMilestoneFixture(t)
	page, err := s.callFlowTool(store.WithColdTool(t.Context()), actor, "list_issues", map[string]any{"fields": []any{"projectMilestone"}})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"id": "launch", "name": "Launch"}
	if !slices.ContainsFunc(mcpItems(t, page.(map[string]any)), func(row map[string]any) bool {
		return row["id"] == issue.ID && reflect.DeepEqual(row["projectMilestone"], want)
	}) {
		t.Fatalf("list missing milestone %v: %v", want, page)
	}
}

func TestMCPIssueCustomerRequestSetting(t *testing.T) {
	s, actor, issue := issueToolProjectionFixture(t, func(data *domain.Bootstrap, issue *domain.Issue) {
		data.CustomerRequests = append(data.CustomerRequests, domain.CustomerRequest{ID: "request", IssueID: issue.ID})
	})
	ctx := store.WithColdTool(t.Context())
	args := map[string]any{"fields": []any{"customerRequestCount"}}
	data, err := s.mcpWorkspaceDataForTool(ctx, actor, "list_issues", args)
	if err != nil {
		t.Fatal(err)
	}
	for _, enabled := range []bool{true, false} {
		data.WorkspaceSettings.FeatureFlags = map[string]bool{"customer-requests": enabled}
		page, err := s.pagedMCPIssues(ctx, actor, data, args)
		if err != nil {
			t.Fatal(err)
		}
		want := 0.0
		if enabled {
			want = 1
		}
		if !slices.ContainsFunc(mcpItems(t, page.(map[string]any)), func(row map[string]any) bool {
			return row["id"] == issue.ID && row["customerRequestCount"] == want
		}) {
			t.Errorf("enabled=%t want count %v, got %v", enabled, want, page)
		}
	}
}
