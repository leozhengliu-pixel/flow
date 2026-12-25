package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/store"
)

func repairFixture(t *testing.T) (scalePlatformFixture, documentSaves) {
	t.Helper()
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	if config.Driver == "sqlite" {
		config.MaxOpenConns = 1
	}
	f := resourceAccessScaleFixture(t, openScaleServerTestStore(t, config))
	d := newDocumentSaves(t, f.admin, f.host, f.data.Workspace.URLKey, f.data.Teams[0].ID)
	if err := f.repository.RefreshUnpublishedWorkspace(t.Context(), d.workspace); err != nil {
		t.Fatal(err)
	}
	return f, d
}

// Observe the mark and SQL boundary only. No request can help the worker.
func awaitRepair(t *testing.T, repo *store.SQLiteStore, ws string, limit time.Duration) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), limit)
	defer cancel()
	for {
		if !repo.WorkspaceUnpublished(ws) && repo.InstalledWorkspaceCurrent(ctx, ws) {
			return
		}
		select {
		case <-time.After(5 * time.Millisecond):
		case <-ctx.Done():
			t.Fatalf("copy did not reach SQL within %v, marked %t", limit, repo.WorkspaceUnpublished(ws))
		}
	}
}

func TestBackgroundRepairOverlap(t *testing.T) {
	for _, mode := range []string{"standalone", "off", "on"} {
		t.Run(mode, func(t *testing.T) {
			var f scalePlatformFixture
			var second *httptest.Server
			if mode == "standalone" {
				config := platformDatabaseFixtureScaleDatabaseConfig(t)
				if config.Driver == "sqlite" {
					config.MaxOpenConns = 1
				}
				f = resourceAccessScaleFixture(t, openScaleServerTestStore(t, config))
				peer := &server{store: openScaleServerTestStore(t, config), uploadPath: t.TempDir()}
				second = httptest.NewServer(newTestHandler(t, peer))
				t.Cleanup(second.Close)
			} else {
				t.Setenv("FLOW_RECORD_PEER_SYNC", mode)
				peers := newScalePeerServers(t)
				f = scaleCreateFixture(t, peers.stores[0], peers.servers[0], peers.first)
				peers.stopListening(0)
				second = peers.second
			}
			ws := f.data.Workspace.URLKey
			first := newDocumentSaves(t, f.admin, f.host, ws, f.data.Teams[0].ID)
			next := newDocumentSaves(t, f.admin, f.host, ws, f.data.Teams[0].ID)
			if err := f.repository.RefreshUnpublishedWorkspace(t.Context(), ws); err != nil {
				t.Fatal(err)
			}
			sign, _ := first.session(f.admin)
			first.host = second
			// The second server commits during the local save.
			// Its notification cannot help the local installation.
			var unlock func()
			restore := store.SetResidentWriteBeforeCommitForTesting(func() {
				if unlock == nil {
					unlock = func() {}
					if w := first.save(t.Context(), sign, `{"title":"Peer"}`); w.Code != http.StatusOK {
						t.Fatalf("peer save status %d", w.Code)
					}
					unlock = f.repository.HoldWriteLockForTesting()
					t.Cleanup(unlock)
				}
			})
			defer restore()
			w := next.save(t.Context(), sign, `{"title":"Local"}`)
			if unlock == nil || w.Code != http.StatusOK {
				t.Fatalf("overlap %t, save status %d", unlock != nil, w.Code)
			}
			unlock()
			awaitRepair(t, f.repository, ws, time.Second)
		})
	}
}

func missRepairSave(t *testing.T, f scalePlatformFixture, d documentSaves, n int) func() {
	t.Helper()
	sign, _ := d.session(f.admin)
	var unlock func()
	defer store.SetResidentWriteBeforeCommitForTesting(func() {
		if unlock == nil {
			unlock = f.repository.HoldWriteLockForTesting()
			t.Cleanup(unlock)
		}
	})()
	w := d.save(t.Context(), sign, fmt.Sprintf(`{"title":"Save %d"}`, n))
	if unlock == nil || w.Code != http.StatusOK || !f.repository.WorkspaceUnpublished(d.workspace) {
		t.Fatalf("save %d status %d, expected a missed install", n, w.Code)
	}
	return unlock
}

func repairAttempts(t *testing.T) *atomic.Int64 {
	t.Helper()
	var attempts atomic.Int64
	prev := diagnoseWorkspaceReload
	t.Cleanup(func() { diagnoseWorkspaceReload = prev })
	diagnoseWorkspaceReload = func(_ time.Time, _ time.Duration, trace store.WorkspaceReloadTrace, _ error) {
		attempts.Add(int64(trace.DeltaAttempts))
		if trace.FullAttempts != 0 {
			t.Error("unexpected full reload")
		}
	}
	return &attempts
}

func TestBackgroundRepairBackoff(t *testing.T) {
	attempts := repairAttempts(t)
	f, d := repairFixture(t)
	repo := f.repository
	unlock := missRepairSave(t, f, d, 1)
	restore := repo.SetMetadataWorkLimitForTesting(1)
	defer restore()
	unlock()
	<-time.After(2 * time.Second)
	if n := attempts.Load(); n < 5 || n > 24 || !repo.WorkspaceUnpublished(d.workspace) {
		t.Errorf("persistent refusal: %d attempts, marked %t", n, repo.WorkspaceUnpublished(d.workspace))
	}
	restore()
	awaitRepair(t, repo, d.workspace, 2*time.Second)
}

func TestBackgroundRepairSteady(t *testing.T) {
	attempts := repairAttempts(t)
	f, d := repairFixture(t)
	current := 0
	tick := time.NewTicker(40 * time.Millisecond)
	defer tick.Stop()
	for i := range 50 {
		missRepairSave(t, f, d, i)()
		<-tick.C
		if !f.repository.WorkspaceUnpublished(d.workspace) && f.repository.InstalledWorkspaceCurrent(t.Context(), d.workspace) {
			current++
		}
	}
	if n := attempts.Load(); current < 45 || n < 45 || n > 200 {
		t.Fatalf("current %d/50, delta attempts %d", current, n)
	}
}

func TestBackgroundRepairLifetime(t *testing.T) {
	for _, remove := range []bool{true, false} {
		t.Run(fmt.Sprint("delete=", remove), func(t *testing.T) {
			f, d := repairFixture(t)
			s := f.service
			unlock := missRepairSave(t, f, d, 1)
			v := &s.workspaceVersions
			v.mu.Lock()
			load := v.loading[d.workspace]
			v.mu.Unlock()
			if load == nil {
				t.Fatal("missing worker")
			}
			select {
			case <-load.done:
			case <-time.After(2 * time.Second):
				t.Fatal("worker did not release slot")
			}
			b := s.backgroundWork()
			timers := func() int {
				b.mu.Lock()
				defer b.mu.Unlock()
				return len(b.timers)
			}
			if timers() != 1 {
				t.Errorf("expected one retry timer, got %d", timers())
			}
			unlock()
			if remove {
				if err := f.repository.DeleteWorkspace(workspaceFixtureContext(t.Context()), d.workspace); err != nil {
					t.Fatal(err)
				}
				f.resources.workspaces = nil
			} else if err := s.Shutdown(t.Context()); err != nil {
				t.Fatal(err)
			}
			v.mu.Lock()
			active := v.loading[d.workspace] != nil
			v.mu.Unlock()
			if active || timers() != 0 {
				t.Fatalf("worker active %t, timers %d", active, timers())
			}
		})
	}
}

// Let the next commit arrive after a successful refresh but before its
// worker releases the slot. Only the writer pauses between bursts.
func TestBackgroundRepairProgress(t *testing.T) {
	var attempts atomic.Int64
	next := make(chan struct{})
	prev := diagnoseWorkspaceReload
	t.Cleanup(func() { diagnoseWorkspaceReload = prev })
	f, d := repairFixture(t)
	defer close(next)
	diagnoseWorkspaceReload = func(_ time.Time, _ time.Duration, trace store.WorkspaceReloadTrace, err error) {
		attempts.Add(int64(trace.DeltaAttempts))
		if err != nil || trace.FullAttempts != 0 {
			t.Errorf("repair: %v, full %d", err, trace.FullAttempts)
		}
		if !f.repository.WorkspaceUnpublished(d.workspace) {
			<-next
		}
	}
	current := 0
	for burst := range 20 {
		tick := time.NewTicker(10 * time.Millisecond)
		for i := range 10 {
			<-tick.C
			missRepairSave(t, f, d, burst*10+i)()
			select {
			case next <- struct{}{}:
			default:
			}
		}
		tick.Stop()
		<-time.After(20 * time.Millisecond)
		if !f.repository.WorkspaceUnpublished(d.workspace) && f.repository.InstalledWorkspaceCurrent(t.Context(), d.workspace) {
			current++
		}
	}
	if n := attempts.Load(); current < 18 || n < 18 || n > 400 {
		t.Fatalf("current %d/20 after writer pauses, attempts %d", current, n)
	}
}
