package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"unicode/utf8"

	"flow/api/internal/domain"
)

// Only the scheduled single-action callback consumes this projection. Its
// userByID check needs existence, not the recipient's entire profile. The
// caller still fences the definition, root and history in the same write.
type workflowNotifyRecipient struct {
	workspace, workspaceID, definition string
	viewer                             domain.User
	id                                 string
	epoch                              sql.NullInt64
	users                              int64
	generation                         string
	root                               int64
}

// Read in the same preparation snapshot as readScheduledNotifyInputs. An
// unsupported target must be handled by the ordinary workflow callback:
// even a failed notify can schedule a retry and emit an execution event.
func (in *workflowNotifyInputs) readRecipient(ctx context.Context, a *smallRecordAttempt) (*workflowNotifyRecipient, error) {
	d := &in.definition
	if _, actor := actorFromContext(ctx); actor || !d.Enabled || d.Trigger != "schedule" ||
		len(d.Actions) != 1 || d.Actions[0].Type != "notify" || d.ID == "" || in.history == nil ||
		in.history.workspace != a.workspace || in.history.workspaceID != a.base.workspaceID {
		return nil, ErrBoundedMetadataCoverage
	}
	id := d.Actions[0].Config["recipientId"]
	if id == "" {
		id = d.CreatorID
	}
	if id == "" || !utf8.ValidString(id) || !validMetadataKey(RecordKey{"users", id}) {
		return nil, ErrBoundedMetadataCoverage
	}
	work := &ResourceRead{store: a.store}
	defer work.Close()
	if err := work.reserve(ctx, summaryRootLimit*32+64<<10); err != nil {
		return nil, err
	}
	var root []byte
	if err := a.tx.QueryRowContext(ctx, "SELECT CASE WHEN "+work.byteLength("data")+"<=? THEN data END FROM workspace_states WHERE workspace_key=? AND workspace_id=?",
		summaryRootLimit, a.workspace, a.base.workspaceID).Scan(&root); err != nil {
		return nil, err
	}
	prefix, suffix, viewer, ok := summaryRootViewer(root)
	if !ok {
		return nil, ErrBoundedMetadataCoverage
	}
	state := coldPublishState{occurrences: map[string][]byte{}, manifest: map[string]string{}}
	if err := state.readRoot(root); err != nil {
		return nil, err
	}
	if state.manifest["users"] != "array" || !state.fenceableCollection("users") || !coldPublishRootEmpty(state.occurrences["notifications"], "[]") {
		return nil, ErrMetadataFieldInline
	}
	r := &workflowNotifyRecipient{
		workspace: a.workspace, workspaceID: a.base.workspaceID, definition: d.ID, id: id,
		generation: in.history.generation, root: in.history.root,
	}
	raw := root[len(prefix) : len(root)-len(suffix)]
	cost, err := resourceWindowTypedJSONWork(ctx, raw, reflect.TypeFor[domain.User]())
	if err != nil {
		return nil, err
	}
	if err := a.owner.reserve(ctx, cost+64<<10); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(raw, &r.viewer); err != nil || r.viewer.ID != viewer {
		return nil, ErrBoundedMetadataCoverage
	}
	// A present membership rules out the departure-only branch of
	// formerMembersQuery. An absent row cannot be protected by FOR SHARE.
	if err := r.active(ctx, a, ""); err != nil {
		return nil, err
	}
	r.epoch, err = a.authorizationEpoch(ctx, "")
	if err != nil {
		return nil, err
	}
	if !r.epoch.Valid {
		return nil, ErrRecordJournalCoverage
	}
	if err := a.tx.QueryRowContext(ctx, "SELECT COALESCE((SELECT version FROM metadata_field_versions WHERE workspace_key=? AND field='users'),0)", a.workspace).Scan(&r.users); err != nil {
		return nil, err
	}
	// The callback searches only for existence. One unambiguous live
	// directory record with this body ID suffices, regardless of order.
	where, args := recordFencePredicate(a.workspace, []RecordKey{{"users", id}}, a.tx.dialect == "sqlite")
	rows, err := a.tx.QueryContext(ctx, "SELECT workspace_key,field,record_key,CASE WHEN "+work.byteLength("data")+"<=? THEN data END FROM workspace_metadata_records WHERE "+where, append([]any{summaryRootLimit}, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var user []byte
	if rows.Next() {
		var workspace, field, key string
		if err := rows.Scan(&workspace, &field, &key, &user); err != nil {
			return nil, err
		}
		// MySQL's collation can match a field that neither recovery
		// nor the users field version would include.
		if workspace != a.workspace || field != "users" || key != id {
			return nil, ErrBoundedMetadataCoverage
		}
		if rows.Next() {
			return nil, ErrRecordJournalCoverage
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if got, ok := summaryViewerID(user); !ok || got != id {
		return nil, ErrBoundedMetadataCoverage
	}
	return r, nil
}

func (r *workflowNotifyRecipient) active(ctx context.Context, a *smallRecordAttempt, lock string) error {
	var workspace, user, account, status string
	err := a.tx.QueryRowContext(ctx, `SELECT m.workspace_id,m.user_id,u.id,m.status FROM workspace_memberships m JOIN auth_users u ON u.id=m.user_id
		WHERE m.workspace_id=? AND m.user_id=? AND u.active=1 AND u.deleted_at IS NULL`+lock, r.workspaceID, r.id).Scan(&workspace, &user, &account, &status)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (workspace != r.workspaceID || user != r.id || account != r.id || status != "active") {
		return ErrBoundedMetadataCoverage
	}
	return err
}

// Stage the callback's only notice before definition and history changes. It
// takes every lock of the write in the shared order: the journal mode, the
// recipient, the metadata rows about to change, the notice, the versions and
// the authorization epoch. It returns the versions of the rows.
// A later conflict must roll back this same transaction. The notification
// signal is queued on it and can be delivered only after successful commit.
func (r *workflowNotifyRecipient) stage(ctx context.Context, a *smallRecordAttempt, notices []domain.Notification, rows []RecordKey) (map[RecordKey]lockedRecordVersion, error) {
	if r.workspace != a.workspace || r.workspaceID != a.base.workspaceID {
		return nil, ErrResourceAccessChanged
	}
	if len(notices) != 1 {
		return nil, ErrBoundedMetadataCoverage
	}
	n := notices[0]
	if n.ID == "" || !utf8.ValidString(n.ID) || !validMetadataKey(RecordKey{"notifications", n.ID}) || n.CreatedAt.IsZero() {
		return nil, ErrBoundedMetadataCoverage
	}
	want := domain.Notification{
		ID: n.ID, RecipientID: r.id, Type: "workflow", SourceType: "workflow", SourceID: r.definition,
		Actor: r.viewer, Category: "loops", GroupKey: "workflow:" + r.definition, OccurrenceCount: 1,
		LatestActorIDs: []string{r.viewer.ID}, CreatedAt: n.CreatedAt, UpdatedAt: n.CreatedAt,
	}
	if !reflect.DeepEqual(want, n) {
		return nil, ErrBoundedMetadataCoverage
	}
	work := &ResourceRead{store: a.store}
	defer work.Close()
	raw, err := encodeOwnedMetadataValue(ctx, work, n)
	if err != nil {
		return nil, err
	}
	cost, err := metadataOffloadAssemblyWork(ctx, raw, 4)
	if err != nil {
		return nil, err
	}
	if err := work.reserve(ctx, cost); err != nil {
		return nil, err
	}
	row, err := buildContentRecordRow(a.workspace, "notification", r.definition, raw)
	if err != nil {
		return nil, err
	}
	if err := a.tx.beginRecordJournal(ctx); err != nil {
		return nil, err
	}
	if a.tx.journalToken == "" {
		return nil, ErrRecordJournalCoverage
	}
	var versions map[RecordKey]lockedRecordVersion
	err = a.tx.measureWriteLock(ctx, func() error {
		var generation string
		err := a.tx.QueryRowContext(ctx, "SELECT generation FROM record_journal_mode WHERE id=1 AND enabled=1 AND capturing=1"+a.shareLock).Scan(&generation)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrRecordJournalCoverage
		}
		if err != nil {
			return err
		}
		if generation != r.generation {
			return ErrConcurrentWrite
		}
		// The join in active may reach the membership before the account.
		if err := lockRows(ctx, a.tx, "SELECT id FROM auth_users WHERE id=?"+a.shareLock, r.id); err != nil {
			return err
		}
		if err := r.active(ctx, a, a.shareLock); err != nil {
			if errors.Is(err, ErrBoundedMetadataCoverage) {
				return ErrConcurrentWrite
			}
			return err
		}
		for _, key := range rows {
			if err := a.lockExactRecordRow(ctx, key); err != nil {
				return err
			}
		}
		if err := r.insertNotice(ctx, a, row); err != nil {
			return err
		}
		var root int64
		err = a.tx.QueryRowContext(ctx, `SELECT version FROM record_versions
			WHERE workspace_key=? AND field='@core' AND record_key='root' AND deleted=0`+a.shareLock, a.workspace).Scan(&root)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrRecordJournalCoverage
		}
		if err != nil {
			return err
		}
		if root != r.root {
			return ErrConcurrentWrite
		}
		if len(rows) != 0 {
			if versions, err = a.tx.lockRecordVersions(a.workspace, rows, true); err != nil {
				return err
			}
		}
		expected := map[string]int64{}
		if r.users != 0 {
			expected["users"] = r.users
		}
		if err := fenceFieldVersions(a.tx, a.workspace, []string{"users"}, expected); err != nil {
			return err
		}
		epoch, err := a.authorizationEpoch(ctx, a.shareLock)
		if err != nil {
			return err
		}
		if !epoch.Valid || epoch != r.epoch {
			return ErrConcurrentWrite
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	a.tx.noteNotificationRow(row, nil, false)
	return versions, nil
}

func (r *workflowNotifyRecipient) insertNotice(ctx context.Context, a *smallRecordAttempt, row contentRecordRow) error {
	if a.tx.dialect == "sqlite" {
		// A legacy BLOB key can coexist with the TEXT key used below.
		var count int
		if err := a.tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM workspace_content_records WHERE workspace_key=? AND kind='notification' AND resource_id IN (?,?) AND id IN (?,?)`, a.workspace, r.definition, []byte(r.definition), row.id, []byte(row.id)).Scan(&count); err != nil {
			return err
		}
		if count != 0 {
			return ErrConcurrentWrite
		}
	}
	// Use the canonical tuple without its upsert suffix. A generated ID
	// collision must replay the callback, never edit a previous notice.
	if _, err := a.tx.ExecContext(ctx, contentRecordUpsertPrefix+contentRecordTuple, row.args()...); err != nil {
		switch DatabaseErrorCode(err) {
		case "postgres_23505", "mysql_1062":
			return ErrConcurrentWrite
		}
		return err
	}
	return nil
}

// lockExactRecordRow locks a metadata row that must still exist under exactly
// this key. An UPDATE to a collation-equivalent field between snapshots can
// leave the old byte-keyed version in place.
func (a *smallRecordAttempt) lockExactRecordRow(ctx context.Context, key RecordKey) error {
	var workspace, field, id string
	err := a.tx.QueryRowContext(ctx, `SELECT workspace_key,field,record_key FROM workspace_metadata_records
		WHERE workspace_key=? AND field=? AND record_key=?`+a.lock, a.workspace, key.Kind, key.ID).Scan(&workspace, &field, &id)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (workspace != a.workspace || field != key.Kind || id != key.ID) {
		return ErrConcurrentWrite
	}
	return err
}
