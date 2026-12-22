package store

import (
	"context"
	"slices"
	"sync/atomic"
	"weak"
)

// A successful, exact publication replaces a document and at most one
// project at stable ordinals. Weak identity distinguishes an actual chain
// of transforms from a reload at the same revision without retaining frames.
type documentSaveAdvance struct {
	from, to          weak.Pointer[metadataLogicalSource]
	document, project int
}

func (e *residentDocumentEdit) advanceShape() bool {
	return !e.viewerChanged && !e.rebased && !e.packDocument &&
		e.eventType == "document.updated" &&
		(len(e.changes) == 1 || len(e.changes) == 2 && e.changes[1].field == "projects") &&
		e.changes[0].field == "documents" && e.changes[0].id != "" &&
		e.changes[0].id == e.base.selectedID && e.changes[0].ordinal == e.base.best
}

func (w *documentSaveWindow) step(revision int64) *atomic.Pointer[documentSaveAdvance] {
	return &w.history[revision%int64(len(w.history))]
}

func (e *residentDocumentEdit) recordDocumentAdvance(next *metadataLogicalSource) {
	if e.admission == nil || e.writesPolicy || !e.advanceShape() || e.changes[0].displayOnly ||
		next.Stamp().revision != e.stored.Stamp().revision+1 {
		return
	}
	step := &documentSaveAdvance{from: weak.Make(e.stored), to: weak.Make(next), document: e.base.best, project: -1}
	if len(e.changes) == 2 {
		p := e.changes[1]
		index := e.base.projectIndex
		if p.id == "" || p.displayOnly || index == nil || !index.recordIDs ||
			p.ordinal < 0 || p.ordinal >= len(index.rows) || index.rows[p.ordinal].id != p.id {
			return
		}
		step.project = p.ordinal
	}
	e.admission.window.step(e.stored.Stamp().revision).Store(step)
}

// All project changes preserve keys and ordinals. Reject writes to any
// project originally read, including one-sided links. Also reject a new
// reverse reference in the final frame, even for an unlinked document.
func (e *residentDocumentEdit) advanceProjects(current *metadataLogicalSource) (*documentProjectIndex, bool) {
	w := e.admission.window
	prior := e.stored.Stamp()
	final := current.Stamp()
	if current.behind.Load() || final.workspaceID != prior.workspaceID ||
		final.revision <= prior.revision || final.revision-prior.revision > int64(len(w.history)) {
		return nil, false
	}
	from := weak.Make(e.stored)
	projects := e.base.projectIndex
	for revision := prior.revision; revision < final.revision; revision++ {
		step := w.step(revision).Load()
		if step == nil || step.from != from || step.document == e.base.best {
			return nil, false
		}
		from = step.to
		if step.project < 0 {
			continue
		}
		before := e.base.projectIndex
		field, _, _ := metadataLogicalField("projects")
		projects = current.fields[field].documentProjectIndex()
		if before == nil || projects == nil || !before.recordIDs || !projects.recordIDs ||
			len(before.rows) != len(projects.rows) || step.project >= len(projects.rows) ||
			before.rows[step.project].id != projects.rows[step.project].id ||
			slices.Contains(projects.resources[e.base.selectedID], step.project) {
			return nil, false
		}
		for _, row := range e.base.projects {
			if row.ordinal == step.project {
				return nil, false
			}
		}
	}
	return projects, from == weak.Make(current)
}

func (e *residentDocumentEdit) canAdvanceDocument() bool {
	if e.admission == nil || e.admission.id == "" || e.advanced || !e.advanceShape() ||
		e.authzEpoch == "" || e.base.documentIndex == nil || e.base.selectedID != e.admission.id ||
		e.actor.ID == "" || e.profile.request.EditorSessionToken == "" || e.stored.behind.Load() {
		return false
	}
	first := e.admission.window.step(e.stored.Stamp().revision).Load()
	return first != nil && first.from.Value() == e.stored
}

// Move only the generation for building the candidate. commitRows checks
// all live inputs, including policy, after the initial session check.
func (e *residentDocumentEdit) advanceDocumentBase(ctx context.Context) error {
	if !e.canAdvanceDocument() {
		return nil
	}
	current, err := e.store.retainMetadataLogicalSource(metadataLogicalUnpinnedContext(ctx), e.workspace)
	if err != nil {
		return err
	}
	defer current.Release()
	projects, ok := e.advanceProjects(current)
	if !ok {
		return nil
	}
	field, _, _ := metadataLogicalField("documents")
	index := current.fields[field].documentPointIndex()
	if index == nil {
		return nil
	}
	ordinal, matches := index.resolve(e.profile.request.Ref)
	if ordinal != e.base.best || len(matches) != 1 || index.rows[ordinal].id != e.base.selectedID {
		return nil
	}
	if err := current.Retain(); err != nil {
		return err
	}
	e.owner.release = append(e.owner.release, current.Release)
	e.stored = current
	e.base.documentIndex = index
	e.base.projectIndex = projects
	e.saveFence = nil // Its journal cursor and versions refer to the original generation.
	e.advanced = true
	traceMark(ctx, "save_advance")
	if e.candidate != nil {
		// The old candidate would overwrite the intervening document.
		e.release()
		return e.prepareCandidate(ctx)
	}
	return nil
}
