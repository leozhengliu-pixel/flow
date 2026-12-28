package main

import (
	"strconv"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestStaleSweepPeerSettings(t *testing.T) {
	useProductionAggregateLookups(t)
	f := scaleIssueUpdateSetup(t)
	ws := f.data.Workspace.URLKey
	ids := scaleIssueBatchBulk(t, f, 5)[2:]
	now := time.Date(2026, 5, 10, 12, 0, 0, 0, time.UTC)
	member := f.principals[2].user.ID
	first := domain.WorkflowState{ID: "sweep-first", TeamID: f.public, Type: "canceled", Name: "First"}
	next := domain.WorkflowState{ID: "sweep-next", TeamID: f.public, Type: "canceled", Name: "Next"}
	for _, change := range []string{"disable-close", "change-target", "change-workflow", "disable-family-archive"} {
		t.Run(change, func(t *testing.T) {
			archive := change == "disable-family-archive"
			f.editBaseline = func(d *domain.Bootstrap) {
				resetSweepSchedule(d, now)
				d.States = append(d.States, first, next)
				settings := d.TeamSettings[f.public]
				settings.TeamID = f.public
				settings.AutoCloseStale, settings.StaleMonths, settings.StaleStatusID = !archive, 2, first.ID
				settings.TriageEnabled = false
				if archive {
					settings.AutoArchiveMonths = 2
				}
				d.TeamSettings[f.public] = settings
				for i, id := range ids[:2] {
					row, err := issueByID(d, id)
					if err != nil {
						t.Fatal(err)
					}
					row.UpdatedAt = now.AddDate(0, -3, i)
					row.SubscriberIDs = []string{member}
					if archive {
						row.State = first
						at := row.UpdatedAt
						row.CanceledAt = &at
						if i == 1 {
							// A child takes the ordinary archive path.
							row.ParentID = &ids[2]
						}
					}
				}
			}
			// Open another database pool with its own installed metadata.
			s := f.reset(t, "reopened")
			changed := false
			defer s.store.SetRealtimeSink(nil)
			s.store.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) {
				if event.Type != "issue.updated" || event.AggregateID != ids[0] {
					return
				}
				if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.sweep_settings", f.public, nil, func(d *domain.Bootstrap) error {
					settings := d.TeamSettings[f.public]
					switch change {
					case "disable-close":
						settings.AutoCloseStale = false
					case "change-target":
						settings.StaleStatusID = next.ID
					case "change-workflow":
						state := stateForTeam(d, f.public, first.ID)
						if state == nil {
							t.Fatal("missing workflow state")
						}
						state.Type = "unstarted"
					case "disable-family-archive":
						settings.AutoArchiveMonths = -1
					}
					d.TeamSettings[f.public] = settings
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				changed = true
			})
			if err := s.maintainTeamSettings(t.Context(), ws, now); err != nil || !changed {
				t.Fatalf("peer changed=%t sweep=%v", changed, err)
			}
			got := scaleIssueUpdateOutcome{State: f.state(t)}
			checkSweepIssue(t, got, sweepCandidate{ids[0], f.public, first.ID, member}, archive, false)
			checkSweepIssue(t, got, sweepCandidate{ids[1], f.public, next.ID, member}, archive, change != "change-target")
		})
	}
}

func TestStaleSweepTeamLimit(t *testing.T) {
	useProductionAggregateLookups(t)
	f := scaleIssueUpdateSetup(t)
	ids := scaleIssueBatchBulk(t, f, 303)[2:]
	now := time.Date(2026, 5, 10, 12, 0, 0, 0, time.UTC)
	f.editBaseline = func(d *domain.Bootstrap) {
		resetSweepSchedule(d, now)
		for _, team := range []string{f.public, f.private} {
			cancel := domain.WorkflowState{ID: team + "-sweep-cancel", TeamID: team, Type: "canceled", Name: "Canceled"}
			d.States = append(d.States, cancel)
			settings := d.TeamSettings[team]
			settings.TeamID = team
			settings.AutoCloseStale, settings.StaleMonths, settings.StaleStatusID = true, 2, cancel.ID
			settings.TriageEnabled, settings.TriageRequirePriority = true, true
			d.TeamSettings[team] = settings
		}
		for i, id := range ids {
			row, err := issueByID(d, id)
			if err != nil {
				t.Fatal(err)
			}
			row.UpdatedAt = now.AddDate(0, -3, 0).Add(time.Duration(i) * time.Second)
			row.SubscriberIDs = nil
			// Only the oldest hundred require a triage decision.
			if i >= 100 {
				row.Priority = 2
			}
			if i >= 200 {
				row.Team = *teamByID(d, f.private)
				row.Identifier = row.Team.Key + "-" + strconv.Itoa(row.Number)
			}
		}
	}
	s := f.reset(t, "reopened")
	attempts := 0
	ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
		if staleSweepSQL(q) == "issueBody" {
			attempts++
		}
	})
	if err := s.maintainTeamSettings(ctx, f.data.Workspace.URLKey, now); err != nil {
		t.Fatal(err)
	}
	got := scaleTeamMoveOutcome{State: f.scaleTeamMoveFixture.state(t)}
	for i, id := range ids {
		row := scaleTeamMoveIssue(t, got, id)
		want := i >= 200 && i < 300
		if row.AutoClosed != want || want && row.Version != 2 || !want && row.Version != 1 {
			t.Fatalf("issue %d autoClosed=%t version=%d, want closed=%t", i, row.AutoClosed, row.Version, want)
		}
	}
	if attempts != 200 {
		t.Fatalf("issue body reads=%d, want 100 attempts per team", attempts)
	}
}
