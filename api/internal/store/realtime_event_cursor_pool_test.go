package store

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"flow/api/internal/idgen"
)

func TestRealtimeEventCursorPools(t *testing.T) {
	s, ws := realtimePoolFixture(t)
	ctx, db, short := t.Context(), s.db, s.db.critical
	for _, pool := range []*sql.DB{db.DB, short} {
		defer pool.SetMaxOpenConns(pool.Stats().MaxOpenConnections)
		pool.SetMaxOpenConns(1)
	}
	var workspace string
	if err := db.QueryRowContext(ctx, "SELECT workspace_id FROM workspace_states WHERE workspace_key=?", ws).Scan(&workspace); err != nil {
		t.Fatal(err)
	}
	id, pending := idgen.New("evt_"), idgen.New("evt_")
	const seq = 77
	for _, row := range []struct {
		id  string
		seq any
	}{{id, seq}, {pending, nil}} {
		// This read-only fixture shares the connection pool but has no journal
		// statements. Seed the two cursor states directly, without numbering.
		const insert = "INSERT INTO domain_events(id,event_type,aggregate_id,payload,created_at,workspace_id,seq) VALUES(?,?,?,?,?,?,?)"
		args := []any{row.id, "project.updated", "project", []byte("{}"), time.Now().UTC().Format(time.RFC3339Nano), workspace, row.seq}
		if _, err := db.DB.ExecContext(ctx, rewriteSQL(insert, db.dialect), textArgs(db.dialect, args)...); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("main occupied", func(t *testing.T) {
		conn, err := db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		before := db.Stats().WaitCount
		bounded, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		got := s.DomainEventSeq(bounded, id)
		if waits := db.Stats().WaitCount - before; got != seq || waits != 0 {
			t.Fatalf("cursor=%d main waits=%d err=%v", got, waits, bounded.Err())
		}
	})

	t.Run("short occupied", func(t *testing.T) {
		conn, err := short.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		before := short.Stats().WaitCount
		bounded, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
		defer cancel()
		got := s.DomainEventSeq(bounded, id)
		if waits := short.Stats().WaitCount - before; got != 0 || waits != 1 || !errors.Is(bounded.Err(), context.DeadlineExceeded) {
			t.Errorf("cursor=%d short waits=%d err=%v", got, waits, bounded.Err())
		}

		// Only the bound transaction can see its uncommitted cursor.
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if _, err := tx.ExecContext(ctx, "UPDATE domain_events SET seq=? WHERE id=?", seq+1, id); err != nil {
			t.Fatal(err)
		}
		pinned := context.WithValue(ctx, workspaceReadKey{}, workspaceRead{database: db, workspace: ws, reader: tx})
		read, stop := context.WithTimeout(pinned, 2*time.Second)
		defer stop()
		if got := s.DomainEventSeq(read, id); got != seq+1 {
			t.Fatalf("bound cursor=%d err=%v", got, read.Err())
		}
	})
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if s.DomainEventSeq(canceled, id) != 0 || s.DomainEventSeq(ctx, pending) != 0 || s.DomainEventSeq(ctx, idgen.New("missing_")) != 0 {
		t.Fatal("unexpected cursor for a canceled, unnumbered or missing event")
	}
	db.critical = nil
	if got := s.DomainEventSeq(ctx, id); got != seq {
		t.Fatalf("cursor without a short pool=%d", got)
	}
}
