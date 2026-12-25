package store

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"
)

func refreshTestPools(t *testing.T, view *SQLiteStore) *sqlDatabase {
	t.Helper()
	ctx, short := t.Context(), view.db.critical
	if view.dialect == "sqlite" {
		// Simulate the network databases' short pool on this test view only.
		var seq int
		var name, path string
		if err := view.db.QueryRowContext(ctx, "PRAGMA database_list").Scan(&seq, &name, &path); err != nil {
			t.Fatal(err)
		}
		pool, err := sql.Open("sqlite", sqliteDSN(path)+"&_pragma=query_only(1)")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = pool.Close() })
		short = pool
	}
	if short == nil {
		t.Fatal("missing short pool")
	}
	db := &sqlDatabase{DB: view.db.DB, dialect: view.dialect, critical: short}
	db.journalReady.Store(view.RecordJournalReady())
	for _, pool := range []*sql.DB{db.DB, short} {
		limit := pool.Stats().MaxOpenConnections
		t.Cleanup(func() { pool.SetMaxOpenConns(limit) })
		pool.SetMaxOpenConns(1)
	}
	return db
}

func occupyRefreshPool(t *testing.T, ctx context.Context, pool *sql.DB) {
	t.Helper()
	conn, err := pool.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
}

func TestWriterRefreshPools(t *testing.T) {
	_, view, ws := coldIncrementalFixture(t)
	db := refreshTestPools(t, view)
	ctx, short := t.Context(), db.critical
	s := &SQLiteStore{db: db, dialect: db.dialect, metadataResidency: view.metadataResidency}
	probe := func() *writerRefreshProbe {
		return &writerRefreshProbe{db: db, done: make(chan struct{})}
	}
	check := func(t *testing.T, ctx context.Context, blocked bool) {
		t.Helper()
		p := probe()
		for _, mode := range []string{"entry", "independent", "probe", "follower"} {
			timeout := 2 * time.Second
			if blocked {
				timeout = 100 * time.Millisecond
			}
			read, cancel := context.WithTimeout(ctx, timeout)
			calls := 0
			read = WithSQLStatementObserver(read, func(string) { calls++ })
			before := short.Stats().WaitCount
			var err error
			switch mode {
			case "entry":
				err = s.RefreshInstalledMetadataSource(read, ws)
			case "independent":
				err = s.checkWriterRefresh(read, ws, nil)
			default:
				err = s.checkWriterRefresh(read, ws, p)
			}
			cancel()
			waited := short.Stats().WaitCount - before
			if blocked {
				// A failed probe cannot pass its result to a follower. Each
				// caller gets just one attempt with its own deadline.
				if !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, ErrDatabaseUnavailable) || waited != 1 || calls != 1 {
					t.Errorf("%s: calls=%d short waits=%d err=%v", mode, calls, waited, err)
				}
				continue
			}
			want := 1
			if mode == "follower" {
				want = 0
			}
			if err != nil || calls != want || waited != 0 {
				t.Errorf("%s: calls=%d want=%d short waits=%d err=%v", mode, calls, want, waited, err)
			}
		}
	}
	t.Run("main occupied", func(t *testing.T) {
		occupyRefreshPool(t, ctx, db.DB)
		check(t, ctx, false)
	})
	t.Run("short occupied", func(t *testing.T) {
		occupyRefreshPool(t, ctx, short)
		check(t, ctx, true)
	})
	t.Run("bound reader", func(t *testing.T) {
		occupyRefreshPool(t, ctx, short)
		tx, err := db.BeginTx(ctx, metadataReadOptions(db.dialect))
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		// Both pools are occupied. Only the caller's transaction can
		// execute these checks, and it cannot publish shared evidence.
		pinned := context.WithValue(ctx, workspaceReadKey{}, workspaceRead{database: db, workspace: ws, reader: tx})
		read, cancel := context.WithTimeout(pinned, 2*time.Second)
		defer cancel()
		p := probe()
		calls := 0
		read = WithSQLStatementObserver(read, func(string) { calls++ })
		if err := s.RefreshInstalledMetadataSource(read, ws); err != nil {
			t.Fatal(err)
		}
		if err := s.checkWriterRefresh(read, ws, p); err != nil || p.started.Load() || calls != 2 {
			t.Fatalf("bound check: calls=%d shared=%t err=%v", calls, p.started.Load(), err)
		}
	})
	t.Run("no short pool", func(t *testing.T) {
		db.critical = nil
		defer func() { db.critical = short }()
		check(t, ctx, false)
	})
}

func TestWriterRefreshProbePanic(t *testing.T) {
	_, view, ws := coldIncrementalFixture(t)
	probe := &writerRefreshProbe{db: view.db, done: make(chan struct{})}
	func() {
		defer func() {
			if recover() != "probe" {
				t.Fatal("probe panic did not propagate")
			}
		}()
		ctx := WithSQLStatementObserver(t.Context(), func(string) { panic("probe") })
		_ = view.checkWriterRefresh(ctx, ws, probe)
	}()
	select {
	case <-probe.done:
	default:
		t.Fatal("probe did not release followers")
	}
	var statements int
	ctx := WithSQLStatementObserver(t.Context(), func(string) { statements++ })
	if err := view.checkWriterRefresh(ctx, ws, probe); err != nil || statements != 1 || probe.valid {
		t.Fatalf("independent recheck statements=%d valid=%t err=%v", statements, probe.valid, err)
	}
}

func TestResidentPublicationStampPools(t *testing.T) {
	f, view, ws := coldIncrementalFixture(t)
	writerPeerChange(t, f, ws, 1)
	db := refreshTestPools(t, view)
	id := f.data.Workspace.ID
	want, head, generation, err := view.readResidentPublicationStamp(t.Context(), ws, id)
	if err != nil || want.workspaceID != id || generation == "" {
		t.Fatalf("publication stamp=%v generation=%q err=%v", want, generation, err)
	}

	for _, mode := range []string{"incremental", "full"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(WithPeerInstall(t.Context()), raceWatchdog(10*time.Second))
			defer cancel()
			// Let the build finish its snapshot before occupying the main
			// connection. Only the installation probe sees the test pools.
			original := view.db
			defer func() { view.db = original }()
			calls := 0
			hook := func() {
				occupyRefreshPool(t, ctx, db.DB)
				view.db = db
			}
			previous := residentReloadBeforeInstall.Swap(&hook)
			defer residentReloadBeforeInstall.Store(previous)
			ctx = WithSQLStatementObserver(ctx, func(string) {
				if view.db == db {
					calls++
				}
			})
			if mode == "incremental" {
				if err := view.tryReloadKnownPublication(ctx, ws, true); err != nil {
					t.Fatal(err)
				}
			} else if handled, err := view.reloadResidentWorkspaceOptimistic(ctx, ws); !handled || err != nil {
				t.Fatalf("full reload handled=%t err=%v", handled, err)
			}
			if stamp, applied, ok := view.residentStamp(ws); !ok || stamp != want || applied != head || calls != 1 {
				t.Fatalf("installed stamp=%v head=%d ok=%t probe statements=%d", stamp, applied, ok, calls)
			}
		})
	}

	t.Run("critical occupied", func(t *testing.T) {
		occupyRefreshPool(t, t.Context(), db.critical)
		probe := &SQLiteStore{db: db, dialect: db.dialect, metadataResidency: view.metadataResidency}
		before := db.critical.Stats().WaitCount
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		stamp, applied, gen, err := probe.readResidentPublicationStamp(ctx, ws, id)
		if err != nil || stamp != want || applied != head || gen != generation {
			t.Fatalf("ordinary stamp=%v head=%d generation=%q err=%v", stamp, applied, gen, err)
		}
		wait, stop := context.WithTimeout(db.withCriticalReads(t.Context()), 50*time.Millisecond)
		defer stop()
		_, _, _, err = probe.readResidentPublicationStamp(wait, ws, id)
		if waits := db.critical.Stats().WaitCount - before; !errors.Is(err, context.DeadlineExceeded) || waits != 1 {
			t.Fatalf("critical stamp waits=%d err=%v", waits, err)
		}
	})
}
