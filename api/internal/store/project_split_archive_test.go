package store

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func archiveSplitFixture(t *testing.T, complete bool) (scaleFixture, *SQLiteStore, domain.Bootstrap, time.Time, domain.Project) {
	t.Helper()
	f, _, ws, data, now := archiveProjectFixture(t, 2)
	ctx, id := t.Context(), f.data.Workspace.ID
	enableProjectSplitWrites(t, f)
	p := documentPointStoredProject(t, f, data.Projects[0].ID)
	p.Comments = []domain.Comment{{ID: "workspace", Body: "old-archive-comment"}}
	tx := projectSplitTx(t, f)
	journalScalePut(t, tx, ws, "projects", p.ID, p)
	if err := tx.advanceProjectSplitState(ctx, id, projectSplitState{phase: projectSplitDualWrite}, projectSplitState{phase: projectSplitBackfill}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	batch, err := f.backfillProjectSplit(ctx, ws, id, projectSplitBatchParents)
	if err != nil || batch.completed != 2 {
		t.Fatalf("backfill %+v: %v", batch, err)
	}
	splitDetailCompactPhase(t, f, projectSplitCompact)
	splitDetailCompactOne(t, f)
	if complete {
		splitDetailCompactOne(t, f)
		splitDetailCompactPhase(t, f, projectSplitComplete)
	}
	if !bytes.Contains(projectCompactData(t, f, p.ID), []byte(projectSplitCompactKey)) || bytes.Contains(projectCompactData(t, f, data.Projects[1].ID), []byte(projectSplitCompactKey)) != complete {
		t.Fatal("unexpected fixture compaction order")
	}
	return f, coldIncrementalReloadedView(t, f, ws), data, now, p
}

func TestProjectSplitArchiveBatch(t *testing.T) {
	f, view, snapshot, now, project := archiveSplitFixture(t, false)
	ws := f.data.Workspace.URLKey
	writes, pins := 0, 0
	locked := false
	ctx := WithSQLStatementObserver(t.Context(), func(q string) {
		if strings.HasPrefix(q, "SELECT epoch FROM workspace_authz_epochs") {
			locked = true
		}
		if locked && strings.HasPrefix(q, "SELECT phase,checkpoint FROM project_split_state") {
			pins++
		}
		if strings.HasPrefix(q, "UPDATE workspace_metadata_records SET data=") {
			writes++
			if !strings.Contains(q, "SUBSTR(") || strings.Contains(strings.ToLower(q), "json") {
				t.Error("whole-row archive conversion")
			}
		}
	})
	if err := view.ArchiveStaleProjects(ctx, ws, snapshot, now); err != nil {
		t.Fatal(err)
	}
	if writes != 2 || pins != 1 {
		t.Fatalf("writes=%d phase pins=%d", writes, pins)
	}
	for _, p := range snapshot.Projects {
		got := documentPointStoredProject(t, f, p.ID)
		if got.ArchivedAt == nil || !got.ArchivedAt.Equal(now) || !got.UpdatedAt.Equal(now) || len(got.Resources) == 0 {
			t.Fatal("invalid archived parent")
		}
	}
	if !bytes.Contains(projectCompactData(t, f, project.ID), []byte(projectSplitCompactKey)) {
		t.Fatal("compact marker lost")
	}
	// The pre-existing embedded suffix still agrees with its independent rows.
	splitDetailCompactOne(t, f)
	coldIncrementalReloadedView(t, f, ws)
}

func TestProjectSplitArchiveChildOnly(t *testing.T) {
	for _, timing := range []string{"before", "during"} {
		t.Run(timing, func(t *testing.T) {
			f, view, snapshot, now, p := archiveSplitFixture(t, true)
			ws := f.data.Workspace.URLKey
			changed := false
			change := func() {
				t.Helper()
				q := p
				q.Comments = []domain.Comment{{ID: "workspace", Body: "new-archive-comment"}}
				tx := projectSplitTx(t, f)
				if err := f.writeProjectChildRows(t.Context(), tx, ws, &p, &q); err != nil {
					t.Fatal(err)
				}
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
				changed = true
			}
			if timing == "before" {
				change()
			}
			ctx := WithSQLStatementObserver(t.Context(), func(q string) {
				if !changed && strings.HasPrefix(q, "SELECT generation FROM record_journal_mode") {
					change()
				}
			})
			events := 0
			var payload []byte
			view.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) {
				if e.Type == "settings.project_archive" {
					events++
					payload = bytes.Clone(e.Payload)
				}
			})
			if err := view.ArchiveStaleProjects(ctx, ws, snapshot, now); err != nil {
				t.Fatal(err)
			}
			if !changed || events != 1 || !bytes.Contains(payload, []byte("new-archive-comment")) || bytes.Contains(payload, []byte("old-archive-comment")) {
				t.Fatalf("changed=%t events=%d stale archive aggregate", changed, events)
			}
		})
	}
}

// The checkpoint can change without a new metadata stamp. A formerly
// embedded suffix must never be accepted at or before the new checkpoint.
func TestProjectSplitArchiveCheckpoint(t *testing.T) {
	f, view, snapshot, now, _ := archiveSplitFixture(t, false)
	w := f.data.Workspace
	advanced, events := false, 0
	before := make(map[string][]byte)
	for _, p := range snapshot.Projects {
		before[p.ID] = projectCompactData(t, f, p.ID)
	}
	view.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) {
		if e.Type == "settings.project_archive" {
			events++
		}
	})
	ctx := WithSQLStatementObserver(t.Context(), func(q string) {
		if advanced || !strings.HasPrefix(q, "SELECT generation FROM record_journal_mode") {
			return
		}
		if _, err := f.db.ExecContext(t.Context(), "UPDATE project_split_state SET checkpoint=? WHERE workspace_id=?", snapshot.Projects[1].ID, w.ID); err != nil {
			t.Fatal(err)
		}
		advanced = true
	})
	if err := view.ArchiveStaleProjects(ctx, w.URLKey, snapshot, now); err == nil || !advanced || events != 0 {
		t.Fatalf("checkpoint moved=%t events=%d err=%v", advanced, events, err)
	}
	for id, raw := range before {
		if !bytes.Equal(projectCompactData(t, f, id), raw) {
			t.Fatal("partial batch committed")
		}
	}
}

// The entire suffix is already compact. Only the phase changes, so all
// project version checks continue to pass. The first attempt must restart.
func TestProjectSplitArchivePhase(t *testing.T) {
	f, view, snapshot, now, _ := archiveSplitFixture(t, false)
	splitDetailCompactOne(t, f)
	attempts, events := 0, 0
	view.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) {
		if e.Type == "settings.project_archive" {
			events++
		}
	})
	ctx := WithSQLStatementObserver(t.Context(), func(q string) {
		if !strings.HasPrefix(q, "SELECT generation FROM record_journal_mode") {
			return
		}
		attempts++
		if attempts == 1 {
			splitDetailCompactPhase(t, f, projectSplitComplete)
		}
	})
	if err := view.ArchiveStaleProjects(ctx, f.data.Workspace.URLKey, snapshot, now); err != nil || attempts != 2 || events != 1 {
		t.Fatalf("attempts=%d events=%d err=%v", attempts, events, err)
	}
}
