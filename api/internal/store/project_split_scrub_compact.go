package store

import (
	"context"
	"io"
	"slices"
	"strings"
)

// lockProjectScrub owns the root and the exclusive phase lock throughout
// this attempt. No writer or compactor can change the representation while
// we scrub a page. Keep one key per changed project, never a child body.
// A child-only update must also invalidate the parent's logical image.
type scrubProjectSet struct {
	owner   *ResourceRead
	state   projectSplitState
	pinned  bool
	changed map[string]scrubProjectChange
}

type scrubProjectChange struct{ parent, child bool }

func (p *scrubProjectSet) observe(ctx context.Context, tx *sqlTx, workspaceID, table string, keys []string, before, after []byte) error {
	var parent, kind, key string
	switch {
	case table == "workspace_metadata_records" && len(keys) == 2 && keys[0] == "projects":
		parent = keys[1]
	case table == "workspace_metadata_records" && len(keys) == 2 && keys[0] == projectMilestoneField:
		kind, key = keys[0], keys[1]
	case table == "workspace_content_records" && len(keys) == 3 && (keys[0] == projectCommentKind || keys[0] == projectRevisionKind):
		kind, parent, key = keys[0], keys[1], keys[2]
	default:
		return nil
	}
	if !p.pinned {
		state, err := queryProjectSplitState(ctx, tx, workspaceID, "")
		if err != nil {
			return err
		}
		p.state, p.pinned = state, true
	}
	if p.state.phase < projectSplitCompact {
		return nil
	}
	if kind != "" {
		// Milestone keys may be digests. Validate the identity prefix in
		// both encodings while the scrub lease still owns the buffers.
		original, err := projectOrphanOwner(kind, parent, key, before[:min(len(before), projectOrphanPrefixBytes)])
		if err != nil {
			return err
		}
		current, err := projectOrphanOwner(kind, parent, key, after[:min(len(after), projectOrphanPrefixBytes)])
		if err != nil {
			return err
		}
		if original != current {
			return errProjectSplitMismatch
		}
		parent = current
	}
	if !validProjectChildID(parent) {
		return errProjectSplitMismatch
	}
	c, ok := p.changed[parent]
	if !ok {
		// Charge the bounded key, map, ordered traversal and allowance
		// bookkeeping. Do not retain the surrounding page via a substring.
		if err := p.owner.reserve(ctx, 1024); err != nil {
			return err
		}
		if p.changed == nil {
			p.changed = make(map[string]scrubProjectChange)
		}
		parent = strings.Clone(parent)
	}
	if kind == "" {
		c.parent = true
	} else {
		c.child = true
	}
	p.changed[parent] = c
	return nil
}

func (p *scrubProjectSet) finish(ctx context.Context, tx *sqlTx, workspace string) error {
	if len(p.changed) == 0 {
		return nil
	}
	if !p.owner.store.RecordJournalReady() {
		return ErrRecordJournalUnavailable
	}
	if err := checkRecordJournalCoverage(ctx, tx, workspace); err != nil {
		return err
	}
	ids := make([]string, 0, len(p.changed))
	for id := range p.changed {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		if err := p.finishParent(ctx, tx, workspace, id); err != nil {
			return err
		}
	}
	return nil
}

// The scrub transaction is read committed on MySQL. Its exclusive phase
// lock excludes child changes, and a NOWAIT parent lock protects the
// offsets through the marker splice even if a writer took the parent first.
func (p *scrubProjectSet) finishParent(ctx context.Context, tx *sqlTx, workspace, id string) error {
	s := p.owner.store
	exclusive, share := "", ""
	if tx.dialect != "sqlite" {
		exclusive, share = " FOR UPDATE NOWAIT", " FOR SHARE NOWAIT"
	} else if err := rejectCompactProjectAliases(ctx, tx, workspace, id); err != nil {
		return err
	}
	if _, _, err := s.projectSplitParentHead(ctx, tx, workspace, id, exclusive, share); err != nil {
		return err
	}
	owner := &ResourceRead{store: s}
	defer owner.Close()
	if err := owner.reserve(ctx, 4*MetadataRecordPageMaxBytes+256<<10); err != nil {
		return err
	}
	change := p.changed[id]
	return owner.withProjectParentRecord(ctx, tx, workspace, id, MetadataRecordPageMaxBytes, func(input io.ReaderAt, size int64) error {
		part := legacySessionJSONPart{input: input, size: size}
		index, err := projectSplitCompactHeader(ctx, part, id, p.state.phase)
		if err != nil {
			return err
		}
		if !index.compact {
			// A legacy parent must have been scrubbed by the same transaction.
			// Check all mirrors after both scans, including nested milestones.
			if !change.parent || id <= p.state.checkpoint {
				return errProjectSplitMismatch
			}
			return owner.writeExpandedProject(ctx, tx, workspace, id, p.state.phase, io.Discard)
		}
		if !change.child {
			return nil
		}
		fields, err := projectBackfillFields(ctx, part, projectSplitCompactKey)
		if err != nil {
			return err
		}
		span := fields[projectSplitCompactKey]
		target := compactProgressTarget{marker: index.marker, span: metadataCollectionRange{offset: span.start, size: span.size}}
		attempt := &smallRecordAttempt{store: s, tx: tx, workspace: workspace, owner: owner}
		// Reuse the serial overflow check and byte-preserving splice. The
		// progress mask and all three collection cardinalities stay unchanged.
		return target.patch(ctx, attempt, id, splitProgressRanges{size: size, closeAt: size - 1}, index.marker.mask)
	})
}
