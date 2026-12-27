package main

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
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
