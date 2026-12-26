package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// RecordJournalRepairReport summarises one RepairRecordJournalPass.
type RecordJournalRepairReport struct {
	// Workspaces is the number of workspaces that needed repair, Repaired
	// those whose journal coverage is complete after the pass.
	Workspaces int `json:"workspaces"`
	Repaired   int `json:"repaired"`
	// Discarded counts workspace keys with no workspace behind them whose
	// leftover journal keys the pass removed: a workspace an older binary
	// deleted, or the empty key that memberships copied in ahead of their
	// workspaces (a bulk load of the auth tables) are journaled under. No
	// repair can publish them, and a workspace created later journals its
	// own root.
	Discarded int `json:"discarded"`
	// Incomplete lists the workspaces still to repair, with the reason.
	Incomplete []RecordJournalRepairGap `json:"incomplete"`
	Duration   time.Duration            `json:"-"`
}

// RecordJournalRepairGap is a workspace a repair pass did not finish.
type RecordJournalRepairGap struct {
	Workspace string `json:"workspace"`
	Error     string `json:"error"`
}

// recordJournalRepairBatches bounds the repair batches spent on one
// workspace in one pass, so a workspace that keeps changing cannot hold the
// pass; the next pass continues from the persisted cursor.
const recordJournalRepairBatches = 1 << 14

func (s *SQLiteStore) recordJournalRepairable() bool {
	return s.RecordJournalReady()
}

// RepairRecordJournalPass runs RepairRecordJournal over every workspace that
// still has old-writer coverage to repair: the bounded walk after the journal
// was enabled on existing data (record_journal_coverage), keys an old writer
// changed (record_journal_dirty), pending event markers, and journal rows
// stranded without a sequencer entry. Each batch is RepairRecordJournal's own
// bounded transaction with its cursor persisted, so the pass is idempotent
// and resumable alongside live writers. Each repair publishes one workspace
// invalidation.
// A workspace that fails is logged and reported; the pass goes on.
func (s *SQLiteStore) RepairRecordJournalPass(ctx context.Context) (report RecordJournalRepairReport, err error) {
	report.Incomplete = []RecordJournalRepairGap{}
	began := time.Now()
	defer func() { report.Duration = time.Since(began) }()
	if !s.recordJournalRepairable() {
		return report, ErrRecordJournalUnavailable
	}
	// Page each marker source by key. Include the empty key on the first
	// page so orphan keys written before a workspace exists are discarded.
	after, operator := "", ">="
	for {
		batch, err := queryStrings(ctx, s.db, `SELECT workspace_key FROM (`+s.recordJournalUncoveredSQL(operator+"?")+`) uncovered ORDER BY workspace_key LIMIT 128`, after, after, after)
		if err != nil {
			return report, err
		}
		if len(batch) == 0 {
			break
		}
		after, operator = batch[len(batch)-1], ">"
		for _, key := range batch {
			var id string
			err := s.db.QueryRowContext(ctx, `SELECT workspace_id FROM workspace_states WHERE workspace_key=?`, key).Scan(&id)
			if errors.Is(err, sql.ErrNoRows) {
				discarded, err := s.discardOrphanRecordJournal(ctx, key)
				if err != nil {
					if ctx.Err() != nil {
						return report, ctx.Err()
					}
					report.Incomplete = append(report.Incomplete, RecordJournalRepairGap{Workspace: key, Error: err.Error()})
				} else if discarded {
					report.Discarded++
				}
				continue
			}
			if err != nil {
				return report, err
			}
			report.Workspaces++
			if err := s.repairRecordJournalWorkspace(ctx, id); err != nil {
				if ctx.Err() != nil {
					return report, ctx.Err()
				}
				report.Incomplete = append(report.Incomplete, RecordJournalRepairGap{Workspace: key, Error: err.Error()})
				continue
			}
			report.Repaired++
		}
	}
	return report, nil
}

// Event markers and stranded rows for deleted workspaces cannot be served.
func (s *SQLiteStore) recordJournalUncoveredSQL(keyRestriction string) string {
	where, and := "", ""
	if keyRestriction != "" {
		where, and = ` WHERE workspace_key`+keyRestriction, `w.workspace_key`+keyRestriction+` AND `
	}
	keys := `SELECT workspace_key FROM record_journal_coverage` + where + `
		UNION SELECT workspace_key FROM record_journal_dirty` + where
	if s.dialect == "mysql" {
		return keys + `
		UNION SELECT w.workspace_key ` + s.mysqlJournalMarkerWorkspacesSQL(and)
	}
	return keys + `
		UNION SELECT w.workspace_key FROM workspace_states w WHERE ` + and + `(` + s.recordJournalWorkspaceMarkersSQL() + `)`
}

// A global pass seeks (workspace_id, NULL) even on a settled journal.
// MySQL takes recursive column types from the seed. The single NULL row
// gives each seek its table's own collation on upgraded databases. Only
// that row expands, once, into the workspace keys in this page.
func (s *SQLiteStore) mysqlJournalMarkerWorkspacesSQL(keyFilter string) string {
	markers := s.recordJournalMarkersSQL(
		"p.workspace_id=w.pending_id AND CAST(p.workspace_id AS BINARY)=w.exact_id",
		"j.workspace_id=w.workspace_id AND CAST(j.workspace_id AS BINARY)=w.exact_id",
		"q.workspace_id=w.queue_id AND CAST(q.workspace_id AS BINARY)=w.exact_id")
	return `FROM (
		WITH RECURSIVE roots(workspace_key,workspace_id,pending_id,queue_id,exact_id) AS (
			SELECT (SELECT workspace_key FROM workspace_states WHERE FALSE),
				(SELECT workspace_id FROM record_journal WHERE FALSE),
				(SELECT workspace_id FROM record_journal_event_pending WHERE FALSE),
				(SELECT workspace_id FROM domain_event_sequencing WHERE FALSE),
				(SELECT CAST(workspace_id AS BINARY) FROM workspace_states WHERE FALSE)
			UNION ALL
			SELECT w.workspace_key,w.workspace_id,w.workspace_id,w.workspace_id,CAST(w.workspace_id AS BINARY)
			FROM roots STRAIGHT_JOIN workspace_states w ON ` + keyFilter + `roots.workspace_key IS NULL
		)
		SELECT * FROM roots WHERE workspace_key IS NOT NULL
	) w WHERE (` + markers + `)`
}

func (s *SQLiteStore) recordJournalWorkspaceMarkersSQL() string {
	id := recordJournalIdentitySQL(s.dialect, "w.workspace_id")
	return s.recordJournalMarkersSQL("p.workspace_id="+id, "j.workspace_id="+id, "q.workspace_id="+id)
}

func (s *SQLiteStore) recordJournalMarkersSQL(pending, journal, queueWorkspace string) string {
	missing := recordJournalMissingSequenceSQL(s.dialect)
	if s.dialect == "mysql" && queueWorkspace != "" {
		// Use the workspace already selected for the journal lookup.
		missing = "NOT EXISTS (SELECT 1 FROM domain_event_sequencing q WHERE q.event_id=CAST(j.id AS BINARY) AND " + queueWorkspace + ")"
	}
	return `EXISTS(SELECT 1 FROM record_journal_event_pending p WHERE ` + pending + `)
		OR EXISTS(SELECT 1 FROM record_journal j WHERE ` + journal + ` AND j.seq IS NULL AND ` + missing + `)`
}

func queryStrings(ctx context.Context, db metadataReader, query string, args ...any) ([]string, error) {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	values := []string{}
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			return nil, err
		}
		values = append(values, value)
	}
	return values, rows.Err()
}

// discardOrphanRecordJournal removes, in batches of 128 keys, the journal
// keys and activation walk of a workspace key no workspace owns. It stops
// (discarded false) as soon as a workspace has the key, which the next pass
// then repairs. The keys come from writers without a journal transaction:
// committed rows under a key without a workspace. Journaled writers flush
// their own keys before they commit.
func (s *SQLiteStore) discardOrphanRecordJournal(ctx context.Context, workspace string) (discarded bool, err error) {
	for {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		done, err := s.discardOrphanRecordJournalBatch(ctx, workspace)
		if err != nil {
			return false, err
		}
		if done {
			return true, nil
		}
		if err := sleepContext(ctx, time.Millisecond); err != nil {
			return false, err
		}
	}
}

func (s *SQLiteStore) discardOrphanRecordJournalBatch(ctx context.Context, workspace string) (done bool, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var present int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM workspace_states WHERE workspace_key=?`, workspace).Scan(&present); err != nil {
		return false, err
	}
	if present != 0 {
		return false, errors.New("the workspace exists again; the next pass repairs it")
	}
	rows, err := tx.QueryContext(ctx, `SELECT tx_id,field,record_key FROM record_journal_dirty WHERE workspace_key=? ORDER BY tx_id,field,record_key LIMIT 128`, workspace)
	if err != nil {
		return false, err
	}
	type dirtyKey struct{ token, field, id string }
	keys := []dirtyKey{}
	for rows.Next() {
		var key dirtyKey
		if err := rows.Scan(&key.token, &key.field, &key.id); err != nil {
			rows.Close()
			return false, err
		}
		keys = append(keys, key)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return false, err
	}
	for _, key := range keys {
		if _, err := tx.ExecContext(ctx, `DELETE FROM record_journal_dirty WHERE tx_id=? AND workspace_key=? AND field=? AND record_key=?`, key.token, workspace, key.field, key.id); err != nil {
			return false, err
		}
	}
	done = len(keys) < 128
	if done {
		if _, err := tx.ExecContext(ctx, `DELETE FROM record_journal_coverage WHERE workspace_key=?`, workspace); err != nil {
			return false, err
		}
	}
	return done, tx.Commit()
}

func (s *SQLiteStore) repairRecordJournalWorkspace(ctx context.Context, workspaceID string) error {
	for batch := 0; batch < recordJournalRepairBatches; batch++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		remaining, err := s.RepairRecordJournal(ctx, workspaceID)
		if err != nil {
			return err
		}
		if !remaining {
			return nil
		}
		// Let writers waiting for SQLite's single writer in between batches.
		if err := sleepContext(ctx, time.Millisecond); err != nil {
			return err
		}
	}
	return errors.New("repair not finished in this pass; the next pass continues")
}
