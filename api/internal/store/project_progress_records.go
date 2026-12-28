package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"flow/api/internal/domain"
)

// Project progress histories are derived from the project's issues and their
// state/estimate transition activities. Issue records live outside the
// workspace snapshot, so the record-backed write paths keep the histories of
// just the projects they touch current:
//
//   - When the stored weekly grid already ends today, an issue write adjusts
//     today's point by the before/after contribution of the changed issues.
//   - When only today's point is missing (first write of the day), today's
//     point is recomputed from the project's current issues.
//   - Otherwise (no history yet, a new weekly point, a new start date or a
//     change to the issues counted in past points) the project's history is
//     rebuilt from its issues and their transition activities.
//
// Every step reads only the affected project's records.

// progressReader is satisfied by both *sql.DB wrappers and transactions.
type progressReader interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// projectProgressIssues reads the fields progress needs (creation day,
// workflow state, team and estimate) from the indexed issue columns and the
// sparse estimate attribute, without decoding issue documents.
func projectProgressIssues(ctx context.Context, reader progressReader, workspace, projectID string, states map[string]domain.WorkflowState) ([]progressIssue, error) {
	if work := issueProgressWorkFrom(ctx); work != nil {
		if err := work.admitIssues(ctx, reader, workspace, projectID); err != nil {
			return nil, err
		}
	}
	rows, err := reader.QueryContext(ctx, `SELECT i.id,i.created_at,i.state_id,i.state_type,i.team_id,COALESCE(a.value,'') FROM issue_records i LEFT JOIN issue_attribute_records a ON a.workspace_key=i.workspace_key AND a.issue_id=i.id AND a.field='estimate' WHERE i.workspace_key=? AND i.project_id=?`, workspace, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	issues := []progressIssue{}
	for rows.Next() {
		var id, created, stateID, stateType, teamID, estimateText string
		if err := rows.Scan(&id, &created, &stateID, &stateType, &teamID, &estimateText); err != nil {
			return nil, err
		}
		createdAt, err := time.Parse(issueRecordTimestamp, created)
		if err != nil {
			createdAt, _ = time.Parse(time.RFC3339Nano, created)
		}
		// Rows are selected by the indexed project_id column, which is
		// authoritative for membership.
		issue := progressIssue{id: id, created: createdAt, state: domain.WorkflowState{ID: stateID, Type: stateType}, teamID: teamID}
		if state, ok := states[stateID]; ok {
			issue.state = state
		}
		if estimateText != "" {
			if estimate, err := strconv.ParseFloat(estimateText, 64); err == nil {
				issue.estimate = &estimate
			}
		}
		issues = append(issues, issue)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	if work := issueProgressWorkFrom(ctx); work != nil {
		if err := work.currentStates(ctx, issues); err != nil {
			return nil, err
		}
	}
	return issues, nil
}

// Both record timestamps are stored in UTC. A progress point can include an
// issue starting on its creation day, and replay only rewinds later days.
const progressActivityRows = `FROM workspace_content_records a
	JOIN issue_records i ON i.workspace_key=a.workspace_key AND i.id=a.resource_id
	WHERE a.workspace_key=? AND a.kind='activity' AND SUBSTR(a.created_at,1,10)>SUBSTR(i.created_at,1,10) AND `

// progressActivities loads the state and estimate transitions that can affect
// historical progress points for the given issues.
func progressActivities(ctx context.Context, reader progressReader, workspace string, ids []string) (map[string][]domain.ActivityEvent, error) {
	return readProgressActivities(ctx, reader, workspace, ids, false)
}

func readProgressActivities(ctx context.Context, reader progressReader, workspace string, ids []string, firstScoped bool) (map[string][]domain.ActivityEvent, error) {
	result := map[string][]domain.ActivityEvent{}
	const batchSize = 500
	size, dialect := batchSize, ""
	if tx, ok := reader.(*sqlTx); ok && firstScoped && len(ids) > batchSize && issueProgressWorkFrom(ctx) == nil {
		// Keep the IDs from the issue read. Project membership can change
		// between statements under read committed isolation.
		size, dialect = len(ids), tx.dialect
		// Legacy SQLite keys that cannot round-trip through a JSON list
		// still need individual bindings.
		if dialect == "sqlite" && slices.ContainsFunc(ids, func(id string) bool {
			return !utf8.ValidString(id) || strings.IndexByte(id, 0) >= 0
		}) {
			size = batchSize
		}
	}
	for part := range slices.Chunk(ids, size) {
		var clause string
		var args []any
		if len(part) <= batchSize {
			clause, args = bindList("a.resource_id", part)
		} else {
			list, values, err := textListSelection(dialect, part)
			if err != nil {
				return nil, err
			}
			clause, args = "a.resource_id IN ("+list+")", values
		}
		if work := issueProgressWorkFrom(ctx); work != nil {
			if err := work.admitActivities(ctx, reader, workspace, clause, args); err != nil {
				return nil, err
			}
		}
		rows, err := reader.QueryContext(ctx, `SELECT a.resource_id,a.data `+progressActivityRows+clause+` ORDER BY a.created_at,a.id`, append([]any{workspace}, args...)...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var resource string
			var raw []byte
			if err := rows.Scan(&resource, &raw); err != nil {
				rows.Close()
				return nil, err
			}
			// Label deltas are stored as arrays (domain.ActivityMetadata).
			var activity struct {
				Type      string                  `json:"type"`
				CreatedAt time.Time               `json:"createdAt"`
				Metadata  domain.ActivityMetadata `json:"metadata"`
			}
			if err := json.Unmarshal(raw, &activity); err != nil {
				rows.Close()
				return nil, err
			}
			_, estimate := activity.Metadata["estimateBefore"]
			if activity.Type != "issue.updated" || activity.Metadata["stateBeforeId"] == "" && !estimate {
				continue
			}
			metadata := map[string]string{}
			for _, key := range []string{"stateBeforeId", "stateBeforeType", "stateBefore", "estimateBefore"} {
				if value, ok := activity.Metadata[key]; ok {
					metadata[key] = value
				}
			}
			result[resource] = append(result[resource], domain.ActivityEvent{Type: activity.Type, CreatedAt: activity.CreatedAt, Metadata: metadata})
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}
	if work := issueProgressWorkFrom(ctx); work != nil {
		if err := work.historicalStates(ctx, result); err != nil {
			return nil, err
		}
	}
	return result, nil
}

// projectProgressStart mirrors progressStartDate: the project's start date, or
// the day its earliest issue was created.
func projectProgressStart(ctx context.Context, reader progressReader, workspace string, project domain.Project) (time.Time, error) {
	if project.StartDate != nil {
		if date, err := time.Parse("2006-01-02", *project.StartDate); err == nil {
			return date.UTC(), nil
		}
	}
	if work := issueProgressWorkFrom(ctx); work != nil {
		if err := work.admitRows(ctx, reader, `FROM (SELECT MIN(created_at) AS first_created FROM issue_records WHERE workspace_key=? AND project_id=?) p21_progress_start`,
			[]any{workspace, project.ID}, "first_created"); err != nil {
			return time.Time{}, err
		}
	}
	var earliest sql.NullString
	if err := reader.QueryRowContext(ctx, `SELECT MIN(created_at) FROM issue_records WHERE workspace_key=? AND project_id=?`, workspace, project.ID).Scan(&earliest); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, err
	}
	if !earliest.Valid || earliest.String == "" {
		return time.Time{}, nil
	}
	created, err := time.Parse(issueRecordTimestamp, earliest.String)
	if err != nil {
		created, err = time.Parse(time.RFC3339Nano, earliest.String)
		if err != nil {
			return time.Time{}, nil
		}
	}
	return utcDay(created), nil
}

func progressStates(data domain.Bootstrap) map[string]domain.WorkflowState {
	states := make(map[string]domain.WorkflowState, len(data.States))
	for _, state := range data.States {
		states[state.ID] = state
	}
	return states
}

// progressGrid is the weekly date grid refreshProjectProgressHistories uses.
func progressGrid(start, now time.Time) []time.Time {
	end := utcDay(now)
	if end.Before(start) {
		end = start
	}
	return weeklyProgressDates(start, end)
}

func progressSeriesMatch(project domain.Project, grid []time.Time, prefixOnly bool) bool {
	for _, series := range [][]domain.ProjectProgressHistoryPoint{project.IssueCountHistory, project.ScopeHistory, project.CompletedScopeHistory, project.InProgressScopeHistory, project.ProgressHistory} {
		if len(series) != len(grid) {
			return false
		}
		for index, point := range series {
			if prefixOnly && index == len(grid)-1 {
				continue
			}
			if !point.Date.Equal(grid[index]) {
				return false
			}
		}
	}
	return len(grid) > 0
}

func totalsFromProgressPoint(point domain.ProjectProgressHistoryPoint) progressTotals {
	return progressTotals{scope: point.ScopeCount, started: point.StartedIssueCount, completed: point.CompletedIssueCount, backlog: int(point.BacklogEstimate), unstarted: int(point.UnstartedEstimate), scopeEstimate: point.ScopeEstimate, startedEstimate: point.StartedEstimate, completedEstimate: point.CompletedEstimate}
}

// replaceLastProgressPoint keeps the stored weekly points and rewrites the
// final (today's) point from totals.
func replaceLastProgressPoint(ctx context.Context, project *domain.Project, grid []time.Time, totals progressTotals) bool {
	keep := len(grid) - 1
	series := progressSeries{
		issueCount: slices.Clone(project.IssueCountHistory[:keep]),
		scope:      slices.Clone(project.ScopeHistory[:keep]),
		completed:  slices.Clone(project.CompletedScopeHistory[:keep]),
		started:    slices.Clone(project.InProgressScopeHistory[:keep]),
		progress:   slices.Clone(project.ProgressHistory[:keep]),
	}
	series.append(grid[keep], roundedProgressTotals(totals))
	if work := issueProgressWorkFrom(ctx); work != nil && work.weeklyPrefix != nil {
		work.weeklyPrefix[project.ID] = true
	}
	return series.store(project)
}

func roundedProgressTotals(totals progressTotals) progressTotals {
	// Adding and subtracting estimates can leave floating point residue.
	for _, estimate := range []*float64{&totals.scopeEstimate, &totals.startedEstimate, &totals.completedEstimate} {
		*estimate = math.Round(*estimate*1e9) / 1e9
	}
	return totals
}

func progressCompactionEnabled(reader progressReader) bool {
	switch db := reader.(type) {
	case *sqlDatabase:
		return db.projectProgressCompaction
	case *sqlTx:
		return db.database != nil && db.database.projectProgressCompaction
	}
	return false
}

// rebuildProjectProgress recomputes one project's history from its records.
func rebuildProjectProgress(ctx context.Context, reader progressReader, workspace string, data *domain.Bootstrap, project *domain.Project, states map[string]domain.WorkflowState, now time.Time) (bool, error) {
	issues, err := projectProgressIssues(ctx, reader, workspace, project.ID, states)
	if err != nil {
		return false, err
	}
	ids := make([]string, 0, len(issues))
	for _, issue := range issues {
		ids = append(ids, issue.id)
	}
	_, scoped := mutationScopeFromContext(ctx)
	activities, err := readProgressActivities(ctx, reader, workspace, ids, scoped && len(project.ProgressHistory) == 0)
	if err != nil {
		return false, err
	}
	return refreshProjectProgressForm(project, issues, states, activities, data.TeamSettings, now, progressCompactionEnabled(reader)), nil
}

type progressContribution struct {
	id          string
	day         time.Time
	state       string
	estimate    float64
	unestimated float64
}

func issueProgressContribution(issue domain.Issue, teamSettings map[string]domain.TeamSettings) progressContribution {
	unset := unestimatedPoints(teamSettings, issue.Team.ID)
	return progressContribution{id: issue.ID, day: utcDay(issue.CreatedAt), state: issue.State.Type, estimate: issueEstimate(issue, unset), unestimated: unset}
}

func issueProgressCandidates(before, after []domain.Issue) map[string]*issueProgressChange {
	changes := map[string]*issueProgressChange{}
	entry := func(id string) *issueProgressChange {
		if changes[id] == nil {
			changes[id] = &issueProgressChange{}
		}
		return changes[id]
	}
	for _, issue := range before {
		if issue.Project != nil && issue.Project.ID != "" {
			entry(issue.Project.ID).before = append(entry(issue.Project.ID).before, issue)
		}
	}
	for _, issue := range after {
		if issue.Project != nil && issue.Project.ID != "" {
			entry(issue.Project.ID).after = append(entry(issue.Project.ID).after, issue)
		}
	}
	return changes
}

type issueProgressChange struct{ before, after []domain.Issue }

func (change *issueProgressChange) contributionsEqual(settings map[string]domain.TeamSettings) bool {
	if len(change.before) != len(change.after) {
		return false
	}
	contributions := func(issues []domain.Issue) []progressContribution {
		result := make([]progressContribution, 0, len(issues))
		for _, issue := range issues {
			result = append(result, issueProgressContribution(issue, settings))
		}
		sort.Slice(result, func(i, j int) bool { return result[i].id < result[j].id })
		return result
	}
	return slices.Equal(contributions(change.before), contributions(change.after))
}

// A team move also changes past samples if an unset estimate has a different weight.
func progressMembershipChangedBefore(before, after []domain.Issue, today time.Time, settings map[string]domain.TeamSettings) bool {
	type membership struct {
		day  time.Time
		team string
	}
	previous := make(map[string]membership, len(before))
	for _, issue := range before {
		if day := utcDay(issue.CreatedAt); day.Before(today) {
			previous[issue.ID] = membership{day, issue.Team.ID}
		}
	}
	for _, issue := range after {
		if day := utcDay(issue.CreatedAt); day.Before(today) {
			old := previous[issue.ID]
			if !day.Equal(old.day) || old.team != issue.Team.ID && unestimatedPoints(settings, old.team) != unestimatedPoints(settings, issue.Team.ID) {
				return true
			}
			delete(previous, issue.ID)
		}
	}
	return len(previous) != 0
}

// issueProgressChanges groups the issues of a write by the projects whose
// progress it changes: those an issue entered, left or changed its creation
// day, state or estimate in, and those without a history yet.
func issueProgressChanges(data domain.Bootstrap, before, after []domain.Issue) map[string]*issueProgressChange {
	changes := issueProgressCandidates(before, after)
	for projectID, change := range changes {
		index := slices.IndexFunc(data.Projects, func(project domain.Project) bool { return project.ID == projectID })
		if index < 0 || len(data.Projects[index].ProgressHistory) > 0 && change.contributionsEqual(data.TeamSettings) {
			delete(changes, projectID)
		}
	}
	return changes
}

// issueProgressProjects lists the projects whose progress an issue write
// changes (see issueProgressChanges), in id order.
func issueProgressProjects(data domain.Bootstrap, before, after []domain.Issue) []string {
	return sortedKeys(issueProgressChanges(data, before, after))
}

// rebaseIssueMetadata prepares the metadata part of a record transaction:
// it locks the rows of the records the write's callback changed and of the
// projects whose progress the write changes (issueProgressProjects), and
// rebases before and after onto them (rebaseMetadata). Progress is then
// computed from the histories as stored, so another server's issue write in
// the same project is not undone.
func (s *SQLiteStore) rebaseIssueMetadata(ctx context.Context, tx *sqlTx, workspace string, before, after *domain.Bootstrap, loaded, issues []domain.Issue) error {
	var extra map[string][]string
	if projects := issueProgressProjects(*after, loaded, issues); len(projects) > 0 {
		extra = map[string][]string{"projects": projects}
	}
	_, _, err := s.rebaseMetadata(ctx, tx, workspace, before, after, nil, extra)
	return err
}

// refreshIssueProjectProgress updates the histories of the projects whose
// issues changed between before and after. It reads the database through
// reader (the write transaction, so it sees the new issue rows).
func refreshIssueProjectProgress(ctx context.Context, reader progressReader, workspace string, data *domain.Bootstrap, before, after []domain.Issue, now time.Time) (bool, error) {
	changes := issueProgressChanges(*data, before, after)
	if len(changes) == 0 {
		return false, nil
	}
	states := progressStates(*data)
	if work := issueProgressWorkFrom(ctx); work != nil {
		work.states = states
	}
	changed := false
	for _, projectID := range sortedKeys(changes) {
		index := slices.IndexFunc(data.Projects, func(project domain.Project) bool { return project.ID == projectID })
		if index < 0 {
			continue
		}
		change := changes[projectID]
		updated, err := updateProjectProgress(ctx, reader, workspace, data, &data.Projects[index], change.before, change.after, states, now)
		if err != nil {
			return changed, err
		}
		changed = updated || changed
	}
	return changed, nil
}

func updateProjectProgress(ctx context.Context, reader progressReader, workspace string, data *domain.Bootstrap, project *domain.Project, before, after []domain.Issue, states map[string]domain.WorkflowState, now time.Time) (bool, error) {
	start, err := projectProgressStart(ctx, reader, workspace, *project)
	if err != nil {
		return false, err
	}
	if start.IsZero() {
		return clearProjectProgressHistories(project), nil
	}
	if work := issueProgressWorkFrom(ctx); work != nil {
		if err := work.admitGrid(ctx, start, now, progressCompactionEnabled(reader) || project.ProgressHistoryCompact); err != nil {
			return false, err
		}
	}
	today := utcDay(now)
	if len(project.ProgressHistory) > 0 && project.ProgressHistory[0].Date.Before(today) && progressMembershipChangedBefore(before, after, today, data.TeamSettings) {
		return rebuildProjectProgress(ctx, reader, workspace, data, project, states, now)
	}
	if project.ProgressHistoryCompact || progressCompactionEnabled(reader) {
		return updateCompactProjectProgress(ctx, reader, workspace, data, project, before, after, states, start, now)
	}
	grid := progressGrid(start, now)
	last := grid[len(grid)-1]
	if progressSeriesMatch(*project, grid, false) {
		totals := totalsFromProgressPoint(project.ProgressHistory[len(grid)-1])
		for _, issue := range before {
			if !utcDay(issue.CreatedAt).After(last) {
				totals.add(issue.State.Type, issueEstimate(issue, unestimatedPoints(data.TeamSettings, issue.Team.ID)), -1)
			}
		}
		for _, issue := range after {
			if !utcDay(issue.CreatedAt).After(last) {
				totals.add(issue.State.Type, issueEstimate(issue, unestimatedPoints(data.TeamSettings, issue.Team.ID)), 1)
			}
		}
		return replaceLastProgressPoint(ctx, project, grid, totals), nil
	}
	if progressSeriesMatch(*project, grid, true) {
		issues, err := projectProgressIssues(ctx, reader, workspace, project.ID, states)
		if err != nil {
			return false, err
		}
		// No transition activity is dated after today, so the final point is
		// the current state of the project's issues.
		return replaceLastProgressPoint(ctx, project, grid, progressTotalsAt(states, nil, issues, last, data.TeamSettings)), nil
	}
	return rebuildProjectProgress(ctx, reader, workspace, data, project, states, now)
}

func updateCompactProjectProgress(ctx context.Context, reader progressReader, workspace string, data *domain.Bootstrap, project *domain.Project, before, after []domain.Issue, states map[string]domain.WorkflowState, start, now time.Time) (bool, error) {
	end := utcDay(now)
	if start.After(end) {
		end = start
	}
	points := project.ProgressHistory
	if len(points) == 0 || !points[0].Date.Equal(start) || points[len(points)-1].Date.After(end) {
		return rebuildProjectProgress(ctx, reader, workspace, data, project, states, now)
	}
	last := points[len(points)-1]
	grid := compactProgressDates(start, end)
	oldGrid := grid
	if project.ProgressHistoryCompact && !last.Date.Equal(end) {
		oldGrid = compactProgressDates(start, last.Date)
	}
	for _, date := range grid[:len(grid)-1] {
		if date.After(last.Date) || project.ProgressHistoryCompact && !slices.ContainsFunc(oldGrid, date.Equal) {
			return rebuildProjectProgress(ctx, reader, workspace, data, project, states, now)
		}
	}
	var totals progressTotals
	if last.Date.Equal(end) {
		totals = totalsFromProgressPoint(last)
		for _, issue := range before {
			if !utcDay(issue.CreatedAt).After(end) {
				totals.add(issue.State.Type, issueEstimate(issue, unestimatedPoints(data.TeamSettings, issue.Team.ID)), -1)
			}
		}
		for _, issue := range after {
			if !utcDay(issue.CreatedAt).After(end) {
				totals.add(issue.State.Type, issueEstimate(issue, unestimatedPoints(data.TeamSettings, issue.Team.ID)), 1)
			}
		}
	} else {
		issues, err := projectProgressIssues(ctx, reader, workspace, project.ID, states)
		if err != nil {
			return false, err
		}
		totals = progressTotalsAt(states, nil, issues, end, data.TeamSettings)
	}
	return storeCompactProgress(project, grid, func(date time.Time) domain.ProjectProgressHistoryPoint {
		if date.Equal(end) {
			return progressPoint(end, roundedProgressTotals(totals))
		}
		return progressSampleAt(points, date)
	}), nil
}

// persistIssueMetadata writes the metadata a bounded issue write changes:
// the progress of the projects whose scope or completion it changed and,
// when documents is set (the issue moved team), the inherited scopes of the
// documents attached to it. It rebases onto the stored records first (see
// rebaseIssueMetadata). The caller holds s.writeMu and installs the returned
// snapshot after the transaction commits; it is nil when nothing changed.
func (s *SQLiteStore) persistIssueMetadata(ctx context.Context, tx *sqlTx, workspace string, before, after []domain.Issue, documents []domain.Document) (*domain.Bootstrap, error) {
	if s.BoundedMetadataEnabled() {
		// A bounded store reaches this only with the non-project hot inputs
		// (UpdateIssueRecord sends project inputs and team moves to
		// persistSelectedIssueMetadata). Its resident copy holds policy only,
		// so a progress or document-scope change is refused, never skipped.
		return nil, refuseBoundedHotIssueMetadata(before, after, documents)
	}
	stored, ok := s.workspaces[workspace]
	if !ok {
		return nil, nil
	}
	base, next := stored, stored
	scoped := false
	if documents != nil {
		next.Documents, scoped = documentScopes(stored.Documents, documents)
	}
	if !scoped && len(issueProgressProjects(next, before, after)) == 0 {
		return nil, nil
	}
	next.Projects = slices.Clone(stored.Projects)
	if err := s.rebaseIssueMetadata(ctx, tx, workspace, &base, &next, before, after); err != nil {
		return nil, err
	}
	if _, err := refreshIssueProjectProgress(ctx, tx, workspace, &next, before, after, time.Now().UTC()); err != nil {
		return nil, err
	}
	// Only the changed projects and documents are written, not the whole
	// workspace metadata (a full rewrite takes seconds at ~200k records).
	if _, err := s.writeWorkspaceMetadataDelta(ctx, tx, workspace, base, &next); err != nil {
		return nil, err
	}
	return &next, nil
}

// progressChangedProjects lists the projects whose progress history a full
// mutation's issues change (what refreshProjectProgressHistories would
// rewrite), without changing data.
func progressChangedProjects(data domain.Bootstrap, now time.Time, compact ...bool) []string {
	issuesByProject := make(map[string][]progressIssue, len(data.Projects))
	for _, issue := range data.Issues {
		if issue.Project != nil {
			issuesByProject[issue.Project.ID] = append(issuesByProject[issue.Project.ID], progressIssueOf(issue))
		}
	}
	states := progressStates(data)
	ids := []string{}
	for _, project := range data.Projects {
		if refreshProjectProgressForm(&project, issuesByProject[project.ID], states, data.Activities, data.TeamSettings, now, len(compact) > 0 && compact[0]) {
			ids = append(ids, project.ID)
		}
	}
	slices.Sort(ids)
	return ids
}

// A projected workspace has no histories to compare against. Track the inputs
// of its projects before running the callback. Canonical history is read only
// for affected projects, under the same record locks as the rebuild.
type projectProgressInputs struct {
	starts map[string]string
	issues map[string]projectProgressIssueInput
}

type projectProgressIssueInput struct {
	project, state string
	progressContribution
}

func captureProjectProgressInputs(data domain.Bootstrap) projectProgressInputs {
	inputs := projectProgressInputs{starts: make(map[string]string, len(data.Projects)), issues: map[string]projectProgressIssueInput{}}
	for _, project := range data.Projects {
		inputs.starts[project.ID] = optionalValue(project.StartDate)
	}
	for _, issue := range data.Issues {
		if issue.Project != nil {
			inputs.issues[issue.ID] = projectProgressIssueInput{issue.Project.ID, issue.State.ID, issueProgressContribution(issue, data.TeamSettings)}
		}
	}
	return inputs
}

func (before projectProgressInputs) changedProjects(data domain.Bootstrap) []string {
	after := captureProjectProgressInputs(data)
	changed := map[string]bool{}
	for id, start := range after.starts {
		if old, exists := before.starts[id]; !exists || start != old {
			changed[id] = true
		}
	}
	for id, issue := range before.issues {
		if issue != after.issues[id] {
			changed[issue.project] = true
		}
	}
	for id, issue := range after.issues {
		if issue != before.issues[id] {
			changed[issue.project] = true
		}
	}
	return sortedKeys(changed)
}

// Inline project collections lack canonical rows. A legacy delta that writes
// that collection must carry forward the history of each original occurrence.
func (s *SQLiteStore) rebaseInlineProjectHistories(ctx context.Context, tx *sqlTx, workspace string, before, after *domain.Bootstrap) error {
	if len(before.Projects) == 0 || len(after.Projects) == 0 {
		return nil
	}
	inline, err := metadataFieldStoredInline(ctx, tx, s.dialect, workspace, "projects")
	if err != nil || !inline {
		return err
	}
	var size int64
	owner := &ResourceRead{store: s}
	defer owner.Close()
	if err := tx.QueryRowContext(ctx, `SELECT `+owner.byteLength("data")+` FROM workspace_states WHERE workspace_key=?`, workspace).Scan(&size); err != nil {
		return err
	}
	if size > maxProjectProgressRewriteBytes {
		return ErrMetadataWorkBudget
	}
	if err := owner.reserve(ctx, uint64(size)*4); err != nil {
		return err
	}
	var raw []byte
	if err := tx.QueryRowContext(ctx, `SELECT data FROM workspace_states WHERE workspace_key=?`, workspace).Scan(&raw); err != nil {
		return err
	}
	var stored struct{ Projects []domain.Project }
	if err := unmarshalMetadataRecord(raw, &stored); err != nil {
		return err
	}
	before.Projects, after.Projects = slices.Clone(before.Projects), slices.Clone(after.Projects)
	storedMatches := matchInlineProjects(before.Projects, stored.Projects)
	nextMatches := matchInlineProjects(before.Projects, after.Projects)
	for index, canonical := range storedMatches {
		if following, ok := nextMatches[index]; ok && sameProjectProgressHistories(before.Projects[index], after.Projects[following]) {
			copyProjectProgressHistories(&after.Projects[following], stored.Projects[canonical])
		}
		copyProjectProgressHistories(&before.Projects[index], stored.Projects[canonical])
	}
	return nil
}

// mergeSortedProjectIDs returns the sorted union of two sorted ID lists.
func mergeSortedProjectIDs(a, b []string) []string {
	merged := append(slices.Clone(a), b...)
	slices.Sort(merged)
	return slices.Compact(merged)
}

// The resident image omits project progress histories, while a record-backed
// project row still stores them. Before a resident-image writer compares or
// merges a locked project row, its preimage takes the row's series, and so
// does its postimage unless the writer set a series of its own. Otherwise
// every project write differs from its row and falls into the three-way
// merge, which reports a conflict for any derived field the write changed
// (issueCount, progress).
func graftStoredProjectProgress(row []byte, old, mine *reflect.Value) (bool, error) {
	before, ok := old.Interface().(domain.Project)
	if !ok || !projectProgressOmitted(before) {
		return false, nil
	}
	after, ok := mine.Interface().(domain.Project)
	if !ok {
		return false, nil
	}
	var stored struct {
		IssueCountHistory      []domain.ProjectProgressHistoryPoint `json:"issueCountHistory"`
		ScopeHistory           []domain.ProjectProgressHistoryPoint `json:"scopeHistory"`
		CompletedScopeHistory  []domain.ProjectProgressHistoryPoint `json:"completedScopeHistory"`
		InProgressScopeHistory []domain.ProjectProgressHistoryPoint `json:"inProgressScopeHistory"`
		ProgressHistory        []domain.ProjectProgressHistoryPoint `json:"progressHistory"`
		ProgressHistoryCompact bool                                 `json:"_flowProgressCompact"`
	}
	if err := unmarshalMetadataRecord(row, &stored); err != nil {
		return false, err
	}
	canonical := domain.Project{
		IssueCountHistory: stored.IssueCountHistory, ScopeHistory: stored.ScopeHistory,
		CompletedScopeHistory: stored.CompletedScopeHistory, InProgressScopeHistory: stored.InProgressScopeHistory,
		ProgressHistory: stored.ProgressHistory, ProgressHistoryCompact: stored.ProgressHistoryCompact,
	}
	if projectProgressOmitted(canonical) {
		return false, nil
	}
	if sameProjectProgressHistories(before, after) {
		copyProjectProgressHistories(&after, canonical)
	}
	copyProjectProgressHistories(&before, canonical)
	*old, *mine = reflect.ValueOf(before), reflect.ValueOf(after)
	return true, nil
}

func projectProgressOmitted(project domain.Project) bool {
	return !project.ProgressHistoryCompact && len(project.IssueCountHistory) == 0 && len(project.ScopeHistory) == 0 &&
		len(project.CompletedScopeHistory) == 0 && len(project.InProgressScopeHistory) == 0 && len(project.ProgressHistory) == 0
}

// The forced full writer is a test oracle. Give it canonical history inputs
// so replacing the whole metadata document still exercises the old path.
func (s *SQLiteStore) fullProjectRecords(ctx context.Context, workspace string) ([]domain.Project, error) {
	tx, err := s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	inline, err := metadataFieldStoredInline(ctx, tx, s.dialect, workspace, "projects")
	if err != nil {
		return nil, err
	}
	return readFullProjectRecords(ctx, tx, workspace, inline)
}

func readFullProjectRecords(ctx context.Context, tx *sqlTx, workspace string, inline bool) ([]domain.Project, error) {
	if inline {
		var root struct{ Projects []domain.Project }
		var raw []byte
		if err := tx.QueryRowContext(ctx, `SELECT data FROM workspace_states WHERE workspace_key=?`, workspace).Scan(&raw); err != nil {
			return nil, err
		}
		if err := unmarshalMetadataRecord(raw, &root); err != nil {
			return nil, err
		}
		return root.Projects, nil
	}
	var projects []domain.Project
	_, err := visitProjectProgressRecords(ctx, tx, workspace, nil, func(_ string, project domain.Project) bool {
		projects = append(projects, project)
		return true
	})
	return projects, err
}

// A nil key selection visits all rows in occurrence order. A caller can stop
// early if it discovers a shape that needs occurrence matching.
func visitProjectProgressRecords(ctx context.Context, tx *sqlTx, workspace string, keys []string, visit func(string, domain.Project) bool) (bool, error) {
	if keys == nil {
		return scanProjectProgressRecords(ctx, tx, workspace, "", nil, visit)
	}
	keys, _ = storedMetadataRecordKeys(tx.dialect, keys)
	for start := 0; start < len(keys); start += 500 {
		clause, args := bindList("record_key", keys[start:min(start+500, len(keys))])
		all, err := scanProjectProgressRecords(ctx, tx, workspace, " AND "+clause, args, visit)
		if err != nil || !all {
			return all, err
		}
	}
	return true, nil
}

func scanProjectProgressRecords(ctx context.Context, tx *sqlTx, workspace, predicate string, args []any, visit func(string, domain.Project) bool) (bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT record_key,data FROM workspace_metadata_records WHERE workspace_key=? AND field='projects'`+predicate+` ORDER BY collection_order,record_key`, append([]any{workspace}, args...)...)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var key string
		var raw []byte
		var project domain.Project
		if err := rows.Scan(&key, &raw); err != nil {
			return false, err
		}
		if err := unmarshalMetadataRecord(raw, &project); err != nil {
			return false, err
		}
		if !visit(key, project) {
			return false, rows.Close()
		}
	}
	return true, rows.Err()
}

// Match the unchanged headers first, so a reorder or deletion of a duplicate
// ID carries the right occurrence's history. Remaining edits use ID order.
func matchInlineProjects(before, after []domain.Project) map[int]int {
	byID := make(map[string][]int, len(after))
	for i, project := range after {
		byID[project.ID] = append(byID[project.ID], i)
	}
	matches := make(map[int]int, len(before))
	used := make([]bool, len(after))
	for _, exact := range []bool{true, false} {
		for i, project := range before {
			if _, found := matches[i]; found {
				continue
			}
			clearProjectProgressHistories(&project)
			for _, j := range byID[project.ID] {
				if used[j] {
					continue
				}
				candidate := after[j]
				clearProjectProgressHistories(&candidate)
				if exact && !reflect.DeepEqual(project, candidate) {
					continue
				}
				matches[i], used[j] = j, true
				break
			}
		}
	}
	return matches
}

func sameProjectProgressHistories(a, b domain.Project) bool {
	return a.ProgressHistoryCompact == b.ProgressHistoryCompact && slices.Equal(a.ProgressHistory, b.ProgressHistory) &&
		slices.Equal(a.IssueCountHistory, b.IssueCountHistory) && slices.Equal(a.ScopeHistory, b.ScopeHistory) &&
		slices.Equal(a.CompletedScopeHistory, b.CompletedScopeHistory) && slices.Equal(a.InProgressScopeHistory, b.InProgressScopeHistory)
}

// rebuildProgressTx computes the progress of a full mutation's projects
// inside its write transaction, after its issue rows are written: it locks
// the projects' rows and rebases data onto them (with the rest of data's
// metadata changes, see rebaseMetadata), then rebuilds each history from the
// issue and activity rows as committed, so an issue another server wrote
// meanwhile counts. It returns the stored state the metadata delta is then
// written against.
func (s *SQLiteStore) rebuildProgressTx(ctx context.Context, tx *sqlTx, workspace string, before domain.Bootstrap, data *domain.Bootstrap, projects []string) (domain.Bootstrap, error) {
	stored := compactImportInputs(collectionMetadata(before))
	if _, _, err := s.rebaseMetadata(ctx, tx, workspace, &stored, data, nil, map[string][]string{"projects": projects}); err != nil {
		return stored, err
	}
	states := progressStates(*data)
	now := time.Now().UTC()
	data.Projects = slices.Clone(data.Projects)
	for index := range data.Projects {
		if _, found := slices.BinarySearch(projects, data.Projects[index].ID); !found {
			continue
		}
		if _, err := rebuildProjectProgress(ctx, tx, workspace, data, &data.Projects[index], states, now); err != nil {
			return stored, err
		}
	}
	return stored, nil
}

// backfillAllProjectProgress builds the history of projects that have none
// yet, after the record migrations. Subsequent issue writes keep histories
// current.
func (s *SQLiteStore) backfillAllProjectProgress(ctx context.Context) error {
	for _, workspace := range s.WorkspaceKeys() {
		if err := s.rerunBackgroundWrite(ctx, "project progress backfill", workspace, func() error {
			if s.BoundedMetadataEnabled() {
				return s.backfillInstalledProjectProgress(ctx, workspace)
			}
			return s.backfillWorkspaceProjectProgress(ctx, workspace)
		}); err != nil {
			return err
		}
	}
	return nil
}

func (s *SQLiteStore) backfillWorkspaceProjectProgress(ctx context.Context, workspace string) error {
	if s.BoundedMetadataEnabled() {
		return ErrBoundedMetadataCoverage
	}
	ids, err := s.pendingProjectProgressIDs(ctx, workspace)
	if err != nil || len(ids) == 0 {
		return err
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	data, ok := s.storedWorkspace(workspace)
	if !ok {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, s.recordTxOptions())
	if err != nil {
		return err
	}
	defer tx.Rollback()
	before := data
	if _, _, err := s.rebaseMetadata(ctx, tx, workspace, &before, &data, nil, map[string][]string{"projects": ids}); err != nil {
		return err
	}
	states, now := progressStates(data), time.Now().UTC()
	data.Projects = slices.Clone(data.Projects)
	for index := range data.Projects {
		project := &data.Projects[index]
		if _, pending := slices.BinarySearch(ids, project.ID); pending && len(project.ProgressHistory) == 0 {
			if _, err := rebuildProjectProgress(ctx, tx, workspace, &data, project, states, now); err != nil {
				return err
			}
		}
	}
	if _, err := s.writeWorkspaceMetadataDelta(ctx, tx, workspace, before, &data); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if tx.metadataWritten {
		s.dropMetadataCache(ctx, workspace)
	}
	return nil
}

func optionalValue(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}
