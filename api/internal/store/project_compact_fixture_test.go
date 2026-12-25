package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// A pass is a maintenance operation, never a phase transition. Use one
// project per attempt so a blocked project cannot retire any later key.
func (s *SQLiteStore) runProjectCompactPass(ctx context.Context, workspace, workspaceID string, maxBatches int, pause time.Duration) (projectSplitPass, error) {
	var result projectSplitPass
	if !validProjectChildID(workspace) || !validProjectSplitWorkspace(workspaceID) || maxBatches < 1 || pause <= 0 {
		return result, ErrMetadataRecordQuery
	}
	for result.batches < maxBatches {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		if result.batches > 0 {
			if err := sleepContext(ctx, pause); err != nil {
				return result, err
			}
		}
		batch, err := s.prepareProjectCompact(ctx, workspace, workspaceID)
		if err != nil {
			return result, err
		}
		if batch.project == "" {
			batch.owner.Close()
			result.batches++
			result.exhausted = true
			return result, nil
		}
		err = s.applyProjectCompact(ctx, batch)
		batch.owner.Close()
		if err != nil {
			return result, err
		}
		result.batches++
		result.completed++
		if !batch.verified {
			result.written++
		}
	}
	return result, nil
}

type projectCompactAttempt struct {
	workspace, workspaceID, project, generation string
	state                                       projectSplitState
	head, size, version, progress, directory    int64
	owner                                       *ResourceRead
	data                                        []byte
	verified                                    bool
}

// The codec can stream large originals. Keep the resulting compact record
// within the batch bound even if unrelated header fields are oversized.
type projectCompactOutput struct{ spool *RecordSpool }

func (o projectCompactOutput) Write(p []byte) (int, error) {
	if int64(len(p)) > projectSplitBatchBytes-o.spool.bytes {
		return 0, ErrMetadataWorkBudget
	}
	return o.spool.Write(p)
}

func (s *SQLiteStore) prepareProjectCompact(ctx context.Context, workspace, workspaceID string) (_ *projectCompactAttempt, err error) {
	if !s.RecordJournalReady() {
		return nil, ErrRecordJournalUnavailable
	}
	owner := &ResourceRead{store: s}
	defer func() {
		if err != nil {
			owner.Close()
		}
	}()
	if err := owner.reserve(ctx, 256<<10); err != nil {
		return nil, err
	}
	tx, err := s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	b := &projectCompactAttempt{workspace: workspace, workspaceID: workspaceID, owner: owner}
	if err := b.root(ctx, tx, ""); err != nil {
		return nil, err
	}
	if err := b.observe(ctx, tx, "", ""); err != nil {
		return nil, err
	}
	if b.project == "" {
		return b, ctx.Err()
	}
	b.size, b.version, err = s.projectSplitParentHead(ctx, tx, workspace, b.project, "", "")
	if err != nil {
		return nil, err
	}
	b.progress, err = b.progressVersion(ctx, tx, "")
	if err != nil {
		return nil, err
	}
	spool, err := newMetadataLogicalRecordSpool(ctx)
	if err != nil {
		return nil, err
	}
	defer spool.Close()
	err = owner.transcodeProjectSplitWithSerial(ctx, tx, workspace, b.project, projectSplitCompact, true, projectCompactOutput{spool}, nil, &b.directory)
	if errors.Is(err, errProjectAlreadyCompact) {
		b.verified = true
		return b, ctx.Err()
	}
	if err != nil {
		return nil, err
	}
	if spool.bytes < 1 || spool.bytes > projectSplitBatchBytes {
		return nil, ErrMetadataWorkBudget
	}
	// One input and headroom for driver and capture copies. Discard the
	// private file and the read transaction before starting any write.
	b.data, err = largeRowPartBytes(ctx, owner, legacySessionSpoolPart(spool), 4)
	if err != nil {
		return nil, err
	}
	return b, ctx.Err()
}

func (b *projectCompactAttempt) root(ctx context.Context, tx *sqlTx, lock string) error {
	var key, id string
	if err := tx.QueryRowContext(ctx, "SELECT workspace_key,workspace_id FROM workspace_states WHERE workspace_key=?"+lock, b.workspace).Scan(&key, &id); err != nil {
		return err
	}
	if key != b.workspace || id != b.workspaceID {
		return ErrConcurrentWrite
	}
	return nil
}

// The successor must be identical before and after preparation. SQLite
// aliases and keys outside the accepted byte range block the pass.
func (b *projectCompactAttempt) next(ctx context.Context, tx *sqlTx, after string) (string, error) {
	if err := rejectProjectBlobPrefix(ctx, tx, "workspace_metadata_records", "field", b.workspace, "projects"); err != nil {
		return "", err
	}
	order := "record_key"
	valid := metadataByteLength(tx.dialect, order) + " BETWEEN 1 AND 191"
	args := []any{b.workspace}
	switch tx.dialect {
	case "sqlite":
		valid += " AND typeof(record_key)='text'"
	case "postgres":
		order += ` COLLATE "C"`
	case "mysql":
		valid += " AND CAST(workspace_key AS BINARY)=? AND CAST(field AS BINARY)='projects'"
		args = append([]any{b.workspace}, args...)
	}
	query := "SELECT CASE WHEN " + valid + " THEN record_key ELSE '' END FROM workspace_metadata_records WHERE workspace_key=? AND field='projects'"
	if after != "" {
		query += " AND " + order + ">?"
		args = append(args, after)
	}
	var key string
	err := tx.QueryRowContext(ctx, query+" ORDER BY "+order+" LIMIT 1", args...).Scan(&key)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if !validProjectChildID(key) || key <= after {
		return "", errProjectSplitMismatch
	}
	return key, nil
}

func (b *projectCompactAttempt) progressVersion(ctx context.Context, tx *sqlTx, lock string) (int64, error) {
	progress := projectSplitProgressKey(b.project)
	var version int64
	err := tx.QueryRowContext(ctx, "SELECT version FROM record_versions WHERE workspace_key=? AND field=? AND record_key=? AND deleted=0"+lock, b.workspace, progress.Kind, progress.ID).Scan(&version)
	if errors.Is(err, sql.ErrNoRows) || err == nil && version <= 0 {
		return 0, ErrRecordJournalCoverage
	}
	return version, err
}

// After phase exclusion the numbered head fences changes to the entire
// child set, including a new child with no previous version to compare.
// Sequencing is independent. Observe its pending rows and head together.
func (b *projectCompactAttempt) observe(ctx context.Context, tx *sqlTx, exclusive, share string) error {
	state, err := queryProjectSplitState(ctx, tx, b.workspaceID, exclusive)
	if err != nil {
		return err
	}
	if state.phase != projectSplitCompact || b.generation != "" && b.state != state {
		return ErrConcurrentWrite
	}
	var generation string
	if err := tx.QueryRowContext(ctx, projectBackfillGenerationSQL+share).Scan(&generation); err != nil {
		return err
	}
	if generation == "" || b.generation != "" && b.generation != generation {
		return ErrRecordJournalCoverage
	}
	if inline, err := metadataFieldStoredInline(ctx, tx, tx.dialect, b.workspace, "projects"); err != nil {
		return err
	} else if inline {
		return ErrMetadataFieldInline
	}
	project, err := b.next(ctx, tx, state.checkpoint)
	if err != nil {
		return err
	}
	id := b.workspaceID
	coverage, args := recordJournalCoverageSQL(tx, b.workspace)
	query := "SELECT " + coverage + `,CASE WHEN EXISTS(SELECT 1 FROM record_journal WHERE workspace_id=? AND seq IS NULL)
        OR EXISTS(SELECT 1 FROM record_journal_event_pending WHERE workspace_id=?) THEN 1 ELSE 0 END,
        COALESCE((SELECT head FROM workspace_record_journal_heads WHERE workspace_id=?),0),
        COALESCE((SELECT pruned FROM workspace_record_journal_heads WHERE workspace_id=?),0)`
	var gaps, pending int
	var head, pruned int64
	if err := tx.QueryRowContext(ctx, query, append(args, id, id, id, id)...).Scan(&gaps, &pending, &head, &pruned); err != nil {
		return err
	}
	if gaps != 0 || pending != 0 || pruned < 0 || pruned > head {
		return ErrRecordJournalCoverage
	}
	if b.generation == "" {
		b.state, b.project, b.generation, b.head = state, project, generation, head
	} else if head != b.head || project != b.project {
		return ErrConcurrentWrite
	}
	return nil
}

func (s *SQLiteStore) applyProjectCompact(ctx context.Context, b *projectCompactAttempt) (err error) {
	if !s.RecordJournalReady() {
		return ErrRecordJournalUnavailable
	}
	if b == nil || b.owner == nil || b.owner.closed || b.owner.store != s || b.generation == "" || !validProjectChildID(b.project) || b.state.phase != projectSplitCompact || b.verified != (len(b.data) == 0) {
		return ErrMetadataRecordQuery
	}
	options := recordWriteTxOptions
	share, exclusive := " FOR SHARE NOWAIT", " FOR UPDATE NOWAIT"
	if s.dialect == "sqlite" {
		options = nil
		share, exclusive = "", ""
	}
	tx, err := s.db.BeginTx(ctx, options)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	defer func() {
		if err != nil && !tx.commitStarted && (databaseLockWait(err) || DatabaseErrorCode(err) == "mysql_3572" || sqliteBusy(err) || databaseDeadlock(err) || errors.Is(err, sql.ErrNoRows)) {
			err = errors.Join(ErrConcurrentWrite, err)
		}
	}()
	if tx.dialect == "sqlite" {
		if _, err := tx.ExecContext(ctx, "UPDATE project_split_state SET phase=phase WHERE workspace_id=? AND phase=?", b.workspaceID, projectSplitCompact); err != nil {
			return err
		}
	}
	if err := b.root(ctx, tx, share); err != nil {
		return err
	}
	size, version, err := s.projectSplitParentHead(ctx, tx, b.workspace, b.project, exclusive, exclusive)
	if err != nil {
		return err
	}
	if size != b.size || version != b.version {
		return ErrConcurrentWrite
	}
	progress, err := b.progressVersion(ctx, tx, share)
	if err != nil {
		return err
	}
	if progress != b.progress {
		return ErrConcurrentWrite
	}
	if err := b.observe(ctx, tx, exclusive, share); err != nil {
		return err
	}
	if err := checkDisplayVersion(ctx, tx, b.workspace, b.directory); err != nil {
		return err
	}
	if !b.verified {
		result, err := tx.ExecContext(ctx, "UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field=? AND record_key=?", b.data, b.workspace, "projects", b.project)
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
		tx.metadataWritten = true
	}
	next := projectSplitState{phase: projectSplitCompact, checkpoint: b.project}
	if err := tx.advanceProjectSplitState(ctx, b.workspaceID, b.state, next); err != nil {
		return err
	}
	return tx.commitChecked(nil, func() error {
		if b.verified {
			return nil
		}
		return b.checkDelta(ctx, tx)
	})
}

// A deferred catalog repair or a coarse invalidation is insufficient. The
// single replacement must be visible as exactly one parent record delta.
func (b *projectCompactAttempt) checkDelta(ctx context.Context, tx *sqlTx) error {
	if tx.journalToken == "" {
		return ErrRecordJournalCoverage
	}
	var pending int
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM record_journal_dirty WHERE tx_id=?", tx.journalToken).Scan(&pending); err != nil {
		return err
	}
	if pending != 0 {
		return ErrRecordJournalCoverage
	}
	var version int64
	if err := tx.QueryRowContext(ctx, "SELECT version FROM record_versions WHERE workspace_key=? AND field='projects' AND record_key=? AND deleted=0", b.workspace, b.project).Scan(&version); err != nil {
		return err
	}
	if version <= b.version {
		return ErrRecordJournalCoverage
	}
	where := "workspace_id=? AND seq=?"
	var key any = b.head + 1
	if tx.dialect != "sqlite" {
		if len(tx.sequencing) != 1 || tx.sequencing[0].workspaceID != b.workspaceID {
			return ErrRecordJournalCoverage
		}
		where, key = "workspace_id=? AND id=? AND seq IS NULL", tx.sequencing[0].eventID
	}
	var raw []byte
	if err := tx.QueryRowContext(ctx, "SELECT payload FROM record_journal WHERE "+where+" AND LENGTH(payload)<=?", b.workspaceID, key, recordJournalMaxBytes).Scan(&raw); err != nil {
		return err
	}
	var change CommittedChange
	want := RecordDelta{Key: RecordKey{Kind: "projects", ID: b.project}, Version: strconv.FormatInt(version, 10)}
	if err := json.Unmarshal(raw, &change); err != nil || len(change.Invalidations) != 0 || len(change.Records) != 1 || change.Records[0] != want {
		return ErrRecordJournalCoverage
	}
	return nil
}

type projectSplitPass struct {
	batches, completed, written int
	exhausted                   bool
}

// Fixtures establish phase 4 directly. A pass never performs the transition.
func projectCompactFixture(t *testing.T, projects ...domain.Project) scaleFixture {
	t.Helper()
	f := verifiedProjectFixture(t, projects...)
	if _, err := f.db.ExecContext(t.Context(), "UPDATE project_split_state SET phase=?,checkpoint='' WHERE workspace_id=?", projectSplitCompact, f.data.Workspace.ID); err != nil {
		t.Fatal(err)
	}
	return f
}

func checkProjectCompactState(t *testing.T, f scaleFixture, checkpoint string) {
	t.Helper()
	state, err := readProjectSplitState(t.Context(), f.db, f.data.Workspace.ID)
	if err != nil || state != (projectSplitState{phase: projectSplitCompact, checkpoint: checkpoint}) {
		t.Fatalf("state %+v want checkpoint %q: %v", state, checkpoint, err)
	}
}

func projectCompactData(t *testing.T, f scaleFixture, id string) []byte {
	t.Helper()
	var raw []byte
	if err := f.db.QueryRowContext(t.Context(), "SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND record_key=?", f.data.Workspace.URLKey, id).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	return raw
}
