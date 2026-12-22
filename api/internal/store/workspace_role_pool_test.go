package store

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"
)

func TestWorkspaceRolePools(t *testing.T) {
	config := journalScaleDatabaseConfig(t)
	f := openJournalScaleDatabase(t, config)
	ctx, ws, short := t.Context(), f.data.Workspace.URLKey, f.db.critical
	if f.dialect == "sqlite" {
		var err error
		short, err = sql.Open("sqlite", sqliteDSN(config.Path)+"&_pragma=query_only(1)")
		if err != nil {
			t.Fatal(err)
		}
		defer short.Close()
	}
	if short == nil {
		t.Fatal("missing short pool")
	}
	// Only the test reader changes routing. Commit membership changes
	// through the fully initialized store, including its journal.
	db := &sqlDatabase{DB: f.db.DB, dialect: f.dialect, critical: short}
	s := &SQLiteStore{db: db, dialect: f.dialect}
	var workspaceID, userID, role string
	err := db.QueryRowContext(ctx, `SELECT m.workspace_id,m.user_id,m.role FROM workspace_memberships m
		JOIN workspace_states w ON w.workspace_id=m.workspace_id WHERE w.workspace_key=? AND m.status='active'`, ws).
		Scan(&workspaceID, &userID, &role)
	if err != nil || workspaceID == "" || userID == "" || role == "" {
		t.Fatal("missing active fixture member", err)
	}
	for _, pool := range []*sql.DB{db.DB, short} {
		defer pool.SetMaxOpenConns(pool.Stats().MaxOpenConnections)
		pool.SetMaxOpenConns(1)
	}
	check := func(t *testing.T, ctx context.Context, wantStatus string) {
		t.Helper()
		bounded, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		got, status, err := s.WorkspaceRole(bounded, workspaceID, userID)
		if err != nil || got != role || status != wantStatus {
			t.Fatalf("role=%q status=%q err=%v, want %q/%q", got, status, err, role, wantStatus)
		}
	}
	t.Run("main occupied", func(t *testing.T) {
		conn, err := db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		before := db.Stats().WaitCount
		check(t, ctx, "active")
		if db.Stats().WaitCount != before {
			t.Fatal("role lookup queued behind a business transaction")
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
		_, _, err = s.WorkspaceRole(bounded, workspaceID, userID)
		if !errors.Is(err, context.DeadlineExceeded) || short.Stats().WaitCount != before+1 {
			t.Fatal("expected one short pool wait without fallback", err)
		}
		tx, err := db.BeginTx(ctx, metadataReadOptions(db.dialect))
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		pinned := context.WithValue(ctx, workspaceReadKey{}, workspaceRead{database: db, workspace: ws, reader: tx})
		check(t, pinned, "active")
	})
	t.Run("no short pool", func(t *testing.T) {
		db.critical = nil
		defer func() { db.critical = short }()
		check(t, ctx, "active")
	})
	t.Run("bound and live", func(t *testing.T) {
		db.SetMaxOpenConns(2)
		tx, err := db.BeginTx(ctx, metadataReadOptions(db.dialect))
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		pinned := context.WithValue(ctx, workspaceReadKey{}, workspaceRead{database: db, workspace: ws, reader: tx})
		check(t, pinned, "active")
		if _, err := f.db.ExecContext(ctx, "UPDATE workspace_memberships SET status='suspended' WHERE workspace_id=? AND user_id=?", workspaceID, userID); err != nil {
			t.Fatal(err)
		}
		check(t, pinned, "active")
		check(t, ctx, "suspended")
	})
	if _, _, err := s.WorkspaceRole(ctx, workspaceID, "missing-user"); !errors.Is(err, ErrAuthForbidden) {
		t.Fatal("missing membership", err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, err := s.WorkspaceRole(canceled, workspaceID, userID); !errors.Is(err, context.Canceled) {
		t.Fatal("lost cancellation", err)
	}
}
