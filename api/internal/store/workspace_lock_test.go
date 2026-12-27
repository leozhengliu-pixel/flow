package store

import (
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/coordination"
	"flow/api/internal/domain"
	"flow/api/internal/idgen"

	"github.com/alicebob/miniredis/v2"
	redisserver "github.com/alicebob/miniredis/v2/server"
)

func TestWorkspaceLockCommitAndRelease(t *testing.T) {
	cache := miniredis.RunT(t)
	locks, err := coordination.Open(t.Context(), coordination.Config{Mode: "standalone", Addrs: []string{cache.Addr()}, LockTTL: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	defer locks.Close()
	var refused atomic.Int32
	cache.Server().SetPreHook(func(peer *redisserver.Peer, cmd string, args ...string) bool {
		// Only the unlock script takes a single lock key and just the token.
		if (cmd == "EVALSHA" || cmd == "EVAL") && len(args) == 4 && strings.Contains(args[2], ":lock:") {
			refused.Add(1)
			peer.WriteError("ERR release unavailable")
			return true
		}
		return false
	})
	lockCount := func() int32 {
		var count int32
		for _, key := range cache.Keys() {
			if strings.Contains(key, ":lock:") {
				count++
			}
		}
		return count
	}
	checkRelease := func(t *testing.T, want int32) {
		t.Helper()
		if got := refused.Swap(0); got != want {
			t.Errorf("refused %d releases, want %d", got, want)
		}
		if got := lockCount(); got != want {
			t.Errorf("found %d keys before expiry, want %d", got, want)
		}
		cache.FastForward(2 * time.Minute)
		if lockCount() != 0 {
			t.Error("lock did not expire")
		}
	}
	t.Run("write", func(t *testing.T) {
		f, view, workspace := scaleColdWriteFixture(t)
		view.SetWorkspaceCoordinator(locks)
		var events, hooks []string
		view.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) { events = append(events, event.ID) })
		view.SetWebhookSink(func(_ string, event domain.DomainEvent) { hooks = append(hooks, event.ID) })
		err := view.withColdFullMutation(t.Context(), workspace, "application_policy.updated", nil, func(data *domain.Bootstrap) (string, error) {
			data.Settings["cold-write-target"] = map[string]any{"value": "after"}
			return "", nil
		})
		var row map[string]string
		if decode := json.Unmarshal(scaleColdWriteRow(t, f, workspace), &row); decode != nil {
			t.Fatal(decode)
		}
		if err != nil || row["value"] != "after" || len(events) != 1 || len(hooks) != 1 || events[0] != hooks[0] {
			t.Errorf("committed value=%q realtime=%d hooks=%d err=%v", row["value"], len(events), len(hooks), err)
		}
		checkRelease(t, 1)
	})
	t.Run("rename", func(t *testing.T) {
		f := journalScaleDatabase(t)
		ctx := WithColdWork(ContextWithActor(t.Context(), f.data.Viewer), "rename workspace")
		old := idgen.New("before-")
		data, err := f.CreateWorkspace(ctx, "Before", old, "us")
		if err != nil {
			t.Fatal(err)
		}
		renamed := data.Workspace
		renamed.URLKey = idgen.New("after-")
		f.SetWorkspaceCoordinator(locks)
		defer func() {
			f.SetWorkspaceCoordinator(nil)
			f.SetRealtimeSink(nil)
			key := old
			if f.HasWorkspace(renamed.URLKey) {
				key = renamed.URLKey
			}
			if err := f.DeleteWorkspace(ctx, key); err != nil {
				t.Error(err)
			}
		}()
		var events []domain.RealtimeEvent
		f.SetRealtimeSink(func(key string, event domain.RealtimeEvent) {
			if key != renamed.URLKey || event.Type != "workspace.updated" || event.AggregateID != renamed.ID {
				t.Error("unexpected rename event")
			}
			events = append(events, event)
		})
		updated, err := f.UpdateWorkspace(ctx, old, renamed)
		var key string
		if readErr := f.db.QueryRowContext(ctx, "SELECT workspace_key FROM workspace_states WHERE workspace_id=?", renamed.ID).Scan(&key); readErr != nil {
			t.Fatal(readErr)
		}
		if err != nil || key != renamed.URLKey || updated.Workspace.URLKey != key || len(events) != 1 {
			t.Errorf("stored key=%q returned key=%q realtime=%d err=%v", key, updated.Workspace.URLKey, len(events), err)
		}
		checkRelease(t, 2)
	})
	t.Run("action error", func(t *testing.T) {
		failure := errors.New("write refused")
		if err := locks.WithWorkspaceLock(t.Context(), "write", func() error { return failure }); err != failure {
			t.Errorf("lost action error: %v", err)
		}
		checkRelease(t, 1)
	})
}
