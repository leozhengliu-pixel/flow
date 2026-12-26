package main

import (
	"context"
	"testing"
	"time"

	"flow/api/internal/idgen"
)

func TestLoopWorkspaceSlotRetirement(t *testing.T) {
	registry := (&server{}).loopRunRegistry()
	for range 2 {
		if err := registry.reserve("workspace", loopRunLimits{}); err != nil {
			t.Fatal(err)
		}
	}
	registry.unreserve("workspace")
	if registry.perWorkspace["workspace"] != 1 {
		t.Fatal("lost an active reservation")
	}
	registry.unreserve("workspace")
	if len(registry.perWorkspace) != 0 || registry.total != 0 {
		t.Fatal("last reservation left a workspace counter")
	}
}

func TestMemberDirectoryExpiryReplacement(t *testing.T) {
	key := idgen.New("directory-")
	defer memberDirectories.Delete(key)
	now := time.Now()
	memberDirectories.Store(key, &cachedMemberDirectory{loadedAt: now.Add(-memberDirectoryTTL)})
	observed, _ := memberDirectories.Load(key)
	memberDirectories.Store(key, &cachedMemberDirectory{loadedAt: now, directory: memberDirectory{epoch: "fresh"}})
	expireMemberDirectory(key, observed, now)
	if _, ok := cachedMemberDirectoryAt(key, "fresh"); !ok {
		t.Fatal("expiry did not preserve the refreshed directory")
	}
}

func TestWorkspaceCacheExpiry(t *testing.T) {
	f, key := routeTemperatureGuardFixture(t)
	s := &server{store: f.repository}
	now := time.Now()
	expired, active := idgen.New("expired-"), idgen.New("active-")
	for _, k := range []string{expired, active} {
		at := now
		if k == expired {
			at = now.Add(-time.Hour)
		}
		memberDirectories.Store(k, &cachedMemberDirectory{loadedAt: at})
		defer memberDirectories.Delete(k)
		s.triageUpgrades.Store(triageRunKey(key, k), at)
		loopGuards.mu.Lock()
		loopGuards.recent[k] = at
		loopGuards.mu.Unlock()
		chatJSAPITickets.Lock()
		chatJSAPITickets.items[k] = chatCachedToken{ExpiresAt: at.Add(time.Minute)}
		chatJSAPITickets.Unlock()
		t.Cleanup(func() {
			loopGuards.mu.Lock()
			delete(loopGuards.recent, k)
			loopGuards.mu.Unlock()
			chatJSAPITickets.Lock()
			delete(chatJSAPITickets.items, k)
			chatJSAPITickets.Unlock()
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	s.settingsLastSweep.Store(now.Unix() / 60)
	_ = s.runDeliverySchedulerTick(ctx)
	for _, k := range []string{expired, active} {
		want := k == active
		_, directory := memberDirectories.Load(k)
		_, upgrade := s.triageUpgrades.Load(triageRunKey(key, k))
		loopGuards.mu.Lock()
		_, recent := loopGuards.recent[k]
		loopGuards.mu.Unlock()
		chatJSAPITickets.Lock()
		_, ticket := chatJSAPITickets.items[k]
		chatJSAPITickets.Unlock()
		if directory != want || upgrade != want || recent != want || ticket != want {
			t.Errorf("retained directory=%t upgrade=%t cooldown=%t ticket=%t, want %t", directory, upgrade, recent, ticket, want)
		}
	}
}
