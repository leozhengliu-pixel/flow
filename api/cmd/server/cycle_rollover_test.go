package main

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func scheduleIssue(id, cycleID, stateType string) domain.Issue {
	return domain.Issue{ID: id, CycleID: stringPointer(cycleID), State: domain.WorkflowState{ID: "state_" + stateType, Type: stateType}, Team: domain.Team{ID: "team_a"}}
}

func issueCycle(t *testing.T, data *domain.Bootstrap, id string) string {
	t.Helper()
	for _, issue := range data.Issues {
		if issue.ID == id {
			return optionalID(issue.CycleID)
		}
	}
	t.Fatalf("issue %s missing", id)
	return ""
}

// A cycle's days begin and end at midnight in the team's timezone: a team east of UTC ends its
// cycle before UTC midnight, a team west of UTC after it.
func TestCycleMaintenanceFollowsTeamTimezone(t *testing.T) {
	for _, test := range []struct {
		zone          string
		before, after time.Time
	}{
		// 2026-11-02 00:00 in Shanghai is 2026-11-01 16:00 UTC.
		{"Asia/Shanghai", day("2026-11-01").Add(15*time.Hour + 59*time.Minute), day("2026-11-01").Add(16 * time.Hour)},
		// 2026-11-02 00:00 in Los Angeles (PST) is 2026-11-02 08:00 UTC.
		{"America/Los_Angeles", day("2026-11-02").Add(7*time.Hour + 59*time.Minute), day("2026-11-02").Add(8 * time.Hour)},
	} {
		t.Run(test.zone, func(t *testing.T) {
			data := scheduleFixture(
				scheduledCycle("c1", 1, "current", "2026-10-19", "2026-11-01"),
				scheduledCycle("c2", 2, "upcoming", "2026-11-02", "2026-11-15"),
				scheduledCycle("c3", 3, "upcoming", "2026-11-16", "2026-11-29"),
			)
			data.CycleSettings["team_a"] = domain.CycleSettings{Enabled: true, AutoCreate: true, AutoMigrate: true, DurationWeeks: 2, UpcomingCount: 2}
			data.TeamSettings = map[string]domain.TeamSettings{"team_a": {TeamID: "team_a", Timezone: test.zone}}
			if cycleScheduleDue(data, "team_a", test.before) {
				t.Fatalf("the cycle ended before midnight in %s", test.zone)
			}
			if !cycleScheduleDue(data, "team_a", test.after) {
				t.Fatalf("the cycle did not end at midnight in %s", test.zone)
			}
			advanceCycleSchedule(data, "team_a", test.after)
			expectCycle(t, data, "c1", "completed", "2026-10-19", "2026-11-01")
			expectCycle(t, data, "c2", "current", "2026-11-02", "2026-11-15")
		})
	}
}

// Cycles that ended while no maintenance ran are completed on their planned dates, one after
// the other, and the open issues land in the first cycle that has not ended. Completed and
// canceled issues stay in the cycle they were in.
func TestCycleMaintenanceCatchesUpElapsedCycles(t *testing.T) {
	data := scheduleFixture(
		scheduledCycle("c1", 1, "current", "2026-10-05", "2026-10-18"),
		scheduledCycle("c2", 2, "upcoming", "2026-10-19", "2026-11-01"),
		scheduledCycle("c3", 3, "upcoming", "2026-11-02", "2026-11-15"),
	)
	data.CycleSettings["team_a"] = domain.CycleSettings{Enabled: true, AutoCreate: true, AutoMigrate: true, DurationWeeks: 2, UpcomingCount: 2}
	data.Issues = []domain.Issue{
		scheduleIssue("todo", "c1", "unstarted"),
		scheduleIssue("doing", "c1", "started"),
		scheduleIssue("done", "c1", "completed"),
		scheduleIssue("dropped", "c1", "canceled"),
		scheduleIssue("planned", "c2", "unstarted"),
	}
	now := day("2026-11-20").Add(9 * time.Hour)
	if !cycleScheduleDue(data, "team_a", now) || !cycleScheduleMigrates(data, "team_a", now) {
		t.Fatal("an ended cycle was not due")
	}
	advanceCycleSchedule(data, "team_a", now)
	expectCycle(t, data, "c1", "completed", "2026-10-05", "2026-10-18")
	expectCycle(t, data, "c2", "completed", "2026-10-19", "2026-11-01")
	expectCycle(t, data, "c3", "completed", "2026-11-02", "2026-11-15")
	current := currentCycle(data, "team_a")
	if current == nil || current.Number != 4 || current.StartsAt.Format(time.DateOnly) != "2026-11-16" || current.EndsAt.Format(time.DateOnly) != "2026-11-29" {
		t.Fatalf("current cycle = %#v, want cycle 4 on 2026-11-16..2026-11-29", current)
	}
	if countUpcomingCycles(data, "team_a") != 2 {
		t.Fatalf("upcoming cycles = %d, want 2", countUpcomingCycles(data, "team_a"))
	}
	for id, want := range map[string]string{"todo": current.ID, "doing": current.ID, "planned": current.ID, "done": "c1", "dropped": "c1"} {
		if got := issueCycle(t, data, id); got != want {
			t.Fatalf("issue %s is in cycle %s, want %s", id, got, want)
		}
	}
	if cycleScheduleDue(data, "team_a", now) {
		t.Fatal("caught-up schedule is still due")
	}
}

// A cooldown that passed while no maintenance ran: the next cycle starts on its planned day.
func TestCycleMaintenanceCatchesUpAfterCooldown(t *testing.T) {
	data := scheduleFixture(
		scheduledCycle("c1", 1, "current", "2026-10-19", "2026-11-01"),
		scheduledCycle("c2", 2, "upcoming", "2026-11-16", "2026-11-29"),
		scheduledCycle("c3", 3, "upcoming", "2026-12-14", "2026-12-27"),
	)
	data.CycleSettings["team_a"] = domain.CycleSettings{Enabled: true, AutoCreate: true, AutoMigrate: true, DurationWeeks: 2, CooldownWeeks: 2, UpcomingCount: 2}
	data.Issues = []domain.Issue{scheduleIssue("todo", "c1", "unstarted")}
	advanceCycleSchedule(data, "team_a", day("2026-11-18"))
	expectCycle(t, data, "c1", "completed", "2026-10-19", "2026-11-01")
	expectCycle(t, data, "c2", "current", "2026-11-16", "2026-11-29")
	expectCycle(t, data, "c3", "upcoming", "2026-12-14", "2026-12-27")
	if got := issueCycle(t, data, "todo"); got != "c2" {
		t.Fatalf("open issue is in %s, want c2", got)
	}
}

// The delivery scheduler's settings sweep maintains cycles: an ended current cycle completes
// and its open issues move on without anyone loading the workspace.
func TestDeliverySweepMaintainsCycles(t *testing.T) {
	for _, bounded := range []bool{false, true} {
		t.Run(map[bool]string{false: "bounded-off", true: "bounded-on"}[bounded], func(t *testing.T) {
			t.Setenv("FLOW_BOUNDED_METADATA", "off")
			path := filepath.Join(t.TempDir(), "flow.db")
			seed, err := store.OpenSQLiteTestFixture(path)
			if err != nil {
				t.Fatal(err)
			}
			workspace := seed.Bootstrap().Workspace.URLKey
			before, _ := seed.WorkspaceMetadataFields(workspace, "cycles")
			ended := currentCycle(&before, "team_test")
			if ended == nil {
				t.Fatal("fixture has no current cycle")
			}
			expireCurrentCycle(t, seed, workspace, "team_test")
			if bounded {
				if report, err := seed.PrepareBoundedMetadata(t.Context()); err != nil || !report.Ready {
					t.Fatalf("prepare: %v %+v", err, report)
				}
			}
			if err := seed.Close(); err != nil {
				t.Fatal(err)
			}
			if bounded {
				t.Setenv("FLOW_BOUNDED_METADATA", "on")
			}
			repository, err := store.OpenSQLiteTestFixture(path)
			if err != nil {
				t.Fatal(err)
			}
			defer repository.Close()
			if repository.BoundedMetadataEnabled() != bounded {
				t.Fatalf("bounded metadata = %v", repository.BoundedMetadataEnabled())
			}
			api := &server{store: repository, uploadPath: t.TempDir(), authDisabled: true}
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			if bounded {
				// The sweep's cycle step on the scheduler's own context: COLD background work.
				api.maintainCycleSchedule(store.WithColdWork(ctx, "delivery-scheduler"), workspace)
			} else if err := api.processDueDeliveries(ctx, time.Now().UTC()); err != nil {
				t.Fatal(err)
			}
			after, _ := repository.WorkspaceMetadataFields(workspace, "cycles")
			cycle, err := cycleByID(&after, ended.ID)
			if err != nil {
				t.Fatal(err)
			}
			if cycle.Status != "completed" {
				t.Fatalf("ended cycle is %s after the delivery sweep, want completed", cycle.Status)
			}
			// The fixture team has a cooldown: the next cycle waits for its start day.
			if current := currentCycle(&after, "team_test"); current != nil {
				t.Fatalf("a cycle started during the cooldown: %#v", *current)
			}
			if next := earliestUpcomingCycle(&after, "team_test"); next == nil || !next.StartsAt.After(cycle.EndsAt) {
				t.Fatalf("no upcoming cycle after the ended one: %#v", after.Cycles)
			}
		})
	}
}
