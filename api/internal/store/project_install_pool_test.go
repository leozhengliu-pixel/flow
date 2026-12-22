package store

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"
)

func TestProjectInstallProbePools(t *testing.T) {
	f, _, peer, ws := completeProjectInsertFixture(t)
	ctx, id := t.Context(), f.data.Workspace.ID
	base, reason := peer.captureColdPublishBase(ctx, ws)
	if base == nil {
		t.Fatal(reason)
	}
	defer base.release()
	if !base.exactProjectBase() {
		t.Fatal("missing exact project baseline")
	}
	state := base.state
	prepared := &preparedColdPublication{state: state, head: state.journal.head}
	short := peer.db.critical
	if peer.dialect == "sqlite" {
		var seq int
		var name, path string
		if err := peer.db.QueryRowContext(ctx, "PRAGMA database_list").Scan(&seq, &name, &path); err != nil {
			t.Fatal(err)
		}
		pool, err := sql.Open("sqlite", sqliteDSN(path)+"&_pragma=query_only(1)")
		if err != nil {
			t.Fatal(err)
		}
		defer pool.Close()
		short = pool
	}
	if short == nil {
		t.Fatal("missing short read pool")
	}
	// Only the probe uses this routing. Keep background workers on their
	// original database and never change the production SQLite read pool.
	db := &sqlDatabase{DB: peer.db.DB, dialect: peer.dialect, critical: short}
	view := &SQLiteStore{db: db, dialect: peer.dialect, metadataResidency: peer.metadataResidency}
	check := func(t *testing.T, ctx context.Context, candidate *preparedColdPublication) error {
		stamp, head, generation, err := view.readPublicationStamp(ctx, ws, id, candidate)
		if err == nil && (stamp != state.stamp || head != prepared.head || generation != state.generation) {
			t.Fatal("publication boundary changed")
		}
		return err
	}
	occupy := func(t *testing.T, pool *sql.DB) {
		t.Helper()
		limit := pool.Stats().MaxOpenConnections
		pool.SetMaxOpenConns(1)
		t.Cleanup(func() { pool.SetMaxOpenConns(limit) })
		conn, err := pool.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
	}
	t.Run("main occupied", func(t *testing.T) {
		occupy(t, db.DB)
		bounded, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		if err := check(t, bounded, prepared); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("short occupied", func(t *testing.T) {
		occupy(t, short)
		bounded, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		if err := check(t, bounded, nil); err != nil {
			t.Fatal(err)
		}
		wait, stop := context.WithTimeout(ctx, 50*time.Millisecond)
		defer stop()
		if err := check(t, wait, prepared); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected cancellation without fallback, got %v", err)
		}
	})
	if _, err := f.db.ExecContext(ctx, "UPDATE workspace_authz_epochs SET epoch=epoch+1 WHERE workspace_id=?", id); err != nil {
		t.Fatal(err)
	}
	if err := check(t, ctx, prepared); !errors.Is(err, errResidentReloadRace) {
		t.Fatalf("missed changed epoch: %v", err)
	}
}
