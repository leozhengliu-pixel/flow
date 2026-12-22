package store

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"
)

func TestPointPolicyLiveReadPool(t *testing.T) {
	config := journalScaleDatabaseConfig(t)
	f := openJournalScaleDatabase(t, config)
	ctx, ws := t.Context(), f.data.Workspace.URLKey
	view := coldIncrementalReloadedView(t, f, ws)
	pool := view.db.critical
	if view.dialect == "sqlite" {
		var err error
		pool, err = sql.Open("sqlite", sqliteDSN(config.Path)+"&_pragma=query_only(1)")
		if err != nil {
			t.Fatal(err)
		}
		defer pool.Close()
	}
	if pool == nil {
		t.Fatal("missing short read pool")
	}
	db := &sqlDatabase{DB: view.db.DB, critical: pool, dialect: view.dialect}
	db.journalReady.Store(view.RecordJournalReady())
	s := &SQLiteStore{db: db, dialect: view.dialect}
	stamp, epoch, err := s.accessStampAndEpoch(ctx, ws)
	if err != nil || epoch == "" {
		t.Fatal("missing authority epoch", err)
	}
	read := &IssueWriteAuthorizationRead{
		owner: &ResourceRead{store: s}, pointPolicy: true, pointCredential: true,
		pointStamp: stamp, pointEpoch: epoch, query: IssueRecordQuery{Workspace: ws},
	}
	hold := func(t *testing.T, p *sql.DB) {
		t.Helper()
		limit := p.Stats().MaxOpenConnections
		p.SetMaxOpenConns(1)
		t.Cleanup(func() { p.SetMaxOpenConns(limit) })
		conn, err := p.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
	}
	t.Run("main", func(t *testing.T) {
		hold(t, db.DB)
		bounded, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		if err := read.ValidatePointPolicy(bounded); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("short", func(t *testing.T) {
		hold(t, pool)
		bounded, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
		defer cancel()
		if err := read.ValidatePointPolicy(bounded); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("unexpected pool fallback: %v", err)
		}
	})
	t.Run("pinned", func(t *testing.T) {
		limit := db.Stats().MaxOpenConnections
		defer db.SetMaxOpenConns(limit)
		db.SetMaxOpenConns(2)
		tx, err := db.BeginTx(ctx, metadataReadOptions(db.dialect))
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		pinned := context.WithValue(ctx, workspaceReadKey{}, workspaceRead{database: db, workspace: ws, reader: tx})
		if _, got, err := s.accessStampAndEpoch(pinned, ws); err != nil || got != epoch {
			t.Fatal("initial snapshot", got, err)
		}
		if _, err := f.db.ExecContext(ctx, "UPDATE workspace_authz_epochs SET epoch=epoch+1 WHERE workspace_id=?", stamp.workspaceID); err != nil {
			t.Fatal(err)
		}
		if _, got, err := s.accessStampAndEpoch(pinned, ws); err != nil || got != epoch {
			t.Fatal("snapshot escaped", got, err)
		}
		conn, err := db.DB.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		bounded, cancel := context.WithTimeout(pinned, 2*time.Second)
		defer cancel()
		if err := read.ValidatePointPolicy(bounded); !errors.Is(err, ErrResourceAccessChanged) {
			t.Fatalf("missed concurrent change: %v", err)
		}
		db.SetMaxOpenConns(1)
		if err := read.ValidatePointPolicy(bounded); !errors.Is(err, ErrRecordJournalUnavailable) {
			t.Fatalf("missing single connection refusal: %v", err)
		}
	})
}
