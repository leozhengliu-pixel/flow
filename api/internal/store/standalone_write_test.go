package store

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

type standaloneFixture struct {
	scaleFixture
	view      *SQLiteStore
	ws, token string
}

func newStandaloneFixture(t *testing.T) standaloneFixture {
	t.Helper()
	config := journalScaleDatabaseConfig(t)
	if config.Driver == "sqlite" {
		config.MaxOpenConns = 1
		t.Setenv("FLOW_SQLITE_SNAPSHOT_CONNS", "2")
	}
	f := openJournalScaleDatabase(t, config)
	_, token, err := f.createSession(t.Context(), f.data.Viewer)
	if err != nil {
		t.Fatal(err)
	}
	_, view, ws := coldIncrementalSeed(t, f)
	if view.coordinator != nil || f.dialect == "sqlite" && (f.db.snapshots == nil || !f.db.useSQLiteSnapshots || f.db.sqliteReads == nil || f.db.Stats().MaxOpenConnections != 1 || f.db.snapshots.Stats().MaxOpenConnections != 2 || f.db.sqliteReads.Stats().MaxOpenConnections != 1) {
		t.Fatal("unexpected standalone pools")
	}
	return standaloneFixture{f, view, ws, token}
}

func (f standaloneFixture) actor(t *testing.T) context.Context {
	return ContextWithActor(scaleResourceOutputContext(t), f.data.Viewer)
}

// Run the same request on fresh workspaces. Widen only the SQLite writer
// for the control. Other dialects must issue the same number of statements.
func checkStandaloneWrite(t *testing.T, turns, saved int64, prepare func(*testing.T, standaloneFixture) func(context.Context) error) {
	t.Helper()
	var control int64
	for _, name := range []string{"control", "default"} {
		t.Run(name, func(t *testing.T) {
			f := newStandaloneFixture(t)
			db := f.db
			sqlite := f.dialect == "sqlite"
			if sqlite && name == "control" {
				db.SetMaxOpenConns(2)
			}
			write := prepare(t, f)
			var statements atomic.Int64
			ctx, cancel := context.WithTimeout(f.actor(t), 10*time.Second)
			defer cancel()
			ctx = WithSQLStatementObserver(ctx, func(string) { statements.Add(1) })
			// With no idle writer retained, every returned checkout, including
			// an empty rollback or a standalone statement, increments MaxIdleClosed.
			if sqlite {
				db.SetMaxIdleConns(0)
				defer db.SetMaxIdleConns(1)
			}
			before := db.Stats().MaxIdleClosed
			if err := write(ctx); err != nil {
				t.Fatal(err)
			}
			got := db.Stats().MaxIdleClosed - before
			n := statements.Load()
			if sqlite {
				t.Logf("%s statements=%d writer checkouts=%d", f.dialect, n, got)
			} else {
				t.Logf("%s statements=%d", f.dialect, n)
			}
			if n == 0 {
				t.Fatal("request issued no SQL")
			}
			if name == "control" {
				control = n
				return
			}
			if sqlite && got != turns {
				t.Errorf("writer checkouts=%d want %d", got, turns)
			}
			if sqlite && n > control-saved || !sqlite && n != control {
				t.Errorf("statements=%d control=%d", n, control)
			}
		})
	}
}
