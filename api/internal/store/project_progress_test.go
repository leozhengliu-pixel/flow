package store

import (
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestProjectProgressHistoryReplaysStateTransitions(t *testing.T) {
	start := time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC)
	startedAt := start.AddDate(0, 0, 7).Add(2 * time.Hour)
	completedAt := start.AddDate(0, 0, 14).Add(3 * time.Hour)
	team := domain.Team{ID: "team", Name: "Team", Key: "T"}
	unstarted := domain.WorkflowState{ID: "state_unstarted", TeamID: team.ID, Name: "Todo", Type: "unstarted"}
	started := domain.WorkflowState{ID: "state_started", TeamID: team.ID, Name: "In Progress", Type: "started"}
	completed := domain.WorkflowState{ID: "state_completed", TeamID: team.ID, Name: "Done", Type: "completed"}
	project := domain.Project{ID: "project", Name: "Project", TeamIDs: []string{team.ID}, StartDate: stringPtr("2026-01-05")}
	estimate := 3.0
	issue := domain.Issue{ID: "issue", CreatedAt: start, UpdatedAt: completedAt, Estimate: &estimate, Team: team, State: completed, Project: &domain.ProjectSummary{ID: project.ID}, Labels: []domain.IssueLabel{}}
	data := domain.Bootstrap{
		Projects: []domain.Project{project},
		Issues:   []domain.Issue{issue},
		States:   []domain.WorkflowState{unstarted, started, completed},
		Activities: map[string][]domain.ActivityEvent{"issue": {
			{Type: "issue.updated", CreatedAt: startedAt, Metadata: map[string]string{"stateBeforeId": unstarted.ID, "stateId": started.ID}},
			{Type: "issue.updated", CreatedAt: completedAt, Metadata: map[string]string{"stateBeforeId": started.ID, "stateId": completed.ID}},
		}},
	}

	if !refreshProjectProgressHistories(&data, start.AddDate(0, 0, 21)) {
		t.Fatal("progress history was not generated")
	}
	history := data.Projects[0]
	if len(history.InProgressScopeHistory) != 4 || len(history.CompletedScopeHistory) != 4 {
		t.Fatalf("history length = %d/%d, want four points", len(history.InProgressScopeHistory), len(history.CompletedScopeHistory))
	}
	if got := history.InProgressScopeHistory[0].Value; got != 0 {
		t.Fatalf("started at project start = %v, want 0", got)
	}
	if got := history.InProgressScopeHistory[1].Value; got != estimate {
		t.Fatalf("started after transition = %v, want %v", got, estimate)
	}
	if got := history.CompletedScopeHistory[1].Value; got != 0 || history.CompletedScopeHistory[2].Value != estimate {
		t.Fatalf("completed history = %#v, want 0 then %v", history.CompletedScopeHistory, estimate)
	}
	if got := history.ScopeHistory[0].Value; got != estimate {
		t.Fatalf("scope history = %v, want estimate %v", got, estimate)
	}
}

func stringPtr(value string) *string { return &value }

func TestProjectProgressEstimateReplay(t *testing.T) {
	start := time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC)
	event := func(day int, before string) domain.ActivityEvent {
		return domain.ActivityEvent{Type: "issue.updated", CreatedAt: start.AddDate(0, 0, day), Metadata: domain.ActivityMetadata{"estimateBefore": before}}
	}
	unrelated := event(1, "")
	unrelated.Metadata = domain.ActivityMetadata{"title": "Renamed"}
	for _, tc := range []struct {
		name    string
		current *float64
		events  []domain.ActivityEvent
		want    [3]float64
	}{
		{"separate", new(5.0), []domain.ActivityEvent{unrelated, event(7, ""), event(14, "0")}, [3]float64{1, 0, 5}},
		{"same day", new(5.0), []domain.ActivityEvent{event(7, ""), event(7, "0")}, [3]float64{1, 5, 5}},
		{"cleared", nil, []domain.ActivityEvent{event(7, " 5 ")}, [3]float64{5, 1, 1}},
		{"zero", new(0.0), []domain.ActivityEvent{event(7, "")}, [3]float64{1, 0, 0}},
		{"malformed", new(5.0), []domain.ActivityEvent{unrelated, event(6, "bad"), event(7, " "), event(14, "-3")}, [3]float64{0, 0, 5}},
		{"absent", new(5.0), []domain.ActivityEvent{unrelated}, [3]float64{5, 5, 5}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, compact := range []bool{false, true} {
				issues := []progressIssue{{id: "issue", created: start, estimate: tc.current, teamID: "child"}}
				events := map[string][]domain.ActivityEvent{"issue": tc.events}
				settings := map[string]domain.TeamSettings{
					"child":  {ParentTeamID: "parent", InheritIssueEstimation: true, EstimateCountUnestimated: new(false)},
					"parent": {EstimateCountUnestimated: new(true)},
				}
				var project domain.Project
				refreshProjectProgressForm(&project, issues, nil, events, settings, start.AddDate(0, 0, 14), compact)
				var queued domain.Project
				if _, err := rebuildQueuedHistory(t.Context(), &queued, issues, nil, events, settings, start, start.AddDate(0, 0, 14), compact); err != nil || !sameProjectProgressHistories(queued, project) {
					t.Fatalf("compact=%t worker history %+v differs from %+v: %v", compact, queued.ProgressHistory, project.ProgressHistory, err)
				}
				for i, want := range tc.want {
					if got := progressSampleAt(project.ProgressHistory, start.AddDate(0, 0, 7*i)).ScopeEstimate; got != want {
						t.Errorf("compact=%t week=%d got %v want %v", compact, i, got, want)
					}
				}
			}
		})
	}
}

func TestProjectProgressUnestimatedSettings(t *testing.T) {
	settings := map[string]domain.TeamSettings{
		"child":   {ParentTeamID: "middle", InheritIssueEstimation: true},
		"middle":  {ParentTeamID: "parent", InheritIssueEstimation: true},
		"parent":  {EstimateCountUnestimated: new(false)},
		"own":     {ParentTeamID: "parent", EstimateCountUnestimated: new(true)},
		"missing": {ParentTeamID: "unknown", InheritIssueEstimation: true, EstimateCountUnestimated: new(false)},
		"cycle":   {ParentTeamID: "loop", InheritIssueEstimation: true, EstimateCountUnestimated: new(false)},
		"loop":    {ParentTeamID: "cycle", InheritIssueEstimation: true},
	}
	for id, want := range map[string]float64{"child": 0, "own": 1, "missing": 0, "unknown": 1, "cycle": 0, "loop": 1} {
		if got := unestimatedPoints(settings, id); got != want {
			t.Errorf("%s got %v want %v", id, got, want)
		}
	}
	settings["parent"] = domain.TeamSettings{EstimateCountUnestimated: new(true)}
	if got := unestimatedPoints(settings, "child"); got != 1 {
		t.Errorf("after parent change got %v want 1", got)
	}
}
