package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"time"

	"flow/api/internal/domain"
)

const maxProjectProgressRewriteBytes = 16 << 20

type projectProgressRecord struct{ workspace, id string }

type ProjectProgressMaintenanceReport struct {
	Examined  int `json:"examined"`
	Converted int `json:"converted"`
	Deferred  int `json:"deferred"`
}

func (s *SQLiteStore) ProjectProgressCompactionEnabled() bool {
	return s.db.projectProgressCompaction
}

// CompactProjectProgress walks project rows in key order. A committed compact
// marker is the durable checkpoint, so a restart skips converted rows.
func (s *SQLiteStore) CompactProjectProgress(ctx context.Context, progress func(ProjectProgressMaintenanceReport)) error {
	if !s.ProjectProgressCompactionEnabled() {
		return nil
	}
	_, err := s.walkProjectProgressMaintenance(ctx, false, false, 250*time.Millisecond, progress)
	return err
}

// UnpackProjectProgress runs against a stopped installation under the startup
// lock. Disabling compaction first keeps the replacement safe on restart.
func UnpackProjectProgress(ctx context.Context, config DatabaseConfig, check bool, progress func(ProjectProgressMaintenanceReport)) (report ProjectProgressMaintenanceReport, err error) {
	if config.ProjectProgressCompaction && !check {
		return report, errors.New("disable project progress compaction before unpacking")
	}
	err = withDocumentMaintenanceDatabase(ctx, config, "project progress unpack", func(s *SQLiteStore) error {
		if !check {
			if err := s.configureDocumentUnpackJournal(ctx); err != nil {
				return err
			}
		}
		// The offline pool does not run migrations. Older installations
		// have no split table. Newer ones must use the normal phase gate.
		applied, err := s.migrationApplied(ctx, projectSplitSchemaVersion)
		if err != nil {
			return err
		}
		if applied {
			s.db.store = s
			if err := s.detectProjectSplitReads(ctx); err != nil {
				return err
			}
		}
		report, err = s.walkProjectProgressMaintenance(ctx, true, check, 0, progress)
		return errors.Join(err, s.unpackInlineProjectProgress(ctx, check, &report))
	})
	return report, err
}

func (s *SQLiteStore) nextProjectProgressRecord(ctx context.Context, after projectProgressRecord, unpack bool) (projectProgressRecord, error) {
	marker := s.jsonText("data", "_flowProgressCompact")
	condition := ` AND ` + marker + ` IS NULL AND ` + firstProjectProgressSampleSQL(s.dialect) + ` IS NOT NULL`
	if unpack {
		condition = ` AND ` + marker + ` IS NOT NULL`
	}
	if s.db.projectSplitReads.Load() {
		split := s.jsonText("data", projectSplitCompactKey)
		condition = " AND ((" + split + " IS NULL" + condition + ") OR (" + split + " IS NOT NULL AND " + s.compactProgressFilter(unpack, false) + "))"
	}
	var next projectProgressRecord
	err := s.db.QueryRowContext(ctx, `SELECT workspace_key,record_key FROM workspace_metadata_records WHERE field=? AND (workspace_key>? OR (workspace_key=? AND record_key>?))`+
		condition+` ORDER BY workspace_key,record_key LIMIT 1`, "projects", after.workspace, after.workspace, after.id).Scan(&next.workspace, &next.id)
	return next, err
}

func (s *SQLiteStore) walkProjectProgressMaintenance(ctx context.Context, unpack, check bool, pace time.Duration, progress func(ProjectProgressMaintenanceReport)) (report ProjectProgressMaintenanceReport, err error) {
	var after projectProgressRecord
	if progress != nil {
		defer func() { progress(report) }()
	}
	var lastError error
	for {
		next, err := s.nextProjectProgressRecord(ctx, after, unpack)
		if errors.Is(err, sql.ErrNoRows) {
			return report, lastError
		}
		if err != nil {
			return report, err
		}
		after = next
		report.Examined++
		if !check {
			changed, err := s.rewriteProjectProgress(ctx, next, unpack)
			if err != nil {
				report.Deferred++
				lastError = err
			} else if changed {
				report.Converted++
			}
		}
		if progress != nil && report.Examined%100 == 0 {
			progress(report)
		}
		if pace > 0 {
			select {
			case <-ctx.Done():
				return report, ctx.Err()
			case <-time.After(pace):
			}
		}
	}
}

func (s *SQLiteStore) rewriteProjectProgress(ctx context.Context, record projectProgressRecord, unpack bool) (bool, error) {
	tx, err := s.db.BeginTx(ctx, s.recordTxOptions())
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	owner := &ResourceRead{store: s}
	defer owner.Close()
	length := owner.byteLength("data")
	where := ` FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND record_key=?`
	args := []any{record.workspace, "projects", record.id}
	lock := ""
	if s.dialect != "sqlite" {
		lock = " FOR UPDATE"
	}
	var size int
	err = tx.QueryRowContext(ctx, `SELECT `+length+where+lock, args...).Scan(&size)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if size < 0 || size > maxProjectProgressRewriteBytes {
		return false, ErrMetadataWorkBudget
	}
	if err := owner.reserve(ctx, uint64(size)*8+2<<20); err != nil {
		return false, err
	}
	var raw []byte
	if err := tx.QueryRowContext(ctx, `SELECT data`+where+lock, args...).Scan(&raw); err != nil {
		return false, err
	}
	var object map[string]json.RawMessage
	if err := unmarshalMetadataRecord(raw, &object); err != nil {
		return false, err
	}
	var before *domain.Project
	if s.db.store != nil {
		dual, err := tx.pinProjectWriter(ctx, record.workspace)
		if err != nil {
			return false, err
		}
		if tx.projectSplit.phase >= projectSplitCompact {
			if object[projectSplitCompactKey] != nil || tx.projectSplit.phase == projectSplitComplete {
				return s.rewriteCompactProgress(ctx, tx, owner, record, raw, unpack)
			}
			var ranges splitProgressRanges
			var prior domain.Project
			input := bytes.NewReader(raw)
			if err := scanProgressFields(ctx, owner, input, int64(len(raw)), &prior, &ranges); err != nil {
				return false, err
			}
			if err := ranges.target.read(ctx, tx, owner, record.workspace, record.id, input, int64(len(raw)), &prior, tx.projectSplit.phase); err != nil {
				return false, err
			}
			if err := ranges.target.validate(ctx, tx, tx.projectSplit.id, record.id, &prior); err != nil {
				return false, err
			}
		} else if object[projectSplitCompactKey] != nil {
			return false, errProjectSplitMismatch
		}
		if dual {
			before, err = maintenanceProgressImage(ctx, owner, record.id, object)
			if err != nil {
				return false, err
			}
		}
	}
	changed, err := rewriteProgressObject(ctx, owner, object, unpack)
	if err != nil || !changed {
		return false, err
	}
	encoded, err := marshalMetadataRecord(object)
	if err != nil {
		return false, err
	}
	// Progress leaves the catalog and search projections as they were.
	if _, err := tx.ExecContext(ctx, `UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field=? AND record_key=?`, append([]any{encoded}, args...)...); err != nil {
		return false, err
	}
	tx.metadataWritten = true
	if before != nil {
		after, err := maintenanceProgressImage(ctx, owner, record.id, object)
		if err != nil {
			return false, err
		}
		if err := s.writeProjectSplitProgress(ctx, tx, record.workspace, before, after); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	if s.db.projectProgressCompaction {
		s.dropMetadataCache(ctx, record.workspace)
	}
	return true, nil
}

// Decode just the values changed by maintenance, including explicit [] on
// older rows. The caller already owns the raw object and its description.
func maintenanceProgressImage(ctx context.Context, owner *ResourceRead, id string, object map[string]json.RawMessage) (*domain.Project, error) {
	p := &domain.Project{}
	for _, field := range [...]struct {
		key string
		dst any
	}{
		{"id", &p.ID}, {"descriptionOmitted", &p.DescriptionOmitted},
		{"_flowProgressCompact", &p.ProgressHistoryCompact},
		{"issueCountHistory", &p.IssueCountHistory}, {"scopeHistory", &p.ScopeHistory},
		{"completedScopeHistory", &p.CompletedScopeHistory}, {"inProgressScopeHistory", &p.InProgressScopeHistory},
		{"progressHistory", &p.ProgressHistory},
	} {
		raw := object[field.key]
		if raw == nil {
			continue
		}
		cost, err := metadataAggregatePayloadJSONWork(ctx, raw)
		if err != nil {
			return nil, err
		}
		if err := owner.reserve(ctx, cost+4096); err != nil {
			return nil, err
		}
		if err := unmarshalMetadataRecord(raw, field.dst); err != nil {
			return nil, err
		}
	}
	if p.ID != id || p.DescriptionOmitted {
		return nil, errProjectSplitProgress
	}
	return p, nil
}

func rewriteProgressObject(ctx context.Context, owner *ResourceRead, object map[string]json.RawMessage, unpack bool) (bool, error) {
	var project domain.Project
	if raw := object["_flowProgressCompact"]; raw != nil {
		if err := unmarshalMetadataRecord(raw, &project.ProgressHistoryCompact); err != nil {
			return false, err
		}
	}
	if raw := object["progressHistory"]; raw != nil {
		if err := unmarshalMetadataRecord(raw, &project.ProgressHistory); err != nil {
			return false, err
		}
	}
	if changed, err := rewriteStoredProgress(ctx, owner, &project, unpack); err != nil || !changed {
		return false, err
	}
	delete(object, "_flowProgressCompact")
	if project.ProgressHistoryCompact {
		object["_flowProgressCompact"] = json.RawMessage("true")
	}
	for i, points := range [...][]domain.ProjectProgressHistoryPoint{project.IssueCountHistory, project.ScopeHistory, project.CompletedScopeHistory, project.InProgressScopeHistory, project.ProgressHistory} {
		field := projectProgressJSONFields[i]
		delete(object, field)
		if len(points) > 0 {
			value, err := json.Marshal(points)
			if err != nil {
				return false, err
			}
			object[field] = value
		}
	}
	return true, nil
}

func rewriteStoredProgress(ctx context.Context, owner *ResourceRead, project *domain.Project, unpack bool) (bool, error) {
	if !unpack {
		return compactStoredProgress(project), nil
	}
	if !project.ProgressHistoryCompact {
		return false, nil
	}
	if len(project.ProgressHistory) == 0 {
		return false, ErrMetadataRecordQuery
	}
	start, end := project.ProgressHistory[0].Date, project.ProgressHistory[len(project.ProgressHistory)-1].Date
	weeks := (end.Unix()-start.Unix())/(7*86400) + 2
	if weeks < 1 || weeks > maxProjectProgressRewriteBytes/512 {
		return false, ErrMetadataWorkBudget
	}
	if err := owner.reserve(ctx, uint64(weeks)*2048); err != nil {
		return false, err
	}
	return unpackStoredProgress(project), nil
}

// Inline projects are rare (for example, duplicate IDs in an imported root).
// They can also result from a record-backed collection changing shape. Scan
// them during rollback so the check covers both possible storage locations.
func (s *SQLiteStore) unpackInlineProjectProgress(ctx context.Context, check bool, report *ProjectProgressMaintenanceReport) error {
	contains := `INSTR(data,?)>0`
	if s.dialect == "postgres" {
		contains = `POSITION(? IN data)>0`
	}
	for after := ""; ; {
		var workspace string
		err := s.db.QueryRowContext(ctx, `SELECT workspace_key FROM workspace_states WHERE workspace_key>? AND `+contains+` ORDER BY workspace_key LIMIT 1`, after, []byte(`"_flowProgressCompact"`)).Scan(&workspace)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		after = workspace
		if err := s.unpackInlineProgressWorkspace(ctx, workspace, check, report); err != nil {
			report.Deferred++
			return err
		}
	}
}

func (s *SQLiteStore) unpackInlineProgressWorkspace(ctx context.Context, workspace string, check bool, report *ProjectProgressMaintenanceReport) error {
	tx, err := s.db.BeginTx(ctx, s.recordTxOptions())
	if err != nil {
		return err
	}
	defer tx.Rollback()
	owner := &ResourceRead{store: s}
	defer owner.Close()
	if check {
		return owner.visitInlineProgressProjects(ctx, tx, workspace, func(input io.ReaderAt, size int64) error {
			return progressRecordScanner(ctx, input, metadataCollectionRange{size: size}).object(func(key, value metadataCollectionRange) error {
				if key.size > 256 {
					return nil
				}
				var name string
				if err := decodeProgressJSONPart(input, key, &name); err != nil {
					return err
				}
				if name == "_flowProgressCompact" {
					report.Examined++
				}
				return nil
			}, 0)
		})
	}
	var size int
	if err := tx.QueryRowContext(ctx, `SELECT `+owner.byteLength("data")+` FROM workspace_states WHERE workspace_key=?`, workspace).Scan(&size); err != nil {
		return err
	}
	if size > maxProjectProgressRewriteBytes {
		return ErrMetadataWorkBudget
	}
	if err := owner.reserve(ctx, uint64(size)*8+2<<20); err != nil {
		return err
	}
	var raw []byte
	if err := tx.QueryRowContext(ctx, `SELECT data FROM workspace_states WHERE workspace_key=?`, workspace).Scan(&raw); err != nil {
		return err
	}
	var root map[string]json.RawMessage
	if err := unmarshalMetadataRecord(raw, &root); err != nil {
		return err
	}
	if root["projects"] == nil {
		return nil
	}
	var projects []map[string]json.RawMessage
	if err := unmarshalMetadataRecord(root["projects"], &projects); err != nil {
		return err
	}
	converted := 0
	for _, project := range projects {
		if project["_flowProgressCompact"] == nil {
			continue
		}
		report.Examined++
		changed, err := rewriteProgressObject(ctx, owner, project, true)
		if err != nil {
			return err
		}
		if changed {
			converted++
		}
	}
	if converted == 0 {
		return nil
	}
	if s.db.store != nil {
		dual, err := tx.projectSplitDualWrite(ctx, workspace)
		if err != nil {
			return err
		}
		if dual {
			return ErrMetadataFieldInline
		}
	}
	root["projects"], err = marshalMetadataRecord(projects)
	if err != nil {
		return err
	}
	encoded, err := marshalMetadataRecord(root)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE workspace_states SET data=? WHERE workspace_key=?`, encoded, workspace); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	report.Converted += converted
	return nil
}
