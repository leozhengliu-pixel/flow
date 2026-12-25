package store

import (
	"context"
	"database/sql"
	"errors"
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
	tx, err := s.db.BeginTx(ctx, s.writeSnapshotOptions())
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
	if entry.epoch, err = a.authorizationEpoch(ctx, ""); err != nil {
		return nil, err
	}
	if err = entry.readJournalStart(ctx, tx); err != nil {
		return nil, err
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
	err = tx.QueryRowContext(ctx, `SELECT `+s.jsonText("r.data", "id")+","+s.jsonText("r.data", "resourceId")+`,v.version
 FROM workspace_metadata_records r JOIN record_versions v ON v.workspace_key=r.workspace_key AND v.field=r.field AND v.record_key=r.record_key AND v.deleted=0
 WHERE r.workspace_key=? AND r.field='trash' AND r.record_key=?`, workspace, p.ref).Scan(&physical, &resource, &entry.version)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrRecordJournalCoverage
	}
	if err != nil {
		return nil, err
	}
	if physical != p.ref || resource != doc.ID || entry.version <= 0 {
		return nil, ErrRecordJournalCoverage
	}
	var deleted int
	err = tx.QueryRowContext(ctx, "SELECT version,deleted FROM record_versions WHERE workspace_key=? AND field='documents' AND record_key=?", workspace, doc.ID).Scan(&f.missingVersion, &deleted)
	if err == nil && deleted == 0 {
		// The callback must not overwrite another lifetime of this key.
		return nil, ErrConcurrentWrite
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
