package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"

	"flow/api/internal/domain"
)

// A workspace switch persists the account selection, never the editor as
// the workspace's stored viewer. A first directory insertion still requires
// exclusive users and authorization fences.
type summaryMemberWrite struct {
	prior         domain.User // stored viewer
	insert        bool
	directoryOnly bool
}

type fencedViewerPolicy struct {
	data                 domain.Bootstrap
	cost                 int
	fullWrite            bool
	incompleteProjection bool
	keepSelection        bool
}

// Names and avatars do not advance the authorization epoch. Check them
// before the callback and under an account row lock before copying the actor.
func (a *smallRecordAttempt) checkSummaryAccount(ctx context.Context, actor domain.User, lock string) error {
	var live domain.User
	var email, verified, deleted sql.NullString
	var active int
	err := a.tx.QueryRowContext(ctx, `SELECT id,email,name,display_name,avatar_url,email_verified_at,active,deleted_at FROM auth_users WHERE id=?`+lock, actor.ID).
		Scan(&live.ID, &email, &live.Name, &live.DisplayName, &live.AvatarURL, &verified, &active, &deleted)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (active != 1 || deleted.Valid) {
		return ErrAuthForbidden
	}
	if err != nil {
		return err
	}
	live.Email, live.EmailVerified, live.Active = email.String, verified.Valid, true
	if !resourceWireEqual(live, actor) {
		return ErrResourceAccessChanged
	}
	return nil
}

// The caller has already sampled the users counter. A physical row without
// a corresponding version, a tombstone, or two SQLite encodings of one ID
// cannot authorize an insertion. Recheck absence after reserving the key.
func (m *summaryMemberWrite) readDirectory(ctx context.Context, a *smallRecordAttempt, actor domain.User) error {
	keys := []RecordKey{{"users", actor.ID}}
	where, args := recordFencePredicate(a.workspace, keys, a.tx.dialect == "sqlite")
	// The aggregate always yields one row, including on a missing version.
	// Preserve both SQLite key encodings and distinguish an oversized body
	// (NULL with a matching key) from a directory insertion.
	query := `SELECT v.n,v.live,COALESCE(d.present,0),d.body
		FROM (SELECT COUNT(*) AS n,COUNT(CASE WHEN version>0 AND deleted=0 THEN 1 END) AS live
		      FROM record_versions WHERE ` + where + `) v
		LEFT JOIN (SELECT 1 AS present,CASE WHEN ` + metadataByteLength(a.tx.dialect, "data") + `<=? THEN data END AS body
		           FROM workspace_metadata_records WHERE ` + where + `) d ON 1=1`
	params := append(append(args, MetadataRecordPageMaxBytes), args...)
	rows, err := a.tx.QueryContext(ctx, query, params...)
	if err != nil {
		return err
	}
	defer rows.Close()
	var count, valid, present int
	var raw []byte
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return err
		}
		return ErrRecordJournalCoverage
	}
	if err := rows.Scan(&count, &valid, &present, &raw); err != nil {
		return err
	}
	if rows.Next() {
		return ErrRecordJournalCoverage
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	m.insert = present == 0
	if m.insert {
		if count != 0 {
			return ErrConcurrentWrite
		}
		return nil
	}
	if count != 1 || valid != 1 || raw == nil {
		return ErrRecordJournalCoverage
	}
	work, err := metadataAggregatePayloadJSONWork(ctx, raw)
	if err != nil {
		return err
	}
	if err := a.owner.reserve(ctx, work*3+uint64(len(raw))*8+1024); err != nil {
		return err
	}
	var user domain.User
	if err := unmarshalMetadataRecord(raw, &user); err != nil {
		return err
	}
	if !resourceWireEqual(user, actor) {
		// The live account already matched this request. Let the ordinary
		// scoped writer refresh stale account fields before the callback,
		// without accepting changed directory grants or a different ID.
		// Confirming an address does not reach the directory by itself.
		user.Name, user.DisplayName, user.AvatarURL = actor.Name, actor.DisplayName, actor.AvatarURL
		user.Email, user.EmailVerified = actor.Email, actor.EmailVerified
		if resourceWireEqual(user, actor) {
			traceMark(ctx, "summary-fallback-profile")
			return errProjectSummaryScope
		}
		return ErrResourceAccessChanged
	}
	return nil
}

// The caller owns the project candidate. Installation rechecks total policy cost.
// The stored viewer comes from the same SQL snapshot as the project, and its
// root version must still match at commit. Fork only a joining member.
// The policy projection excludes user collections.
func (m *summaryMemberWrite) candidate(ctx context.Context, a *smallRecordAttempt, project *metadataLogicalSource, actor domain.User) (*metadataLogicalSource, error) {
	next := domain.Bootstrap{Viewer: m.prior}
	var scope MetadataRecordScope
	if m.insert {
		scope.Write = []RecordKey{{"users", actor.ID}}
		next.Users = []domain.User{actor}
	}
	result, err := project.Fork(ctx, domain.Bootstrap{}, next, scope, project.Stamp())
	if err != nil {
		return nil, err
	}
	// A new user also changes display references and synthesized settings
	// outside this write's selection. Do not certify that partial image.
	data, cost, err := a.store.projectLogicalPolicy(ctx, result, func(n uint64) error { return a.owner.reserve(ctx, n) })
	if err != nil {
		result.Release()
		return nil, err
	}
	if data.Workspace.ID != a.base.workspaceID || data.Workspace.URLKey != a.workspace || !resourceWireEqual(data.Viewer, next.Viewer) {
		result.Release()
		return nil, ErrResourceAccessChanged
	}
	r := a.store.metadataResidency
	r.mu.Lock()
	_, err = boundedMetadataSize(r.policyLimit, r.policyBytes-r.policy[a.workspace], cost)
	r.mu.Unlock()
	if err != nil {
		result.Release()
		return nil, err
	}
	a.viewerPolicy = &fencedViewerPolicy{data: data, cost: cost, incompleteProjection: m.insert, keepSelection: m.directoryOnly}
	return result, nil
}

// persist adds a joining member and, for a switch, selects the workspace.
func (m *summaryMemberWrite) persist(ctx context.Context, a *smallRecordAttempt, actor domain.User) error {
	if m.insert {
		if err := a.insertDirectoryMember(ctx, actor); err != nil {
			return err
		}
	}
	if m.directoryOnly {
		return nil
	}
	if a.summaryInstall {
		// No account change was requested. A concurrent workspace switch
		// must not be overwritten with the account sampled before the edit.
		return nil
	}
	// The account's last workspace is independent of its viewer identity.
	a.store.mu.RLock()
	viewer := a.store.viewer
	a.store.mu.RUnlock()
	if err := (&boundedDiscussionAttempt{owner: a.owner}).reserveValue(ctx, viewer); err != nil {
		return err
	}
	raw, err := json.Marshal(viewer)
	if err != nil {
		return err
	}
	return writeAccountMetadata(ctx, a.tx, a.workspace, raw)
}

// reserveDirectoryMember holds the joining member's absent directory record
// before the collection counters and the authorization epoch are locked.
func (a *smallRecordAttempt) reserveDirectoryMember(ctx context.Context, actor domain.User) error {
	keys := []RecordKey{{"users", actor.ID}}
	locked, err := a.tx.reserveAndLockVersions(a.workspace, keys, keys, true)
	if err != nil {
		return err
	}
	if row, ok := locked[keys[0]]; ok {
		if !row.deleted || row.version != 0 {
			return ErrConcurrentWrite
		}
	} else if a.tx.dialect != "sqlite" {
		return ErrRecordJournalCoverage
	}
	where, args := recordFencePredicate(a.workspace, keys, a.tx.dialect == "sqlite")
	var present int
	err = a.tx.QueryRowContext(ctx, "SELECT 1 FROM workspace_metadata_records WHERE "+where, args...).Scan(&present)
	if err == nil {
		return ErrRecordJournalCoverage
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	return nil
}

// The member's record, the users collection counter and the authorization
// epoch are locked exclusively before reading the append boundary. Never turn
// a concurrent directory sync into an upsert of our older account image.
func (a *smallRecordAttempt) insertDirectoryMember(ctx context.Context, actor domain.User) error {
	var tail sql.NullInt64
	if err := a.tx.QueryRowContext(ctx, "SELECT MAX(collection_order) FROM workspace_metadata_records WHERE workspace_key=? AND field='users'", a.workspace).Scan(&tail); err != nil {
		return err
	}
	var order int64
	if tail.Valid {
		if tail.Int64 >= math.MaxInt32 {
			return ErrBoundedMetadataCoverage
		}
		order = tail.Int64 + 1
	}
	if err := (&boundedDiscussionAttempt{owner: a.owner}).reserveValue(ctx, actor); err != nil {
		return err
	}
	raw, err := marshalMetadataRecord(actor)
	if err != nil {
		return err
	}
	raw = StripJSONNUL(raw)
	a.tx.metadataWritten = true
	_, err = a.tx.ExecContext(ctx, `INSERT INTO workspace_metadata_records(workspace_key,field,record_key,collection_order,data) VALUES(?,?,?,?,?)`, a.workspace, "users", actor.ID, order, raw)
	if isCodingUniqueViolation(err) {
		return ErrConcurrentWrite
	}
	if err != nil {
		return err
	}
	// As in writeMetadataRecordRow, the users collection has only a search
	// projection. Journal capture owns the record, field and policy counters.
	return syncMetadataSearchDocument(ctx, a.tx, a.workspace, "users", actor.ID, raw)
}
