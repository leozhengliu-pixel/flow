//go:build loadtest

package store

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"
)

func TestLoadRigBuildPoolBounds(t *testing.T) {
	before := sql.DBStats{WaitCount: 7, WaitDuration: 100}
	for _, c := range []struct {
		name          string
		count         int64
		duration      time.Duration
		maxNs, starts int64
		valid         bool
	}{
		{"idle", 7, 100, 0, 0, true},
		{"earlier wait ended", 7, 160, 0, 0, true},
		{"other wait started", 8, 100, 0, 1, true},
		{"concurrent completions", 10, 180, 50, 3, true},
		{"below elapsed", 8, 112, 12, 1, true},
		{"count decreased", 6, 120, 0, 0, false},
		{"duration decreased", 8, 99, 0, 0, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			after := sql.DBStats{WaitCount: c.count, WaitDuration: c.duration}
			ns, starts, valid := buildPoolBound(before, after, 50)
			if ns != c.maxNs || starts != c.starts || valid != c.valid {
				t.Fatalf("max=%d starts=%d valid=%t", ns, starts, valid)
			}
		})
	}
}

func buildTestPool(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	db.SetMaxOpenConns(1)
	return db
}

func TestLoadRigBuildPoolPhases(t *testing.T) {
	defer EnableLoadRigBuilds()()
	pool := buildTestPool(t)
	ctx, release, err := new(residentImageBuilds).acquireReload(t.Context(), "test", "peer")
	if err != nil {
		t.Fatal(err)
	}
	begin := func() {
		t.Helper()
		tx, err := beginBuildPoolTx(ctx, pool, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := tx.Rollback(); err != nil {
			t.Fatal(err)
		}
	}
	begin() // setup
	markBuildPhase(ctx, "delta.begin")
	begin()
	for _, s := range LoadRigBuildSnapshot().Spans {
		if s.PoolMeasured {
			t.Fatal("exported a partial or unrelated measurement")
		}
	}
	markBuildPhase(ctx, "delta.check")
	markBuildPhase(ctx, "delta.begin")
	begin()
	begin() // No unique call to attribute.
	markBuildPhase(ctx, "delta.check")
	markBuildPhase(ctx, "delta.begin")
	ticket := ctx.Value(buildTicketKey{}).(buildTicket)
	late := ticket.startPoolSample()
	if late == nil {
		t.Fatal("missing pending sample")
	}
	markBuildPhase(ctx, "delta.check")
	markBuildPhase(ctx, "delta.begin")
	ticket.recorder.mu.Lock()
	late.valid, late.maxNs = true, 100
	ticket.recorder.mu.Unlock()
	release()

	var phases int
	for _, s := range LoadRigBuildSnapshot().Spans {
		want := s.Phase == "delta.begin" && phases == 0
		if s.PoolMeasured != want || s.PoolWaitMaxNs != 0 || s.PoolWaitStarts != 0 {
			t.Fatalf("wrong idle or stale measurement: %+v", s)
		}
		if s.Phase == "delta.begin" {
			phases++
		}
	}
	if phases != 4 {
		t.Fatalf("got %d begin phases", phases)
	}
}

func TestLoadRigBuildPoolTimeout(t *testing.T) {
	defer EnableLoadRigBuilds()()
	db := &sqlDatabase{DB: buildTestPool(t), snapshots: buildTestPool(t), useSQLiteSnapshots: true, dialect: "sqlite"}
	held, err := db.snapshots.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	ctx, release, err := new(residentImageBuilds).acquireReload(t.Context(), "test", "writer")
	if err != nil {
		t.Fatal(err)
	}
	markBuildPhase(ctx, "delta.begin")
	ctx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	release()
	if tx != nil {
		tx.Rollback()
		t.Fatal("unexpected transaction on occupied snapshot pool")
	}
	if !errors.Is(err, context.DeadlineExceeded) || db.Stats().WaitCount != 0 {
		t.Fatalf("err=%v main waits=%d", err, db.Stats().WaitCount)
	}
	for _, s := range LoadRigBuildSnapshot().Spans {
		if s.Phase != "delta.begin" {
			continue
		}
		if s.Kind != "hold" || !s.PoolMeasured || s.PoolWaitStarts != 1 ||
			s.PoolWaitMaxNs <= 0 || s.PoolWaitMaxNs > s.End-s.Start ||
			s.PoolWaitMaxNs != int64(db.snapshots.Stats().WaitDuration) {
			t.Fatalf("wrong selected pool or cancellation accounting: %+v", s)
		}
		return
	}
	t.Fatal("missing begin span")
}
