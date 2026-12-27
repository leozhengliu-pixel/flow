package store

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"time"

	"flow/api/internal/domain"
)

const issueFieldHistoryKind = "issue_field_history"

// A compact change-history checkpoint: each PATCH field's last changed
// version, including writes to a parent or child as a side effect. It lives
// with the issue's content records, independently of webhook retention.
type issueFieldHistory struct {
	ID          string           `json:"id"`
	CreatedAt   time.Time        `json:"createdAt"`
	Version     int64            `json:"version"`
	BaseVersion int64            `json:"baseVersion"`
	Fields      map[string]int64 `json:"fields"`
}

func issueCASValues(issue domain.Issue) map[string]any {
	ids := func(values []string) []string {
		result := append([]string{}, values...)
		slices.Sort(result)
		return slices.Compact(result)
	}
	optional := func(value *string) string {
		if value == nil {
			return ""
		}
		return *value
	}
	labels := make([]string, 0, len(issue.Labels))
	for _, label := range issue.Labels {
		labels = append(labels, label.ID)
	}
	assignee, delegate, project := "", "", ""
	if issue.Assignee != nil {
		assignee = issue.Assignee.ID
	}
	if issue.Delegate != nil {
		delegate = issue.Delegate.ID
	}
	if issue.Project != nil {
		project = issue.Project.ID
	}
	return map[string]any{
		"title": issue.Title, "description": []any{issue.Description, issue.DescriptionState, issue.DocumentContent},
		"teamId": issue.Team.ID, "stateId": issue.State.ID, "priority": issue.Priority,
		"estimate": issue.Estimate, "assigneeId": assignee, "delegateId": delegate,
		"projectId": project, "projectMilestoneId": optional(issue.ProjectMilestoneID), "cycleId": optional(issue.CycleID),
		"dueDate": optional(issue.DueDate), "slaBreachesAt": issue.SLABreachesAt, "slaType": issue.SLAType,
		"labelIds": ids(labels), "subscriberIds": ids(issue.SubscriberIDs), "archived": issue.ArchivedAt != nil,
		"parentId": optional(issue.ParentID), "sortOrder": issue.SortOrder, "icon": issue.Icon,
		"recurrence": issue.Recurrence, "nextOccurrenceAt": issue.NextOccurrenceAt, "snoozedUntil": issue.SnoozedUntil,
	}
}

// Only PATCH's typed input opts into field CAS. Other versioned callbacks
// keep their whole-record precondition rather than guessing their intent.
func issueCASFields(payload any) ([]string, bool) {
	input, ok := payload.(domain.IssueUpdateInput)
	if !ok {
		return nil, false
	}
	names := map[string]bool{}
	if input.DescriptionData != nil || len(input.DocumentUpdateIDs) > 0 {
		names["description"] = true
	}
	// Field CAS only needs member presence. Use the input's JSON field
	// rules without allocating an encoding of its potentially large body.
	value := reflect.ValueOf(input)
	for _, plan := range metadataJSONWorkFields(value.Type()) {
		if plan.omitEmpty && metadataJSONEmpty(value.Field(plan.index)) {
			continue
		}
		field, _, _ := strings.Cut(value.Type().Field(plan.index).Tag.Get("json"), ",")
		switch field {
		case "expectedVersion", "expectedDocumentVersion", "documentUpdateIds":
			continue
		case "descriptionState", "descriptionData", "contentState":
			field = "description"
		case "assigneeId":
			// An application assignee is interpreted as a delegate.
			names["delegateId"] = true
		}
		names[field] = true
	}
	return sortedKeys(names), true
}

func checkIssueFieldVersion(ctx context.Context, tx *sqlTx, workspace string, issue domain.Issue, expected int64, payload any) error {
	if issue.Version == expected {
		return nil
	}
	fields, ok := issueCASFields(payload)
	if !ok || expected < 1 || expected > issue.Version {
		return ErrIssueVersion
	}
	var raw []byte
	err := tx.QueryRowContext(ctx, `SELECT data FROM workspace_content_records WHERE workspace_key=? AND kind=? AND resource_id=? AND id=?`, workspace, issueFieldHistoryKind, issue.ID, issue.ID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrIssueVersion
	}
	if err != nil {
		return err
	}
	var history issueFieldHistory
	if err := json.Unmarshal(raw, &history); err != nil {
		return err
	}
	return history.check(issue.Version, expected, fields)
}

func (history issueFieldHistory) check(version, expected int64, fields []string) error {
	// Missing history (including a write by an older server during a
	// rolling upgrade) must fail closed, not assume the fields were untouched.
	if history.Version != version || expected > version || expected < history.BaseVersion {
		return ErrIssueVersion
	}
	values := issueCASValues(domain.Issue{})
	for _, field := range fields {
		if _, known := values[field]; !known {
			return ErrIssueVersion
		}
		if history.Fields[field] > expected {
			return ErrIssueVersion
		}
	}
	return nil
}

type issueBatchVersionsKey struct{}

// WithIssueBatchVersions keeps request preconditions separate from the event.
func WithIssueBatchVersions(ctx context.Context, input domain.BatchIssueUpdateInput) context.Context {
	return context.WithValue(ctx, issueBatchVersionsKey{}, input)
}

type IssueBatchConflict struct {
	Current  []domain.Issue
	StaleIDs []string
	Access   AccessContext
}

func (*IssueBatchConflict) Error() string { return ErrIssueVersion.Error() }

// ResolveReferences refreshes display names after the batch transaction ends.
func (c *IssueBatchConflict) ResolveReferences(ctx context.Context, s *SQLiteStore, workspace string) error {
	return s.resolveIssueReferences(ctx, workspace, c.Current)
}

// Both writers hold the selected row locks until this attempt ends.
func (s *SQLiteStore) checkIssueBatchVersions(ctx context.Context, tx *sqlTx, workspace string, loaded map[string]domain.Issue) error {
	input, _ := ctx.Value(issueBatchVersionsKey{}).(domain.BatchIssueUpdateInput)
	var changed []string
	for _, id := range input.IssueIDs {
		if id == "" || loaded[id].ID != id {
			return ErrInvalidValue
		}
		if loaded[id].Version != input.ExpectedVersions[id] {
			changed = append(changed, id)
		}
	}
	if len(changed) == 0 && input.Update.ExpectedDocumentVersion == nil {
		return nil
	}
	if s.BoundedMetadataEnabled() {
		// Each checkpoint holds only the fixed set of PATCH fields.
		work := &ResourceRead{store: s}
		defer work.Close()
		if err := work.reserve(ctx, 64<<10+uint64(len(changed))*(16<<10)+uint64(len(input.IssueIDs))*4096); err != nil {
			return err
		}
	}
	histories, err := scopedContentChunked[issueFieldHistory](ctx, tx, workspace, issueFieldHistoryKind, changed)
	if err != nil {
		return err
	}
	fields, _ := issueCASFields(input.Update)
	if input.LabelIDsByIssue != nil {
		fields = append(fields, "labelIds")
	}
	conflict := &IssueBatchConflict{}
	for _, id := range input.IssueIDs {
		issue, expected, history := loaded[id], input.ExpectedVersions[id], histories[id]
		document := cmp.Or(issue.DocumentContent, &domain.DocumentContent{}).Version
		if issue.Version != expected && (len(history) != 1 || history[0].ID != id || history[0].check(issue.Version, expected, fields) != nil) ||
			input.Update.ExpectedDocumentVersion != nil && document != *input.Update.ExpectedDocumentVersion {
			conflict.Current = append(conflict.Current, issue)
			conflict.StaleIDs = append(conflict.StaleIDs, id)
		}
	}
	if len(conflict.Current) == 0 {
		return nil
	}
	if actor, ok := actorFromContext(ctx); ok {
		read := context.WithValue(ctx, workspaceReadKey{}, workspaceRead{database: s.db, workspace: workspace, reader: tx})
		conflict.Access, err = s.ResolveAccess(read, workspace, actor.ID, nil)
	}
	if authority := writeAuthorityFrom(ctx); err == nil && authority != nil {
		err = s.lockWriteAuthority(ctx, tx, authority, authzEpochShared)
		if errors.Is(err, ErrResourceAccessChanged) {
			return ErrAuthForbidden
		}
	}
	if err == nil && s.BoundedMetadataEnabled() {
		err = s.KeepIssueResults(ctx, conflict.Current, nil)
	}
	return cmp.Or[error](err, conflict)
}

// All issue upsert paths call this before replacing their rows. The caller
// holds the issue locks; batch imports acquire them here too. Using previous
// values rather than request fields also captures automatic family writes.
func (s *SQLiteStore) recordIssueFieldHistory(ctx context.Context, tx *sqlTx, workspace string, issues []domain.Issue, previous map[string][]byte) error {
	if len(issues) == 0 {
		return nil
	}
	ids := make([]string, 0, len(issues))
	for _, issue := range issues {
		ids = append(ids, issue.ID)
	}
	slices.Sort(ids)
	if previous == nil {
		records, err := s.loadIssueRecordsByID(ctx, tx, workspace, ids, true)
		if err != nil {
			return err
		}
		previous = make(map[string][]byte, len(records))
		for id, record := range records {
			previous[id] = record.raw
		}
		if gone := tx.deletedParents; gone != nil {
			skip := func(id string) bool { return !gone[optionalString(records[id].issue.ParentID)] }
			ids = slices.DeleteFunc(ids, skip)
			issues = slices.DeleteFunc(slices.Clone(issues), func(i domain.Issue) bool { return skip(i.ID) })
		}
	}
	histories, err := scopedContentChunked[issueFieldHistory](ctx, tx, workspace, issueFieldHistoryKind, ids)
	if err != nil {
		return err
	}
	rows := make([]contentRecordRow, 0, len(issues))
	for _, issue := range issues {
		normalizeIssueRecord(&issue)
		var before domain.Issue
		if raw := previous[issue.ID]; len(raw) > 0 {
			if err := json.Unmarshal(raw, &before); err != nil {
				return err
			}
			normalizeIssueRecord(&before)
		}
		history := nextIssueFieldHistory(issue.ID, issue.UpdatedAt, before.Version, issue.Version, histories[issue.ID])
		oldValues := issueCASValues(before)
		for field, value := range issueCASValues(issue) {
			if !reflect.DeepEqual(oldValues[field], value) {
				history.Fields[field] = issue.Version
				if issue.Version <= before.Version {
					// An unversioned rewrite leaves no historical boundary for
					// older clients; only the current version remains provable.
					history.BaseVersion = issue.Version
				}
			}
		}
		row, err := contentRecordRowFor(workspace, issueFieldHistoryKind, issue.ID, history)
		if err != nil {
			return err
		}
		rows = append(rows, row)
	}
	return writeContentRecordRows(ctx, tx, rows)
}

func nextIssueFieldHistory(id string, updated time.Time, before, version int64, stored []issueFieldHistory) issueFieldHistory {
	history := issueFieldHistory{ID: id, CreatedAt: updated, Version: version, BaseVersion: before}
	if before == 0 {
		history.BaseVersion = version
	} else if len(stored) == 1 && stored[0].Version == before {
		history.BaseVersion, history.Fields = stored[0].BaseVersion, stored[0].Fields
	}
	if history.Fields == nil {
		history.Fields = map[string]int64{}
	}
	return history
}
