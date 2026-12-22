package main

import (
	"context"
	"errors"
	"strings"
	"testing"

	"flow/api/internal/store"
)

func TestEventAccessParallel(t *testing.T) {
	repo := openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t))
	f := resourceAccessScaleFixture(t, repo)
	_, other := resourceAccessScaleJoin(t, f, "Stream Reader", "stream-reader@example.test", "member", f.data.Teams[0].ID)
	ws := f.data.Workspace.URLKey
	s := &server{store: repo, realtime: newRealtimeHub()}
	auth, err := s.readEventAuthority(t.Context(), ws)
	if err != nil || auth.epoch == "" {
		t.Fatalf("authority: %v", err)
	}
	policy, err := s.sharedEventPolicy(t.Context(), ws, auth.version)
	if err != nil {
		t.Fatal(err)
	}
	read := func(ctx context.Context, id string) error {
		a, err := s.cachedEventAccess(ctx, policy, auth, id, nil)
		if err != nil {
			return err
		}
		if a.PrincipalID != id || a.WorkspaceID != auth.version.WorkspaceID || a.AuthzEpoch != auth.epoch || a.SourceVersion() != auth.version {
			return errors.New("access binding changed")
		}
		return a.CheckCredential()
	}
	if err := read(t.Context(), other.ID); err != nil {
		t.Fatal(err)
	}
	cache := &s.realtime.rules.accesses
	checks, extra := 0, 0
	ctx := store.WithSQLStatementObserver(t.Context(), func(stmt string) {
		if !strings.Contains(stmt, "FROM workspace_memberships m JOIN auth_users") {
			return
		}
		checks++
		// The SQL read is still active. A cache hit must not need this
		// connection or wait for the cold reader to finish.
		if !cache.mu.TryLock() {
			t.Error("access cache mutex held during membership SQL")
			return
		}
		cache.mu.Unlock()
		hit := store.WithSQLStatementObserver(t.Context(), func(string) { extra++ })
		if err := read(hit, other.ID); err != nil {
			t.Error(err)
		}
		canceled, cancel := context.WithCancel(t.Context())
		cancel()
		if err := read(canceled, f.data.Viewer.ID); !errors.Is(err, context.Canceled) {
			t.Errorf("canceled duplicate: %v", err)
		}
	})
	if err := read(ctx, f.data.Viewer.ID); err != nil {
		t.Fatal(err)
	}
	if checks != 1 || extra != 0 {
		t.Fatalf("membership checks=%d hit SQL=%d", checks, extra)
	}
	if len(cache.entries) != 2 || len(cache.sources) != 1 || cache.sources[policy] != 2 || cache.bytes > eventAccessCacheBytes {
		t.Error("incorrect cache accounting")
	}
}

// Signal when a caller reaches the cancellable wait for its identity.
type eventAccessWaiting struct {
	context.Context
	waiting chan struct{}
}

func (c eventAccessWaiting) Done() <-chan struct{} {
	select {
	case c.waiting <- struct{}{}:
	default:
	}
	return c.Context.Done()
}

func TestEventAccessWaiters(t *testing.T) {
	repo := openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t))
	f := resourceAccessScaleFixture(t, repo)
	ws, id := f.data.Workspace.URLKey, f.data.Viewer.ID
	s := &server{store: repo, realtime: newRealtimeHub()}
	auth, err := s.readEventAuthority(t.Context(), ws)
	if err != nil || auth.epoch == "" {
		t.Fatalf("authority: %v", err)
	}
	policy, err := s.sharedEventPolicy(t.Context(), ws, auth.version)
	if err != nil {
		t.Fatal(err)
	}
	cache := &s.realtime.rules.accesses
	for _, cancelLeader := range []bool{false, true} {
		resetSyncAccessCache(s)
		started, release := make(chan struct{}), make(chan struct{})
		read := func(ctx context.Context) error {
			a, err := s.cachedEventAccess(ctx, policy, auth, id, nil)
			if err != nil {
				return err
			}
			if a.PrincipalID != id || a.AuthzEpoch != auth.epoch {
				return errors.New("incorrect access")
			}
			return a.CheckCredential()
		}
		lead, cancel := context.WithCancel(t.Context())
		lead = store.WithSQLStatementObserver(lead, func(stmt string) {
			if strings.Contains(stmt, "FROM workspace_memberships m JOIN auth_users") {
				close(started)
				<-release
			}
		})
		result := make(chan error, 1)
		go func() { result <- read(lead) }()
		select {
		case err := <-result:
			cancel()
			t.Fatalf("missing cold resolution: %v", err)
		case <-started:
		}
		follower := func(ctx context.Context) <-chan error {
			c := eventAccessWaiting{ctx, make(chan struct{}, 1)}
			done := make(chan error, 1)
			go func() { done <- read(c) }()
			select {
			case err := <-done:
				close(release)
				cancel()
				t.Fatalf("duplicate did not wait: %v", err)
			case <-c.waiting:
			}
			return done
		}
		short, stop := context.WithCancel(t.Context())
		stopped := follower(short)
		stop()
		if err := <-stopped; !errors.Is(err, context.Canceled) {
			t.Errorf("waiter cancellation: %v", err)
		}
		reads := 0
		waiting := follower(store.WithSQLStatementObserver(t.Context(), func(stmt string) {
			if strings.Contains(stmt, "FROM workspace_memberships m JOIN auth_users") {
				reads++
			}
		}))
		if cancelLeader {
			cancel()
		}
		close(release)
		first, second := <-result, <-waiting
		cancel()
		want := 0
		if cancelLeader {
			want = 1
		}
		if (first != nil) != cancelLeader || second != nil || reads != want || len(cache.builds) != 0 || len(cache.entries) != 1 || cache.sources[policy] != 1 {
			t.Fatalf("canceled leader=%t lead=%v next=%v reads=%d builds=%d", cancelLeader, first, second, reads, len(cache.builds))
		}
	}
}
