package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"reflect"
	"strconv"
	"unicode/utf8"

	"flow/api/internal/domain"
)

// A standalone delete needs exact inputs for the document, its negative
// links, and the legacy aggregate resolver. A verified gap consisting only
// of unrelated credential updates leaves these inputs unchanged.
type documentDeleteFence struct {
	standalone                  bool
	source                      *metadataLogicalSource
	stamp                       copyStamp
	generation                  string
	epoch                       sql.NullInt64
	unsettled                   bool
	key                         RecordKey
	version, root, head         int64
	webhook, metadataRecipients bool
	trash                       RecordKey
	trashRow                    metadataLogicalNode
}

func (s *SQLiteStore) beginDocumentDelete(ctx context.Context, owner *ResourceRead, workspace string, p *portfolioDocumentImage) (*documentDeleteFence, error) {
	actor, ok := actorFromContext(ctx)
	field, _ := metadataAggregatePrefixField(p.ref)
	key := RecordKey{"documents", p.ref}
	if !ok || actor.ID == "" || actor.App || actor.Via != nil || actor.OAuthClientID != "" || field != "documents" || !validMetadataKey(key) || !utf8.ValidString(p.ref) || validatesDocumentSubscribers(ctx) {
		return nil, nil
	}
	// A personal key also resolves to an ordinary user. Its credential
	// restrictions are not covered by the session deletion fence.
	if audit, present := AuditRequestFrom(ctx); present && (audit.ActorType != AuditActorUser || audit.ActorID != actor.ID || audit.UserID != actor.ID) {
		return nil, nil
	}
	tx, err := s.db.BeginTx(ctx, s.preparationOptions())
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	f := &documentDeleteFence{key: key, standalone: tx.preparation}
	var reuse bool
	if tx.dialect == "sqlite" {
		ok, err := f.readSQLiteDeleteStart(ctx, tx, s, workspace, owner.source.Stamp().workspaceID)
		if err != nil || !ok {
			return nil, err
		}
		reuse = owner.source.Stamp() == f.stamp && !owner.source.behind.Load()
	} else {
		f.stamp, err = readMetadataStampWithCoverage(ctx, tx, workspace)
		if err != nil {
			return nil, err
		}
		if f.stamp.workspaceID != owner.source.Stamp().workspaceID {
			return nil, ErrResourceAccessChanged
		}
		a := newSmallRecordAttempt(s, tx, owner, workspace, f.stamp, owner.source)
		base, err := a.beginDocumentCreateFence(ctx)
		if err != nil || base == nil {
			return nil, err
		}
		f.generation, f.root, reuse = base.generation, base.root, base.reuseInputs
		if f.epoch, err = a.authorizationEpoch(ctx, ""); err != nil {
			return nil, err
		}
		if err = f.readJournalStart(ctx, tx); err != nil {
			return nil, err
		}
	}
	a := newSmallRecordAttempt(s, tx, owner, workspace, f.stamp, owner.source)
	if !reuse {
		reuse, err = f.canReuseDeleteInputs(ctx, a)
		if err != nil {
			return nil, err
		}
	}
	if reuse {
		if err := a.source.Retain(); err != nil {
			return nil, err
		}
		f.source = a.source
	} else {
		parser, release, err := s.tryAdmitAdditionalMetadataWork(ctx, 2<<20)
		if err != nil {
			return nil, err
		}
		defer release()
		source, ok, err := s.snapshotSourceFromKnown(parser, tx, snapshotRecoveryKey{workspace: workspace, stamp: f.stamp}, owner)
		if err != nil || !ok {
			return nil, err
		}
		f.source = source
	}
	keep := false
	defer func() {
		if !keep {
			f.source.Release()
		}
	}()
	index, _, _ := metadataLogicalField("documents")
	lookup, err := buildDocumentPointIndex(ctx, f.source.fields[index], nil, nil)
	if err != nil || lookup == nil {
		return nil, err
	}
	ordinal, matches := lookup.resolve(p.ref)
	if ordinal < 0 || len(matches) != 1 || lookup.rows[ordinal].id != p.ref {
		return nil, nil
	}
	standalone := false
	err = owner.withHeader(ctx, lookup.rows[ordinal].node, []string{"ProjectIDs", "IssueID", "InheritedTeamIDs", "IssueTeamID", "SubscriberIDs"}, func(v reflect.Value) error {
		doc := v.Interface().(domain.Document)
		standalone = len(doc.ProjectIDs) == 0 && doc.IssueID == "" && len(doc.InheritedTeamIDs) == 0 && doc.IssueTeamID == ""
		for _, id := range doc.SubscriberIDs {
			if id != actor.ID {
				standalone = false
			}
		}
		return nil
	})
	if err != nil || !standalone {
		return nil, err
	}
	if tx.dialect == "sqlite" {
		// Only a standalone target needs a live version.
		if f.version <= 0 {
			return nil, ErrRecordJournalCoverage
		}
	} else {
		// The exact writer owns root transitions, including the first trash entry.
		var shape sql.NullString
		var split int
		err = tx.QueryRowContext(ctx, "SELECT "+s.jsonText("data", metadataCollectionsKey+".trash")+",CASE WHEN COALESCE("+s.jsonText("data", "trash")+",'null') IN ('null','[]') THEN 1 ELSE 0 END FROM workspace_states WHERE workspace_key=?", workspace).Scan(&shape, &split)
		if err != nil || shape.String != "array" || split != 1 {
			return nil, err
		}
		var deleted int
		err = tx.QueryRowContext(ctx, "SELECT version,deleted FROM record_versions WHERE workspace_key=? AND field='documents' AND record_key=?", workspace, p.ref).Scan(&f.version, &deleted)
		if errors.Is(err, sql.ErrNoRows) || err == nil && (f.version <= 0 || deleted != 0) {
			return nil, ErrRecordJournalCoverage
		}
		if err != nil {
			return nil, err
		}
	}
	if s.webhookConfigured() {
		a.source = f.source
		f.webhook, err = a.fencedWebhookNeeded(ctx)
		f.metadataRecipients = a.metadataRecipients
		if err != nil {
			return nil, err
		}
	}
	keep = true
	return f, nil
}

// The delete snapshot owns the revision, both layouts, the journal
// boundary and the target version. All are point reads off the same root.
// A missing target can still resolve to an alias on the exact path.
func (f *documentDeleteFence) readSQLiteDeleteStart(ctx context.Context, tx *sqlTx, s *SQLiteStore, workspace, workspaceID string) (bool, error) {
	coverage, args := recordJournalCoverageSQL(tx, workspace)
	query := `SELECT ` + metadataStampColumns + `,(` + coverage + `),
		(SELECT generation FROM record_journal_mode WHERE id=1 AND enabled=1 AND capturing=1),
		(SELECT version FROM record_versions WHERE workspace_key=? AND field='@core' AND record_key='root' AND deleted=0),
		(SELECT epoch FROM workspace_authz_epochs WHERE workspace_id=w.workspace_id),
		COALESCE((SELECT head FROM workspace_record_journal_heads WHERE workspace_id=w.workspace_id),0),
		EXISTS(SELECT 1 FROM record_journal WHERE workspace_id=w.workspace_id AND seq IS NULL),
		COALESCE((SELECT version FROM record_versions WHERE workspace_key=? AND field='documents' AND record_key=? AND deleted=0),0),
		` + s.jsonText("w.data", metadataCollectionsKey+".documents") + "," + journalNoInlineDocumentsSQL(tx.dialect, "w.data") + "," +
		s.jsonText("w.data", metadataCollectionsKey+".trash") + ",COALESCE(" + s.jsonText("w.data", "trash") + `,'null') IN ('null','[]')
		FROM workspace_states w WHERE w.workspace_key=?`
	args = append(append([]any{workspace, cacheKindMetadata}, args...), workspace, workspace, f.key.ID, workspace)
	var gaps int
	var generation, documents, trash sql.NullString
	var root sql.NullInt64
	var splitDocuments, splitTrash bool
	err := tx.QueryRowContext(ctx, query, args...).Scan(&f.stamp.workspaceID, &f.stamp.revision, &gaps,
		&generation, &root, &f.epoch, &f.head, &f.unsettled, &f.version, &documents, &splitDocuments, &trash, &splitTrash)
	if err != nil {
		return false, err
	}
	if gaps != 0 {
		return false, ErrRecordJournalCoverage
	}
	if f.stamp.workspaceID != workspaceID {
		return false, ErrResourceAccessChanged
	}
	f.generation, f.root = generation.String, root.Int64
	if f.root <= 0 || f.generation == "" {
		return false, ErrRecordJournalCoverage
	}
	f.unsettled = f.unsettled || f.head < 0
	return splitDocuments && splitTrash && documents.String == "array" && trash.String == "array", nil
}

// A previously pending transaction may acquire a sequence during the
// callback. It cannot account for a later metadata revision. Read both
// pieces in the same snapshot, without another SQL round trip.
func (f *documentDeleteFence) readJournalStart(ctx context.Context, tx *sqlTx) error {
	var pending int
	id := f.stamp.workspaceID
	err := tx.QueryRowContext(ctx, `SELECT COALESCE((SELECT head FROM workspace_record_journal_heads WHERE workspace_id=?),0),
    CASE WHEN EXISTS (SELECT 1 FROM record_journal WHERE workspace_id=? AND seq IS NULL) THEN 1 ELSE 0 END`, id, id).Scan(&f.head, &pending)
	f.unsettled = pending != 0 || f.head < 0
	return err
}

// Never infer a journal boundary from the revision alone. Policy and
// logical installations may advance independently, including at the same
// metadata stamp. The retained source must own the installation's exact,
// fully numbered SQL snapshot and its original generation.
func (f *documentDeleteFence) canReuseDeleteInputs(ctx context.Context, a *smallRecordAttempt) (bool, error) {
	source := a.source
	state := source.fenceState.Load()
	if f.unsettled || state == nil || state.journal == nil || source.behind.Load() || coldIncrementalDisabled.Load() || legacyMetadataPointPlansOff.Load() {
		return false, nil
	}
	j := state.journal
	if j.state != state || j.workspace != a.workspace || j.workspace != state.workspace ||
		j.stamp != state.stamp || j.stamp != source.Stamp() || j.stamp.workspaceID != f.stamp.workspaceID || j.stamp.revision < 0 ||
		j.generation != state.generation || j.generation != f.generation || j.generation == "" ||
		!f.epoch.Valid || j.epoch != f.epoch.Int64 {
		return false, nil
	}
	peers := f.stamp.revision - j.stamp.revision
	if peers < 1 || peers > deleteJournalLimit || f.head-j.head != peers {
		return false, nil
	}
	installed := func() bool {
		r := a.store.metadataResidency
		r.mu.Lock()
		defer r.mu.Unlock()
		head, present := r.applied[a.workspace]
		return present && head == j.head && r.stamps[a.workspace] == j.stamp && r.logical[a.workspace] == source && !source.behind.Load()
	}
	if !installed() {
		return false, nil
	}
	// Keep the ordinary private derivation for layout transitions, missing
	// document versions, or noncanonical credential arrays.
	// Deletion removes a document. Restoration consumes the trash row.
	// Check the version of the row whose payload the callback will use.
	target := state.records[f.key.Kind][f.key.ID]
	if target.physical || target.version <= 0 || len(state.records["trash"]) == 0 {
		return false, nil
	}
	if f.key.Kind == "documents" && len(state.records["documents"]) <= 1 {
		return false, nil
	}
	for _, field := range []string{"documents", "trash", "apiKeys"} {
		if !coldPublishPatchShape(field, source, state) {
			return false, nil
		}
	}
	// The legacy aggregate search sees native IDs, including malformed old
	// arrays whose physical keys disagree. Verify the small credential frame
	// once, and always use the old path for larger or ambiguous collections.
	keys := state.records["apiKeys"]
	if len(keys) == 0 || len(keys) > deleteJournalLimit {
		return false, nil
	}
	index, _, _ := metadataLogicalField("apiKeys")
	frame := source.fields[index]
	count, present, err := metadataLogicalCollectionSize(ctx, frame)
	if err != nil || !present || count != len(keys) {
		return false, ctx.Err()
	}
	release, err := a.owner.retain(ctx, deleteJournalLimit*deleteJournalBytes)
	if err != nil {
		return false, ctx.Err()
	}
	defer release()
	seen := map[string]bool{}
	err = frame.children(ctx, false, func(_ reflect.Value, row metadataLogicalNode) error {
		id, err := issueHotField(ctx, row, "ID")
		if err != nil {
			return err
		}
		if id.cost > 2048 {
			return ErrBoundedMetadataCoverage
		}
		value, err := id.Value(ctx, 2048)
		if err != nil {
			return err
		}
		key := value.String()
		record := keys[key]
		if key == "" || key == f.key.ID || seen[key] || record.physical || record.version <= 0 || !utf8.ValidString(key) || !validMetadataKey(RecordKey{"apiKeys", key}) {
			return ErrBoundedMetadataCoverage
		}
		seen[key] = true
		return nil
	})
	if err != nil || len(seen) != len(keys) {
		return false, ctx.Err()
	}
	ok, err := f.verifyDeleteGap(ctx, a, j, peers, keys, target.version)
	return ok && installed(), err
}

const deleteJournalBytes = 8192

// This read runs in the repeatable preparation snapshot. Unlike the
// commit-time check, neither endpoint can include a pending transaction.
// Each changed row must be an existing credential, with a strictly newer
// version and a canonical current ID. No other field can be skipped.
func (f *documentDeleteFence) verifyDeleteGap(ctx context.Context, a *smallRecordAttempt, j *recordFenceJournal, peers int64, keys map[string]coldPublishRecord, targetVersion int64) (bool, error) {
	payload := "j.payload"
	if a.tx.dialect == "sqlite" {
		payload = "CAST(j.payload AS BLOB)"
	}
	rows, err := a.tx.QueryContext(ctx, `SELECT j.seq,j.id,j.authz_epoch,CASE WHEN LENGTH(`+payload+`)<=? THEN `+payload+` END
 FROM record_journal j JOIN workspace_record_journal_heads h ON h.workspace_id=j.workspace_id
 WHERE j.workspace_id=? AND j.seq>? AND h.head=? AND h.pruned<=?
 AND NOT EXISTS(SELECT 1 FROM record_journal WHERE workspace_id=? AND seq IS NULL)
 ORDER BY j.seq LIMIT ?`, deleteJournalBytes, f.stamp.workspaceID, j.head, f.head, j.head, f.stamp.workspaceID, deleteJournalLimit+1)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	window := documentDeleteJournal{start: j.head}
	latest := map[string]int64{}
	for rows.Next() {
		var seq sql.NullInt64
		var id, epoch string
		var raw []byte
		if err := rows.Scan(&seq, &id, &epoch, &raw); err != nil {
			return false, err
		}
		if !seq.Valid || !window.add(f.head, j.head, seq, false, false) || window.peers > peers {
			return false, nil
		}
		var change CommittedChange
		if !f.independentCredentialChange(raw, id, epoch, &change) {
			return false, nil
		}
		for _, delta := range change.Records {
			key := delta.Key.ID
			before, ok := keys[key]
			version, err := strconv.ParseInt(delta.Version, 10, 64)
			if !ok || err != nil || delta.Deleted || version <= before.version || version <= latest[key] {
				return false, nil
			}
			latest[key] = version
		}
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	if window.peers != peers || window.numbered != (uint32(1)<<peers)-1 {
		return false, nil
	}
	var version int64
	err = a.tx.QueryRowContext(ctx, "SELECT version FROM record_versions WHERE workspace_key=? AND field=? AND record_key=? AND deleted=0", a.workspace, f.key.Kind, f.key.ID).Scan(&version)
	if errors.Is(err, sql.ErrNoRows) || err == nil && version != targetVersion {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	// One bounded batch of point reads. Keep both SQLite storage classes
	// visible and decline duplicate, missing, or differently spelled keys.
	ids := sortedKeys(latest)
	clause, args := bindList("r.record_key", ids)
	data := "r.data"
	if a.tx.dialect == "sqlite" {
		// Use a single IN for both key types to preserve index seeks.
		data = "CAST(r.data AS BLOB)"
		clause, args = bindList("r.record_key", append(ids, ids...))
		for i, id := range ids {
			args[i+len(ids)] = []byte(id)
		}
	}
	args = append([]any{deleteJournalBytes, a.workspace}, args...)
	rows, err = a.tx.QueryContext(ctx, `SELECT r.record_key,v.version,CASE WHEN LENGTH(`+data+`)<=? THEN `+data+` END
 FROM workspace_metadata_records r LEFT JOIN record_versions v ON v.workspace_key=r.workspace_key AND v.field=r.field AND v.record_key=r.record_key AND v.deleted=0
 WHERE r.workspace_key=? AND r.field='apiKeys' AND `+clause, args...)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var key string
		var current sql.NullInt64
		var raw []byte
		if err := rows.Scan(&key, &current, &raw); err != nil {
			return false, err
		}
		expected, ok := latest[key]
		if !ok || !current.Valid || current.Int64 != expected {
			return false, nil
		}
		var identity struct {
			ID string `json:"id"`
		}
		if len(raw) > deleteJournalBytes || json.Unmarshal(raw, &identity) != nil || identity.ID != key {
			return false, nil
		}
		delete(latest, key)
	}
	return len(latest) == 0, rows.Err()
}

func (f *documentDeleteFence) standaloneDocument(data domain.Bootstrap) bool {
	return len(data.Documents) == 1 && data.Documents[0].ID == f.key.ID && len(data.Projects) == 0 && len(data.Drafts) == 0 && len(data.Favorites) == 0 && len(data.Subscriptions) == 0
}

// The callback and portfolioDocumentImage.image have already checked and
// applied exactly one removal and one prepend. Keep first/last transitions
// and noncanonical IDs on the complete plan. Never build an index of the
// requested trash collection to obtain just its first row.
func (f *documentDeleteFence) selectTrash(ctx context.Context, requested *metadataLogicalSource, entry domain.TrashEntry) error {
	key := RecordKey{"trash", entry.ID}
	if legacyMetadataPointPlansOff.Load() || entry.ResourceType != "document" || key.ID == "" || !validMetadataKey(key) || !utf8.ValidString(key.ID) {
		return nil
	}
	if requested.Stamp().workspaceID != f.stamp.workspaceID || f.source.Stamp().workspaceID != f.stamp.workspaceID {
		return ErrResourceAccessChanged
	}
	if err := validateMetadataLogicalRootIdentity(ctx, requested); err != nil {
		return err
	}
	for _, name := range []string{"documents", "trash"} {
		index, _, _ := metadataLogicalField(name)
		before, present, err := metadataLogicalCollectionSize(ctx, f.source.fields[index])
		if err != nil {
			return err
		}
		if !present || before == 0 || name == "documents" && before == 1 {
			return nil
		}
		after, present, err := metadataLogicalCollectionSize(ctx, requested.fields[index])
		if err != nil {
			return err
		}
		if !present || (name == "documents" && after != before-1) || (name == "trash" && after != before+1) {
			return ErrBoundedMetadataCoverage
		}
	}
	index, _, _ := metadataLogicalField("trash")
	err := requested.fields[index].children(ctx, false, func(_ reflect.Value, row metadataLogicalNode) error {
		id, err := issueHotField(ctx, row, "ID")
		if err != nil {
			return err
		}
		match, err := id.StringEqual(ctx, key.ID)
		if err != nil {
			return err
		}
		if !match {
			return ErrBoundedMetadataCoverage
		}
		row.window = nil
		f.trash, f.trashRow = key, row
		return ErrMetadataIterationDone
	})
	if errors.Is(err, ErrMetadataIterationDone) {
		return nil
	}
	if err == nil {
		return ErrBoundedMetadataCoverage
	}
	return err
}

// Reserve the new key after the document version and check physical
// absence, including historical SQLite blob keys, before the upsert.
func (f *documentDeleteFence) reserveTrash(ctx context.Context, a *smallRecordAttempt) error {
	keys := []RecordKey{f.trash}
	versions, err := a.tx.reserveAndLockVersions(a.workspace, keys, keys, true)
	if err != nil {
		return err
	}
	if row, ok := versions[f.trash]; ok && !row.deleted {
		return ErrConcurrentWrite
	} else if !ok && a.tx.dialect != "sqlite" {
		return ErrRecordJournalCoverage
	}
	where, args := recordFencePredicate(a.workspace, keys, a.tx.dialect == "sqlite")
	var exists int
	err = a.tx.QueryRowContext(ctx, "SELECT 1 FROM workspace_metadata_records WHERE "+where+" LIMIT 1", args...).Scan(&exists)
	if err == nil {
		return ErrRecordJournalCoverage
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	return nil
}

func (f *documentDeleteFence) persist(ctx context.Context, a *smallRecordAttempt, requested *metadataLogicalSource) (*metadataLogicalSource, error) {
	if a.tx.dialect == "sqlite" {
		if err := f.reserveTrash(ctx, a); err != nil {
			return nil, err
		}
	}
	// workspace_metadata_order_idx covers the one boundary the prepend reads.
	var first int64
	err := a.tx.QueryRowContext(ctx, "SELECT collection_order FROM workspace_metadata_records WHERE workspace_key=? AND field='trash' ORDER BY collection_order LIMIT 1", a.workspace).Scan(&first)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrConcurrentWrite
	}
	if err != nil {
		return nil, err
	}
	if first == math.MinInt64 || int64(int(first-1)) != first-1 {
		return nil, ErrBoundedMetadataCoverage
	}
	if err := deleteMetadataRecordRow(ctx, a.tx, a.workspace, metadataRecordKey{f.key.Kind, f.key.ID}); err != nil {
		return nil, err
	}
	field, _ := metadataFieldByName("trash")
	plan := legacyMetadataWritePlan{store: a.store, tx: a.tx, workspace: a.workspace, workspaceID: a.base.workspaceID, work: a.owner, actual: requested}
	trash := legacyMetadataWriteField{field: field, before: f.source.fields[field.index], next: requested.fields[field.index]}
	order := int(first - 1)
	row := legacyMetadataWriteRow{id: f.trash.ID, ordinal: order, oldOrdinal: -1, next: f.trashRow}
	if handled, err := plan.writeLargeRow(ctx, &trash, &row, order); err != nil {
		return nil, err
	} else if !handled {
		work := &ResourceRead{store: a.store}
		defer work.Close()
		if err := legacyActorWriteNodeWork(ctx, work, row.next, 64); err != nil {
			return nil, err
		}
		value, err := row.next.Value(ctx, metadataWorkBytes())
		if err != nil {
			return nil, err
		}
		raw, err := encodeOwnedMetadataRecord(ctx, work, value)
		if err != nil {
			return nil, err
		}
		if err := writeOwnedMetadataRecordRow(ctx, a.store, a.tx, a.workspace, metadataRecordKey{f.trash.Kind, f.trash.ID}, metadataRecord{data: raw, order: order}, nil); err != nil {
			return nil, err
		}
	}
	if err := requested.Retain(); err != nil {
		return nil, err
	}
	return requested, nil
}

// The trash destination and its document can have independent versions.
// Leave the coverage result to the caller until both have been checked.
func (f *documentDeleteFence) checkSQLiteRow(ctx context.Context, a *smallRecordAttempt, c *sqliteDocumentCheck) error {
	from, args, dest := c.query(a, f.key)
	var root sql.NullInt64
	columns := sqliteDocumentColumns + `,(SELECT version FROM record_versions WHERE workspace_key=? AND field='@core' AND record_key='root' AND deleted=0)`
	if err := a.tx.QueryRowContext(ctx, columns+from, append([]any{a.workspace}, args...)...).Scan(append(dest, &root)...); err != nil {
		return err
	}
	if !c.present {
		return a.missingArrayRecord(ctx, f.key.Kind)
	}
	if !root.Valid {
		return ErrRecordJournalCoverage
	}
	if root.Int64 != f.root {
		return ErrConcurrentWrite
	}
	return c.checkVersion(f.version)
}

// The complete plan can change the collection layout. Lock the root
// before the document and take its version exclusively from the start.
func (f *documentDeleteFence) lock(ctx context.Context, a *smallRecordAttempt) error {
	if a.tx.dialect == "sqlite" {
		var c sqliteDocumentCheck
		if err := f.checkSQLiteRow(ctx, a, &c); err != nil {
			return err
		}
		return c.coverage()
	}
	rootLock := a.shareLock
	if f.trash.ID == "" {
		if err := lockRows(ctx, a.tx, "SELECT workspace_id FROM workspace_states WHERE workspace_key=?"+a.lock, a.workspace); err != nil {
			return err
		}
		rootLock = a.lock
	}
	if err := a.lockArrayRecord(ctx, f.key.Kind, f.key.ID); err != nil {
		return err
	}
	root, err := a.lockRootVersion(ctx, rootLock)
	if err != nil {
		return err
	}
	if root != f.root {
		return ErrConcurrentWrite
	}
	if err := a.lockDocumentVersion(f.key, f.version); err != nil {
		return err
	}
	if err := checkRecordJournalCoverage(ctx, a.tx, a.workspace); err != nil {
		return err
	}
	if f.trash.ID != "" {
		return f.reserveTrash(ctx, a)
	}
	return nil
}

// The first read and the callback do not reserve a transaction sequence.
// A stamp jump can be accepted only if every intervening metadata commit
// has been accounted for. Pin that decision to readMetadataCommitStamps:
// a new insert between this check and the final read must cause a retry.
func (f *documentDeleteFence) check(ctx context.Context, a *smallRecordAttempt, eventID string, prepared *metadataLogicalPublication) error {
	// Read mode first even when the workspace has gone. A missing mode
	// row and an inactive generation have different results.
	coverage, args := recordJournalCoverageSQL(a.tx, a.workspace)
	args = append([]any{a.workspace, cacheKindMetadata}, args...)
	var current copyStamp
	var workspaceID sql.NullString
	var generation string
	var gaps int
	err := a.tx.QueryRowContext(ctx, `SELECT `+metadataStampColumns+`, (`+coverage+`),
		CASE WHEN m.enabled=1 AND m.capturing=1 THEN m.generation ELSE '' END
		FROM record_journal_mode m LEFT JOIN workspace_states w ON w.workspace_key=`+recordJournalIdentity(a.tx, "?")+` WHERE m.id=1`,
		append(args, a.workspace)...).Scan(&workspaceID, &current.revision, &gaps, &generation)
	if err != nil {
		return err
	}
	if generation != f.generation {
		return ErrRecordJournalCoverage
	}
	if !workspaceID.Valid {
		return sql.ErrNoRows
	}
	if gaps != 0 {
		return ErrRecordJournalCoverage
	}
	current.workspaceID = workspaceID.String
	if current.workspaceID != f.stamp.workspaceID {
		return ErrResourceAccessChanged
	}
	capture := prepared.capture
	peers := current.revision - f.stamp.revision - capture.ownAdvance
	if peers < 0 || peers > deleteJournalLimit {
		return ErrConcurrentWrite
	}
	if peers != 0 {
		if err := f.checkJournal(ctx, a, eventID, peers); err != nil {
			return err
		}
		// The candidate contains our deletion but lacks these peer commits.
		prepared.exact = false
	}
	if !prepared.exact {
		prepared.reload = false
		prepared.candidate.behind.Store(true)
	}
	// Chat delivery can change independently of the metadata journal.
	// The preparatory reader and the committing attempt are distinct.
	if a.store.webhookConfigured() {
		a.metadataRecipients = f.metadataRecipients
		if a.tx.dialect == "sqlite" {
			err = a.checkRecipientsAt(ctx, f.webhook, current)
		} else {
			err = a.checkRecipients(ctx, f.webhook)
		}
		if err != nil {
			return err
		}
	}
	// Keep the ordinary final equality check, now at the verified boundary.
	verified := current
	verified.revision -= capture.ownAdvance
	capture.base = &verified
	return nil
}

const deleteJournalLimit = 16

// Each numbered entry must be present exactly once. PostgreSQL and MySQL
// assign their journal sequence after commit. Include unnumbered rows in
// the same statement and reject rows without a sequencing marker. The
// preparation rejects cross-revision reuse with an unsettled start. A pending row may be numbered during this statement:
// all three engines expose a single statement snapshot for this SELECT.
type documentDeleteJournal struct {
	start, head int64
	numbered    uint32
	peers       int64
	own         bool
}

func (w *documentDeleteJournal) add(head, pruned int64, seq sql.NullInt64, missing, own bool) bool {
	if pruned > w.start || head < w.start || head-w.start > deleteJournalLimit+1 || missing {
		return false
	}
	w.head = head
	if seq.Valid {
		if seq.Int64 <= w.start || seq.Int64 > head {
			return false
		}
		bit := uint32(1) << (seq.Int64 - w.start - 1)
		if w.numbered&bit != 0 {
			return false
		}
		w.numbered |= bit
	}
	if own {
		if w.own {
			return false
		}
		w.own = true
	} else {
		w.peers++
	}
	return true
}

func (w *documentDeleteJournal) complete(peers int64) bool {
	return w.own && w.peers == peers && w.numbered == (uint32(1)<<(w.head-w.start))-1
}

// A credential name does not affect links, policy or subscribers. A
// credential has no nested aggregate IDs. A matching top-level ID would
// change the post-delete aggregate lookup and is therefore not independent.
func (f *documentDeleteFence) independentCredentialChange(raw []byte, id, epoch string, change *CommittedChange) bool {
	if !f.epoch.Valid || f.epoch.Int64 < 0 || f.generation == "" || epoch != f.generation+":"+strconv.FormatInt(f.epoch.Int64, 10) {
		return false
	}
	if len(raw) == 0 || len(raw) > deleteJournalBytes || json.Unmarshal(raw, change) != nil || id == "" || change.TxID != id || change.AuthzEpoch != epoch || len(change.Invalidations) > 0 || len(change.Records) == 0 {
		return false
	}
	for _, record := range change.Records {
		version, err := strconv.ParseInt(record.Version, 10, 64)
		if err != nil || version <= 0 || record.Deleted || record.Key.Kind != "apiKeys" || !validMetadataKey(record.Key) || record.Key.ID == f.key.ID {
			return false
		}
	}
	return true
}

func (f *documentDeleteFence) checkJournal(ctx context.Context, a *smallRecordAttempt, eventID string, peers int64) error {
	if f.unsettled || eventID == "" {
		return ErrConcurrentWrite
	}
	const capBytes = deleteJournalBytes
	if err := a.owner.reserve(ctx, capBytes*16); err != nil {
		return err
	}
	// Split the two (workspace_id,seq) ranges. With the OR predicate a
	// workspace prefix scan could walk every old entry before the LIMIT.
	// Bound each arm including its payload projection; keep a single
	// statement snapshot across numbering, head and pending markers.
	part := `SELECT workspace_id,seq,id,authz_epoch,CASE WHEN ` + metadataByteLength(a.tx.dialect, "payload") + `<=? THEN payload END AS body
 FROM record_journal WHERE workspace_id=? AND seq `
	const limit = deleteJournalLimit + 2 // peers, our write and one overflow sentinel
	// The sequencing queue has an index on (workspace_id,order_id),
	// not on event_id. Look only at the first event/marker pairs. A marker
	// deeper in an existing backlog cannot prove this bounded window.
	rows, err := a.tx.QueryContext(ctx, `SELECT h.head,h.pruned,j.seq,j.id,j.authz_epoch,
 CASE WHEN j.seq IS NULL AND NOT EXISTS (
   SELECT 1 FROM (SELECT event_id FROM domain_event_sequencing
    WHERE workspace_id=? ORDER BY order_id LIMIT ?) q
   WHERE q.event_id=`+recordJournalIdentitySQL(a.tx.dialect, "j.id")+`
 ) THEN 1 ELSE 0 END,
 CASE WHEN j.id=? OR EXISTS (SELECT 1 FROM record_journal_events e WHERE e.event_id=? AND e.journal_id=j.id AND e.workspace_id=j.workspace_id) THEN 1 ELSE 0 END,
 j.body FROM (
 SELECT * FROM (`+part+`>? ORDER BY seq LIMIT ?) numbered
 UNION ALL
 SELECT * FROM (`+part+`IS NULL LIMIT ?) pending
 ) j JOIN workspace_record_journal_heads h ON h.workspace_id=j.workspace_id LIMIT ?`,
		f.stamp.workspaceID, 2*limit, "rje:"+eventID, eventID,
		capBytes, f.stamp.workspaceID, f.head, limit,
		capBytes, f.stamp.workspaceID, limit, limit)
	if err != nil {
		return err
	}
	defer rows.Close()
	window := documentDeleteJournal{start: f.head}
	for rows.Next() {
		var id, epoch string
		var raw []byte
		var seq sql.NullInt64
		var head, pruned int64
		var missing, own int
		if err := rows.Scan(&head, &pruned, &seq, &id, &epoch, &missing, &own, &raw); err != nil {
			return err
		}
		if !window.add(head, pruned, seq, missing != 0, own != 0) || window.peers > peers {
			return ErrConcurrentWrite
		}
		if own != 0 {
			continue
		}
		var change CommittedChange
		if !f.independentCredentialChange(raw, id, epoch, &change) {
			return ErrConcurrentWrite
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if !window.complete(peers) {
		return ErrConcurrentWrite
	}
	return nil
}

// Sample the journal boundary, epoch, trash layout and the selected row
// together. The committing transaction still verifies the captured version.
func (f *documentDeleteFence) readSQLiteTrashState(ctx context.Context, a *smallRecordAttempt) (bool, error) {
	s := a.store
	f.standalone = true
	var shape sql.NullString
	var pending, split int
	var version sql.NullInt64
	err := a.tx.QueryRowContext(ctx, `SELECT (SELECT epoch FROM workspace_authz_epochs WHERE workspace_id=w.workspace_id),
 COALESCE((SELECT head FROM workspace_record_journal_heads WHERE workspace_id=w.workspace_id),0),
 EXISTS(SELECT 1 FROM record_journal WHERE workspace_id=w.workspace_id AND seq IS NULL),
 `+s.jsonText("w.data", metadataCollectionsKey+".trash")+`,CASE WHEN COALESCE(`+s.jsonText("w.data", "trash")+`,'null') IN ('null','[]') THEN 1 ELSE 0 END,
 (SELECT version FROM record_versions WHERE workspace_key=w.workspace_key AND field=? AND record_key=? AND deleted=0)
 FROM workspace_states w WHERE w.workspace_key=?`, f.key.Kind, f.key.ID, a.workspace).Scan(&f.epoch, &f.head, &pending, &shape, &split, &version)
	if err != nil || shape.String != "array" || split != 1 {
		return false, err
	}
	f.unsettled = pending != 0 || f.head < 0
	f.version = version.Int64
	return true, nil
}
