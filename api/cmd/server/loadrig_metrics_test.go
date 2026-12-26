//go:build loadtest

package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"flow/api/internal/coordination"

	"github.com/alicebob/miniredis/v2"

	"flow/api/internal/store"
)

func TestLoadRigProbeRedisSharedDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		time.Sleep(49 * time.Millisecond) // Simulated SQL probe.
		calls := 0
		lookup := func(got context.Context, workspace string) (int64, error) {
			calls++
			if got != ctx || workspace != "ws" {
				t.Fatal("lookup did not reuse the workspace and context")
			}
			time.Sleep(500 * time.Microsecond)
			return 7, nil
		}
		canceled, stop := context.WithCancel(ctx)
		stop()
		if got := loadRigProbeRedis(canceled, "ws", lookup); got != (loadRigRedisProbe{skipped: true, remaining: time.Millisecond}) || calls != 0 {
			t.Fatalf("already canceled: %+v, calls=%d", got, calls)
		}
		want := loadRigRedisProbe{version: 7, ok: true, remaining: time.Millisecond, elapsed: 500 * time.Microsecond}
		if got := loadRigProbeRedis(ctx, "ws", lookup); got != want || calls != 1 {
			t.Fatalf("live probe: %+v, calls=%d", got, calls)
		}
		failed := loadRigProbeRedis(ctx, "ws", func(ctx context.Context, _ string) (int64, error) {
			calls++
			<-ctx.Done()
			return 0, ctx.Err()
		})
		if failed != (loadRigRedisProbe{remaining: 500 * time.Microsecond, elapsed: 500 * time.Microsecond}) || calls != 2 {
			t.Fatalf("deadline during lookup: %+v, calls=%d", failed, calls)
		}
		if got := loadRigProbeRedis(ctx, "ws", lookup); got != (loadRigRedisProbe{skipped: true}) || calls != 2 {
			t.Fatalf("deadline before lookup: %+v, calls=%d", got, calls)
		}
	})
}

func TestLoadRigMetricsDuringStartup(t *testing.T) {
	t.Setenv("FLOW_LOADRIG_METRICS_ADDR", "127.0.0.1:0")
	t.Setenv("FLOW_RECORD_PEER_SYNC", "on")
	if diagnoseWorkspaceReload == nil {
		t.Fatal("reload hook was not installed during package init")
	}
	t.Cleanup(func() { loadRigGates.Store(nil) })
	addr, stop := startLoadRigMetrics()
	t.Cleanup(stop)
	if addr == "" {
		t.Fatal("metrics listener did not start")
	}
	client := &http.Client{Timeout: 5 * time.Second}
	t.Cleanup(client.CloseIdleConnections)
	metrics := func() loadRigProcessMetrics {
		t.Helper()
		resp, err := client.Get("http://" + addr + "/metrics")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var result loadRigProcessMetrics
		if err := json.NewDecoder(resp.Body).Decode(&result); err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("metrics returned HTTP %d: %v", resp.StatusCode, err)
		}
		return result
	}
	if result := metrics(); result.PID == 0 {
		t.Fatal("process metrics unavailable before opening the database")
	}

	repo, err := store.OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "metrics.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	redis := miniredis.RunT(t)
	coord, err := coordination.Open(t.Context(), coordination.Config{
		Mode: "standalone", Addrs: []string{redis.Addr()}, Prefix: "metrics-startup", ConnectTimeout: time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = coord.Close() })
	s := &server{store: repo, coordinator: coord,
		metadataGate:   newMetadataReadGate(2, 0, time.Second, time.Second),
		projectionGate: newMetadataReadGate(3, 0, time.Second, time.Second),
	}
	newTestHandler(t, s)
	observeLoadRigGates(s)
	const refusal = loadRigFreshnessRefusalPrefix + "unmatched"
	before := metrics().Counters[refusal]
	w := httptest.NewRecorder()
	s.workspaceCheckResult(w, httptest.NewRequest(http.MethodGet, "/", nil), "test-workspace", workspaceCheckStart(), context.DeadlineExceeded)
	if w.Code != http.StatusServiceUnavailable || metrics().Counters[refusal] != before+1 {
		t.Fatal("startup workspace refusal was not recorded")
	}
	if _, err := s.waitForPeerRefresh(t.Context(), "test-workspace"); err != nil {
		t.Fatalf("peer refresh during coordination start: %v", err)
	}
	result := metrics()
	if result.Counters["bootstrap.limit"] != 2 || result.Counters["resource.limit"] != 3 {
		t.Fatal("metrics response is missing the bootstrap and resource gate limits")
	}
}
