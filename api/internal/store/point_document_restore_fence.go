package store

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"unicode/utf8"

	"flow/api/internal/domain"
)

// A restore consumes one trash row and inserts one document. Keep the
// legacy aggregate resolution against the private source: after removal
// a matching nested ID can still win. The delete fence supplies that
// publication check and locks the exact entry consumed by the restore.
type documentRestoreFence struct {
	entry          *documentDeleteFence
	insert         *documentCreateFence
	id             string
	missingVersion int64
}

func (s *SQLiteStore) beginDocumentRestore(ctx context.Context, owner *ResourceRead, workspace string, p *portfolioDocumentImage) (*documentRestoreFence, error) {
	actor, ok := actorFromContext(ctx)
	field, _ := metadataAggregatePrefixField(p.ref)
	key := RecordKey{"trash", p.ref}
	if !ok || actor.ID == "" || actor.App || actor.Via != nil || actor.OAuthClientID != "" || field != "trash" || !validMetadataKey(key) || !utf8.ValidString(p.ref) || validatesDocumentSubscribers(ctx) {
		return nil, nil
	}
	if audit, ok := AuditRequestFrom(ctx); ok && (audit.ActorType != AuditActorUser || audit.ActorID != actor.ID || audit.UserID != actor.ID) {
		return nil, nil
	}
	tx, err := s.db.BeginTx(ctx, s.preparationOptions())
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	stamp, err := readMetadataStampWithCoverage(ctx, tx, workspace)
	if err != nil {
		return nil, err
	}
	if stamp.workspaceID != owner.source.Stamp().workspaceID {
		return nil, ErrResourceAccessChanged
	}
	a := newSmallRecordAttempt(s, tx, owner, workspace, stamp, owner.source)
	insert, err := a.beginDocumentCreateFence(ctx)
	if err != nil || insert == nil {
		return nil, err
	}
	entry := &documentDeleteFence{key: key, stamp: stamp, generation: insert.generation, root: insert.root}
	f := &documentRestoreFence{entry: entry, insert: insert}
	if tx.preparation {
		if split, err := entry.readSQLiteTrashState(ctx, a); err != nil || !split {
			return nil, err
		}
	} else {
		if entry.epoch, err = a.authorizationEpoch(ctx, ""); err != nil {
			return nil, err
		}
		if err = entry.readJournalStart(ctx, tx); err != nil {
			return nil, err
		}
	}
	reuse := insert.reuseInputs
	if !reuse {
		reuse, err = entry.canReuseDeleteInputs(ctx, a)
		if err != nil {
			return nil, err
		}
	}
	if reuse {
		if err := a.source.Retain(); err != nil {
			return nil, err
		}
		entry.source = a.source
	} else {
		parser, release, err := s.tryAdmitAdditionalMetadataWork(ctx, 2<<20)
		if err != nil {
			return nil, err
		}
		defer release()
		source, found, err := s.snapshotSourceFromKnown(parser, tx, snapshotRecoveryKey{workspace: workspace, stamp: stamp}, owner)
		if err != nil || !found {
			return nil, err
		}
		entry.source = source
	}
	keep := false
	defer func() {
		if !keep {
			entry.source.Release()
		}
	}()
	if !tx.preparation {
		// Inline or ambiguous trash must stay with the writer that can convert
		// the whole field. Never treat a missing canonical row there as deletion.
		var shape sql.NullString
		var split int
		if err := tx.QueryRowContext(ctx, "SELECT "+s.jsonText("data", metadataCollectionsKey+".trash")+",CASE WHEN "+s.jsonText("data", "trash")+" IS NULL OR "+s.jsonText("data", "trash")+" IN ('null','[]') THEN 1 ELSE 0 END FROM workspace_states WHERE workspace_key=?", workspace).Scan(&shape, &split); err != nil {
			return nil, err
		}
		if shape.String != "array" || split != 1 {
			return nil, nil
		}
	}
	if err := p.resolveRestore(ctx, owner, entry.source); err != nil {
		return nil, err
	}
	in := p.restore
	doc := in.document
	if len(in.ordinals) != 1 || doc == nil || in.entry.Links != nil || !standaloneRestoredDocument(*doc) {
		return nil, nil
	}
	if doc.ID != in.entry.ResourceID || doc.ID == "" || !utf8.ValidString(doc.ID) || !validMetadataKey(RecordKey{"documents", doc.ID}) {
		return nil, nil
	}
	f.id = doc.ID
	// The row and the payload must identify the same document. A prior
	// lifetime's tombstone is also an input: a competing create/delete cycle
	// during the callback must not go unnoticed.
	var physical, resource string
	if tx.preparation {
		where, keys := recordFencePredicate(workspace, []RecordKey{{"documents", doc.ID}}, true)
		var count int
		var deleted sql.NullInt64
		err = tx.QueryRowContext(ctx, "SELECT "+s.jsonText("r.data", "id")+","+s.jsonText("r.data", "resourceId")+`,v.n,v.tombstone
   FROM workspace_metadata_records r CROSS JOIN
    (SELECT COUNT(*) AS n,MAX(CASE WHEN deleted=1 THEN version END) AS tombstone FROM record_versions WHERE `+where+`) v
   WHERE r.workspace_key=? AND r.field='trash' AND r.record_key=?`, append(keys, workspace, p.ref)...).Scan(&physical, &resource, &count, &deleted)
		if err == nil && count > 1 {
			return nil, ErrRecordJournalCoverage
		}
		if err == nil && count == 1 && !deleted.Valid {
			return nil, ErrConcurrentWrite
		}
		f.missingVersion = deleted.Int64
	} else {
		err = tx.QueryRowContext(ctx, `SELECT `+s.jsonText("r.data", "id")+","+s.jsonText("r.data", "resourceId")+`,v.version
 FROM workspace_metadata_records r JOIN record_versions v ON v.workspace_key=r.workspace_key AND v.field=r.field AND v.record_key=r.record_key AND v.deleted=0
 WHERE r.workspace_key=? AND r.field='trash' AND r.record_key=?`, workspace, p.ref).Scan(&physical, &resource, &entry.version)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrRecordJournalCoverage
	}
	if err != nil {
		return nil, err
	}
	if physical != p.ref || resource != doc.ID || entry.version <= 0 {
		return nil, ErrRecordJournalCoverage
	}
	if !tx.preparation {
		var deleted int
		err = tx.QueryRowContext(ctx, "SELECT version,deleted FROM record_versions WHERE workspace_key=? AND field='documents' AND record_key=?", workspace, doc.ID).Scan(&f.missingVersion, &deleted)
		if err == nil && deleted == 0 {
			// The callback must not overwrite another lifetime of this key.
			return nil, ErrConcurrentWrite
		}
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if s.webhookConfigured() {
		a.source = entry.source
		entry.webhook, err = a.fencedWebhookNeeded(ctx)
		entry.metadataRecipients = a.metadataRecipients
		if err != nil {
			return nil, err
		}
	}
	keep = true
	return f, nil
}

func standaloneRestoredDocument(doc domain.Document) bool {
	return doc.IssueID == "" && doc.IssueTeamID == "" && len(doc.ProjectIDs) == 0 && len(doc.InheritedTeamIDs) == 0
}

func (f *documentRestoreFence) lock(ctx context.Context, a *smallRecordAttempt, doc domain.Document, lockEpoch func() error) error {
	// Chat integration changes do not bump metadata revisions. Read the
	// receiver decision again in the write transaction before persisting.
	if a.store.webhookConfigured() {
		needed, err := a.fencedWebhookNeeded(ctx)
		if err != nil {
			return err
		}
		if needed != f.entry.webhook {
			return ErrConcurrentWrite
		}
	}
	if f.entry.standalone {
		var c sqliteDocumentCheck
		if err := f.entry.checkSQLiteRow(ctx, a, &c); err != nil {
			if errors.Is(err, ErrMetadataFieldInline) {
				return errMutationCopyStale
			}
			return err
		}
		if err := f.lockSQLiteInsert(ctx, a, doc, lockEpoch); err != nil {
			return err
		}
		return c.coverage()
	}
	if err := a.lockArrayRecord(ctx, f.entry.key.Kind, f.entry.key.ID); err != nil {
		if errors.Is(err, ErrMetadataFieldInline) {
			// Reselect the entry from the complete field on the next attempt.
			return errMutationCopyStale
		}
		return err
	}
	f.insert.restore = f.entry
	if err := f.insert.lock(ctx, a, doc, lockEpoch); err != nil {
		return err
	}
	var version int64
	err := a.tx.QueryRowContext(ctx, "SELECT version FROM record_versions WHERE workspace_key=? AND field='documents' AND record_key=? AND deleted=1", a.workspace, f.id).Scan(&version)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if version != f.missingVersion {
		return ErrConcurrentWrite
	}
	return nil
}

func (f *documentRestoreFence) persist(ctx context.Context, a *smallRecordAttempt, requested *metadataLogicalSource) (*metadataLogicalSource, error) {
	if err := deleteMetadataRecordRow(ctx, a.tx, a.workspace, metadataRecordKey{"trash", f.entry.key.ID}); err != nil {
		return nil, err
	}
	return f.insert.persist(ctx, a, requested, f.id)
}

// The trash row and root were checked under the SQLite journal writer.
// Check the destination lifetime, physical absence, team inputs and order
// in that same transaction. A missing version needs no row reservation.
func (f *documentRestoreFence) lockSQLiteInsert(ctx context.Context, a *smallRecordAttempt, doc domain.Document, lockEpoch func() error) error {
	if doc.ID != f.id || !standaloneRestoredDocument(doc) {
		return ErrBoundedMetadataCoverage
	}
	where, keys := recordFencePredicate(a.workspace, []RecordKey{{"documents", f.id}}, true)
	args := append([]any{a.workspace, a.workspace}, keys...)
	var generation sql.NullString
	var team, first, deleted sql.NullInt64
	var occupied, count int
	err := a.tx.QueryRowContext(ctx, `SELECT (SELECT generation FROM record_journal_mode WHERE id=1 AND enabled=1 AND capturing=1),
 (SELECT version FROM metadata_field_versions WHERE workspace_key=? AND field='teams'),
 (SELECT MIN(collection_order) FROM workspace_metadata_records WHERE workspace_key=? AND field='documents'),
 EXISTS(SELECT 1 FROM workspace_metadata_records WHERE `+where+`),
 COUNT(*),MAX(CASE WHEN deleted=1 THEN version END) FROM record_versions WHERE `+where, append(args, keys...)...).Scan(&generation, &team, &first, &occupied, &count, &deleted)
	if err != nil {
		return err
	}
	if count > 1 {
		return ErrRecordJournalCoverage
	}
	if count == 1 && !deleted.Valid {
		return ErrConcurrentWrite
	}
	if !generation.Valid || generation.String != f.entry.generation || occupied != 0 {
		return ErrRecordJournalCoverage
	}
	if err := checkSQLiteFieldVersion(f.insert.teams, "teams", team); err != nil {
		return err
	}
	if err := lockEpoch(); err != nil {
		return err
	}
	if deleted.Int64 != f.missingVersion {
		return ErrConcurrentWrite
	}
	f.insert.restore = f.entry
	f.insert.recreated = deleted.Int64 > 0
	if first.Valid {
		if first.Int64 <= math.MinInt32 {
			return ErrBoundedMetadataCoverage
		}
		f.insert.order = int(first.Int64 - 1)
	}
	return nil
}
