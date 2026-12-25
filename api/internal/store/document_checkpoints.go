package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	jsoniter "github.com/json-iterator/go"
)

const (
	documentCheckpointSchemaVersion      = 37
	documentCheckpointRetrySchemaVersion = 38
)

const documentCheckpointPostgresCommit = `CASE WHEN current_setting('synchronous_commit') IN ('on','remote_apply')
	THEN current_setting('synchronous_commit') ELSE set_config('synchronous_commit','on',true) END`

const (
	MaxDocumentCheckpointBytes       = 64 << 10
	MaxDocumentCheckpointReplayBytes = 1 << 20
	MaxDocumentCheckpointEdits       = 64
	DocumentCheckpointHistoryWindow  = 30 * time.Second
)

// DocumentCheckpoint identifies a committed sequence of patches.
type DocumentCheckpoint struct {
	Workspace, DocumentID, Receipt string
	Sequence, Bytes                int
	FirstAt, UpdatedAt, RetryAt    int64
}

var ErrDocumentCheckpointConflict = errors.New("document checkpoint changed")

type DocumentCheckpointBase struct {
	Content, State   string
	Data             string
	BinaryState      []byte
	CurrentRevision  bool
	Packed           *domain.ContentRef
	Inline           bool
	InlineStreams    *DocumentCheckpointStreams
	AliasedRevisions []string
	release          func()
}

func (b *DocumentCheckpointBase) Close() {
	b.Content, b.State, b.Data, b.BinaryState = "", "", "", nil
	b.release()
}

// BeginDocumentCheckpointBase loads the three snapshot fields without decoding
// revision bodies or materializing the rich-text tree.
func (s *SQLiteStore) BeginDocumentCheckpointBase(ctx context.Context, workspace, id string, version, contentVersion int64, stateOnly bool) (*DocumentCheckpointBase, error) {
	return s.beginDocumentCheckpointBase(ctx, workspace, id, version, contentVersion, stateOnly, true)
}

// BeginDocumentBodyBase keeps a joined PATCH independent of installation,
// including when the current document is large enough for streaming.
func (s *SQLiteStore) BeginDocumentBodyBase(ctx context.Context, workspace, id string, version, contentVersion int64) (*DocumentCheckpointBase, error) {
	return s.beginDocumentCheckpointBase(ctx, workspace, id, version, contentVersion, true, false)
}

func (s *SQLiteStore) beginDocumentCheckpointBase(ctx context.Context, workspace, id string, version, contentVersion int64, stateOnly, installed bool) (*DocumentCheckpointBase, error) {
	tx, err := s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	const record = ` FROM workspace_metadata_records WHERE workspace_key=? AND field='documents' AND record_key=?`
	var size int64
	if err := tx.QueryRowContext(ctx, `SELECT `+metadataByteLength(s.dialect, "data")+record, workspace, id).Scan(&size); err != nil {
		return nil, err
	}
	if size < 1 || size > int64(metadataWorkBytes())/5 {
		return nil, ErrMetadataWorkBudget
	}
	if installed && stateOnly && size >= checkpointDocumentStreamBytes {
		stamp, err := readMetadataStamp(ctx, tx, workspace)
		if err != nil {
			return nil, err
		}
		return s.beginInstalledCheckpointBase(ctx, workspace, id, version, contentVersion, stamp)
	}
	_, release, err := s.tryAdmitAdditionalMetadataWork(ctx, int(size)*5)
	if err != nil {
		return nil, err
	}
	ok := false
	var releasePacked func()
	defer func() {
		if !ok {
			release()
			if releasePacked != nil {
				releasePacked()
			}
		}
	}()
	var raw []byte
	if err := tx.QueryRowContext(ctx, `SELECT data`+record, workspace, id).Scan(&raw); err != nil {
		return nil, err
	}
	var body struct {
		Content        string             `json:"content"`
		State          string             `json:"contentState"`
		Data           json.RawMessage    `json:"contentData"`
		Version        int64              `json:"version"`
		ContentVersion int64              `json:"contentVersion"`
		Title          string             `json:"title"`
		Packed         *domain.ContentRef `json:"_documentBody"`
		Revisions      []struct {
			ID        string          `json:"id"`
			Title     string          `json:"title"`
			Content   string          `json:"content"`
			Offloaded json.RawMessage `json:"_offloaded"`
		} `json:"revisions"`
	}
	if err := jsoniter.ConfigCompatibleWithStandardLibrary.Unmarshal(raw, &body); err != nil {
		return nil, err
	}
	if body.Version != version || body.ContentVersion != contentVersion {
		return nil, ErrDocumentCheckpointConflict
	}
	var rich string
	var binary []byte
	if body.Packed == nil {
		rich = string(body.Data)
	} else {
		manifest, err := readPackedDocumentManifest(ctx, tx, workspace, body.Packed.Key)
		if err != nil {
			return nil, err
		}
		size, err := manifest.wireSize()
		if err != nil || size != body.Packed.Size {
			return nil, ErrMetadataRecordQuery
		}
		if stateOnly {
			size, err = manifest[1].wireSize()
			if err != nil {
				return nil, err
			}
		}
		if size > (metadataWorkBytes()-8<<20)/3 {
			return nil, ErrMetadataWorkBudget
		}
		_, releasePacked, err = s.tryAdmitAdditionalMetadataWork(ctx, size*3+8<<20)
		if err != nil {
			return nil, err
		}
		for i, field := range manifest {
			if len(field.Parts) == 0 || stateOnly && i != 1 {
				continue
			}
			width, _ := field.wireSize()
			switch i {
			case 0:
				body.Content, err = field.readString(ctx, tx, workspace, width)
			case 1:
				if stateOnly && field.Binary {
					binary, err = field.readParts(ctx, tx, workspace)
				} else {
					body.State, err = field.readString(ctx, tx, workspace, width)
				}
			case 2:
				rich, err = field.readRawString(ctx, tx, workspace, width)
			}
			if err != nil {
				return nil, err
			}
		}
	}
	var current bool
	var aliases []string
	for _, revision := range body.Revisions {
		if string(revision.Offloaded) == `{"body":"document"}` {
			aliases = append(aliases, revision.ID)
		}
	}
	if len(body.Revisions) > 0 {
		head := body.Revisions[0]
		current = head.Title == body.Title && (string(head.Offloaded) == `{"body":"document"}` ||
			len(head.Offloaded) == 0 && head.Content == body.Content)
	}
	ok = true
	return &DocumentCheckpointBase{
		Content: body.Content, State: body.State, Data: rich, BinaryState: binary, CurrentRevision: current,
		Packed: body.Packed, Inline: body.Packed == nil && size >= packedDocumentMin, AliasedRevisions: aliases,
		release: func() {
			release()
			if releasePacked != nil {
				releasePacked()
			}
		},
	}, nil
}

func (s *SQLiteStore) createDocumentCheckpointSchema(ctx context.Context) error {
	blob := "BLOB"
	options := ""
	switch s.dialect {
	case "postgres":
		blob = "BYTEA"
	case "mysql":
		blob = "MEDIUMBLOB"
		options = " ENGINE=InnoDB"
	}
	return s.applyMigrationStatements(ctx, []string{`CREATE TABLE IF NOT EXISTS document_checkpoints(
		workspace_key VARCHAR(191) NOT NULL,
		document_id VARCHAR(191) NOT NULL,
		sequence_no INTEGER NOT NULL,
		receipt VARCHAR(64) NOT NULL,
		payload ` + blob + ` NOT NULL,
		total_bytes INTEGER NOT NULL,
		first_at BIGINT NOT NULL,
		updated_at BIGINT NOT NULL,
		PRIMARY KEY(workspace_key,document_id,sequence_no)
	)` + options})
}

func (s *SQLiteStore) addDocumentCheckpointRetryAt(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `ALTER TABLE document_checkpoints ADD COLUMN retry_at BIGINT NOT NULL DEFAULT 0`)
	if err != nil {
		message := strings.ToLower(err.Error())
		if strings.Contains(message, "duplicate column") || strings.Contains(message, "already exists") {
			return nil
		}
	}
	return err
}

func (s *SQLiteStore) DocumentCheckpointRecoveryEnabled() bool {
	return s.db.recoverDocumentCheckpoints.Load()
}

func (s *SQLiteStore) DocumentCheckpointsAvailable() bool {
	return s.db.documentCheckpointRollout.Load() && s.db.documentCheckpointsRequested && s.DocumentCheckpointRecoveryEnabled()
}

func (s *SQLiteStore) configureDocumentCheckpointRecovery(ctx context.Context) error {
	if s.db.documentCheckpointsRequested && s.db.documentCheckpointRollout.Load() {
		s.db.recoverDocumentCheckpoints.Store(true)
		return nil
	}
	pending, err := s.hasDocumentCheckpoints(ctx)
	if err != nil {
		return err
	}
	if pending {
		warnPendingDocumentCheckpoints(ctx)
	}
	if s.db.documentCheckpointsRequested {
		slog.InfoContext(ctx, "document checkpoint acceptance awaits writer rollout confirmation. After upgrading all writers, run `flow-api documents confirm-rollout`")
	}
	// With acceptance requested, arm recovery before serving so every
	// upgraded replica can read and guard receipts as soon as a peer sees
	// confirmation. The rollout marker still gates accepting new receipts.
	s.db.recoverDocumentCheckpoints.Store(pending || s.db.documentCheckpointsRequested)
	return nil
}

func warnPendingDocumentCheckpoints(ctx context.Context) {
	slog.WarnContext(ctx, "document checkpoint acceptance is off and pending receipts remain. Drain them before running `flow-api documents unpack`")
}

func (s *SQLiteStore) hasDocumentCheckpoints(ctx context.Context) (bool, error) {
	err := s.db.QueryRowContext(ctx, `SELECT 1 FROM document_checkpoints LIMIT 1`).Scan(new(int))
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// StopDocumentCheckpointRecoveryIfDrained retires the recovery-only mode after
// a coordinated rollback. All writers must have acceptance disabled first.
func (s *SQLiteStore) StopDocumentCheckpointRecoveryIfDrained(ctx context.Context) (bool, error) {
	if s.db.documentCheckpointsRequested {
		return false, nil
	}
	pending, err := s.hasDocumentCheckpoints(ctx)
	if err != nil || pending {
		return false, err
	}
	s.db.recoverDocumentCheckpoints.Store(false)
	return true, nil
}

// A fold may install the current body and write the previous version and
// search text in the same transaction. Keep room for both bodies and headers.
func (s *SQLiteStore) DocumentCheckpointFoldLimit() int64 {
	return max(0, min(s.MetadataRecordBytesLimit()/2, int64(s.db.maxTransactionBytes)/3)-(256<<10))
}

func (d *sqlDatabase) beginDurableCheckpointTx(ctx context.Context, options *sql.TxOptions) (*sqlTx, func(), error) {
	// SQLite selects durability per connection, outside a transaction.
	// Both appending and removing receipts need a durable commit so that
	// a completed drain can be used as the rollback boundary.
	conn, err := d.DB.Conn(ctx)
	if err != nil {
		return nil, nil, err
	}
	reset := func() {
		resetCtx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if _, err := conn.ExecContext(resetCtx, `PRAGMA synchronous=NORMAL`); err != nil {
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
		_ = conn.Close()
	}
	if _, err := conn.ExecContext(ctx, `PRAGMA synchronous=FULL`); err != nil {
		reset()
		return nil, nil, err
	}
	tx, err := conn.BeginTx(ctx, options)
	if err != nil {
		reset()
		return nil, nil, err
	}
	return &sqlTx{Tx: tx, dialect: d.dialect, database: d, maxTransactionBytes: d.maxTransactionBytes, ctx: ctx}, reset, nil
}

func (s *SQLiteStore) beginDocumentCheckpointWrite(ctx context.Context) (*sqlTx, func(), error) {
	if s.dialect == "sqlite" {
		return s.db.beginDurableCheckpointTx(ctx, s.recordTxOptions())
	}
	tx, err := s.db.BeginTx(ctx, s.recordTxOptions())
	return tx, func() {}, err
}

func requireDocumentCommitDurability(ctx context.Context, tx *sqlTx) error {
	switch tx.dialect {
	case "postgres":
		var fsync string
		if err := tx.QueryRowContext(ctx, `SELECT current_setting('fsync'),`+documentCheckpointPostgresCommit).
			Scan(&fsync, new(string)); err != nil {
			return err
		}
		if fsync != "on" {
			return ErrBoundedMetadataCoverage
		}
	case "mysql":
		var flush, binlog, syncBinlog int
		if err := tx.QueryRowContext(ctx, `SELECT @@GLOBAL.innodb_flush_log_at_trx_commit,@@GLOBAL.log_bin,@@GLOBAL.sync_binlog`).
			Scan(&flush, &binlog, &syncBinlog); err != nil {
			return err
		}
		if flush != 1 || binlog != 0 && syncBinlog != 1 {
			return ErrBoundedMetadataCoverage
		}
	}
	return nil
}

// StageDocumentCheckpoint binds the patch to the same installed snapshot the
// caller authorized and validated. The document row serializes this insert
// against ordinary writers and against folds on other replicas.
func (s *SQLiteStore) StageDocumentCheckpoint(ctx context.Context, read *DocumentRead, id, parent string, payload []byte, update DocumentCollaborationUpdate) (DocumentCheckpoint, error) {
	var checkpoint DocumentCheckpoint
	if !s.DocumentCheckpointsAvailable() ||
		read == nil || read.owner == nil || read.owner.store != s ||
		len(read.Data.Documents) != 1 || read.Data.Documents[0].ID != id ||
		len(payload) == 0 || len(payload) > MaxDocumentCheckpointBytes ||
		update.DocumentID != firstNonEmptyString(read.Data.Documents[0].CollaborationID, id) ||
		len(update.Data) == 0 || len(update.Data) > MaxDocumentCheckpointBytes {
		return checkpoint, ErrBoundedMetadataCoverage
	}
	workspace := read.Data.Workspace.URLKey
	tx, closeConn, err := s.beginDocumentCheckpointWrite(ctx)
	if err != nil {
		return checkpoint, err
	}
	defer closeConn()
	defer tx.Rollback()
	if err := requireDocumentCommitDurability(ctx, tx); err != nil {
		return checkpoint, err
	}
	// SQLite's writer transaction already excludes concurrent mutations.
	lock := ""
	if s.dialect != "sqlite" {
		lock = " FOR UPDATE"
	}
	var present int
	if err := tx.QueryRowContext(ctx, `SELECT 1 FROM workspace_metadata_records WHERE workspace_key=? AND field='documents' AND record_key=?`+lock, workspace, id).Scan(&present); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return checkpoint, ErrDocumentCheckpointConflict
		}
		return checkpoint, err
	}
	if err := checkRecordJournalCoverage(ctx, tx, workspace); err != nil {
		return checkpoint, err
	}
	// Lock the authorization epoch through commit. Policy or membership
	// mutations that entered before this request cannot escape the check.
	// A checkpoint writes only its own tables, never a policy row, so it
	// holds the epoch shared: checkpoints of other documents run together.
	// (On MySQL the seeding INSERT IGNORE already share-locks an existing
	// row; an exclusive read after it was a lock upgrade.)
	if _, err := tx.ExecContext(ctx, `INSERT INTO workspace_authz_epochs(workspace_id,epoch) VALUES(?,0) ON CONFLICT DO NOTHING`, read.stamp.workspaceID); err != nil {
		return checkpoint, err
	}
	var locked int64
	if err := tx.QueryRowContext(ctx, `SELECT epoch FROM workspace_authz_epochs WHERE workspace_id=?`+authzEpochLockClause(s.dialect, authzEpochShared), read.stamp.workspaceID).Scan(&locked); err != nil {
		return checkpoint, err
	}
	epoch, err := readAuthzEpoch(ctx, tx, read.stamp.workspaceID)
	if err != nil {
		return checkpoint, err
	}
	stamp, err := readMetadataStamp(ctx, tx, workspace)
	if err != nil {
		return checkpoint, err
	}
	if stamp != read.stamp || epoch != read.epoch {
		return checkpoint, ErrDocumentCheckpointConflict
	}
	var previousAt int64
	err = tx.QueryRowContext(ctx, `SELECT receipt,sequence_no,total_bytes,first_at,updated_at FROM document_checkpoints WHERE workspace_key=? AND document_id=? ORDER BY sequence_no DESC LIMIT 1`+lock, workspace, id).
		Scan(&checkpoint.Receipt, &checkpoint.Sequence, &checkpoint.Bytes, &checkpoint.FirstAt, &previousAt)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return DocumentCheckpoint{}, err
	}
	if checkpoint.Receipt != parent || checkpoint.Sequence >= MaxDocumentCheckpointEdits || checkpoint.Bytes+len(payload) > MaxDocumentCheckpointReplayBytes {
		return DocumentCheckpoint{}, ErrDocumentCheckpointConflict
	}
	checkpoint.Workspace, checkpoint.DocumentID = workspace, id
	checkpoint.UpdatedAt = max(time.Now().UnixMilli(), previousAt)
	if checkpoint.Sequence == 0 {
		checkpoint.FirstAt = checkpoint.UpdatedAt
	} else if checkpoint.UpdatedAt-previousAt >= DocumentCheckpointHistoryWindow.Milliseconds() ||
		checkpoint.UpdatedAt-checkpoint.FirstAt >= time.Hour.Milliseconds() {
		// A sequence installs one revision. Keep the previous window
		// available to fold before accepting edits in the next one.
		return DocumentCheckpoint{}, ErrDocumentCheckpointConflict
	}
	checkpoint.Receipt = idgen.New("dcp_")
	checkpoint.Sequence++
	checkpoint.Bytes += len(payload)
	if _, err := tx.ExecContext(ctx, `INSERT INTO document_checkpoints(workspace_key,document_id,sequence_no,receipt,payload,total_bytes,first_at,updated_at)
		VALUES(?,?,?,?,?,?,?,?)`, workspace, id, checkpoint.Sequence, checkpoint.Receipt,
		payload, checkpoint.Bytes, checkpoint.FirstAt, checkpoint.UpdatedAt); err != nil {
		return DocumentCheckpoint{}, err
	}
	// Joins recover from the same log even if they already have the
	// installed version. Publish the update atomically with its receipt.
	if _, err := tx.ExecContext(ctx, `INSERT INTO document_collaboration_updates(update_id,workspace_key,document_id,client_id,update_data,created_at)
		VALUES(?,?,?,?,?,?)`, checkpoint.Receipt, workspace, update.DocumentID, update.ClientID, update.Data,
		formatStoredTime(time.Now().UTC())); err != nil {
		return DocumentCheckpoint{}, err
	}
	if err := tx.Commit(); err != nil {
		return DocumentCheckpoint{}, err
	}
	return checkpoint, nil
}

const documentCheckpointColumns = `workspace_key,document_id,receipt,sequence_no,total_bytes,first_at,updated_at,retry_at`

func (s *SQLiteStore) DocumentCheckpoint(ctx context.Context, workspace, id string) (DocumentCheckpoint, error) {
	var checkpoint DocumentCheckpoint
	err := s.db.QueryRowContext(ctx, `SELECT `+documentCheckpointColumns+`
		FROM document_checkpoints WHERE workspace_key=? AND document_id=? ORDER BY sequence_no DESC LIMIT 1`, workspace, id).
		Scan(&checkpoint.Workspace, &checkpoint.DocumentID, &checkpoint.Receipt, &checkpoint.Sequence, &checkpoint.Bytes, &checkpoint.FirstAt, &checkpoint.UpdatedAt, &checkpoint.RetryAt)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return checkpoint, err
}

// DocumentCheckpointForRef resolves exact IDs and document aliases without
// selecting a body. The usual resource reader still authorizes the request.
func (s *SQLiteStore) DocumentCheckpointForRef(ctx context.Context, workspace, ref string) (DocumentCheckpoint, error) {
	head, err := s.DocumentCheckpoint(ctx, workspace, ref)
	if err != nil || head.Receipt != "" {
		return head, err
	}
	if err := s.db.QueryRowContext(ctx, `SELECT 1 FROM document_checkpoints WHERE workspace_key=? LIMIT 1`, workspace).Scan(new(int)); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return head, nil
		}
		return head, err
	}
	var id string
	suffix := domain.SlugSuffix(ref)
	err = s.db.QueryRowContext(ctx, `SELECT r.record_key FROM metadata_catalog_relations r
		JOIN metadata_catalog c ON c.workspace_key=r.workspace_key AND c.field=r.field AND c.record_key=r.record_key
		WHERE r.workspace_key=? AND r.field='documents'
		AND ((r.relation IN ('id','slugId','previousSlugIds') AND r.value_hash=?)
			OR (r.relation='slugSuffix' AND r.value_hash=?))
		ORDER BY CASE r.relation WHEN 'id' THEN 0 WHEN 'slugId' THEN 1 WHEN 'previousSlugIds' THEN 2 ELSE 3 END,
			c.collection_order LIMIT 1`, workspace, metadataFingerprint([]byte(ref)), metadataFingerprint([]byte(suffix))).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return head, nil
	}
	if err != nil {
		return head, err
	}
	return s.DocumentCheckpoint(ctx, workspace, id)
}

func (s *SQLiteStore) WalkDocumentCheckpoints(ctx context.Context, head DocumentCheckpoint, visit func([]byte) error) error {
	rows, err := s.db.QueryContext(ctx, `SELECT sequence_no,receipt,payload FROM document_checkpoints
		WHERE workspace_key=? AND document_id=? AND sequence_no<=? ORDER BY sequence_no`, head.Workspace, head.DocumentID, head.Sequence)
	if err != nil {
		return err
	}
	defer rows.Close()
	sequence, bytes, receipt := 0, 0, ""
	for rows.Next() {
		var payload []byte
		var ordinal int
		if err := rows.Scan(&ordinal, &receipt, &payload); err != nil {
			return err
		}
		if ordinal != sequence+1 || len(payload) > MaxDocumentCheckpointBytes || len(payload) > MaxDocumentCheckpointReplayBytes-bytes {
			return ErrDocumentCheckpointConflict
		}
		sequence, bytes = ordinal, bytes+len(payload)
		if err := visit(payload); err != nil {
			return err
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if sequence != head.Sequence || receipt != head.Receipt || bytes != head.Bytes {
		return ErrDocumentCheckpointConflict
	}
	return nil
}

// NextDocumentCheckpoint picks one eligible row. The fold checks its receipt
// again in the write transaction, so no worker lease survives a crash.
func (s *SQLiteStore) NextDocumentCheckpoint(ctx context.Context, now, idle, oldest time.Time) (DocumentCheckpoint, error) {
	var checkpoint DocumentCheckpoint
	query := `SELECT ` + documentCheckpointColumns + ` FROM document_checkpoints p
		WHERE retry_at<=? AND (updated_at<=? OR first_at<=?) AND NOT EXISTS (
			SELECT 1 FROM document_checkpoints newer WHERE newer.workspace_key=p.workspace_key
			AND newer.document_id=p.document_id AND newer.sequence_no>p.sequence_no)`
	err := s.db.QueryRowContext(ctx, query+` ORDER BY updated_at,workspace_key,document_id LIMIT 1`, now.UnixMilli(), idle.UnixMilli(), oldest.UnixMilli()).
		Scan(&checkpoint.Workspace, &checkpoint.DocumentID, &checkpoint.Receipt, &checkpoint.Sequence, &checkpoint.Bytes, &checkpoint.FirstAt, &checkpoint.UpdatedAt, &checkpoint.RetryAt)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return checkpoint, err
}

func (s *SQLiteStore) DeferDocumentCheckpoint(ctx context.Context, checkpoint DocumentCheckpoint, until time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE document_checkpoints SET retry_at=?
		WHERE workspace_key=? AND document_id=? AND sequence_no=? AND receipt=?`,
		until.UnixMilli(), checkpoint.Workspace, checkpoint.DocumentID, checkpoint.Sequence, checkpoint.Receipt)
	return err
}

func (s *SQLiteStore) CountDeferredDocumentCheckpoints(ctx context.Context) (int64, error) {
	var count int64
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM document_checkpoints p WHERE retry_at>0 AND NOT EXISTS (
		SELECT 1 FROM document_checkpoints newer WHERE newer.workspace_key=p.workspace_key
		AND newer.document_id=p.document_id AND newer.sequence_no>p.sequence_no)`).Scan(&count)
	return count, err
}

// NextWorkspaceDocumentCheckpoint enumerates document IDs in key order
// without holding a reader across a fold. Concurrent appends to one document
// cannot make a workspace read revisit that document indefinitely.
func (s *SQLiteStore) NextWorkspaceDocumentCheckpoint(ctx context.Context, workspace, after string) (string, error) {
	var id string
	err := s.db.QueryRowContext(ctx, `SELECT document_id FROM document_checkpoints
		WHERE workspace_key=? AND document_id>? ORDER BY document_id LIMIT 1`, workspace, after).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return id, err
}

func (s *SQLiteStore) ClearDocumentCheckpoint(ctx context.Context, checkpoint DocumentCheckpoint) error {
	tx, release, err := s.beginDocumentCheckpointWrite(ctx)
	if err != nil {
		return err
	}
	defer release()
	defer tx.Rollback()
	lock := ""
	if s.dialect != "sqlite" {
		lock = " FOR UPDATE"
	}
	var present int
	if err := tx.QueryRowContext(ctx, `SELECT 1 FROM workspace_metadata_records WHERE workspace_key=? AND field='documents' AND record_key=?`+lock,
		checkpoint.Workspace, checkpoint.DocumentID).Scan(&present); err != nil {
		return err
	}
	if err := tx.consumeDocumentCheckpoint(checkpoint); err != nil {
		return err
	}
	return tx.Commit()
}

type documentCheckpointKey struct{}

func WithDocumentCheckpoint(ctx context.Context, checkpoint DocumentCheckpoint) context.Context {
	return context.WithValue(ctx, documentCheckpointKey{}, checkpoint)
}

// finishDocumentCheckpoint runs before the journal consumes the changed keys.
// A canonical write cannot replace or delete an acknowledged base while a
// patch waits to fold. A fold consumes exactly its receipt in the same commit.
func (tx *sqlTx) finishDocumentCheckpoint() error {
	// A refresh can inherit the fold's receipt. Its read snapshot ends
	// before the document writer starts the transaction that consumes it.
	if tx.readOnly && tx.journalToken == "" {
		return nil
	}
	ctx := tx.context()
	checkpoint, folding := ctx.Value(documentCheckpointKey{}).(DocumentCheckpoint)
	if fold := checkpointDocumentWrite(ctx); folding && fold != nil && fold.hasBase() && !tx.checkpointPacked {
		return ErrDocumentCheckpointConflict
	}
	if tx.journalToken == "" {
		if folding {
			return ErrDocumentCheckpointConflict
		}
		return nil
	}
	// No dirty document can join a checkpoint for this transaction.
	// Once uncertain, keep probing even after a savepoint rollback.
	if !folding && !tx.mayDirtyDocuments && !tx.journalRepair && tx.database.journalCommitHook.Load() == nil {
		return nil
	}
	// Avoid opening the dirty-key cursor on databases that have no pending
	// work. Rollback nodes must still make this check with acceptance off.
	if !folding {
		var present int
		err := tx.QueryRowContext(ctx, `SELECT 1 FROM document_checkpoints LIMIT 1`).Scan(&present)
		if errors.Is(err, sql.ErrNoRows) && tx.dialect != "mysql" {
			return nil
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	// SQLite can keep its first few dirty keys in the inline journal.
	dirty := `SELECT workspace_key,record_key FROM record_journal_dirty WHERE tx_id=? AND field='documents'`
	if tx.dialect == "sqlite" {
		dirty += ` UNION SELECT json_extract(k.value,'$.workspace'),json_extract(k.value,'$.id')
			FROM record_journal_context c,json_each(c.keys) k WHERE c.id=1 AND json_extract(k.value,'$.field')='documents'`
	}
	query := `SELECT p.workspace_key,p.document_id FROM document_checkpoints p JOIN (` + dirty + `) d
		ON p.workspace_key=d.workspace_key AND p.document_id=d.record_key`
	lock := " LIMIT 1"
	if tx.dialect != "sqlite" {
		lock += " FOR UPDATE"
	}
	var workspace, id string
	if folding {
		err := tx.QueryRowContext(ctx, query+` WHERE p.workspace_key<>? OR p.document_id<>?`+lock, tx.journalToken,
			checkpoint.Workspace, checkpoint.DocumentID).Scan(&workspace, &id)
		if !errors.Is(err, sql.ErrNoRows) {
			return errors.Join(ErrDatabaseWriteBusy, ErrDocumentCheckpointConflict, err)
		}
	}
	err := tx.QueryRowContext(ctx, query+lock, tx.journalToken).Scan(&workspace, &id)
	if errors.Is(err, sql.ErrNoRows) && !folding {
		return nil
	}
	if err == nil && !folding {
		// The commit check found a pending receipt. The transaction rolls
		// back before its caller can fold that receipt and retry.
		return errors.Join(ErrDatabaseWriteBusy, ErrDocumentSavePendingCheckpoint)
	}
	if err != nil || workspace != checkpoint.Workspace || id != checkpoint.DocumentID {
		return errors.Join(ErrDatabaseWriteBusy, ErrDocumentCheckpointConflict, err)
	}
	return tx.consumeDocumentCheckpoint(checkpoint)
}

func (tx *sqlTx) consumeDocumentCheckpoint(checkpoint DocumentCheckpoint) error {
	ctx := tx.context()
	lock := ""
	if tx.dialect != "sqlite" {
		lock = " FOR UPDATE"
	}
	var receipt string
	err := tx.QueryRowContext(ctx, `SELECT receipt FROM document_checkpoints WHERE workspace_key=? AND document_id=? ORDER BY sequence_no DESC LIMIT 1`+lock,
		checkpoint.Workspace, checkpoint.DocumentID).Scan(&receipt)
	if errors.Is(err, sql.ErrNoRows) || err == nil && receipt != checkpoint.Receipt {
		return ErrDocumentCheckpointConflict
	}
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM document_collaboration_updates WHERE workspace_key=? AND update_id IN (
		SELECT receipt FROM document_checkpoints WHERE workspace_key=? AND document_id=?)`,
		checkpoint.Workspace, checkpoint.Workspace, checkpoint.DocumentID); err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `DELETE FROM document_checkpoints WHERE workspace_key=? AND document_id=?`, checkpoint.Workspace, checkpoint.DocumentID)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err == nil && count != int64(checkpoint.Sequence) {
		return fmt.Errorf("%w: checkpoint sequence length", ErrDocumentCheckpointConflict)
	}
	return err
}
