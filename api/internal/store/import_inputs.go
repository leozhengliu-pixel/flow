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

func (s *SQLiteStore) RunningImportWorkspaces(ctx context.Context, running map[string]*ImportRecoveryCursor) error {
	for after := ""; ; {
		page, err := queryStrings(ctx, s.db, `SELECT w.workspace_key FROM workspace_states w WHERE w.workspace_key>? AND EXISTS (
			SELECT 1 FROM workspace_metadata_records j WHERE j.workspace_key=w.workspace_key AND j.field='importJobs'
			AND `+s.jsonText("j.data", "status")+`='running') ORDER BY w.workspace_key LIMIT 64`, after)
		for _, after = range page {
			running[after] = nil
		}
		if err != nil || len(page) < 64 {
			return err
		}
	}
}

type importRecoveryKey struct{}
type importRetry struct{ last, due time.Time }

// ImportRecoveryCursor keeps new imports for the next sweep, so earlier
// attempts are checked again even when the workspace keeps adding jobs.
type ImportRecoveryCursor struct {
	after, through string
	retries        map[[2]string]importRetry
}

// FailInterruptedImport leaves one expired import ready for manual retry.
// Advance past the selected job even if its refresh or write fails. A nil
// cursor starts a new sweep at the beginning of the workspace's history.
func (s *SQLiteStore) FailInterruptedImport(ctx context.Context, workspace string, before time.Time, cursor *ImportRecoveryCursor) (*ImportRecoveryCursor, error) {
	cursor = cmp.Or(cursor, &ImportRecoveryCursor{})
	stamp := s.jsonText("j.data", "updatedAt")
	var upper, bound, through string
	args := []any{formatStoredTime(before)}
	if cursor.through == "" {
		// Read the last key in the first page's snapshot.
		upper = ", (SELECT MAX(record_key) FROM workspace_metadata_records WHERE workspace_key=? AND field='importJobs')"
		args = append(args, workspace, workspace)
	} else {
		through = cursor.through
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
	var id, started string
	var next *ImportRecoveryCursor
	dest := []any{&id, &started}
	if cursor.through == "" {
		dest = append(dest, &through)
	}
	for n := 1; rows.Next(); n++ {
		if started != "" {
			// Another row follows the selected job. Resume there next time.
			next = &ImportRecoveryCursor{after: id, through: through}
			break
		}
		if err := rows.Scan(dest...); err != nil {
			rows.Close()
			return cursor, err
		}
		if before.Before(cursor.retries[[2]string{id, started}].due) {
			started = ""
		}
		if n == 64 && id != through {
			next = &ImportRecoveryCursor{after: id, through: through}
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return cursor, err
	}
	if next != nil || started != "" || len(cursor.retries) != 0 {
		next = cmp.Or(next, &ImportRecoveryCursor{})
		next.retries = maps.Collect(maps.All(cursor.retries))
		maps.DeleteFunc(next.retries, func(_ [2]string, r importRetry) bool { return before.Sub(r.due) >= time.Hour })
	}
	if started == "" {
		return next, nil
	}
	retry := cursor.retries[[2]string{id, started}]
	delay := min(time.Hour, max(2*time.Minute, 2*retry.due.Sub(retry.last)))
	next.retries[[2]string{id, started}] = importRetry{before, before.Add(delay)}
	if err := s.RefreshMetadataRecord(ctx, workspace, "importJobs", id); err != nil {
		return next, err
	}
	ctx = context.WithValue(ctx, importRecoveryKey{}, started)
	scope := MetadataRecordScope{Write: []RecordKey{{Kind: "importJobs", ID: id}}}
	return next, s.MutateWorkspaceScoped(ctx, workspace, "import.failed", id, nil, scope, func(data *domain.Bootstrap) error {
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
