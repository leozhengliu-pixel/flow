package store

import (
	"context"
	"errors"
	"reflect"

	"flow/api/internal/domain"
)

// A catalog may reuse one installed compact image. Keep its original fence
// and publication intact. The directory scan must not certify a new fence
// from a stamp alone, or turn a private catch-up prefix into a live source.
type catalogProjectReuse struct {
	key      coldLabelCacheKey
	known    coldPublishKnown
	boundary *coldPublishState
	next     *coldPublishState
	head     int64
}

func (s *SQLiteStore) catalogProjectSource(ctx context.Context, tx *sqlTx, base *residentCatalogBase, count int64, workspace string, stamp copyStamp, current *metadataLogicalSource) (bool, *catalogProjectReuse, error) {
	phase, err := s.coldProjectPhase(ctx, tx, stamp)
	if err != nil {
		return false, nil, err
	}
	boundary := current.projectBoundary.Load()
	if phase < projectSplitCompact {
		// A lost phase row cannot downgrade an already compact image.
		return boundary == nil, nil, nil
	}
	if base == nil || count != 1 || len(base.identities) != 1 || !s.metadataResidency.requireCoverage ||
		!s.RecordJournalReady() || coldIncrementalDisabled.Load() || boundary == nil ||
		base.identities[workspace] != stamp.workspaceID || base.logical[workspace] != current ||
		base.stamps[workspace] != stamp || base.behind[workspace] || current.behind.Load() ||
		current.Stamp() != stamp || boundary.projectPhase != phase || boundary.workspace != workspace || boundary.stamp != stamp {
		return false, nil, nil
	}
	key := coldLabelCacheKey{s.metadataResidency, workspace}
	known, ok := knownColdPublication(key)
	if !ok {
		return false, nil, nil
	}
	defer known.source.Release()
	b := coldPublishBase{workspace: workspace, source: current, state: known.state}
	if known.source != current || known.buildOnly || !b.exactProjectBase() ||
		b.state.projectPhase != phase || b.state.generation != boundary.generation ||
		boundary.journal == nil || boundary.journal.epoch != b.state.journal.epoch ||
		boundary.journal.head < b.state.journal.head {
		return false, nil, nil
	}
	head, err := residentJournalHead(ctx, tx, stamp.workspaceID)
	if err != nil {
		return false, nil, err
	}
	if !boundary.settledProjectJournal(head) || head < base.applied[workspace] {
		return false, nil, nil
	}
	// The independently pinned boundary already proves this image through
	// its own head. Check only the new suffix, even when the original
	// record fence has fallen outside the single-page project window.
	// The record directory itself must stay at the original fence.
	project := coldPublishBase{workspace: workspace, source: current, state: boundary}
	if err := project.checkProjectReuseAt(ctx, tx, head, s); err != nil {
		if errors.Is(err, errColdPublishInexact) {
			return false, nil, nil
		}
		return false, nil, err
	}
	recovery := metadataLogicalRecovery{store: s, ctx: metadataLogicalSourceScratchContext(ctx, current), tx: tx, workspace: workspace}
	defer recovery.releaseWork()
	if err := recovery.checkColdProjectOwners(); err != nil {
		return false, nil, err
	}
	if err := recovery.checkCatalogChildren(current, phase); err != nil {
		// Reconstruct from SQL on ambiguous comparisons, including a large
		// child that only the streaming recovery can admit.
		if errors.Is(err, errColdPublishInexact) || errors.Is(err, ErrMetadataWorkBudget) ||
			errors.Is(err, errProjectChildRows) || errors.Is(err, errProjectSplitProgress) {
			return false, nil, ctx.Err()
		}
		return false, nil, err
	}
	next := boundary
	if head > boundary.journal.head {
		next = boundary.projectBoundaryAt(head)
	}
	return true, &catalogProjectReuse{key, known, boundary, next, head}, nil
}

// Changes to the content primary key or header alone can leave the journal
// untouched. The reverse owner scan rejects orphans. Also check the expected
// children in the forward direction, including moves between two live parents.
// Count both sparse kinds once to exclude extras on otherwise empty parents.
func (r *metadataLogicalRecovery) checkCatalogChildren(source *metadataLogicalSource, phase int) error {
	ctx, tx := r.ctx, r.tx
	where := "workspace_key=? AND kind IN (?,?)"
	args := []any{r.workspace, projectCommentKind, projectRevisionKind}
	if tx.dialect == "mysql" {
		where += " AND CAST(workspace_key AS BINARY)=? AND CAST(kind AS BINARY) IN (?,?)"
		args = append(args, r.workspace, projectCommentKind, projectRevisionKind)
	}
	var remaining int64
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM workspace_content_records WHERE "+where, args...).Scan(&remaining); err != nil {
		return err
	}
	var keys [coldProgressPageKeys]string
	var nodes [coldProgressPageKeys]metadataLogicalNode
	n := 0
	flush := func() error {
		page, err := r.coldProgressRows(phase, keys[:n])
		if err != nil {
			return err
		}
		defer page.close()
		for i := range n {
			if err := page.loadContent(r, keys[:n], i); err != nil {
				return err
			}
			count, err := r.checkCatalogProject(nodes[i], keys[i], page)
			if page != nil && page.content.release != nil && errors.Is(err, ErrMetadataWorkBudget) && ctx.Err() == nil {
				page.close()
				page = nil
				count, err = r.checkCatalogProject(nodes[i], keys[i], nil)
			}
			if err != nil {
				return err
			}
			remaining -= int64(count)
		}
		n = 0
		return nil
	}
	index, _, _ := metadataLogicalField("projects")
	err := source.fields[index].Children(ctx, func(_ reflect.Value, project metadataLogicalNode) error {
		field, err := issueHotField(ctx, project, "ID")
		if err != nil {
			return err
		}
		id, ok, err := metadataLogicalReferenceID(ctx, field)
		if err != nil {
			return err
		}
		if !ok || !validProjectChildID(id) {
			return coldPublishInexact("unverified catalog project ID")
		}
		project.window = nil
		keys[n], nodes[n] = id, project
		n++
		if n == len(keys) {
			return flush()
		}
		return nil
	})
	if err != nil {
		return err
	}
	if err := flush(); err != nil {
		return err
	}
	if remaining != 0 {
		return coldPublishInexact("catalog child count")
	}
	return ctx.Err()
}

func (r *metadataLogicalRecovery) checkCatalogProject(node metadataLogicalNode, id string, page *coldProgressPage) (int, error) {
	ctx, tx := r.ctx, r.tx
	owner := &ResourceRead{store: r.store}
	defer owner.Close()
	fields := append([]string{"Comments", "DescriptionRevisions"}, legacyProgressHistoryFields...)
	value, err := owner.projectNode(ctx, node, fields...)
	if err != nil {
		return 0, err
	}
	want := value.Interface().(domain.Project)
	progress, err := page.progress(ctx, tx, owner, r.workspace, id, true)
	if err != nil {
		return 0, err
	}
	if !sameSplitProgress(&want, progress) {
		return 0, coldPublishInexact("catalog progress changed")
	}
	count := len(want.Comments) + len(want.DescriptionRevisions)
	if count == 0 {
		return 0, nil
	}
	shape := projectSplitContentShape{len(want.Comments), len(want.DescriptionRevisions), want.Comments == nil, want.DescriptionRevisions == nil}
	comments, revisions, err := owner.readProjectSplitContentPage(ctx, tx, r.workspace, id, shape, true, page)
	if err != nil {
		return 0, err
	}
	for i := range comments {
		if !sameProjectChild(&comments[i], &want.Comments[i]) {
			return 0, coldPublishInexact("catalog comment changed")
		}
	}
	for i := range revisions {
		if !sameProjectChild(&revisions[i], &want.DescriptionRevisions[i]) {
			return 0, coldPublishInexact("catalog revision changed")
		}
	}
	return count, nil
}

// The caller holds writeMu, mu and residency.mu. Catalog ownership keeps
// the source live through this final check. Advance only the independently
// proved project boundary along with the policy head, never the record fence.
func (p *catalogProjectReuse) installBoundary() bool {
	coldPublishKnownMu.Lock()
	defer coldPublishKnownMu.Unlock()
	return coldPublishKnownStates[p.key] == p.known && p.known.source.fenceState.Load() == p.known.state &&
		!p.known.source.behind.Load() && p.known.source.projectBoundary.CompareAndSwap(p.boundary, p.next)
}
