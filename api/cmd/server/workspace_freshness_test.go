package main

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"flow/api/internal/coordination"
	"flow/api/internal/domain"
	"flow/api/internal/store"

	"github.com/alicebob/miniredis/v2"
)

type reloadWaitContext struct {
	context.Context
	waiting chan struct{}
	once    sync.Once
}

func (c *reloadWaitContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.waiting) })
	return c.Context.Done()
}

func TestBoundedWorkspaceReloadWaitsForTarget(t *testing.T) {
	f, workspace := routeTemperatureGuardFixture(t)
	redis := miniredis.RunT(t)
	coordinator, err := coordination.Open(t.Context(), coordination.Config{
		Mode: "standalone", Addrs: []string{redis.Addr()}, Prefix: "shared-reload", ConnectTimeout: time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = coordinator.Close() })
	s := &server{store: f.probe, coordinator: coordinator}
	for range 2 {
		if _, err := coordinator.CacheIncr(t.Context(), s.workspaceVersionKey(workspace)); err != nil {
			t.Fatal(err)
		}
	}

	older := &workspaceReload{done: make(chan struct{})}
	s.workspaceVersions.loading = map[string]*workspaceReload{workspace: older}
	timeout, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	ctx := &reloadWaitContext{Context: timeout, waiting: make(chan struct{})}
	finished := make(chan error, 1)
	go func() { finished <- s.reloadWorkspaceTo(ctx, workspace, 2) }()
	select {
	case <-ctx.waiting:
	case <-timeout.Done():
		t.Fatal("reader did not join the in-flight reload")
	}
	s.workspaceVersions.mu.Lock()
	s.workspaceVersions.applied[workspace] = 1
	delete(s.workspaceVersions.loading, workspace)
	close(older.done)
	s.workspaceVersions.mu.Unlock()
	if err := <-finished; err != nil {
		t.Fatal(err)
	}
	if installed := s.workspaceVersions.current(workspace); installed != 2 {
		t.Fatalf("reader returned at version %d, want at least 2", installed)
	}
}

func TestWorkspaceReloadPanicBecomesRequestError(t *testing.T) {
	f, workspace := routeTemperatureGuardFixture(t)
	redis := miniredis.RunT(t)
	coordinator, err := coordination.Open(t.Context(), coordination.Config{
		Mode: "standalone", Addrs: []string{redis.Addr()}, Prefix: "reload-panic", ConnectTimeout: time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = coordinator.Close() })
	s := &server{
		store:       f.probe,
		coordinator: coordinator,
		reloadWorkspaceFn: func(context.Context, string) error {
			panic("reload failure")
		},
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	err = s.reloadWorkspaceTo(ctx, workspace, 1)
	if err == nil || err.Error() != "workspace reload failed" {
		t.Fatalf("reload panic returned %v, want a request error", err)
	}
	if got := s.workspaceVersions.current(workspace); got != 0 {
		t.Fatalf("panicking reload advanced version to %d", got)
	}
}

// The shared freshness reload installs other servers' commits, so it runs
// as a peer install (ahead of queued local writers); the request that
// started it is not marked.
func TestWorkspaceReloadRunsAsPeerInstall(t *testing.T) {
	f, workspace := routeTemperatureGuardFixture(t)
	redis := miniredis.RunT(t)
	coordinator, err := coordination.Open(t.Context(), coordination.Config{
		Mode: "standalone", Addrs: []string{redis.Addr()}, Prefix: "reload-peer", ConnectTimeout: time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = coordinator.Close() })
	marked := make(chan bool, 1)
	s := &server{
		store:       f.probe,
		coordinator: coordinator,
		reloadWorkspaceFn: func(ctx context.Context, _ string) error {
			marked <- store.PeerInstall(ctx)
			return nil
		},
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := s.reloadWorkspaceTo(ctx, workspace, 1); err != nil {
		t.Fatal(err)
	}
	if !<-marked {
		t.Fatal("the shared freshness reload is not a peer install")
	}
	if store.PeerInstall(ctx) {
		t.Fatal("the requesting context was marked as a peer install")
	}
}

func TestWorkspaceFreshnessDeadlineProbeAcceptsOnlyCurrentState(t *testing.T) {
	f, workspace := routeTemperatureGuardFixture(t)
	for _, test := range []struct {
		name        string
		mutate      bool
		wantCurrent bool
		wantErr     error
	}{
		{name: "current", wantCurrent: true, wantErr: nil},
		{name: "stale", mutate: true, wantErr: context.DeadlineExceeded},
	} {
		t.Run(test.name, func(t *testing.T) {
			if test.mutate {
				if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "freshness.stale", "", nil, func(data *domain.Bootstrap) error {
					data.Workspace.Name = "freshness-stale"
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			load := &workspaceReload{done: make(chan struct{})}
			s := &server{
				store: f.probe,
				workspaceVersions: workspaceVersions{
					loading: map[string]*workspaceReload{workspace: load},
				},
			}
			ctx, cancel := context.WithTimeout(t.Context(), time.Millisecond)
			defer cancel()
			current, err := s.waitForPeerRefresh(ctx, workspace)
			if current != test.wantCurrent {
				t.Fatalf("waitForPeerRefresh current=%t, want %t", current, test.wantCurrent)
			}
			if !errors.Is(err, test.wantErr) {
				t.Fatalf("waitForPeerRefresh returned %v, want %v", err, test.wantErr)
			}
		})
	}
}

func TestWorkspaceFreshnessDeadlineProbeHandlesCompletedRefreshRace(t *testing.T) {
	for _, test := range []struct {
		name        string
		mutate      bool
		wantCurrent bool
		wantErr     error
	}{
		{name: "current", wantCurrent: true},
		{name: "stale", mutate: true, wantErr: context.DeadlineExceeded},
	} {
		t.Run(test.name, func(t *testing.T) {
			f, workspace := routeTemperatureGuardFixture(t)
			if test.mutate {
				if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "freshness.race", "", nil, func(data *domain.Bootstrap) error {
					data.Workspace.Name = "freshness-race-stale"
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			load := &workspaceReload{done: make(chan struct{})}
			close(load.done)
			s := &server{
				store: f.probe,
				workspaceVersions: workspaceVersions{
					loading: map[string]*workspaceReload{workspace: load},
				},
			}
			ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Millisecond))
			defer cancel()
			current, err := s.waitForPeerRefresh(ctx, workspace)
			if current != test.wantCurrent {
				t.Fatalf("waitForPeerRefresh current=%t, want %t", current, test.wantCurrent)
			}
			if !errors.Is(err, test.wantErr) {
				t.Fatalf("waitForPeerRefresh returned %v, want %v", err, test.wantErr)
			}
		})
	}
}

func TestLegacyWorkspaceFreshnessDeadlineProbeAcceptsOnlyCurrentState(t *testing.T) {
	for _, test := range []struct {
		name        string
		mutate      bool
		wantCurrent bool
	}{
		{name: "current", wantCurrent: true},
		{name: "stale", mutate: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			f, workspace := routeTemperatureGuardFixture(t)
			if test.mutate {
				if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "freshness.legacy-stale", "", nil, func(data *domain.Bootstrap) error {
					data.Workspace.Name = "freshness-legacy-stale"
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			s := &server{store: f.probe}
			err := s.reloadWorkspaceDeadlineResult(workspace, 7, context.DeadlineExceeded)
			if test.wantCurrent {
				if err != nil {
					t.Fatalf("current legacy freshness returned %v", err)
				}
				if got := s.workspaceVersions.current(workspace); got != 7 {
					t.Fatalf("recorded Redis version = %d, want 7", got)
				}
			} else if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("stale legacy freshness returned %v, want deadline", err)
			}
		})
	}
}

func TestSharedPeerRefreshInstall(t *testing.T) {
	s := &server{}
	t.Cleanup(func() { <-s.backgroundWork().stop() })
	const workspace = "shared-refresh"
	entered := make(chan context.Context, 1)
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	refused := errors.New("peer snapshot raced")
	refresh := func(ctx context.Context, key string) error {
		if key != workspace {
			t.Errorf("unexpected key %q", key)
		}
		entered <- ctx
		select {
		case <-release:
			return refused
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	load := s.startPeerRefresh(workspace, refresh)
	var worker context.Context
	select {
	case worker = <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("peer worker did not start")
	}
	if !store.PeerInstall(worker) || store.PeerInstall(s.workerContext()) {
		t.Fatal("only the shared refresh should run as a peer install")
	}
	if _, ok := worker.Deadline(); !ok {
		t.Fatal("missing peer reload deadline")
	}
	request, cancel := context.WithCancel(t.Context())
	cancel()
	if current, err := s.waitForPeerRefresh(request, workspace); current || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled waiter returned current=%v err=%v", current, err)
	}
	if other := s.startWorkspacePeerRefresh(workspace); other != load || worker.Err() != nil {
		t.Fatal("abandoned request displaced the shared refresh")
	}
	unblock()
	<-load.done
	if !errors.Is(load.err, refused) || s.workspaceVersions.current(workspace) != 0 {
		t.Fatalf("failed peer refresh published progress or lost error: %v", load.err)
	}
}

func TestWorkspaceReloadSuccessor(t *testing.T) {
	t.Setenv("FLOW_RECORD_PEER_SYNC", "off")
	for _, mode := range []string{"installed", "behind", "reset", "failed", "cancelled"} {
		t.Run(mode, func(t *testing.T) {
			f := scaleNewFixture(t, 1)
			s, ws := f.service, f.workspace
			event := scaleRename(t, f, "later commit")
			if mode != "behind" {
				if err := f.peer.ReloadWorkspace(t.Context(), ws); err != nil {
					t.Fatal(err)
				}
				if !f.peer.InstalledProjectEventsCover(t.Context(), ws, event.Seq) {
					t.Fatal("missing installed boundary")
				}
			}
			for range 2 {
				if _, err := s.coordinator.CacheIncr(t.Context(), s.workspaceVersionKey(ws)); err != nil {
					t.Fatal(err)
				}
			}
			older := &workspaceReload{done: make(chan struct{})}
			v := &s.workspaceVersions
			v.loading = map[string]*workspaceReload{ws: older}
			reload := errors.New("second build")
			s.reloadWorkspaceFn = func(context.Context, string) error { return reload }
			timeout, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			ctx := &reloadWaitContext{Context: timeout, waiting: make(chan struct{})}
			finished := make(chan error, 1)
			go func() { finished <- s.reloadWorkspaceTo(ctx, ws, 2) }()
			select {
			case <-ctx.waiting:
			case <-timeout.Done():
				t.Fatal("missing follower")
			}
			want, applied := reload, int64(1)
			switch mode {
			case "installed":
				want, applied = nil, 2
			case "reset":
				f.redis.FlushAll()
			case "failed":
				older.err = errors.New("initial reload")
				want = older.err
			case "cancelled":
				cancel()
				want = context.Canceled
			}
			v.mu.Lock()
			v.applied[ws] = 1
			delete(v.loading, ws)
			close(older.done)
			v.mu.Unlock()
			if err := <-finished; !errors.Is(err, want) || v.current(ws) != applied {
				t.Fatalf("reload=%v applied=%d, want %v/%d", err, v.current(ws), want, applied)
			}
		})
	}
}
