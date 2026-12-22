package store

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"flow/api/internal/idgen"
)

func TestNumberingPreflightPools(t *testing.T) {
	config := journalScaleDatabaseConfig(t)
	f := openJournalScaleDatabase(t, config)
	if f.dialect == "postgres" {
		t.Skip("PostgreSQL has no preflight")
	}
	ctx := t.Context()
	short := f.db.critical
	if f.dialect == "sqlite" {
		// Run just the MySQL preflight (portable SELECT) against two local
		// pools. Do not try to run a MySQL numbering transaction on SQLite.
		var err error
		short, err = sql.Open("sqlite", sqliteDSN(config.Path)+"&_pragma=query_only(1)")
		if err != nil {
			t.Fatal(err)
		}
		defer short.Close()
	}
	if short == nil {
		t.Fatal("missing short read pool")
	}
	db := &sqlDatabase{DB: f.db.DB, dialect: "mysql", critical: short}
	db.journalReady.Store(f.RecordJournalReady())
	for _, pool := range []*sql.DB{db.DB, short} {
		defer pool.SetMaxOpenConns(pool.Stats().MaxOpenConnections)
		pool.SetMaxOpenConns(1)
	}
	ids := []string{idgen.New("retired_"), idgen.New("retired_"), idgen.New("retired_")}
	workspace := f.data.Workspace.ID
	check := func(t *testing.T, n int, blocked bool) {
		t.Helper()
		bounded, cancel := context.WithTimeout(ctx, 400*time.Millisecond)
		defer cancel()
		before, other := db.Stats().WaitCount, short.Stats().WaitCount
		err := db.sequenceWorkspaceEvents(bounded, workspace, ids[:n])
		mainWait, shortWait := db.Stats().WaitCount-before, short.Stats().WaitCount-other
		t.Logf("ids=%d main waits=%d short waits=%d err=%v", n, mainWait, shortWait, err)
		if blocked {
			if !errors.Is(err, context.DeadlineExceeded) || mainWait+shortWait != 1 {
				t.Errorf("expected one canceled wait with %d ids", n)
			}
		} else if err != nil || mainWait+shortWait != 0 {
			t.Errorf("unexpected wait with %d ids", n)
		}
	}
	t.Run("main occupied", func(t *testing.T) {
		conn, err := db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		check(t, 1, false)
		check(t, 2, false)
		check(t, 3, true)
	})
	t.Run("short occupied", func(t *testing.T) {
		conn, err := short.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		check(t, 2, true)
		check(t, 3, false)
	})
}
