package store

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/telemetry"
)

// authzEpochLock is how a writer holds its workspace_authz_epochs row from
// the epoch check through commit. Every epoch change is an UPDATE of that
// row (the journal triggers, application capture, a capture-mode switch),
// so either mode keeps the epoch fixed until the writer commits.
type authzEpochLock uint8

const (
	// authzEpochShared is for writers that change no authorization policy.
	// They check the epoch together; a policy writer waits for all of them.
	authzEpochShared authzEpochLock = iota
	// authzEpochExclusive is for writers whose own statements can bump the
	// epoch. Two writers that each held the row shared and then bumped it
	// would deadlock on the upgrade, so they take it exclusively up front.
	authzEpochExclusive
	authzEpochSharedNoWait
)

// authzEpochLockClause is the row-lock suffix of an epoch read. SQLite has
// no row locks: its single writer transaction already excludes the others.
func authzEpochLockClause(dialect string, mode authzEpochLock) string {
	switch {
	case dialect == "sqlite":
		return ""
	case mode == authzEpochSharedNoWait:
		return " FOR SHARE NOWAIT"
	case mode == authzEpochExclusive:
		return " FOR UPDATE"
	default:
		// PostgreSQL and MySQL 8 both accept FOR SHARE. PostgreSQL's
		// FOR KEY SHARE would not block the epoch's non-key UPDATE.
		return " FOR SHARE"
	}
}

func readAuthzEpoch(ctx context.Context, reader metadataRowReader, workspaceID string) (string, error) {
	var epoch int64
	var generation string
	var enabled int
	query := `SELECT COALESCE((SELECT epoch FROM workspace_authz_epochs a WHERE a.workspace_id=` + recordJournalIdentity(reader, "w.workspace_id") + `),0),m.generation,m.enabled FROM workspace_states w CROSS JOIN record_journal_mode m WHERE w.workspace_id=? AND m.id=1`
	args := []any{workspaceID}
	var err error
	switch r := reader.(type) {
	case *sqlDatabase:
		err = r.scanAuthorizationRow(ctx, reader, telemetry.AuthorizationEpoch, telemetry.PresenceAccessStamp, query, args, &epoch, &generation, &enabled)
	case *sqlTx:
		err = r.database.scanAuthorizationRow(ctx, reader, telemetry.AuthorizationEpoch, telemetry.PresenceAccessStamp, query, args, &epoch, &generation, &enabled)
	default:
		err = reader.QueryRowContext(ctx, query, args...).Scan(&epoch, &generation, &enabled)
	}
	if err == nil && enabled == 0 {
		err = ErrRecordJournalUnavailable
	}
	return generation + ":" + strconv.FormatInt(epoch, 10), err
}

// AuthzEpoch always checks the live authority, including when a caller holds
// an older record-page snapshot. Consumers must stop sensitive delivery if
// this read fails. Epochs are workspace-wide; effective credential scope is
// still a separate part of every AccessContext/cache key.
func (s *SQLiteStore) AuthzEpoch(ctx context.Context, workspaceID string) (string, error) {
	if !s.db.journalReady.Load() {
		return "", ErrRecordJournalUnavailable
	}
	if snapshot, ok := ctx.Value(workspaceReadKey{}).(workspaceRead); ok && snapshot.database == s.db && s.db.Stats().MaxOpenConnections == 1 {
		// A separate live read cannot acquire SQLite's sole connection until
		// this caller releases its snapshot. Stop instead of deadlocking or
		// treating the older snapshot's epoch as current authority.
		return "", ErrRecordJournalUnavailable
	}
	ctx = context.WithValue(ctx, workspaceReadKey{}, workspaceRead{})
	return readAuthzEpoch(ctx, s.db, workspaceID)
}

type issueFamilyAccessKey struct{}

type issueFamilyAccess struct {
	workspaceID, actor, session string
	expires                     time.Time
}

// WithIssueFamilyAccess binds an editor decision to the workspace and
// credential that supplied it. Never retain the access projection.
func WithIssueFamilyAccess(ctx context.Context, view AccessContext, session string, key *domain.APIKey) context.Context {
	access := issueFamilyAccess{workspaceID: view.WorkspaceID, actor: view.PrincipalID, session: session}
	if key != nil {
		access.session = ""
		if key.ExpiresAt != nil {
			access.expires = *key.ExpiresAt
		}
	}
	return context.WithValue(WithExpectedAuthzEpoch(ctx, view.AuthzEpoch), issueFamilyAccessKey{}, access)
}

// The ordinary deletion writer has its own retained session and lifetime
// check. Other family edits take the session before their first issue lock.
func (tx *sqlTx) lockIssueFamilySession(ctx context.Context, workspace, workspaceID string) error {
	access, ok := ctx.Value(issueFamilyAccessKey{}).(issueFamilyAccess)
	if !ok {
		return nil
	}
	if access.workspaceID != workspaceID {
		return ErrAuthForbidden
	}
	tx.familyDeadline = access.expires
	if access.session != "" {
		deadline, err := lockSessionLifetime(ctx, tx, workspace, access.session, access.actor)
		if errors.Is(err, ErrAuthExpired) {
			return ErrAuthForbidden
		}
		if err != nil {
			return err
		}
		tx.familyDeadline = deadline
	}
	return nil
}

type expectedAuthzEpochKey struct{}

// WithExpectedAuthzEpoch makes a project or initiative edit commit only while the
// workspace's policy epoch is the one its caller's access was decided at. The
// write otherwise fails with ErrResourceAccessChanged before it stores
// anything, and the caller decides again. An empty epoch expects nothing.
func WithExpectedAuthzEpoch(ctx context.Context, epoch string) context.Context {
	return context.WithValue(ctx, expectedAuthzEpochKey{}, epoch)
}

// expectedAuthzEpoch is the policy epoch a transaction still has to hold.
type expectedAuthzEpoch struct{ workspaceID, epoch string }

// checkExpectedAuthzEpoch runs in the write transaction before its first
// write and refuses an edit whose access has already changed. It takes no
// lock, because the epoch row comes after the records in the order the writers
// lock rows. Other writers move the epoch without the workspace lock, so the
// transaction still owes holdExpectedAuthzEpoch.
func checkExpectedAuthzEpoch(ctx context.Context, tx *sqlTx, workspaceID string) error {
	expected, _ := ctx.Value(expectedAuthzEpochKey{}).(string)
	if expected == "" {
		return nil
	}
	current, err := readAuthzEpoch(ctx, tx, workspaceID)
	if err == nil && current != expected {
		err = ErrResourceAccessChanged
	}
	if err == nil {
		tx.expectedEpoch = &expectedAuthzEpoch{workspaceID, expected}
	}
	return err
}

// holdExpectedAuthzEpoch locks the epoch row until the transaction ends and
// compares it with the expected epoch once more. It runs once, after the
// record rows are locked and before the transaction's first statement that can
// move the epoch itself; commit does it for a transaction without one. It does
// nothing in a transaction that expects no epoch.
func (tx *sqlTx) holdExpectedAuthzEpoch(ctx context.Context) error {
	expected := tx.expectedEpoch
	if expected == nil {
		return nil
	}
	current, err := lockAuthzEpochRow(ctx, tx, expected.workspaceID, authzEpochExclusive)
	if err != nil {
		return err
	}
	if current != expected.epoch {
		return ErrResourceAccessChanged
	}
	tx.expectedEpoch = nil
	return nil
}

// holdExpectedAuthzEpochForIssues is holdExpectedAuthzEpoch before a write of
// issue rows, which moves the epoch and comes before the metadata records. The
// stored ones among the issues are locked first.
func (tx *sqlTx) holdExpectedAuthzEpochForIssues(ctx context.Context, workspace string, issues []domain.Issue) error {
	if tx.expectedEpoch == nil {
		return nil
	}
	for batch := range slices.Chunk(issues, recordFenceBatch) {
		ids := make([]string, len(batch))
		for i, issue := range batch {
			ids[i] = issue.ID
		}
		where, args := bindList("id", ids)
		if err := lockMatchingIssues(ctx, tx, workspace, where, args...); err != nil {
			return err
		}
	}
	return tx.holdExpectedAuthzEpoch(ctx)
}

// ReadMemberJournalStamp returns the journal position alongside live workspace
// membership and its epoch. Changes endpoints authorize record delivery separately.
func (s *SQLiteStore) ReadMemberJournalStamp(ctx context.Context, workspace, viewer string) (workspaceID, epoch, head string, err error) {
	if !s.RecordJournalReady() {
		return "", "", "", ErrRecordJournalUnavailable
	}
	ctx, err = s.LiveEventContext(ctx)
	if err != nil {
		return "", "", "", err
	}
	id := recordJournalIdentitySQL(s.dialect, "w.workspace_id")
	var generation string
	var number, seq int64
	var args []any
	keyMatch := indexedIdentityBind(s.dialect, "w.workspace_key", workspace, &args)
	err = scanPresenceRow(ctx, s.db, telemetry.PresenceAccessStamp, `SELECT w.workspace_id,j.generation,COALESCE(a.epoch,0),COALESCE(h.head,0)
		FROM workspace_states w
		JOIN workspace_memberships m ON m.workspace_id=w.workspace_id
		JOIN auth_users u ON u.id=m.user_id
		CROSS JOIN record_journal_mode j
		LEFT JOIN workspace_authz_epochs a ON a.workspace_id=`+id+`
		LEFT JOIN workspace_record_journal_heads h ON h.workspace_id=`+id+`
		WHERE `+keyMatch+` AND m.user_id=? AND m.status='active' AND u.active=1 AND u.deleted_at IS NULL AND j.id=1 AND j.enabled=1`,
		append(args, viewer), &workspaceID, &generation, &number, &seq)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrAuthForbidden
	}
	if err != nil {
		return "", "", "", err
	}
	return workspaceID, generation + ":" + strconv.FormatInt(number, 10), strconv.FormatInt(seq, 10), nil
}

// SessionAccessEpoch returns the current SQLite epoch if only credentials
// have changed since access was resolved. It is empty for credential-backed
// access, which always requires the full epoch.
func (s *SQLiteStore) SessionAccessEpoch(ctx context.Context, access AccessContext) string {
	if access.checkBinding(s) != nil || access.policy.key != nil {
		return ""
	}
	return s.sessionPolicyEpoch(ctx, access.WorkspaceID, access.AuthzEpoch)
}

// SessionPolicyEpoch returns the current SQLite epoch if only credentials
// have changed since authzEpoch. It is for cookie sessions only.
func (s *SQLiteStore) SessionPolicyEpoch(ctx context.Context, workspaceID, authzEpoch string) string {
	return s.sessionPolicyEpoch(ctx, workspaceID, authzEpoch)
}

func (s *SQLiteStore) sessionPolicyEpoch(ctx context.Context, workspaceID, authzEpoch string) string {
	if s.dialect != "sqlite" || !s.db.journalReady.Load() {
		return ""
	}
	if snapshot, held := ctx.Value(workspaceReadKey{}).(workspaceRead); held && snapshot.database == s.db {
		return ""
	}
	return readSQLiteSessionPolicyEpoch(ctx, s.db, workspaceID, authzEpoch)
}

func readSQLiteSessionPolicyEpoch(ctx context.Context, reader metadataRowReader, workspaceID, authzEpoch string) string {
	previousGeneration, value, ok := strings.Cut(authzEpoch, ":")
	previous, err := strconv.ParseInt(value, 10, 64)
	if !ok || err != nil || previous < 0 {
		return ""
	}
	var generation string
	var epoch, policyEpoch, capturedEpoch int64
	err = reader.QueryRowContext(ctx, `SELECT m.generation,COALESCE(a.epoch,0),COALESCE(a.policy_epoch,0),COALESCE(a.captured_epoch,0)
		FROM workspace_states w CROSS JOIN record_journal_mode m
		LEFT JOIN workspace_authz_epochs a ON a.workspace_id=w.workspace_id
		WHERE w.workspace_id=? AND m.id=1 AND m.enabled=1`, workspaceID).Scan(&generation, &epoch, &policyEpoch, &capturedEpoch)
	if err != nil || generation != previousGeneration || capturedEpoch != epoch || policyEpoch > previous || previous > epoch {
		return ""
	}
	return generation + ":" + strconv.FormatInt(epoch, 10)
}

func (s *SQLiteStore) accessStampAndEpoch(ctx context.Context, workspace string) (copyStamp, string, error) {
	return s.accessStampAndEpochFrom(ctx, s.db, workspace)
}

func (s *SQLiteStore) accessStampAndEpochFrom(ctx context.Context, reader metadataRowReader, workspace string) (copyStamp, string, error) {
	return s.readAccessStamp(ctx, reader, workspace, nil)
}

// The optional coverage result belongs to this statement's snapshot. Only
// live delivery consumes it, within the read transaction that requested it.
func (s *SQLiteStore) readAccessStamp(ctx context.Context, reader metadataRowReader, workspace string, gaps *int) (copyStamp, string, error) {
	return s.readAccessStampForWrite(ctx, reader, workspace, gaps, nil, nil)
}

// Check collection storage alongside the stamp before granting a row write.
// Old workspace rows can also lack a documents manifest until the first create.
func (s *SQLiteStore) readAccessStampForWrite(ctx context.Context, reader metadataRowReader, workspace string, gaps *int, fields *WriteCollections, save *documentSaveStamp, comment ...*int64) (copyStamp, string, error) {
	var stamp copyStamp
	if !s.db.journalReady.Load() {
		keyMatch := s.metadataRecordKeyEquals("workspace_key", "?")
		err := s.db.scanAuthorizationRow(ctx, reader, telemetry.AuthorizationStamp, telemetry.PresenceAccessStamp, `SELECT `+metadataStampColumns+` FROM workspace_states WHERE `+keyMatch, []any{workspace, cacheKindMetadata, workspace}, &stamp.workspaceID, &stamp.revision)
		return stamp, "", err
	}
	var epoch int64
	var generation string
	var enabled int
	query := `SELECT ` + metadataStampColumns + `,COALESCE((SELECT epoch FROM workspace_authz_epochs a WHERE a.workspace_id=` + recordJournalIdentitySQL(s.dialect, "workspace_states.workspace_id") + `),0),m.generation,m.enabled`
	args := []any{workspace, cacheKindMetadata}
	dest := []any{&stamp.workspaceID, &stamp.revision, &epoch, &generation, &enabled}
	if len(comment) != 0 {
		query += commentHeadSQL
		dest = append(dest, comment[0])
	}
	if fields != nil {
		if fields.Documents {
			query += "," + s.jsonText("data", metadataCollectionsKey+".documents")
			query += ",CASE WHEN " + journalNoInlineDocumentsSQL(s.dialect, "data") + " THEN 0 ELSE 1 END"
			dest = append(dest, &fields.documents, &fields.inlineDocuments)
		}
		if fields.Projects {
			query += ",CASE WHEN " + journalNoInlineArraySQL(s.dialect, "data", "projects") + " THEN 0 ELSE 1 END"
			dest = append(dest, &fields.projects)
		}
		if fields.trash != nil {
			query += "," + s.jsonText("data", metadataCollectionsKey+".trash")
			dest = append(dest, fields.trash)
		}
		if fields.Cycles {
			query += ",CASE WHEN " + journalNoInlineArraySQL(s.dialect, "data", "cycles") + " THEN 0 ELSE 1 END"
			dest = append(dest, &fields.cycles)
		}
	}
	if gaps != nil {
		coverage, values := recordJournalCoverageSQL(reader, workspace)
		query += ", (" + coverage + ")"
		args = append(args, values...)
		dest = append(dest, gaps)
	}
	join := ""
	if save != nil {
		// Match the settings and document versions to the revision
		// that certifies the copy's policy and recipient inputs.
		id := recordJournalIdentitySQL(s.dialect, "workspace_states.workspace_id")
		markers := s.recordJournalMarkersSQL("p.workspace_id="+id, "j.workspace_id="+id, "q.workspace_id="+id)
		query += `,(SELECT version FROM metadata_field_versions WHERE workspace_key=? AND field='workspaceSettings'),
			COALESCE((SELECT version FROM record_versions WHERE workspace_key=? AND field='documents' AND record_key=? AND deleted=0),0),
			projects.total,projects.live,CASE WHEN ` + markers + ` THEN 1 ELSE 0 END`
		// As in prepareReverseProjects, one range of the record_versions
		// primary key (workspace_key, field, record_key) supplies both values.
		join = ` CROSS JOIN (SELECT COALESCE(SUM(version),0) AS total,COUNT(CASE WHEN deleted=0 THEN 1 END) AS live
			FROM record_versions WHERE workspace_key=? AND field='projects') projects`
		args = append(args, workspace, workspace, save.id, workspace)
		dest = append(dest, &save.settings, &save.document, &save.projects, &save.live, &save.markers)
	}
	keyMatch := indexedIdentityBind(s.dialect, "workspace_key", workspace, &args)
	query += " FROM workspace_states CROSS JOIN record_journal_mode m" + join + " WHERE " + keyMatch + " AND m.id=1"
	err := s.db.scanAuthorizationRow(ctx, reader, telemetry.AuthorizationStamp, telemetry.PresenceAccessStamp, query, args, dest...)
	if err == nil && enabled == 0 {
		err = ErrRecordJournalUnavailable
	}
	return stamp, generation + ":" + strconv.FormatInt(epoch, 10), err
}
