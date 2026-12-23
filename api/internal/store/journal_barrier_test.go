package store

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

// Exercise both the compact SQLite journal and explicit multi-event mappings
// with the real write/commit/numbering paths.
func commitBarrierEvents(t *testing.T, f scaleFixture, actor domain.User, kinds ...string) []string {
	t.Helper()
	ctx := ContextWithActor(t.Context(), actor)
	tx, err := f.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	var ids []string
	for _, kind := range kinds {
		row := domainEventRow{
			ID: idgen.New("barrier-"), Type: kind, AggregateID: "barrier-project",
			WorkspaceKey: f.data.Workspace.URLKey, WorkspaceID: f.data.Workspace.ID,
			Payload: []byte(`{}`), CreatedAt: formatStoredTime(time.Now()),
		}
		if _, err := insertDomainEvent(ctx, tx, row); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, row.ID)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return ids
}

func TestJournalBarrierEventIdentity(t *testing.T) {
	f := journalScaleDatabase(t)
	ws, id, viewer := f.data.Workspace.URLKey, f.data.Workspace.ID, f.data.Viewer
	first := commitBarrierEvents(t, f, viewer, "project.updated")[0]
	pair := commitBarrierEvents(t, f, viewer, "project.updated", "project.updated")
	commitBarrierEvents(t, f, viewer, "project.updated")
	head := scaleHead(t, f)
	epoch, err := f.AuthzEpoch(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	generation, _, ok := strings.Cut(epoch, ":")
	if !ok || generation == "" {
		t.Fatal("missing epoch generation")
	}
	var previous JournalBarrier
	for i, event := range []string{first, pair[0], pair[1]} {
		seq, err := f.RecordJournalEventSeq(t.Context(), event)
		if err != nil || seq == head {
			t.Fatalf("expected older mapped event, seq=%s head=%s err=%v", seq, head, err)
		}
		var count int
		ctx := WithSQLStatementObserver(t.Context(), func(q string) {
			count++
			if !strings.HasPrefix(q, "SELECT ") || strings.Contains(q, "FOR UPDATE") || strings.Contains(q, "FOR SHARE") {
				t.Errorf("barrier should only read one live snapshot")
			}
		})
		got, err := f.ReadJournalBarrier(ctx, ws, id, viewer.ID, event)
		want := JournalBarrier{WorkspaceID: id, UserID: viewer.ID, AuthzEpoch: epoch, Generation: generation, Head: seq}
		if count != 1 || err != nil || got != want {
			t.Fatalf("event %d: got %+v want %+v statements=%d err=%v", i, got, want, count, err)
		}
		if i == 1 && got == previous || i == 2 && got != previous {
			t.Fatalf("wrong transaction grouping at event %d", i)
		}
		previous = got
	}
	if _, err := f.PruneRecordJournal(t.Context(), id, time.Now().Add(time.Hour), 0); err != nil {
		t.Fatal(err)
	}
	for _, event := range []string{first, pair[0], pair[1]} {
		if got, err := f.ReadJournalBarrier(t.Context(), ws, id, viewer.ID, event); !errors.Is(err, ErrRecordJournalUnavailable) || got != (JournalBarrier{}) {
			t.Fatalf("pruned event yielded %+v, %v", got, err)
		}
	}
}

func TestJournalBarrierRefusals(t *testing.T) {
	f := journalScaleDatabase(t)
	ws, id, viewer := f.data.Workspace.URLKey, f.data.Workspace.ID, f.data.Viewer
	event := commitBarrierEvents(t, f, viewer, "project.updated", "project.updated")[0]
	other := commitBarrierEvents(t, f, domain.User{ID: "other-actor"}, "project.updated")[0]
	anonymous := commitBarrierEvents(t, f, domain.User{}, "project.updated")[0]
	unsupported := commitBarrierEvents(t, f, viewer, "integration.connected")[0]
	refuse := func(t *testing.T, ws, id, actor, event string) {
		t.Helper()
		got, err := f.ReadJournalBarrier(t.Context(), ws, id, actor, event)
		if !errors.Is(err, ErrRecordJournalUnavailable) || got != (JournalBarrier{}) {
			t.Fatalf("invalid proof yielded %+v, %v", got, err)
		}
	}
	for _, tc := range []struct{ name, workspace, workspaceID, user, event string }{
		{"workspace-key", ws + "x", id, viewer.ID, event},
		{"workspace-id", ws, id + "x", viewer.ID, event},
		{"workspace-case", strings.ToUpper(ws), id, viewer.ID, event},
		{"user", ws, id, "other-actor", event},
		{"event-actor", ws, id, viewer.ID, other},
		{"actor-missing", ws, id, viewer.ID, anonymous},
		{"external", ws, id, viewer.ID, unsupported},
		{"event-case", ws, id, viewer.ID, strings.ToUpper(event)},
		{"event-nul", ws, id, viewer.ID, event + "\x00"},
		{"event-missing", ws, id, viewer.ID, event + "x"},
		{"event-empty", ws, id, viewer.ID, ""},
	} {
		t.Run(tc.name, func(t *testing.T) { refuse(t, tc.workspace, tc.workspaceID, tc.user, tc.event) })
	}
	t.Run("other-workspace", func(t *testing.T) {
		another, err := f.CreateWorkspace(ContextWithActor(t.Context(), viewer), "Other workspace", idgen.New("barrier-"), "us")
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := f.DeleteWorkspace(t.Context(), another.Workspace.URLKey); err != nil {
				t.Error(err)
			}
		}()
		refuse(t, another.Workspace.URLKey, another.Workspace.ID, viewer.ID, event)
	})
	t.Run("canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if got, err := f.ReadJournalBarrier(ctx, ws, id, viewer.ID, event); !errors.Is(err, context.Canceled) || got != (JournalBarrier{}) {
			t.Fatalf("canceled read returned %+v, %v", got, err)
		}
	})
	t.Run("epoch-changed", func(t *testing.T) {
		current := commitBarrierEvents(t, f, viewer, "project.updated")[0]
		if _, err := f.ReadJournalBarrier(t.Context(), ws, id, viewer.ID, current); err != nil {
			t.Fatal(err)
		}
		if _, err := f.db.ExecContext(t.Context(), `UPDATE workspace_memberships SET role='admin' WHERE workspace_id=? AND user_id=?`, id, viewer.ID); err != nil {
			t.Fatal(err)
		}
		refuse(t, ws, id, viewer.ID, current)
	})
}

func TestJournalBarrierMapping(t *testing.T) {
	f := journalScaleDatabase(t)
	ws, id, viewer := f.data.Workspace.URLKey, f.data.Workspace.ID, f.data.Viewer
	event := commitBarrierEvents(t, f, viewer, "project.updated", "project.updated")[0]
	cursor, err := f.ReadJournalBarrier(t.Context(), ws, id, viewer.ID, event)
	if err != nil {
		t.Fatal(err)
	}
	var txID string
	if err := f.db.QueryRowContext(t.Context(), `SELECT journal_id FROM record_journal_events WHERE event_id=?`, event).Scan(&txID); err != nil {
		t.Fatal(err)
	}
	// Change only this fixture's evidence, leaving a positive workspace head.
	// A head read, or a lookup using an older pinned snapshot, would pass.
	write := func(q string, args ...any) {
		t.Helper()
		result, err := f.db.DB.ExecContext(t.Context(), rewriteSQL(q, f.dialect), args...)
		if err != nil {
			t.Fatal(err)
		}
		if n, err := result.RowsAffected(); err != nil || n != 1 {
			t.Fatalf("changed rows=%d err=%v", n, err)
		}
	}
	refuse := func() {
		t.Helper()
		if got, err := f.ReadJournalBarrier(t.Context(), ws, id, viewer.ID, event); !errors.Is(err, ErrRecordJournalUnavailable) || got != (JournalBarrier{}) {
			t.Fatalf("expected no barrier, got %+v, %v", got, err)
		}
	}
	write(`UPDATE record_journal SET seq=NULL WHERE workspace_id=? AND id=?`, id, txID)
	refuse()
	write(`UPDATE record_journal SET seq=? WHERE workspace_id=? AND id=?`, cursor.Head, id, txID)
	write(`UPDATE record_journal SET authz_epoch=? WHERE workspace_id=? AND id=?`, "old-generation:0", id, txID)
	refuse()
	write(`UPDATE record_journal SET authz_epoch=? WHERE workspace_id=? AND id=?`, cursor.AuthzEpoch, id, txID)
	if got, err := f.ReadJournalBarrier(t.Context(), ws, id, viewer.ID, event); err != nil || got != cursor {
		t.Fatalf("restored evidence returned %+v, %v", got, err)
	}
	write(`DELETE FROM record_journal_events WHERE event_id=? AND workspace_id=?`, event, id)
	refuse()
}
