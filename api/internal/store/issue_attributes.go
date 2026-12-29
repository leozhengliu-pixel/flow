package store

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"flow/api/internal/domain"
)

// Optional properties are sparse indexed records. An unset property consumes
// no row, and filters never need to decode the issue JSON in the database.
var issueAttributeFields = map[string]bool{
	"projectMilestoneId": true, "estimate": true, "dueDate": true,
	"completedAt": true, "canceledAt": true, "startedAt": true,
	"templateId": true, "externalSource": true, "delegateId": true,
	"firstLabel": true, "agentSessionId": true, "addedToCycle": true,
	"hasLinks": true, "autoClosed": true, "triagedAt": true, "statusChangedAt": true,
	"nextOccurrenceAt": true, "recurrenceInstance": true, "snoozedUntil": true,
	"autoClosedAt": true,
}

// Multi-valued properties are indexed as one presence row per value
// ("relation:blocked_by", "suggestedLabel:<id>") so filters stay index lookups.
// Triage Intelligence targets are indexed per target ("suggestedAssignee:<id>")
// plus one presence row per kind ("suggested:assignee") for "Any …" filters.
//
// issue_attribute_records.field is VARCHAR(191) (migration 17; it was 32).
// The named fields are at most 18 characters and "relation:<type>" and
// "suggested:<kind>" at most 21; "suggestedDuplicate:" (19) plus an id is
// the longest: Flow's own ids are under 40 characters, but imported ids have
// no bound. Every field and value is written through indexKey, and every
// lookup passes its field and equality values through it too, so an
// over-long one is stored as a prefix plus digest instead of failing the
// write.
var issueAttributePrefixes = []string{"relation:", "suggestedLabel:", "suggestedAssignee:", "suggestedProject:", "suggestedTeam:", "suggestedDuplicate:", "suggestedRelated:", "suggested:"}

// issueAttributeVersion is stored in issue_attribute_migrations.complete; bump it
// when issueAttributes gains fields so existing issues are re-indexed once.
// Version 7 repairs triage recovery rows omitted by bounded issue writes.
const issueAttributeVersion = 7

func isIssueAttributeField(field string) bool {
	if issueAttributeFields[field] {
		return true
	}
	for _, prefix := range issueAttributePrefixes {
		if strings.HasPrefix(field, prefix) && len(field) > len(prefix) {
			return true
		}
	}
	return false
}

func issueAttributes(issue domain.Issue) map[string]string {
	values := map[string]string{}
	for field, value := range map[string]*string{"projectMilestoneId": issue.ProjectMilestoneID, "dueDate": issue.DueDate} {
		if value != nil && *value != "" {
			values[field] = *value
		}
	}
	for field, value := range map[string]*time.Time{"completedAt": issue.CompletedAt, "canceledAt": issue.CanceledAt, "startedAt": issue.StartedAt, "autoClosedAt": issue.AutoClosedAt} {
		if value != nil {
			values[field] = value.UTC().Format(issueRecordTimestamp)
		}
	}
	if issue.Estimate != nil {
		values["estimate"] = strconv.FormatFloat(*issue.Estimate, 'f', -1, 64)
	}
	if issue.TemplateID != "" {
		values["templateId"] = issue.TemplateID
	}
	if issue.ExternalSource != "" {
		values["externalSource"] = issue.ExternalSource
	}
	if issue.Delegate != nil {
		values["delegateId"] = issue.Delegate.ID
	}
	if len(issue.Labels) > 0 {
		values["firstLabel"] = issue.Labels[0].ID
	}
	if issue.AgentSessionID != "" {
		values["agentSessionId"] = issue.AgentSessionID
	}
	if issue.AddedToCycle != "" {
		values["addedToCycle"] = issue.AddedToCycle
	}
	if len(issue.Attachments) > 0 {
		values["hasLinks"] = "true"
	}
	if issue.AutoClosed {
		values["autoClosed"] = "true"
	}
	if key := RecurrenceInstanceKey(issue.RecurrenceSeriesID, issue.RecurrenceOccurrence); key != "" {
		values["recurrenceInstance"] = key
	}
	for field, value := range map[string]*time.Time{"triagedAt": issue.TriagedAt, "statusChangedAt": issue.StatusChangedAt, "nextOccurrenceAt": issue.NextOccurrenceAt, "snoozedUntil": issue.SnoozedUntil} {
		if value != nil {
			values[field] = value.UTC().Format(issueRecordTimestamp)
		}
	}
	for _, relation := range issue.Relations {
		values["relation:"+relation.Type] = "true"
		if field := issueRelationTargetField(relation.RelatedIssueID); field != "" {
			values[field] = "true"
		}
	}
	if issue.State.Type == "backlog" && issue.TriagedAt == nil && issue.ArchivedAt == nil && issue.Creator.ID != "" {
		if issue.SuggestionsGeneratedAt == nil {
			values[triageRecoveryField(issue.Team.ID, true)] = issue.UpdatedAt.UTC().Format(issueRecordTimestamp)
		} else if issue.SuggestionsSource != "ai" {
			values[triageRecoveryField(issue.Team.ID, false)] = issue.SuggestionsGeneratedAt.UTC().Format(issueRecordTimestamp)
		}
	}
	for kind, ids := range map[string][]string{"Label": issue.SuggestedLabelIDs, "Assignee": issue.SuggestedAssigneeIDs, "Project": issue.SuggestedProjectIDs, "Team": issue.SuggestedTeamIDs, "Duplicate": issue.SuggestedDuplicateIDs, "Related": issue.SuggestedRelatedIDs} {
		for _, id := range ids {
			if id != "" {
				values["suggested"+kind+":"+id] = "true"
				values["suggested:"+strings.ToLower(kind)] = "true"
			}
		}
	}
	return values
}

func writeIssueAttributes(ctx context.Context, tx *sqlTx, workspace string, issues []domain.Issue) error {
	return syncIssueAttributes(ctx, tx, workspace, issues, issueIndexGuard{})
}

func syncIssueAttributes(ctx context.Context, tx *sqlTx, workspace string, issues []domain.Issue, guard issueIndexGuard) error {
	ids := make([]string, len(issues))
	desired := [][]string{}
	var suggestedLabels map[string]string
	for i, issue := range issues {
		ids[i] = issue.ID
		for _, id := range issue.SuggestedLabelIDs {
			if suggestedLabels == nil {
				suggestedLabels = map[string]string{}
			}
			suggestedLabels[indexKey("suggestedLabel:"+id)] = id
		}
		for field, value := range issueAttributes(issue) {
			desired = append(desired, []string{issue.ID, indexKey(field), indexKey(value)})
		}
	}
	if len(suggestedLabels) > 0 {
		guard.labelID = func(field string) string { return suggestedLabels[field] }
	}
	return syncIssueIndexRowsGuarded(ctx, tx, workspace, "issue_attribute_records", []string{"issue_id", "field", "value"}, 2, ids, desired, guard)
}

func (s *SQLiteStore) migrateIssueAttributes(ctx context.Context) error {
	if s.BoundedMetadataEnabled() {
		return s.migrateIssueAttributesBounded(ctx)
	}
	for workspace := range s.workspaces {
		if _, err := s.db.ExecContext(ctx, `INSERT INTO issue_attribute_migrations(workspace_key,last_id,complete) VALUES(?,'',0) ON CONFLICT DO NOTHING`, workspace); err != nil {
			return err
		}
		for {
			var last string
			var complete int
			if err := s.db.QueryRowContext(ctx, `SELECT last_id,complete FROM issue_attribute_migrations WHERE workspace_key=?`, workspace).Scan(&last, &complete); err != nil {
				return err
			}
			if complete >= issueAttributeVersion {
				break
			}
			if complete > 0 {
				// Indexed by an older attribute version: re-index from the start.
				if _, err := s.db.ExecContext(ctx, `UPDATE issue_attribute_migrations SET last_id='',complete=0 WHERE workspace_key=?`, workspace); err != nil {
					return err
				}
				last, complete = "", 0
			}
			// The checkpoint and sparse rows commit together, so interrupted upgrades
			// resume without retaining a workspace-sized array or restarting the scan.
			tx, err := s.db.BeginTx(ctx, nil)
			if err != nil {
				return err
			}
			err = func() error {
				rows, err := tx.QueryContext(ctx, `SELECT data FROM issue_records WHERE workspace_key=? AND id>? ORDER BY id LIMIT 250`, workspace, last)
				if err != nil {
					return err
				}
				batch := []domain.Issue{}
				for rows.Next() {
					var raw []byte
					var issue domain.Issue
					if err := rows.Scan(&raw); err != nil {
						rows.Close()
						return err
					}
					if err := json.Unmarshal(raw, &issue); err != nil {
						rows.Close()
						return err
					}
					batch = append(batch, issue)
				}
				err = rows.Err()
				rows.Close()
				if err != nil {
					return err
				}
				if err := writeIssueAttributes(ctx, tx, workspace, batch); err != nil {
					return err
				}
				if len(batch) > 0 {
					last = batch[len(batch)-1].ID
				}
				if len(batch) < 250 {
					complete = issueAttributeVersion
				}
				_, err = tx.ExecContext(ctx, `UPDATE issue_attribute_migrations SET last_id=?,complete=? WHERE workspace_key=?`, last, complete, workspace)
				return err
			}()
			if err != nil {
				tx.Rollback()
				return err
			}
			if err := tx.Commit(); err != nil {
				return err
			}
		}
	}
	return nil
}

func compileIssueAttribute(dialect string, node IssueFilter) (string, []any, error) {
	clause, values, missing, negate, err := issueAttributeValueClause(node)
	if err != nil {
		return "", nil, err
	}
	prefix := `SELECT 1 FROM ` + issueAttributeTable(dialect, node.Field) + ` a WHERE a.workspace_key=i.workspace_key AND a.issue_id=i.id AND a.field=?` + liveIssueAttribute(node.Field)
	args := append([]any{indexKey(node.Field)}, values...)
	condition := "EXISTS (" + prefix + " AND " + clause + ")"
	if missing {
		condition = "(" + condition + " OR NOT EXISTS (" + prefix + "))"
		args = append(args, indexKey(node.Field))
	}
	if negate {
		condition = "NOT (" + condition + ")"
	}
	return condition, args, nil
}

// issueAttributeValueClause is the comparison on a sparse attribute's value,
// with its missing-value and negation rules shared by SQL and forest counts.
func issueAttributeValueClause(node IssueFilter) (clause string, args []any, missing, negate bool, err error) {
	op := strings.ToLower(node.Operator)
	if op == "" {
		op = "is"
	}
	values := append([]string(nil), node.Values...)
	for i, value := range values {
		if value == "" {
			continue
		}
		if strings.HasSuffix(node.Field, "At") || node.Field == "dueDate" || node.Field == "snoozedUntil" {
			date, err := time.Parse(time.RFC3339Nano, value)
			if err != nil {
				date, err = time.Parse("2006-01-02", value)
			}
			if err != nil {
				return "", nil, false, false, ErrIssueQuery
			}
			values[i] = date.UTC().Format(issueRecordTimestamp)
			if node.Field == "dueDate" {
				values[i] = date.UTC().Format("2006-01-02")
			}
			continue
		}
		// Stored values pass through indexKey (writeIssueAttributes); an
		// equality filter on an over-long id matches the stored digest.
		values[i] = indexKey(value)
	}
	switch op {
	case "isempty", "isnotempty":
		return "1=1", nil, false, op == "isempty", nil
	case "is", "in", "isnot", "notin":
		clause, args = bindList("a.value", values)
		return clause, args, slices.Contains(values, ""), op == "isnot" || op == "notin", nil
	case "before", "after", "gt", "gte", "lt", "lte":
		if len(values) != 1 || values[0] == "" {
			return "", nil, false, false, ErrIssueQuery
		}
		column := "a.value"
		var value any = values[0]
		if node.Field == "estimate" {
			number, err := strconv.ParseFloat(values[0], 64)
			if err != nil {
				return "", nil, false, false, ErrIssueQuery
			}
			column, value = "CAST(a.value AS DECIMAL(20,6))", number
		}
		operator := map[string]string{"before": "<", "after": ">", "gt": ">", "gte": ">=", "lt": "<", "lte": "<="}[op]
		return column + operator + "?", []any{value}, false, false, nil
	default:
		return "", nil, false, false, fmt.Errorf("%w: unsupported attribute operator", ErrIssueQuery)
	}
}

// RecurrenceInstanceKey is the indexed recurrenceInstance attribute of a
// recurring series instance: its series id and occurrence (due) date, so the
// scheduler finds an existing instance of (series, date) by index.
func RecurrenceInstanceKey(series, occurrence string) string {
	if series == "" || occurrence == "" {
		return ""
	}
	return series + "/" + occurrence
}

// RecurringIssueIDs lists the non-archived issues that own a recurring
// schedule: exactly those carrying the sparse nextOccurrenceAt attribute. The
// rows are read from issue_attributes_value_idx (workspace_key, field, value,
// issue_id), so the cost is proportional to the number of recurring issues,
// never to the workspace's issues, and the order is earliest next occurrence
// first. Archived issues are skipped through a primary key lookup of their
// record (an archived schedule resumes when the issue is unarchived), so they
// never fill the due window ahead of live schedules. A non-zero dueBy keeps
// the schedules whose next occurrence is at or before it.
func (s *SQLiteStore) RecurringIssueIDs(ctx context.Context, workspace string, dueBy time.Time, limit int) ([]string, error) {
	if limit <= 0 || limit > 10000 {
		limit = 10000
	}
	args := []any{workspace}
	if !dueBy.IsZero() {
		args = append(args, dueBy.UTC().Format(issueRecordTimestamp))
	}
	rows, err := s.db.QueryContext(ctx, recurringIssueIDQuery(!dueBy.IsZero()), append(args, limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func recurringIssueIDQuery(dueBy bool) string {
	query := `SELECT a.issue_id FROM issue_attribute_records a WHERE a.workspace_key=? AND a.field='nextOccurrenceAt' AND EXISTS (SELECT 1 FROM issue_records i WHERE i.workspace_key=a.workspace_key AND i.id=a.issue_id AND i.archived=0)`
	if dueBy {
		query += ` AND a.value<=?`
	}
	return query + ` ORDER BY a.value,a.issue_id LIMIT ?`
}

// migrateRecurrenceInstances indexes the recurrenceInstance attribute of the
// series instances written before the attribute existed, once per workspace.
// Only records whose payload carries a series id are decoded and re-indexed;
// later writes keep the attribute current.
func (s *SQLiteStore) migrateRecurrenceInstances(ctx context.Context) error {
	if s.BoundedMetadataEnabled() {
		return s.migrateRecurrenceInstancesBounded(ctx)
	}
	if _, err := s.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS recurrence_instance_migrations(workspace_key VARCHAR(191) PRIMARY KEY)`); err != nil {
		return err
	}
	column, pattern := "data", any(`%"recurrenceSeriesId":%`)
	switch s.dialect {
	case "sqlite":
		column = "CAST(data AS TEXT)"
	case "postgres":
		pattern = []byte(`%"recurrenceSeriesId":%`)
	}
	for workspace := range s.workspaces {
		var exists int
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM recurrence_instance_migrations WHERE workspace_key=?`, workspace).Scan(&exists); err != nil {
			return err
		}
		if exists > 0 {
			continue
		}
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		err = func() error {
			rows, err := tx.QueryContext(ctx, `SELECT data FROM issue_records WHERE workspace_key=? AND `+column+` LIKE ?`, workspace, pattern)
			if err != nil {
				return err
			}
			batch := []domain.Issue{}
			for rows.Next() {
				var raw []byte
				var issue domain.Issue
				if err := rows.Scan(&raw); err != nil {
					rows.Close()
					return err
				}
				if err := json.Unmarshal(raw, &issue); err != nil {
					rows.Close()
					return err
				}
				if issue.RecurrenceSeriesID != "" {
					batch = append(batch, issue)
				}
			}
			err = rows.Err()
			rows.Close()
			if err != nil {
				return err
			}
			for start := 0; start < len(batch); start += 250 {
				if err := writeIssueAttributes(ctx, tx, workspace, batch[start:min(start+250, len(batch))]); err != nil {
					return err
				}
			}
			_, err = tx.ExecContext(ctx, `INSERT INTO recurrence_instance_migrations(workspace_key) VALUES(?) ON CONFLICT DO NOTHING`, workspace)
			return err
		}()
		if err != nil {
			tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

// AgentSessionStates are the statuses of delegated agent tasks. "stale" is
// derived: a pending or active session whose agent has been silent for
// domain.AgentStaleAfter (the task's stale_at has passed).
var AgentSessionStates = []string{"pending", "active", "awaitingInput", "complete", "error", "canceled", AgentSessionStale}

// AgentSessionStale is the reported state of a session that went stale.
const AgentSessionStale = "stale"

// AgentSessionMerged is the reported session state once a pull request linked
// to the session's issue was merged (task merged_at set). It takes precedence
// over the task status, so the filter states are mutually exclusive.
const AgentSessionMerged = "merged"

// agentSessionState is the state an issue read reports for a task row.
func agentSessionState(status, mergedAt, staleAt, now string) string {
	if mergedAt != "" {
		return AgentSessionMerged
	}
	if (status == "pending" || status == "active") && staleAt != "" && staleAt <= now {
		return AgentSessionStale
	}
	return status
}

// compileAgentSessionState filters by the state of the issue's current agent
// session (the reference app's "Agent session" filter): a task status, or "merged". The
// session id is the sparse agentSessionId attribute and the state is read from
// the task row by its primary key, so the predicate stays two index lookups per
// candidate issue.
func compileAgentSessionState(node IssueFilter) (string, []any, error) {
	op := strings.ToLower(node.Operator)
	if op == "" {
		op = "is"
	}
	if len(node.Values) == 0 || len(node.Values) > len(AgentSessionStates)+1 {
		return "", nil, ErrIssueQuery
	}
	statuses, merged, stale := []string{}, false, false
	for _, value := range node.Values {
		switch {
		case value == AgentSessionMerged:
			merged = true
		case value == AgentSessionStale:
			stale = true
		case slices.Contains(AgentSessionStates, value):
			statuses = append(statuses, value)
		default:
			return "", nil, ErrIssueQuery
		}
	}
	now := agentTaskTimeColumn(time.Now())
	// A stale session keeps its stored pending/active status; it matches
	// "stale" and no longer the stored status, so the states stay exclusive.
	staleCondition := "(t.status IN ('pending','active') AND t.stale_at<>'' AND t.stale_at<=?)"
	states, args := []string{}, []any{}
	if len(statuses) > 0 {
		clause, values := bindList("t.status", statuses)
		states, args = append(states, "("+clause+" AND t.merged_at='' AND NOT "+staleCondition+")"), append(append(args, values...), now)
	}
	if stale {
		states, args = append(states, "(t.merged_at='' AND "+staleCondition+")"), append(args, now)
	}
	if merged {
		states = append(states, "t.merged_at<>''")
	}
	condition := "EXISTS (SELECT 1 FROM issue_attribute_records a JOIN application_agent_tasks t ON t.id=a.value WHERE a.workspace_key=i.workspace_key AND a.issue_id=i.id AND a.field='agentSessionId' AND t.workspace_key=i.workspace_key AND (" + strings.Join(states, " OR ") + "))"
	switch op {
	case "is", "in":
		return condition, args, nil
	case "isnot", "notin":
		return "NOT " + condition, args, nil
	}
	return "", nil, fmt.Errorf("%w: unsupported agent session operator", ErrIssueQuery)
}

// MarkAgentSessionsMerged records that a pull request linked to these issues
// was merged: each issue's current agent session (the indexed agentSessionId
// attribute) gets merged_at, once. Primary-key lookups and updates only.
func (s *SQLiteStore) MarkAgentSessionsMerged(ctx context.Context, workspace string, issueIDs []string, at time.Time) error {
	if workspace == "" || len(issueIDs) == 0 {
		return nil
	}
	sessions := []string{}
	for start := 0; start < len(issueIDs); start += 500 {
		clause, args := bindList("issue_id", issueIDs[start:min(start+500, len(issueIDs))])
		rows, err := s.db.QueryContext(ctx, `SELECT value FROM issue_attribute_records WHERE workspace_key=? AND field='agentSessionId' AND `+clause, append([]any{workspace}, args...)...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			sessions = append(sessions, id)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
	}
	return s.markMergedTasks(ctx, workspace, sessions, at)
}

// Store the original session IDs privately with the delivery, including
// its creation time so a reused delivery ID has a distinct receipt.
const reviewMergeNamespace = "review-merge"

func (p *PostCommitPlan) StageReviewMerge(data *domain.Bootstrap, review domain.CodeReview, delivery domain.ReviewEvent, replay bool) {
	if !replay {
		linked := make(map[string]bool, len(review.IssueIDs))
		for _, id := range review.IssueIDs {
			linked[id] = true
		}
		for _, issue := range data.Issues {
			if issue.AgentSessionID != "" && linked[issue.ID] {
				p.reviewMergeIDs = append(p.reviewMergeIDs, issue.AgentSessionID)
			}
		}
	}
	if replay || len(p.reviewMergeIDs) != 0 {
		p.reviewMergeAt = delivery.CreatedAt
		p.reviewMergeKey = unitDigest(data.Workspace.ID, review.ID, delivery.ID, formatStoredTime(delivery.CreatedAt))
	}
}

func (s *SQLiteStore) ApplyReviewMerge(ctx context.Context, workspace string, plan *PostCommitPlan) error {
	ids := plan.reviewMergeIDs
	if plan.reviewMergeKey != "" && len(ids) == 0 {
		raw, found, err := s.AgentRunKey(ctx, reviewMergeNamespace, plan.reviewMergeKey)
		if err != nil || !found {
			return err
		}
		if err := json.Unmarshal(raw, &ids); err != nil {
			return err
		}
	}
	return s.markMergedTasks(ctx, workspace, ids, plan.reviewMergeAt)
}

func (s *SQLiteStore) markMergedTasks(ctx context.Context, workspace string, sessions []string, at time.Time) error {
	stamp := formatStoredTime(at)
	for _, id := range sessions {
		if _, err := s.db.ExecContext(ctx, `UPDATE application_agent_tasks SET merged_at=? WHERE workspace_key=? AND id=? AND merged_at=''`, stamp, workspace, id); err != nil {
			return err
		}
	}
	return nil
}

// AgentSessionStates returns the state of each named agent task, so issue
// reads can decorate Issue.AgentSessionState. Unknown ids are omitted.
func (s *SQLiteStore) AgentSessionStates(ctx context.Context, workspace string, ids []string) (map[string]string, error) {
	states := map[string]string{}
	now := agentTaskTimeColumn(time.Now())
	for start := 0; start < len(ids); start += 500 {
		clause, args := bindList("id", ids[start:min(start+500, len(ids))])
		rows, err := s.db.QueryContext(ctx, `SELECT id,status,merged_at,stale_at FROM application_agent_tasks WHERE workspace_key=? AND `+clause, append([]any{workspace}, args...)...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id, status, mergedAt, staleAt string
			if err := rows.Scan(&id, &status, &mergedAt, &staleAt); err != nil {
				rows.Close()
				return nil, err
			}
			states[id] = agentSessionState(status, mergedAt, staleAt, now)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	return states, nil
}

// WorkspaceAgentSessionStates returns every agent task status of a workspace
// (bounded), for the in-memory issue query matcher.
func (s *SQLiteStore) WorkspaceAgentSessionStates(ctx context.Context, workspace string) (map[string]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id,status,merged_at,stale_at FROM application_agent_tasks WHERE workspace_key=? LIMIT 100000`, workspace)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	states := map[string]string{}
	now := agentTaskTimeColumn(time.Now())
	for rows.Next() {
		var id, status, mergedAt, staleAt string
		if err := rows.Scan(&id, &status, &mergedAt, &staleAt); err != nil {
			return nil, err
		}
		states[id] = agentSessionState(status, mergedAt, staleAt, now)
	}
	return states, rows.Err()
}
