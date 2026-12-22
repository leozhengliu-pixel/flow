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

func TestProjectQueuedProbe(t *testing.T) {
	f, _, peer, ws := completeProjectInsertFixture(t)
	ctx, id := t.Context(), f.data.Workspace.ID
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
	if short == nil || short == peer.db.DB {
		t.Fatal("missing independent short read pool")
	}
	db := &sqlDatabase{DB: peer.db.DB, dialect: peer.dialect, critical: short}
	db.projectSplitReads.Store(true)
	db.journalReady.Store(true)
	view := &SQLiteStore{db: db, dialect: peer.dialect, metadataResidency: peer.metadataResidency}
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
	queued := context.WithValue(ctx, queuedReloadKey{}, true)
	for _, role := range []string{"peer", "writer", "editor"} {
		t.Run(role, func(t *testing.T) {
			occupy(t, db.DB)
			wait, cancel := context.WithTimeout(queued, 2*time.Second)
			defer cancel()
			switch role {
			case "peer":
				wait = WithPeerInstall(wait)
			case "editor":
				wait = context.WithValue(wait, documentSaveCatchUpKey{}, ws)
			}
			var statements int
			wait = WithSQLStatementObserver(wait, func(q string) {
				statements++
				if !strings.Contains(q, metadataStampColumns) || !strings.Contains(q, "record_journal_coverage") || !strings.Contains(q, projectBoundaryColumns) {
					t.Errorf("incomplete boundary probe: %s", q)
				}
			})
			var trace WorkspaceReloadTrace
			err := view.reloadPublicationInSlot(WithWorkspaceReloadTrace(wait, &trace), ws, role == "writer", role == "peer")
			if err != nil || statements != 1 || trace.DeltaAttempts != 1 || trace.FullAttempts != 0 {
				t.Fatalf("statements=%d trace=%+v err=%v", statements, trace, err)
			}
		})
	}
	t.Run("short occupied", func(t *testing.T) {
		occupy(t, short)
		unmarked, cancel := context.WithTimeout(WithPeerInstall(ctx), 2*time.Second)
		defer cancel()
		if err := view.reloadPublicationInSlot(unmarked, ws, false, true); err != nil {
			t.Fatalf("unqueued reload required the short pool: %v", err)
		}
		wait, stop := context.WithTimeout(WithPeerInstall(queued), 100*time.Millisecond)
		defer stop()
		if err := view.reloadPublicationInSlot(wait, ws, false, true); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected cancellation without fallback, got %v", err)
		}
	})
	t.Run("bound snapshot", func(t *testing.T) {
		tx, err := db.BeginTx(ctx, metadataReadOptions(db.dialect))
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		bound := context.WithValue(WithPeerInstall(queued), workspaceReadKey{}, workspaceRead{database: db, workspace: ws, reader: tx})
		bound = WithSQLStatementObserver(bound, func(string) { t.Error("probed inside a bound read") })
		if err := view.reloadPublicationInSlot(bound, ws, false, true); err == nil || !strings.Contains(err.Error(), "workspace read snapshot") {
			t.Fatalf("expected nested transaction rejection, got %v", err)
		}
	})
	for _, change := range []string{"pending", "epoch"} {
		t.Run(change, func(t *testing.T) {
			exec := func(query string, args ...any) {
				t.Helper()
				if _, err := f.db.ExecContext(ctx, query, args...); err != nil {
					t.Fatal(err)
				}
			}
			if change == "pending" {
				event := idgen.New("event")
				exec("INSERT INTO record_journal_event_pending(tx_id,event_id,workspace_id) VALUES(?,?,?)", idgen.New("tx"), event, id)
				t.Cleanup(func() { exec("DELETE FROM record_journal_event_pending WHERE event_id=?", event) })
			} else {
				exec("UPDATE workspace_authz_epochs SET epoch=epoch+1 WHERE workspace_id=?", id)
			}
			// An inconclusive probe must let the normal transaction decide.
			var probes, stamps int
			observe := WithSQLStatementObserver(WithPeerInstall(queued), func(q string) {
				if strings.Contains(q, projectBoundaryColumns) {
					probes++
				}
				if q == "SELECT "+metadataStampColumns+" FROM workspace_states WHERE workspace_key=?" {
					stamps++
				}
			})
			err := view.reloadPublicationInSlot(observe, ws, false, true)
			if !errors.Is(err, errColdPublishInexact) || probes != 2 || stamps != 1 {
				t.Fatalf("boundary checks=%d ordinary stamps=%d err=%v", probes, stamps, err)
			}
		})
	}
}
