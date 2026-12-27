package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const documentBodyDeltaSchemaVersion = 41
const MaxDocumentBodySeedBytes = 1 << 20
const maxDocumentBodyFoldLookahead = 4096

var ErrDocumentBodyGeneration = errors.New("document collaboration generation changed")
var ErrDocumentBodyUpdateID = errors.New("document collaboration update id is already in use")

func (s *SQLiteStore) createDocumentBodyDeltaSchema(ctx context.Context) error {
	id, digest, seed := "TEXT", "BLOB", "BLOB"
	switch s.dialect {
	case "mysql":
		id, digest, seed = "VARCHAR(191)", "VARBINARY(32)", "MEDIUMBLOB"
	case "postgres":
		digest, seed = "BYTEA", "BYTEA"
	}
	return s.applyMigrationStatements(ctx, []string{
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS document_body_generations (
			workspace_key %[1]s NOT NULL, record_id %[1]s NOT NULL, collaboration_id %[1]s NOT NULL,
			seed %[2]s, PRIMARY KEY(workspace_key,record_id,collaboration_id))`, id, seed),
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS document_body_delta_receipts (
			update_id %[1]s PRIMARY KEY, workspace_key %[1]s NOT NULL, record_id %[1]s NOT NULL,
			collaboration_id %[1]s NOT NULL, actor_id %[1]s NOT NULL, digest %[2]s NOT NULL,
			created_at VARCHAR(40) NOT NULL, pending INTEGER NOT NULL DEFAULT 1)`, id, digest),
		`CREATE INDEX document_body_delta_pending_idx ON document_body_delta_receipts(pending,workspace_key,record_id,collaboration_id,created_at)`,
		`CREATE INDEX document_body_delta_record_idx ON document_body_delta_receipts(workspace_key,record_id,collaboration_id)`,
	})
}

type DocumentBodyGeneration struct {
	Workspace, RecordID, CollaborationID string
	Seed                                 []byte
}

func (s *SQLiteStore) RegisterDocumentBodyGeneration(ctx context.Context, workspace, record, collaboration string, seed []byte) error {
	if len(seed) > MaxDocumentBodySeedBytes {
		return ErrMetadataWorkBudget
	}
	if held, _ := ctx.Value(workspaceReadKey{}).(workspaceRead); held.database == s.db {
		return ErrMetadataRecordQuery
	}
	// Read the current body and its committed marker in one snapshot. The
	// marker already prevents replacement, so a rejoin needs no write lock.
	var current string
	var registered, seeded bool
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(NULLIF(`+s.jsonText("d.data", "collaborationId")+`,''),d.record_key),
		g.collaboration_id IS NOT NULL, g.seed IS NOT NULL
		FROM workspace_metadata_records d LEFT JOIN document_body_generations g
		ON g.workspace_key=d.workspace_key AND g.record_id=d.record_key AND g.collaboration_id=?
		WHERE d.workspace_key=? AND d.field='documents' AND d.record_key=?`,
		collaboration, workspace, record).Scan(&current, &registered, &seeded)
	if errors.Is(err, sql.ErrNoRows) || err == nil && current != collaboration {
		return ErrDocumentBodyGeneration
	}
	if err != nil {
		return err
	}
	if registered && (len(seed) == 0 || seeded) {
		return nil
	}

	// A first registration or missing seed must recheck under the same
	// document lock used by checkDocumentBodyReplacement.
	tx, err := s.db.BeginTx(ctx, s.recordTxOptions())
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := s.checkDocumentBodyGeneration(ctx, tx, workspace, record, collaboration); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO document_body_generations(workspace_key,record_id,collaboration_id,seed)
		VALUES(?,?,?,?) ON CONFLICT(workspace_key,record_id,collaboration_id) DO UPDATE
		SET seed=COALESCE(document_body_generations.seed,excluded.seed)`, workspace, record, collaboration, seed); err != nil {
		return err
	}
	return tx.Commit()
}

type documentBodySessionKey struct{}

// WithDocumentBodySession binds a socket append to its live browser session.
func WithDocumentBodySession(ctx context.Context, token string) context.Context {
	return context.WithValue(ctx, documentBodySessionKey{}, token)
}

type documentBodyReplacementKey struct{}

type DocumentBodyReplacement struct{ RecordID, CollaborationID string }

func WithDocumentBodyReplacement(ctx context.Context, replace *DocumentBodyReplacement) context.Context {
	return context.WithValue(ctx, documentBodyReplacementKey{}, replace)
}

func checkDocumentBodyReplacement(ctx context.Context, tx *sqlTx, workspace, id string) error {
	replace, ok := ctx.Value(documentBodyReplacementKey{}).(*DocumentBodyReplacement)
	if !ok || id != replace.RecordID {
		return nil
	}
	// Serialize the first registration and replacement on the document row.
	lock := ""
	if tx.dialect != "sqlite" {
		lock = " FOR UPDATE"
	}
	var exists int
	if err := tx.QueryRowContext(ctx, `SELECT 1 FROM workspace_metadata_records WHERE workspace_key=? AND field='documents' AND record_key=?`+lock, workspace, id).Scan(&exists); err != nil {
		return err
	}
	err := tx.QueryRowContext(ctx, `SELECT 1 FROM document_body_generations WHERE workspace_key=? AND record_id=? AND collaboration_id=?`,
		workspace, id, replace.CollaborationID).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return ErrDocumentBodyGeneration
}

// DocumentSaveBodyGeneration can rule out a joined editor with a marker
// alone. Admission excluded competing current slugs. The generation lookup
// also searches earlier slugs of joined documents, even for another ID.
func (s *SQLiteStore) DocumentSaveBodyGeneration(ctx context.Context, workspace, ref string, check DocumentSaveCheck) (DocumentBodyGeneration, error) {
	if check.Epoch != "" && check.workspace == workspace && check.document == ref && !workspaceReadPinned(ctx) && !issueRecordSQLSnapshot(ctx) && s.unjoinedSaveID(ctx, check) {
		return DocumentBodyGeneration{Workspace: workspace}, nil
	}
	return s.DocumentBodyGenerationForRef(ctx, workspace, ref)
}

func (s *SQLiteStore) unjoinedSaveID(ctx context.Context, check DocumentSaveCheck) bool {
	source, err := s.retainMetadataLogicalSource(metadataLogicalUnpinnedContext(ctx), check.workspace)
	if err != nil {
		return false
	}
	defer source.Release()
	if source.behind.Load() || source.Stamp() != check.stamp {
		return false
	}
	field, _, _ := metadataLogicalField("documents")
	index, err := buildDocumentPointIndex(ctx, source.fields[field], nil, nil)
	if err != nil || index == nil || len(index.byID[check.document]) != 1 {
		return false
	}
	if _, alias := index.aliases[check.document]; alias {
		return false
	}

	// Bind the absence of an alias to the marker's statement snapshot.
	// The writer still checks for registration under the document lock.
	coverage, args := recordJournalCoverageSQL(s.db, check.workspace)
	query := `SELECT ` + metadataStampColumns + `,EXISTS(SELECT 1 FROM document_body_generations g
		WHERE g.workspace_key=? AND g.record_id=?) FROM workspace_states WHERE ` + s.metadataRecordKeyEquals("workspace_key", "?") + ` AND (` + coverage + `)=0`
	args = append([]any{check.workspace, cacheKindMetadata, check.workspace, check.document, check.workspace}, args...)
	var stamp copyStamp
	var joined bool
	err = s.db.QueryRowContext(s.db.withCriticalReads(ctx), query, args...).Scan(&stamp.workspaceID, &stamp.revision, &joined)
	return err == nil && stamp == check.stamp && !joined
}

// DocumentBodyGenerationForRef finds the active generation's join marker on
// any replica, including before its first edit has reached the server.
func (s *SQLiteStore) DocumentBodyGenerationForRef(ctx context.Context, workspace, ref string) (generation DocumentBodyGeneration, err error) {
	if workspace == "" {
		s.mu.RLock()
		workspace = s.lastWorkspaceKey
		s.mu.RUnlock()
	}
	generation.Workspace = workspace
	if !utf8.ValidString(ref) {
		return generation, nil
	}
	// A seed can be large, and the alias query visits joined documents.
	// Keep both on the ordinary pool even for a caller with a short read context.
	if s.db.criticalPool(ctx) != nil {
		ctx = context.WithValue(ctx, criticalReadKey{}, (*sqlDatabase)(nil))
	}
	const joins = ` FROM document_body_generations g JOIN workspace_metadata_records d ON
		d.workspace_key=g.workspace_key AND d.field='documents' AND d.record_key=g.record_id`
	current := `g.workspace_key=? AND g.collaboration_id=COALESCE(NULLIF(` + s.jsonText("d.data", "collaborationId") + `,''),g.record_id)`
	lookup := `SELECT g.record_id,g.collaboration_id,g.seed` + joins + ` WHERE ` + current
	err = s.db.QueryRowContext(ctx, lookup+` AND g.record_id=?`, workspace, ref).Scan(&generation.RecordID, &generation.CollaborationID, &generation.Seed)
	if errors.Is(err, sql.ErrNoRows) {
		// The alias catalog is optional. Only inspect documents with a joined
		// generation, and let the mutation resolve the canonical ID again.
		slug := s.documentSlugMatch("d.data")
		alias := s.searchJSONArrayMember("d.data", "previousSlugIds")
		err = s.db.QueryRowContext(ctx, lookup+` AND (`+slug+` OR `+alias+`)
			ORDER BY CASE WHEN `+slug+` THEN 0 ELSE 1 END,d.collection_order LIMIT 1`, workspace, ref, ref, ref).
			Scan(&generation.RecordID, &generation.CollaborationID, &generation.Seed)
	}
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return generation, err
}

// DocumentBodySocketEpoch reads only the authority stamp. Deployments with
// the journal disabled use the metadata revision as a conservative fence.
func (s *SQLiteStore) DocumentBodySocketEpoch(ctx context.Context, workspace string) (string, error) {
	return s.documentBodySocketEpoch(ctx, s.db, workspace)
}

func (s *SQLiteStore) documentBodySocketEpoch(ctx context.Context, reader metadataRowReader, workspace string) (string, error) {
	stamp, epoch, err := s.accessStampAndEpochFrom(ctx, reader, workspace)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrAuthForbidden
	}
	if err != nil && !errors.Is(err, ErrRecordJournalUnavailable) {
		return "", err
	}
	if epoch == "" || errors.Is(err, ErrRecordJournalUnavailable) {
		epoch = "revision:" + strconv.FormatInt(stamp.revision, 10)
	}
	return stamp.workspaceID + ":" + epoch, nil
}

// AppendDocumentBodyDelta persists the attribution and the recovery update in
// one SQL transaction. A receipt survives compaction so an offline retry can
// be acknowledged without broadcasting or recording another edit.
func (s *SQLiteStore) AppendDocumentBodyDelta(ctx context.Context, workspace, record, actor, epoch string, update DocumentCollaborationUpdate) (bool, error) {
	tx, closeConn, err := s.beginDocumentCheckpointWrite(ctx)
	if err != nil {
		return false, err
	}
	defer closeConn()
	defer tx.Rollback()
	if err := requireDocumentCommitDurability(ctx, tx); err != nil {
		return false, err
	}
	lock := s.documentBodyReadLock()
	if lock != "" && !strings.Contains(epoch, ":revision:") {
		if err := lockDocumentJournalMode(ctx, tx); err != nil {
			return false, err
		}
	}
	var deadline time.Time
	if token, ok := ctx.Value(documentBodySessionKey{}).(string); ok {
		deadline, err = lockSessionLifetime(ctx, tx, workspace, token, actor)
		if err != nil {
			return false, err
		}
	}
	if err := s.checkDocumentBodyGeneration(ctx, tx, workspace, record, update.DocumentID); err != nil {
		return false, err
	}
	if lock != "" {
		if err := s.lockBodyPolicy(ctx, tx, workspace, epoch, lock); err != nil {
			return false, err
		}
	}
	currentEpoch, err := s.documentBodySocketEpoch(ctx, tx, workspace)
	if err != nil {
		return false, err
	}
	if currentEpoch != epoch {
		return false, ErrResourceAccessChanged
	}
	digest := sha256.Sum256(update.Data)
	createdAt := formatStoredTime(update.CreatedAt)
	result, err := tx.ExecContext(ctx, `INSERT INTO document_body_delta_receipts
		(update_id,workspace_key,record_id,collaboration_id,actor_id,digest,created_at) VALUES(?,?,?,?,?,?,?) ON CONFLICT DO NOTHING`,
		update.ID, workspace, record, update.DocumentID, actor, digest[:], createdAt)
	if err != nil {
		return false, err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	if count == 0 {
		var stored []byte
		err := tx.QueryRowContext(ctx, `SELECT digest FROM document_body_delta_receipts
			WHERE update_id=? AND workspace_key=? AND record_id=? AND collaboration_id=? AND actor_id=?`,
			update.ID, workspace, record, update.DocumentID, actor).Scan(&stored)
		if errors.Is(err, sql.ErrNoRows) || err == nil && !bytes.Equal(stored, digest[:]) {
			return false, ErrDocumentBodyUpdateID
		}
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO document_collaboration_updates
		(update_id,workspace_key,document_id,client_id,update_data,created_at) VALUES(?,?,?,?,?,?)`,
		update.ID, workspace, update.DocumentID, update.ClientID, update.Data, createdAt); err != nil {
		return false, err
	}
	err = tx.commitChecked(nil, func() error { return checkDocumentDeadline(deadline) })
	return tx.commitStarted, err
}

func (s *SQLiteStore) documentBodyReadLock() string {
	switch s.dialect {
	case "postgres":
		return " FOR SHARE"
	case "mysql":
		return " LOCK IN SHARE MODE"
	default:
		return ""
	}
}

func (s *SQLiteStore) checkDocumentBodyGeneration(ctx context.Context, tx *sqlTx, workspace, record, collaboration string) error {
	var current string
	err := tx.QueryRowContext(ctx, `SELECT COALESCE(NULLIF(`+s.jsonText("data", "collaborationId")+`,''),record_key)
		FROM workspace_metadata_records WHERE workspace_key=? AND field='documents' AND record_key=?`+s.documentBodyReadLock(), workspace, record).Scan(&current)
	if errors.Is(err, sql.ErrNoRows) || err == nil && current != collaboration {
		return ErrDocumentBodyGeneration
	}
	return err
}

func (s *SQLiteStore) lockDocumentBodyEpoch(ctx context.Context, tx *sqlTx, workspace, epoch, lock string) error {
	if !strings.Contains(epoch, ":revision:") {
		if err := lockDocumentJournalMode(ctx, tx); err != nil {
			return err
		}
	}
	return s.lockBodyPolicy(ctx, tx, workspace, epoch, lock)
}

func (s *SQLiteStore) lockBodyPolicy(ctx context.Context, tx *sqlTx, workspace, epoch, lock string) error {
	if strings.Contains(epoch, ":revision:") {
		// Unjournaled databases advance the metadata revision on policy writes.
		rows, err := tx.QueryContext(ctx, `SELECT revision FROM workspace_cache_revisions WHERE workspace_key=? AND kind=?`+lock, workspace, cacheKindMetadata)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
		}
		return rows.Err()
	}
	var workspaceID string
	if err := tx.QueryRowContext(ctx, `SELECT workspace_id FROM workspace_states WHERE workspace_key=?`, workspace).Scan(&workspaceID); err != nil {
		return err
	}
	var locked int64
	query := `SELECT epoch FROM workspace_authz_epochs WHERE workspace_id=?` + lock
	err := tx.QueryRowContext(ctx, query, workspaceID).Scan(&locked)
	if errors.Is(err, sql.ErrNoRows) {
		a := newSmallRecordAttempt(s, tx, nil, workspace, copyStamp{workspaceID: workspaceID}, nil)
		exclusive := lock != "" && lock == a.lock
		if err := a.reserveAuthorizationEpoch(ctx, exclusive); err != nil {
			return err
		}
		err = tx.QueryRowContext(ctx, query, workspaceID).Scan(&locked)
	}
	return err
}

type DocumentBodyDeltaHead struct {
	Workspace, RecordID, CollaborationID string
}

// DocumentBodyFoldSeed reads the exact generation named by the receipts,
// even when the document is now stored in the workspace row.
func (s *SQLiteStore) DocumentBodyFoldSeed(ctx context.Context, head DocumentBodyDeltaHead) ([]byte, error) {
	var seed []byte
	err := s.db.QueryRowContext(ctx, "SELECT seed FROM document_body_generations WHERE workspace_key=? AND record_id=? AND collaboration_id=?", head.Workspace, head.RecordID, head.CollaborationID).Scan(&seed)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return seed, err
}

// DueDocumentBodyDeltas is a bounded sweep over the durable pending index.
// The age limit makes a continuous stream eligible even without an idle gap.
func (s *SQLiteStore) DueDocumentBodyDeltas(ctx context.Context, idle, oldest time.Time) ([]DocumentBodyDeltaHead, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT workspace_key,record_id,collaboration_id FROM document_body_delta_receipts
		WHERE pending=1 GROUP BY workspace_key,record_id,collaboration_id
		HAVING MAX(created_at)<=? OR MIN(created_at)<=? ORDER BY MIN(created_at) LIMIT 16`, formatStoredTime(idle), formatStoredTime(oldest))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var heads []DocumentBodyDeltaHead
	for rows.Next() {
		var head DocumentBodyDeltaHead
		if err := rows.Scan(&head.Workspace, &head.RecordID, &head.CollaborationID); err != nil {
			return nil, err
		}
		heads = append(heads, head)
	}
	return heads, rows.Err()
}

type DocumentBodyDeltaReceipt struct {
	revision    int64
	ID, ActorID string
	CreatedAt   time.Time
}

func (s *SQLiteStore) DocumentBodyDeltaReceipts(ctx context.Context, head DocumentBodyDeltaHead) ([]DocumentBodyDeltaReceipt, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT update_id,actor_id,created_at,(SELECT COALESCE(SUM(revision),0) FROM workspace_cache_revisions WHERE workspace_key=? AND kind=?) FROM document_body_delta_receipts
		WHERE pending=1 AND workspace_key=? AND record_id=? AND collaboration_id=? ORDER BY created_at,update_id LIMIT ?`,
		head.Workspace, cacheKindMetadata, head.Workspace, head.RecordID, head.CollaborationID, maxDocumentBodyFoldLookahead)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var receipts []DocumentBodyDeltaReceipt
	for rows.Next() {
		var receipt DocumentBodyDeltaReceipt
		var created string
		if err := rows.Scan(&receipt.ID, &receipt.ActorID, &created, &receipt.revision); err != nil {
			return nil, err
		}
		receipt.CreatedAt, err = time.Parse(time.RFC3339Nano, created)
		if err != nil {
			return nil, err
		}
		receipts = append(receipts, receipt)
	}
	return receipts, rows.Err()
}

func (s *SQLiteStore) ParkDocumentBodyDeltas(ctx context.Context, head DocumentBodyDeltaHead, receipt DocumentBodyDeltaReceipt) error {
	return s.membershipWrite(ctx, func(ctx context.Context, tx *sqlTx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE document_body_delta_receipts SET pending=2 WHERE workspace_key=? AND record_id=? AND collaboration_id=? AND pending=1`, head.Workspace, head.RecordID, head.CollaborationID); err != nil {
			return err
		}
		return tx.QueryRowContext(ctx, `SELECT 1 WHERE (SELECT COALESCE(SUM(revision),0) FROM workspace_cache_revisions WHERE workspace_key=? AND kind=?)=?`, head.Workspace, cacheKindMetadata, receipt.revision).Scan(new(int))
	})
}

// CompleteDocumentBodyDeltas runs only after a snapshot covering these rows
// has committed (or their generation has been explicitly replaced).
func (s *SQLiteStore) CompleteDocumentBodyDeltas(ctx context.Context, head DocumentBodyDeltaHead, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, id := range ids {
		if _, err := tx.ExecContext(ctx, `DELETE FROM document_collaboration_updates WHERE workspace_key=? AND document_id=? AND update_id=?`,
			head.Workspace, head.CollaborationID, id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE document_body_delta_receipts SET pending=0 WHERE workspace_key=? AND collaboration_id=? AND update_id=?`,
			head.Workspace, head.CollaborationID, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}
