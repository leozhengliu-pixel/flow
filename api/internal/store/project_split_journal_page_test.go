package store

import (
	"bytes"
	"errors"
	"strconv"
	"testing"
	"time"

	"flow/api/internal/idgen"
)

func TestProjectSplitJournalPage(t *testing.T) {
	f, writer, ws := summaryCompactFixture(t)
	ctx, id := t.Context(), f.data.Workspace.ID
	view := coldIncrementalReloadedView(t, f, ws)
	other := coldIncrementalReloadedView(t, f, ws)
	base, reason := view.captureColdPublishBase(ctx, ws)
	if base == nil {
		t.Fatal(reason)
	}
	defer base.release()
	start := base.state.journal.head
	for i := 1; i <= 101; i++ {
		if err := editSummary(summaryEditContext(ctx, f.data.Viewer), writer, ws, "page "+strconv.Itoa(i), nil); err != nil {
			t.Fatalf("edit %d: %v", i, err)
		}
	}
	tx := projectSplitTx(t, f)
	defer tx.Rollback()
	head, err := residentJournalHead(ctx, tx, id)
	if err != nil || head != start+101 {
		t.Fatalf("head delta %d: %v", head-start, err)
	}
	stamp, err := readMetadataStamp(ctx, tx, ws)
	if err != nil {
		t.Fatal(err)
	}
	after := &coldPublishState{workspace: ws, stamp: stamp, projectPhase: base.state.projectPhase, generation: base.state.generation}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := tx.ExecContext(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	// The extra row is only a lookahead. It must be charged and
	// decoded exactly once, on its own page.
	seen := int64(0)
	if err := walkProjectJournal(ctx, tx, id, start, head, func(_ string, seq int64, _ string, raw []byte) error {
		seen++
		if seq != start+seen || len(raw) == 0 {
			t.Fatalf("unexpected change %d at %d", seq, seen)
		}
		return nil
	}); err != nil || seen != 101 {
		t.Fatalf("visited %d: %v", seen, err)
	}
	marker := idgen.New("rj")
	exec("INSERT INTO domain_event_sequencing(workspace_id,event_id,created_ms) VALUES(?,?,?)", id, marker, time.Now().UnixMilli())
	exec("INSERT INTO record_journal(id,workspace_id,seq,authz_epoch,payload,created_at) SELECT ?,workspace_id,NULL,authz_epoch,payload,created_at FROM record_journal WHERE workspace_id=? AND seq=?", marker, id, head)
	check := func(label string, want bool) {
		t.Helper()
		if got, err := base.projectNumberingPending(ctx, tx, after); err != nil || got != want {
			t.Errorf("%s pending=%v want=%v: %v", label, got, want, err)
		}
	}
	check("second page", true)
	exec("UPDATE record_journal SET seq=? WHERE workspace_id=? AND seq=?", head-1, id, head)
	check("duplicate at boundary", false)
	if err := walkProjectJournal(ctx, tx, id, start, head, func(string, int64, string, []byte) error { return nil }); !errors.Is(err, errColdPublishInexact) {
		t.Fatalf("duplicate accepted: %v", err)
	}
	exec("DELETE FROM record_journal WHERE workspace_id=? AND seq=?", id, head-1)
	check("gap at boundary", false)
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := view.tryReloadKnownPublication(ctx, ws, false); !errors.Is(err, errColdPublishInexact) {
		t.Fatalf("ordinary refresh passed the single-page limit: %v", err)
	}
	// Exhaust the same decoder budget across the page boundary. Whitespace
	// keeps every payload valid. Each page alone must still fit.
	func() {
		tx := projectSplitTx(t, f)
		defer tx.Rollback()
		var first, second, both = newMetadataHydrationBudget(), newMetadataHydrationBudget(), newMetadataHydrationBudget()
		var exhausted bool
		for seq := start + 1; seq <= head; seq++ {
			var raw []byte
			if err := tx.QueryRowContext(ctx, "SELECT payload FROM record_journal WHERE workspace_id=? AND seq=?", id, seq).Scan(&raw); err != nil {
				t.Fatal(err)
			}
			budget := &first
			if seq == head {
				budget = &second
			}
			if seq == head || seq == start+1 || seq == start+2 {
				raw = append(raw, bytes.Repeat([]byte(" "), recordJournalMaxBytes-len(raw))...)
				if _, err := tx.ExecContext(ctx, "UPDATE record_journal SET payload=? WHERE workspace_id=? AND seq=?", raw, id, seq); err != nil {
					t.Fatal(err)
				}
			}
			if !consumeSearchJournalChange(budget, raw) {
				t.Fatalf("single page too large at sequence %d", seq)
			}
			if !consumeSearchJournalChange(&both, raw) {
				exhausted = true
			}
		}
		if !exhausted {
			t.Fatal("combined fixture did not exceed work limit")
		}
		base.boundedCatchUp = true
		defer func() { base.boundedCatchUp = false }()
		owner := &ResourceRead{store: view}
		defer owner.Close()
		after, err := view.readColdPublishStateWithStamp(ctx, tx, ws, stamp, nil, base)
		if err != nil {
			t.Fatal(err)
		}
		if err := base.verifyProjectChanges(ctx, tx, after, owner); !errors.Is(err, errColdPublishInexact) {
			t.Fatalf("work budget reset between pages: %v", err)
		}
	}()
	var trace WorkspaceReloadTrace
	if err := other.refreshCoordinatedSource(WithWorkspaceReloadTrace(ctx, &trace), ws); err != nil || trace.FullAttempts != 0 || trace.DeltaAttempts != 1 {
		t.Fatalf("writer, 101 summary edits: %+v %v", trace, err)
	}
	coldIncrementalAssertExact(t, f, other, ws, "writer across journal pages")
	if err := view.tryReloadKnownPublication(ctx, ws, true); err != nil {
		t.Fatalf("settled, 101 summary edits: %v", err)
	}
	coldIncrementalAssertExact(t, f, view, ws, "two journal pages")
}
