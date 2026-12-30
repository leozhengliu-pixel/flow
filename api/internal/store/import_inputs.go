package store

import (
	"cmp"
	"context"
	"encoding/json"
	"maps"
	"slices"
	"time"

	"flow/api/internal/domain"
)

func (s *SQLiteStore) ImportWriteLimits() (transactionBytes, searchChars int) {
	return s.db.maxTransactionBytes, s.db.searchMaxChars
}

// MinimumImportIssueBytes counts the mandatory columns with the shortest
// timestamps, empty display fields and no optional mappings. The caller adds
// title, description and capped search text. Leave shared work out entirely.
func MinimumImportIssueBytes(team, owner, job string) int {
	actor := domain.User{ID: owner, Active: true, EmailVerified: true}
	issue := domain.Issue{ID: "issue_1", Identifier: "-1", Team: domain.Team{ID: team}, Creator: actor,
		Assignee: &domain.User{Active: true, EmailVerified: true}, SubscriberIDs: []string{owner}}
	values, err := issueRecordValues("", issue)
	if err != nil {
		return 0
	}
	// The activity batch charges the same statement text as point writes.
	activity, err := contentRecordRowFor("", "activity", issue.ID, domain.ActivityEvent{
		ID: "activity_", Type: "issue.imported", Actor: actor, Metadata: domain.ActivityMetadata{"importId": job},
	})
	if err != nil {
		return 0
	}
	history, err := contentRecordRowFor("", issueFieldHistoryKind, issue.ID, nextIssueFieldHistory(issue.ID, issue.UpdatedAt, 0, 1, nil))
	if err != nil {
		return 0
	}
	return statementWriteBytes(issueRecordValuesSQL, values) +
		statementWriteBytes(contentRecordTuple, history.args()) +
		statementWriteBytes(contentRecordUpsertPrefix+contentRecordTuple+contentRecordUpsertSuffix, activity.args()) +
		statementWriteBytes(issueActorUpsertPrefix+issueActorTuple+issueActorUpsertSuffix+activityCycleDelete, []any{issue.ID, owner, activity.actorAt})
}

type importInput struct {
	ID        string              `json:"id"`
	Rows      []map[string]string `json:"rows,omitempty"`
	Bundle    json.RawMessage     `json:"bundle,omitempty"`
	CreatedAt time.Time           `json:"createdAt"`
}

// Uploaded source files must not ride along in every workspace JSON update.
func compactImportInputs(data domain.Bootstrap) domain.Bootstrap {
	data.ImportJobs = slices.Clone(data.ImportJobs)
	for i := range data.ImportJobs {
		data.ImportJobs[i].Rows = nil
	}
	data.MigrationJobs = slices.Clone(data.MigrationJobs)
	for i := range data.MigrationJobs {
		data.MigrationJobs[i].Bundle = nil
	}
	return data
}

func writeImportInputs(ctx context.Context, tx *sqlTx, workspace string, data domain.Bootstrap) error {
	if scoped, _ := ctx.Value(scopedMetadataWriteKey{}).(bool); scoped {
		if selected, ok := ctx.Value(scopedMetadataImportInputsKey{}).(scopedMetadataImportInputs); ok {
			return writeScopedImportInputs(ctx, tx, workspace, *selected.data, selected.scope)
		}
		scope, ok := metadataRecordScopeFromContext(ctx)
		if !ok {
			return ErrMetadataRecordQuery
		}
		return writeScopedImportInputs(ctx, tx, workspace, data, scope)
	}
	type input struct {
		kind  string
		value importInput
	}
	items := []input{}
	for _, job := range data.ImportJobs {
		if job.Status == "completed" {
			continue
		}
		items = append(items, input{"import_input", importInput{ID: job.ID, Rows: job.Rows, CreatedAt: job.CreatedAt}})
	}
	for _, job := range data.MigrationJobs {
		items = append(items, input{"migration_input", importInput{ID: job.ID, Bundle: job.Bundle, CreatedAt: job.CreatedAt}})
	}
	keys := map[string]bool{}
	for _, item := range items {
		keys[item.kind+":"+item.value.ID] = true
		if item.value.Rows != nil || item.value.Bundle != nil {
			if err := writeContentRecord(ctx, tx, workspace, item.kind, item.value.ID, item.value); err != nil {
				return err
			}
		}
	}
	rows, err := tx.QueryContext(ctx, `SELECT kind,id FROM workspace_content_records WHERE workspace_key=? AND kind IN ('import_input','migration_input')`, workspace)
	if err != nil {
		return err
	}
	removed := [][2]string{}
	for rows.Next() {
		var kind, id string
		if err := rows.Scan(&kind, &id); err != nil {
			rows.Close()
			return err
		}
		if !keys[kind+":"+id] {
			removed = append(removed, [2]string{kind, id})
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, item := range removed {
		if _, err := tx.ExecContext(ctx, `DELETE FROM workspace_content_records WHERE workspace_key=? AND kind=? AND id=?`, workspace, item[0], item[1]); err != nil {
			return err
		}
	}
	return nil
}

func (s *SQLiteStore) hydrateImportInputs(ctx context.Context, workspace string, data *domain.Bootstrap) error {
	for _, kind := range []string{"import_input", "migration_input"} {
		values, err := readContentRecords[importInput](ctx, s, workspace, kind, nil)
		if err != nil {
			return err
		}
		if kind == "import_input" {
			for i := range data.ImportJobs {
				job := &data.ImportJobs[i]
				if job.Rows == nil && job.Status != "completed" {
					if input := values[job.ID]; len(input) > 0 {
						job.Rows = input[0].Rows
					}
				}
			}
		} else {
			for i := range data.MigrationJobs {
				job := &data.MigrationJobs[i]
				if job.Bundle == nil {
					if input := values[job.ID]; len(input) > 0 {
						job.Bundle = input[0].Bundle
					}
				}
			}
		}
	}
	return nil
}

type importRecoveryKey struct{}
type importRetry struct{ last, due time.Time }

// ImportRecoveryCursor keeps new imports for the next sweep, so earlier
// attempts are checked again even when the workspace keeps adding jobs.
type ImportRecoveryCursor struct {
	after, through string
	sweepStart     time.Time
	retries        map[[2]string]importRetry
}

func (c *ImportRecoveryCursor) Due(before time.Time) bool {
	for _, retry := range c.retries {
		if !before.Before(retry.due) {
			return true
		}
	}
	return c.through != "" || len(c.retries) == 0
}

// FailInterruptedImport leaves one expired import ready for manual retry.
// Advance past the selected job even if its refresh or write fails. A nil
// cursor starts a new sweep at the beginning of the workspace's history.
func (s *SQLiteStore) FailInterruptedImport(ctx context.Context, workspace string, before time.Time, cursor *ImportRecoveryCursor) (*ImportRecoveryCursor, error) {
	cursor = cmp.Or(cursor, &ImportRecoveryCursor{})
	stamp := s.jsonText("j.data", "updatedAt")
	var upper, bound, id, started string
	next := &ImportRecoveryCursor{sweepStart: cursor.sweepStart}
	through, dest := cursor.through, []any{&id, &started}
	args := []any{formatStoredTime(before)}
	if through == "" {
		next.sweepStart = before
		// Read the last key in the first page's snapshot.
		upper = ", (SELECT MAX(record_key) FROM workspace_metadata_records WHERE workspace_key=? AND field='importJobs')"
		args = append(args, workspace, workspace)
		dest = append(dest, &through)
	} else {
		bound = " AND j.record_key>? AND j.record_key<=?"
		args = append(args, workspace, cursor.after, through)
	}
	rows, err := s.db.QueryContext(ctx, `SELECT j.record_key,
		CASE WHEN `+s.jsonText("j.data", "status")+`='running' AND `+s.timestampTextKey(stamp)+`<=?
		THEN `+stamp+` ELSE '' END`+upper+`
		FROM workspace_metadata_records j JOIN workspace_states w ON w.workspace_key=j.workspace_key
		WHERE j.workspace_key=? AND j.field='importJobs'`+bound+`
		AND `+s.jsonText("w.data", "workspace.deletionRequestedAt")+` IS NULL
		ORDER BY j.record_key LIMIT 64`, args...)
	if err != nil {
		return cursor, err
	}
	for n := 1; rows.Next(); n++ {
		if err := rows.Scan(dest...); err != nil {
			rows.Close()
			return cursor, err
		}
		if before.Before(cursor.retries[[2]string{id, started}].due) {
			started = ""
		}
		if (started != "" || n == 64) && id != through {
			next.after, next.through = id, through
			break
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return cursor, err
	}
	next.retries = maps.Collect(maps.All(cursor.retries))
	if started != "" {
		if err = s.RefreshMetadataRecord(ctx, workspace, "importJobs", id); err == nil {
			ctx = context.WithValue(ctx, importRecoveryKey{}, started)
			scope := MetadataRecordScope{Write: []RecordKey{{Kind: "importJobs", ID: id}}}
			err = s.MutateWorkspaceScoped(ctx, workspace, "import.failed", id, nil, scope, func(data *domain.Bootstrap) error {
				for i := range data.ImportJobs {
					job := &data.ImportJobs[i]
					if job.ID == id && job.Status == "running" && !job.UpdatedAt.After(before) {
						job.Status, job.Error, job.UpdatedAt = "failed", "Import was interrupted. Please retry.", time.Now().UTC()
						return nil
					}
				}
				return ErrNoMutation
			})
		}
		k := [2]string{id, started}
		delete(next.retries, k)
		if err != nil {
			retry := cursor.retries[k]
			delay := min(time.Hour, max(2*time.Minute, 2*retry.due.Sub(retry.last)))
			next.retries[k] = importRetry{before, before.Add(delay)}
		}
	}
	if next.through == "" {
		// A retry that came due after its page was read still needs a pass.
		maps.DeleteFunc(next.retries, func(_ [2]string, r importRetry) bool { return !r.due.After(next.sweepStart) })
		if len(next.retries) == 0 {
			return nil, nil
		}
	}
	return next, err
}
