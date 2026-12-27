package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"flow/api/internal/domain"
)

// errWorkflowRunFullImage: the point attempt cannot reproduce this run
// exactly. It rolls back and the full-image attempt runs it under the same
// write lock.
var errWorkflowRunFullImage = errors.New("workflow run needs the full-image writer")

var workflowRunFullImageAttempts atomic.Int64

// WorkflowRunFullImageAttemptsForTesting returns how many workflow-run
// attempts the point writer handed to the full-image writer.
func WorkflowRunFullImageAttemptsForTesting() int64 {
	return workflowRunFullImageAttempts.Load()
}

// workflowRunPointAttempt runs the literal callback on the installed metadata
// image plus the one issue the run names, read from SQL, and writes point
// records for exactly what the callback changed: that issue, the issues it
// creates, its notifications, the definition, the run history, the account
// row and the event. Label and project views derive their counts on read.
//
// It refuses (errWorkflowRunFullImage), before any write:
//   - an installed image that still carries inline issue or content records;
//   - a workflow ID that is also the ID of a stored issue or content record
//     (the event's entity is the first object with that ID in field order,
//     and issues and content come before the definitions);
//   - a createIssue run whose Number fold overflows;
//   - a resource issue whose stored row is larger than one point read admits
//     (errIssueMutationRowTooLarge): the full image streams it as framed
//     records, as the writer did before the point attempt;
//
// and, after the callback, a created issue whose ID or identifier is taken.
//
// The caller holds the write lock.
func (s *SQLiteStore) workflowRunPointAttempt(ctx context.Context, w *workflowRunWrite) error {
	workspace, workflowID := w.workspace, w.workflowID
	unbind, err := s.bindMetadataTimestampInputs(ctx)
	if err != nil {
		return err
	}
	defer unbind()
	ctx = withIssueRecordWriteAdmission(ctx, s)
	attempt := &workflowRunAttempt{owner: &ResourceRead{store: s}}
	transferred := false
	defer func() {
		if !transferred {
			attempt.Close()
		}
	}()
	if err := attempt.owner.reserve(ctx, 256<<10); err != nil {
		return err
	}
	stored, err := s.retainMetadataLogicalSource(ctx, workspace)
	if err != nil {
		return err
	}
	defer stored.Release()
	cloned, err := cloneMetadataLogicalSnapshot(ctx, stored)
	if err != nil {
		return err
	}
	defer cloned.Release()
	traceMark(ctx, "clone")
	for _, name := range []string{"issues", "comments", "activities", "notifications", "notificationDeliveries"} {
		index, _, _ := metadataLogicalField(name)
		missing, err := cloned.fields[index].isNil(ctx)
		if err != nil {
			return err
		}
		if !missing {
			return errWorkflowRunFullImage
		}
	}
	tx, err := s.db.BeginTx(ctx, s.recordTxOptions())
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if s.metadataResidency.requireCoverage {
		if err := checkRecordJournalCoverage(ctx, tx, workspace); err != nil {
			return err
		}
	}
	stamp, err := readMetadataStamp(ctx, tx, workspace)
	if err != nil {
		return err
	}
	if stamp.workspaceID != stored.Stamp().workspaceID {
		return ErrResourceAccessChanged
	}
	if stamp != stored.Stamp() || stored.behind.Load() {
		return errMutationCopyStale
	}
	if collides, err := workflowRunRecordIDExists(ctx, tx, workspace, workflowID); err != nil || collides {
		if err == nil {
			err = errWorkflowRunFullImage
		}
		return err
	}
	// The resource issue, as the full image hydrates it, beside the
	// installed metadata. Content stays in SQL: no action reads it.
	rows := s.newIssueMutationRows(tx, workspace)
	rows.rawOnly = true
	defer rows.Close()
	var preimage []byte
	selected := domain.Bootstrap{
		Issues: []domain.Issue{}, Comments: map[string][]domain.Comment{}, Activities: map[string][]domain.ActivityEvent{},
		Notifications: []domain.Notification{}, NotificationDeliveries: []domain.NotificationDelivery{},
	}
	if w.resourceType == "issue" && w.resourceID != "" {
		records, err := rows.load(ctx, []string{w.resourceID}, true)
		if errors.Is(err, errIssueMutationRowTooLarge) {
			err = errWorkflowRunFullImage
		}
		if err != nil {
			return err
		}
		if record, found := records[w.resourceID]; found {
			preimage = record.raw
			selected.Issues, err = decodeIssueSuggestionPreimages(ctx, attempt.owner, []string{w.resourceID},
				map[string][]byte{w.resourceID: record.raw}, nil)
			if err != nil {
				return err
			}
		}
	}
	source, err := boundedDiscussionEventSource(ctx, cloned, selected)
	if err != nil {
		return err
	}
	defer source.Release()
	selected = domain.Bootstrap{}
	traceMark(ctx, "discussion")
	display, err := s.refreshLegacyDisplayImage(ctx, source)
	if err != nil {
		return err
	}
	defer display.Release()
	traceMark(ctx, "display")
	var actor *domain.User
	if value, found := actorFromContext(ctx); found {
		actor = &value
	}
	prepared, err := s.prepareLegacyActorImage(ctx, display, actor)
	if err != nil {
		return err
	}
	defer prepared.Close()
	traceMark(ctx, "image")
	if err := s.yieldToInteractiveWrites(ctx); err != nil {
		return err
	}
	// Reserve numbers after the resource row. The collection index gives
	// the prepend position even when the highest number has been deleted.
	var first sql.NullInt64
	numbers := func(ctx context.Context) (int, bool, error) {
		last, err := lockIssueCreateSequence(ctx, tx, workspace, s.lockClause())
		if err != nil {
			return 0, false, err
		}
		var total int
		err = tx.QueryRowContext(ctx, `SELECT (SELECT collection_order FROM issue_records WHERE workspace_key=? ORDER BY collection_order LIMIT 1),
			COALESCE((SELECT total FROM issue_collection_counts WHERE workspace_key=?),0)`, workspace, workspace).Scan(&first, &total)
		// Recover an uninitialized sequence or one below the population.
		if err == nil && first.Valid && last < max(1, total) {
			largest, _, err := s.workflowRunLargestIssueNumber(ctx, tx, workspace, &first)
			return max(last, largest), true, err
		}
		return last, true, err
	}
	attempt.inputs, err = s.loadWorkflowRunInputs(ctx, prepared.Source(), workflowID, w.resourceType, w.resourceID, 0, numbers)
	if err != nil {
		return err
	}
	data := &attempt.inputs.data
	// The lookups read through this transaction: a second connection could
	// wait on the pool this transaction holds.
	attempt.lookups, err = newIssueEditorLookups(ctx, attempt.inputs.issueHotInputs, tx, workspace, data.Workspace.ID, domain.Issue{})
	if err != nil {
		return err
	}
	attempt.lookups.install(data)
	traceMark(ctx, "inputs")
	if err := attempt.admitCallback(ctx); err != nil {
		return err
	}
	if !registerMetadataOutputClose(ctx, attempt.Close) {
		return ErrBoundedMetadataCoverage
	}
	transferred = true
	if err := attempt.runCallback(ctx, w); err != nil {
		return err
	}
	inputs := attempt.inputs
	created := len(data.Issues) - len(inputs.before.Issues)
	if created < 0 {
		return ErrBoundedMetadataCoverage
	}
	createdIssues := data.Issues[:created]
	if created > 0 {
		ids := make([]string, 0, created)
		for _, issue := range createdIssues {
			exists, err := attempt.issueKeyTaken(ctx, tx, workspace, createdIssues, len(ids))
			if err != nil {
				return err
			}
			if exists || slices.Contains(ids, issue.ID) {
				w.occupiedNumber = max(w.occupiedNumber, issue.Number)
				return errWorkflowRunFullImage
			}
			ids = append(ids, issue.ID)
		}
	}
	patched := inputs.resourceOrdinal >= 0 && !reflect.DeepEqual(inputs.before.Issues[0], data.Issues[created])
	maintainIssues := !resourceFreeWorkflow(w.resourceType, w.resourceID) ||
		slices.ContainsFunc(inputs.before.WorkflowDefinitions, workflowMayCreateIssue)
	if !maintainIssues && (created > 0 || patched) {
		return ErrBoundedMetadataCoverage
	}
	counted, err := inputs.image(ctx)
	if err != nil {
		return err
	}
	defer counted.Release()
	traceMark(ctx, "callback-image")
	// Nothing is written before this point: yield to waiting people's writes.
	if err := s.yieldToInteractiveWrites(ctx); err != nil {
		return err
	}
	payloadRaw, previous, err := s.workflowRunEvent(ctx, w, source, counted)
	if err != nil {
		return err
	}
	// Records, in the full writer's family order: notifications, then the
	// issues (created ones first, as they lead the collection).
	writeCtx := context.WithValue(ctx, legacyContentWriteBudgetKey{}, s)
	if err := writeWorkflowRunNotifications(writeCtx, tx, workspace, data.Notifications); err != nil {
		return err
	}
	if !maintainIssues {
		traceMark(ctx, "records")
		return s.workflowRunCommit(ctx, w, attempt, tx, stored, stamp, counted, payloadRaw, previous)
	}
	largest := 0
	if created > 0 {
		if err := s.writeWorkflowRunCreatedIssues(ctx, tx, workspace, createdIssues, first); err != nil {
			return err
		}
		for _, issue := range createdIssues {
			largest = max(largest, issue.Number)
		}
	}
	if patched {
		issue, err := workflowRunPatchedIssue(ctx, attempt.owner, counted, created)
		if err != nil {
			return err
		}
		if _, err := s.writeIssueRecordBatch(ctx, tx, workspace, []domain.Issue{issue}, *data, map[string][]byte{issue.ID: preimage}); err != nil {
			return err
		}
	}
	if err := writeIssueStats(ctx, tx, workspace, nil); err != nil {
		return err
	}
	if err := writeWorkflowRunIssueTotals(ctx, tx, workspace, largest, created); err != nil {
		return err
	}
	traceMark(ctx, "records")
	return s.workflowRunCommit(ctx, w, attempt, tx, stored, stamp, counted, payloadRaw, previous)
}

func (a *workflowRunAttempt) issueKeyTaken(ctx context.Context, tx *sqlTx, workspace string, issues []domain.Issue, i int) (bool, error) {
	if offset := i % len(a.taken); offset != 0 {
		return a.taken[offset], nil
	}
	page := issues[i:min(i+len(a.taken), len(issues))]
	args, dest := make([]any, 0, 4*len(page)), make([]any, len(page))
	for j, issue := range page {
		args, dest[j] = append(args, workspace, issue.ID, workspace, issue.Identifier), &a.taken[j]
	}
	const check = `EXISTS(SELECT 1 FROM issue_records WHERE workspace_key=? AND id=?) OR EXISTS(SELECT 1 FROM issue_records WHERE workspace_key=? AND identifier=?)`
	err := tx.QueryRowContext(ctx, "SELECT "+strings.Repeat(check+",", len(page)-1)+check, args...).Scan(dest...)
	return a.taken[0], err
}

func writeWorkflowRunNotifications(ctx context.Context, tx *sqlTx, workspace string, notifications []domain.Notification) error {
	for _, notification := range notifications {
		resource := notification.IssueID
		if resource == "" {
			resource = notification.SourceID
		}
		if err := writeContentRecord(ctx, tx, workspace, "notification", resource, notification); err != nil {
			return err
		}
	}
	return nil
}

// workflowRunRecordIDExists reports whether id is the ID of a stored issue or
// of a comment, activity, notification or delivery record.
func workflowRunRecordIDExists(ctx context.Context, reader metadataRowReader, workspace, id string) (bool, error) {
	var issue, content int
	if err := reader.QueryRowContext(ctx, `SELECT COUNT(*) FROM issue_records WHERE workspace_key=? AND id=?`, workspace, id).Scan(&issue); err != nil {
		return false, err
	}
	if err := reader.QueryRowContext(ctx, `SELECT COUNT(*) FROM workspace_content_records WHERE workspace_key=? AND kind IN ('activity','comment','delivery','notification') AND id=?`, workspace, id).Scan(&content); err != nil {
		return false, err
	}
	return issue+content != 0, nil
}

// workflowRunLargestIssueNumber folds the stored issues' Number in SQL: the
// largest one, and whether any issue has one. One aggregate over the issue
// rows; no issue reaches Go.
func (s *SQLiteStore) workflowRunLargestIssueNumber(ctx context.Context, tx *sqlTx, workspace string, first *sql.NullInt64) (int, bool, error) {
	expression := `CAST(json_extract(data,'$.number') AS INTEGER)`
	switch s.dialect {
	case "mysql":
		expression = `CAST(JSON_EXTRACT(CONVERT(data USING utf8mb4),'$.number') AS SIGNED)`
	case "postgres":
		expression = `CAST(flow_utf8(data)::jsonb->>'number' AS BIGINT)`
	}
	var largest sql.NullInt64
	if err := tx.QueryRowContext(ctx, `SELECT MAX(`+expression+`),MIN(collection_order) FROM issue_records WHERE workspace_key=?`, workspace).Scan(&largest, first); err != nil {
		return 0, false, err
	}
	return int(largest.Int64), largest.Valid, nil
}

// workflowRunPatchedIssue decodes the resource issue's postimage: the
// displayed issue with the callback's changes.
func workflowRunPatchedIssue(ctx context.Context, owner *ResourceRead, image *metadataLogicalSource, ordinal int) (domain.Issue, error) {
	index, _, _ := metadataLogicalField("issues")
	var issue domain.Issue
	found := false
	err := image.fields[index].Children(ctx, func(key reflect.Value, node metadataLogicalNode) error {
		if int(key.Int()) != ordinal {
			return nil
		}
		if node.cost > (uint64(metadataWorkBytes())-(64<<10))/4 {
			return ErrMetadataWorkBudget
		}
		if err := owner.reserve(ctx, node.cost*4+64<<10); err != nil {
			return err
		}
		value, err := node.Value(ctx, metadataWorkBytes())
		if err != nil {
			return err
		}
		issue, found = value.Interface().(domain.Issue), true
		return ErrMetadataIterationDone
	})
	if err != nil && !errors.Is(err, ErrMetadataIterationDone) {
		return domain.Issue{}, err
	}
	if !found {
		return domain.Issue{}, fmt.Errorf("%w: workflow resource issue missing from its postimage", ErrBoundedMetadataCoverage)
	}
	return issue, nil
}

// writeWorkflowRunCreatedIssues inserts the issues a run created ahead of the
// collection, where the full writer orders them: just before the first stored
// issue, or from zero in an empty collection.
func (s *SQLiteStore) writeWorkflowRunCreatedIssues(ctx context.Context, tx *sqlTx, workspace string, issues []domain.Issue, first sql.NullInt64) error {
	orders := make(map[string]int, len(issues))
	deltas := map[issueStatsKey]int64{}
	for at, issue := range issues {
		orders[issue.ID] = at
		if first.Valid {
			orders[issue.ID] = int(first.Int64) - len(issues) + at
		}
		addIssueStats(deltas, issueStatsOf(issue), 1)
	}
	if err := writeIssueStats(ctx, tx, workspace, deltas); err != nil {
		return err
	}
	return s.insertIssueRecordBatch(ctx, tx, workspace, issues, false, orders)
}

// Queue the collection delta at commit, after the issue and policy locks.
func writeWorkflowRunIssueTotals(ctx context.Context, tx *sqlTx, workspace string, largest, created int) error {
	if _, err := tx.ExecContext(ctx, `INSERT INTO issue_records_migrations(workspace_key,migrated_at) VALUES(?,?) ON CONFLICT DO NOTHING`, workspace, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		return err
	}
	counts := tx.pendingIssueCounts(ctx)
	counts.totals = append(counts.totals, func() error {
		var total int
		err := tx.QueryRowContext(ctx, `SELECT total FROM issue_collection_counts WHERE workspace_key=?`, workspace).Scan(&total)
		if err == nil {
			_, err = tx.ExecContext(ctx, `INSERT INTO issue_collection_counts(workspace_key,total) VALUES(?,?) ON CONFLICT(workspace_key) DO UPDATE SET total=issue_collection_counts.total+excluded.total`, workspace, created)
			return err
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM issue_records WHERE workspace_key=?`, workspace).Scan(&total); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO issue_collection_counts(workspace_key,total) VALUES(?,?) ON CONFLICT(workspace_key) DO UPDATE SET total=excluded.total`, workspace, total)
		return err
	})
	if largest == 0 {
		return nil
	}
	return writeIssueNumber(ctx, tx, workspace, largest)
}
