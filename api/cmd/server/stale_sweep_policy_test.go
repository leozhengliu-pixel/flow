package main

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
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
	for _, change := range []string{"disable-close", "change-target", "change-workflow", "disable-family-archive", "extend-family-archive"} {
		t.Run(change, func(t *testing.T) {
			archive := strings.HasSuffix(change, "-family-archive")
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
					case "extend-family-archive":
						settings.AutoArchiveMonths = 6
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

func TestStaleSweepFamilyOrder(t *testing.T) {
	useProductionAggregateLookups(t)
	f := scaleIssueUpdateSetup(t)
	ws := f.data.Workspace.URLKey
	ids := scaleIssueBatchBulk(t, f, 203)[2:]
	child, parent := ids[0], ids[1]
	now := time.Date(2026, 5, 10, 12, 0, 0, 0, time.UTC)
	var want string
	for _, matches := range []int{200, 201} {
		var fillerTime time.Time
		f.editBaseline = func(d *domain.Bootstrap) {
			resetSweepSchedule(d, now)
			d.States = append(d.States,
				domain.WorkflowState{ID: "parent-cancel", TeamID: f.public, Type: "canceled", Name: "Canceled"},
				domain.WorkflowState{ID: "child-cancel", TeamID: f.private, Type: "canceled", Name: "Canceled"},
				domain.WorkflowState{ID: "child-done", TeamID: f.private, Type: "completed", Name: "Done"})
			for team, target := range map[string]string{f.public: "parent-cancel", f.private: "child-done"} {
				settings := d.TeamSettings[team]
				settings.AutoCloseStale, settings.StaleMonths, settings.StaleStatusID = true, 2, target
				settings.AutoCloseSubIssues, settings.AutoCloseParents = team == f.public, false
				settings.TriageEnabled, settings.TriageRequirePriority = true, true
				d.TeamSettings[team] = settings
			}
			for i, id := range ids {
				row, err := issueByID(d, id)
				if err != nil {
					t.Fatal(err)
				}
				if i < matches {
					row.UpdatedAt = now.AddDate(0, -3, 0).Add(time.Duration(i) * time.Second)
				}
				if id == ids[200] {
					fillerTime = row.UpdatedAt
				}
				if id == child {
					row.Team = *teamByID(d, f.private)
					row.Identifier = row.Team.Key + "-" + strconv.Itoa(row.Number)
					row.ParentID = &parent
					row.SubscriberIDs = []string{f.principals[1].user.ID}
				}
				if id == parent {
					row.SubIssueIDs = []string{child}
				}
				if i < 2 {
					row.Priority = 2
				}
			}
		}
		var head int64
		got, started := f.run(t, "warm", func(s *server) *httptest.ResponseRecorder {
			head = issueGoldenHead(t, s.store, ws)
			if err := s.maintainTeamSettings(t.Context(), ws, now); err != nil {
				t.Fatalf("%d matches: %v", matches, err)
			}
			return nil
		})
		events := f.checkIssueGoldenEvents(t, head, got, "issue.updated", "issue.updated")
		if events[0].Event.AggregateID != child || events[1].Event.AggregateID != parent {
			t.Fatalf("%d matches: expected child then parent", matches)
		}
		checkSweepIssue(t, got, sweepCandidate{child, f.private, "child-done", f.principals[1].user.ID}, false, false)
		checkSweepIssue(t, got, sweepCandidate{parent, f.public, "parent-cancel", f.principals[2].user.ID}, false, false)
		// Only the last filler has a different input timestamp.
		checkSweepIssue(t, got, sweepCandidate{id: ids[200]}, false, true)
		// Seeding also dates the version-one field history from UpdatedAt.
		// Check both timestamps before comparing every other field.
		normalize := func(row []any, field string) {
			t.Helper()
			prefix := `"` + field + `":"`
			left, right, ok := strings.Cut(row[3].(string), prefix+fillerTime.Format(time.RFC3339Nano)+`"`)
			if !ok {
				t.Fatalf("%d matches: unexpected filler %s", matches, field)
			}
			row[3] = left + prefix + now.Format(time.RFC3339Nano) + `"` + right
		}
		for _, row := range got.State.Issues {
			if row[0] == ids[200] {
				normalize(row, "updatedAt")
			}
		}
		histories := 0
		for _, row := range got.State.Content {
			if row[0] == "issue_field_history" && row[1] == ids[200] {
				histories++
				const layout = "2006-01-02T15:04:05.000000000Z"
				if row[2] != fillerTime.Format(layout) {
					t.Fatalf("%d matches: unexpected filler history time %v", matches, row[2])
				}
				row[2] = now.Format(layout)
				normalize(row, "createdAt")
			}
		}
		if histories != 1 {
			t.Fatalf("%d matches: got %d filler histories", matches, histories)
		}
		normalized := normalizeStaleSweep(t, f, got, started)
		if matches == 200 {
			want = normalized
		} else if normalized != want {
			t.Fatal(policyFirstDifference(want, normalized))
		}
	}
}

func TestStaleSweepFillOrder(t *testing.T) {
	useProductionAggregateLookups(t)
	f := scaleIssueUpdateSetup(t)
	ids := scaleIssueBatchBulk(t, f, 306)[2:]
	now := time.Date(2026, 5, 10, 12, 0, 0, 0, time.UTC)
	f.editBaseline = func(d *domain.Bootstrap) {
		resetSweepSchedule(d, now)
		for _, team := range []string{f.public, f.private, f.child} {
			settings := d.TeamSettings[team]
			settings.TeamID, settings.AutoCloseStale, settings.StaleMonths = team, true, 2
			settings.TriageEnabled, settings.TriageRequirePriority = true, true
			d.TeamSettings[team] = settings
		}
		for i, id := range ids {
			row, err := issueByID(d, id)
			if err != nil {
				t.Fatal(err)
			}
			if i < 2 || i >= 300 {
				row.Team = *teamByID(d, []string{f.private, f.child}[i%2])
				row.Identifier = row.Team.Key + "-" + strconv.Itoa(row.Number)
			}
			row.UpdatedAt = now.AddDate(0, -3, 0)
			if i >= 300 {
				row.UpdatedAt = row.UpdatedAt.Add(time.Duration((304-i)/2+1) * time.Second)
			}
		}
	}
	s := f.reset(t, "reopened")
	var attempted []string
	pages := 0
	ctx := store.WithSQLStatementArgsObserverForTesting(t.Context(), func(q string, args []any) {
		switch staleSweepSQL(q) {
		case "candidates":
			pages++
			if len(attempted) > 0 {
				t.Fatal("candidate page read after first attempt")
			}
		case "issueBody":
			attempted = append(attempted, args[1].(string))
		}
	})
	if err := s.maintainTeamSettings(ctx, f.data.Workspace.URLKey, now); err != nil {
		t.Fatal(err)
	}
	want := append(slices.Clone(ids[:102]), ids[303], ids[301], ids[302], ids[300])
	if pages != 3 || !slices.Equal(attempted, want) {
		t.Fatalf("candidate pages=%d, attempts=%v, want shared page and two ordered fills", pages, attempted)
	}
}

func TestStaleSweepDeferredConflict(t *testing.T) {
	useProductionAggregateLookups(t)
	f := scaleIssueUpdateSetup(t)
	ws := f.data.Workspace.URLKey
	ids := scaleIssueBatchBulk(t, f, 5)[2:]
	now := time.Date(2026, 5, 10, 12, 0, 0, 0, time.UTC)
	teams := []string{f.public, f.public, f.private}
	const due = "sweep-due"
	f.editBaseline = func(d *domain.Bootstrap) {
		resetSweepSchedule(d, now)
		for _, team := range []string{f.public, f.private} {
			target := domain.WorkflowState{ID: team + "-cancel", TeamID: team, Type: "canceled", Name: "Canceled"}
			d.States = append(d.States, target)
			settings := d.TeamSettings[team]
			settings.AutoCloseStale, settings.StaleMonths, settings.StaleStatusID = true, 2, target.ID
			settings.TriageEnabled, settings.AutoArchiveMonths = false, 2
			d.TeamSettings[team] = settings
		}
		for i, id := range ids {
			row, err := issueByID(d, id)
			if err != nil {
				t.Fatal(err)
			}
			row.Team = *teamByID(d, teams[i])
			row.Identifier = row.Team.Key + "-" + strconv.Itoa(row.Number)
			row.UpdatedAt = now.AddDate(0, -3, i)
			row.SubscriberIDs = []string{f.principals[1].user.ID}
		}
		d.Projects = append(d.Projects, domain.Project{ID: due, Name: "Finished", TeamIDs: []string{f.public},
			Status: domain.ProjectStatus{Type: "completed"}, UpdatedAt: now.AddDate(0, -3, 0)})
	}
	s := f.reset(t, "reopened")
	head := issueGoldenHead(t, s.store, ws)
	var probes, changes int
	first := false
	ctx := store.WithSQLStatementArgsObserverForTesting(t.Context(), func(q string, args []any) {
		// SQLite pins the snapshot at the first family lookup of each pair.
		// On the server databases change the project between the two stamp reads.
		if f.reader.config.Driver == "sqlite" {
			if staleSweepSQL(q) != "family" || args[1] != ids[0] {
				return
			}
			probes++
			if probes%2 == 0 {
				return
			}
		} else {
			if staleSweepSQL(q) == "issueBody" {
				first = args[1] == ids[0]
			}
			if !first || !strings.HasPrefix(q, "SELECT record_key,data FROM workspace_metadata_records WHERE workspace_key=? AND field='states'") {
				return
			}
			first = false
		}
		changes++
		peer := store.WithMetadataFields(workspaceFixtureContext(t.Context()), "projects")
		if err := f.repository.MutateWorkspace(peer, ws, "project.updated", "triage-p-public", nil, func(d *domain.Bootstrap) error {
			project, err := fullProjectByID(d, "triage-p-public")
			if err != nil {
				return err
			}
			project.Name = "Public " + strconv.Itoa(changes)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})
	output := &lockedBuffer{}
	defer log.SetOutput(log.Writer())
	log.SetOutput(output)
	if err := s.maintainTeamSettings(ctx, ws, now); err != nil {
		t.Fatal(err)
	}
	if changes != 5 || strings.Count(output.String(), "workspace="+ws+" deferred=1") != 1 {
		t.Fatalf("peer changes=%d, expected five attempts and one deferred issue", changes)
	}
	got := scaleIssueUpdateOutcome{State: f.state(t)}
	for i, id := range ids {
		checkSweepIssue(t, got, sweepCandidate{id, teams[i], teams[i] + "-cancel", f.principals[1].user.ID}, false, i == 0)
	}
	events, err := f.repository.WorkspaceChanges(t.Context(), f.data.Workspace.ID, head, 100)
	if err != nil || events.HasMore || events.ResyncRequired || len(events.Records) != changes+3 {
		t.Fatalf("events=%d err=%v", len(events.Records), err)
	}
	for i, r := range events.Records {
		kind, id := "project.updated", "triage-p-public"
		switch i {
		case changes, changes + 1:
			kind, id = "issue.updated", ids[i-changes+1]
		case changes + 2:
			kind, id = "settings.project_archive", "workspace"
		}
		if r.Event.Type != kind || r.Event.AggregateID != id {
			t.Fatalf("event %d = %s on %s", i, r.Event.Type, r.Event.AggregateID)
		}
	}
	for _, row := range got.State.Projects {
		if row[0] == due {
			var project domain.Project
			if err := json.Unmarshal([]byte(row[2].(string)), &project); err != nil || project.ArchivedAt == nil || !project.ArchivedAt.Equal(now) {
				t.Fatalf("archive time=%v err=%v", project.ArchivedAt, err)
			}
			return
		}
	}
	t.Fatal("missing project")
}

func TestStaleSweepFatalErrors(t *testing.T) {
	useProductionAggregateLookups(t)
	for _, name := range []string{"cancel", "coverage", "commit"} {
		t.Run(name, func(t *testing.T) {
			f := seedStaleSweep(t, 2, 1, 1, false, "")
			ws := f.data.Workspace.URLKey
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			want := context.Canceled
			switch name {
			case "coverage":
				if n, err := f.repository.ScheduleRecordJournalResync(ctx, ws); err != nil || n != 1 {
					t.Fatalf("resync count=%d err=%v", n, err)
				}
				want = store.ErrRecordJournalCoverage
			case "commit":
				defer f.repository.SetObservedCommitAnswerForTesting(func() error { return store.ErrConcurrentWrite })()
				want = store.ErrCommitOutcomeUnknown
			}
			var attempted []string
			ctx = store.WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
				if staleSweepSQL(q) == "issueBody" {
					attempted = append(attempted, args[1].(string))
					if name == "cancel" {
						cancel()
					}
				}
			})
			err := f.service.maintainTeamSettings(ctx, ws, f.now)
			if !errors.Is(err, want) || !slices.Equal(attempted, []string{"sweep-00000"}) {
				t.Fatalf("attempted=%v err=%v, want first issue only and %v", attempted, err, want)
			}
		})
	}
}
