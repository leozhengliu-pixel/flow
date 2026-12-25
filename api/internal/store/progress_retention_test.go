package store

import (
	"context"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestProjectProgressAfterEarlierRetention(t *testing.T) {
	const project = "p21-project"
	f, issue := scaleIssuePersistenceFixture(t, []domain.Project{{ID: project, Name: "Selected"}}, nil)
	ctx, ws, id := t.Context(), f.data.Workspace.URLKey, f.data.Workspace.ID
	view := scaleIssuePersistenceView(t, f, true, false)
	scaleIssuePersistenceUpdate(t, view, ws, issue, true)
	source := scaleHead(t, f)
	tx := beginFenceTx(t, f.SQLiteStore)
	scaleEvent(t, f, tx, []byte("{}"))
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if scaleHead(t, f) == source {
		t.Fatal("expected a later head to retain")
	}
	if n, err := pruneEarlierJournal(ctx, f.SQLiteStore, id, time.Now().Add(time.Hour), 0); err != nil || n == 0 {
		t.Fatalf("pruned %d transactions: %v", n, err)
	}
	job := claimProjectProgressFixture(t, view, ws)
	if _, err := f.RecordJournalEventSeq(ctx, job.Subject); err == nil {
		t.Fatal("source mapping survived retention")
	}
	if err := view.RunProjectProgressJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	saved := documentPointStoredProject(t, f, project)
	if n := len(saved.ProgressHistory); n == 0 || saved.ProgressHistory[n-1].CompletedEstimate != 7 {
		t.Fatal("missing completed estimate after retention")
	}
	var remaining int
	if err := f.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM post_commit_jobs WHERE id=?", job.ID).Scan(&remaining); err != nil || remaining != 0 {
		t.Fatalf("remaining jobs=%d err=%v", remaining, err)
	}
}

// Simulate retention by an older server that prunes pending jobs’ source events.
func pruneEarlierJournal(ctx context.Context, s *SQLiteStore, workspaceID string, before time.Time, maxRetainedBytes int64) (int, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var retained int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(LENGTH(payload)+256),0) FROM record_journal WHERE workspace_id=?`, workspaceID).Scan(&retained); err != nil {
		return 0, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT id,seq,created_at,LENGTH(payload)+256 FROM record_journal WHERE workspace_id=? AND seq IS NOT NULL AND seq<(SELECT head FROM workspace_record_journal_heads WHERE workspace_id=?) ORDER BY seq LIMIT 128`, workspaceID, workspaceID)
	if err != nil {
		return 0, err
	}
	type expired struct {
		id  string
		seq int64
	}
	batch := []expired{}
	for rows.Next() {
		var item expired
		var created string
		var size int64
		if err := rows.Scan(&item.id, &item.seq, &created, &size); err != nil {
			rows.Close()
			return 0, err
		}
		at, err := time.Parse(time.RFC3339Nano, created)
		if err != nil {
			rows.Close()
			return 0, err
		}
		if !at.Before(before) && (maxRetainedBytes <= 0 || retained <= maxRetainedBytes) {
			break
		}
		retained -= size
		batch = append(batch, item)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return 0, err
	}
	if len(batch) > 0 {
		ids := make([]string, len(batch))
		for i, item := range batch {
			ids[i] = item.id
		}
		clause, args := bindList("journal_id", ids)
		if _, err := tx.ExecContext(ctx, `DELETE FROM record_journal_events WHERE `+clause, args...); err != nil {
			return 0, err
		}
		clause, args = bindList("id", ids)
		if _, err := tx.ExecContext(ctx, `DELETE FROM record_journal WHERE `+clause, args...); err != nil {
			return 0, err
		}
		floor := batch[len(batch)-1].seq
		if _, err := tx.ExecContext(ctx, `UPDATE workspace_record_journal_heads SET pruned=? WHERE workspace_id=? AND pruned<?`, floor, workspaceID, floor); err != nil {
			return 0, err
		}
	}
	return len(batch), tx.Commit()
}
