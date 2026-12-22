package store

import (
	"errors"
	"strconv"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

// An unrelated issue comment arrives after peer preparation. An in-flight
// retry can skip the already checked prefix, without installing that prefix.
func TestProjectSplitPeerSuffixRetry(t *testing.T) {
	f, _, peer, ws := completeProjectInsertFixture(t)
	ctx := t.Context()
	base, reason := peer.captureColdPublishBase(ctx, ws)
	if base == nil {
		t.Fatal(reason)
	}
	defer base.release()
	prior := base.source.projectBoundary.Load()
	_, first, ok := peer.residentStamp(ws)
	if !ok || prior == nil || prior.journal.head != first {
		t.Fatal("missing peer boundary")
	}
	put := func(i int) {
		t.Helper()
		tx := projectSplitTx(t, f)
		defer tx.Rollback()
		c := domain.Comment{ID: "unrelated", Body: strconv.Itoa(i)}
		if err := writeContentRecord(ctx, tx, ws, "comment", "issue", c); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	for i := range projectJournalWindow + 1 {
		put(i)
	}
	arrivals := 0
	hook := func() {
		if _, head, _ := peer.residentStamp(ws); head != first || base.source.projectBoundary.Load() != prior {
			t.Fatal("candidate published before install")
		}
		if arrivals < 2 {
			arrivals++
			put(projectJournalWindow + arrivals)
		}
	}
	old := residentReloadBeforeInstall.Swap(&hook)
	defer residentReloadBeforeInstall.Store(old)
	var starts []int64
	var trace WorkspaceReloadTrace
	observed := WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
		if strings.Contains(q, "h.pruned<=? AND j.seq>?") {
			if args[4] != first {
				t.Error("changed prune floor")
			}
			starts = append(starts, args[5].(int64))
		}
	})
	if err := peer.ReloadWorkspace(WithPeerInstall(WithWorkspaceReloadTrace(observed, &trace)), ws); err != nil {
		t.Fatal(err)
	}
	_, final, _ := peer.residentStamp(ws)
	end := first + projectJournalWindow
	t.Logf("first=%d final=%d seeks=%v trace=%+v", first, final, starts, trace)
	if arrivals != 2 || final != end+3 || trace.DeltaAttempts != 3 || trace.DeltaRaces != 2 || trace.RaceHead != 2 || trace.FullAttempts != 0 {
		t.Fatal("unverified peer recovery")
	}
	if len(starts) != 4 || starts[0] != first || starts[1] != end || starts[2] != end+1 || starts[3] != end+2 {
		t.Fatal("replayed a certified private prefix")
	}
}

func TestProjectSplitPeerRetryLimits(t *testing.T) {
	f, _, peer, ws := completeProjectInsertFixture(t)
	ctx := t.Context()
	base, reason := peer.captureColdPublishBase(ctx, ws)
	if base == nil {
		t.Fatal(reason)
	}
	defer base.release()
	prior := base.source.projectBoundary.Load()
	first := prior.journal.head
	var retry projectPeerRetry
	old := coldPublishBase{workspace: ws, source: base.source, state: prior, peerPolicy: true, peerRetry: &retry}
	put := func(body string) {
		t.Helper()
		tx := projectSplitTx(t, f)
		defer tx.Rollback()
		if err := writeContentRecord(ctx, tx, ws, "comment", "issue", domain.Comment{ID: "other", Body: body}); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	check := func(head, want int64, prune, reject bool) {
		t.Helper()
		tx := projectSplitTx(t, f)
		defer tx.Rollback()
		if prune {
			if _, err := tx.ExecContext(ctx, "UPDATE workspace_record_journal_heads SET pruned=? WHERE workspace_id=?", first+1, f.data.Workspace.ID); err != nil {
				t.Fatal(err)
			}
		}
		var starts []int64
		read := WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
			if strings.Contains(q, "h.pruned<=? AND j.seq>?") {
				starts = append(starts, args[5].(int64))
			}
		})
		before := retry
		state, err := old.nextProjectBoundary(read, tx, head, peer)
		if len(starts) != 1 || starts[0] != want {
			t.Fatalf("starts=%v want %d", starts, want)
		}
		if reject {
			if state != nil || !errors.Is(err, errColdPublishInexact) || retry != before {
				t.Fatalf("unexpected result on refused interval: %v", err)
			}
		} else if err != nil || state == nil || retry.boundary != prior || retry.head != head {
			t.Fatalf("missing private proof: %v", err)
		}
		if base.source.projectBoundary.Load() != prior {
			t.Fatal("private proof leaked into resident source")
		}
	}
	put("a")
	check(first+1, first, false, false)
	saved := retry
	put("b")
	check(first+2, first+1, true, true)
	retry.left.work = 1
	check(first+2, first+1, false, true)
	retry = saved
	retry.boundary = prior.projectBoundaryAt(first)
	check(first+2, first, false, false)
	full := retry
	retry = saved
	check(first+2, first+1, false, false)
	if retry.left != full.left {
		t.Fatal("suffix used a fresh allowance")
	}
	p := incrementalSplitProject(t, f, projectSplitComplete)
	q := p
	q.Comments = []domain.Comment{{ID: p.Comments[0].ID, Body: "changed behind peer"}}
	tx := projectSplitTx(t, f)
	defer tx.Rollback()
	if err := f.writeProjectChildRows(ctx, tx, ws, &p, &q); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	check(first+3, first+2, false, true)
}
