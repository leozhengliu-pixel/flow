package main

import (
	"fmt"
	"net/http"
	"slices"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestFirstCycleStartsOnNextTeamStartDay(t *testing.T) {
	const team = "team"
	// It is already Tuesday in UTC, but still Monday in the team's zone.
	now := time.Date(2026, 12, 8, 3, 0, 0, 0, time.UTC)
	for _, test := range []struct {
		weekday time.Weekday
		day     int
	}{{time.Monday, 14}, {time.Tuesday, 8}} {
		data := domain.Bootstrap{
			TeamSettings:  map[string]domain.TeamSettings{team: {TeamID: team, Timezone: "America/Los_Angeles"}},
			CycleSettings: map[string]domain.CycleSettings{team: {Enabled: true, AutoCreate: true, StartsOn: int(test.weekday), UpcomingCount: 2, DurationWeeks: 2, CooldownWeeks: 2}},
		}
		ensureUpcomingCycles(&data, team, now)
		wantDate := time.Date(2026, 12, test.day, 0, 0, 0, 0, time.UTC)
		if len(data.Cycles) != 2 || currentCycle(&data, team) != nil || !data.Cycles[0].StartsAt.Equal(wantDate) {
			t.Fatalf("%v: want two future cycles from %v, got %+v", test.weekday, wantDate, data.Cycles)
		}
		starts := wantDate.Add(8 * time.Hour)
		if cycleScheduleDue(&data, team, starts.Add(-time.Second)) || !cycleScheduleDue(&data, team, starts) {
			t.Fatalf("%v: the first cycle is due at team midnight (%v)", test.weekday, starts)
		}
		advanceCycleSchedule(&data, team, starts)
		if current := currentCycle(&data, team); current == nil || current.Number != 1 || countUpcomingCycles(&data, team) != 2 {
			t.Fatalf("%v: first cycle did not start and replenish the schedule", test.weekday)
		}
	}
}

func TestCreateTeamUsesCreatorTimezone(t *testing.T) {
	for _, bounded := range []bool{false, true} {
		t.Run(fmt.Sprintf("bounded=%t", bounded), func(t *testing.T) {
			var workspace string
			repo := deliveryMaintenanceStore(t, bounded, func(seed *store.SQLiteStore) { workspace = seed.Bootstrap().Workspace.URLKey })
			svc := &server{store: repo, authDisabled: true, uploadPath: t.TempDir()}
			handler := newHandler(svc)
			requestJSON[domain.UserSettings](t, handler, http.MethodPatch, "/api/account/settings?workspace="+workspace,
				map[string]any{"timezone": "Asia/Tokyo"}, http.StatusOK)
			team := requestJSON[domain.Team](t, handler, http.MethodPost, "/api/workspaces/"+workspace+"/teams",
				map[string]any{"name": "Timezone team", "key": "TZT"}, http.StatusCreated)
			data, found := repo.BootstrapFor(workspace)
			if !found || data.TeamSettings[team.ID].Timezone != "Asia/Tokyo" {
				t.Fatalf("new team timezone = %q", data.TeamSettings[team.ID].Timezone)
			}
		})
	}
}

func TestAddingBacklogIssueToCycleUsesFirstUnstartedState(t *testing.T) {
	for _, bounded := range []bool{false, true} {
		t.Run(fmt.Sprintf("bounded=%t", bounded), func(t *testing.T) {
			var workspace, issueID string
			const cycle = "planned-cycle"
			repo := deliveryMaintenanceStore(t, bounded, func(seed *store.SQLiteStore) {
				workspace = seed.Bootstrap().Workspace.URLKey
				err := seed.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "test.cycle_backlog", "", nil, func(data *domain.Bootstrap) error {
					issue := &data.Issues[0]
					issueID = issue.ID
					state := func(id, name, kind string, pos float64) domain.WorkflowState {
						return domain.WorkflowState{ID: id, Name: name, Type: kind, TeamID: issue.Team.ID, Position: pos}
					}
					backlog := state("intake", "Intake", "backlog", 0)
					data.States = append(data.States, backlog, state("later", "Later", "unstarted", 2), state("ready", "Ready", "unstarted", 1))
					settings := teamSettings(data, issue.Team.ID)
					settings.TriageEnabled, settings.DefaultStateID = true, backlog.ID
					data.TeamSettings[issue.Team.ID] = settings
					issue.State, issue.TriagedAt, issue.CycleID = backlog, nil, nil
					data.Cycles = append(data.Cycles, domain.Cycle{ID: cycle, TeamID: issue.Team.ID, Number: 1, Status: "upcoming"})
					return nil
				})
				if err != nil {
					t.Fatal(err)
				}
			})
			handler := newHandler(&server{store: repo, authDisabled: true, uploadPath: t.TempDir()})
			issue := requestJSON[domain.Issue](t, handler, http.MethodPatch, "/api/issue-records/"+issueID+"?workspace="+workspace,
				map[string]any{"cycleId": cycle}, http.StatusOK)
			if issue.State.ID != "ready" || optionalID(issue.CycleID) != cycle || issue.TriagedAt == nil || issue.StatusChangedAt == nil {
				t.Fatalf("adding to cycle did not transition the backlog issue: state=%q cycle=%v triaged=%v", issue.State.ID, issue.CycleID, issue.TriagedAt)
			}
			activity, _, err := repo.ResourceActivitiesPage(t.Context(), workspace, issueID, "", 10)
			if err != nil || !slices.ContainsFunc(activity, func(event domain.ActivityEvent) bool {
				return event.Type == "issue.updated" && event.Metadata["stateId"] == "ready" && event.Metadata["cycle"] == cycle
			}) {
				t.Fatalf("cycle assignment should record both changes, got %+v, %v", activity, err)
			}
		})
	}
}
