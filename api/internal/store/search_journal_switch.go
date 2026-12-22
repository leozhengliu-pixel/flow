package store

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"

	"flow/api/internal/idgen"
)

// SearchJournalDeployment holds an offline maintenance interval across all
// database writers. The caller keeps service stopped across calls and after
// interruption, then reopens every pool using compatible binaries.
type SearchJournalDeployment interface {
	HoldSearchJournal(context.Context, *SQLiteStore, string, string) (release func(), err error)
}

const searchAsyncPrefix = "async:"
const searchAsyncSQL = "SUBSTR(c.fence,1,6)='async:'"

func nextSearchFence(previous string) string {
	if strings.HasPrefix(previous, searchAsyncPrefix) {
		return idgen.New(searchAsyncPrefix)
	}
	return idgen.New("search_")
}

// ActivateSearchJournal switches a previously certified workspace. See
// docs/architecture/search-journal.md for the required deployment and recovery order.
func (m *DatabaseMaintenance) ActivateSearchJournal(ctx context.Context, workspace, workspaceID string, deployment SearchJournalDeployment) error {
	s := m.store
	if workspace == "" || workspaceID == "" {
		return ErrMetadataCursor
	}
	if !s.RecordJournalReady() || deployment == nil {
		return ErrRecordJournalUnavailable
	}
	release, err := deployment.HoldSearchJournal(ctx, s, workspace, workspaceID)
	if err != nil {
		return err
	}
	if release == nil {
		return ErrRecordJournalUnavailable
	}
	defer release()
	// DDL can implicitly commit on MySQL. Perform it before opening the
	// publication snapshot. Until publication all predicates still allow sync.
	if _, err := s.SearchJournalStatus(ctx, workspace, workspaceID); err != nil {
		return err
	}
	if err := s.installSearchTriggers(ctx, true); err != nil {
		return err
	}
	opts := metadataReadOptions(s.dialect)
	opts.ReadOnly = false
	tx, err := s.db.BeginTx(ctx, opts)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	st, err := s.searchJournalStatus(ctx, tx, workspace, workspaceID)
	if err != nil {
		return err
	}
	if st.Pending || st.Applied != st.Head {
		return ErrRecordJournalCoverage
	}
	c := searchJournalCheckpoint{searchJournalCursor: searchJournalCursor{workspace: workspace, workspaceID: workspaceID, generation: st.Generation, after: st.Applied}, rules: s.searchJournalRules()}
	if err := tx.QueryRowContext(ctx, `SELECT fence FROM search_journal_checkpoints WHERE workspace_id=?`, workspaceID).Scan(&c.fence); err != nil {
		return err
	}
	if strings.HasPrefix(c.fence, searchAsyncPrefix) {
		return ErrConcurrentWrite
	}
	if err := s.verifySearchJournalCopies(ctx, tx, c.searchJournalCursor); err != nil {
		return err
	}
	if err := s.fenceSearchJournal(ctx, tx, c); err != nil {
		return err
	}
	if err := replaceSearchCheckpoint(ctx, tx, c, workspace, c.after, idgen.New(searchAsyncPrefix)); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.db.searchAsync.Store(true)
	return nil
}

func replaceSearchCheckpoint(ctx context.Context, tx *sqlTx, c searchJournalCheckpoint, workspace string, next int64, fence string) error {
	p := recordJournalIdentity(tx, "?")
	result, err := tx.ExecContext(ctx, `UPDATE search_journal_checkpoints SET bound_key=?,applied_seq=?,fence=?
		WHERE workspace_id=`+p+` AND bound_key=`+p+` AND generation=`+p+` AND rules=`+p+` AND applied_seq=? AND fence=`+p,
		workspace, next, fence, c.workspaceID, c.workspace, c.generation, c.rules, c.after, c.fence)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrConcurrentWrite
	}
	return nil
}

func moveSearchCheckpoint(ctx context.Context, tx *sqlTx, move *workspaceKeyMove) error {
	if move.adopt || !tx.database.searchAsync.Load() {
		return nil
	}
	c := searchJournalCheckpoint{searchJournalCursor: searchJournalCursor{workspaceID: move.WorkspaceID, workspace: move.OldKey}}
	err := tx.QueryRowContext(ctx, `SELECT generation,rules,applied_seq,fence FROM search_journal_checkpoints c WHERE workspace_id=? AND bound_key=? AND `+searchAsyncSQL, move.WorkspaceID, move.OldKey).Scan(&c.generation, &c.rules, &c.after, &c.fence)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return replaceSearchCheckpoint(ctx, tx, c, move.NewKey, c.after, nextSearchFence(c.fence))
}

// Before any cap or index repair, recognize activated databases and reject
// rules changes. Reopen with the old settings to retire an incompatible copy.
func (s *SQLiteStore) detectSearchJournal(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS search_journal_checkpoints(
		workspace_id VARCHAR(191) PRIMARY KEY NOT NULL,bound_key VARCHAR(191) NOT NULL,
		generation VARCHAR(64) NOT NULL,rules VARCHAR(64) NOT NULL,
		applied_seq BIGINT NOT NULL,fence VARCHAR(64) NOT NULL)`); err != nil {
		return err
	}
	s.db.searchRules = s.searchJournalRules()
	var active, incompatible bool
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM search_journal_checkpoints c WHERE `+searchAsyncSQL+`),
		EXISTS(SELECT 1 FROM search_journal_checkpoints c WHERE `+searchAsyncSQL+` AND c.rules<>`+recordJournalIdentity(s.db, "?")+`)`, s.db.searchRules).Scan(&active, &incompatible); err != nil {
		return err
	}
	if incompatible {
		return errSearchJournalRebuild
	}
	s.db.searchAsync.Store(active)
	return nil
}

// A maintenance connection can still retire a stale binding or generation.
// Reject an incompatible serving pool before legacy startup repairs run.
func (s *SQLiteStore) verifyActiveSearchJournal(ctx context.Context) error {
	id := recordJournalIdentity(s.db, "c.workspace_id")
	key := recordJournalIdentity(s.db, "c.bound_key")
	var incompatible bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM search_journal_checkpoints c
		WHERE `+searchAsyncSQL+` AND (
		NOT EXISTS(SELECT 1 FROM workspace_states w WHERE w.workspace_key=`+key+` AND w.workspace_id=`+id+`)
		OR NOT EXISTS(SELECT 1 FROM record_journal_mode j WHERE j.id=1 AND j.enabled=1 AND j.capturing=1 AND j.generation=`+recordJournalIdentity(s.db, "c.generation")+`)
		OR NOT EXISTS(SELECT 1 FROM search_index_settings i WHERE i.name='max_chars' AND i.value=?)))`, strconv.Itoa(s.db.searchMaxChars)).Scan(&incompatible)
	if err != nil {
		return err
	}
	if incompatible {
		return errSearchJournalRebuild
	}
	return nil
}

func (s *SQLiteStore) skipSearchRepair(ctx context.Context, workspace string) (bool, error) {
	if !s.db.searchAsync.Load() {
		return false, nil
	}
	var active bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM search_journal_checkpoints c WHERE c.bound_key=? AND `+searchAsyncSQL+`)`, workspace).Scan(&active)
	return active, err
}

// One ordinary snapshot read per workspace per writer, no checkpoint lock.
// No cross-transaction cache of URL ownership. Membership can change only
// under the deployment hold or together with a rename or purge.
func (tx *sqlTx) asyncSearch(ctx context.Context, workspace string) (bool, error) {
	if tx.database == nil || !tx.database.searchAsync.Load() {
		return false, nil
	}
	if async, ok := tx.searchModes[workspace]; ok {
		return async, nil
	}
	active, err := tx.readSearchMode(ctx, workspace)
	if err != nil {
		tx.writeErr = err
		return false, err
	}
	if tx.searchModes == nil {
		tx.searchModes = make(map[string]bool)
	}
	tx.searchModes[workspace] = active
	return active, nil
}

func (tx *sqlTx) readSearchMode(ctx context.Context, workspace string) (bool, error) {
	coverage, args := recordJournalCoverageSQL(tx, workspace)
	id := recordJournalIdentity(tx, "c.workspace_id")
	key := recordJournalIdentity(tx, "c.bound_key")
	var valid bool
	var gaps int
	args = append(append([]any{tx.database.searchRules, strconv.Itoa(tx.database.searchMaxChars)}, args...), workspace)
	err := tx.QueryRowContext(ctx, `SELECT (c.rules=`+recordJournalIdentity(tx, "?")+`
		AND EXISTS(SELECT 1 FROM workspace_states w WHERE w.workspace_key=`+key+` AND w.workspace_id=`+id+`)
		AND EXISTS(SELECT 1 FROM record_journal_mode j WHERE j.id=1 AND j.enabled=1 AND j.capturing=1 AND j.generation=`+recordJournalIdentity(tx, "c.generation")+`)
		AND EXISTS(SELECT 1 FROM search_index_settings i WHERE i.name='max_chars' AND i.value=?)
		AND COALESCE(h.pruned,0)>=0 AND c.applied_seq BETWEEN COALESCE(h.pruned,0) AND COALESCE(h.head,0)),`+coverage+`
		FROM search_journal_checkpoints c LEFT JOIN workspace_record_journal_heads h ON h.workspace_id=`+id+`
		WHERE c.bound_key=`+recordJournalIdentity(tx, "?")+` AND `+searchAsyncSQL, args...).Scan(&valid, &gaps)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !valid || !tx.database.journalReady.Load() {
		return false, errSearchJournalRebuild
	}
	if gaps != 0 {
		return false, ErrRecordJournalCoverage
	}
	return true, nil
}
