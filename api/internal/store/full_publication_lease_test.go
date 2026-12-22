package store

import (
	"context"
	"errors"
	"runtime"
	"sync"
	"testing"
	"time"
)

// Force a full compact recovery with no known base. A reader holding the
// remaining work needs the only connection before it can release its work.
// Both the snapshot and its project boundary must survive an early SQL close.
func TestFullPublicationLease(t *testing.T) {
	for _, mode := range []string{"wait", "cancel", "race", "boundary-only"} {
		t.Run(mode, func(t *testing.T) {
			f, view, ws := summaryCompactFixture(t)
			forgetColdPublications(view.metadataResidency, ws)
			if mode == "boundary-only" {
				defer coldIncrementalDisabled.Store(coldIncrementalDisabled.Swap(true))
			}
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			pool := view.db.DB
			if view.db.snapshots != nil && view.db.useSQLiteSnapshots {
				pool = view.db.snapshots
			}
			defer pool.SetMaxOpenConns(pool.Stats().MaxOpenConnections)
			pool.SetMaxOpenConns(1)
			initial := view.MetadataWorkUsedForTesting()
			start, head, ok := view.residentStamp(ws)
			if !ok {
				t.Fatal("missing original image")
			}
			ready, resume := make(chan struct{}), make(chan struct{})
			var once sync.Once
			pause := func() {
				once.Do(func() {
					close(ready)
					select {
					case <-resume:
					case <-ctx.Done():
					}
				})
			}
			old := fullBeforeNormalize.Swap(&pause)
			defer fullBeforeNormalize.Store(old)
			var trace WorkspaceReloadTrace
			var reloadErr error
			done := make(chan struct{})
			go func() {
				defer close(done)
				reloadErr = view.ReloadWorkspace(WithWorkspaceReloadTrace(WithPeerInstall(ctx), &trace), ws)
			}()
			defer func() { cancel(); <-done }()
			select {
			case <-ready:
			case <-done:
				t.Fatalf("full normalization skipped: %v", reloadErr)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}

			if mode == "wait" || mode == "cancel" {
				release, err := view.HoldMetadataWorkForTesting(view.MetadataWorkLimitForTesting() - view.MetadataWorkUsedForTesting())
				if err != nil {
					t.Fatal(err)
				}
				release = sync.OnceFunc(release)
				defer release()
				close(resume)
				work := view.metadataResidency.work
				for {
					work.mu.Lock()
					waiting := work.waiting
					work.mu.Unlock()
					if waiting > 0 {
						break
					}
					select {
					case <-done:
						t.Fatalf("full normalization skipped work wait: %v", reloadErr)
					case <-ctx.Done():
						t.Fatal(ctx.Err())
					default:
						runtime.Gosched()
					}
				}
				if n := pool.Stats().InUse; n != 0 {
					t.Fatalf("full normalizer waits for the reader while holding %d of 1 connections", n)
				}
				var n int
				if err := pool.QueryRowContext(ctx, "SELECT 1").Scan(&n); err != nil || n != 1 {
					t.Fatalf("reader could not finish: n=%d err=%v", n, err)
				}
				if mode == "cancel" {
					cancel()
					<-done
				}
				release()
			} else {
				if n := pool.Stats().InUse; n != 0 {
					t.Fatalf("full normalization started with %d of 1 connections", n)
				}
				if mode == "race" {
					raw := []byte(`{"id":"ci-key-1","name":"Later peer","prefix":"flw_1","scopes":["read"],"teamIds":[]}`)
					if _, err := f.db.ExecContext(ctx, "UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field='apiKeys' AND record_key='ci-key-1'", raw, ws); err != nil {
						t.Fatal(err)
					}
				}
				close(resume)
			}

			<-done
			fullBeforeNormalize.Store(old)
			if got := view.MetadataWorkUsedForTesting(); got != initial {
				t.Fatalf("work after reload=%d want=%d", got, initial)
			}
			if mode == "cancel" {
				now, applied, ok := view.residentStamp(ws)
				if !errors.Is(reloadErr, context.Canceled) || !ok || now != start || applied != head {
					t.Fatalf("canceled reload changed the installed generation or lost cancellation: %v", reloadErr)
				}
				return
			}
			want := 1
			if mode == "race" {
				want = 2
			}
			if reloadErr != nil || trace.DeltaAttempts != 0 || trace.FullAttempts != want || trace.LockedReload != 0 {
				t.Fatalf("trace=%+v err=%v", trace, reloadErr)
			}
			source, err := view.retainMetadataLogicalSource(ctx, ws)
			if err != nil {
				t.Fatal(err)
			}
			defer source.Release()
			b := source.projectBoundary.Load()
			if b == nil || b.stamp != source.Stamp() || b.journal == nil || b.projectPhase != projectSplitCompact {
				t.Fatal("full recovery lost its compact project boundary")
			}
			if (source.fenceState.Load() != nil) != (mode != "boundary-only") {
				t.Fatal("full recovery lost or invented its incremental directory")
			}
			coldIncrementalAssertExact(t, f, view, ws, mode)
		})
	}
}
