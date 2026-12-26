//go:build loadtest

package coordination

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	redisclient "github.com/redis/go-redis/v9"
)

type lockWaitHook struct {
	scaleRedisHook
	contended func()
}

func (h *lockWaitHook) ProcessHook(next redisclient.ProcessHook) redisclient.ProcessHook {
	return func(ctx context.Context, cmd redisclient.Cmder) error {
		err := next(ctx, cmd)
		if set, ok := cmd.(*redisclient.BoolCmd); ok && set.Name() == "set" && err == nil && !set.Val() {
			h.contended()
		}
		return err
	}
}

// The Redis workspace lock is counted under the route that took it:
// acquisitions, the ones that waited for another holder, and the waits that
// ended busy. Work outside a request counts as background.
func TestWorkspaceLockCountsByRoute(t *testing.T) {
	redisServer := miniredis.RunT(t)
	holder := openTestRedis(t, redisServer.Addr())
	waiter := openTestRedis(t, redisServer.Addr())
	defer holder.Close()
	defer waiter.Close()
	const holderRoute, waiterRoute, busyRoute = "PATCH /api/test-lock-stats/{id}", "POST /api/test-lock-stats", "DELETE /api/test-lock-stats/{id}"
	before := WorkspaceLockCounters()
	delta := func(route, field string) int64 {
		key := WorkspaceLockCounterPrefix + route + " " + field
		return WorkspaceLockCounters()[key] - before[key]
	}

	entered, release := make(chan struct{}), make(chan struct{})
	held := make(chan error, 1)
	go func() {
		held <- holder.WithWorkspaceLock(WithRoute(t.Context(), holderRoute), "stats-workspace", func() error {
			close(entered)
			<-release
			return nil
		})
	}()
	select {
	case <-entered:
	case err := <-held:
		t.Fatalf("holder did not enter: %v", err)
	}
	unlock := sync.OnceFunc(func() { close(release) })
	defer unlock()
	busy := openTestRedis(t, redisServer.Addr())
	defer busy.Close()
	busy.lockWait = 30 * time.Millisecond
	if err := busy.WithWorkspaceLock(WithRoute(t.Context(), busyRoute), "stats-workspace", func() error { return nil }); err == nil {
		t.Fatal("a waiter past its lock wait must be refused")
	}
	// Measure the remaining hold from the waiter's first refused SET.
	waiter.client.AddHook(&lockWaitHook{contended: sync.OnceFunc(func() {
		time.AfterFunc(60*time.Millisecond, unlock)
	})})
	if err := waiter.WithWorkspaceLock(WithRoute(t.Context(), waiterRoute), "stats-workspace", func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	if err := <-held; err != nil {
		t.Fatal(err)
	}
	if err := holder.WithWorkspaceLock(context.Background(), "stats-workspace", func() error { return nil }); err != nil {
		t.Fatal(err)
	}

	for _, check := range []struct {
		route, field string
		want         int64
	}{
		{holderRoute, "acquisitions", 1}, {holderRoute, "waited", 0}, {holderRoute, "busy", 0},
		{waiterRoute, "acquisitions", 1}, {waiterRoute, "waited", 1}, {waiterRoute, "busy", 0},
		{busyRoute, "acquisitions", 0}, {busyRoute, "busy", 1},
		{BackgroundRoute, "acquisitions", 1},
	} {
		if got := delta(check.route, check.field); got != check.want {
			t.Errorf("%s %s = %d, want %d", check.route, check.field, got, check.want)
		}
	}
	if got := delta(waiterRoute, "waitNanos"); got < int64(50*time.Millisecond) {
		t.Errorf("waiter's wait = %v, want at least the holder's remaining hold", time.Duration(got))
	}
	if got := delta(holderRoute, "holdNanos"); got < int64(50*time.Millisecond) {
		t.Errorf("holder's hold = %v, want at least 50ms", time.Duration(got))
	}
}

// Provider configuration is shared only by that provider in that workspace.
// A workspace write made inside the callback must retain its original route.
func TestWorkspaceLockCountsProviderSeparately(t *testing.T) {
	s := miniredis.RunT(t)
	client := openTestRedis(t, s.Addr())
	defer client.Close()
	const route = "POST /probe/chat-delivery"
	const configKey = "chat-configuration-0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	ctx := WithRoute(t.Context(), route)
	before := WorkspaceLockCounters()
	if err := client.WithWorkspaceLock(ctx, configKey, func() error {
		return client.WithWorkspaceLock(ctx, "test-workspace", func() error { return nil })
	}); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"chat-configuration-not-a-digest", configKey[:len(configKey)-1] + "z"} {
		if err := client.WithWorkspaceLock(ctx, key, func() error { return nil }); err != nil {
			t.Fatal(err)
		}
	}
	after := WorkspaceLockCounters()
	for name, want := range map[string]int64{"chat-configuration " + route: 1, route: 3} {
		key := WorkspaceLockCounterPrefix + name + " acquisitions"
		if n := after[key] - before[key]; n != want {
			t.Errorf("%s = %d, want %d", name, n, want)
		}
	}
}
