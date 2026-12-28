package store

import (
	"context"
	"errors"
	"math/rand/v2"
	"reflect"
	"strconv"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// Replay the same stream presented by the SQL reader without involving
// database timestamp conversions in the randomized differential.
func rebuildQueuedHistory(
	ctx context.Context, project *domain.Project, issues []progressIssue, states map[string]domain.WorkflowState,
	activities map[string][]domain.ActivityEvent, settings map[string]domain.TeamSettings, start, now time.Time, compact bool,
) (bool, error) {
	h := newQueuedHistory(states, settings, start, now, compact)
	for _, issue := range issues {
		for _, event := range activities[issue.id] {
			if event.Type == "issue.updated" {
				if err := h.transition(ctx, issue.teamID, event.CreatedAt, event.Metadata); err != nil {
					return false, err
				}
			}
		}
		if err := h.add(ctx, issue); err != nil {
			return false, err
		}
	}
	return h.store(ctx, project)
}

func TestProjectProgressOutboxHistoryDifferential(t *testing.T) {
	rng := rand.New(rand.NewPCG(89, 103))
	now := time.Date(2026, 3, 17, 22, 0, 0, 0, time.UTC)
	types := []string{"started", "completed", "unstarted", "canceled", "duplicate", "triage", "backlog"}
	states := map[string]domain.WorkflowState{}
	for _, kind := range types {
		states[kind] = domain.WorkflowState{ID: kind, Type: kind}
	}
	settings := map[string]domain.TeamSettings{"skip": {EstimateCountUnestimated: new(false)}}
	estimates := []string{"0.1", "", "invalid", "-3", " 2.75 ", "1.3"}
	for round := range 36 {
		start := utcDay(now).AddDate(0, 0, -rng.IntN(1100))
		switch round {
		case 0:
			start = utcDay(now).AddDate(-35, 0, 0)
		case 1:
			start = utcDay(now).AddDate(0, 0, 7)
		}
		base := domain.Project{StartDate: new(start.Format(time.DateOnly))}
		var issues []progressIssue
		events := map[string][]domain.ActivityEvent{}
		count := 1 + rng.IntN(12)
		if round == 2 {
			count = 0 // An explicit start still produces a zero history.
		}
		for n := range count {
			id := strconv.Itoa(n)
			created := start.AddDate(0, 0, rng.IntN(45))
			issue := progressIssue{id: id, created: created, state: states[types[rng.IntN(len(types))]]}
			if n%2 == 0 {
				issue.estimate = new(0.1 * float64(n+1))
			} else {
				issue.teamID = "skip"
			}
			issues = append(issues, issue)
			// Same instant, independent state and estimate transitions,
			// fallback state types and an out-of-order imported event.
			for i := range 16 {
				day := rng.IntN(130)
				if i < 2 {
					day = 7
				}
				before := types[rng.IntN(len(types))]
				if i%3 == 0 {
					before = "absent"
				} else if i%3 == 1 {
					before = ""
				}
				metadata := domain.ActivityMetadata{"stateBeforeId": before, "estimateBefore": estimates[rng.IntN(len(estimates))]}
				if i%2 == 0 {
					metadata["stateBeforeType"] = " backlog "
				}
				kind := "issue.updated"
				if i%5 == 3 {
					kind = "ignored"
				}
				events[id] = append(events[id], domain.ActivityEvent{Type: kind, CreatedAt: created.AddDate(0, 0, day), Metadata: metadata})
			}
		}
		if round%2 != 0 && round > 2 {
			base.StartDate = nil
		}
		for _, compact := range []bool{false, true} {
			want, got := base, base
			for pass := range 2 {
				changed := refreshProjectProgressForm(&want, issues, states, events, settings, now, compact)
				actual, err := rebuildQueuedHistory(t.Context(), &got, issues, states, events, settings, progressStartDate(&got, issues), now, compact)
				if err != nil || actual != changed || !reflect.DeepEqual(got, want) {
					t.Fatalf("round=%d compact=%t pass=%d changed=%t want=%t err=%v", round, compact, pass, actual, changed, err)
				}
			}
		}
	}
}

func TestProjectProgressOutboxHistoryCursorBound(t *testing.T) {
	day := time.Date(1990, time.March, 1, 0, 0, 0, 0, time.UTC)
	var events []domain.ActivityEvent
	for n := range 512 {
		events = append(events, domain.ActivityEvent{
			Type: "issue.updated", CreatedAt: day.AddDate(0, 0, (n+1)*21),
			Metadata: domain.ActivityMetadata{"estimateBefore": strconv.Itoa(n)},
		})
	}
	grid := make([]time.Time, 1800)
	for i := range grid {
		grid[i] = day.AddDate(0, 0, 7*i)
	}
	cursor := progressTransitionCursor[float64]{values: make([]float64, len(grid))}
	decoded := 0
	decode := func(data domain.ActivityMetadata) (float64, bool) {
		decoded++
		return progressEstimateBefore(data, 1)
	}
	for _, event := range events {
		if err := cursor.fill(t.Context(), grid, event.CreatedAt, event.Metadata, decode); err != nil {
			t.Fatal(err)
		}
	}
	for i := range grid {
		got := cursor.at(i, 999)
		want := float64(i / 3)
		if i/3 >= len(events) {
			want = 999
		}
		if got != want {
			t.Fatalf("sample %d got=%v want=%v", i, got, want)
		}
	}
	if decoded != len(events) || cursor.next != 3*len(events) {
		t.Fatalf("filled=%d decoded=%d events=%d", cursor.next, decoded, len(events))
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cursor.next = 0
	err := cursor.fill(ctx, grid, grid[len(grid)-1], nil, func(domain.ActivityMetadata) (float64, bool) {
		cancel()
		return 0, true
	})
	if !errors.Is(err, context.Canceled) || cursor.next > 256 {
		t.Fatalf("cancellation: visited=%d err=%v", cursor.next, err)
	}
}

func TestProjectProgressOutboxEmptyHistory(t *testing.T) {
	f, issue := scaleIssuePersistenceFixture(t, []domain.Project{{ID: "p21-project", Name: "Selected"}}, nil)
	workspace := f.data.Workspace.URLKey
	view := scaleIssuePersistenceView(t, f, true, false)
	scaleIssuePersistenceUpdate(t, view, workspace, issue, true)
	runProjectProgressFixture(t, view, workspace)
	project := documentPointStoredProject(t, f, issue.Project.ID)
	if len(project.ProgressHistory) == 0 {
		t.Fatal("expected non-empty history")
	}
	// Reuse the history on a project with no issues or explicit start.
	project.ID, project.StartDate = "progress-empty", nil
	ctx := t.Context()
	tx, err := view.db.BeginTx(ctx, metadataReadOptions(view.dialect))
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	input := &issueHotInputs{store: view}
	defer input.close()
	work := &issueProgressWork{inputs: input, states: map[string]domain.WorkflowState{}}
	ctx = context.WithValue(ctx, issueProgressWorkKey{}, work)
	for pass := range 2 {
		changed, err := work.rebuildQueuedProject(ctx, tx, workspace, &project, time.Now().UTC())
		if err != nil || changed != (pass == 0) || project.ProgressHistoryCompact || len(project.ProgressHistory)+len(project.ScopeHistory)+len(project.IssueCountHistory)+len(project.CompletedScopeHistory)+len(project.InProgressScopeHistory) != 0 {
			t.Fatalf("pass=%d changed=%t err=%v", pass, changed, err)
		}
	}
}
