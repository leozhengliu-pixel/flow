package store

import (
	"context"
	"errors"
	"io"
	"math"

	"flow/api/internal/domain"
)

// Report success without replacement only after the complete compact
// parent and its child rows have passed the same validation as a read.
var errProjectAlreadyCompact = errors.New("verified compact project")

// Prepare only. The caller owns authorization, phase and row version fences,
// the repeatable read snapshot, and the private sink. Discard on any error.
// The methods never write SQL or advance a checkpoint.
func (r *ResourceRead) writeCompactProject(ctx context.Context, tx *sqlTx, workspace, id string, out io.Writer) error {
	return r.transcodeProjectSplit(ctx, tx, workspace, id, projectSplitCompact, true, out)
}

func (r *ResourceRead) writeExpandedProject(ctx context.Context, tx *sqlTx, workspace, id string, phase int, out io.Writer) error {
	return r.transcodeProjectSplit(ctx, tx, workspace, id, phase, false, out)
}

func (r *ResourceRead) transcodeProjectSplit(ctx context.Context, tx *sqlTx, workspace, id string, phase int, compact bool, out io.Writer) error {
	return r.transcodeProjectSplitWithSerial(ctx, tx, workspace, id, phase, compact, out, nil, nil)
}

// Writers can retain the next serial from this exact verified preimage.
// Readers and the compact pass do not consume a replacement serial.
func (r *ResourceRead) transcodeProjectSplitWithSerial(ctx context.Context, tx *sqlTx, workspace, id string, phase int, compact bool, out io.Writer, serial *uint64, directory *int64) error {
	return r.transcodeProjectParent(ctx, tx, workspace, id, phase, compact, out, serial, directory, nil, false)
}

// Called only by coldProject. The progress page may be absent even on a
// fixed snapshot (a single parent or a retry without optional prefetch).
func (r *ResourceRead) transcodeProjectSplitRows(ctx context.Context, tx *sqlTx, workspace, id string, phase int, compact bool, out io.Writer, serial *uint64, directory *int64, page *coldProgressPage) error {
	return r.transcodeProjectParent(ctx, tx, workspace, id, phase, compact, out, serial, directory, page, true)
}

func (r *ResourceRead) transcodeProjectParent(ctx context.Context, tx *sqlTx, workspace, id string, phase int, compact bool, out io.Writer, serial *uint64, directory *int64, page *coldProgressPage, cold bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if r == nil || r.closed || r.store == nil || tx == nil || tx.Tx == nil || tx.database != r.store.db || !validProjectChildID(workspace) || !validProjectChildID(id) || out == nil {
		return ErrMetadataRecordQuery
	}
	if phase != projectSplitCompact && phase != projectSplitComplete {
		return ErrConcurrentWrite
	}
	owner := &ResourceRead{store: r.store, allowance: r.allowance}
	defer owner.Close()
	bulk := cold && phase == projectSplitComplete && tx.repeatableRead && !compact && serial == nil && directory == nil && owner.allowance == nil
	spool, err := owner.projectParentSpool(ctx, tx, workspace, id, phase, bulk, page)
	if err != nil {
		return err
	}
	defer spool.Close()
	if err := owner.reserve(ctx, 128<<10); err != nil {
		return err
	}
	part := legacySessionSpoolPart(spool)
	index, err := projectSplitCompactHeader(ctx, part, id, phase)
	if err != nil {
		return err
	}
	if tx.dialect == "sqlite" {
		// SQLite TEXT keys can have BLOB aliases. A text-only count
		// cannot rule out extra physical rows under the same logical key.
		if err := rejectCompactProjectAliases(ctx, tx, workspace, id); err != nil {
			return err
		}
	}
	if serial != nil {
		if compact || tx.projectSplit == nil || tx.projectSplit.key != workspace || tx.projectSplit.phase != phase {
			return ErrConcurrentWrite
		}
		if err := index.display.pinPreimage(ctx, tx, workspace); err != nil {
			return err
		}
		if err := tx.nextCompactSerial(id, index, serial); err != nil {
			return err
		}
	}
	writer := projectSplitCompactWriter{ctx: ctx, out: out}
	if index.compact {
		if compact {
			writer.out = io.Discard
			if err := writer.expand(index, owner, tx, workspace, id); err != nil {
				return err
			}
			if index.marker.v2 || !index.hasDisplayFields() {
				return errProjectAlreadyCompact
			}
			// Existing compact v1 rows can still carry embedded identities.
			// Child rows were verified above. Re-encode only the header.
			m := index.marker
			if m.serial == math.MaxUint64 {
				return errProjectSplitMismatch
			}
			m.serial++
			header := *index
			header.compact = false
			var preview int64
			if directory == nil {
				directory = &preview
			}
			if err := header.prepareDisplay(ctx, tx, workspace, m, directory); err != nil {
				return err
			}
			if header.display == nil {
				return errProjectSplitMismatch
			}
			upgraded := projectSplitCompactWriter{ctx: ctx, out: out}
			return upgraded.compact(&header, m)
		}
		if tx.repeatableRead && serial == nil && directory == nil {
			return writer.expandRows(index, owner, tx, workspace, id, true, page, bulk)
		}
		return writer.expand(index, owner, tx, workspace, id)
	}
	l := largeProjectBackfill{owner: owner, spool: spool, workspace: workspace, child: domain.Project{ID: id}}
	m, err := l.compactProjectEvidence(ctx, tx, index)
	if err != nil {
		return err
	}
	if !compact {
		// Mixed phase, still dual written. Only use the original after
		// verifying its exact agreement with the authoritative rows.
		return writer.copyPart(part)
	}
	// A read-only preview has no second transaction to fence.
	var preview int64
	if directory == nil {
		directory = &preview
	}
	if err := index.prepareDisplay(ctx, tx, workspace, m, directory); err != nil {
		return err
	}
	return writer.compact(index, m)
}

func rejectCompactProjectAliases(ctx context.Context, tx *sqlTx, workspace, id string) error {
	var found int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM (
        SELECT 1 FROM workspace_metadata_records
        WHERE workspace_key IN (?,?) AND field IN (?,?) AND record_key IN (?,?) LIMIT 2
        ) AS matching_parents`, workspace, []byte(workspace), "projects", []byte("projects"), id, []byte(id)).Scan(&found); err != nil {
		return err
	}
	if found != 1 {
		return errProjectSplitMismatch
	}
	query := `SELECT EXISTS(SELECT 1 FROM workspace_content_records
        WHERE workspace_key IN (?,?) AND resource_id IN (?,?) AND kind IN (?,?,?,?,?,?)
        AND (typeof(workspace_key)<>'text' OR typeof(resource_id)<>'text' OR typeof(kind)<>'text' OR typeof(id)<>'text'))`
	err := tx.QueryRowContext(ctx, query, workspace, []byte(workspace), id, []byte(id), projectCommentKind, []byte(projectCommentKind), projectRevisionKind, []byte(projectRevisionKind), projectProgressKind, []byte(projectProgressKind)).Scan(&found)
	if err != nil {
		return err
	}
	if found != 0 {
		return errProjectSplitMismatch
	}
	return nil
}

func (l *largeProjectBackfill) compactProjectEvidence(ctx context.Context, tx *sqlTx, index *projectSplitCompactIndex) (projectSplitCompactMarker, error) {
	var none projectSplitCompactMarker
	var projected projectSplitParentShape
	if err := l.owner.store.projectSplitReadableShape(ctx, tx, l.workspace, l.child.ID, &projected); err != nil {
		return none, err
	}
	if err := l.index(ctx); err != nil {
		return none, err
	}
	shape, err := projectSplitExactParentShape(ctx, index.fields, l.parts)
	if err != nil {
		return none, err
	}
	if projected != shape {
		return none, errProjectSplitMismatch
	}
	for _, kind := range []string{projectCommentKind, projectRevisionKind, projectMilestoneField} {
		if err := l.verifyKind(ctx, tx, kind, true); err != nil {
			return none, err
		}
	}
	if err := l.owner.store.verifyProjectSplitProgress(ctx, tx, l.workspace, &l.child); err != nil {
		return none, err
	}
	mask, err := projectSplitExactProgress(ctx, l.owner, index.fields, &l.child)
	if err != nil {
		return none, err
	}
	return projectSplitCompactMarker{shape: shape, mask: mask}, ctx.Err()
}

func (w *projectSplitCompactWriter) expand(index *projectSplitCompactIndex, owner *ResourceRead, tx *sqlTx, workspace, id string) error {
	return w.expandRows(index, owner, tx, workspace, id, false, nil, false)
}

// expandSnapshot requires a repeatable read or a pinned SQLite transaction.
// Never infer the isolation level from the dialect or a read-only flag.
func (w *projectSplitCompactWriter) expandSnapshot(index *projectSplitCompactIndex, owner *ResourceRead, tx *sqlTx, workspace, id string) error {
	return w.expandRows(index, owner, tx, workspace, id, true, nil, false)
}

func (w *projectSplitCompactWriter) expandRows(index *projectSplitCompactIndex, owner *ResourceRead, tx *sqlTx, workspace, id string, snapshot bool, page *coldProgressPage, bulk bool) error {
	ctx := w.ctx
	shape := index.marker.shape
	comments, revisions, err := owner.readProjectSplitContentPage(ctx, tx, workspace, id, shape.projectSplitContentShape, bulk, page)
	if err != nil {
		return err
	}
	milestones, err := owner.readProjectSplitMilestonePage(ctx, tx, workspace, id, shape.milestones, shape.milestonesNil, page)
	if err != nil {
		return err
	}
	p, err := page.progress(ctx, tx, owner, workspace, id, snapshot)
	if err != nil {
		return err
	}
	// On a fixed snapshot the singleton probe and exact round trip
	// already proved projectSplitProgressImage(p) reproduces the only
	// canonical row. In a moving transaction still check the latest row.
	if !snapshot {
		if err := owner.store.verifyProjectSplitProgress(ctx, tx, workspace, p); err != nil {
			return err
		}
	}
	if err := w.header(index); err != nil {
		return err
	}
	if err := w.expandDisplay(index.display, owner, tx, workspace); err != nil {
		return err
	}
	if err := writeProjectSplitItems(w, owner, "comments", comments); err != nil {
		return err
	}
	if err := writeProjectSplitItems(w, owner, "descriptionRevisions", revisions); err != nil {
		return err
	}
	if err := writeProjectSplitItems(w, owner, "milestones", milestones); err != nil {
		return err
	}
	for i, field := range [...]struct {
		name  string
		value any
		zero  bool
	}{
		{"issueCountHistory", p.IssueCountHistory, p.IssueCountHistory == nil},
		{"scopeHistory", p.ScopeHistory, p.ScopeHistory == nil},
		{"completedScopeHistory", p.CompletedScopeHistory, p.CompletedScopeHistory == nil},
		{"inProgressScopeHistory", p.InProgressScopeHistory, p.InProgressScopeHistory == nil},
		{"progressHistory", p.ProgressHistory, p.ProgressHistory == nil},
		{"_flowProgressCompact", p.ProgressHistoryCompact, !p.ProgressHistoryCompact},
	} {
		if index.marker.mask&(1<<i) == 0 {
			if !field.zero {
				return errProjectSplitMismatch
			}
			continue
		}
		if err := w.text(`,"` + field.name + `":`); err != nil {
			return err
		}
		if err := w.value(owner, field.value); err != nil {
			return err
		}
	}
	return w.text("}")
}

func writeProjectSplitItems[T any](w *projectSplitCompactWriter, owner *ResourceRead, name string, items []T) error {
	if err := w.text(`,"` + name + `":`); err != nil {
		return err
	}
	if items == nil {
		return w.text("null")
	}
	if err := w.text("["); err != nil {
		return err
	}
	for i := range items {
		if i != 0 {
			if err := w.text(","); err != nil {
				return err
			}
		}
		if err := w.value(owner, &items[i]); err != nil {
			return err
		}
	}
	return w.text("]")
}

func (w *projectSplitCompactWriter) value(owner *ResourceRead, v any) error {
	if err := w.ctx.Err(); err != nil {
		return err
	}
	raw, release, err := owner.store.encodeMetadataMutationPayload(w.ctx, v)
	if err != nil {
		return err
	}
	defer release()
	if len(raw) > projectSplitBatchBytes {
		return ErrMetadataWorkBudget
	}
	_, err = w.Write(raw)
	return err
}

const projectSplitBatchBytes = 8 << 20

func (s *SQLiteStore) projectSplitParentHead(ctx context.Context, tx *sqlTx, workspace, project, exclusive, share string) (int64, int64, error) {
	length := "LENGTH(data)"
	if tx.dialect == "sqlite" {
		length = "LENGTH(CAST(data AS BLOB))"
	}
	var size int64
	if err := tx.QueryRowContext(ctx, "SELECT "+length+" FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND record_key=?"+exclusive, workspace, project).Scan(&size); err != nil {
		return 0, 0, err
	}
	var version int64
	if err := tx.QueryRowContext(ctx, "SELECT version FROM record_versions WHERE workspace_key=? AND field='projects' AND record_key=? AND deleted=0"+share, workspace, project).Scan(&version); err != nil {
		return 0, 0, err
	}
	if version <= 0 {
		return 0, 0, ErrRecordJournalCoverage
	}
	return size, version, nil
}
