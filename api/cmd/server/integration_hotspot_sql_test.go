package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

type integrationHotspotStatement struct {
	query string
	args  []any
}

func TestIntegrationHotspotSQL(t *testing.T) {
	t.Setenv("FLOW_BOUNDED_METADATA", "off")
	t.Setenv("FLOW_RECORD_HYDRATION", "on")
	t.Setenv("FLOW_RECORD_JOURNAL", "on")
	for _, mode := range []string{"legacy", "bounded"} {
		t.Run(mode, func(t *testing.T) {
			config := platformDatabaseFixtureScaleDatabaseConfig(t)
			repo, err := store.OpenDatabase(config)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = repo.Close() })
			f := resourceAccessScaleFixture(t, repo)
			workspace := f.data.Workspace.URLKey
			team := authRequest[domain.Team](t, f.admin, http.MethodPost, f.host.URL+"/api/workspaces/"+workspace+"/teams", map[string]string{"name": "Hotspot team", "key": "HOT"}, "", http.StatusCreated)
			authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records", map[string]string{"title": "Hotspot issue", "teamId": team.ID}, workspace, http.StatusCreated)
			member, _ := resourceAccessScaleJoin(t, f, "Hotspot member", idgen.New("hotspot-member-")+"@example.test", "member", team.ID)
			admin := f.admin
			origin, _ := url.Parse(f.host.URL)
			f.host.Close()
			seedIntegrationHotspots(t, repo, workspace, 0)
			source := repo
			if mode == "bounded" {
				source, err = repo.BoundedMetadataViewForWorkspacesForTesting(t.Context(), workspace)
				if err != nil {
					t.Fatal(err)
				}
			}
			page, err := source.BeginWorkflowRunPage(t.Context(), workspace, "stale-workspace-id", "", 0, 1)
			if page != nil {
				page.Close()
			}
			if !errors.Is(err, store.ErrAuthForbidden) {
				t.Fatal("workflow history should reject an authorization for a different workspace ID", err)
			}
			service := &server{store: source, projectionGate: newMetadataReadGate(1, 1, time.Second, 0)}
			mux := http.NewServeMux()
			mux.HandleFunc("POST /api/workflows/{id}/run", service.runWorkflowDefinition)
			mux.HandleFunc("GET /api/workflow-runs", service.listWorkflowRuns)
			mux.HandleFunc("GET /api/projects", connectionOr(service.listProjectRecords, service.listProjectsConnection))
			handler := service.projectionGate.holdProjections(service.withColdMetadataRouteMux(mux, service.authenticate(mux)))
			request := func(method, path string, client *http.Client, status int) (*httptest.ResponseRecorder, []integrationHotspotStatement) {
				t.Helper()
				var statements []integrationHotspotStatement
				ctx := store.WithSQLStatementArgsObserverForTesting(t.Context(), func(query string, args []any) {
					query = strings.ToLower(strings.Join(strings.Fields(query), " "))
					statement := integrationHotspotStatement{query: query}
					if strings.Contains(path, "/api/projects?") && (strings.Contains(query, "issue_records") || strings.Contains(query, "customer_request_filter_records")) {
						statement.args = slices.Clone(args)
					}
					statements = append(statements, statement)
				})
				r := httptest.NewRequest(method, path, nil).WithContext(ctx)
				for _, cookie := range client.Jar.Cookies(origin) {
					r.AddCookie(cookie)
				}
				r.Header.Set("X-Workspace-Key", workspace)
				w := httptest.NewRecorder()
				decodes := source.WorkspaceMetadataDecodes()
				handler.ServeHTTP(w, r)
				if w.Code != status {
					t.Fatalf("%s returned status %d, want %d", method, w.Code, status)
				}
				if source.WorkspaceMetadataDecodes() != decodes || source.MetadataWorkUsedForTesting() != 0 {
					t.Fatal("request decoded a full workspace or leaked metadata work")
				}
				return w, statements
			}

			const executePath = "/api/workflows/workflow_hotspot/run"
			const historyPath = "/api/workflow-runs?workflowId=workflow_hotspot&limit=1"
			const projectPath = "/api/projects?q=Hotspot+target&limit=1&includeTotal=true"
			request(http.MethodPost, executePath, member, http.StatusForbidden)
			request(http.MethodGet, historyPath, member, http.StatusForbidden)
			var baseline [3]int
			for _, growth := range []int{0, 64} {
				if growth > 0 {
					if err := repo.ReloadWorkspace(t.Context(), workspace); err != nil {
						t.Fatal(err)
					}
					seedIntegrationHotspots(t, repo, workspace, growth)
					if mode == "bounded" {
						if err := source.RefreshInstalledMetadataViewForTesting(t.Context(), repo, workspace); err != nil {
							t.Fatal(err)
						}
					}
				}
				response, writeSQL := request(http.MethodPost, executePath, admin, http.StatusAccepted)
				var run domain.WorkflowRun
				if err := json.Unmarshal(response.Body.Bytes(), &run); err != nil || run.Status != "succeeded" || run.Attempt != 3 {
					t.Fatalf("manual run status=%q attempt=%d: %v", run.Status, run.Attempt, err)
				}
				response, historySQL := request(http.MethodGet, historyPath, admin, http.StatusOK)
				var runs []domain.WorkflowRun
				if err := json.Unmarshal(response.Body.Bytes(), &runs); err != nil || len(runs) != 1 || runs[0].ID != run.ID || response.Header().Get("X-Total-Count") != "3" {
					t.Fatalf("first page should contain the newly committed run: items=%d total=%s err=%v", len(runs), response.Header().Get("X-Total-Count"), err)
				}
				cursor := response.Header().Get("X-Next-Cursor")
				response, _ = request(http.MethodGet, historyPath+"&cursor="+cursor, admin, http.StatusOK)
				if err := json.Unmarshal(response.Body.Bytes(), &runs); cursor == "" || err != nil || len(runs) != 1 || runs[0].ID != "hotspot-newer-run" || runs[0].Output["result"] != "kept" {
					t.Fatal("second page should contain the full next run in timestamp order", err)
				}
				response, _ = request(http.MethodGet, "/api/workflow-runs?workflowId=evicted", admin, http.StatusOK)
				if response.Header().Get("X-Total-Count") != "0" || strings.TrimSpace(response.Body.String()) != "[]" {
					t.Fatal("the oldest run should be evicted when the history exceeds 500")
				}
				response, projectSQL := request(http.MethodGet, projectPath, admin, http.StatusOK)
				var page projectCustomerPage
				if err := json.Unmarshal(response.Body.Bytes(), &page); err != nil || len(page.Items) != 1 || page.Items[0].ID != "project_hotspot" || page.Total != 1 || len(page.Customers) != 1 || len(page.CustomerSummaries) != 1 {
					t.Fatal("expected only the selected project and its customer data", err)
				}
				if count := page.Items[0].IssueCount; count != 1 {
					t.Fatalf("project.list issue count = %d, want 1", count)
				}
				summary := page.CustomerSummaries["project_hotspot"]
				if summary == nil || !summary.UnknownCustomer || len(summary.Customers) != 1 || summary.Customers[0].ID != "hotspot-customer" || !summary.Customers[0].Important {
					t.Fatalf("direct and linked customer requests were not merged: %+v", summary)
				}
				checkIntegrationHotspotSQL(t, config.Driver, mode, writeSQL, historySQL, projectSQL)
				projectID := page.Items[0].ID
				if err := checkIntegrationHotspotProjectSQL(config.Driver, workspace, projectID, projectSQL); err != nil {
					t.Fatal(err)
				}
				if growth > 0 && mode == "legacy" {
					t.Run("reject-off-page-and-unbounded-reads", func(t *testing.T) {
						checkIntegrationHotspotProjectSQLRejections(t, config.Driver, workspace, projectID, projectSQL)
					})
				}
				counts := [3]int{len(writeSQL), len(historySQL), len(projectSQL)}
				t.Logf("unrelated rows per collection=%d workflow.run=%d workflow.runs=%d project.list=%d", growth, counts[0], counts[1], counts[2])
				if growth == 0 {
					baseline = counts
				} else if counts[0] > baseline[0] || counts[1] > baseline[1] || counts[2] > baseline[2] {
					t.Fatalf("SQL statements grew with unrelated records: got %v, want %v", counts, baseline)
				}
			}
			data, ok := repo.BootstrapFor(workspace)
			if !ok || !slices.ContainsFunc(data.Notifications, func(n domain.Notification) bool { return n.ID == "hotspot-existing-notification" }) ||
				!slices.ContainsFunc(data.Notifications, func(n domain.Notification) bool { return n.SourceID == "workflow_hotspot" && n.Type == "workflow" }) {
				t.Fatal("execution should append a notification and keep existing notifications")
			}
		})
	}
}

func checkIntegrationHotspotSQL(t *testing.T, driver, mode string, write, history, projects []integrationHotspotStatement) {
	t.Helper()
	appendNotification := false
	eventAt := 0
	for i, statement := range write {
		query := statement.query
		appendNotification = appendNotification || strings.HasPrefix(query, "insert into workspace_content_records")
		if strings.HasPrefix(query, "insert into domain_events(") {
			eventAt = i + 1
		}
		if strings.Contains(query, "from issue_records") && !strings.Contains(query, "where workspace_key=? and id=?") ||
			strings.Contains(query, "from workspace_content_records") && !strings.Contains(query, " and id=?") {
			t.Fatalf("workflow.run touched an unbounded issue or content range: %s", query)
		}
	}
	if !appendNotification {
		t.Fatal("workflow.run did not write a notification row")
	}
	for _, statement := range history {
		query := statement.query
		if strings.Contains(query, "issue_records") || strings.Contains(query, "workspace_content_records") || strings.Contains(query, "customer_request_filter_records") {
			t.Fatalf("workflow.runs read an unrelated collection: %s", query)
		}
	}
	writeCount := len(write)
	writeTotalBudget := 0
	if driver == "mysql" {
		writeTotalBudget = 104
	} else if driver == "postgres" || driver == "postgresql" {
		writeTotalBudget = 93
	}
	if writeTotalBudget != 0 {
		// The network databases also expose the journal flush, catalog
		// bookkeeping and event numbering after the event insert. Bound
		// the original workflow work and the full request separately.
		if eventAt == 0 || len(write) > writeTotalBudget {
			t.Fatalf("unexpected %s workflow.run SQL budget: event at %d, total %d", driver, eventAt, len(write))
		}
		t.Logf("%s workflow.run statement counts: event at %d, total %d", driver, eventAt, len(write))
		writeCount = eventAt
	}
	// Allow the page's issue aggregate and the policy checks around the
	// project and customer reads. Bounded recovery also reads team policy
	// in batches and checks the identity provider settings.
	projectBudget := 19
	if mode == "bounded" {
		projectBudget = 24
	}
	if writeCount > 64 || len(history) > 12 || len(projects) > projectBudget {
		t.Fatalf("unexpected SQL budget: workflow.run=%d of %d workflow.runs=%d project.list=%d", writeCount, len(write), len(history), len(projects))
	}
}

func checkIntegrationHotspotProjectSQL(driver, workspace, projectID string, statements []integrationHotspotStatement) error {
	const direct = "from customer_request_filter_records r where r.workspace_key=? and r.issue_id='' and r.project_id in (?) union all select "
	const linked = "from issue_records i cross join customer_request_filter_records r where i.workspace_key=? and i.project_id in (?) and r.workspace_key=i.workspace_key and r.issue_id=i.id and r.issue_id<>'') r "
	identity := "i.project_id"
	if driver == "mysql" {
		identity = "cast(i.project_id as binary)"
	}
	// This request uses the administrator's all-team scope. Check the bound
	// project IDs as well as the SQL since IN (?) can still bind another project.
	count := "select " + identity + ",count(*) from issue_records i where i.workspace_key=? and i.archived=? and i.project_id in (?) and 1=1 group by " + identity
	summaries, counts := 0, 0
	for _, statement := range statements {
		query := statement.query
		switch {
		case strings.Contains(query, "workspace_content_records"):
			return fmt.Errorf("project.list read content records: %s", query)
		case strings.Contains(query, "customer_request_filter_records"):
			if !strings.Contains(query, direct) || !strings.Contains(query, linked) ||
				strings.Count(query, "customer_request_filter_records") != 2 || strings.Count(query, "issue_records") != 1 ||
				!slices.Equal(statement.args, []any{workspace, projectID, workspace, projectID}) {
				return fmt.Errorf("project.list read customer requests outside its one-project page: %s", query)
			}
			summaries++
		case strings.Contains(query, "issue_records"):
			if query != count || !slices.Equal(statement.args, []any{workspace, 0, projectID}) {
				return fmt.Errorf("project.list read issues outside its one-project page: %s", query)
			}
			counts++
		}
	}
	if summaries != 1 || counts != 1 {
		return fmt.Errorf("project.list executed %d customer summaries and %d issue counts, want one each", summaries, counts)
	}
	return nil
}

func checkIntegrationHotspotProjectSQLRejections(t *testing.T, driver, workspace, projectID string, statements []integrationHotspotStatement) {
	t.Helper()
	for i, statement := range statements {
		if !strings.Contains(statement.query, ",count(*) from issue_records i ") {
			continue
		}
		modified := slices.Clone(statements)
		modified[i].args = []any{workspace, 0, "hotspot-noise-000-project"}
		if err := checkIntegrationHotspotProjectSQL(driver, workspace, projectID, modified); err == nil {
			t.Error("guard accepted a count bound to an off-page project")
		}
		modified[i].query = strings.Replace(statement.query, " and i.project_id in (?)", "", 1)
		modified[i].args = []any{workspace, 0}
		if err := checkIntegrationHotspotProjectSQL(driver, workspace, projectID, modified); err == nil {
			t.Error("guard accepted a workspace-wide issue count")
		}
		return
	}
	t.Fatal("no observed issue count to exercise the guard")
}

func seedIntegrationHotspots(t *testing.T, repo *store.SQLiteStore, workspace string, growth int) {
	t.Helper()
	err := repo.MutateWorkspace(t.Context(), workspace, "test.integration_hotspots", "", nil, func(data *domain.Bootstrap) error {
		stamp := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
		data.WorkflowRuns = []domain.WorkflowRun{{ID: "hotspot-evicted-run", WorkflowID: "evicted", StartedAt: stamp}}
		for i := range 497 {
			data.WorkflowRuns = append(data.WorkflowRuns, domain.WorkflowRun{ID: fmt.Sprintf("hotspot-noise-run-%03d", i), WorkflowID: "other", StartedAt: stamp})
		}
		data.WorkflowRuns = append(data.WorkflowRuns,
			domain.WorkflowRun{ID: "hotspot-newer-run", WorkflowID: "workflow_hotspot", Attempt: 1, StartedAt: stamp.Add(time.Minute), Output: map[string]string{"result": "kept"}},
			domain.WorkflowRun{ID: "hotspot-earlier-run", WorkflowID: "workflow_hotspot", Attempt: 2, StartedAt: stamp},
		)
		template := data.Issues[0]
		if growth == 0 {
			data.WorkflowDefinitions = append(data.WorkflowDefinitions, domain.WorkflowDefinition{
				ID: "workflow_hotspot", Name: "Hotspot workflow", Trigger: "manual", Enabled: true, CreatorID: data.Viewer.ID,
				Actions: []domain.WorkflowAction{{Type: "notify"}},
			})
			project := domain.Project{ID: "project_hotspot", Name: "Hotspot target", TeamIDs: []string{template.Team.ID}}
			data.Projects = append(data.Projects, project)
			data.Issues[0].Project = &domain.ProjectSummary{ID: project.ID, Name: project.Name}
			data.Customers = append(data.Customers, domain.Customer{ID: "hotspot-customer", Name: "Hotspot customer"})
			data.CustomerRequests = append(data.CustomerRequests,
				domain.CustomerRequest{ID: "hotspot-direct", ProjectID: project.ID, CustomerID: "hotspot-customer"},
				domain.CustomerRequest{ID: "hotspot-linked", IssueID: template.ID, CustomerID: "hotspot-customer", Priority: 1},
				domain.CustomerRequest{ID: "hotspot-unknown", IssueID: template.ID},
			)
			data.Notifications = append(data.Notifications, domain.Notification{ID: "hotspot-existing-notification", IssueID: template.ID, RecipientID: data.Viewer.ID, Type: "comment", CreatedAt: stamp})
		}
		for i := range growth {
			id := fmt.Sprintf("hotspot-noise-%03d", i)
			project := domain.Project{ID: id + "-project", Name: "Other project " + id, TeamIDs: []string{template.Team.ID}}
			data.Projects = append(data.Projects, project)
			issue := template
			issue.ID, issue.Identifier, issue.Number = id, id, 5000+i
			issue.Project = &domain.ProjectSummary{ID: project.ID, Name: project.Name}
			issue.Description = strings.Repeat("unrelated body ", 256)
			data.Issues = append(data.Issues, issue)
			data.Comments[id] = []domain.Comment{{ID: id + "-comment", Body: "unrelated comment", User: data.Viewer, CreatedAt: stamp}}
			data.Notifications = append(data.Notifications, domain.Notification{ID: id + "-notification", IssueID: id, RecipientID: data.Viewer.ID, Type: "comment", CreatedAt: stamp})
			data.CustomerRequests = append(data.CustomerRequests, domain.CustomerRequest{ID: id + "-request", IssueID: id, CustomerID: "hotspot-customer"})
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
