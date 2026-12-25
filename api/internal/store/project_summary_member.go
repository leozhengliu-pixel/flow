package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"reflect"

	"flow/api/internal/domain"
)

// Only a workspace switch persists the viewer. A first directory
// insertion still requires exclusive users and authorization fences.
type summaryMemberWrite struct {
	root          []byte
	prior         domain.User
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
		// scoped writer refresh stale display fields before the callback,
		// without accepting changed directory grants or a different ID.
		user.Name, user.DisplayName, user.AvatarURL = actor.Name, actor.DisplayName, actor.AvatarURL
		if resourceWireEqual(user, actor) {
			traceMark(ctx, "summary-fallback-profile")
			return errProjectSummaryScope
		}
		return ErrResourceAccessChanged
	}
	return nil
}

// The caller owns the project candidate. Installation rechecks total policy cost.
// Fork only the viewer and, on first use, the joining member. Existing users
// share the directory frame. The policy projection excludes user collections.
func (m *summaryMemberWrite) candidate(ctx context.Context, a *smallRecordAttempt, project *metadataLogicalSource, actor domain.User) (*metadataLogicalSource, error) {
	next := domain.Bootstrap{Viewer: actor}
	if m.directoryOnly {
		// Use the default from the same SQL snapshot as the project.
		// Its root version must still match at commit.
		next.Viewer = m.prior
	}
	var scope MetadataRecordScope
	if m.insert {
		scope.Write = []RecordKey{{"users", actor.ID}}
		next.Users = []domain.User{actor}
	}
	result, err := project.Fork(ctx, domain.Bootstrap{}, next, scope, project.Stamp())
	if err != nil {
		return nil, err
	}
	// A legacy initiative inherits the viewer only when the stored
	// creator ID was absent. An explicit creator can be the old viewer.
	field, _, _ := metadataLogicalField("initiatives")
	frame := result.fields[field]
	defaults := frame.initiativeCreatorDefaults()
	// A new user also changes display references and synthesized settings
	// outside this write's selection. Do not certify that partial image.
	if m.insert || defaults != nil && defaults.count > 0 && frame.size > MetadataRecordPageMaxBytes {
		defaults = nil
	}
	if defaults != nil && defaults.count > 0 && a.source.Stamp() == a.base && !a.source.behind.Load() {
		repaired, err := result.withInitiativeCreators(ctx, a.owner, actor, defaults)
		result.Release()
		if err != nil {
			return nil, err
		}
		result = repaired
	}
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
	a.viewerPolicy = &fencedViewerPolicy{data: data, cost: cost, incompleteProjection: defaults == nil, keepSelection: m.directoryOnly}
	return result, nil
}

// Only the in-memory projection changes. SQL keeps the original default,
// so it follows the next viewer in exactly the same way as a fresh load.
func (source *metadataLogicalSource) withInitiativeCreators(ctx context.Context, owner *ResourceRead, actor domain.User, defaults *initiativeCreatorDefaults) (*metadataLogicalSource, error) {
	cost, err := MetadataJSONEncodingWork(ctx, actor)
	if err != nil {
		return nil, err
	}
	if err := owner.reserve(ctx, uint64(defaults.count)*(uint64(cost)+1024)); err != nil {
		return nil, err
	}
	changes := make(map[int]map[string]reflect.Value, defaults.count)
	for _, pos := range defaults.ordinals[:defaults.count] {
		changes[pos] = map[string]reflect.Value{"Creator": reflect.ValueOf(actor)}
	}
	next, err := source.Transform(ctx, func(name string, node metadataLogicalNode) (metadataAggregateNode, bool, error) {
		if name == "initiatives" {
			return portfolioCollection{base: node, fields: changes}, true, nil
		}
		return metadataAggregateStoredNode{node}, false, nil
	})
	if err != nil {
		return nil, err
	}
	field, _, _ := metadataLogicalField("initiatives")
	next.fields[field].rememberInitiativeDefaults(*defaults)
	return next, nil
}

// Only a switch takes exclusive locks on the root version and physical row.
// Use the same root merger as the scoped document writer. A peer's other
// root fields must survive, even if this server has never installed them.
func (m *summaryMemberWrite) persist(ctx context.Context, a *smallRecordAttempt, actor domain.User) error {
	if m.insert {
		if err := a.insertDirectoryMember(ctx, actor); err != nil {
			return err
		}
	}
	if m.directoryOnly {
		return nil
	}
	if !resourceWireEqual(m.prior, actor) {
		before := domain.Bootstrap{Workspace: domain.Workspace{ID: a.base.workspaceID}, Viewer: m.prior}
		next := domain.Bootstrap{Workspace: before.Workspace, Viewer: actor}
		if _, err := a.store.writeLegacyMetadataSlowFields(ctx, a.tx, a.workspace, before, next, []string{"viewer"}, newIssueReferences(domain.Bootstrap{})); err != nil {
			return err
		}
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
