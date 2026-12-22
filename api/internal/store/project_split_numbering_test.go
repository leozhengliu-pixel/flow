package store

import (
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"flow/api/internal/idgen"
)

func TestProjectSplitPeerNumbering(t *testing.T) {
	f, writer, workspace := summaryCompactFixture(t)
	view := coldIncrementalReloadedView(t, f, workspace)
	ctx, id := t.Context(), f.data.Workspace.ID
	initial, head, ok := view.residentStamp(workspace)
	if !ok {
		t.Fatal("missing resident stamp")
	}
	base, reason := view.captureColdPublishBase(ctx, workspace)
	if base == nil {
		t.Fatal(reason)
	}
	defer base.release()
	if !base.exactProjectBase() || base.state.journal.head != head {
		t.Fatal("missing compact baseline")
	}
	// Keep the durable marker, suppress only this writer's post-commit
	// numbering. SQLite has already assigned its sequence in the commit.
	f.db.commitHooks.Store(&commitHooks{afterCommit: func(tx *sqlTx) { tx.sequencing = nil }})
	defer f.db.commitHooks.Store(nil)
	if err := editSummary(summaryEditContext(ctx, f.data.Viewer), writer, workspace, "waiting for numbering", nil); err != nil {
		t.Fatal(err)
	}
	f.db.commitHooks.Store(nil)
	if f.dialect != "sqlite" {
		var trace WorkspaceReloadTrace
		err := view.ReloadWorkspace(WithWorkspaceReloadTrace(WithPeerInstall(ctx), &trace), workspace)
		if !errors.Is(err, errResidentReloadRace) || trace.DeltaAttempts != 3 || trace.DeltaRaces != 3 || trace.RaceNumbering != 3 || trace.FullAttempts != 0 {
			t.Fatalf("unsettled peer reload: %+v %v", trace, err)
		}
		if err := view.tryReloadKnownPublication(ctx, workspace, false); !errors.Is(err, errColdPublishInexact) {
			t.Fatalf("ordinary reload: %v", err)
		}
		var w WorkspaceReloadTrace
		err = view.refreshCoordinatedSource(WithWorkspaceReloadTrace(WithPeerInstall(ctx), &w), workspace)
		if !errors.Is(err, errResidentReloadRace) || !errors.Is(err, errMutationCopyStale) || w.FullAttempts != 0 || w.DeltaAttempts != 2 || w.DeltaRaces != 2 {
			t.Fatalf("writer must use its own retry limit without recovery: %+v %v", w, err)
		}
		if stamp, applied, ok := view.residentStamp(workspace); !ok || stamp != initial || applied != head {
			t.Fatal("unsettled reload advanced the policy")
		}
		current, err := view.retainMetadataLogicalSource(ctx, workspace)
		if err != nil {
			t.Fatal(err)
		}
		current.Release()
		if current != base.source {
			t.Fatal("unsettled reload replaced the logical image")
		}

		tx, err := f.db.BeginTx(ctx, metadataReadOptions(f.dialect))
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		stamp, err := readMetadataStamp(ctx, tx, workspace)
		if err != nil || stamp.revision <= initial.revision {
			t.Fatalf("expected committed change: %v %v", stamp, err)
		}
		if err := f.db.sequenceWorkspaceEvents(ctx, id, nil); err != nil {
			t.Fatal(err)
		}
		// The connection that numbered the transaction also removed the
		// marker. The old snapshot must still see both unnumbered and queued.
		base.boundedCatchUp = true
		if _, err := view.readColdPublishStateWithStamp(ctx, tx, workspace, stamp, nil, base); !errors.Is(err, errResidentReloadRace) {
			t.Fatalf("mixed numbering snapshots: %v", err)
		}
		if err := tx.Rollback(); err != nil {
			t.Fatal(err)
		}
	}
	var settled WorkspaceReloadTrace
	if err := view.ReloadWorkspace(WithWorkspaceReloadTrace(WithPeerInstall(ctx), &settled), workspace); err != nil || settled.FullAttempts != 0 || settled.DeltaAttempts != 1 {
		t.Fatalf("settled peer reload: %+v %v", settled, err)
	}
	coldIncrementalAssertExact(t, f, view, workspace, "peer after numbering")
}

func TestProjectSplitPeerNumberingEvidence(t *testing.T) {
	f, _, workspace := summaryCompactFixture(t)
	view := coldIncrementalReloadedView(t, f, workspace)
	ctx, id := t.Context(), f.data.Workspace.ID
	base, reason := view.captureColdPublishBase(ctx, workspace)
	if base == nil {
		t.Fatal(reason)
	}
	defer base.release()
	if !base.exactProjectBase() {
		t.Fatal("missing compact baseline")
	}
	before := base.state
	start := before.journal.head
	p := incrementalSplitProject(t, f, projectSplitCompact)
	p.Summary = "numbered"
	writeIncrementalSplitProject(t, f, p)
	tx := projectSplitTx(t, f)
	defer tx.Rollback()
	stamp, err := readMetadataStamp(ctx, tx, workspace)
	if err != nil || stamp.revision <= before.stamp.revision {
		t.Fatalf("changed revision: %v %v", stamp, err)
	}
	after := &coldPublishState{workspace: workspace, stamp: stamp, generation: before.generation, projectPhase: before.projectPhase}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := tx.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	check := func(label string, want bool) {
		t.Helper()
		got, err := base.projectNumberingPending(ctx, tx, after)
		if got != want || err != nil {
			t.Fatalf("%s: waiting=%t want=%t err=%v", label, got, want, err)
		}
	}
	var numbered string
	if err := tx.QueryRowContext(ctx, "SELECT id FROM record_journal WHERE workspace_id=? AND seq=?", id, start+1).Scan(&numbered); err != nil {
		t.Fatal(err)
	}
	check("already settled", false)
	insert := func(marker string, seq any) {
		exec(`INSERT INTO record_journal(id,workspace_id,seq,authz_epoch,payload,created_at)
			SELECT ?,workspace_id,?,authz_epoch,payload,created_at FROM record_journal WHERE id=?`, marker, seq, numbered)
	}
	queue := func(wid, marker string) {
		exec("INSERT INTO domain_event_sequencing(workspace_id,event_id,created_ms) VALUES(?,?,?)", wid, marker, time.Now().UnixMilli())
	}
	marker, second := idgen.New("rj"), idgen.New("rj")
	insert(marker, nil)
	check("no marker", false)
	queue(id+"-other", marker)
	check("wrong workspace", false)
	queue(id, marker)
	check("queued", true)
	base.boundedCatchUp = true
	want := errResidentReloadRace
	if tx.dialect == "sqlite" {
		want = errColdPublishInexact
	}
	if _, err := view.readColdPublishStateWithStamp(ctx, tx, workspace, stamp, nil, base); !errors.Is(err, want) {
		t.Fatalf("numbering in %s: %v", tx.dialect, err)
	}
	insert(second, nil)
	check("partially queued", false)
	queue(id, second)
	check("both queued", true)
	after.generation = "other"
	check("generation", false)
	after.generation = before.generation
	after.projectPhase++
	check("phase", false)
	after.projectPhase--
	after.stamp = before.stamp
	check("same revision", false)
	after.stamp = stamp
	exec("INSERT INTO record_journal_event_pending(tx_id,event_id,workspace_id) VALUES('old',?,?)", marker, id)
	check("uncovered event", false)
	exec("DELETE FROM record_journal_event_pending WHERE event_id=?", marker)
	exec("INSERT INTO record_journal_coverage(workspace_key,phase,last_field,last_key) VALUES(?,0,'','')", workspace)
	check("coverage", false)
	exec("DELETE FROM record_journal_coverage WHERE workspace_key=?", workspace)
	setHead := func(head, floor int64) {
		exec("UPDATE workspace_record_journal_heads SET head=?,pruned=? WHERE workspace_id=?", head, floor, id)
	}
	setHead(start+1, start+1)
	check("pruned", false)
	setHead(start+1, -1)
	check("negative floor", false)
	setHead(start-1, 0)
	check("regressed head", false)
	setHead(start, 0)
	check("past head", false)
	setHead(start+2, 0)
	check("gap", false)
	insert(idgen.New("rj"), start+1)
	check("duplicate concealing gap", false)
	exec("DELETE FROM workspace_record_journal_heads WHERE workspace_id=?", id)
	check("missing head", false)
}

func TestProjectSplitHistoryNumbering(t *testing.T) {
	f, writer, view, ws := completeProjectInsertFixture(t)
	ctx, id := t.Context(), f.data.Workspace.ID
	known, ok := knownColdPublication(coldLabelCacheKey{view.metadataResidency, ws})
	if !ok {
		t.Fatal("missing original directory")
	}
	defer known.source.Release()
	old := known.state
	prev := known.source.projectBoundary.Load()
	if prev == nil || old.journal == nil || prev.journal == nil || prev.journal.head != old.journal.head {
		t.Fatal("missing independent starting boundary")
	}
	f.db.commitHooks.Store(&commitHooks{afterCommit: func(tx *sqlTx) { tx.sequencing = nil }})
	defer f.db.commitHooks.Store(nil)
	if err := pointProjectAdd(ContextWithActor(ctx, f.data.Viewer), writer, ws, "ci-project-05", "link-ci-project-05", nil); err != nil {
		t.Fatal(err)
	}
	f.db.commitHooks.Store(nil)
	known.source.behind.Store(true)
	if f.dialect == "sqlite" {
		// SQLite normally numbers synchronously. Exercise only the proof in
		// a private transaction, rolling back the synthetic marker.
		tx := projectSplitTx(t, f)
		defer tx.Rollback()
		stamp, err := readMetadataStamp(ctx, tx, ws)
		if err != nil || stamp.revision <= old.stamp.revision {
			t.Fatal("missing new stamp", err)
		}
		after := &coldPublishState{workspace: ws, stamp: stamp, generation: old.generation, projectPhase: old.projectPhase}
		base := &coldPublishBase{workspace: ws, state: old, source: known.source, projectHistory: true, boundedCatchUp: true}
		marker := idgen.New("rj")
		if _, err := tx.ExecContext(ctx, `INSERT INTO record_journal(id,workspace_id,seq,authz_epoch,payload,created_at)
			SELECT ?,workspace_id,NULL,authz_epoch,payload,created_at FROM record_journal WHERE workspace_id=? AND seq>?
			ORDER BY seq LIMIT 1`, marker, id, old.journal.head); err != nil {
			t.Fatal(err)
		}
		check := func(name string, want bool) {
			t.Helper()
			got, err := base.projectNumberingPending(ctx, tx, after)
			if got != want || err != nil {
				t.Fatalf("%s: pending=%t want=%t err=%v", name, got, want, err)
			}
		}
		check("missing queue", false)
		if _, err := tx.ExecContext(ctx, "INSERT INTO domain_event_sequencing(workspace_id,event_id,created_ms) VALUES(?,?,?)", id, marker, time.Now().UnixMilli()); err != nil {
			t.Fatal(err)
		}
		check("queued history", true)
		base.projectHistory = false
		check("ordinary", false)
		base.projectHistory, base.peerPolicy = true, true
		check("peer", false)
		base.peerPolicy = false
		known.source.projectBoundary.Store(nil)
		check("unbound", false)
		future := prev.projectBoundaryAt(prev.journal.head + 100)
		known.source.projectBoundary.Store(future)
		check("regressed head", false)
		future = prev.projectBoundaryAt(prev.journal.head)
		future.journal.epoch += 100
		known.source.projectBoundary.Store(future)
		check("regressed epoch", false)
		known.source.projectBoundary.Store(prev)
		if _, err := tx.ExecContext(ctx, "UPDATE workspace_record_journal_heads SET pruned=head WHERE workspace_id=?", id); err != nil {
			t.Fatal(err)
		}
		check("pruned", false)
		if err := tx.Rollback(); err != nil {
			t.Fatal(err)
		}
	} else {
		// The same directory can lose its current status after selection
		// but before the snapshot discovers a still unnumbered commit.
		for _, peer := range []bool{false, true} {
			known.source.behind.Store(false)
			flipped := false
			var raced WorkspaceReloadTrace
			probe := WithSQLStatementArgsObserverForTesting(WithWorkspaceReloadTrace(ctx, &raced), func(query string, _ []any) {
				if !flipped && strings.Contains(query, "SELECT field,version,0,0 FROM metadata_field_versions") {
					flipped = known.source.behind.CompareAndSwap(false, true)
				}
			})
			attempts := 2
			if peer {
				attempts = 3
				probe = WithPeerInstall(probe)
			}
			err := view.reloadPublicationInSlot(probe, ws, !peer, peer)
			if !flipped || !errors.Is(err, errResidentReloadRace) || raced.FullAttempts != 0 || raced.RaceNumbering != attempts || raced.DeltaAttempts != attempts {
				t.Fatalf("peer=%v flip=%v err=%v trace=%+v", peer, flipped, err, raced)
			}
			if got, head, ok := view.residentStamp(ws); !ok || got != old.stamp || head != old.journal.head {
				t.Fatal("published pending invalidation")
			}
		}
		var trace WorkspaceReloadTrace
		err := view.refreshCoordinatedSource(WithWorkspaceReloadTrace(ctx, &trace), ws)
		if !errors.Is(err, errResidentReloadRace) || trace.RaceNumbering != 2 || trace.FullAttempts != 0 || trace.DeltaAttempts != 2 {
			t.Fatalf("unsettled history entered recovery: %+v %v", trace, err)
		}
		if got, head, ok := view.residentStamp(ws); !ok || got != old.stamp || head != old.journal.head {
			t.Fatal("advanced before numbering")
		}
		var peerTrace WorkspaceReloadTrace
		err = view.ReloadWorkspace(WithWorkspaceReloadTrace(WithPeerInstall(ctx), &peerTrace), ws)
		if !errors.Is(err, errResidentReloadRace) || peerTrace.RaceNumbering != 3 || peerTrace.FullAttempts != 0 || peerTrace.DeltaAttempts != 3 {
			t.Fatalf("unsettled peer history: %+v %v", peerTrace, err)
		}
		if got, head, ok := view.residentStamp(ws); !ok || got != old.stamp || head != old.journal.head {
			t.Fatal("peer published before numbering")
		}
		if err := f.db.sequenceWorkspaceEvents(ctx, id, nil); err != nil {
			t.Fatal(err)
		}
	}
	var trace WorkspaceReloadTrace
	if err := view.refreshCoordinatedSource(WithWorkspaceReloadTrace(ctx, &trace), ws); err != nil || trace.FullAttempts != 0 || trace.DeltaAttempts != 1 {
		t.Fatalf("settled history: %+v %v", trace, err)
	}
	coldIncrementalAssertExact(t, f, view, ws, "writer after numbering")
}

func TestProjectSplitPeerPolicyNumbering(t *testing.T) {
	f, _, peer, ws := completeProjectInsertFixture(t)
	ctx, id := t.Context(), f.data.Workspace.ID
	base, reason := peer.captureColdPublishBase(ctx, ws)
	if base == nil {
		t.Fatal(reason)
	}
	defer base.release()
	prior := base.source.projectBoundary.Load()
	if !base.exactProjectBase() || prior == nil || prior.journal == nil {
		t.Fatal("missing compact baseline")
	}
	var retry projectPeerRetry
	old := coldPublishBase{workspace: ws, source: base.source, state: prior, peerPolicy: true, peerRetry: &retry}
	head := prior.journal.head
	tx := projectSplitTx(t, f)
	defer tx.Rollback()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := tx.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	check := func(label string, want error) {
		t.Helper()
		state, err := old.nextProjectBoundary(ctx, tx, head, peer)
		if state != nil || !errors.Is(err, want) {
			t.Fatalf("%s: expected %v, got %v", label, want, err)
		}
		if base.source.projectBoundary.Load() != prior || retry != (projectPeerRetry{}) {
			t.Fatalf("%s: changed peer boundary", label)
		}
	}
	marker := idgen.New("rj")
	exec("INSERT INTO record_journal(id,workspace_id,seq,authz_epoch,payload,created_at) VALUES(?,?,NULL,?,?,?)", marker, id, strconv.FormatInt(prior.journal.epoch, 10), []byte("{}"), time.Now().UTC().Format(time.RFC3339Nano))
	check("missing queue", errColdPublishInexact)
	exec("INSERT INTO domain_event_sequencing(workspace_id,event_id,created_ms) VALUES(?,?,?)", id, marker, time.Now().UnixMilli())
	old.peerRetry = nil
	check("ordinary boundary", errColdPublishInexact)
	old.peerRetry = &retry
	check("numbering", errResidentReloadRace)
	exec("INSERT INTO record_journal_event_pending(tx_id,event_id,workspace_id) VALUES('other',?,?)", marker, id)
	check("pending events", errColdPublishInexact)
}
