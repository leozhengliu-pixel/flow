package main

import (
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func replayStaleIssue(t *testing.T, s *server, ws, team, id string, now time.Time, archive bool) (domain.Issue, error) {
	t.Helper()
	version := int64(1)
	scope := store.IssueMutationScope{IncludeFamily: true, Payload: map[string]string{"automation": "stale"}}
	if archive {
		scope = store.ScheduledIssueArchiveScope(team, now)
	}
	return s.store.UpdateIssueRecord(t.Context(), ws, id, &version, scope, func(d *domain.Bootstrap, row *domain.Issue) error {
		if archive {
			if d.TeamSettings[team].AutoArchiveMonths <= 0 {
				return store.ErrNoMutation
			}
			row.ArchivedAt, row.UpdatedAt = &now, now
			appendActivity(d, id, "issue.archived", d.Viewer, map[string]string{"automation": "autoArchive"})
			return nil
		}
		state := d.TeamSettings[team].StaleStatusID
		changes, err := applyUpdate(d, row, domain.IssueUpdateInput{StateID: &state})
		if err != nil {
			return store.ErrNoMutation
		}
		row.AutoClosed, row.AutoClosedAt, row.UpdatedAt, row.StatusChangedAt, row.CanceledAt = true, &now, now, &now, &now
		changes["automation"] = "autoCloseStale"
		activity := appendActivity(d, id, "issue.updated", d.Viewer, changes)
		appendIssueNotifications(d, *row, activity, nil)
		return nil
	})
}

// Replay the original single-issue scopes for this fixture. The first
// candidate cannot leave triage, the second has a newer version and the
// last two must still close and archive.
func replayStaleSweep(t *testing.T, s *server, ws, team string, ids []string, now time.Time) {
	t.Helper()
	for i, id := range ids {
		row, err := replayStaleIssue(t, s, ws, team, id, now, i == 3)
		if i == 1 {
			if !errors.Is(err, store.ErrIssueVersion) {
				t.Fatalf("version conflict: %v", err)
			}
		} else if err != nil || i == 0 && row.Version != 1 || i > 1 && row.Version != 2 {
			t.Fatalf("issue %s version=%d err=%v", id, row.Version, err)
		}
	}
}

func TestStaleSweepDifferential(t *testing.T) {
	useProductionAggregateLookups(t)
	f := scaleIssueUpdateSetup(t)
	ws := f.data.Workspace.URLKey
	ids := scaleIssueBatchBulk(t, f, 6)[2:]
	now := time.Date(2026, 5, 10, 12, 0, 0, 0, time.UTC)
	member := f.principals[2].user.ID
	f.editBaseline = func(d *domain.Bootstrap) {
		resetSweepSchedule(d, now)
		cancel := domain.WorkflowState{ID: "sweep-canceled", TeamID: f.public, Type: "canceled", Name: "Canceled"}
		d.States = append(d.States, cancel)
		settings := d.TeamSettings[f.public]
		settings.AutoCloseStale, settings.StaleMonths, settings.StaleStatusID, settings.AutoArchiveMonths = true, 2, cancel.ID, 2
		settings.TriageEnabled, settings.TriageRequirePriority = true, true
		d.TeamSettings[f.public] = settings
		for i, id := range ids {
			row, err := issueByID(d, id)
			if err != nil {
				t.Fatal(err)
			}
			row.UpdatedAt = now.AddDate(0, -3, i)
			row.SubscriberIDs = []string{member, f.former.ID}
			if i > 0 {
				row.Priority = 2
			}
			if i == 3 {
				row.State = domain.WorkflowState{ID: "state_done", Name: "Done", Type: "completed"}
				completed := row.UpdatedAt
				row.CompletedAt = &completed
			}
		}
	}
	var want string
	for _, original := range []bool{true, false} {
		var head int64
		got, started := f.run(t, "warm", func(s *server) *httptest.ResponseRecorder {
			// Restoring the fixture adds counter deltas. Start both runs
			// without empty buckets left by an earlier set of issues.
			f.exec(t, `DELETE FROM issue_scope_counts WHERE workspace_key=? AND total=0`, ws)
			head = issueGoldenHead(t, s.store, ws)
			edit := func() {
				priority := 3
				scope := store.IssueMutationScope{Payload: domain.IssueUpdateInput{Priority: &priority}}
				if _, err := s.store.UpdateIssueRecord(t.Context(), ws, ids[1], nil, scope, func(_ *domain.Bootstrap, row *domain.Issue) error {
					row.Priority = priority
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			if original {
				edit()
				replayStaleSweep(t, s, ws, f.public, ids, now)
			} else {
				// The page is drained and closed before its references are read.
				page, edited := false, false
				ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
					if staleSweepSQL(q) == "candidates" {
						page = true
					}
					if page && !edited && strings.HasPrefix(q, "SELECT p.kind,p.record_key,p.size_bytes,") {
						edited = true
						edit()
					}
				})
				if err := s.maintainTeamSettings(ctx, ws, now); err != nil || !edited {
					t.Fatalf("edited=%t sweep=%v", edited, err)
				}
			}
			return nil
		})
		events := f.checkIssueGoldenEvents(t, head, got, "issue.updated", "issue.updated", "issue.updated")
		for i, event := range events {
			if event.Event.AggregateID != ids[i+1] {
				t.Fatalf("event %d on %s", i, event.Event.AggregateID)
			}
		}
		recipients := scaleIssueUpdateNotifications(got)
		if !recipients[member] || recipients[f.former.ID] {
			t.Fatalf("recipients %v", recipients)
		}
		normalized := normalizeStaleSweep(t, f, got, started)
		if original {
			want = normalized
		} else if want != normalized {
			t.Fatal(policyFirstDifference(want, normalized))
		}
	}
}

func normalizeStaleSweep(t *testing.T, f scaleIssueUpdateFixture, got scaleIssueUpdateOutcome, started time.Time) string {
	t.Helper()
	counts := f.rows(t, `SELECT scope_type,scope_id,state_id,state_type,priority,archived,total FROM issue_scope_counts WHERE workspace_key=? ORDER BY scope_type,scope_id,state_id,state_type,priority,archived`, f.data.Workspace.URLKey)
	// The fixture captures issue bodies and versions, field history,
	// activities, notifications, deliveries, events and both publications.
	return scaleIssueUpdateNormalize(t, []any{got, counts}, started)
}

func resetSweepSchedule(d *domain.Bootstrap, now time.Time) {
	for i := range d.Issues {
		d.Issues[i].UpdatedAt = now
	}
	for i := range d.Projects {
		d.Projects[i].UpdatedAt = now
	}
	for team, settings := range d.TeamSettings {
		settings.AutoCloseStale, settings.AutoArchiveMonths = false, -1
		d.TeamSettings[team] = settings
	}
}

type sweepCandidate struct {
	id, team, target, recipient string
}

func TestStaleSweepSettingsDifferential(t *testing.T) {
	useProductionAggregateLookups(t)
	f := scaleIssueUpdateSetup(t)
	ws := f.data.Workspace.URLKey
	ids := scaleIssueBatchBulk(t, f, 5)[2:]
	admin, member := f.principals[1].user.ID, f.principals[2].user.ID
	candidates := []sweepCandidate{
		{ids[0], f.public, "sweep-first", admin},
		{ids[1], f.public, "sweep-next", member},
		{ids[2], f.private, "sweep-other", admin},
	}
	now := time.Date(2026, 5, 10, 12, 0, 0, 0, time.UTC)
	for _, name := range []string{"change-target", "disable-archive"} {
		t.Run(name, func(t *testing.T) {
			archive := name == "disable-archive"
			f.editBaseline = func(d *domain.Bootstrap) {
				resetSweepSchedule(d, now)
				for _, first := range []sweepCandidate{candidates[0], candidates[2]} {
					settings := d.TeamSettings[first.team]
					settings.TriageEnabled = false
					settings.AutoCloseStale, settings.StaleMonths, settings.StaleStatusID = !archive, 2, first.target
					if archive {
						settings.AutoArchiveMonths = 2
					}
					d.TeamSettings[first.team] = settings
				}
				for i, c := range candidates {
					row, err := issueByID(d, c.id)
					if err != nil {
						t.Fatal(err)
					}
					row.Team = *teamByID(d, c.team)
					row.Identifier = row.Team.Key + "-" + strconv.Itoa(row.Number)
					row.UpdatedAt = now.AddDate(0, -3, i)
					row.SubscriberIDs = []string{c.recipient}
					if archive {
						row.State = domain.WorkflowState{ID: "state_done", Name: "Done", Type: "completed"}
						completed := row.UpdatedAt
						row.CompletedAt = &completed
					} else {
						d.States = append(d.States, domain.WorkflowState{ID: c.target, TeamID: c.team, Type: "canceled", Name: c.target})
					}
				}
			}

			change := func() {
				f.seedPublicTeamSettings(t, func(settings *domain.TeamSettings) {
					if archive {
						settings.AutoArchiveMonths = -1
					} else {
						settings.StaleStatusID = candidates[1].target
					}
				})
				if err := f.probe.RefreshInstalledMetadataViewForTesting(t.Context(), f.repository, ws); err != nil {
					t.Fatal(err)
				}
			}
			var want string
			for _, separate := range []bool{true, false} {
				f.afterIssueUpdate = nil
				if !separate {
					// The first issue has committed and published, and the next
					// candidate is already on the same page.
					f.afterIssueUpdate = func(id string) {
						if id == ids[0] {
							change()
						}
					}
				}
				got, started := f.run(t, "warm", func(s *server) *httptest.ResponseRecorder {
					if separate {
						for i, c := range candidates {
							if _, err := replayStaleIssue(t, s, ws, c.team, c.id, now, archive); err != nil {
								t.Fatal(err)
							}
							if i == 0 {
								change()
							}
						}
					} else if err := s.maintainTeamSettings(t.Context(), ws, now); err != nil {
						t.Fatal(err)
					}
					return nil
				})
				if events := got.State.Events; len(events) < 3 || events[0][1] != ids[0] || events[1][1] != f.public {
					t.Fatal("expected the settings change immediately after the first issue commit")
				}
				for i, c := range candidates {
					checkSweepIssue(t, got, c, archive, archive && i == 1)
				}
				normalized := normalizeStaleSweep(t, f, got, started)
				if separate {
					want = normalized
				} else if want != normalized {
					t.Fatal(policyFirstDifference(want, normalized))
				}
			}
		})
	}
}

func checkSweepIssue(t *testing.T, got scaleIssueUpdateOutcome, c sweepCandidate, archive, skipped bool) {
	t.Helper()
	id, target, recipient := c.id, c.target, c.recipient
	row := scaleTeamMoveIssue(t, scaleTeamMoveOutcome{State: got.State.scaleTeamMoveState}, id)
	var activities []domain.ActivityEvent
	var notifications []domain.Notification
	for _, record := range got.State.Content {
		if record[1] != id {
			continue
		}
		switch record[0] {
		case "activity":
			var event domain.ActivityEvent
			if err := json.Unmarshal([]byte(record[3].(string)), &event); err != nil {
				t.Fatal(err)
			}
			activities = append(activities, event)
		case "notification":
			var notification domain.Notification
			if err := json.Unmarshal([]byte(record[3].(string)), &notification); err != nil {
				t.Fatal(err)
			}
			notifications = append(notifications, notification)
		}
	}
	if skipped {
		if row.Version != 1 || row.ArchivedAt != nil || len(activities) != 0 || len(notifications) != 0 {
			t.Fatalf("%s changed after becoming ineligible", id)
		}
		return
	}
	if row.Version != 2 || len(activities) != 1 {
		t.Fatalf("%s version=%d activities=%d", id, row.Version, len(activities))
	}
	event := activities[0]
	if archive {
		if row.ArchivedAt == nil || event.Type != "issue.archived" || len(notifications) != 0 {
			t.Fatalf("%s archive activity=%s notifications=%d", id, event.Type, len(notifications))
		}
		return
	}
	if !row.AutoClosed || row.State.ID != target || event.Type != "issue.updated" || event.Metadata["stateId"] != target {
		t.Fatalf("%s state=%s activity state=%s, want %s", id, row.State.ID, event.Metadata["stateId"], target)
	}
	if len(notifications) != 1 || notifications[0].RecipientID != recipient || notifications[0].ActivityID != event.ID {
		t.Fatalf("%s expected one notification for %s linked to the close", id, recipient)
	}
}
