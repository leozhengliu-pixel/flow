package store

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"sync"
	"testing"
	"time"

	"flow/api/internal/idgen"
)

func TestIssueFinalPointReads(t *testing.T) {
	config := journalScaleDatabaseConfig(t)
	f := openJournalScaleDatabase(t, config)
	ctx := t.Context()
	_, token, err := f.createSession(ctx, f.data.Viewer)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.SetSessionAuthentication(ctx, token, "password", "", true); err != nil {
		t.Fatal(err)
	}
	view := coldIncrementalReloadedView(t, f, f.data.Workspace.URLKey)
	read, err := view.BeginIssueReadSnapshot(ctx, f.data.Workspace.URLKey)
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	if _, err := read.End(); err != nil {
		t.Fatal(err)
	}
	if err := read.Validate(); err != nil {
		t.Fatal(err)
	}

	// Network fixtures use the real session pool. Exercise the same routing
	// locally without changing the production SQLite pool configuration.
	pool := view.db.critical
	if view.dialect == "sqlite" {
		pool, err = sql.Open("sqlite", sqliteDSN(config.Path)+"&_pragma=query_only(1)")
		if err != nil {
			t.Fatal(err)
		}
		defer pool.Close()
	}
	if pool == nil {
		t.Fatal("missing session pool")
	}
	// Keep the test routing local to these calls. Background workers retain
	// the original database and the real journal readiness flag.
	db := &sqlDatabase{DB: view.db.DB, critical: pool, dialect: view.dialect}
	db.journalReady.Store(view.RecordJournalReady())
	s := &SQLiteStore{db: db, dialect: view.dialect}
	probe := *read
	probe.store = s
	limit := db.Stats().MaxOpenConnections
	defer db.SetMaxOpenConns(limit)
	db.SetMaxOpenConns(1)
	checkMethod := func(ctx context.Context) error {
		method, err := s.SessionAuthentication(ctx, token)
		if err == nil && (method.Provider != "password" || method.MFAVerifiedAt == nil) {
			return errors.New("session method changed")
		}
		return err
	}
	checkDuration := func(ctx context.Context) error {
		return s.EnforceSessionDuration(ctx, token, 1)
	}
	checkEpoch := func(ctx context.Context) error {
		check := probe
		check.live = ctx
		return check.Validate()
	}
	t.Run("main occupied", func(t *testing.T) {
		conn, err := db.DB.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		for _, step := range []struct {
			name string
			run  func(context.Context) error
		}{{"method", checkMethod}, {"duration", checkDuration}, {"epoch", checkEpoch}} {
			t.Run(step.name, func(t *testing.T) {
				bounded, cancel := context.WithTimeout(ctx, 2*time.Second)
				defer cancel()
				waits := db.Stats().WaitCount
				err := step.run(bounded)
				if delta := db.Stats().WaitCount - waits; err != nil || delta != 0 {
					t.Fatalf("ordinary pool waits=%d error=%v", delta, err)
				}
			})
		}
	})
	t.Run("session occupied", func(t *testing.T) {
		maxOpen := pool.Stats().MaxOpenConnections
		defer pool.SetMaxOpenConns(maxOpen)
		pool.SetMaxOpenConns(1)
		conn, err := pool.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		tx, err := db.BeginTx(ctx, metadataReadOptions(db.dialect))
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		bounded, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		pinned := context.WithValue(bounded, workspaceReadKey{}, workspaceRead{database: db, workspace: f.data.Workspace.URLKey, reader: tx})
		if err := checkMethod(pinned); err != nil {
			t.Fatal(err)
		}
		if err := checkDuration(pinned); err != nil {
			t.Fatal(err)
		}
		if err := tx.Rollback(); err != nil {
			t.Fatal(err)
		}
		for _, check := range []func(context.Context) error{checkMethod, checkDuration, checkEpoch} {
			short, stop := context.WithTimeout(ctx, 50*time.Millisecond)
			err := check(short)
			stop()
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("expected blocked session read, got %v", err)
			}
		}
	})
	if _, err := f.db.ExecContext(ctx, "UPDATE workspace_authz_epochs SET epoch=epoch+1 WHERE workspace_id=?", probe.workspaceID); err != nil {
		t.Fatal(err)
	}
	if err := checkEpoch(ctx); !errors.Is(err, ErrResourceAccessChanged) {
		t.Fatalf("missed epoch change: %v", err)
	}
}

func TestIssueReadersDuringWorkspaceCreation(t *testing.T) {
	for _, size := range []int{1, 20} {
		t.Run(strconv.Itoa(size), func(t *testing.T) {
			f := journalScaleDatabase(t)
			// Resize after opening so SQLite also shares the main pool.
			defer f.db.SetMaxOpenConns(f.db.Stats().MaxOpenConnections)
			f.db.SetMaxOpenConns(size)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			ready, resume := make(chan struct{}, size), make(chan struct{})
			results := make(chan error, size)
			for range size {
				go func() {
					pause := sync.OnceFunc(func() {
						ready <- struct{}{}
						select {
						case <-resume:
						case <-ctx.Done():
						}
					})
					reader := WithSQLStatementObserver(ctx, func(string) { pause() })
					read, err := f.BeginIssueReadSnapshot(reader, f.data.Workspace.URLKey)
					if err == nil {
						read.Close()
					}
					results <- err
				}()
			}
			for range size {
				select {
				case <-ready:
				case err := <-results:
					t.Fatalf("reader ended before its first statement: %v", err)
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
			}
			if n := f.db.Stats().InUse; n != size {
				t.Fatalf("readers hold %d of %d connections", n, size)
			}
			key := idgen.New("reader-pool-")
			// Let all readers check their policies as creation requests a connection.
			start := sync.OnceFunc(func() { close(resume) })
			writer := WithSQLStatementObserver(ctx, func(string) { start() })
			_, err := f.CreateWorkspace(ContextWithActor(writer, f.data.Viewer), "Reader pool", key, "us")
			start()
			for range size {
				if err := <-results; err != nil {
					t.Error(err)
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := f.DeleteWorkspace(t.Context(), key); err != nil {
				t.Fatal(err)
			}
		})
	}
}
