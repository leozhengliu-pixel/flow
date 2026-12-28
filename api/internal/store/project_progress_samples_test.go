package store

import (
	"math/rand/v2"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// The reference evaluates every date independently in the supplied issue
// and activity order. Keep its state and estimate replays independent.
func referenceRefreshProjectProgressForm(project *domain.Project, issues []progressIssue, states map[string]domain.WorkflowState, activities map[string][]domain.ActivityEvent, teamSettings map[string]domain.TeamSettings, now time.Time, compact bool) bool {
	start := progressStartDate(project, issues)
	if start.IsZero() {
		return clearProjectProgressHistories(project)
	}
	end := utcDay(now)
	if end.Before(start) {
		end = start
	}
	if compact || project.ProgressHistoryCompact {
		grid := compactProgressDates(start, end)
		return storeCompactProgress(project, grid, func(date time.Time) domain.ProjectProgressHistoryPoint {
			return progressPoint(date, referenceProgressTotalsAt(states, activities, issues, date, teamSettings))
		})
	}
	var series progressSeries
	for _, date := range weeklyProgressDates(start, end) {
		series.append(date, referenceProgressTotalsAt(states, activities, issues, date, teamSettings))
	}
	return series.store(project)
}

func referenceProgressTotalsAt(states map[string]domain.WorkflowState, activities map[string][]domain.ActivityEvent, issues []progressIssue, date time.Time, teamSettings map[string]domain.TeamSettings) progressTotals {
	var totals progressTotals
	for _, issue := range issues {
		if utcDay(issue.created).After(date) {
			continue
		}
		state := referenceHistoricalIssueState(activities[issue.id], issue.state, states, date)
		if !countedProgressState(state.Type) {
			continue
		}
		totals.add(state.Type, referenceHistoricalIssueEstimate(activities[issue.id], issue.estimate, date, unestimatedPoints(teamSettings, issue.teamID)), 1)
	}
	return totals
}

func referenceHistoricalIssueState(events []domain.ActivityEvent, current domain.WorkflowState, states map[string]domain.WorkflowState, date time.Time) domain.WorkflowState {
	state := current
	for index := len(events) - 1; index >= 0; index-- {
		event := events[index]
		if utcDay(event.CreatedAt).After(date) && event.Type == "issue.updated" {
			beforeID := strings.TrimSpace(event.Metadata["stateBeforeId"])
			if beforeID != "" {
				if previous, ok := states[beforeID]; ok {
					state = previous
				} else if beforeType := strings.TrimSpace(event.Metadata["stateBeforeType"]); beforeType != "" {
					state = domain.WorkflowState{ID: beforeID, Name: event.Metadata["stateBefore"], Type: beforeType}
				}
			}
		}
	}
	return state
}

func referenceHistoricalIssueEstimate(events []domain.ActivityEvent, current *float64, date time.Time, unestimated float64) float64 {
	estimate := estimateValue(current, unestimated)
	for index := len(events) - 1; index >= 0; index-- {
		event := events[index]
		if utcDay(event.CreatedAt).After(date) && event.Type == "issue.updated" {
			if value, present := event.Metadata["estimateBefore"]; present && value == "" {
				estimate = unestimated
			} else if before, err := strconv.ParseFloat(strings.TrimSpace(value), 64); err == nil {
				estimate = max(before, 0)
			}
		}
	}
	return estimate
}

func TestProjectProgressSamplesDifferential(t *testing.T) {
	rng := rand.New(rand.NewPCG(171, 92))
	kinds := []string{"unstarted", "started", "completed", "backlog", "canceled", "duplicate", "triage"}
	states := map[string]domain.WorkflowState{}
	for _, kind := range kinds {
		states[kind] = domain.WorkflowState{ID: kind, Type: kind}
	}
	count := false
	teams := map[string]domain.TeamSettings{"zero": {EstimateCountUnestimated: &count}}
	values := []string{"", "0", "-2", "1.3", " 0.01 ", "20000000000000", "bad"}
	now := time.Date(2026, 12, 1, 21, 30, 0, 0, time.UTC)
	for trial := range 96 {
		days := []int{-1, 0, 6, 7, 364, 365, 2400}[trial%7]
		start := utcDay(now).AddDate(0, 0, -days)
		date := start.Format(time.DateOnly)
		var issues []progressIssue
		events := map[string][]domain.ActivityEvent{}
		for i := range rng.IntN(16) + 1 {
			id := strconv.Itoa(i)
			at := start.AddDate(0, 0, rng.IntN(max(days, 1)+7)-3)
			issue := progressIssue{id: id, created: at, state: states[kinds[rng.IntN(len(kinds))]]}
			if i%2 == 0 {
				issue.teamID = "zero"
			}
			if i%3 != 0 {
				estimate := float64(rng.IntN(64)-2) / 10
				issue.estimate = &estimate
			}
			issues = append(issues, issue)
			for j := range rng.IntN(12) + 2 {
				// Include ties, changes on sample dates, and times outside the grid.
				day := at.AddDate(0, 0, 1+rng.IntN(10)*7)
				if j < 2 {
					day = start.AddDate(0, 0, 7)
				}
				timestamp := day.Add(time.Duration(j) * time.Hour)
				if j == 1 && trial%2 == 0 {
					timestamp = day
				}
				kind := kinds[rng.IntN(len(kinds))]
				key := []string{kind, " " + kind + " ", "missing", ""}[rng.IntN(4)]
				event := domain.ActivityEvent{Type: "issue.updated", CreatedAt: timestamp, Metadata: domain.ActivityMetadata{
					"stateBeforeId": key, "stateBeforeType": kind, "estimateBefore": values[rng.IntN(len(values))],
				}}
				if j%5 == 4 {
					event.Type = "issue.created"
				}
				events[id] = append(events[id], event)
			}
			if trial%4 != 0 {
				slices.SortStableFunc(events[id], func(a, b domain.ActivityEvent) int { return a.CreatedAt.Compare(b.CreatedAt) })
			}
		}
		if trial%11 == 0 {
			issues = nil
		}
		for _, compact := range []bool{false, true} {
			want := domain.Project{StartDate: &date, ProgressHistoryCompact: trial%5 == 0}
			if trial%3 == 0 {
				want.StartDate = nil
			}
			got := want
			for pass := range 2 {
				changed := referenceRefreshProjectProgressForm(&want, issues, states, events, teams, now, compact)
				actual := refreshProjectProgressForm(&got, issues, states, events, teams, now, compact)
				if changed != actual || !reflect.DeepEqual(want, got) {
					t.Fatalf("trial=%d compact=%t pass=%d changed=%t want=%t points=%d want=%d", trial, compact, pass, actual, changed, len(got.ProgressHistory), len(want.ProgressHistory))
				}
			}
		}
	}
}
