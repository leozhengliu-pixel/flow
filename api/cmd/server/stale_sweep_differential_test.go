package main

import (
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// Replay the original single-issue scopes for this fixture. The first
// candidate cannot leave triage, the second has a newer version and the
// last two must still close and archive.
func replayStaleSweep(t *testing.T, s *server, ws, team string, ids []string, now time.Time) {
	t.Helper()
	for i, id := range ids {
		version := int64(1)
		scope := store.IssueMutationScope{IncludeFamily: true, Payload: map[string]string{"automation": "stale"}}
		if i == 3 {
			scope = store.ScheduledIssueArchiveScope(team, now)
		}
		row, err := s.store.UpdateIssueRecord(t.Context(), ws, id, &version, scope, func(d *domain.Bootstrap, row *domain.Issue) error {
			if i == 3 {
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
		counts := f.rows(t, `SELECT scope_type,scope_id,state_id,state_type,priority,archived,total FROM issue_scope_counts WHERE workspace_key=? ORDER BY scope_type,scope_id,state_id,state_type,priority,archived`, ws)
		// The fixture captures issue bodies and versions, field history,
		// activities, notifications, deliveries, events and both publications.
		normalized := scaleIssueUpdateNormalize(t, []any{got, counts}, started)
		if original {
			want = normalized
		} else if want != normalized {
			t.Fatal(policyFirstDifference(want, normalized))
		}
	}
}
