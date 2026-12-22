package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"

	"flow/api/internal/domain"
)

// Offline only, after index and a successful verifyGroup in the SAME snapshot.
// row must be the matching expectedRow whose bytes were proven equal to the
// stored row. The caller owns that proof, including SQL scope, cardinality,
// milestone ordinal and versions. Reconstructing row from a decoded SQL value
// would discard unknown members before this comparison.
//
// Remove only the canonical storage member. Compare the remaining wire bytes
// against the original child, before a typed projection can drop a field,
// change an empty collection or round a number in rich text.
func (l *largeProjectBackfill) verifyExactChild(ctx context.Context, kind string, i int, row contentRecordRow) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if l == nil || l.owner == nil || l.owner.closed || l.owner.store == nil ||
		!validProjectChildID(l.workspace) || !validProjectChildID(l.child.ID) || i < 0 || i >= len(l.parts[kind]) {
		return ErrMetadataRecordQuery
	}
	part := l.parts[kind][i]
	if part.input == nil || part.start < 0 || part.size <= 0 || len(row.raw) == 0 {
		return errProjectSplitMismatch
	}
	if part.size > projectSplitBatchBytes || len(row.raw) > 2*projectSplitBatchBytes {
		return ErrMetadataWorkBudget
	}
	owner := &ResourceRead{store: l.owner.store, allowance: l.owner.allowance}
	defer owner.Close()
	if err := owner.reserve(ctx, 32<<10); err != nil {
		return err
	}
	// The typed check releases its entire decode lease before the two
	// raw fragments are admitted together.
	body, err := l.exactChildBody(ctx, kind, i, row)
	if err != nil {
		if errors.Is(err, errProjectMilestoneRow) || errors.Is(err, errProjectChildRows) {
			return errors.Join(errProjectSplitMismatch, err)
		}
		return err
	}
	if len(body)+1 > projectSplitBatchBytes {
		return ErrMetadataWorkBudget
	}
	if err := owner.reserve(ctx, uint64(len(body)+1)); err != nil {
		return err
	}
	unwrapped := make([]byte, len(body)+1)
	if kind == projectMilestoneField {
		unwrapped[0] = '{'
		copy(unwrapped[1:], body)
	} else {
		copy(unwrapped, body)
		unwrapped[len(body)] = '}'
	}
	original, err := largeRowPartBytes(ctx, owner, part, 1)
	if err != nil {
		return err
	}
	return projectSplitExactJSON(ctx, owner, original, unwrapped)
}

// Reuse the serving decoders for canonical encoding and identity checks.
// Return a borrowed span with one missing brace, never the decoded value.
func (l *largeProjectBackfill) exactChildBody(ctx context.Context, kind string, i int, row contentRecordRow) ([]byte, error) {
	owner := &ResourceRead{store: l.owner.store, allowance: l.owner.allowance}
	defer owner.Close()
	if err := owner.reserve(ctx, 6*uint64(len(row.raw))+16384); err != nil {
		return nil, err
	}
	p := &l.child
	var one domain.Project
	var previous string
	switch kind {
	case projectMilestoneField:
		if i >= len(p.Milestones) || row.id != projectMilestoneKey(p.ID, p.Milestones[i].ID).ID {
			return nil, errProjectSplitMismatch
		}
		reader := projectSplitMilestoneReader{owner: owner, project: p.ID}
		var m domain.ProjectMilestone
		if err := reader.decode(ctx, row.id, row.raw, &m); err != nil {
			return nil, err
		}
		parent, err := json.Marshal(p.ID)
		if err != nil {
			return nil, err
		}
		body, ok := bytes.CutPrefix(row.raw, []byte(`{"milestoneProjectId":`+string(parent)+","))
		if !ok || m.ID != p.Milestones[i].ID {
			return nil, errProjectSplitMismatch
		}
		return body, nil
	case projectCommentKind:
		if i >= len(p.Comments) || row.id != p.Comments[i].ID {
			return nil, errProjectSplitMismatch
		}
		if i > 0 {
			previous = p.Comments[i-1].ID
		}
		one.Comments = make([]domain.Comment, 1)
	case projectRevisionKind:
		if i >= len(p.DescriptionRevisions) || row.id != p.DescriptionRevisions[i].ID {
			return nil, errProjectSplitMismatch
		}
		if i+1 < len(p.DescriptionRevisions) {
			previous = p.DescriptionRevisions[i+1].ID
		}
		one.DescriptionRevisions = make([]domain.ProjectDescriptionRevision, 1)
	default:
		return nil, errProjectSplitMismatch
	}
	if row.workspace != l.workspace || row.resource != p.ID || row.kind != kind || !validProjectChildID(row.id) {
		return nil, errProjectSplitMismatch
	}
	reader := projectSplitContentReader{owner: owner, project: p.ID}
	got, err := reader.decode(ctx, kind, row, &one, 0)
	if err != nil {
		return nil, err
	}
	link, err := json.Marshal(previous)
	if err != nil {
		return nil, err
	}
	body, ok := bytes.CutSuffix(row.raw, []byte(`,"projectPreviousId":`+string(link)+"}"))
	if !ok || got != previous {
		return nil, errProjectSplitMismatch
	}
	return body, nil
}
