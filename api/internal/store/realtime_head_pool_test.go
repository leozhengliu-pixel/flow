package store

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"
)

func realtimePoolFixture(t *testing.T) (*SQLiteStore, string) {
	t.Helper()
	config := journalScaleDatabaseConfig(t)
	f := openJournalScaleDatabase(t, config)
	ws := f.data.Workspace.URLKey
	short := f.db.critical
	if f.dialect == "sqlite" {
		var err error
		short, err = sql.Open("sqlite", sqliteDSN(config.Path)+"&_pragma=query_only(1)")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = short.Close() })
	}
	if short == nil {
		t.Fatal("missing short read pool")
	}
	db := &sqlDatabase{DB: f.db.DB, dialect: f.dialect, critical: short}
	db.journalReady.Store(f.RecordJournalReady())
	return &SQLiteStore{db: db, dialect: f.dialect}, ws
}

func TestRealtimeSubscriptionHeadPools(t *testing.T) {
	s, ws := realtimePoolFixture(t)
	ctx, db, short := t.Context(), s.db, s.db.critical
	for _, pool := range []*sql.DB{db.DB, short} {
		defer pool.SetMaxOpenConns(pool.Stats().MaxOpenConnections)
		pool.SetMaxOpenConns(1)
	}
	var id string
	if err := db.QueryRowContext(ctx, "SELECT workspace_id FROM workspace_states WHERE workspace_key=?", ws).Scan(&id); err != nil {
		t.Fatal(err)
	}
	subscription := func(ctx context.Context, _ string) (int64, error) { return s.RealtimeSubscriptionHead(ctx, id) }
	want, err := s.WorkspaceChangeHead(ctx, ws)
	if err != nil {
		t.Fatal(err)
	}
	check := func(t *testing.T, ctx context.Context, query func(context.Context, string) (int64, error), blocked bool) {
		t.Helper()
		timeout := 2 * time.Second
		if blocked {
			timeout = 100 * time.Millisecond
		}
		bounded, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		got, err := query(bounded, ws)
		if blocked {
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("expected a deadline, got %d, %v", got, err)
			}
		} else if err != nil || got != want {
			t.Errorf("want head %d, got %d, %v", want, got, err)
		}
	}
	t.Run("main occupied", func(t *testing.T) {
		conn, err := db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		check(t, ctx, subscription, false)
		check(t, ctx, s.WorkspaceChangeHead, true)
	})
	t.Run("short occupied", func(t *testing.T) {
		conn, err := short.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		check(t, ctx, subscription, true)
		check(t, ctx, s.WorkspaceChangeHead, false)
		tx, err := db.BeginTx(ctx, metadataReadOptions(db.dialect))
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		pinned := context.WithValue(ctx, workspaceReadKey{}, workspaceRead{database: db, workspace: ws, reader: tx})
		check(t, pinned, subscription, false)
	})
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := s.RealtimeSubscriptionHead(canceled, id); !errors.Is(err, context.Canceled) {
		t.Fatal("lost cancellation", err)
	}
	db.critical = nil
	check(t, ctx, subscription, false)
}

func TestRealtimeVersionPools(t *testing.T) {
	s, ws := realtimePoolFixture(t)
	ctx, db, short := t.Context(), s.db, s.db.critical
	want, epoch, err := s.RealtimeSourceVersionAndEpoch(ctx, ws)
	if err != nil || epoch == "" || want.WorkspaceID == "" {
		t.Fatalf("initial version %+v epoch %q: %v", want, epoch, err)
	}
	for _, pool := range []*sql.DB{db.DB, short} {
		defer pool.SetMaxOpenConns(pool.Stats().MaxOpenConnections)
		pool.SetMaxOpenConns(1)
	}
	check := func(t *testing.T, ctx context.Context, blocked bool) {
		t.Helper()
		timeout := 2 * time.Second
		if blocked {
			timeout = 100 * time.Millisecond
		}
		for _, joined := range []bool{false, true} {
			bounded, cancel := context.WithTimeout(ctx, timeout)
			var version EventSourceVersion
			var actual string
			var err error
			if joined {
				version, actual, err = s.RealtimeSourceVersionAndEpoch(bounded, ws)
			} else {
				version, err = s.RealtimeSourceVersion(bounded, ws)
			}
			cancel()
			if blocked {
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Errorf("joined=%v: expected deadline, got %v", joined, err)
				}
			} else if err != nil || version != want || joined && actual != epoch {
				t.Errorf("joined=%v: got %+v %q, %v", joined, version, actual, err)
			}
		}
	}
	t.Run("main occupied", func(t *testing.T) {
		tx, err := db.BeginTx(ctx, metadataReadOptions(db.dialect))
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		check(t, ctx, false)
		pinned := context.WithValue(ctx, workspaceReadKey{}, workspaceRead{database: db, workspace: ws, reader: tx})
		if _, _, err := s.RealtimeSourceVersionAndEpoch(pinned, ws); !errors.Is(err, ErrRecordJournalUnavailable) {
			t.Errorf("lost single-connection protection: %v", err)
		}
	})
	t.Run("short occupied", func(t *testing.T) {
		conn, err := short.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		check(t, ctx, true)
	})
	t.Run("bound and live", func(t *testing.T) {
		db.SetMaxOpenConns(2)
		tx, err := db.BeginTx(ctx, metadataReadOptions(db.dialect))
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		pinned := context.WithValue(ctx, workspaceReadKey{}, workspaceRead{database: db, workspace: ws, reader: tx})
		if initial, err := s.eventSourceVersionAt(pinned, ws); err != nil || initial != want {
			t.Fatal(initial, err)
		}
		if _, err := db.ExecContext(ctx, "INSERT INTO workspace_authz_epochs(workspace_id,epoch) VALUES(?,0) ON CONFLICT DO NOTHING", want.WorkspaceID); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, "UPDATE workspace_authz_epochs SET epoch=epoch+1 WHERE workspace_id=?", want.WorkspaceID); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, "INSERT INTO workspace_cache_revisions(workspace_key,kind,shard,revision) VALUES(?,?,?,1) ON CONFLICT(workspace_key,kind,shard) DO UPDATE SET revision=workspace_cache_revisions.revision+1", ws, cacheKindIssues, 0); err != nil {
			t.Fatal(err)
		}
		if old, err := s.eventSourceVersionAt(pinned, ws); err != nil || old != want {
			t.Fatal("page snapshot moved", old, err)
		}
		next, changed, err := s.RealtimeSourceVersionAndEpoch(pinned, ws)
		want.Issues++
		if err != nil || next != want || changed == epoch || changed == "" {
			t.Fatalf("live version %+v epoch %q: %v", next, changed, err)
		}
		epoch = changed
		check(t, pinned, false)
	})
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, err := s.RealtimeSourceVersionAndEpoch(canceled, ws); !errors.Is(err, context.Canceled) {
		t.Fatal("lost cancellation", err)
	}
	db.critical = nil
	check(t, ctx, false)
	db.journalReady.Store(false)
	epoch = ""
	check(t, ctx, false)
}
