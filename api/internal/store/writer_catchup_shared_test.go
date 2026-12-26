package store

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

// Cancel the leader while every follower is waiting. Block its replacement
// until all the other writers have checked the stale stamp again. Counting
// delta attempts includes transactions that find another installation exact.
func TestWriterCatchUpSharedTakeover(t *testing.T) {
	for _, mode := range []string{"stable", "race-twice"} {
		t.Run(mode, func(t *testing.T) {
			peer, view, ws := coldIncrementalFixture(t)
			writerPeerChange(t, peer, ws, 1)
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			var writers sync.WaitGroup
			entered, resume := make(chan struct{}), make(chan struct{}, 1)
			hook := func() {
				select {
				case entered <- struct{}{}:
				case <-ctx.Done():
					return
				}
				select {
				case <-resume:
				case <-ctx.Done():
				}
			}
			residentReloadBeforeInstall.Store(&hook)
			defer func() {
				cancel()
				writers.Wait()
				residentReloadBeforeInstall.Store(nil)
			}()
			const followers = 4
			type result struct {
				err   error
				trace WorkspaceReloadTrace
			}
			done := make(chan result, followers+1)
			start := func(c context.Context) {
				writers.Go(func() {
					var got result
					got.err = view.RefreshInstalledMetadataSource(WithWorkspaceReloadTrace(c, &got.trace), ws)
					done <- got
				})
			}
			awaitInstall := func() {
				t.Helper()
				select {
				case <-entered:
				case got := <-done:
					t.Fatal("early return", got)
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
			}
			// The installer holds the sole build slot. Account for all other
			// writers whether they joined a refresh or queued for that slot.
			awaitWriters := func(total, wantQueued int) {
				t.Helper()
				r := view.metadataResidency
				for {
					shared, queued := 0, 0
					r.mu.Lock()
					if flight := r.writerRefresh[ws]; flight != nil {
						shared = flight.followers
					}
					r.mu.Unlock()
					r.reloadBuilds.mu.Lock()
					if build := r.reloadBuilds.locks[ws]; build != nil {
						queued = build.waiters
					}
					r.reloadBuilds.mu.Unlock()
					if shared+queued == total {
						if queued != wantQueued {
							t.Fatalf("shared=%d build slots held or queued=%d want=%d", shared, queued, wantQueued)
						}
						return
					}
					select {
					case got := <-done:
						t.Fatal("early return", got)
					case <-ctx.Done():
						t.Fatal(ctx.Err())
					case <-time.After(time.Millisecond):
					}
				}
			}
			leader, stop := context.WithCancel(ctx)
			defer stop()
			start(leader)
			awaitInstall()
			for range followers {
				start(ctx)
			}
			awaitWriters(followers+1, 1)
			stop()
			resume <- struct{}{}
			if got := <-done; !errors.Is(got.err, context.Canceled) {
				t.Fatal("leader", got)
			}
			awaitInstall()
			awaitWriters(followers, 1)
			remaining, wantAttempts := followers, 1
			if mode == "race-twice" {
				// Exhaust the takeover's two existing install attempts. Its
				// followers must now queue individually, with no third wait.
				for version := 2; version <= 3; version++ {
					writerPeerChange(t, peer, ws, version)
					resume <- struct{}{}
					if version == 2 {
						awaitInstall()
					}
				}
				if got := <-done; !errors.Is(got.err, ErrConcurrentWrite) || got.trace.DeltaRaces != 2 {
					t.Fatal("takeover", got)
				}
				remaining--
				wantAttempts = remaining
				awaitInstall()
				awaitWriters(remaining, remaining)
			}
			resume <- struct{}{}
			attempts := 0
			for range remaining {
				got := <-done
				if got.err != nil || got.trace.FullAttempts != 0 || got.trace.LockedReload != 0 {
					t.Fatal("follower", got)
				}
				attempts += got.trace.DeltaAttempts
			}
			if attempts != wantAttempts {
				t.Fatalf("delta attempts=%d want=%d", attempts, wantAttempts)
			}
			coldIncrementalAssertExact(t, peer, view, ws, "takeover")
		})
	}
}

// Hold the first publication at the install boundary. Every follower has
// independently observed the stale SQL stamp before the leader continues.
func TestWriterCatchUpSharedBuild(t *testing.T) {
	for _, mode := range []string{"same", "cancel-leader", "cancel-follower", "peer-advance"} {
		t.Run(mode, func(t *testing.T) {
			peer, view, ws := coldIncrementalFixture(t)
			writerPeerChange(t, peer, ws, 1)
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			entered, resume := make(chan struct{}), make(chan struct{})
			var once sync.Once
			hook := func() {
				once.Do(func() {
					close(entered)
					select {
					case <-resume:
					case <-ctx.Done():
					}
				})
			}
			residentReloadBeforeInstall.Store(&hook)
			defer residentReloadBeforeInstall.Store(nil)
			type result struct {
				err   error
				trace WorkspaceReloadTrace
			}
			start := func(c context.Context) <-chan result {
				done := make(chan result, 1)
				go func() {
					var trace WorkspaceReloadTrace
					err := view.RefreshInstalledMetadataSource(WithWorkspaceReloadTrace(c, &trace), ws)
					done <- result{err, trace}
				}()
				return done
			}
			leaderCtx, stop := context.WithCancel(ctx)
			defer stop()
			leader := start(leaderCtx)
			select {
			case <-entered:
			case got := <-leader:
				t.Fatal("leader did not prepare", got)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			followerCtx, drop := context.WithCancel(ctx)
			defer drop()
			follower := start(followerCtx)
			r := view.metadataResidency
			for {
				r.mu.Lock()
				shared := r.writerRefresh[ws] != nil && r.writerRefresh[ws].followers > 0
				r.mu.Unlock()
				r.reloadBuilds.mu.Lock()
				queued := r.reloadBuilds.locks[ws] != nil && r.reloadBuilds.locks[ws].waiters > 1
				r.reloadBuilds.mu.Unlock()
				if shared || queued {
					break
				}
				select {
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				case got := <-follower:
					t.Fatal("early return", got)
				case <-time.After(time.Millisecond):
				}
			}
			if mode == "cancel-leader" {
				stop()
			}
			if mode == "cancel-follower" {
				drop()
				if got := <-follower; !errors.Is(got.err, context.Canceled) {
					t.Fatal("cancel", got)
				}
			}
			if mode == "peer-advance" {
				writerPeerChange(t, peer, ws, 2)
			}
			close(resume)
			first := <-leader
			if mode == "cancel-leader" {
				if !errors.Is(first.err, context.Canceled) {
					t.Fatal(first.err)
				}
			} else if first.err != nil {
				t.Fatal(first.err)
			}
			if mode != "cancel-follower" {
				second := <-follower
				if second.err != nil {
					t.Fatal(second.err)
				}
				expected := 0
				if mode == "cancel-leader" {
					expected = 1
				}
				if second.trace.DeltaAttempts != expected || second.trace.LockedReload != 0 || second.trace.FullAttempts != 0 {
					t.Fatalf("follower builds=%d want=%d trace=%+v", second.trace.DeltaAttempts, expected, second.trace)
				}
			}
			coldIncrementalAssertExact(t, peer, view, ws, "concurrent refresh")
			r.mu.Lock()
			leaked := r.writerRefresh[ws] != nil
			r.mu.Unlock()
			if leaked {
				t.Fatal("retained completed writer refresh")
			}
		})
	}
}
