package store

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestIssueProviderWhilePinned(t *testing.T) {
	_, view, workspace := coldIncrementalFixture(t)
	pool := view.db.DB
	if view.db.useSQLiteSnapshots && view.db.snapshots != nil {
		pool = view.db.snapshots
	}
	defer pool.SetMaxOpenConns(pool.Stats().MaxOpenConnections)
	pool.SetMaxOpenConns(1)
	start := view.MetadataWorkUsedForTesting()
	for _, mode := range []string{"available", "occupied", "nested", "released", "undersized", "canceled"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			ctx, _ = withMetadataWorkDemand(ctx)
			read, err := view.BeginIssueReadSnapshot(ctx, workspace)
			if err != nil {
				t.Fatal(err)
			}
			defer read.Close()
			if pool.Stats().InUse != 1 {
				t.Fatal("missing snapshot connection")
			}
			pinned := read.Context()
			if mode == "nested" || mode == "undersized" || mode == "released" {
				size := 2 << 20
				if mode == "undersized" {
					size--
				}
				var release func()
				pinned, release, err = view.tryAdmitAdditionalMetadataWork(pinned, size)
				if err != nil {
					t.Fatal(err)
				}
				if mode == "released" {
					release()
				} else {
					defer release()
				}
			}
			if mode == "occupied" || mode == "nested" {
				release, err := view.HoldMetadataWorkForTesting(view.MetadataWorkLimitForTesting() - view.MetadataWorkUsedForTesting())
				if err != nil {
					t.Fatal(err)
				}
				defer release()
			}
			before := view.MetadataWorkUsedForTesting()
			query, stop := context.WithCancel(pinned)
			defer stop()
			if mode == "canceled" {
				stop()
			}
			probe := &bootstrapPolicyWaitProbe{Context: query, cancel: stop, work: view.metadataResidency.work}
			_, _, err = view.AuthenticationProviderPolicy(probe, workspace, SessionAuthentication{})
			good := err == nil
			switch mode {
			case "occupied":
				good = MetadataWorkContended(err)
			case "released", "undersized":
				good = errors.Is(err, ErrMetadataWorkBudget)
			case "canceled":
				good = errors.Is(err, context.Canceled)
			}
			if !good || probe.waited.Load() {
				t.Errorf("queued with connection=%v err=%v", probe.waited.Load(), err)
			}
			if view.MetadataWorkUsedForTesting() != before {
				t.Fatal("changed existing reservation")
			}
			var n int
			if err := view.db.QueryRowContext(read.Context(), "SELECT 1").Scan(&n); err != nil || n != 1 {
				t.Fatalf("lost request snapshot: %v", err)
			}
		})
		if pool.Stats().InUse != 0 || view.MetadataWorkUsedForTesting() != start {
			t.Fatal("connection or work retained after close")
		}
	}
}
