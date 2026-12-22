package store

import (
	"errors"
	"strconv"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

// Each batch is individually certified on the unchanged metadata revision.
// A subsequent summary edit must not read either batch a second time.
func TestProjectSplitVerifiedSuffix(t *testing.T) {
	f, writer, peer, ws := completeProjectInsertFixture(t)
	ctx := t.Context()
	base, reason := peer.captureColdPublishBase(ctx, ws)
	if base == nil {
		t.Fatal(reason)
	}
	defer base.release()
	original := base.state.journal.head
	for batch := range 2 {
		for i := range projectJournalWindow/2 + 1 {
			tx := projectSplitTx(t, f)
			item := domain.Comment{ID: "unrelated", Body: strconv.Itoa(batch*projectJournalWindow + i)}
			if err := writeContentRecord(ctx, tx, ws, "comment", "issue", item); err != nil {
				tx.Rollback()
				t.Fatal(err)
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
		}
		if err := peer.tryReloadKnownPublication(ctx, ws, true); err != nil {
			t.Fatal(err)
		}
	}
	boundary := base.source.projectBoundary.Load()
	if boundary == nil || boundary.journal.head != original+2*(projectJournalWindow/2+1) || base.state.journal.head != original || !base.exactProjectBase() {
		t.Fatal("separate project boundary was not advanced")
	}
	if err := editSummary(summaryEditContext(ctx, f.data.Viewer), writer, ws, "new summary", nil); err != nil {
		t.Fatal(err)
	}
	head := boundary.journal.head + 1
	if base.projectJournalCursor(head) != original {
		t.Fatal("ordinary path used a verified suffix")
	}
	base.boundedCatchUp = true
	if base.projectJournalCursor(boundary.journal.head) != original || base.projectJournalCursor(head) != boundary.journal.head {
		t.Fatal("invalid seek boundary")
	}
	for _, change := range []func(*coldPublishState){
		func(p *coldPublishState) { p.generation += "other"; p.journal.generation = p.generation },
		func(p *coldPublishState) { p.projectPhase-- },
		func(p *coldPublishState) { p.workspace += "other"; p.journal.workspace = p.workspace },
		func(p *coldPublishState) { p.stamp.revision++; p.journal.stamp = p.stamp },
		func(p *coldPublishState) { p.journal.epoch++ },
		func(p *coldPublishState) { p.journal.state = nil },
		func(p *coldPublishState) { p.journal.head = head + 1 },
	} {
		wrong := boundary.projectBoundaryAt(boundary.journal.head)
		change(wrong)
		base.source.projectBoundary.Store(wrong)
		cursor := base.projectJournalCursor(head)
		base.source.projectBoundary.Store(boundary)
		if cursor != original {
			t.Fatal("accepted unrelated boundary")
		}
	}
	var starts []int64
	observed := WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
		if strings.Contains(q, "h.pruned<=? AND j.seq>?") {
			if args[4] != original {
				t.Error("changed prune floor")
			}
			starts = append(starts, args[5].(int64))
		}
	})
	candidate, err := peer.prepareColdPublication(observed, base)
	if err != nil || candidate == nil {
		t.Fatal("summary", err)
	}
	candidate.close()
	if len(starts) != 1 || starts[0] != boundary.journal.head {
		t.Errorf("reread verified prefix: original=%d verified=%d seeks=%v", original, boundary.journal.head, starts)
	}
	func() {
		tx := projectSplitTx(t, f)
		defer tx.Rollback()
		if _, err := tx.ExecContext(ctx, "UPDATE workspace_record_journal_heads SET pruned=? WHERE workspace_id=?", original+1, f.data.Workspace.ID); err != nil {
			t.Fatal(err)
		}
		err := walkProjectJournalFrom(ctx, tx, f.data.Workspace.ID, original, boundary.journal.head, head, func(string, int64, string, []byte) error { return nil })
		if !errors.Is(err, errColdPublishInexact) {
			t.Fatalf("pruned baseline accepted: %v", err)
		}
	}()
	p := incrementalSplitProject(t, f, projectSplitComplete)
	next := p
	next.Comments = []domain.Comment{{ID: p.Comments[0].ID, Body: "unpaired child"}}
	tx := projectSplitTx(t, f)
	if err := f.writeProjectChildRows(ctx, tx, ws, &p, &next); err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	bad, err := peer.prepareColdPublication(ctx, base)
	if bad != nil {
		bad.close()
	}
	if !errors.Is(err, errColdPublishInexact) || bad != nil || base.source.projectBoundary.Load() != boundary || base.state.journal.head != original {
		t.Fatalf("unpaired child advanced proof: %v", err)
	}
}

// A peer may page through unrelated changes, but the second page must
// still reject an unpaired child. A direct apply stays single-page.
func TestProjectSplitPeerPageChild(t *testing.T) {
	f, _, ws := summaryCompactFixture(t)
	ctx := t.Context()
	view := coldIncrementalReloadedView(t, f, ws)
	base, reason := view.captureColdPublishBase(ctx, ws)
	if base == nil {
		t.Fatal(reason)
	}
	defer base.release()
	prior := base.source.projectBoundary.Load()
	_, head, ok := view.residentStamp(ws)
	if !ok || prior == nil || prior.journal.head != head {
		t.Fatal("missing initial boundary")
	}
	for i := range projectJournalWindow {
		tx := projectSplitTx(t, f)
		item := domain.Comment{ID: "unrelated", Body: strconv.Itoa(i)}
		if err := writeContentRecord(ctx, tx, ws, "comment", "issue", item); err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	p := incrementalSplitProject(t, f, projectSplitCompact)
	q := p
	q.Comments = []domain.Comment{{ID: p.Comments[0].ID, Body: "changed on page two"}}
	tx := projectSplitTx(t, f)
	if err := f.writeProjectChildRows(ctx, tx, ws, &p, &q); err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	end, err := strconv.ParseInt(scaleHead(t, f), 10, 64)
	if err != nil || end != head+projectJournalWindow+1 {
		t.Fatalf("unexpected range %d..%d: %v", head, end, err)
	}
	func() {
		tx := projectSplitTx(t, f)
		defer tx.Rollback()
		_, err := base.nextProjectBoundary(ctx, tx, end, view)
		if !errors.Is(err, errColdPublishInexact) || !strings.Contains(err.Error(), "outside window") {
			t.Fatalf("direct apply: %v", err)
		}
	}()
	err = view.tryReloadKnownPublication(ctx, ws, true)
	if !errors.Is(err, errColdPublishInexact) || !strings.Contains(err.Error(), "incomplete project change") {
		t.Fatalf("peer must inspect the child on page two: %v", err)
	}
	if _, got, _ := view.residentStamp(ws); got != head || base.source.projectBoundary.Load() != prior {
		t.Fatal("published a partial interval")
	}
}
