package store

import (
	"errors"
	"strings"
	"testing"

	"flow/api/internal/idgen"
)

func TestProjectFullInstallBoundary(t *testing.T) {
	for _, mode := range []string{"pending", "pending-before", "epoch", "phase", "install", "disabled"} {
		t.Run(mode, func(t *testing.T) {
			f, writer, view, ws := completeProjectInsertFixture(t)
			ctx, id := WithPeerInstall(t.Context()), f.data.Workspace.ID
			before, applied, ok := view.residentStamp(ws)
			if !ok {
				t.Fatal("missing installed policy")
			}
			if err := pointProjectAdd(ContextWithActor(ctx, f.data.Viewer), writer, ws, "ci-project-05", "link-ci-project-05", nil); err != nil {
				t.Fatal(err)
			}
			exec := func(q string, args ...any) {
				t.Helper()
				if _, err := f.db.ExecContext(t.Context(), q, args...); err != nil {
					t.Fatal(err)
				}
			}
			var event string
			defer func() {
				if event != "" {
					exec("DELETE FROM record_journal_event_pending WHERE event_id=?", event)
				}
			}()
			pending := func() {
				event = idgen.New("event")
				exec("INSERT INTO record_journal_event_pending(tx_id,event_id,workspace_id) VALUES(?,?,?)", idgen.New("tx"), event, id)
			}
			switch mode {
			case "pending-before":
				pending()
			case "disabled":
				old := coldIncrementalDisabled.Swap(true)
				defer coldIncrementalDisabled.Store(old)
			}
			var ready bool
			var queries, boundaries int
			hook := func() {
				switch mode {
				case "pending":
					pending()
				case "phase":
					splitDetailCompactPhase(t, f, projectSplitCompact)
				case "epoch":
					exec("UPDATE workspace_authz_epochs SET epoch=epoch+1 WHERE workspace_id=?", id)
				}
				ready = true
			}
			old := residentReloadBeforeInstall.Swap(&hook)
			defer residentReloadBeforeInstall.Store(old)
			probe := WithSQLStatementObserver(ctx, func(q string) {
				if ready {
					queries++
					if strings.Contains(q, "record_journal_event_pending") && strings.Contains(q, "workspace_cache_revisions") {
						boundaries++
					}
				}
			})
			handled, err := view.reloadResidentWorkspaceOptimistic(probe, ws)
			residentReloadBeforeInstall.Store(nil)
			if !handled {
				t.Fatal("unexpected fallback")
			}
			if mode == "install" || mode == "disabled" {
				if err != nil || !view.InstalledWorkspaceCurrent(ctx, ws) {
					t.Fatalf("valid installation refused: %v", err)
				}
			} else {
				if !errors.Is(err, errResidentReloadRace) {
					t.Fatalf("accepted unsettled recovery: %v", err)
				}
				if after, head, ok := view.residentStamp(ws); !ok || after != before || head != applied {
					t.Fatal("failed final check changed the installation")
				}
			}
			if mode != "pending-before" && (queries != 1 || boundaries != 1) {
				t.Fatalf("final statements=%d, with compact boundary=%d", queries, boundaries)
			}
		})
	}
}

func TestProjectFullInstallPhaseChange(t *testing.T) {
	f, view, ws := coldIncrementalFixture(t)
	ctx, w := WithPeerInstall(t.Context()), f.data.Workspace
	enableProjectSplitWrites(t, f)
	tx := projectSplitTx(t, f)
	if err := tx.advanceProjectSplitState(ctx, w.ID, projectSplitState{phase: projectSplitDualWrite}, projectSplitState{phase: projectSplitBackfill}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := view.detectProjectSplitReads(ctx); err != nil {
		t.Fatal(err)
	}
	if handled, err := view.reloadResidentWorkspaceOptimistic(ctx, ws); !handled || err != nil {
		t.Fatalf("before compaction: handled=%t err=%v", handled, err)
	}
	before, err := view.retainMetadataLogicalSource(ctx, ws)
	if err != nil {
		t.Fatal(err)
	}
	defer before.Release()
	hook := func() {
		splitDetailCompactPhase(t, f, projectSplitCompact)
	}
	old := residentReloadBeforeInstall.Swap(&hook)
	defer residentReloadBeforeInstall.Store(old)
	if handled, err := view.reloadResidentWorkspaceOptimistic(ctx, ws); !handled || !errors.Is(err, errResidentReloadRace) {
		t.Fatalf("crossed compaction: handled=%t err=%v", handled, err)
	}
	after, err := view.retainMetadataLogicalSource(ctx, ws)
	if err != nil {
		t.Fatal(err)
	}
	defer after.Release()
	if after != before {
		t.Fatal("replaced the source without a compact boundary")
	}
}
