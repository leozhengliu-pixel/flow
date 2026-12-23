package store

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"

	"flow/api/internal/domain"
)

// One preparation belongs to one attempt. Keep the complete ordering but
// leave bodies on disk until the fenced write discovers a missing child.
type largeProjectBackfill struct {
	workspace, workspaceID               string
	state                                projectSplitState
	generation                           string
	version, size, loaded, progressBytes int64
	owner                                *ResourceRead
	spool                                *RecordSpool
	child                                domain.Project
	parts                                map[string][]legacySessionJSONPart
}

// Only an offline caller can route a large first candidate here. No hot
// request limits are changed. Never skip a blocker to handle a later row.
func (s *SQLiteStore) backfillLargeProjectSplit(ctx context.Context, workspace, workspaceID string) (projectSplitBatch, error) {
	large, err := s.prepareLargeProjectBackfill(ctx, workspace, workspaceID)
	if err != nil {
		return projectSplitBatch{}, err
	}
	defer large.close()
	return s.applyProjectSplitBatch(ctx, workspace, workspaceID, 1, large)
}

func (l *largeProjectBackfill) close() {
	_ = l.spool.Close()
	l.owner.Close()
}

const projectBackfillGenerationSQL = "SELECT generation FROM record_journal_mode WHERE id=1 AND enabled=1 AND capturing=1"

func (s *SQLiteStore) prepareLargeProjectBackfill(ctx context.Context, workspace, workspaceID string) (*largeProjectBackfill, error) {
	if !validProjectChildID(workspace) || !validProjectSplitWorkspace(workspaceID) {
		return nil, ErrMetadataRecordQuery
	}
	if !s.RecordJournalReady() {
		return nil, ErrRecordJournalUnavailable
	}
	l := &largeProjectBackfill{workspace: workspace, workspaceID: workspaceID, owner: &ResourceRead{store: s}}
	if err := l.snapshot(ctx); err != nil {
		l.close()
		return nil, err
	}
	if err := l.index(ctx); err != nil {
		l.close()
		return nil, fmt.Errorf("index project backfill (%d bytes): %w", l.size, err)
	}
	return l, nil
}

// The snapshot ends before indexing, so no SQL connection or write fence
// is held while the scanner walks the original JSON and child collections.
func (l *largeProjectBackfill) snapshot(ctx context.Context) error {
	s := l.owner.store
	tx, err := s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
	if err != nil {
		return err
	}
	defer tx.Rollback()
	state, keys, err := projectSplitCandidates(ctx, tx, l.workspace, l.workspaceID, 1, "")
	if err != nil {
		return err
	}
	if len(keys) != 1 {
		return ErrConcurrentWrite
	}
	l.state, l.child.ID = state, keys[0]
	if err := tx.QueryRowContext(ctx, projectBackfillGenerationSQL).Scan(&l.generation); err != nil {
		return err
	}
	if l.generation == "" {
		return ErrRecordJournalCoverage
	}
	l.size, l.version, err = s.projectSplitParentHead(ctx, tx, l.workspace, l.child.ID, "", "")
	if err != nil {
		return err
	}
	if l.size <= projectSplitBatchBytes {
		return ErrConcurrentWrite
	}
	if l.size > metadataLogicalFrameBytes {
		return fmt.Errorf("project backfill parent bytes %d exceed %d: %w", l.size, metadataLogicalFrameBytes, ErrMetadataWorkBudget)
	}
	// Driver, read-ahead, copy and scratch windows are fixed size.
	release, err := l.owner.retain(ctx, 6<<20)
	if err != nil {
		return err
	}
	defer release()
	plan := legacyMetadataWritePlan{store: s, tx: tx, workspace: l.workspace}
	l.spool, err = plan.agentSessionCanonicalSpool(ctx, l.owner, l.child.ID, "projects")
	if err != nil {
		return err
	}
	if l.spool.bytes != l.size {
		return ErrConcurrentWrite
	}
	return nil
}

// The caller already holds the workspace, parent and live version locks.
// A same-length delete/recreate must fail even if the cursor did not move.
func (l *largeProjectBackfill) revalidate(ctx context.Context, tx *sqlTx, size, version int64, share string) error {
	if size != l.size || version != l.version || l.loaded != 0 {
		return ErrConcurrentWrite
	}
	var generation string
	if err := tx.QueryRowContext(ctx, projectBackfillGenerationSQL+share).Scan(&generation); err != nil {
		return err
	}
	if generation != l.generation {
		return ErrConcurrentWrite
	}
	return checkRecordJournalCoverage(ctx, tx, l.workspace)
}

func (l *largeProjectBackfill) index(ctx context.Context) error {
	if err := l.owner.reserve(ctx, 256<<10); err != nil {
		return err
	}
	fields, err := projectSplitBackfillFields(ctx, legacySessionSpoolPart(l.spool))
	if err != nil {
		return err
	}
	id, err := projectBackfillID(fields["id"])
	if err != nil {
		return err
	}
	if id != l.child.ID {
		return errProjectChildRows
	}
	if omitted, ok := fields["descriptionOmitted"]; ok {
		if omitted.size > 5 {
			return errProjectChildRows
		}
		raw, err := largeRowPartBytes(ctx, l.owner, omitted, 2)
		if err != nil {
			return err
		}
		if string(raw) != "false" {
			return errProjectChildRows
		}
	}
	l.progressBytes, err = decodeProjectBackfillProgress(ctx, l.owner, fields, &l.child)
	if err != nil {
		return err
	}
	remaining := uint64(metadataWorkBytes() / 2)
	l.parts = make(map[string][]legacySessionJSONPart, 3)
	for _, collection := range []struct {
		field, kind string
		slot        uintptr
	}{
		{"comments", projectCommentKind, reflect.TypeFor[domain.Comment]().Size()},
		{"descriptionRevisions", projectRevisionKind, reflect.TypeFor[domain.ProjectDescriptionRevision]().Size()},
		{"milestones", projectMilestoneField, reflect.TypeFor[domain.ProjectMilestone]().Size()},
	} {
		array, ok := fields[collection.field]
		if !ok {
			return errProjectChildRows
		}
		parts, err := l.indexParts(ctx, array, uint64(collection.slot), &remaining)
		if err != nil {
			return err
		}
		l.parts[collection.kind] = parts
		switch collection.kind {
		case projectCommentKind:
			l.child.Comments = make([]domain.Comment, len(parts))
		case projectRevisionKind:
			l.child.DescriptionRevisions = make([]domain.ProjectDescriptionRevision, len(parts))
		case projectMilestoneField:
			l.child.Milestones = make([]domain.ProjectMilestone, len(parts))
		}
		for i, part := range parts {
			id, err := l.itemID(ctx, part, collection.kind)
			if err != nil {
				return err
			}
			switch collection.kind {
			case projectCommentKind:
				l.child.Comments[i].ID = id
			case projectRevisionKind:
				l.child.DescriptionRevisions[i].ID = id
			case projectMilestoneField:
				l.child.Milestones[i].ID = id
			}
		}
	}
	return nil
}

// Some deployments have no process-wide work pool. Limit the index even
// there, and reserve in groups before allocating any offsets or typed slots.
func (l *largeProjectBackfill) indexParts(ctx context.Context, array legacySessionJSONPart, slot uint64, remaining *uint64) ([]legacySessionJSONPart, error) {
	scanner := legacySessionJSONScanner(ctx, array)
	if err := scanner.spaces(); err != nil {
		return nil, err
	}
	prefix, err := scanner.peek()
	if err != nil {
		return nil, err
	}
	if prefix == 'n' {
		if err := scanner.literal("null"); err != nil {
			return nil, err
		}
		return nil, scanner.end()
	}
	// ID storage and lookup maps as in fillProjectSplitParent, plus offsets
	// including slice growth. The actual domain element size varies by kind.
	cost := slot + 768 + 128
	var parts []legacySessionJSONPart
	var available uint64
	err = scanner.array(func(value metadataCollectionRange) error {
		if available == 0 {
			available = min(256, *remaining/cost)
			if available == 0 {
				return fmt.Errorf("project backfill child index after %d items: %w", len(parts), ErrMetadataWorkBudget)
			}
			if err := l.owner.reserve(ctx, available*cost); err != nil {
				return err
			}
			*remaining -= available * cost
		}
		parts = append(parts, legacySessionJSONPart{array.input, value.offset, value.size})
		available--
		return nil
	}, 0)
	if err != nil {
		return nil, err
	}
	return parts, scanner.end()
}

// Only retain selected fields. A JSON-escaped name in this projection
// occupies at most 6 bytes per character plus the surrounding quotes.
func projectBackfillFields(ctx context.Context, part legacySessionJSONPart, names ...string) (map[string]legacySessionJSONPart, error) {
	scanner := legacySessionJSONScanner(ctx, part)
	if err := scanner.spaces(); err != nil {
		return nil, err
	}
	fields := make(map[string]legacySessionJSONPart, len(names))
	var buffer [128]byte
	err := scanner.object(func(key, value metadataCollectionRange) error {
		if key.size > int64(len(buffer)) {
			return nil
		}
		raw := buffer[:key.size]
		if _, err := part.input.ReadAt(raw, key.offset); err != nil {
			return err
		}
		var name string
		if err := json.Unmarshal(raw, &name); err != nil {
			return err
		}
		for _, wanted := range names {
			if !strings.EqualFold(name, wanted) {
				continue
			}
			if _, found := fields[wanted]; found {
				return errProjectChildRows
			}
			fields[wanted] = legacySessionJSONPart{part.input, value.offset, value.size}
			break
		}
		return nil
	}, 0)
	if err != nil {
		return nil, err
	}
	return fields, scanner.end()
}

func projectBackfillID(part legacySessionJSONPart) (string, error) {
	if part.input == nil {
		return "", nil
	}
	if part.size > 191*6+2 {
		return "", errProjectChildRows
	}
	raw := make([]byte, part.size)
	if _, err := part.input.ReadAt(raw, part.start); err != nil {
		return "", err
	}
	var id string
	if err := json.Unmarshal(raw, &id); err != nil {
		return "", err
	}
	return id, nil
}

func (l *largeProjectBackfill) itemID(ctx context.Context, part legacySessionJSONPart, kind string) (string, error) {
	fields, err := projectBackfillFields(ctx, part, "id", "projectId")
	if err != nil {
		return "", err
	}
	id, err := projectBackfillID(fields["id"])
	if err != nil {
		return "", err
	}
	if !validProjectChildID(id) {
		return "", errProjectChildRows
	}
	if kind != projectCommentKind {
		parent, err := projectBackfillID(fields["projectId"])
		if err != nil {
			return "", err
		}
		if parent != "" && parent != l.child.ID {
			return "", errProjectChildRows
		}
	}
	return id, nil
}

// A nil receiver means the small parent is already decoded. Account only
// for rows we will actually write. A partial page is never empty.
func (l *largeProjectBackfill) take(ctx context.Context, batch *projectSplitBatch, key RecordKey, index int) (bool, error) {
	if l == nil {
		return batch.take(key), nil
	}
	part := l.parts[key.Kind][index]
	if part.size > projectSplitBatchBytes-l.loaded {
		if batch.written != 0 {
			return false, nil
		}
		return false, fmt.Errorf("project backfill %s row %d bytes %d exceed %d: %w", key.Kind, index, part.size, projectSplitBatchBytes, ErrMetadataWorkBudget)
	}
	if !batch.take(key) {
		return false, nil
	}
	var dst any
	var id *string
	switch key.Kind {
	case projectCommentKind:
		dst, id = &l.child.Comments[index], &l.child.Comments[index].ID
	case projectRevisionKind:
		dst, id = &l.child.DescriptionRevisions[index], &l.child.DescriptionRevisions[index].ID
	case projectMilestoneField:
		dst, id = &l.child.Milestones[index], &l.child.Milestones[index].ID
	}
	expected := *id
	if err := decodeProjectBackfillPart(ctx, l.owner, part, dst); err != nil {
		return false, err
	}
	if *id != expected {
		return false, errProjectChildRows
	}
	if key.Kind == projectMilestoneField {
		if parent := l.child.Milestones[index].ProjectID; parent != "" && parent != l.child.ID {
			return false, errProjectMilestoneRow
		}
	}
	l.loaded += part.size
	return true, nil
}
