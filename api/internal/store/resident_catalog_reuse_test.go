package store

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

func TestResidentCatalogCompactReuse(t *testing.T) {
	f, _, view, ws := completeProjectInsertFixture(t)
	ctx := t.Context()
	source, err := view.retainMetadataLogicalSource(ctx, ws)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Release()
	state := source.fenceState.Load()
	if state == nil || state.projectPhase != projectSplitComplete || source.projectBoundary.Load() == nil {
		t.Fatal("missing complete baseline")
	}
	var count int64
	if err := f.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM workspace_states").Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Skip("needs an isolated single-workspace database")
	}
	initialHead := state.journal.head
	for _, mode := range []string{"clean", "issue only", "issue again", "child only"} {
		switch mode {
		case "issue only", "issue again":
			// Each refresh fits the original window. Together they do not.
			for i := range projectJournalWindow/2 + 1 {
				tx := projectSplitTx(t, f)
				item := domain.Comment{ID: "other", Body: mode + strconv.Itoa(i)}
				if err := writeContentRecord(ctx, tx, ws, "comment", "issue", item); err != nil {
					t.Fatal(err)
				}
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
			}
		case "child only":
			p := incrementalSplitProject(t, f, projectSplitComplete)
			next := p
			next.Comments = []domain.Comment{{ID: p.Comments[0].ID, Body: "changed child"}}
			tx := projectSplitTx(t, f)
			if err := f.writeProjectChildRows(ctx, tx, ws, &p, &next); err != nil {
				t.Fatal(err)
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
		}
		locked, audits := 0, 0
		observe := WithSQLStatementObserver(ctx, func(q string) {
			if strings.Contains(q, residentBackfillAuditProbe) {
				audits++
			}
			if locked != 0 {
				locked++
				if view.writeMu.TryLock() {
					view.writeMu.Unlock()
					t.Error("unlocked final probe")
				}
				if !strings.Contains(q, "record_journal_event_pending") {
					t.Error("expected one final boundary probe under writeMu")
				}
			}
		})
		err := view.loadResidentWorkspaces(observe, func(ctx context.Context) error {
			locked = 1
			return view.writeMu.LockContext(ctx)
		})
		if err != nil {
			t.Fatalf("%s: %v", mode, err)
		}
		current, err := view.retainMetadataLogicalSource(ctx, ws)
		if err != nil {
			t.Fatal(err)
		}
		reuse := mode != "child only"
		fence := current.fenceState.Load()
		current.Release()
		if (current == source) != reuse || reuse && (locked != 2 || fence != state) ||
			audits != 1 || view.metadataResidency.work.used != 0 {
			t.Fatalf("%s: reused=%t locked probes=%d audits=%d remaining=%d", mode, current == source, locked-1, audits, view.metadataResidency.work.used)
		}
		if mode == "issue again" && (state.journal.head != initialHead || source.projectBoundary.Load().journal.head-initialHead <= projectJournalWindow) {
			t.Fatal("independent project head did not advance across windows or changed the record fence")
		}
		if peer, err := view.WorkspacePeerState(ctx, ws); err != nil || !peer.Current {
			t.Fatalf("%s: stale peer after admission: %v", mode, err)
		}
		coldIncrementalAssertExact(t, f, view, ws, mode)
	}
}

func TestResidentCatalogCompactProof(t *testing.T) {
	f, _, ws := summaryCompactFixture(t)
	ctx, id := t.Context(), f.data.Workspace.ID
	view := coldIncrementalReloadedView(t, f, ws)
	base, release, err := view.captureCatalogBase(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	source, err := view.retainMetadataLogicalSource(ctx, ws)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Release()
	key := coldLabelCacheKey{view.metadataResidency, ws}
	known, ok := knownColdPublication(key)
	if !ok {
		t.Fatal("missing known publication")
	}
	defer known.source.Release()
	for _, mode := range []string{"clean", "startup", "multi", "old source", "private", "pending", "epoch", "phase", "generation", "generation case", "moved comment"} {
		t.Run(mode, func(t *testing.T) {
			tx := projectSplitTx(t, f)
			defer tx.Rollback()
			exec := func(query string, args ...any) {
				t.Helper()
				if _, err := tx.ExecContext(ctx, query, args...); err != nil {
					t.Fatal(err)
				}
			}
			snapshot, count := base, int64(1)
			switch mode {
			case "startup":
				snapshot = nil
			case "multi":
				count++
			case "old source":
				clone, err := cloneMetadataLogicalSnapshot(ctx, source)
				if err != nil {
					t.Fatal(err)
				}
				defer clone.Release()
				base.logical[ws] = clone
				defer func() { base.logical[ws] = source }()
			case "private":
				swap := func(k coldPublishKnown) {
					coldPublishKnownMu.Lock()
					coldPublishKnownStates[key] = k
					coldPublishKnownMu.Unlock()
				}
				private := known
				private.buildOnly = true
				swap(private)
				defer swap(known)
			case "pending":
				exec("INSERT INTO record_journal_event_pending(tx_id,event_id,workspace_id) VALUES(?,?,?)", idgen.New("tx"), idgen.New("event"), id)
			case "epoch":
				exec("UPDATE workspace_authz_epochs SET epoch=epoch+1 WHERE workspace_id=?", id)
			case "phase":
				exec("UPDATE project_split_state SET phase=?,checkpoint='' WHERE workspace_id=?", projectSplitComplete, id)
			case "generation":
				exec("UPDATE record_journal_mode SET generation=? WHERE id=1", idgen.New("gen"))
			case "generation case":
				changed := strings.ToUpper(known.state.generation)
				if changed == known.state.generation {
					changed = strings.ToLower(known.state.generation)
				}
				if changed == known.state.generation {
					t.Fatal("fixture needs a case-sensitive generation")
				}
				exec("UPDATE record_journal_mode SET generation=? WHERE id=1", changed)
			case "moved comment":
				exec("UPDATE workspace_content_records SET resource_id=? WHERE workspace_key=? AND kind=? AND resource_id=? AND id=?",
					"ci-project-11", ws, projectCommentKind, summaryProjectID, "summary-comment")
			}
			reuse, proof, err := view.catalogProjectSource(ctx, tx, snapshot, count, ws, source.Stamp(), source)
			want := mode == "clean"
			if err != nil || reuse != want || (proof != nil) != want {
				t.Fatalf("reuse=%t proof=%t err=%v", reuse, proof != nil, err)
			}
		})
	}
}

func TestResidentCatalogCompactInstallRace(t *testing.T) {
	f, _, view, ws := completeProjectInsertFixture(t)
	ctx, id := t.Context(), f.data.Workspace.ID
	var count int
	if err := f.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM workspace_states").Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Skip("needs an isolated single-workspace database")
	}
	initial, head, ok := view.residentStamp(ws)
	if !ok {
		t.Fatal("missing installed stamp")
	}
	event := idgen.New("event")
	err := view.loadResidentWorkspaces(ctx, func(ctx context.Context) error {
		if _, err := f.db.ExecContext(ctx, "INSERT INTO record_journal_event_pending(tx_id,event_id,workspace_id) VALUES(?,?,?)", idgen.New("tx"), event, id); err != nil {
			t.Fatal(err)
		}
		deferCleanup := context.WithoutCancel(ctx)
		t.Cleanup(func() {
			if _, err := f.db.ExecContext(deferCleanup, "DELETE FROM record_journal_event_pending WHERE event_id=?", event); err != nil {
				t.Error(err)
			}
		})
		return view.writeMu.LockContext(ctx)
	})
	if !errors.Is(err, errResidentReloadRace) {
		t.Fatalf("late pending event accepted: %v", err)
	}
	if stamp, applied, ok := view.residentStamp(ws); !ok || stamp != initial || applied != head || view.metadataResidency.work.used != 0 {
		t.Fatal("failed installation changed the policy or leaked work")
	}
}
