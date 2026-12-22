package store

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Only count the followers' live reads after the install hook opens. All
// followers have already observed the stale source in separate statements.
func TestWriterCatchUpProbeWave(t *testing.T) {
	for _, mode := range []string{"success", "cancel-probe", "cancel-waiter", "coverage", "separate"} {
		t.Run(mode, func(t *testing.T) {
			peer, view, ws := coldIncrementalFixture(t)
			writerPeerChange(t, peer, ws, 1)
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			var wg sync.WaitGroup
			ready, release := make(chan struct{}), make(chan struct{})
			hook := func() {
				close(ready)
				select {
				case <-release:
				case <-ctx.Done():
				}
			}
			residentReloadBeforeInstall.Store(&hook)
			defer func() {
				cancel()
				wg.Wait()
				residentReloadBeforeInstall.Store(nil)
			}()
			start := func(c context.Context) <-chan error {
				done := make(chan error, 1)
				wg.Go(func() { done <- view.RefreshInstalledMetadataSource(c, ws) })
				return done
			}
			leader := start(ctx)
			select {
			case <-ready:
			case err := <-leader:
				t.Fatal("expected stale leader", err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}

			const n = 4
			var checks atomic.Int32
			var count atomic.Bool
			var stop [n]context.CancelFunc
			var done [n]<-chan error
			first, resume := make(chan int, 1), make(chan struct{})
			for i := range n {
				c, drop := context.WithCancel(ctx)
				stop[i] = drop
				if mode == "separate" && i == 0 {
					c = context.WithValue(c, criticalReadKey{}, view.db)
				}
				done[i] = start(WithSQLStatementObserver(c, func(q string) {
					if !count.Load() || !strings.HasPrefix(q, "SELECT "+metadataStampColumns+", (") {
						return
					}
					if checks.Add(1) == 1 {
						first <- i
						select {
						case <-resume:
						case <-ctx.Done():
						}
					}
				}))
			}
			r := view.metadataResidency
			for {
				r.mu.Lock()
				joined := r.writerRefresh[ws] != nil && r.writerRefresh[ws].followers == n
				r.mu.Unlock()
				if joined {
					break
				}
				select {
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				case <-time.After(time.Millisecond):
				}
			}
			count.Store(true)
			close(release)
			if err := <-leader; err != nil {
				t.Fatal(err)
			}
			var reader int
			select {
			case reader = <-first:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			want, canceled := 1, -1
			switch mode {
			case "cancel-probe":
				canceled = reader
				stop[canceled]()
				want = n
			case "cancel-waiter":
				canceled = (reader + 1) % n
				stop[canceled]()
				select {
				case err := <-done[canceled]:
					if !errors.Is(err, context.Canceled) {
						t.Fatal("waiter", err)
					}
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
			case "coverage":
				if _, err := peer.db.ExecContext(ctx, "INSERT INTO record_journal_coverage(workspace_key,phase,last_field,last_key) VALUES(?,0,'','')", ws); err != nil {
					t.Fatal(err)
				}
				defer func() {
					if _, err := peer.db.ExecContext(t.Context(), "DELETE FROM record_journal_coverage WHERE workspace_key=?", ws); err != nil {
						t.Error(err)
					}
				}()
				want = n
			case "separate":
				want = 2
			}
			close(resume)
			for i := range n {
				if i == canceled && mode == "cancel-waiter" {
					continue
				}
				var expected error
				if mode == "coverage" {
					expected = ErrRecordJournalCoverage
				} else if i == canceled {
					expected = context.Canceled
				}
				if err := <-done[i]; !errors.Is(err, expected) {
					t.Fatalf("follower %d got %v want %v", i, err, expected)
				}
			}
			if got := int(checks.Load()); got != want {
				t.Fatalf("post-install statements=%d want=%d", got, want)
			}
		})
	}
}
