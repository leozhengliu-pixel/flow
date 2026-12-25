package main

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestSharedDashboardAndViewTeamAccess(t *testing.T) {
	testPrivateTeamReference(t, func(t *testing.T, f scalePlatformFixture) {
		workspace := f.data.Workspace.URLKey
		now := time.Now().UTC()
		teams := []domain.Team{
			{ID: "open"}, {ID: "closed-private", Private: true}, {ID: "closed-child"},
			{ID: "closed-restricted"}, {ID: "closed-retired", RetiredAt: &now},
		}
		err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "test.shared_teams", "", nil, func(data *domain.Bootstrap) error {
			estimate := 8.0
			completed := data.States[slices.IndexFunc(data.States, func(state domain.WorkflowState) bool { return state.Type == "completed" })]
			data.TeamSettings["open"] = domain.TeamSettings{TeamID: "open", EstimateType: "fibonacci"}
			data.TeamSettings["closed-child"] = domain.TeamSettings{TeamID: "closed-child", ParentTeamID: "closed-private"}
			data.TeamSettings["closed-restricted"] = domain.TeamSettings{TeamID: "closed-restricted", Access: "restricted"}
			dashboard := domain.Dashboard{ID: "shared", ShareToken: "shared", Widgets: []domain.DashboardWidget{
				{Type: "cycle_progress", Config: json.RawMessage(`{"projectIds":["open-project","closed-restricted-project"],"cycleId":"closed-child-cycle","viewId":"closed-retired","filters":{"cycleIds":["open-cycle","closed-private-cycle"]},"display":"table"}`)}, {Type: "project_progress"}, {Type: "issue_count"},
				{Type: "issue_count", Config: json.RawMessage(`{"teamIds":["closed-restricted"]}`)},
			}}
			for _, team := range teams {
				id := team.ID
				team.Key, team.Name = strings.ToUpper(id), id
				data.Teams = append(data.Teams, team)
				dashboard.TeamIDs = append(dashboard.TeamIDs, id)
				cycleID := id + "-cycle"
				data.Cycles = append(data.Cycles, domain.Cycle{ID: cycleID, TeamID: id, Name: cycleID, Status: "completed"})
				data.Issues = append(data.Issues, domain.Issue{ID: id + "-issue", Identifier: team.Key + "-1", Number: 1, Version: 1, Team: team, State: completed, CycleID: &cycleID, Creator: data.Viewer, CreatedAt: now, UpdatedAt: now, Estimate: &estimate, CompletedAt: &now})
				data.Projects = append(data.Projects, domain.Project{ID: id + "-project", Name: id + "-project", TeamIDs: []string{id}})
				data.SavedViews = append(data.SavedViews,
					domain.SavedView{ID: id, ShareToken: id, Scope: "team", TeamID: id},
					domain.SavedView{ID: id + "-project", ShareToken: id + "-project", Scope: "workspace", ProjectID: id + "-project"})
			}
			dashboard.Filters = map[string][]string{"teamIds": dashboard.TeamIDs, "projectIds": {"open-project", "closed-private-project"}, "cycleIds": {"open-cycle", "closed-retired-cycle"}, "viewIds": {"open", "closed-child"}}
			saveSettingCollection(data, dashboardsSettingsKey, []domain.Dashboard{dashboard})
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		w := resourceAccessScaleRead(t, f, nil, "", http.MethodGet, "/api/shared/dashboards/shared", workspace)
		var result struct {
			Dashboard domain.Dashboard
			Results   []domain.DashboardWidgetResult
		}
		if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || w.Code != http.StatusOK || len(result.Results) != 4 {
			t.Fatalf("dashboard status %d, decode %v", w.Code, err)
		}
		if !slices.Equal(result.Dashboard.TeamIDs, []string{"open"}) || strings.Contains(w.Body.String(), "closed-") {
			t.Error("shared dashboard should contain only open team references")
		}
		for _, ids := range [][]string{result.Dashboard.Filters["cycleIds"], result.Dashboard.Filters["projectIds"], result.Dashboard.Filters["viewIds"]} {
			if len(ids) != 1 || !strings.HasPrefix(ids[0], "open") {
				t.Errorf("unexpected shared filters %v", ids)
			}
		}
		for _, want := range []string{"open-project", "open-cycle", "table"} {
			if !strings.Contains(string(result.Results[0].Widget.Config), want) {
				t.Errorf("widget config lost %s", want)
			}
		}
		for i, want := range []string{"open-cycle", "open-project"} {
			rows := result.Results[i].Value.([]any)
			if len(rows) != 1 || rows[0].(map[string]any)["name"] != want {
				t.Errorf("want only %s, got %v", want, rows)
			}
			if i == 0 && len(rows) == 1 && rows[0].(map[string]any)["capacity"] != 8.0 {
				t.Errorf("the team completed 8 points, got capacity %v", rows[0].(map[string]any)["capacity"])
			}
		}
		for i, want := range []float64{1, 0} {
			if count := result.Results[i+2].Value.(map[string]any)["count"]; count != want {
				t.Errorf("issue count %v, want %v", count, want)
			}
		}
		for _, team := range teams {
			want := http.StatusNotFound
			if team.ID == "open" {
				want = http.StatusOK
			}
			for _, token := range []string{team.ID, team.ID + "-project"} {
				w := resourceAccessScaleRead(t, f, nil, "", http.MethodGet, "/api/shared/views/"+token+"?workspace="+workspace, workspace)
				if w.Code != want {
					t.Errorf("view %s status %d, want %d", token, w.Code, want)
				}
			}
		}
	})
}
