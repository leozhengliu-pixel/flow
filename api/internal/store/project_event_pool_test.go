package store

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestProjectEventProofPools(t *testing.T) {
	config := journalScaleDatabaseConfig(t)
	f := openJournalScaleDatabase(t, config)
	ctx, w := t.Context(), f.data.Workspace
	root := domain.Project{ID: "proof-root", Name: "Root", DependencyIDs: []string{"proof-dep"}}
	dep := domain.Project{ID: "proof-dep", Name: "Dependency"}
	tx := projectSplitTx(t, f)
	journalScalePut(t, tx, w.URLKey, "projects", root.ID, root)
	journalScalePut(t, tx, w.URLKey, "projects", dep.ID, dep)
	journalScalePut(t, tx, w.URLKey, "users", "proof-user", domain.User{ID: "proof-user", DisplayName: "Proof"})
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	_, epoch, err := f.RealtimeSourceVersionAndEpoch(ctx, w.URLKey)
	if err != nil || epoch == "" {
		t.Fatal("missing live epoch", err)
	}
	version, deleted, err := f.RecordVersion(ctx, w.URLKey, RecordKey{"projects", root.ID})
	if err != nil || deleted || version == "" {
		t.Fatal("missing root", err)
	}
	_, _, refs, ok, err := f.ReadLinkedProjectEvent(ctx, w.URLKey, w.ID, epoch, root.ID, version)
	if err != nil || !ok || len(refs) != 1 || refs[0].ID != dep.ID {
		t.Fatal("missing linked image", err)
	}
	var users int64
	if err := f.db.QueryRowContext(ctx, "SELECT version FROM metadata_field_versions WHERE workspace_key=? AND field='users'", w.URLKey).Scan(&users); err != nil || users <= 0 {
		t.Fatal("missing directory version", err)
	}
	fence := version + "@users=" + strconv.FormatInt(users, 10)

	// Give SQLite the same two independent pools as the network databases.
	short := f.db.critical
	if f.dialect == "sqlite" {
		short, err = sql.Open("sqlite", sqliteDSN(config.Path)+"&_pragma=query_only(1)")
		if err != nil {
			t.Fatal(err)
		}
		defer short.Close()
	}
	if short == nil {
		t.Fatal("missing short read pool")
	}
	db := &sqlDatabase{DB: f.db.DB, dialect: f.dialect, critical: short}
	db.journalReady.Store(f.RecordJournalReady())
	s := &SQLiteStore{db: db, dialect: f.dialect}
	for _, pool := range []*sql.DB{db.DB, short} {
		defer pool.SetMaxOpenConns(pool.Stats().MaxOpenConnections)
		pool.SetMaxOpenConns(1)
	}
	check := func(t *testing.T, token, policy string, deps []ProjectEventDependency, want bool) {
		t.Helper()
		calls := 0
		bounded, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		measured := WithSQLStatementObserver(bounded, func(string) { calls++ })
		ok, err := s.LinkedProjectEventCurrent(measured, w.URLKey, w.ID, policy, root.ID, token, deps)
		if err != nil || ok != want || calls != 1 {
			t.Fatalf("proof current=%t want=%t statements=%d err=%v", ok, want, calls, err)
		}
	}
	t.Run("main occupied", func(t *testing.T) {
		held, err := db.BeginTx(ctx, metadataReadOptions(db.dialect))
		if err != nil {
			t.Fatal(err)
		}
		defer held.Rollback()
		before := db.Stats().WaitCount
		check(t, version, epoch, nil, true)
		check(t, fence, epoch, refs, true)
		check(t, fence, epoch+"-stale", refs, false)
		check(t, version+"0", epoch, refs, false)
		check(t, version+"@users="+strconv.FormatInt(users+1, 10), epoch, refs, false)
		stale := refs[0]
		stale.Version++
		check(t, fence, epoch, []ProjectEventDependency{stale}, false)
		pinned := context.WithValue(ctx, workspaceReadKey{}, workspaceRead{database: db, workspace: w.URLKey, reader: held})
		if ok, err := s.LinkedProjectEventCurrent(pinned, w.URLKey, w.ID, epoch, root.ID, fence, refs); ok || !errors.Is(err, ErrRecordJournalUnavailable) {
			t.Fatal("lost single-connection protection", err)
		}
		if db.Stats().WaitCount != before {
			t.Error("proof queued on main pool")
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
		if ok, err := s.LinkedProjectEventCurrent(bounded, w.URLKey, w.ID, epoch, root.ID, fence, refs); ok || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal("proof did not honor cancellation", err)
		}
		for _, split := range []bool{false, true} {
			db.projectSplitReads.Store(split)
			read, stop := context.WithTimeout(ctx, time.Second)
			item, _, linked, ok, err := s.ReadLinkedProjectEvent(read, w.URLKey, w.ID, epoch, root.ID, version)
			stop()
			if err != nil || !ok || item.ID != root.ID || len(linked) != 1 || linked[0] != refs[0] {
				t.Fatalf("body read split=%t ok=%t err=%v", split, ok, err)
			}
		}
		if short.Stats().WaitCount != before+1 {
			t.Error("only the final proof should queue on the short pool")
		}
	})
	db.critical = nil
	check(t, fence, epoch, refs, true)
}
