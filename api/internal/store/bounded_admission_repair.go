package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"
	"time"

	"flow/api/internal/telemetry"
)

// Startup preparation checks the catalog per collection (every checkpoint
// complete) and the record journal (no coverage walk or dirty key pending).
// Admission (validateResidentBackfill) also checks rows: every canonical row
// has a live record version and a catalog row, and the catalog has no row
// without a canonical one. A writer outside the journal can leave rows that
// pass the first checks and fail the second (#333): a canonical record with
// neither a version nor a catalog row, catalog rows for records it deleted, a
// record it re-created after a journaled delete (a tombstone version).
//
// When admission refuses a workspace for coverage, startup audits every
// workspace with admission's own check, one short read transaction each, and
// repairs those it refuses: it drains the workspace's journal gap, queues the
// re-created records as old-writer journal keys so journal repair revives
// them as a journaled write would, then revisits each collection whose rows
// drifted with the catalog pass that
// metadata-prepare runs (catalogRevisit). The revisit's bounded,
// checkpointed batches project missing catalog rows, seed missing record
// versions and prune orphan catalog rows. Startup then admits again.
//
// A writer that keeps changing the workspace can drift it again between the
// repair and the next admission, so the rounds are bounded and startup then
// fails with the reason. The audit runs only here and on a whole-store reload
// that admission already refused; ordinary reads never run it (#331).

// admissionDriftRepairRounds bounds the repair and re-admission rounds.
const admissionDriftRepairRounds = 3

// admissionDriftReport counts what one repair round changed.
type admissionDriftReport struct {
	// Workspaces is the number of workspaces admission's check refused,
	// Journal the journal repairs run for them, Revived the canonical
	// records revived from a tombstone version, Collections the
	// collections revisited.
	Workspaces, Journal, Revived, Collections int
}

// admissionDriftRepairHookForTesting runs after each repair round.
var admissionDriftRepairHookForTesting atomic.Pointer[func(s *SQLiteStore, round int, report admissionDriftReport)]

// admitStartupWorkspaces admits every workspace and, when admission refuses
// one for coverage, repairs the drift and admits again.
func (s *SQLiteStore) admitStartupWorkspaces(ctx context.Context) error {
	for round := 1; ; round++ {
		err := s.loadResidentWorkspaces(ctx)
		if err == nil || ctx.Err() != nil || !errors.Is(err, ErrBoundedMetadataCoverage) || !s.metadataResidency.requireCoverage {
			return err
		}
		if round > admissionDriftRepairRounds {
			return fmt.Errorf("%w (still refused after %d catalog and record version repair rounds; a writer outside the record journal may still be changing it)", err, admissionDriftRepairRounds)
		}
		report, repairErr := s.repairAdmissionDrift(ctx, round)
		if repairErr != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("repair catalog and record version drift: %w (admission: %w)", repairErr, err)
		}
		if report.Workspaces == 0 {
			// Every workspace passes the row audit: the refusal has another
			// cause the repair cannot address.
			return err
		}
	}
}

// repairAdmissionDrift audits every workspace with admission's check and
// repairs those it refuses. Memory is one page of workspace keys and one
// workspace's collection names.
func (s *SQLiteStore) repairAdmissionDrift(ctx context.Context, round int) (report admissionDriftReport, err error) {
	began := time.Now()
	err = telemetry.RunStartupPhase(ctx, telemetry.StartupMetadataCatalog, func() error {
		after, started := "", false
		for {
			query, args := `SELECT workspace_key,workspace_id FROM workspace_states`, []any{}
			if started {
				query += ` WHERE workspace_key>?`
				args = append(args, after)
			}
			rows, err := s.db.QueryContext(ctx, query+` ORDER BY workspace_key LIMIT 128`, args...)
			if err != nil {
				return err
			}
			type workspaceRow struct{ key, id string }
			page := []workspaceRow{}
			for rows.Next() {
				var row workspaceRow
				if err := rows.Scan(&row.key, &row.id); err != nil {
					rows.Close()
					return err
				}
				page = append(page, row)
			}
			if err := errors.Join(rows.Err(), rows.Close()); err != nil {
				return err
			}
			if len(page) == 0 {
				return nil
			}
			for _, row := range page {
				if err := s.repairWorkspaceDrift(ctx, row.key, row.id, &report); err != nil {
					return fmt.Errorf("workspace %q: %w", row.key, err)
				}
			}
			after, started = page[len(page)-1].key, true
		}
	})
	if err != nil || report.Workspaces != 0 {
		slog.Warn("bounded metadata: repaired catalog and record version drift before admission",
			"round", round, "workspaces", report.Workspaces, "journal_repaired", report.Journal, "records_revived", report.Revived,
			"collections_revisited", report.Collections, "duration_ms", time.Since(began).Milliseconds(), "ok", err == nil)
	}
	if err == nil {
		if hook := admissionDriftRepairHookForTesting.Load(); hook != nil {
			(*hook)(s, round, report)
		}
	}
	return report, err
}

// repairWorkspaceDrift repairs one workspace that admission's check refuses.
func (s *SQLiteStore) repairWorkspaceDrift(ctx context.Context, workspace, workspaceID string, report *admissionDriftReport) error {
	refused, journalGap, err := s.auditAdmission(ctx, workspace)
	if err != nil || !refused {
		return err
	}
	report.Workspaces++
	if journalGap {
		if err := s.repairRecordJournalWorkspace(ctx, workspaceID); err != nil {
			return fmt.Errorf("record journal repair: %w", err)
		}
		report.Journal++
	}
	tx, err := s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
	if err != nil {
		return err
	}
	fields, err := residentDriftCollections(ctx, tx, workspace)
	if rollbackErr := tx.Rollback(); err == nil && rollbackErr != nil && !errors.Is(rollbackErr, sql.ErrTxDone) {
		err = rollbackErr
	}
	if err != nil {
		return err
	}
	revived, err := s.queueTombstonedRecords(ctx, workspace, fields)
	if err != nil {
		return err
	}
	if revived > 0 {
		// Journal repair revives each queued key (reviveCanonicalRecord):
		// version+1, deleted=0, its catalog row and a published change.
		if err := s.repairRecordJournalWorkspace(ctx, workspaceID); err != nil {
			return fmt.Errorf("record journal repair of re-created records: %w", err)
		}
		report.Journal++
		report.Revived += revived
	}
	for _, field := range fields {
		_, complete, err := s.completeMetadataCatalogCollection(ctx, workspace, field, catalogRevisit)
		if err == nil && !complete {
			err = ErrBoundedMetadataCoverage
		}
		if err != nil {
			return fmt.Errorf("catalog revisit of %q: %w", field, err)
		}
		report.Collections++
	}
	return nil
}

// auditAdmission runs admission's check on workspace in its own read
// snapshot. journalGap reports whether the journal part refused it.
func (s *SQLiteStore) auditAdmission(ctx context.Context, workspace string) (refused, journalGap bool, err error) {
	tx, err := s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
	if err != nil {
		return false, false, err
	}
	defer tx.Rollback()
	audit := s.validateResidentBackfill(ctx, tx, workspace)
	if audit == nil {
		return false, false, nil
	}
	if !errors.Is(audit, ErrBoundedMetadataCoverage) {
		return false, false, audit
	}
	if !s.RecordJournalReady() {
		return false, false, audit
	}
	// The coverage walk, dirty keys and pending markers admission checks.
	switch gap := checkRecordJournalCoverage(ctx, tx, workspace); {
	case errors.Is(gap, ErrRecordJournalCoverage):
		journalGap = true
	case gap != nil:
		return false, false, gap
	}
	return true, journalGap, nil
}

// residentDriftCollections lists the workspace's collections that fail
// admission's row checks: a canonical row without a live record version, a
// catalog row or a complete checkpoint, or a catalog row count that differs
// from the canonical one (an orphan catalog row). Collection names come from
// key-ordered seeks on each table (one seek per name, never a scan of the
// rows), and each collection is then probed as admission probes the
// workspace.
func residentDriftCollections(ctx context.Context, tx *sqlTx, workspace string) ([]string, error) {
	names, seen := []string{}, map[string]bool{}
	for _, table := range []string{"workspace_metadata_records", "metadata_catalog", "metadata_catalog_collections"} {
		after, started := "", false
		for {
			query, args := `SELECT field FROM `+table+` WHERE workspace_key=?`, []any{workspace}
			if started {
				query += ` AND field>?`
				args = append(args, after)
			}
			var field string
			err := tx.QueryRowContext(ctx, query+` ORDER BY field LIMIT 1`, args...).Scan(&field)
			if errors.Is(err, sql.ErrNoRows) {
				break
			}
			if err != nil {
				return nil, err
			}
			if !seen[field] {
				seen[field] = true
				names = append(names, field)
			}
			after, started = field, true
		}
	}
	hint := ""
	if tx.dialect == "mysql" {
		// As in validateResidentBackfill: probe the canonical keys from a
		// secondary index instead of the clustered record bodies.
		hint = " IGNORE INDEX (PRIMARY)"
	}
	drifted := []string{}
	for _, field := range names {
		var drift int
		err := tx.QueryRowContext(ctx, `SELECT
			CASE WHEN EXISTS(SELECT 1 FROM workspace_metadata_records r`+hint+` WHERE r.workspace_key=? AND r.field=? AND (
				NOT EXISTS(SELECT 1 FROM record_versions v WHERE v.workspace_key=? AND v.field=r.field AND v.record_key=r.record_key AND v.deleted=0) OR
				NOT EXISTS(SELECT 1 FROM metadata_catalog c WHERE c.workspace_key=? AND c.field=r.field AND c.record_key=r.record_key) OR
				NOT EXISTS(SELECT 1 FROM metadata_catalog_collections p WHERE p.workspace_key=? AND p.field=r.field AND p.phase=2))) THEN 1 ELSE 0 END +
			CASE WHEN (SELECT COUNT(*) FROM metadata_catalog WHERE workspace_key=? AND field=?)<>(SELECT COUNT(*) FROM workspace_metadata_records`+hint+` WHERE workspace_key=? AND field=?) THEN 1 ELSE 0 END`,
			workspace, field, workspace, workspace, workspace, workspace, field, workspace, field).Scan(&drift)
		if err != nil {
			return nil, err
		}
		if drift != 0 {
			drifted = append(drifted, field)
		}
	}
	return drifted, nil
}

// queueTombstonedRecords records, as the dirty keys a writer outside the
// journal leaves (an empty token), the canonical records of the given
// collections whose version is a tombstone. Each page of keys is read by
// primary-key range and queued in its own short statement.
func (s *SQLiteStore) queueTombstonedRecords(ctx context.Context, workspace string, fields []string) (int, error) {
	queued := 0
	for _, field := range fields {
		after, started := "", false
		for {
			query, args := `SELECT r.record_key FROM workspace_metadata_records r WHERE r.workspace_key=? AND r.field=?`, []any{workspace, field}
			if started {
				query += ` AND r.record_key>?`
				args = append(args, after)
			}
			query += ` AND EXISTS(SELECT 1 FROM record_versions v WHERE v.workspace_key=? AND v.field=r.field AND v.record_key=r.record_key AND v.deleted<>0)
				ORDER BY r.record_key LIMIT 128`
			keys, err := queryStrings(ctx, s.db, query, append(args, workspace)...)
			if err != nil {
				return queued, err
			}
			if len(keys) == 0 {
				break
			}
			values := make([]any, 0, len(keys)*3)
			for _, key := range keys {
				values = append(values, workspace, field, key)
			}
			tuples := strings.TrimSuffix(strings.Repeat("('',?,?,?,'workspace_metadata_records'),", len(keys)), ",")
			if _, err := s.db.ExecContext(ctx, `INSERT INTO record_journal_dirty(tx_id,workspace_key,field,record_key,source) VALUES `+tuples+
				` ON CONFLICT(tx_id,workspace_key,field,record_key) DO NOTHING`, values...); err != nil {
				return queued, err
			}
			queued += len(keys)
			after, started = keys[len(keys)-1], true
		}
	}
	return queued, nil
}
