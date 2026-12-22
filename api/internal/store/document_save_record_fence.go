package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"strconv"

	"flow/api/internal/domain"
)

// See document_save_record_fence.md. A journal cursor alone is not a
// snapshot. In particular a previously committed, unsequenced edit must
// never be counted as an edit made after the document's base.
type documentSaveFence struct {
	head, root, document int64
}

func (e *residentDocumentEdit) standaloneSave() bool {
	if !e.optimistic || !e.store.metadataResidency.requireCoverage || e.base == nil || e.base.projectIndex == nil || !e.base.projectIndex.recordIDs ||
		e.profile.request.Ref != e.base.selectedID || len(e.base.documents) != 1 || len(e.base.projects) != 0 || len(e.profile.request.ProjectIDs) != 0 {
		return false
	}
	doc := e.base.documents[0].value
	return doc.ID != "" && len(doc.ProjectIDs) == 0 && doc.IssueID == ""
}

func (e *residentDocumentEdit) beginSaveFence(ctx context.Context, reader *sqlTx) error {
	if !e.standaloneSave() {
		return nil
	}
	state := e.stored.fenceState.Load()
	if state == nil || state.stamp != e.stored.Stamp() || state.workspace != e.workspace || state.generation == "" || !state.fenceableCollection("projects") {
		return nil
	}
	version, ok, err := e.stored.versionOf("documents", e.base.selectedID)
	if err != nil || !ok {
		return nil
	}
	f := &documentSaveFence{document: version}
	var stamp copyStamp
	var pending int
	err = reader.QueryRowContext(ctx, `SELECT w.workspace_id,
 (SELECT COALESCE(SUM(revision),0) FROM workspace_cache_revisions WHERE workspace_key=? AND kind=?),
 COALESCE(h.head,0),v.version,
 CASE WHEN EXISTS(SELECT 1 FROM record_journal j WHERE j.workspace_id=w.workspace_id AND j.seq IS NULL) THEN 1 ELSE 0 END
 FROM workspace_states w JOIN record_versions v ON v.workspace_key=w.workspace_key AND v.field='@core' AND v.record_key='root' AND v.deleted=0
 LEFT JOIN workspace_record_journal_heads h ON h.workspace_id=w.workspace_id
 JOIN record_journal_mode m ON m.id=1 AND m.enabled=1 AND m.capturing=1 AND m.generation=?
 WHERE w.workspace_key=?`, e.workspace, cacheKindMetadata, state.generation, e.workspace).Scan(&stamp.workspaceID, &stamp.revision, &f.head, &f.root, &pending)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err == nil && stamp == state.stamp && pending == 0 && f.root > 0 {
		e.saveFence = f
	}
	return err
}

const documentProjectJournalLimit = 8

// The only extra work under the document lock is bounded by the journal
// window and one project. No directory scan and no second callback.
func (e *residentDocumentEdit) joinProjectSave(ctx context.Context, tx *sqlTx, base copyStamp) error {
	const moved = residentFallback("stored stamp moved")
	old := e.stored.Stamp()
	n := base.revision - old.revision
	f := e.saveFence
	if f == nil || n <= 0 || n > documentProjectJournalLimit || base.workspaceID != old.workspaceID || e.stored.behind.Load() ||
		e.packDocument || e.rebased || e.candidate == nil || len(e.changes) != 1 || e.changes[0].field != "documents" || e.changes[0].id != e.base.selectedID ||
		len(e.data.Documents) != 1 || len(e.data.Documents[0].ProjectIDs) != 0 || e.data.Documents[0].IssueID != "" {
		return moved
	}
	work := &ResourceRead{store: e.store}
	defer work.Close()
	if err := work.reserve(ctx, uint64(n+1)*32<<10); err != nil {
		return moved
	}
	// Commit order can differ from sequence order. All rows must be newer
	// than the snapshot, but compare their maximum version to current SQL.
	id, version, err := e.projectJournalDelta(ctx, tx, n)
	if err != nil {
		return err
	}
	positions := e.base.projectIndex.projects[id]
	if len(positions) != 1 {
		return moved
	}
	state := e.stored.fenceState.Load()
	prior, ok := state.records["projects"][id]
	if !ok || prior.version <= 0 || version-prior.version != n {
		return moved
	}
	a := newSmallRecordAttempt(e.store, tx, work, e.workspace, old, e.stored)
	p, err := a.beginProjectResourceFence(ctx, id)
	if err != nil {
		return err
	}
	if p == nil || p.revision != base.revision || p.generation != state.generation || p.root != f.root ||
		p.version != version || int64(p.order) != prior.order || p.blob != prior.physical {
		return moved
	}
	// The journal proves all other metadata inputs, including the absence
	// of a previously unknown alias, are unchanged. Check the target directly
	// as well, under the canonical document lock.
	docKey := RecordKey{"documents", e.base.selectedID}
	versions, err := tx.lockRecordVersions(e.workspace, []RecordKey{docKey}, true)
	if err != nil {
		return err
	}
	if versions[docKey] != (lockedRecordVersion{version: f.document}) {
		return moved
	}
	return e.patchSaveProject(ctx, a, p, positions[0])
}

func (e *residentDocumentEdit) projectJournalDelta(ctx context.Context, tx *sqlTx, n int64) (string, int64, error) {
	const moved = residentFallback("stored stamp moved")
	rows, err := tx.QueryContext(ctx, `SELECT id,CASE WHEN `+metadataByteLength(tx.dialect, "payload")+`<=4096 THEN payload END
 FROM record_journal WHERE workspace_id=? AND (seq>? OR seq IS NULL) LIMIT 9`, e.stored.Stamp().workspaceID, e.saveFence.head)
	if err != nil {
		return "", 0, err
	}
	defer rows.Close()
	var id string
	var latest, count int64
	for rows.Next() {
		var txID string
		var raw []byte
		if err := rows.Scan(&txID, &raw); err != nil {
			return "", 0, err
		}
		var c CommittedChange
		if json.Unmarshal(raw, &c) != nil || c.TxID != txID || c.AuthzEpoch != e.authzEpoch || len(c.Invalidations) != 0 || len(c.Records) != 1 {
			return "", 0, moved
		}
		d := c.Records[0]
		v, err := strconv.ParseInt(d.Version, 10, 64)
		if err != nil || v <= 0 || d.Deleted || d.Key.Kind != "projects" || !validMetadataKey(d.Key) || id != "" && id != d.Key.ID {
			return "", 0, moved
		}
		id = d.Key.ID
		latest = max(latest, v)
		count++
	}
	if err := rows.Err(); err != nil {
		return "", 0, err
	}
	if count != n {
		return "", 0, moved
	}
	return id, latest, nil
}

// Use the logical normalizer's display inputs, including derived issue
// counts. The installed project is never reconstructed from a partial SQL
// header. A changed resource or any other dependency requires fresh inputs.
func (e *residentDocumentEdit) patchSaveProject(ctx context.Context, a *smallRecordAttempt, p *projectResourceFence, ordinal int) error {
	const moved = residentFallback("stored stamp moved")
	var raw []byte
	err := a.tx.QueryRowContext(ctx, `SELECT CASE WHEN `+metadataByteLength(a.tx.dialect, "data")+`<=? THEN data END FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND record_key=?`, MetadataRecordPageMaxBytes, a.workspace, p.physicalKey()).Scan(&raw)
	if err != nil {
		return err
	}
	if raw == nil {
		return moved
	}
	// This transaction holds the document lock, not a project snapshot.
	// A compact header cannot prove equality of the logical project. Do
	// not fetch children here or materialize a large installed project.
	if _, err := legacySummaryImage(ctx, a.owner, raw); err != nil {
		if errors.Is(err, errProjectChildRows) || errors.Is(err, ErrMetadataWorkBudget) {
			return moved
		}
		return err
	}
	value, err := cycleScheduleNativeValue(ctx, a.owner, e.base.projectIndex.rows[ordinal].node)
	if err != nil {
		return err
	}
	before := value.Interface().(domain.Project)
	cost, err := metadataAggregatePayloadJSONWork(ctx, raw)
	if err != nil {
		return err
	}
	if err := a.owner.reserve(ctx, cost*3+uint64(len(raw))*8+1024); err != nil {
		return moved
	}
	var project domain.Project
	if err := unmarshalMetadataRecord(raw, &project); err != nil {
		return err
	}
	if project.ID != before.ID || project.ProgressHistoryCompact || project.DescriptionOmitted || project.Status != before.Status {
		return moved
	}
	// A missing status directory entry preserves the entire embedded
	// status on recovery. Require an exact match above, even if its ID
	// is unchanged. Only the derived issue count is independent of the row.
	project.IssueCount = before.IssueCount
	for i := range project.Resources {
		if project.Resources[i].ID == e.base.selectedID {
			return moved
		}
		if project.Resources[i].PinnedTeamIDs == nil {
			project.Resources[i].PinnedTeamIDs = []string{}
		}
	}
	mini := domain.Bootstrap{Projects: []domain.Project{project}, Users: e.base.data.Users}
	refreshDisplayReferences(&mini)
	project = mini.Projects[0]
	before.Summary, before.UpdatedAt = project.Summary, project.UpdatedAt
	if !reflect.DeepEqual(project, before) {
		return moved
	}
	a.source = e.candidate
	next, err := a.replaceFields(ctx, "projects", ordinal, map[string]reflect.Value{"Summary": reflect.ValueOf(project.Summary), "UpdatedAt": reflect.ValueOf(project.UpdatedAt)})
	if err != nil {
		return err
	}
	if err := keepScopedProjectIndex(ctx, e.candidate, next, []domain.Project{project}, []metadataRecordChange{{field: "projects", key: project.ID}}); err != nil {
		next.Release()
		return err
	}
	e.release()
	e.candidate = next
	return nil
}

// Only for standalone editor reads before writing or after rollback.
// A timeout here cannot be an ambiguous commit. Keep the short pool
// choice local to this statement and preserve any bound read snapshot.
func (e *residentDocumentEdit) saveAccessStamp(ctx context.Context) (copyStamp, string, error) {
	s := e.store
	stamp, epoch, err := s.accessStampAndEpoch(s.db.withCriticalReads(ctx), e.workspace)
	return stamp, epoch, PreWriteDatabaseError(err)
}

// The request policy can acquire its own database connection. Recheck it
// without any document or credential lock, then validate the same stamp and
// session again inside the final write transaction.
func (e *residentDocumentEdit) recheckSavePolicy(ctx context.Context, base copyStamp) error {
	stamp, epoch, err := e.saveAccessStamp(ctx)
	if err != nil {
		return err
	}
	if stamp != base || epoch != e.authzEpoch {
		return residentFallback("stored stamp moved")
	}
	scratch := &ResourceRead{store: e.store}
	defer scratch.Close()
	role, teams, active, err := e.store.boundedLegacyActorDirectory(ctx, base.workspaceID, e.actor.ID, scratch)
	if err != nil {
		return err
	}
	if !active {
		return ErrAuthForbidden
	}
	if role != e.before.ViewerRole || !reflect.DeepEqual(teams, e.before.ViewerTeamIDs) {
		return residentFallback("authorization changed")
	}
	if e.profile.request.PrepareEditorSave == nil {
		return nil
	}
	return e.profile.request.PrepareEditorSave(ctx, domain.Bootstrap{Workspace: e.base.data.Workspace, WorkspaceSettings: e.base.data.WorkspaceSettings, ViewerRole: role})
}
