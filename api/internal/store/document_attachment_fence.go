package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"unicode/utf8"

	"flow/api/internal/domain"
)

// A partial installation must never acquire a whole-source fenceState. Keep
// only the document this writer installed, on that immutable collection's
// index. A different frame, target, workspace or journal generation misses.
type documentAttachmentProof struct {
	workspaceID, generation, id string
	version                     int64
}

type documentAttachmentFence struct {
	proof                   documentAttachmentProof
	root                    int64
	epoch                   sql.NullInt64
	settings                map[string]int64
	standalone, reuseInputs bool
	size                    uint64
	canonical               bool
}

// A current slug on another document could shadow even an exact ID. Check
// the indexed negative predicate again after the journal flush, when the
// transaction has serialized with other writers of the catalog checkpoint.
// Old aliases cannot win against a current ID. Omitted summaries, duplicate
// identities and incomplete catalogs all require the exact resolver.
func (a *smallRecordAttempt) attachmentIDUnambiguous(ctx context.Context, id string) (bool, error) {
	probe, args := documentIDProbe(a.workspace, id)
	var ok int
	err := a.tx.QueryRowContext(ctx, "SELECT "+probe, args...).Scan(&ok)
	return ok == 1, err
}

func documentIDProbe(workspace, id string) (string, []any) {
	hash := metadataFingerprint([]byte(id))
	return `CASE WHEN EXISTS (
		SELECT 1 FROM metadata_catalog_collections WHERE workspace_key=? AND field='documents' AND phase=2 AND omissions=0)
		AND EXISTS (SELECT 1 FROM metadata_catalog_relations WHERE workspace_key=? AND field='documents'
			AND relation='id' AND value_hash=? AND record_key=?)
		AND NOT EXISTS (SELECT 1 FROM metadata_catalog_relations WHERE workspace_key=? AND field='documents'
			AND relation IN ('id','slugId') AND value_hash=? AND record_key<>?)
		THEN 1 ELSE 0 END`, []any{workspace, workspace, hash, id, workspace, hash, id}
}

// Read only the version on a hit. If another replica replaced this specific
// record, refresh just its private preimage using the existing bounded retry
// codec. Large or externally stored replacements keep the exact recovery path.
func (f *documentAttachmentFence) prior(ctx context.Context, a *smallRecordAttempt, lookup *documentPointIndex) (*metadataLogicalSource, error) {
	key := RecordKey{"documents", f.proof.id}
	predicate, args := recordFencePredicate(a.workspace, []RecordKey{key}, a.tx.dialect == "sqlite")
	var deleted int
	err := a.tx.QueryRowContext(ctx, "SELECT version,deleted FROM record_versions WHERE "+predicate, args...).Scan(&f.proof.version, &deleted)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (deleted != 0 || f.proof.version <= 0) {
		// A peer can delete the document between the catalog lookup and
		// this READ COMMITTED query. Retry only with evidence of a stale
		// source. A current document without a version is a coverage error.
		if currentErr := a.current(ctx); currentErr != nil {
			return nil, currentErr
		}
		return nil, ErrRecordJournalCoverage
	}
	if err != nil {
		return nil, err
	}
	if p := lookup.attachment; p != nil && *p == f.proof {
		return a.source, nil
	}
	if state := a.source.fenceState.Load(); state != nil && state.workspace == a.workspace && state.stamp.workspaceID == a.base.workspaceID && state.generation == f.proof.generation {
		if version, present, err := a.source.versionOf(key.Kind, key.ID); err == nil && present && version == f.proof.version {
			return a.source, nil
		}
	}
	const capBytes = 256 << 10
	if err := a.owner.reserve(ctx, 12*capBytes); err != nil {
		return nil, err
	}
	var raw []byte
	err = a.tx.QueryRowContext(ctx, "SELECT CASE WHEN "+metadataByteLength(a.tx.dialect, "data")+"<=? THEN data END FROM workspace_metadata_records WHERE workspace_key=? AND field='documents' AND record_key=?", capBytes, a.workspace, key.ID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if len(raw) == 0 || bytes.Contains(raw, offloadMarkerBytes) || bytes.Contains(raw, documentMarkerBytes) || isPackedDocumentRecord(key.Kind, raw) {
		return nil, nil
	}
	patch := metadataLogicalRecordPatch{key: metadataRecordKey{key.Kind, key.ID}, raw: raw}
	return metadataLogicalPatchRecords(ctx, a.source, []metadataLogicalRecordPatch{patch})
}

func attachmentPointRequest(ctx context.Context, ref string) bool {
	actor, found := actorFromContext(ctx)
	field, _ := metadataAggregatePrefixField(ref)
	return found && !actor.App && actor.Via == nil && actor.OAuthClientID == "" &&
		field == "documents" && utf8.ValidString(ref) && validMetadataKey(RecordKey{"documents", ref})
}

// The layout, alias and policy probes belong to the same SQLite snapshot
// as the base stamp. Keep the version read after lookup for stale targets.
type sqliteAttachmentStart struct {
	store             *SQLiteStore
	id                string
	root, epoch       sql.NullInt64
	generation, shape sql.NullString
	split, unique     bool
}

func (b *sqliteAttachmentStart) read(ctx context.Context, tx *sqlTx, workspace string) (copyStamp, error) {
	coverage, args := recordJournalCoverageSQL(tx, workspace)
	probe, ids := documentIDProbe(workspace, b.id)
	query := `SELECT ` + metadataStampColumns + `,(` + coverage + `),
		(SELECT generation FROM record_journal_mode WHERE id=1 AND enabled=1 AND capturing=1),
		(SELECT version FROM record_versions WHERE workspace_key=? AND field='@core' AND record_key='root' AND deleted=0),
		(SELECT epoch FROM workspace_authz_epochs WHERE workspace_id=w.workspace_id),` +
		b.store.jsonText("w.data", metadataCollectionsKey+".documents") + "," +
		journalNoInlineDocumentsSQL(tx.dialect, "w.data") + "," + probe + " FROM workspace_states w WHERE w.workspace_key=?"
	args = append([]any{workspace, cacheKindMetadata}, args...)
	args = append(append(args, workspace), ids...)
	var stamp copyStamp
	var gaps int
	err := tx.QueryRowContext(ctx, query, append(args, workspace)...).Scan(&stamp.workspaceID, &stamp.revision, &gaps,
		&b.generation, &b.root, &b.epoch, &b.shape, &b.split, &b.unique)
	if errors.Is(err, sql.ErrNoRows) {
		if err := checkRecordJournalCoverage(ctx, tx, workspace); err != nil {
			return copyStamp{}, err
		}
	}
	if err == nil && gaps != 0 {
		return copyStamp{}, ErrRecordJournalCoverage
	}
	return stamp, err
}

func (a *smallRecordAttempt) beginAttachment(ctx context.Context, ref string, lookup *documentPointIndex, ordinal int, start *sqliteAttachmentStart) (*documentAttachmentFence, *metadataLogicalSource, error) {
	actor, _ := actorFromContext(ctx)
	if a.tx.preparation && isApplicationUserID(actor.ID) || !attachmentPointRequest(ctx, ref) || lookup.rows[ordinal].id != ref {
		return nil, nil, nil
	}
	f := &documentAttachmentFence{standalone: a.tx.preparation, proof: documentAttachmentProof{workspaceID: a.base.workspaceID, id: ref}}
	if start.store != nil {
		if start.root.Int64 <= 0 || start.generation.String == "" {
			return nil, nil, ErrRecordJournalCoverage
		}
		if !start.split || start.shape.String != "array" || !start.unique {
			return nil, nil, nil
		}
		f.root, f.proof.generation, f.epoch = start.root.Int64, start.generation.String, start.epoch
		f.reuseInputs = a.source.Stamp() == a.base && !a.source.behind.Load()
		if f.standalone && f.reuseInputs {
			where, keys := recordFencePredicate(a.workspace, []RecordKey{{"documents", ref}}, true)
			var version, settings sql.NullInt64
			var count int
			err := a.tx.QueryRowContext(ctx, `SELECT
				(SELECT version FROM metadata_field_versions WHERE workspace_key=? AND field='workspaceSettings'),
				COUNT(*),MAX(CASE WHEN deleted=0 THEN version END) FROM record_versions WHERE `+where,
				append([]any{a.workspace}, keys...)...).Scan(&settings, &count, &version)
			if err != nil {
				return nil, nil, err
			}
			if count != 1 || !version.Valid || version.Int64 <= 0 {
				return nil, nil, ErrRecordJournalCoverage
			}
			f.proof.version = version.Int64
			if settings.Valid {
				f.settings = map[string]int64{"workspaceSettings": settings.Int64}
			}
			return f, a.source, nil
		}
	} else {
		base, err := a.beginDocumentCreateFence(ctx)
		if err != nil || base == nil {
			return nil, nil, err
		}
		if ok, err := a.attachmentIDUnambiguous(ctx, ref); err != nil || !ok {
			return nil, nil, err
		}
		f.root, f.proof.generation = base.root, base.generation
		f.epoch, err = a.authorizationEpoch(ctx, "")
		if err != nil {
			return nil, nil, err
		}
	}
	prior, err := f.prior(ctx, a, lookup)
	if err != nil || prior == nil {
		return nil, nil, err
	}
	// Only a fixed snapshot ties the base revision to the settings
	// counter and the live membership read in inputs.
	f.reuseInputs = f.reuseInputs && prior == a.source
	return f, prior, nil
}

func (f *documentAttachmentFence) inputs(ctx context.Context, a *smallRecordAttempt, data *domain.Bootstrap) error {
	actor, _ := actorFromContext(ctx)
	if f.standalone && f.reuseInputs {
		data.Viewer = mutationInputActor(actor)
		// Use the same reader as the identity and settings probes.
		snapshot := context.WithValue(ctx, workspaceReadKey{}, workspaceRead{database: a.store.db, workspace: a.workspace, reader: a.tx})
		user, role, teams, err := a.store.readResourcePrincipal(snapshot, a.base.workspaceID, actor.ID, true, func(size uint64) error { return a.owner.reserve(ctx, size) })
		if err != nil {
			return err
		}
		if user.ID != actor.ID || !user.Active || user.Deleted {
			return ErrAuthForbidden
		}
		data.ViewerRole = role
		for _, member := range teams {
			data.ViewerTeamIDs = append(data.ViewerTeamIDs, member.TeamID)
		}
	} else if err := a.readDocumentActor(ctx, data, actor, f); err != nil {
		return err
	}
	fields := []string{"workspace", "workspaceSettings", "teams", "teamSettings"}
	if f.reuseInputs && !a.source.behind.Load() {
		return portfolioReadFields(ctx, a.owner, a.source, data, fields...)
	}
	policy, stamp, _, err := a.store.readResidentWorkspacePolicy(ctx, a.tx, a.workspace, func(n uint64) error { return a.owner.reserve(ctx, n) }, true, fields...)
	if err != nil {
		return err
	}
	if stamp.workspaceID != a.base.workspaceID {
		return ErrResourceAccessChanged
	}
	data.WorkspaceSettings = policy.WorkspaceSettings
	data.Workspace, data.Teams, data.TeamSettings = policy.Workspace, policy.Teams, policy.TeamSettings
	return nil
}

// The callback cannot change permissions, but loading an old document can
// synthesize its creator grant. The SQL patch persists that grant. Compare
// the only policy path in the patch against the locked row, using the same
// JSON representation as the journal. Return just a boolean, never the body.
// The canonical rewrite for packed or offloaded rows is not a field patch.
func (a *smallRecordAttempt) lockAttachmentRecord(ctx context.Context, id string, permissions []domain.DocumentPermission) (string, error) {
	if err := checkAttachmentAuthority(ctx, a.tx, a.base.workspaceID); err != nil {
		return "", err
	}
	if a.tx.dialect == "sqlite" {
		return "", a.lockArrayRecord(ctx, "documents", id)
	}
	contains := "instr(data, ?) > 0"
	if a.tx.dialect == "postgres" {
		contains = "position(convert_to(?,'UTF8') in data) > 0"
	}
	changed := contains + " OR " + contains
	args := []any{string(offloadMarkerBytes), packedDocumentPrefix}
	if len(permissions) > 0 {
		cost, err := metadataAggregatePayloadEncodingWork(ctx, reflect.ValueOf(permissions), 0)
		if err != nil {
			return "", err
		}
		release, err := a.owner.retain(ctx, uint64(cost))
		if err != nil {
			return "", err
		}
		defer release()
		raw, err := json.Marshal(permissions)
		if err != nil {
			return "", err
		}
		stored := journalPolicyExtract(a.tx.dialect, "data", "permissions")
		next := "?::jsonb"
		if a.tx.dialect == "mysql" {
			// Compare the serialized JSON bytes, not strings in a case-insensitive collation.
			stored = "CAST(" + stored + " AS BINARY)"
			next = "CAST(CAST(? AS JSON) AS BINARY)"
		}
		changed += " OR (" + journalPolicyDistinct(a.tx.dialect, stored, next) + ")"
		args = append(args, string(StripJSONNUL(raw)))
	}
	var exclusive bool
	err := a.tx.QueryRowContext(ctx, "SELECT ("+changed+") FROM workspace_metadata_records WHERE workspace_key=? AND field='documents' AND record_key=?"+a.lock, append(args, a.workspace, id)...).Scan(&exclusive)
	if errors.Is(err, sql.ErrNoRows) {
		return "", a.missingArrayRecord(ctx, "documents")
	}
	if err != nil {
		return "", err
	}
	if exclusive {
		return a.lock, nil
	}
	return a.shareLock, nil
}

// The exact-image path takes this lock before reading the actor. The fenced
// path has already read policy and must additionally verify its original epoch.
// An insert that loses the initialization race does not establish our lock.
func (a *smallRecordAttempt) lockAttachmentEpoch(ctx context.Context, lock string, expected *sql.NullInt64) error {
	exclusive := lock != "" && lock == a.lock
	if expected != nil && lock != "" {
		lock += " NOWAIT"
	}
	read := func() (sql.NullInt64, error) {
		epoch, err := a.authorizationEpoch(ctx, lock)
		if code := DatabaseErrorCode(err); expected != nil && (code == "postgres_55P03" || code == "mysql_3572") {
			return sql.NullInt64{}, ErrConcurrentWrite
		}
		return epoch, err
	}
	epoch, err := read()
	if err != nil {
		return err
	}
	if !epoch.Valid {
		if expected != nil && expected.Valid {
			return ErrConcurrentWrite
		}
		create := "INSERT INTO workspace_authz_epochs(workspace_id,epoch) VALUES(?,0) ON CONFLICT DO NOTHING"
		if exclusive && a.tx.dialect == "mysql" {
			// INSERT IGNORE holds a shared lock on a concurrent insert.
			// A policy writer must never upgrade it, even on initialization.
			create = "INSERT INTO workspace_authz_epochs(workspace_id,epoch) VALUES(?,0) ON DUPLICATE KEY UPDATE epoch=epoch"
		}
		if _, err := a.tx.ExecContext(ctx, create, a.base.workspaceID); err != nil {
			return err
		}
		epoch, err = read()
		if err != nil {
			return err
		}
	}
	if !epoch.Valid || expected != nil && epoch.Int64 != expected.Int64 {
		return ErrConcurrentWrite
	}
	return a.store.checkAttachmentPolicyEpoch(ctx, a.tx, a.workspace, true)
}

// SQLite has one writer. Read the session, row storage and policy counters
// from its fresh snapshot, after the callback. Missing counters still take
// the normal initialization and recheck paths.
func (f *documentAttachmentFence) checkSQLiteWrite(ctx context.Context, a *smallRecordAttempt, key RecordKey) error {
	authority, err := attachmentWriteAuthority(ctx, a.base.workspaceID)
	if err != nil {
		return err
	}
	var c sqliteDocumentCheck
	from, args, dest := c.query(a, key)
	var root, settings, epoch sql.NullInt64
	var policy, expiry sql.NullString
	columns := sqliteDocumentColumns + `,
		COALESCE(length(CAST(d.data AS BLOB)),0),COALESCE(instr(d.data,?)>0 OR instr(d.data,?)>0,0),
		(SELECT version FROM record_versions WHERE workspace_key=? AND field='@core' AND record_key='root' AND deleted=0),
		(SELECT version FROM metadata_field_versions WHERE workspace_key=? AND field='workspaceSettings'),
		(SELECT epoch FROM workspace_authz_epochs WHERE workspace_id=?)`
	params := []any{string(offloadMarkerBytes), packedDocumentPrefix, a.workspace, a.workspace, a.base.workspaceID}
	dest = append(dest, &f.size, &f.canonical, &root, &settings, &epoch)
	if authority.epoch != "" {
		// Match documentBodySocketEpoch even when journal capture is disabled.
		columns += `,(SELECT w.workspace_id || ':' || CASE WHEN ? OR m.enabled=0
			THEN 'revision:' || (SELECT COALESCE(SUM(revision),0) FROM workspace_cache_revisions WHERE workspace_key=? AND kind=?)
			ELSE m.generation || ':' || COALESCE(e.epoch,0) END
			FROM workspace_states w LEFT JOIN record_journal_mode m ON m.id=1
			LEFT JOIN workspace_authz_epochs e ON e.workspace_id=w.workspace_id WHERE w.workspace_key=?)`
		params = append(params, !a.store.RecordJournalReady(), a.workspace, cacheKindMetadata, a.workspace)
		dest = append(dest, &policy)
	}
	if authority.session != "" {
		columns += `,(SELECT expires_at FROM auth_sessions WHERE token_hash=? AND user_id=?)`
		params = append(params, tokenHash(authority.session), authority.userID)
		dest = append(dest, &expiry)
	}
	if err := a.tx.QueryRowContext(ctx, columns+from, append(params, args...)...).Scan(dest...); err != nil {
		return err
	}
	if authority.session != "" {
		if _, err := editorSessionExpiry(expiry.String); err != nil {
			return ErrAuthForbidden
		}
	}
	if !c.present {
		return a.missingArrayRecord(ctx, key.Kind)
	}
	if !root.Valid {
		return sql.ErrNoRows
	}
	if root.Int64 != f.root {
		return ErrConcurrentWrite
	}
	if err := c.checkVersion(f.proof.version); err != nil {
		return err
	}
	if expected, ok := f.settings["workspaceSettings"]; !ok || !settings.Valid {
		if err := fenceFieldVersions(a.tx, a.workspace, []string{"workspaceSettings"}, f.settings); err != nil {
			return err
		}
	} else if settings.Int64 != expected {
		return errFieldVersionConflict
	}
	if !epoch.Valid {
		if err := a.lockAttachmentEpoch(ctx, "", &f.epoch); err != nil {
			return err
		}
	} else if epoch.Int64 != f.epoch.Int64 {
		return ErrConcurrentWrite
	} else if authority.epoch != "" {
		if !policy.Valid {
			return ErrAuthForbidden
		}
		if err := authority.checkPolicy(policy.String); err != nil {
			return err
		}
	}
	return c.coverage()
}

// Use the same lock order as a document delete. The callback ran without
// write locks. A concurrent replacement, including delete/recreate of this ID,
// changes its version and requires a fresh callback.
func (f *documentAttachmentFence) lock(ctx context.Context, a *smallRecordAttempt, permissions []domain.DocumentPermission) error {
	key := RecordKey{"documents", f.proof.id}
	if a.tx.dialect == "sqlite" {
		return f.checkSQLiteWrite(ctx, a, key)
	}
	lock, err := a.lockAttachmentRecord(ctx, key.ID, permissions)
	if err != nil {
		return err
	}
	var root int64
	if err := a.tx.QueryRowContext(ctx, "SELECT version FROM record_versions WHERE workspace_key=? AND field='@core' AND record_key='root' AND deleted=0"+a.shareLock, a.workspace).Scan(&root); err != nil {
		return err
	}
	if root != f.root {
		return ErrConcurrentWrite
	}
	if err := a.lockDocumentVersion(key, f.proof.version); err != nil {
		return err
	}
	if err := fenceFieldVersions(a.tx, a.workspace, []string{"workspaceSettings"}, f.settings); err != nil {
		return err
	}
	if err := a.lockAttachmentEpoch(ctx, lock, &f.epoch); err != nil {
		return err
	}
	return checkRecordJournalCoverage(ctx, a.tx, a.workspace)
}

func (f *documentAttachmentFence) check(ctx context.Context, a *smallRecordAttempt, index *documentPointIndex) error {
	var generation string
	var version int64
	var err error
	var stamp copyStamp
	var workspaceID sql.NullString
	if a.tx.dialect == "sqlite" {
		// Always return the catalog decision. Missing mode or workspace
		// rows must not suppress the ID check after the flush.
		probe, args := documentIDProbe(a.workspace, f.proof.id)
		var unique bool
		err = a.tx.QueryRowContext(ctx, `SELECT `+probe+`,`+metadataStampColumns+`,COALESCE(m.generation,''),COALESCE(v.version,0)
			FROM (SELECT ? AS workspace_key) target
			LEFT JOIN workspace_states w ON w.workspace_key=target.workspace_key
			LEFT JOIN record_journal_mode m ON m.id=1 AND m.enabled=1 AND m.capturing=1
			LEFT JOIN record_versions v ON v.workspace_key=target.workspace_key AND v.field='documents' AND v.record_key=? AND v.deleted=0`,
			append(args, a.workspace, cacheKindMetadata, a.workspace, f.proof.id)...).Scan(&unique, &workspaceID, &stamp.revision, &generation, &version)
		if err == nil && !unique {
			return ErrConcurrentWrite
		}
	} else {
		if ok, err := a.attachmentIDUnambiguous(ctx, f.proof.id); err != nil {
			return err
		} else if !ok {
			return ErrConcurrentWrite
		}
		err = a.tx.QueryRowContext(ctx, `SELECT m.generation,v.version FROM record_versions v CROSS JOIN record_journal_mode m
			WHERE m.id=1 AND m.enabled=1 AND m.capturing=1 AND v.workspace_key=? AND v.field='documents' AND v.record_key=? AND v.deleted=0`,
			a.workspace, f.proof.id).Scan(&generation, &version)
	}
	if errors.Is(err, sql.ErrNoRows) || err == nil && (generation != f.proof.generation || !a.tx.lockedRecordAdvanced(f.proof.version, version)) {
		return ErrRecordJournalCoverage
	}
	if err != nil {
		return err
	}
	if a.tx.dialect == "sqlite" {
		if !workspaceID.Valid {
			return sql.ErrNoRows
		}
		stamp.workspaceID = workspaceID.String
		a.tx.captureMetadataCommitStamp(a.workspace).sqliteAttachmentStamp = &stamp
	}
	if index != nil {
		// The candidate is private until commit succeeds.
		proof := f.proof
		proof.version = version
		index.attachment = &proof
	}
	return nil
}
