package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"slices"
	"strings"
	"time"
)

// Change-log cursors on MySQL and PostgreSQL are assigned after commit.
//
// The cursor (domain_events.seq) must let a reader that has seen seq S never
// later find a committed event below S: readers resume from the highest seq
// they read, and the realtime hub releases events in seq order. Allocating it
// inside the writing transaction from a per-workspace counter row guarantees
// that, but the row is then held from the allocation until commit, so every
// writer of a workspace, on every server, waits for the one before it to
// commit. Allocating it from anything that does not serialise commits (a
// database sequence, a Redis counter, blocks per server) breaks it: two
// writers take 7 and 8, 8 commits first, a reader reads 8 and resumes past 7.
//
// Instead a writer inserts its events without a seq and, as one of its last
// statements, a row in domain_event_sequencing whose order_id comes from an
// auto-increment counter (no row lock). After commit it numbers the
// workspace's committed, unnumbered events in a short transaction of its own
// (sequenceWorkspaceBatch): holding the workspace's numbering lock, it gives
// every sequencing row it can see the next seqs in order_id order, deletes
// those rows and moves the workspace_event_seq head on. Only these numbering
// transactions assign seqs, one at a time per workspace, and each starts after
// the previous one committed, so:
//
//   - seqs are gap-free and a numbering commits seqs above every seq
//     committed before it: a reader that sees seq S sees every seq below S,
//     so cursor readers never skip an event;
//   - events are numbered in an order consistent with commit order: an event
//     whose transaction read or overwrote another's data took its order_id
//     after that transaction committed, so it gets the higher seq (order_ids
//     rise with time, and the sequencing row is written after the
//     transaction's reads and writes);
//   - one numbering covers every writer that committed before it began, so a
//     writer waits for the numbering in progress, not for every writer ahead
//     of it, and numbers only events no numbering covered yet.
//
// Events become readable through the change log only once numbered. A writer
// numbers before it returns (and before its realtime and webhook fan-out,
// which stamps the seq), so a client that saw a write's response finds it in
// the log. A writer that dies between commit and numbering leaves its events
// to the next writer of the workspace, or to readers, which number events left
// unnumbered for staleSequencingAge (rescueStaleSequencing).
//
// SQLite runs one writer at a time, so it keeps allocating in the transaction.

// staleSequencingAge is how long a committed event may wait for its writer to
// number it before a reader or the retention sweep numbers it.
const staleSequencingAge = 2 * time.Second

// sequencingBatch bounds how many events one numbering transaction assigns.
const sequencingBatch = 500

type pendingEventSequence struct {
	workspaceID, eventID string
}

// sequencingLockClass is the first key of the PostgreSQL advisory locks
// numberings take; the second is a hash of the workspace (two workspaces
// that share one only take turns).
const sequencingLockClass int32 = 0x464c5751

func sequencingLockKey(workspaceID string) int32 {
	hash := fnv.New32a()
	_, _ = hash.Write([]byte(workspaceID))
	return int32(hash.Sum32())
}

func (s *SQLiteStore) createEventSequencingSchema(ctx context.Context) error {
	orderColumn := "order_id INTEGER PRIMARY KEY AUTOINCREMENT"
	switch s.dialect {
	case "mysql":
		orderColumn = "order_id BIGINT AUTO_INCREMENT PRIMARY KEY"
	case "postgres":
		orderColumn = "order_id BIGSERIAL PRIMARY KEY"
	}
	prefix := "CREATE INDEX IF NOT EXISTS "
	if s.dialect == "mysql" {
		prefix = "CREATE INDEX "
	}
	return s.applyMigrationStatements(ctx, []string{
		`CREATE TABLE IF NOT EXISTS domain_event_sequencing (` + orderColumn + `, workspace_id VARCHAR(191) NOT NULL, event_id VARCHAR(191) NOT NULL, created_ms BIGINT NOT NULL)`,
		prefix + "domain_event_sequencing_workspace_idx ON domain_event_sequencing(workspace_id,order_id)",
	})
}

// sequencesAfterCommit reports whether events written through db are
// numbered after commit; otherwise insertDomainEvent allocates their seq in
// the transaction.
func sequencesAfterCommit(db domainEventExecer) (*sqlTx, bool) {
	tx, ok := db.(*sqlTx)
	return tx, ok && tx.database != nil && tx.dialect != "sqlite"
}

// queueEventSequencing writes the sequencing rows of the events the
// transaction inserted, in insertion order. Commit calls it after the
// transaction's own statements, so the order_ids are taken after everything
// the events describe was read and written.
func (tx *sqlTx) queueEventSequencing() error {
	if len(tx.sequencing) == 0 {
		return nil
	}
	ctx := tx.context()
	now := time.Now().UnixMilli()
	for start := 0; start < len(tx.sequencing); start += sequencingBatch {
		batch := tx.sequencing[start:min(start+sequencingBatch, len(tx.sequencing))]
		values := strings.TrimSuffix(strings.Repeat("(?,?,?),", len(batch)), ",")
		args := make([]any, 0, len(batch)*3)
		for _, pending := range batch {
			args = append(args, pending.workspaceID, pending.eventID, now)
		}
		// The driver transaction skips the wrapper: drop PostgreSQL NULs from
		// the identities as the domain_events insert (through it) did.
		if _, err := tx.Tx.ExecContext(ctx, rewriteSQL(`INSERT INTO domain_event_sequencing(workspace_id,event_id,created_ms) VALUES`+values, tx.dialect), textArgs(tx.dialect, args)...); err != nil {
			return err
		}
	}
	return nil
}

// sequenceCommittedEvents numbers the events the committed transaction
// inserted. A failure leaves them for a later numbering; the write itself
// has committed.
func (tx *sqlTx) sequenceCommittedEvents() {
	tx.numberCommittedEvents(tx.database.sequenceWorkspaceEvents)
}

func (tx *sqlTx) numberCommittedEvents(number numberCommitted) {
	if len(tx.sequencing) == 0 {
		return
	}
	if measureSequencing {
		defer sequencing.postCommit.since(time.Now())
	}
	pending := tx.sequencing
	tx.sequencing = nil
	// Numbering has its own lifetime and never queues as an interactive edit.
	parent := context.WithValue(context.WithoutCancel(tx.context()), interactiveWriteKey{}, nil)
	ctx, cancel := context.WithTimeout(parent, 10*time.Second)
	defer cancel()
	byWorkspace := map[string][]string{}
	workspaces := []string{}
	for _, event := range pending {
		if byWorkspace[event.workspaceID] == nil {
			workspaces = append(workspaces, event.workspaceID)
		}
		byWorkspace[event.workspaceID] = append(byWorkspace[event.workspaceID], event.eventID)
	}
	for _, workspace := range workspaces {
		if err := tx.database.committedNumbers.run(ctx, workspace, byWorkspace[workspace], number); err != nil {
			sequencing.deferred.Add(1)
			slog.Warn("change log numbering deferred", "workspace", workspace, "error", err)
		}
	}
}

// sequenceWorkspaceEvents numbers the workspace's committed, unnumbered
// events. A writer passes its events' ids and returns once they are numbered,
// by its own numbering or another's; without ids (rescues) it numbers
// everything committed so far.
//
// On MySQL the writer first tries the numbering lock without waiting. When another
// numbering holds it, the writer waits for that one to commit in shared mode
// (every writer waiting so is released at once) and returns if it covered
// the writer's events. Only a writer it did not cover (one that committed
// after it began) queues for the lock, and one that the numbering ahead of it
// in that queue covered leaves without numbering events committed since,
// which are their own writers' to number. Writers queued behind one
// numbering thus do not take empty turns at the lock one after another.
// PostgreSQL queues directly: its single batch statement does no durable
// write on an empty queue, so preflight reads and shared-lock turns cost
// more than simply checking the queue after the exclusive lock is held.
func (d *sqlDatabase) sequenceWorkspaceEvents(ctx context.Context, workspaceID string, ids []string) error {
	if len(ids) > 0 && d.dialect != "postgres" {
		// One event and its journal marker need only a standalone primary
		// lookup. Release the short-read connection before the numbering
		// transaction. Larger cohorts stay on the ordinary pool.
		probe := ctx
		if d.dialect == "mysql" && len(ids) <= 2 {
			probe = d.withCriticalReads(ctx)
		}
		if numbered, err := eventsNumbered(probe, d, ids); err != nil || numbered {
			return err
		}
	}
	mode := numberingTry
	if len(ids) == 0 || d.dialect == "postgres" {
		mode = numberingWait
	}
	for {
		consumed, covered, err := d.sequenceWorkspaceBatch(ctx, workspaceID, ids, mode)
		switch {
		case err != nil || covered:
			return err
		case mode == numberingTry && consumed == 0:
			mode = numberingWait
		case consumed < sequencingBatch:
			return nil
		default:
			ids, mode = nil, numberingWait
		}
	}
}

// eventsNumbered checks a writer's committed IDs. Either table can have a
// pending row without a matching row in the other. Read both counts in one
// statement so the preflight needs only one pool checkout per batch.
func eventsNumbered(ctx context.Context, db domainEventExecer, ids []string) (bool, error) {
	// Bound the doubled parameter list. Once numbered or retired, these
	// IDs cannot become pending again while a later batch is checked.
	for batch := range slices.Chunk(ids, sequencingBatch) {
		clause, args := bindList("id", batch)
		query := `SELECT COUNT(*) FROM domain_events WHERE seq IS NULL AND ` + clause
		if journalDatabaseReady(db) {
			query = `SELECT (` + query + `)+(SELECT COUNT(*) FROM record_journal WHERE seq IS NULL AND ` + clause + `)`
			args = append(args, args...)
		}
		var pending int
		if err := db.QueryRowContext(ctx, query, args...).Scan(&pending); err != nil || pending != 0 {
			return false, err
		}
	}
	return true, nil
}

type numberingMode int

const (
	// numberingTry takes the numbering lock only if it is free, and
	// otherwise waits for the numbering holding it to commit.
	numberingTry numberingMode = iota
	// numberingWait queues for the numbering lock.
	numberingWait
)

// sequenceWorkspaceBatch runs one numbering transaction. It reports how many
// sequencing rows it consumed, and whether the events in ids turned out to
// be numbered by another numbering, in which case it numbered nothing.
func (d *sqlDatabase) sequenceWorkspaceBatch(ctx context.Context, workspaceID string, ids []string, mode numberingMode) (consumed int, covered bool, err error) {
	// Record a batch once, even when the caller retries or another writer
	// covered its events. On a failed transaction the deferred rollback runs
	// before ending the exclusive interval. No failed rows count as retired.
	var exclusiveAt time.Time
	if measureSequencing {
		defer func() {
			if err != nil {
				sequencing.batchErrors.Add(1)
			}
			if !exclusiveAt.IsZero() {
				sequencing.exclusive.since(exclusiveAt)
				if err == nil {
					recordSequencingBatch(consumed)
				}
			}
		}()
	}
	// READ COMMITTED: each statement sees what committed before it, so the
	// sequencing rows read once the lock is held include every event
	// committed before the previous numbering released it.
	// The preflight has released its connection. Let one small MySQL
	// batch make progress even when snapshots occupy the main pool.
	// Never wait for this privilege, and release it after rollback or
	// commit. Rescues, a second lock attempt and batch drains stay on DB.
	pool := d.DB
	if d.dialect == "mysql" && mode == numberingTry && len(ids) > 0 && len(ids) <= 2 &&
		d.critical != nil && d.committedNumbers.short.TryLock() {
		defer d.committedNumbers.short.Unlock()
		pool = d.critical
	}
	tx, err := d.beginTxOn(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, pool)
	if err != nil {
		return 0, false, err
	}
	defer tx.Rollback()
	tx.numbering = true
	// This is the whole lock call (including SQL and possibly a shared
	// wait on a peer), not a measure of database lock wait alone.
	started := sequencingStart()
	acquired, head, err := tx.lockNumbering(ctx, workspaceID, mode)
	if measureSequencing {
		finished := time.Now()
		sequencing.lockCall.observe(finished.Sub(started))
		if err == nil && acquired {
			exclusiveAt = finished
		}
	}
	if err != nil {
		sequencing.lockErrors.Add(1)
		return 0, false, err
	}
	if !acquired {
		sequencing.lockMisses.Add(1)
		// Another numbering held the lock; it has committed now.
		covered, err := eventsNumbered(ctx, tx, ids)
		if err != nil {
			return 0, false, err
		}
		return 0, covered, tx.Commit()
	}
	if d.dialect == "postgres" {
		return tx.sequencePostgresBatch(ctx, workspaceID)
	}
	if mode == numberingWait && len(ids) > 0 {
		if covered, err := eventsNumbered(ctx, tx, ids); err != nil || covered {
			if err == nil {
				err = tx.Commit()
			}
			return 0, covered, err
		}
	}
	// e.seq is not null for an event already numbered (by the startup
	// backfill or an older server); a missing event was deleted. Neither
	// takes a seq.
	query := `SELECT q.order_id,q.event_id,e.id,e.seq FROM domain_event_sequencing q LEFT JOIN domain_events e ON e.id=q.event_id WHERE q.workspace_id=? ORDER BY q.order_id LIMIT ?`
	captureJournal := d.journalReady.Load()
	if captureJournal {
		query = `SELECT q.order_id,q.event_id,e.id,e.seq,j.id,j.seq FROM domain_event_sequencing q LEFT JOIN domain_events e ON e.id=q.event_id LEFT JOIN record_journal j ON j.id=` + recordJournalIdentitySQL(d.dialect, "q.event_id") + ` AND j.workspace_id=` + recordJournalIdentitySQL(d.dialect, "q.workspace_id") + ` WHERE q.workspace_id=? ORDER BY q.order_id LIMIT ?`
	}
	rows, err := tx.QueryContext(ctx, query, workspaceID, sequencingBatch)
	if err != nil {
		return 0, false, err
	}
	orders := []any{}
	assign := []string{}
	journals := []string{}
	for rows.Next() {
		var order int64
		var eventID string
		var found sql.NullString
		var seq sql.NullInt64
		if captureJournal {
			var journal sql.NullString
			var journalSeq sql.NullInt64
			err = rows.Scan(&order, &eventID, &found, &seq, &journal, &journalSeq)
			if journal.Valid && !journalSeq.Valid {
				journals = append(journals, journal.String)
			}
		} else {
			err = rows.Scan(&order, &eventID, &found, &seq)
		}
		if err != nil {
			rows.Close()
			return 0, false, err
		}
		orders = append(orders, order)
		if found.Valid && !seq.Valid {
			assign = append(assign, eventID)
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return 0, false, err
	}
	if len(orders) == 0 {
		return 0, false, tx.Commit()
	}
	if len(assign) > 0 {
		// MySQL already read this head under the same exclusive row lock.
		// Only reads separate acquisition from assignment in this transaction.
		if d.dialect != "mysql" {
			head, err = tx.lockEventHead(ctx, workspaceID)
			if err != nil {
				return 0, false, err
			}
		}
		// The cast types the bound seqs for PostgreSQL, which cannot infer a
		// CASE result's type from its parameters.
		cast := "CAST(? AS BIGINT)"
		if d.dialect == "mysql" {
			cast = "CAST(? AS SIGNED)"
		}
		var cases strings.Builder
		args := []any{}
		for index, id := range assign {
			cases.WriteString(" WHEN ? THEN " + cast)
			args = append(args, id, head+int64(index)+1)
		}
		clause, idArgs := bindList("id", assign)
		args = append(args, idArgs...)
		result, err := tx.ExecContext(ctx, `UPDATE domain_events SET seq=CASE id`+cases.String()+` END WHERE seq IS NULL AND `+clause, args...)
		if err != nil {
			return 0, false, err
		}
		if n, err := result.RowsAffected(); err != nil || n != int64(len(assign)) {
			if err == nil {
				err = fmt.Errorf("numbered %d of %d change log events", n, len(assign))
			}
			return 0, false, err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE workspace_event_seq SET head=? WHERE workspace_id=?`, head+int64(len(assign)), workspaceID); err != nil {
			return 0, false, err
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM domain_event_sequencing WHERE order_id IN (`+strings.TrimSuffix(strings.Repeat("?,", len(orders)), ",")+`)`, orders...); err != nil {
		return 0, false, err
	}
	if captureJournal {
		if err := tx.numberRecordJournal(ctx, workspaceID, journals); err != nil {
			return 0, false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, false, err
	}
	return len(orders), false, nil
}

// sequencePostgresBatch assigns and retires a batch in one round trip. The
// advisory lock was taken by a separate statement, so this statement's
// snapshot includes the previous numbering's commit even if we waited for
// it. Taking the lock inside this CTE would reuse an older snapshot.
func (tx *sqlTx) sequencePostgresBatch(ctx context.Context, workspaceID string) (int, bool, error) {
	if !tx.database.journalReady.Load() {
		return tx.sequenceLegacyPostgresBatch(ctx, workspaceID)
	}
	var consumed, assigned, expected int
	pending := `SELECT e.id,row_number() OVER (ORDER BY q.order_id) AS position
		FROM queued q JOIN domain_events e ON e.id=q.event_id WHERE e.seq IS NULL`
	journalCTE, journalCount, journalExpected := "", "", ""
	if tx.database.journalReady.Load() {
		journalCTE = `, journal_pending AS MATERIALIZED (
		SELECT j.id,row_number() OVER (ORDER BY q.order_id) AS position FROM queued q JOIN record_journal j ON j.id=q.event_id AND j.workspace_id=? WHERE j.seq IS NULL
	), journal_advanced AS (
		INSERT INTO workspace_record_journal_heads(workspace_id,head,pruned)
		SELECT ?,COUNT(*),0 FROM journal_pending HAVING COUNT(*)>0
		ON CONFLICT(workspace_id) DO UPDATE SET head=workspace_record_journal_heads.head+excluded.head RETURNING head
	), journal_numbered AS (
		UPDATE record_journal j SET seq=h.head-(SELECT COUNT(*) FROM journal_pending)+p.position
		FROM journal_pending p CROSS JOIN journal_advanced h WHERE j.id=p.id AND j.seq IS NULL RETURNING j.id
	)`
		journalCount = `+(SELECT COUNT(*) FROM journal_numbered)`
		journalExpected = `+(SELECT COUNT(*) FROM journal_pending)`
	}
	args := []any{workspaceID, sequencingBatch}
	args = append(args, workspaceID)
	if tx.database.journalReady.Load() {
		args = append(args, workspaceID, workspaceID)
	}
	// One CTE advances the event and journal heads and retires the queue.
	// Its runtime cannot be attributed to either counter row in isolation.
	started := sequencingStart()
	err := tx.QueryRowContext(ctx, `WITH queued AS MATERIALIZED (
		SELECT order_id,event_id FROM domain_event_sequencing WHERE workspace_id=? ORDER BY order_id LIMIT ?
	), pending AS MATERIALIZED (
		`+pending+`
	), advanced AS (
		INSERT INTO workspace_event_seq(workspace_id,head,pruned)
		SELECT ?,COUNT(*),0 FROM pending HAVING COUNT(*)>0
		ON CONFLICT(workspace_id) DO UPDATE SET head=workspace_event_seq.head+excluded.head
		RETURNING head
	), numbered AS (
		UPDATE domain_events e SET seq=h.head-(SELECT COUNT(*) FROM pending)+p.position
		FROM pending p CROSS JOIN advanced h WHERE e.id=p.id AND e.seq IS NULL RETURNING e.id
	)`+journalCTE+`, retired AS (
		DELETE FROM domain_event_sequencing WHERE order_id IN (SELECT order_id FROM queued) RETURNING order_id
	)
	SELECT (SELECT COUNT(*) FROM retired),(SELECT COUNT(*) FROM numbered)`+journalCount+`,(SELECT COUNT(*) FROM pending)`+journalExpected, args...).Scan(&consumed, &assigned, &expected)
	sequencing.postgresBatchSQL.since(started)
	if err != nil {
		return 0, false, err
	}
	if assigned != expected {
		return 0, false, fmt.Errorf("numbered %d of %d change log events", assigned, expected)
	}
	return consumed, false, tx.Commit()
}

// lockNumbering takes the workspace's numbering lock, which serialises the
// numbering transactions of one workspace. With numberingTry and the lock
// held elsewhere it waits for the holder to commit, in shared mode, and
// reports false. Only a successful exclusive MySQL lock returns a head.
//
// MySQL locks the workspace_event_seq row; InnoDB keeps row locks in memory.
// PostgreSQL writes a row lock to the WAL, so a numbering that finds nothing
// to do would wait for a log flush before letting the next one in; there the
// lock is a transaction-scoped advisory lock (held in memory), and the row is
// locked only to assign seqs (lockEventHead).
func (tx *sqlTx) lockNumbering(ctx context.Context, workspaceID string, mode numberingMode) (bool, int64, error) {
	switch tx.dialect {
	case "postgres":
		class, key := sequencingLockClass, sequencingLockKey(workspaceID)
		if mode == numberingWait {
			_, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(?,?)`, class, key)
			return err == nil, 0, err
		}
		var acquired bool
		if err := tx.QueryRowContext(ctx, `SELECT pg_try_advisory_xact_lock(?,?)`, class, key).Scan(&acquired); err != nil || acquired {
			return acquired, 0, err
		}
		_, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock_shared(?,?)`, class, key)
		return false, 0, err
	case "mysql":
		if mode == numberingWait {
			head, err := tx.lockEventHead(ctx, workspaceID)
			return err == nil, head, err
		}
		var head int64
		err := tx.QueryRowContext(ctx, `SELECT head FROM workspace_event_seq WHERE workspace_id=? FOR UPDATE SKIP LOCKED`, workspaceID).Scan(&head)
		if err == nil {
			return true, head, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return false, 0, err
		}
		// Locked elsewhere, or not created yet.
		err = tx.QueryRowContext(ctx, `SELECT head FROM workspace_event_seq WHERE workspace_id=? FOR SHARE`, workspaceID).Scan(&head)
		if errors.Is(err, sql.ErrNoRows) {
			head, err = tx.lockEventHead(ctx, workspaceID)
			return err == nil, head, err
		}
		return false, 0, err
	default:
		return true, 0, nil
	}
}

// lockEventHead locks the workspace's counter row (creating it first) and
// reads the head. The lock also waits for an older server that still
// allocates seqs inside its write transaction.
func (tx *sqlTx) lockEventHead(ctx context.Context, workspaceID string) (int64, error) {
	lock := " FOR UPDATE"
	if tx.dialect == "sqlite" {
		lock = ""
	}
	var head int64
	err := tx.QueryRowContext(ctx, `SELECT head FROM workspace_event_seq WHERE workspace_id=?`+lock, workspaceID).Scan(&head)
	if errors.Is(err, sql.ErrNoRows) {
		if _, err = tx.ExecContext(ctx, `INSERT INTO workspace_event_seq(workspace_id,head,pruned) VALUES(?,0,0) ON CONFLICT(workspace_id) DO UPDATE SET head=workspace_event_seq.head`, workspaceID); err == nil {
			err = tx.QueryRowContext(ctx, `SELECT head FROM workspace_event_seq WHERE workspace_id=?`+lock, workspaceID).Scan(&head)
		}
	}
	return head, err
}

// rescueStaleSequencing numbers the workspace's events whose writer has not
// numbered them within staleSequencingAge (it failed or died after commit).
// Cursor readers call it, so such events are delayed, never lost.
func (s *SQLiteStore) rescueStaleSequencing(ctx context.Context, workspaceID string) error {
	if s.dialect == "sqlite" || workspaceID == "" {
		return nil
	}
	var oldest sql.NullInt64
	if err := s.db.QueryRowContext(ctx, `SELECT MIN(created_ms) FROM domain_event_sequencing WHERE workspace_id=?`, workspaceID).Scan(&oldest); err != nil {
		return err
	}
	if !oldest.Valid || time.Since(time.UnixMilli(oldest.Int64)) < staleSequencingAge {
		return nil
	}
	return s.db.rescueSequencing(ctx, workspaceID)
}

// rescueAllStaleSequencing numbers every workspace's stale events; the
// retention sweep runs it for workspaces nobody reads or writes.
func (s *SQLiteStore) rescueAllStaleSequencing(ctx context.Context) error {
	if s.dialect == "sqlite" {
		return nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT workspace_id FROM domain_event_sequencing WHERE created_ms<?`, time.Now().Add(-staleSequencingAge).UnixMilli())
	if err != nil {
		return err
	}
	workspaces := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		workspaces = append(workspaces, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	slices.Sort(workspaces)
	for _, id := range workspaces {
		if err := s.db.rescueSequencing(ctx, id); err != nil {
			return err
		}
	}
	return nil
}

func (d *sqlDatabase) rescueSequencing(ctx context.Context, workspaceID string) error {
	sequencing.rescues.Add(1)
	err := d.sequenceWorkspaceEvents(ctx, workspaceID, nil)
	if err != nil {
		sequencing.rescueErrors.Add(1)
	}
	return err
}
