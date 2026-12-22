package store

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"io"
	"math"
	"strings"

	"flow/api/internal/domain"
)

// Retain only the byte span, decoded marker and its display IDs.
// The project version and journal generation fence the span on publication.
type compactProgressTarget struct {
	phase   int
	compact bool
	marker  projectSplitCompactMarker
	display projectSplitDisplayRefs
	span    metadataCollectionRange
}

func (target *compactProgressTarget) read(ctx context.Context, tx *sqlTx, owner *ResourceRead, workspace, id string, input io.ReaderAt, size int64, project *domain.Project, phase int) error {
	if phase < projectSplitCompact {
		if target.span.size != 0 {
			return errProjectSplitMismatch
		}
		return nil
	}
	if tx.dialect == "sqlite" {
		if err := rejectCompactProjectAliases(ctx, tx, workspace, id); err != nil {
			return err
		}
	}
	index, err := projectSplitCompactHeader(ctx, legacySessionJSONPart{input, 0, size}, id, phase)
	if err != nil {
		return err
	}
	target.phase = phase
	if !index.compact {
		if target.span.size != 0 {
			return errProjectSplitMismatch
		}
		return owner.store.verifyProjectSplitProgress(ctx, tx, workspace, project)
	}
	if target.span.size <= 0 {
		return errProjectSplitMismatch
	}
	target.compact, target.marker = true, index.marker
	prior, err := owner.store.readProjectSplitProgress(ctx, tx, owner, workspace, id)
	if err != nil {
		return err
	}
	if err := owner.store.verifyProjectSplitProgress(ctx, tx, workspace, prior); err != nil {
		return err
	}
	if progressPresence(prior)&^target.marker.mask != 0 {
		return errProjectSplitMismatch
	}
	copyProjectProgressHistories(project, *prior)
	return nil
}

func progressPresence(p *domain.Project) uint8 {
	var result uint8
	for i, on := range [...]bool{p.IssueCountHistory != nil, p.ScopeHistory != nil, p.CompletedScopeHistory != nil, p.InProgressScopeHistory != nil, p.ProgressHistory != nil, p.ProgressHistoryCompact} {
		if on {
			result |= 1 << i
		}
	}
	return result
}

// The parent is locked. A phase change requires another preparation even
// for a no-op page. A legacy row at or before the checkpoint is corrupt.
func (target *compactProgressTarget) validate(ctx context.Context, tx *sqlTx, workspaceID, id string, prior *domain.Project) error {
	if tx.projectSplit == nil || tx.projectSplit.id != workspaceID || tx.projectSplit.phase != target.phase {
		return ErrConcurrentWrite
	}
	if !target.compact {
		state, err := tx.lockProjectSplitState(ctx, workspaceID)
		if err != nil {
			return err
		}
		if state.phase != projectSplitCompact || id <= state.checkpoint {
			return ErrConcurrentWrite
		}
	}
	if prior == nil || prior.ID != id {
		return errProjectSplitProgress
	}
	if err := tx.database.store.matchProjectSplitProgress(ctx, tx, tx.projectSplit.key, prior, true); err != nil {
		if errors.Is(err, sql.ErrNoRows) || errors.Is(err, errProjectSplitProgress) {
			return errors.Join(ErrConcurrentWrite, err)
		}
		return err
	}
	return nil
}

// Reuse the bounded SQL splice. History fields live only in the content
// record. Altering the fixed-width serial makes the parent trigger fire.
func (target *compactProgressTarget) patch(ctx context.Context, a *smallRecordAttempt, id string, ranges splitProgressRanges, mask uint8) error {
	if target.span.size == 0 || ranges.invalid || ranges.count != 0 || target.marker.serial == math.MaxUint64 {
		return errProjectSplitMismatch
	}
	m := target.marker
	m.mask = mask
	m.serial++
	wire, err := m.wire()
	if err != nil {
		return err
	}
	if int64(len(wire)) != target.span.size {
		return errProjectSplitMismatch
	}
	ranges.parts[0], ranges.order[0], ranges.count = target.span, 0, 1
	return ranges.patch(ctx, a, id, []string{projectSplitCompactKey}, []any{wire[1 : len(wire)-1]})
}

// Use a correlated existence check only for storage markers. A prepared
// pool may also contain legacy projects in another workspace. The result
// selects maintenance candidates only. The writer validates the singleton,
// actual phase, canonical project ID and mask again under the parent lock.
func (s *SQLiteStore) compactProgressFilter(unpack bool, pending bool) string {
	flag := s.jsonText("h.data", "_flowProgressCompact")
	active := "1"
	if s.dialect != "sqlite" {
		active = "'true'"
	}
	sample := strings.ReplaceAll(firstProjectProgressSampleSQL(s.dialect), "data", "h.data")
	condition := flag + "=" + active
	if !unpack {
		condition = flag + "<>" + active + " AND " + sample + " IS NOT NULL"
	}
	if pending {
		condition = sample + " IS NULL"
	}
	return "EXISTS(SELECT 1 FROM workspace_content_records h WHERE h.workspace_key=workspace_metadata_records.workspace_key AND h.kind='project_progress' AND " + s.metadataRecordKeyEquals("h.resource_id", "workspace_metadata_records.record_key") + " AND " + condition + ")"
}

func (s *SQLiteStore) rewriteCompactProgress(ctx context.Context, tx *sqlTx, owner *ResourceRead, record projectProgressRecord, raw []byte, unpack bool) (bool, error) {
	var ranges splitProgressRanges
	var prior domain.Project
	input := bytes.NewReader(raw)
	size := int64(len(raw))
	if err := scanProgressFields(ctx, owner, input, size, &prior, &ranges); err != nil {
		return false, err
	}
	target := ranges.target
	if err := target.read(ctx, tx, owner, record.workspace, record.id, input, size, &prior, tx.projectSplit.phase); err != nil {
		return false, err
	}
	if err := target.validate(ctx, tx, tx.projectSplit.id, record.id, &prior); err != nil {
		return false, err
	}
	if target.span.size == 0 {
		return false, errProjectSplitMismatch
	}
	after := prior
	if changed, err := rewriteStoredProgress(ctx, owner, &after, unpack); err != nil || !changed {
		return false, err
	}
	attempt := newSmallRecordAttempt(s, tx, owner, record.workspace, copyStamp{workspaceID: tx.projectSplit.id}, nil)
	if err := target.patch(ctx, attempt, record.id, ranges, progressPresence(&after)); err != nil {
		return false, err
	}
	if err := s.writeProjectSplitProgress(ctx, tx, record.workspace, &prior, &after); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	if s.db.projectProgressCompaction {
		s.dropMetadataCache(ctx, record.workspace)
	}
	return true, nil
}

// The stream merger operates on logical projects. Its preimage must
// include all child collections, unlike the outbox's history-only view.
// Read the original spans while the pinned parent still owns its lock.
func (p *legacyMetadataWritePlan) expandProgressInput(ctx context.Context, owner *ResourceRead, id string, input io.ReaderAt, size int64, spool *RecordSpool) (compactProgressTarget, error) {
	var target compactProgressTarget
	phase := p.tx.projectSplit.phase
	if p.tx.projectSplit.id != p.workspaceID {
		return target, ErrConcurrentWrite
	}
	head, err := projectSplitCompactHeader(ctx, legacySessionJSONPart{input, 0, size}, id, phase)
	if err != nil {
		return target, err
	}
	target.phase = phase
	if !head.compact {
		return target, nil
	}
	lock := ""
	if p.tx.dialect != "sqlite" {
		lock = " FOR UPDATE NOWAIT"
	}
	_, actual, err := p.store.projectSplitParentHead(ctx, p.tx, p.workspace, id, lock, lock)
	if err != nil {
		return target, err
	}
	_, snapshot, err := p.store.projectSplitParentHead(ctx, p.tx, p.workspace, id, "", "")
	if err != nil {
		return target, err
	}
	if actual != snapshot {
		return target, ErrConcurrentWrite
	}
	if head.display != nil {
		if err := head.display.pinPreimage(ctx, p.tx, p.workspace); err != nil {
			return target, err
		}
		target.display = *head.display
	}
	target.compact, target.marker = true, head.marker
	return target, owner.writeExpandedProject(ctx, p.tx, p.workspace, id, phase, spool)
}

// The stream's existing allowed-field check excludes edits to comments,
// revisions and milestones. Preserve their original counts and null flags
// while replacing the progress mask with the outgoing JSON field set.
func (p *legacyMetadataWritePlan) progressStorageHeader(ctx context.Context, owner *ResourceRead, id string, next []byte) ([]byte, error) {
	pre, ok := p.progressPreimages[id]
	if !ok || pre.tx != p.tx || pre.workspace != p.workspace || pre.history.source != p.frames.storage || pre.storage.phase != p.tx.projectSplit.phase {
		return nil, ErrConcurrentWrite
	}
	if !pre.storage.compact {
		return next, nil
	}
	m := pre.storage.marker
	if m.serial == math.MaxUint64 {
		return nil, errProjectSplitMismatch
	}
	m.serial++
	header, err := projectSplitCompactHeader(ctx, legacySessionJSONPart{bytes.NewReader(next), 0, int64(len(next))}, id, projectSplitCompact)
	if err != nil {
		return nil, err
	}
	if header.compact {
		return nil, errProjectSplitMismatch
	}
	m.mask = 0
	for i, name := range projectProgressJSONFields {
		if _, ok := header.fields[name]; ok {
			m.mask |= 1 << i
		}
	}
	if _, ok := header.fields["_flowProgressCompact"]; ok {
		m.mask |= 1 << len(projectProgressJSONFields)
	}
	m.v2, m.flags = false, 0
	// Full progress rewrites operate on the logical parent. Re-derive
	// role presence from that image and fence the new directory proof.
	if err := header.prepareDisplay(ctx, p.tx, p.workspace, m, nil); err != nil {
		return nil, err
	}
	if pre.storage.marker.v2 && (header.display == nil || *header.display != pre.storage.display) {
		return nil, ErrConcurrentWrite
	}
	out := legacyProjectAdmittedBuffer{ctx: ctx, owner: owner}
	writer := projectSplitCompactWriter{ctx: ctx, out: &out}
	if err := writer.compact(header, m); err != nil {
		return nil, err
	}
	return out.data.Bytes(), nil
}
