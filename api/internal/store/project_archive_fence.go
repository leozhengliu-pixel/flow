package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Project headers depend on normalized status definitions. Missing team
// settings can be synthesized from teams. Protect those inputs as well as
// the versioned project rows, including the root's collection layout.
type projectArchiveFence struct {
	generation    string
	head          int64
	root          int64
	epoch         sql.NullInt64
	fields        map[string]int64
	versions      map[RecordKey]int64
	blob          map[RecordKey]bool
	split         projectSplitState
	sizes         map[RecordKey]int64
	firstEmbedded string
}

func (a *smallRecordAttempt) archiveProjectBatch(ctx context.Context, event string, ids map[string]bool, now time.Time) (bool, error) {
	// The ordinary record writer uses READ COMMITTED. Pin the inputs and
	// event preimage together, then release the snapshot before requesting
	// any locks. Never borrow a second pooled connection.
	if err := a.tx.Rollback(); err != nil {
		return true, err
	}
	read, err := a.store.db.BeginTx(ctx, metadataReadOptions(a.tx.dialect))
	if err != nil {
		return true, err
	}
	a.tx = read
	stamp, err := readMetadataStampWithCoverage(ctx, read, a.workspace)
	if err != nil {
		return true, err
	}
	if stamp.workspaceID != a.base.workspaceID || stamp.workspaceID != a.source.Stamp().workspaceID {
		return true, ErrResourceAccessChanged
	}
	a.base = stamp
	f := &projectArchiveFence{}
	split, err := f.begin(ctx, a)
	if err != nil {
		return true, err
	}
	if !split {
		return false, a.resumeArchiveWrite(ctx)
	}

	f.split, err = readProjectSplitState(ctx, a.tx, stamp.workspaceID)
	if err != nil {
		return true, err
	}
	if f.split.phase >= projectSplitCompact {
		if !a.store.db.projectSplitReads.Load() {
			return true, errProjectChildRows
		}
		if f.head < 0 {
			return true, ErrConcurrentWrite
		}
	}
	source, err := f.archiveProjectSource(ctx, a)
	if err != nil {
		return true, err
	}
	defer source.Release()
	candidate, keys, err := a.archiveProjectImage(ctx, source, ids, now)
	if errors.Is(err, ErrNoMutation) && source != a.source {
		// A peer already handled this prefix. Without advancing the local
		// maintenance view each tick can select the same 100 projects forever.
		// Transfer only the complete snapshot and never displace a later install.
		if source.Stamp() != a.base || source.behind.Load() {
			return true, ErrConcurrentWrite
		}
		if err := a.tx.Rollback(); err != nil {
			return true, err
		}
		// No resident policy or cursor is advanced here. Keep the new
		// view uncertified without modifying a shared snapshot's stamp.
		view, err := source.Transform(ctx, func(_ string, n metadataLogicalNode) (metadataAggregateNode, bool, error) {
			return metadataAggregateStoredNode{n}, false, nil
		})
		if err != nil {
			return true, err
		}
		if err := view.setPublicationStamp(copyStamp{workspaceID: a.base.workspaceID, revision: -1}, a.base); err != nil {
			view.Release()
			return true, err
		}
		view.behind.Store(true)
		a.store.installLogicalCandidate(a.workspace, view, a.source, nil)
		return true, ErrNoMutation
	}
	if err != nil {
		return true, err
	}
	defer func() {
		if candidate != nil {
			candidate.Release()
		}
	}()
	slices.SortFunc(keys, func(x, y RecordKey) int { return strings.Compare(x.ID, y.ID) })
	for i, key := range keys {
		if !validMetadataKey(key) || !utf8.ValidString(key.ID) || key.ID == "" || i > 0 && key == keys[i-1] {
			return false, a.resumeArchiveWrite(ctx)
		}
	}
	if err := f.readVersions(ctx, a, keys); err != nil {
		return true, err
	}

	// "workspace" is the scheduler's aggregate ID. An imported object,
	// including a nested one, can actually have that ID. Preserve the
	// resolver's original precedence and never publish a stale local copy.
	ref := eventAggregateRef(event, "workspace")
	previous, err := metadataAggregateResolveRef(ctx, metadataAggregateImage{Source: source}, ref)
	if err != nil {
		return true, err
	}
	next := previous
	if previous != nil {
		next, err = metadataAggregateResolveRef(ctx, metadataAggregateImage{Source: candidate}, ref)
		if err != nil {
			return true, err
		}
	}
	patches := make([]func() error, 0, len(keys))
	if f.split.phase >= projectSplitDualWrite || a.store.db.projectSplitReads.Load() {
		if err := a.owner.reserve(ctx, uint64(len(keys))*128); err != nil {
			return true, err
		}
		f.sizes = make(map[RecordKey]int64, len(keys))
	}
	for _, key := range keys {
		if f.sizes != nil && !f.blob[key] {
			patch, err := f.prepareArchivePatch(ctx, a, key, now)
			if err != nil {
				return true, err
			}
			patches = append(patches, patch)
			continue
		}
		if f.split.phase >= projectSplitDualWrite {
			return true, errProjectChildRows
		}
		var physical any = key.ID
		if f.blob[key] {
			physical = []byte(key.ID)
		}
		patch, err := a.prepareRecordJSONPatch(ctx, "projects", physical, []string{"archivedAt", "updatedAt"}, []any{now, now})
		if err != nil {
			return true, err
		}
		patches = append(patches, patch)
	}
	if err := a.resumeArchiveWrite(ctx); err != nil {
		return true, err
	}
	eventRevision := a.base.revision
	a.recordFenced = true
	a.fenceRecipients = true
	image := candidate
	candidate = nil // commitResolvedEvent owns it from here
	return true, a.commitResolvedEvent(ctx, image, event, "workspace", nil, func(prior bool) (metadataAggregateNode, error) {
		if prior {
			return previous, nil
		}
		return next, nil
	}, func() error {
		if err := a.tx.measureWriteLock(ctx, func() error { return f.lock(ctx, a, keys) }); err != nil {
			return err
		}
		// Reuse a negative lookup only if the intervening write could
		// not introduce an aggregate. Keep the original installation stamp.
		if previous == nil && f.head >= 0 {
			current, err := readMetadataStamp(ctx, a.tx, a.workspace)
			if err != nil {
				return err
			}
			if current != a.base {
				if current.workspaceID != a.base.workspaceID || current.revision != a.base.revision+1 {
					return ErrConcurrentWrite
				}
				if err := f.checkArchiveDelta(ctx, a); err != nil {
					return err
				}
				eventRevision = current.revision
			}
		}
		for _, patch := range patches {
			if err := patch(); err != nil {
				return err
			}
		}
		return nil
	}, func() error {
		// Absence is also an input: an unrelated project can acquire a
		// nested resource named "workspace" after the snapshot closes.
		stamp, err := readMetadataStamp(ctx, a.tx, a.workspace)
		if err != nil {
			return err
		}
		if stamp.workspaceID != a.base.workspaceID || stamp.revision != eventRevision+a.tx.captureMetadataCommitStamp(a.workspace).ownAdvance {
			return ErrConcurrentWrite
		}
		if f.split.phase >= projectSplitCompact {
			return f.checkArchiveHead(ctx, a, eventRevision-a.base.revision)
		}
		return nil
	})
}

// A fallback transaction can read a newer root on every statement.
// Read both parts of the layout together, without copying the root.
func (a *smallRecordAttempt) checkArchiveLayout(ctx context.Context) error {
	var shape sql.NullString
	var noPrefix int
	query := "SELECT " + a.store.jsonText("data", metadataCollectionsKey+".projects") +
		",CASE WHEN " + journalNoInlineArraySQL(a.tx.dialect, "data", "projects") +
		" THEN 1 ELSE 0 END FROM workspace_states WHERE workspace_key=?"
	if err := a.tx.QueryRowContext(ctx, query, a.workspace).Scan(&shape, &noPrefix); err != nil {
		return err
	}
	if shape.Valid && (shape.String != "array" || noPrefix != 1) {
		return ErrBoundedMetadataCoverage
	}
	return nil
}

func (a *smallRecordAttempt) resumeArchiveWrite(ctx context.Context) error {
	if err := a.tx.Rollback(); err != nil {
		return err
	}
	tx, err := a.store.db.BeginTx(ctx, a.store.recordTxOptions())
	if err == nil {
		a.tx = tx
	}
	return err
}

func (f *projectArchiveFence) archiveProjectSource(ctx context.Context, a *smallRecordAttempt) (*metadataLogicalSource, error) {
	// A child-only commit can change the winner of the event lookup
	// without advancing the parent version or the metadata stamp.
	if a.source.Stamp() == a.base && !a.source.behind.Load() {
		if f.split.phase < projectSplitCompact {
			return a.source, a.source.Retain()
		}
		b := a.source.projectBoundary.Load()
		if b != nil && b.workspace == a.workspace && b.stamp == a.base && b.projectPhase == f.split.phase &&
			b.generation == f.generation && b.journal != nil && b.journal.head == f.head {
			if err := b.checkProjectBoundary(ctx, a.tx, f.head); err == nil {
				return a.source, a.source.Retain()
			} else if !errors.Is(err, errColdPublishInexact) {
				return nil, err
			}
		}
	}
	// The event resolver needs a complete normalized image. Derive a
	// private snapshot from the known generation, without installing it
	// or acquiring writeMu. A missing base requires canonical recovery.
	parser, release, err := a.store.tryAdmitAdditionalMetadataWork(ctx, 2<<20)
	if err != nil {
		return nil, err
	}
	defer release()
	source, ok, err := a.store.snapshotSourceFromKnown(parser, a.tx, a.workspace, a.base, a.owner)
	if err != nil || ok {
		return source, err
	}
	_, _, _, source, err = a.store.readMetadataLogicalWorkspaceAdmitted(parser, a.tx, a.workspace, func(size uint64) error {
		return a.owner.reserve(ctx, size)
	})
	return source, err
}

func (f *projectArchiveFence) begin(ctx context.Context, a *smallRecordAttempt) (bool, error) {
	var shape sql.NullString
	var split int
	text := a.store.jsonText
	err := a.tx.QueryRowContext(ctx, "SELECT m.generation,v.version,e.epoch,"+
		"CASE WHEN EXISTS(SELECT 1 FROM record_journal WHERE workspace_id=w.workspace_id AND seq IS NULL) THEN -1 ELSE COALESCE((SELECT head FROM workspace_record_journal_heads WHERE workspace_id=w.workspace_id),0) END,"+
		text("w.data", metadataCollectionsKey+".projects")+",CASE WHEN COALESCE("+text("w.data", "projects")+",'null') IN ('null','[]') THEN 1 ELSE 0 END"+
		` FROM workspace_states w JOIN record_versions v ON v.workspace_key=w.workspace_key
		AND v.field='@core' AND v.record_key='root' AND v.deleted=0
		LEFT JOIN workspace_authz_epochs e ON e.workspace_id=w.workspace_id
		CROSS JOIN record_journal_mode m WHERE w.workspace_key=? AND w.workspace_id=? AND m.id=1 AND m.enabled=1 AND m.capturing=1`,
		a.workspace, a.base.workspaceID).Scan(&f.generation, &f.root, &f.epoch, &f.head, &shape, &split)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (f.root <= 0 || f.generation == "") {
		return false, ErrRecordJournalCoverage
	}
	if err != nil || split != 1 || shape.String != "array" {
		return false, err
	}
	var state coldPublishState
	if err := state.readFieldVersions(ctx, a.tx, a.workspace); err != nil {
		return false, err
	}
	f.fields = state.fieldVersions
	return true, nil
}

func (f *projectArchiveFence) readVersions(ctx context.Context, a *smallRecordAttempt, keys []RecordKey) error {
	sqlite := a.tx.dialect == "sqlite"
	where, args := recordFencePredicate(a.workspace, keys, sqlite)
	storage := "0"
	if sqlite {
		storage = "CASE WHEN typeof(record_key)='blob' THEN 1 ELSE 0 END"
	}
	rows, err := a.tx.QueryContext(ctx, "SELECT record_key,version,deleted,"+storage+" FROM record_versions WHERE "+where, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	f.versions = make(map[RecordKey]int64, len(keys))
	f.blob = make(map[RecordKey]bool)
	for rows.Next() {
		var id string
		var version int64
		var deleted, blob int
		if err := rows.Scan(&id, &version, &deleted, &blob); err != nil {
			return err
		}
		key := RecordKey{"projects", id}
		if version <= 0 || deleted != 0 || f.versions[key] != 0 {
			return ErrRecordJournalCoverage
		}
		f.versions[key], f.blob[key] = version, blob != 0
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(f.versions) != len(keys) {
		return ErrRecordJournalCoverage
	}
	return nil
}

func (f *projectArchiveFence) lock(ctx context.Context, a *smallRecordAttempt, keys []RecordKey) error {
	if !f.epoch.Valid {
		if _, err := a.tx.ExecContext(ctx, "INSERT INTO workspace_authz_epochs(workspace_id,epoch) VALUES(?,0) ON CONFLICT DO NOTHING", a.base.workspaceID); err != nil {
			return err
		}
		f.epoch.Valid = true
	}
	epoch, err := a.authorizationEpoch(ctx, a.shareLock)
	if err != nil {
		return err
	}
	if epoch != f.epoch {
		return ErrConcurrentWrite
	}
	var generation string
	var root int64
	err = a.tx.QueryRowContext(ctx, `SELECT m.generation,v.version FROM record_journal_mode m CROSS JOIN record_versions v
		WHERE m.id=1 AND m.enabled=1 AND m.capturing=1 AND v.workspace_key=? AND v.field='@core'
		AND v.record_key='root' AND v.deleted=0`+a.shareLock, a.workspace).Scan(&generation, &root)
	if errors.Is(err, sql.ErrNoRows) || err == nil && generation != f.generation {
		return ErrRecordJournalCoverage
	}
	if err != nil {
		return err
	}
	if root != f.root {
		return ErrConcurrentWrite
	}
	if err := fenceFieldVersions(a.tx, a.workspace, []string{"teams", "teamSettings", "projectStatuses"}, f.fields); err != nil {
		return err
	}
	actual, err := a.tx.lockRecordVersions(a.workspace, keys, true)
	if err != nil {
		return err
	}
	for _, key := range keys {
		v, exists := actual[key]
		if !exists || v.version <= 0 {
			return ErrRecordJournalCoverage
		}
		if v.deleted || v.version != f.versions[key] {
			return &errRecordVersionConflict{keys: []metadataRecordKey{{key.Kind, key.ID}}}
		}
	}
	// Other writers can lock the canonical row before its trigger takes
	// the version. Never wait for that row while holding the version.
	lock := a.lock
	if lock != "" {
		lock += " NOWAIT"
	}
	where, args := recordFencePredicate(a.workspace, keys, a.tx.dialect == "sqlite")
	storage := "0"
	if a.tx.dialect == "sqlite" {
		storage = "CASE WHEN typeof(record_key)='blob' THEN 1 ELSE 0 END"
	}
	// For byte patches the original ID was verified in the pinned
	// snapshot. Avoid parsing a potentially large JSON object under lock.
	identity := a.store.jsonText("data", "id")
	if len(f.sizes) == len(keys) {
		identity = "record_key"
	}
	rows, err := a.tx.QueryContext(ctx, "SELECT record_key,"+identity+","+storage+","+metadataByteLength(a.tx.dialect, "data")+" FROM workspace_metadata_records WHERE "+where+" ORDER BY field,record_key"+lock, args...)
	if err != nil {
		return archiveProjectLockError(err)
	}
	defer rows.Close()
	seen := make(map[string]bool, len(keys))
	for rows.Next() {
		var id, stored string
		var blob int
		var size int64
		if err := rows.Scan(&id, &stored, &blob, &size); err != nil {
			return err
		}
		key := RecordKey{"projects", id}
		if id != stored || seen[id] || f.versions[key] == 0 || f.blob[key] != (blob != 0) {
			return ErrRecordJournalCoverage
		}
		if before, ok := f.sizes[key]; ok && before != size {
			return ErrConcurrentWrite
		}
		seen[id] = true
	}
	if err := rows.Err(); err != nil {
		return archiveProjectLockError(err)
	}
	if len(seen) != len(keys) {
		return ErrRecordJournalCoverage
	}
	current, err := a.tx.lockProjectSplitState(ctx, a.base.workspaceID)
	if err != nil {
		return err
	}
	if current.phase != f.split.phase || f.firstEmbedded != "" && current.checkpoint >= f.firstEmbedded {
		return ErrConcurrentWrite
	}
	return checkRecordJournalCoverage(ctx, a.tx, a.workspace)
}

func archiveProjectLockError(err error) error {
	switch DatabaseErrorCode(err) {
	case "mysql_3572", "postgres_55P03":
		return ErrConcurrentWrite
	}
	return err
}

// The legacy lookup searches every nested ID. A single API key has no
// nested entity, so a verified other ID preserves a previously empty lookup.
// This is never used as a substitute for checking the archive inputs.
func (f *projectArchiveFence) checkArchiveDelta(ctx context.Context, a *smallRecordAttempt) error {
	const limit = 4096
	release, err := a.owner.retain(ctx, 2*limit*32)
	if err != nil {
		return err
	}
	defer release()
	query := "SELECT CASE WHEN " + metadataByteLength(a.tx.dialect, "j.payload") + "<=? THEN j.payload END" +
		` FROM workspace_record_journal_heads h JOIN record_journal j ON j.workspace_id=h.workspace_id AND j.seq=h.head
    WHERE h.workspace_id=? AND h.head=? AND h.pruned<=?
    AND NOT EXISTS(SELECT 1 FROM record_journal u WHERE u.workspace_id=h.workspace_id AND u.seq IS NULL)`
	var raw []byte
	err = a.tx.QueryRowContext(ctx, query, limit, a.base.workspaceID, f.head+1, f.head).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrConcurrentWrite
	}
	if err != nil {
		return err
	}
	var delta CommittedChange
	if json.Unmarshal(raw, &delta) != nil || len(delta.Records) != 1 || len(delta.Invalidations) != 0 {
		return ErrConcurrentWrite
	}
	d := delta.Records[0]
	if d.Key.Kind != "apiKeys" || d.Deleted || d.Key.ID == "" || d.Key.ID == "workspace" || !validMetadataKey(d.Key) {
		return ErrConcurrentWrite
	}
	v, err := strconv.ParseInt(d.Version, 10, 64)
	if err != nil || v <= 0 {
		return ErrConcurrentWrite
	}
	where, args := recordFencePredicate(a.workspace, []RecordKey{d.Key}, a.tx.dialect == "sqlite")
	// Test the physical version and the typed identity. LIMIT 2 detects
	// aliases of the same key in SQLite without selecting an unbounded row.
	query = "SELECT CASE WHEN " + metadataByteLength(a.tx.dialect, "data") + "<=? THEN data END FROM workspace_metadata_records r WHERE " + where +
		` AND EXISTS (SELECT 1 FROM record_versions v WHERE v.workspace_key=r.workspace_key AND v.field=r.field AND v.record_key=r.record_key AND v.version=? AND v.deleted=0) LIMIT 2`
	args = append(append([]any{limit}, args...), v)
	rows, err := a.tx.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	found := false
	for rows.Next() {
		if err := rows.Scan(&raw); err != nil {
			return err
		}
		if found || !archiveDeltaIdentity(raw, d.Key) {
			return ErrConcurrentWrite
		}
		found = true
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if !found {
		return ErrConcurrentWrite
	}
	return nil
}

// An added map or nested entity would invalidate the negative lookup proof.
func archiveDeltaIdentity(raw []byte, key RecordKey) bool {
	_, field, ok := metadataLogicalField(key.Kind)
	if !ok || field.Type.Kind() != reflect.Slice || field.Type.Elem().Kind() != reflect.Struct ||
		!utf8.Valid(raw) || !json.Valid(raw) || key.ID == "" || key.ID == "workspace" {
		return false
	}
	plan := aggregateSearchPlanFor(field.Type.Elem(), map[reflect.Type]bool{})
	if len(plan.idIndex) != 1 || len(plan.fields) != 0 {
		return false
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	start, err := d.Token()
	if err != nil || start != json.Delim('{') {
		return false
	}
	found := false
	for d.More() {
		token, err := d.Token()
		name, ok := token.(string)
		if err != nil || !ok {
			return false
		}
		if strings.EqualFold(name, "id") {
			var id string
			if found || name != "id" || d.Decode(&id) != nil || id != key.ID {
				return false
			}
			found = true
		} else {
			var ignored json.RawMessage
			if d.Decode(&ignored) != nil {
				return false
			}
		}
	}
	return found
}
