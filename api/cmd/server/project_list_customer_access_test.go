package main

import (
	"net/http"
	"net/url"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

func TestProjectListCustomerAccess(t *testing.T) {
	repo := openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t))
	f := resourceAccessScaleFixture(t, repo)
	workspace, public := f.data.Workspace.URLKey, f.data.Teams[0]
	member, viewer := resourceAccessScaleJoin(t, f, "Directory member", idgen.New("directory-")+"@example.test", "member", public.ID)
	private := domain.Team{ID: idgen.New("private-"), Key: "PRV", Name: "Private", Private: true}
	const project = "customer-directory"
	if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "test.project_customer_access", project, nil, func(data *domain.Bootstrap) error {
		data.Teams = append(data.Teams, private)
		data.TeamSettings[private.ID] = domain.TeamSettings{TeamID: private.ID, Access: "private"}
		data.Projects = []domain.Project{{ID: project, Name: "Customer directory", TeamIDs: []string{public.ID, private.ID}}}
		parent := "shared-parent"
		data.Issues = []domain.Issue{
			{ID: "hidden", Identifier: "PRV-1", Number: 1, Team: private, Project: &domain.ProjectSummary{ID: project}},
			{ID: parent, Identifier: "PRV-2", Number: 2, Team: private, Permissions: []domain.IssuePermission{{SubjectType: "user", SubjectID: viewer.ID, Role: "viewer"}}},
			{ID: "shared", Identifier: "PRV-3", Number: 3, Team: private, ParentID: &parent, Project: &domain.ProjectSummary{ID: project}},
		}
		data.Customers = []domain.Customer{{ID: "direct", Name: "Direct"}, {ID: "inherited", Name: "Inherited"}, {ID: "private", Name: "Private"}}
		data.CustomerRequests = []domain.CustomerRequest{
			{ID: "r1", ProjectID: project, CustomerID: "direct"},
			{ID: "r2", IssueID: "shared", CustomerID: "inherited", Priority: 1},
			{ID: "r3", IssueID: "hidden", CustomerID: "private"},
			{ID: "r4", IssueID: "hidden", CustomerID: "direct", Priority: 1},
			{ID: "r5", IssueID: "hidden"},
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	list := func(t *testing.T, client *http.Client, token, filter string) projectCustomerPage {
		t.Helper()
		path := "/api/projects?includeTotal=true"
		if filter != "" {
			path += "&filter=" + url.QueryEscape(`[{"field":"customers","operator":"is","values":["customer:`+filter+`"]}]`)
		}
		return decodeRecorder[projectCustomerPage](t, resourceAccessScaleRead(t, f, client, token, http.MethodGet, path, workspace), http.StatusOK)
	}
	for _, filter := range []string{"", "direct", "inherited", "private"} {
		t.Run("member-"+filter, func(t *testing.T) {
			page := list(t, member, "", filter)
			if filter == "private" {
				if page.Total != 0 || len(page.Items)+len(page.Customers)+len(page.CustomerSummaries) != 0 {
					t.Fatal("a hidden issue changed the project filter")
				}
				return
			}
			summary := page.CustomerSummaries[project]
			if page.Total != 1 || len(page.Items) != 1 || page.Items[0].ID != project || page.Items[0].IssueCount != 1 ||
				summary == nil || summary.UnknownCustomer || len(summary.Customers) != 2 || len(page.Customers) != 2 {
				t.Fatalf("unexpected visible demand: total=%d summary=%+v customers=%d", page.Total, summary, len(page.Customers))
			}
			if a, b := summary.Customers[0], summary.Customers[1]; a.ID != "direct" || a.Important || b.ID != "inherited" || !b.Important {
				t.Fatalf("direct and inherited demand changed: %+v", summary.Customers)
			}
			for _, customer := range page.Customers {
				if customer.ID == "private" {
					t.Fatal("hidden demand contributed a customer record")
				}
			}
		})
	}

	t.Run("member-selected", func(t *testing.T) {
		memberFixture := f
		memberFixture.admin = member
		token := scaleKey(t, memberFixture, []string{"read"}, []string{public.ID})
		page := list(t, nil, token, "direct")
		summary := page.CustomerSummaries[project]
		if page.Total != 1 || summary == nil || len(summary.Customers) != 1 || summary.Customers[0].ID != "direct" || summary.Customers[0].Important || len(page.Customers) != 1 {
			t.Fatal("team selection changed direct demand or retained private demand")
		}
		if hidden := list(t, nil, token, "inherited"); hidden.Total != 0 || len(hidden.Items) != 0 {
			t.Fatal("team selection included a shared private issue")
		}
	})

	// An owner with full private-team access can see all demand. A
	// public-only key of that same owner still sees direct demand only.
	if err := repo.SetTeamMembership(t.Context(), f.data.Workspace.ID, private.ID, f.data.Viewer.ID, "member", true); err != nil {
		t.Fatal(err)
	}
	full := list(t, f.admin, "", "private")
	if summary := full.CustomerSummaries[project]; full.Total != 1 || summary == nil || !summary.UnknownCustomer || len(summary.Customers) != 3 {
		t.Fatal("authorized demand was dropped")
	}
	key := scaleKey(t, f, []string{"read"}, []string{public.ID})
	selected := list(t, nil, key, "")
	if summary := selected.CustomerSummaries[project]; selected.Total != 1 || summary == nil || summary.UnknownCustomer ||
		len(summary.Customers) != 1 || summary.Customers[0].ID != "direct" || summary.Customers[0].Important {
		t.Fatal("team-selected key did not retain only direct demand")
	}
	if page := list(t, nil, key, "private"); page.Total != 0 || len(page.Items) != 0 {
		t.Fatal("team-selected key matched hidden demand")
	}
}
