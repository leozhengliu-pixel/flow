package store

import (
	"context"
	"errors"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// Signal at the blocking select, after the waiter has chosen its wakeup.
type refreshWaitProbe struct {
	context.Context
	match  string
	ready  chan struct{}
	resume <-chan struct{}
	once   sync.Once
}

func (p *refreshWaitProbe) Done() <-chan struct{} {
	var pcs [10]uintptr
	frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs[:])])
	for {
		frame, more := frames.Next()
		if strings.HasSuffix(frame.Function, p.match) {
			p.once.Do(func() {
				close(p.ready)
				if p.resume != nil {
					select {
					case <-p.resume:
					case <-p.Context.Done():
					}
				}
			})
			break
		}
		if !more {
			break
		}
	}
	return p.Context.Done()
}

func TestUnpublishedRefreshWait(t *testing.T) {
	for _, mode := range []string{"peak", "cancel", "writer", "behind", "pages"} {
		t.Run(mode, func(t *testing.T) {
			f, view, ws := coldIncrementalFixture(t)
			writerPeerChange(t, f, ws, 1)
			if mode == "behind" {
				r := view.metadataResidency
				r.mu.Lock()
				r.logical[ws].behind.Store(true)
				r.mu.Unlock()
			} else {
				view.markUnpublished(ws)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			wait := &refreshWaitProbe{Context: ctx, match: ".awaitMetadataWork", ready: make(chan struct{})}
			page := context.WithValue(ctx, metadataPageWorkKey{}, true)
			var release func()
			var err error
			if mode == "pages" {
				bulk, err := view.HoldMetadataReadWorkForTesting(view.MetadataWorkReadRoomForTesting())
				if err != nil {
					t.Fatal(err)
				}
				defer bulk()
				_, release, err = view.tryAdmitAdditionalMetadataWork(page, view.MetadataWriteReserveForTesting()/4)
				if err != nil {
					t.Fatal(err)
				}
			} else {
				release, err = view.HoldMetadataWorkForTesting(view.MetadataWorkLimitForTesting())
			}
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			done := make(chan error, 1)
			builds := &view.metadataResidency.reloadBuilds
			if mode == "writer" {
				// Queue the refresh first, followed by a writer that needs
				// the same slot before it can return its memory.
				unlock, ok := builds.tryLock(ws)
				if !ok {
					t.Fatal("busy fixture")
				}
				queued := &refreshWaitProbe{Context: wait, match: ".lockWithQueue", ready: make(chan struct{})}
				go func() { done <- view.RefreshUnpublishedWorkspace(WithPeerInstall(queued), ws) }()
				select {
				case <-queued.ready:
				case <-ctx.Done():
					unlock()
					t.Fatal(ctx.Err())
				}
				writer := &refreshWaitProbe{Context: ctx, match: ".lockWithQueue", ready: make(chan struct{})}
				acquired := make(chan error, 1)
				go func() {
					_, leave, err := builds.acquireReload(writer, ws, "writer")
					if err == nil {
						defer leave()
					}
					acquired <- err
				}()
				select {
				case <-writer.ready:
				case <-ctx.Done():
					unlock()
					t.Fatal(ctx.Err())
				}
				unlock()
				if err := <-acquired; err != nil {
					t.Fatal("writer blocked by refresh", err)
				}
			} else {
				go func() { done <- view.RefreshUnpublishedWorkspace(WithPeerInstall(wait), ws) }()
			}
			select {
			case <-wait.ready:
			case err := <-done:
				t.Fatalf("refresh returned before memory was released: %v", err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			if mode == "pages" {
				if _, drop, err := view.tryAdmitAdditionalMetadataWork(page, 1); err == nil {
					drop()
					t.Error("page borrowed past its share during refresh wait")
				}
				write, _ := WithInteractiveWrite(ctx, time.Time{})
				_, finish, err := view.tryAdmitAdditionalMetadataWork(write, view.MetadataWriteReserveForTesting()/2)
				if err != nil {
					t.Fatal("writer", err)
				}
				defer finish()
				if _, _, err := view.AuthenticationProviderPolicy(ctx, ws, SessionAuthentication{}); err != nil {
					t.Fatal("sign in", err)
				}
				finish()
			}
			if mode == "cancel" {
				cancel()
				if err := <-done; !errors.Is(err, context.Canceled) || !view.WorkspaceNeedsRefresh(ws) {
					t.Fatal("canceled wait", err)
				}
				work := view.metadataResidency.work
				work.mu.Lock()
				defer work.mu.Unlock()
				if work.waiting != 0 || work.writeNeed != 0 || work.retryWaiters != 0 || work.refreshWaiters != 0 {
					t.Fatal("canceled wait retained a claim")
				}
				return
			}
			release()
			if err := <-done; err != nil || view.WorkspaceNeedsRefresh(ws) {
				t.Fatal("refresh did not resume", err)
			}
			coldIncrementalAssertExact(t, f, view, ws, mode)
		})
	}
}

func TestUnpublishedRefreshShare(t *testing.T) {
	f, view, ws := coldIncrementalFixture(t)
	g, other, next := coldIncrementalFixture(t)
	other.metadataResidency.work = view.metadataResidency.work
	writerPeerChange(t, f, ws, 1)
	writerPeerChange(t, g, next, 1)
	view.markUnpublished(ws)
	other.markUnpublished(next)
	forgetColdPublications(view.metadataResidency, ws)
	forgetColdPublications(other.metadataResidency, next)
	reserve := view.MetadataWriteReserveForTesting()
	release, err := view.HoldMetadataReadWorkForTesting(view.MetadataWorkReadRoomForTesting())
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	entered, resume := make(chan struct{}, 2), make(chan struct{})
	pause := func() {
		entered <- struct{}{}
		select {
		case <-resume:
		case <-ctx.Done():
		}
	}
	defer fullBeforeNormalize.Store(fullBeforeNormalize.Swap(&pause))
	done := make(chan error, 2)
	var group sync.WaitGroup
	group.Go(func() { done <- view.RefreshUnpublishedWorkspace(WithPeerInstall(ctx), ws) })
	group.Go(func() { done <- other.RefreshUnpublishedWorkspace(WithPeerInstall(ctx), next) })
	defer func() { cancel(); group.Wait() }()
	for range 2 {
		select {
		case <-entered:
		case err := <-done:
			t.Fatal("full build did not reach normalization", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	// Both full builds hold their parser leases. A third build and
	// its child reservations must all share the same quarter.
	refresh := context.WithValue(ctx, settlingWriteKey{}, &unpublishedWrite{})
	child, drop, err := view.admitPublicationWork(refresh, reserve/4-(4<<20))
	if err != nil {
		t.Fatal(err)
	}
	defer drop()
	if _, extra, err := view.tryAdmitAdditionalMetadataWork(child, 1); err == nil {
		extra()
		t.Fatal("refreshes exceeded their shared reserve")
	}
	write, _ := WithInteractiveWrite(ctx, time.Time{})
	_, finish, err := view.tryAdmitAdditionalMetadataWork(write, reserve/2)
	if err != nil {
		t.Fatal("queued writer", err)
	}
	defer finish()
	if _, _, err := view.AuthenticationProviderPolicy(ctx, ws, SessionAuthentication{}); err != nil {
		t.Fatal("sign in", err)
	}
	finish()
	drop()
	close(resume)
	for range 2 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	release()
	// One large refresh can use the whole idle budget, even in pieces.
	refresh = trackMetadataWorkDemand(refresh)
	child, drop, err = view.admitPublicationWork(refresh, 2<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer drop()
	_, large, err := view.tryAdmitAdditionalMetadataWork(child, view.MetadataWorkLimitForTesting()-(2<<20))
	if err != nil {
		t.Fatal("single idle build", err)
	}
	defer large()
	// A sign-in arriving after the largest possible lease waits for
	// release. Its queued admission also rules out a second large lease.
	signInResume := make(chan struct{})
	unpause := sync.OnceFunc(func() { close(signInResume) })
	defer unpause()
	probe := &refreshWaitProbe{Context: ctx, match: ".acquire", ready: make(chan struct{}), resume: signInResume}
	signedIn := make(chan error, 1)
	go func() {
		_, _, err := view.AuthenticationProviderPolicy(probe, ws, SessionAuthentication{})
		signedIn <- err
	}()
	select {
	case <-probe.ready:
	case err := <-signedIn:
		t.Fatal("sign-in did not wait", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	large()
	// Leave the sign-in queued until both a child and an entire new
	// refresh have checked the otherwise idle budget.
	limit := view.MetadataWorkLimitForTesting()
	if _, extra, err := view.tryAdmitAdditionalMetadataWork(child, limit-(2<<20)); err == nil {
		extra()
		t.Error("large child passed a waiting sign-in")
	}
	drop()
	if _, extra, err := view.admitPublicationWork(refresh, limit); err == nil {
		extra()
		t.Error("large refresh passed a waiting sign-in")
	}
	unpause()
	if err := <-signedIn; err != nil {
		t.Fatal("sign-in after release", err)
	}
	if !view.awaitMetadataWork(refresh, metadataWorkDemandFrom(refresh), time.Now().Add(time.Second)) {
		t.Fatal("large refresh counted itself as a competing waiter")
	}
	_, free, err := view.admitPublicationWork(refresh, limit)
	if err != nil {
		t.Fatal("large refresh after sign-in", err)
	}
	free()
}

func TestUnpublishedRefreshInstallFallback(t *testing.T) {
	f, view, ws := coldIncrementalFixture(t)
	writerPeerChange(t, f, ws, 0)
	view.markUnpublished(ws)
	r := view.metadataResidency
	limit := r.policyLimit
	defer func() { r.policyLimit = limit }()
	builds := 0
	hook := func() {
		builds++
		if builds <= 3 {
			writerPeerChange(t, f, ws, builds)
		}
		if builds == 3 {
			r.policyLimit = 1
		}
	}
	defer residentReloadBeforeInstall.Store(residentReloadBeforeInstall.Swap(&hook))
	ctx := WithSQLStatementObserver(WithPeerInstall(t.Context()), func(query string) {
		if builds == 3 && strings.HasPrefix(query, "SELECT "+metadataStampColumns+" FROM workspace_states") {
			r.policyLimit = limit
		}
	})
	var trace WorkspaceReloadTrace
	err := view.RefreshUnpublishedWorkspace(WithWorkspaceReloadTrace(ctx, &trace), ws)
	if err != nil || trace.DeltaAttempts != 3 || trace.FullAttempts != 1 || builds != 4 || view.WorkspaceUnpublished(ws) {
		t.Fatalf("delta=%d full=%d builds=%d pending=%t err=%v", trace.DeltaAttempts, trace.FullAttempts, builds, view.WorkspaceUnpublished(ws), err)
	}
	coldIncrementalAssertExact(t, f, view, ws, "exact fallback")
}

// Park a waiter just before its select, then return the entire budget.
// A refresh may pass another refresh, but must wait for other work to leave.
func TestOversizedRefreshWaiters(t *testing.T) {
	const limit = 256 << 20
	for _, mode := range []string{"refresh", "retry", "acquire"} {
		t.Run(mode, func(t *testing.T) {
			repo := &SQLiteStore{metadataResidency: &metadataResidency{work: newMetadataWorkBudget(limit)}}
			ctx, stop := context.WithTimeout(t.Context(), 3*time.Second)
			defer stop()
			deadline, _ := ctx.Deadline()
			refresh := context.WithValue(ctx, settlingWriteKey{}, &unpublishedWrite{})
			release, err := repo.HoldMetadataWorkForTesting(limit)
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			gate := make(chan struct{})
			first := &refreshWaitProbe{Context: ctx, match: ".awaitMetadataWork", ready: make(chan struct{}), resume: gate}
			if mode == "refresh" {
				first.Context = refresh
			}
			if mode == "acquire" {
				first.match = ".acquire"
			}
			var cancel context.CancelFunc
			first.Context, cancel = context.WithCancel(first.Context)
			defer cancel()
			done := make(chan bool, 1)
			go func() {
				if mode == "acquire" {
					_, free, err := repo.admitMetadataWork(first, 1)
					if err == nil {
						free()
					}
					done <- errors.Is(err, context.Canceled)
					return
				}
				done <- repo.awaitMetadataWork(first, &metadataWorkDemand{need: limit, readNeed: limit}, deadline)
			}()
			select {
			case <-first.ready:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			if mode != "refresh" {
				release()
			}
			second := &refreshWaitProbe{Context: refresh, match: ".awaitMetadataWork", ready: make(chan struct{})}
			next := make(chan bool, 1)
			go func() {
				next <- repo.awaitMetadataWork(second, &metadataWorkDemand{need: limit}, time.Now().Add(time.Second))
			}()
			select {
			case <-second.ready:
			case <-next:
				t.Fatal("refresh passed a waiting admission")
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			if mode == "refresh" {
				release()
			} else {
				cancel()
				if canceled := <-done; mode == "acquire" && !canceled {
					t.Fatal("expected a canceled admission")
				}
			}
			if !<-next {
				t.Fatal("refresh did not resume on the idle budget")
			}
			if mode == "refresh" {
				// The first refresh is still waiting. Keep the parser charged
				// while the next refresh requests the rest of the idle budget.
				attempt, _ := withMetadataWorkDemand(refresh)
				child, drop, err := repo.admitPublicationWork(attempt, 2<<20)
				if err != nil {
					t.Fatal(err)
				}
				_, free, err := repo.tryAdmitAdditionalMetadataWork(child, limit-(2<<20))
				if err != nil {
					drop()
					t.Fatal("second piece with another refresh waiting", err)
				}
				free()
				drop()
			}
			_, finish, err := repo.admitPublicationWork(refresh, limit)
			if err != nil {
				t.Fatal(err)
			}
			defer finish()
			if mode == "refresh" {
				if _, extra, err := repo.admitPublicationWork(first, limit); err == nil {
					extra()
					t.Fatal("two full-budget leases")
				}
				finish()
				close(gate)
				if !<-done {
					t.Fatal("second refresh did not resume")
				}
				_, drop, err := repo.admitPublicationWork(first, limit)
				if err != nil {
					t.Fatal(err)
				}
				drop()
			}
		})
	}
}
