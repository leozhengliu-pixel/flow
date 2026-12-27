package store

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"time"

	"flow/api/internal/domain"
)

// The worker already has to read all issue headers. Derive the grid from
// that same list, without a separate admission and MIN query for its start.
func (w *issueProgressWork) rebuildQueuedProject(ctx context.Context, tx *sqlTx, workspace string, project *domain.Project, now time.Time) (bool, error) {
	issues, err := projectProgressIssues(ctx, tx, workspace, project.ID, w.states)
	if err != nil {
		return false, err
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	start := progressStartDate(project, issues)
	if start.IsZero() {
		return clearProjectProgressHistories(project), nil
	}
	compact := progressCompactionEnabled(tx) || project.ProgressHistoryCompact
	if err := w.admitGrid(ctx, start, now, compact); err != nil {
		return false, err
	}
	h := newQueuedHistory(w.states, w.inputs.data.TeamSettings, start, now, compact)
	for start := 0; start < len(issues); start += 256 {
		if err := w.addQueuedActivityBatch(ctx, tx, workspace, issues[start:min(start+256, len(issues))], h); err != nil {
			return false, err
		}
	}
	return h.store(ctx, project)
}

// A forward scan sees the winner of the old reverse replay first. Each
// transition fills only the still-empty prefix of sample dates preceding
// its date. State and estimate advance independently, so even an imported
// timestamp out of order cannot overwrite a previous winner.
type progressTransitionCursor[T any] struct {
	next   int
	values []T
}

func (c *progressTransitionCursor[T]) fill(ctx context.Context, grid []time.Time, day time.Time, metadata domain.ActivityMetadata, decode func(domain.ActivityMetadata) (T, bool)) error {
	if c.next == len(grid) || !grid[c.next].Before(day) {
		return nil
	}
	value, ok := decode(metadata)
	if !ok {
		return ctx.Err()
	}
	for c.next < len(grid) && grid[c.next].Before(day) {
		if c.next%256 == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		c.values[c.next] = value
		c.next++
	}
	return nil
}

func (c *progressTransitionCursor[T]) at(i int, current T) T {
	if i < c.next {
		return c.values[i]
	}
	return current
}

// Keep only the state categories progressTotals uses. In particular an
// arbitrary imported fallback type must not keep an activity string live.
func queuedStateType(kind string) string {
	switch kind {
	case "started":
		return "started"
	case "completed":
		return "completed"
	case "backlog":
		return "backlog"
	case "unstarted":
		return "unstarted"
	case "canceled", "duplicate", "triage":
		return "canceled"
	default:
		return ""
	}
}

func progressEstimateBefore(metadata domain.ActivityMetadata, unestimated float64) (float64, bool) {
	raw, present := metadata["estimateBefore"]
	if present && raw == "" {
		raw = metadata["estimateBeforePoints"]
		if raw == "" {
			return unestimated, true
		}
	}
	before, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	return max(before, 0), err == nil
}

type queuedHistory struct {
	states           map[string]domain.WorkflowState
	settings         map[string]domain.TeamSettings
	compact, indexed bool
	grid             []time.Time
	totals           []progressTotals
	state            progressTransitionCursor[string]
	estimate         progressTransitionCursor[float64]
}

func newQueuedHistory(states map[string]domain.WorkflowState, settings map[string]domain.TeamSettings, start, now time.Time, compact bool) *queuedHistory {
	end := utcDay(now)
	if start.After(end) {
		end = start
	}
	h := &queuedHistory{states: states, settings: settings, compact: compact}
	if compact {
		h.grid = compactProgressDates(start, end)
	} else {
		h.grid = weeklyProgressDates(start, end)
	}
	// The admitted grid includes working copies of the five series. One
	// accumulator and two reusable cursors fit inside that allowance.
	h.totals = make([]progressTotals, len(h.grid))
	h.state.values = make([]string, len(h.grid))
	h.estimate.values = make([]float64, len(h.grid))
	return h
}

func (h *queuedHistory) stateBefore(metadata domain.ActivityMetadata) (string, bool) {
	id := strings.TrimSpace(metadata["stateBeforeId"])
	if id == "" {
		return "", false
	}
	if previous, ok := h.states[id]; ok {
		return previous.Type, true
	}
	kind := strings.TrimSpace(metadata["stateBeforeType"])
	return queuedStateType(kind), kind != ""
}

func (h *queuedHistory) transition(ctx context.Context, created time.Time, metadata domain.ActivityMetadata, team string) error {
	day := utcDay(created)
	if err := h.state.fill(ctx, h.grid, day, metadata, h.stateBefore); err != nil {
		return err
	}
	return h.estimate.fill(ctx, h.grid, day, metadata, func(m domain.ActivityMetadata) (float64, bool) {
		return progressEstimateBefore(m, unestimatedPoints(h.settings, team))
	})
}

func (h *queuedHistory) add(ctx context.Context, issue progressIssue) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	first, _ := slices.BinarySearchFunc(h.grid, utcDay(issue.created), time.Time.Compare)
	current := estimateValue(issue.estimate, unestimatedPoints(h.settings, issue.teamID))
	for i := first; i < len(h.grid); i++ {
		if i%256 == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		h.totals[i].add(h.state.at(i, issue.state.Type), h.estimate.at(i, current), 1)
	}
	h.state.next, h.estimate.next = 0, 0
	return nil
}

func (h *queuedHistory) store(ctx context.Context, project *domain.Project) (bool, error) {
	grid, totals, compact := h.grid, h.totals, h.compact
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if compact {
		i := 0
		return storeCompactProgress(project, grid, func(date time.Time) domain.ProjectProgressHistoryPoint {
			v := progressPoint(date, totals[i])
			i++
			return v
		}), nil
	}
	var series progressSeries
	for i, date := range grid {
		if i%256 == 0 {
			if err := ctx.Err(); err != nil {
				return false, err
			}
		}
		series.append(date, totals[i])
	}
	return series.store(project), nil
}
