package coordination

import (
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"

	"github.com/alicebob/miniredis/v2"
	redisclient "github.com/redis/go-redis/v9"
)

func TestRedisSharedRateLimitPresenceAndEvents(t *testing.T) {
	redisServer := miniredis.RunT(t)
	first := openTestRedis(t, redisServer.Addr())
	second := openTestRedis(t, redisServer.Addr())
	defer first.Close()
	defer second.Close()
	ctx := t.Context()

	for index := 0; index < 2; index++ {
		allowed, _, err := first.Allow(ctx, "login:127.0.0.1", 2, time.Minute)
		if err != nil || !allowed {
			t.Fatalf("rate limit attempt %d = %v, %v", index, allowed, err)
		}
	}
	allowed, retry, err := second.Allow(ctx, "login:127.0.0.1", 2, time.Minute)
	if err != nil || allowed || retry <= 0 {
		t.Fatalf("shared rate limit = allowed %v, retry %v, err %v", allowed, retry, err)
	}

	now := time.Now().UTC()
	viewer := domain.User{ID: "user_1", DisplayName: "User"}
	if _, err := first.UpdatePresence(ctx, "workspace", "client_1", domain.Presence{ClientID: "client_1", User: viewer, LastSeenAt: now}, time.Minute); err != nil {
		t.Fatal(err)
	}
	presence, err := second.UpdatePresence(ctx, "workspace", "client_2", domain.Presence{ClientID: "client_2", User: viewer, LastSeenAt: now.Add(time.Millisecond)}, time.Minute)
	if err != nil || len(presence) != 2 || presence[0].ClientID != "client_1" || presence[1].ClientID != "client_2" {
		t.Fatalf("shared presence = %#v, %v", presence, err)
	}
	presence, err = first.RemovePresence(ctx, "workspace", "client_1", time.Minute)
	if err != nil || len(presence) != 1 || presence[0].ClientID != "client_2" {
		t.Fatalf("presence removal = %#v, %v", presence, err)
	}
	if _, err := first.UpdatePresence(ctx, "workspace", "stale", domain.Presence{ClientID: "stale", User: viewer, LastSeenAt: now}, time.Minute); err != nil {
		t.Fatal(err)
	}
	seenKey, _ := first.presenceKeys("workspace")
	redisServer.ZAdd(seenKey, float64(now.Add(-2*time.Minute).UnixMilli()), "stale")
	presence, changed, err := second.CleanupPresence(ctx, "workspace", time.Minute)
	if err != nil || !changed || slices.ContainsFunc(presence, func(item domain.Presence) bool { return item.ClientID == "stale" }) {
		t.Fatalf("presence cleanup = %#v, changed %v, err %v", presence, changed, err)
	}

	received := make(chan EventEnvelope, 1)
	listenCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	listenErr := make(chan error, 1)
	go func() { listenErr <- second.Listen(listenCtx, func(event EventEnvelope) { received <- event }, nil) }()
	time.Sleep(20 * time.Millisecond)
	want := domain.RealtimeEvent{ID: "event_1", Type: "issue.updated", AggregateID: "issue_1", CreatedAt: now}
	if err := first.Publish(ctx, "workspace", want); err != nil {
		t.Fatal(err)
	}
	select {
	case event := <-received:
		if event.Workspace != "workspace" || event.Event.ID != want.ID || event.Source != first.InstanceID() {
			t.Fatalf("received event = %#v", event)
		}
	case err := <-listenErr:
		t.Fatalf("listener stopped: %v", err)
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for Redis event")
	}
}

// A dropped subscription is restored by the client, but what was published
// meanwhile is gone: Listen reports the resubscription so the caller resyncs.
func TestRedisListenReportsResubscription(t *testing.T) {
	redisServer := miniredis.RunT(t)
	client := openTestRedis(t, redisServer.Addr())
	defer client.Close()
	subscribed := make(chan bool, 4)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() { _ = client.Listen(ctx, func(EventEnvelope) {}, func(again bool) { subscribed <- again }) }()
	select {
	case again := <-subscribed:
		if again {
			t.Fatal("the first subscription was reported as a resubscription")
		}
	case <-time.After(time.Second):
		t.Fatal("the subscription was not reported")
	}
	redisServer.Close()
	if err := redisServer.Restart(); err != nil {
		t.Fatal(err)
	}
	select {
	case again := <-subscribed:
		if !again {
			t.Fatal("the restored subscription was not reported as a resubscription")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the restored subscription was not reported")
	}
}

func TestRedisWorkspaceLockSerializesClients(t *testing.T) {
	redisServer := miniredis.RunT(t)
	first := openTestRedis(t, redisServer.Addr())
	second := openTestRedis(t, redisServer.Addr())
	defer first.Close()
	defer second.Close()

	entered := make(chan struct{})
	release := make(chan struct{})
	firstDone := make(chan error, 1)
	go func() {
		firstDone <- first.WithWorkspaceLock(t.Context(), "workspace", func() error {
			close(entered)
			<-release
			return nil
		})
	}()
	<-entered
	var secondEntered atomic.Bool
	secondDone := make(chan error, 1)
	go func() {
		secondDone <- second.WithWorkspaceLock(t.Context(), "workspace", func() error {
			secondEntered.Store(true)
			return nil
		})
	}()
	time.Sleep(80 * time.Millisecond)
	if secondEntered.Load() {
		t.Fatal("second client entered while the workspace lock was held")
	}
	close(release)
	if err := <-firstDone; err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-secondDone:
		if err != nil || !secondEntered.Load() {
			t.Fatalf("second lock = entered %v, err %v", secondEntered.Load(), err)
		}
	case <-time.After(time.Second):
		t.Fatal("second client did not acquire the released lock")
	}
}

func TestRedisLeaderLockElectsSingleClient(t *testing.T) {
	redisServer := miniredis.RunT(t)
	first, second := openTestRedis(t, redisServer.Addr()), openTestRedis(t, redisServer.Addr())
	defer first.Close()
	defer second.Close()
	entered, release := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		_, err := first.WithLeaderLock(t.Context(), "deliveries", func() error { close(entered); <-release; return nil })
		done <- err
	}()
	<-entered
	secondRan := false
	acquired, err := second.WithLeaderLock(t.Context(), "deliveries", func() error { secondRan = true; return nil })
	if err != nil || acquired || secondRan {
		t.Fatalf("second leader = acquired %v ran %v err %v", acquired, secondRan, err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestClusterModeBuildsClusterClient(t *testing.T) {
	client, err := newRedisClient(Config{Mode: "cluster", Addrs: []string{"redis-1:6379", "redis-2:6379"}}, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if _, ok := client.(*redisclient.ClusterClient); !ok {
		t.Fatalf("cluster mode client = %T", client)
	}
}

func openTestRedis(t *testing.T, address string) *Redis {
	t.Helper()
	client, err := Open(t.Context(), Config{Mode: "standalone", Addrs: []string{address}, Prefix: "test", ConnectTimeout: time.Second, LockTTL: time.Second, LockWait: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func TestRedisWorkspaceLockBusyIsTypedError(t *testing.T) {
	redisServer := miniredis.RunT(t)
	holder := openTestRedis(t, redisServer.Addr())
	waiter := openTestRedis(t, redisServer.Addr())
	defer holder.Close()
	defer waiter.Close()
	waiter.lockWait = 50 * time.Millisecond

	entered, release := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- holder.WithWorkspaceLock(t.Context(), "workspace", func() error {
			close(entered)
			<-release
			return nil
		})
	}()
	<-entered
	err := waiter.WithWorkspaceLock(t.Context(), "workspace", func() error { return nil })
	deadline, cancel := context.WithTimeout(t.Context(), 25*time.Millisecond)
	defer cancel()
	ran := false
	deadlineErr := waiter.WithWorkspaceLock(deadline, "workspace", func() error {
		ran = true
		return nil
	})
	close(release)
	if !errors.Is(err, ErrWorkspaceLockBusy) {
		t.Fatalf("busy lock error = %v, want ErrWorkspaceLockBusy", err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if !errors.Is(deadlineErr, ErrWorkspaceLockBusy) || ran {
		t.Fatal("a deadline while waiting for the workspace lock must refuse before calling the writer")
	}
	if err := waiter.WithWorkspaceLock(t.Context(), "workspace", func() error {
		ran = true
		return nil
	}); err != nil || !ran {
		t.Fatal("the workspace lock must be available after release")
	}
}

func TestListReadRedisClient(t *testing.T) {
	if _, err := new(Redis).CountList(t.Context(), []string{"a"}, 1, time.Now(), time.Minute); err == nil {
		t.Fatal("expected unavailable list counter")
	}
	host := miniredis.RunT(t)
	cfg := Config{Mode: "standalone", Addrs: []string{host.Addr()}}
	cfg.Cache.Disabled, cfg.Cache.OpTimeout = true, time.Second
	c, err := Open(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	opts := c.listClient.(*redisclient.Client).Options()
	if !opts.ContextTimeoutEnabled || opts.MaxRetries != 0 || opts.DialerRetries != 1 || opts.DialTimeout > 100*time.Millisecond || opts.ReadTimeout > 100*time.Millisecond || opts.WriteTimeout > 100*time.Millisecond || opts.PoolTimeout > 100*time.Millisecond {
		t.Fatal("list client must bound waits and send each command once")
	}
	if _, err := c.CountList(t.Context(), []string{"a"}, 1, time.Now(), time.Minute); err != nil {
		t.Fatal(err)
	}
	cfg.Mode = "cluster"
	cluster, err := newRedisClient(cfg, 100*time.Millisecond, true)
	if err != nil {
		t.Fatal(err)
	}
	defer cluster.Close()
	options := cluster.(*redisclient.ClusterClient).Options()
	if !options.ContextTimeoutEnabled || options.MaxRedirects != 0 || options.MaxRetries != -1 || options.DialerRetries != 1 {
		t.Fatal("unexpected cluster retry policy")
	}
}
