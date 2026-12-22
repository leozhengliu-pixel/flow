package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"flow/api/internal/idgen"
)

// Stop at the first locking statement. SQLite supplies two real connection
// pools for this checkout test, but never executes the MySQL lock syntax.
func TestNumberingProgress(t *testing.T) {
	config := journalScaleDatabaseConfig(t)
	f := openJournalScaleDatabase(t, config)
	if f.dialect == "postgres" {
		t.Skip("MySQL first numbering attempt")
	}
	short := f.db.critical
	if f.dialect == "sqlite" {
		var err error
		short, err = sql.Open("sqlite", sqliteDSN(config.Path))
		if err != nil {
			t.Fatal(err)
		}
		defer short.Close()
	}
	if short == nil {
		t.Fatal("missing independent connections")
	}
	db := &sqlDatabase{DB: f.db.DB, dialect: "mysql", critical: short}
	main := db.DB
	defer main.SetMaxOpenConns(main.Stats().MaxOpenConnections)
	main.SetMaxOpenConns(1)
	occupied, err := main.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer occupied.Close()
	for _, c := range []struct {
		name string
		mode numberingMode
		size int
		want bool
	}{
		{"one", numberingTry, 1, true},
		{"two", numberingTry, 2, true},
		{"busy", numberingTry, 1, false},
		{"large", numberingTry, 3, false},
		{"retry", numberingWait, 1, false},
		{"rescue", numberingWait, 0, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			if c.name == "busy" {
				if !db.committedNumbers.short.TryLock() {
					t.Fatal("the previous attempt leaked admission")
				}
				defer db.committedNumbers.short.Unlock()
			}
			ctx, cancel := context.WithTimeout(t.Context(), 400*time.Millisecond)
			defer cancel()
			reached := false
			ctx = WithSQLStatementObserver(ctx, func(query string) {
				if strings.Contains(query, "workspace_event_seq") {
					reached = true
					cancel()
				}
			})
			ids := make([]string, c.size)
			for i := range ids {
				ids[i] = idgen.New("evt_")
			}
			before := main.Stats().WaitCount
			_, _, err := db.sequenceWorkspaceBatch(ctx, f.data.Workspace.ID, ids, c.mode)
			waits := main.Stats().WaitCount - before
			t.Logf("lock statement=%t main pool waits=%d", reached, waits)
			if c.want {
				if !reached || waits != 0 || !errors.Is(err, context.Canceled) {
					t.Fatalf("numbering did not reach the lock independently: %v", err)
				}
			} else if reached || waits != 1 || !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("unexpected checkout: %v", err)
			}
		})
	}
}

// A successful MySQL attempt must assign the cursor and retire the queue
// entry even while a separate client occupies the only main connection.
func TestNumberingProgressCommit(t *testing.T) {
	f := journalScaleDatabase(t)
	if f.dialect != "mysql" {
		t.Skip("MySQL post-commit numbering")
	}
	ctx := t.Context()
	workspace := f.data.Workspace.ID
	id := idgen.New("evt_")
	if _, err := f.db.ExecContext(ctx, "INSERT INTO domain_events(id,event_type,aggregate_id,payload,created_at,workspace_id) VALUES(?,?,?,?,?,?)", id, "issue.updated", "counter", []byte("{}"), time.Now().UTC().Format(time.RFC3339Nano), workspace); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(ctx, "INSERT INTO domain_event_sequencing(workspace_id,event_id,created_ms) VALUES(?,?,?)", workspace, id, time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	defer f.db.SetMaxOpenConns(f.db.Stats().MaxOpenConnections)
	f.db.SetMaxOpenConns(1)
	conn, err := f.db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	bounded, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	before := f.db.Stats().WaitCount
	if err := f.db.sequenceWorkspaceEvents(bounded, workspace, []string{id}); err != nil {
		t.Fatal(err)
	}
	if f.db.Stats().WaitCount != before {
		t.Fatal("numbering queued behind a snapshot")
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	var seq int64
	var pending int
	if err := f.db.QueryRowContext(ctx, "SELECT seq,(SELECT COUNT(*) FROM domain_event_sequencing WHERE workspace_id=? AND event_id=?) FROM domain_events WHERE workspace_id=? AND id=?", workspace, id, workspace, id).Scan(&seq, &pending); err != nil || seq <= 0 || pending != 0 {
		t.Fatalf("numbering incomplete seq=%d pending=%d err=%v", seq, pending, err)
	}
}
