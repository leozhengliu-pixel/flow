package main

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func repairFixture(t *testing.T) (scalePlatformFixture, documentSaves) {
	t.Helper()
	return repairFixtureAt(t, repairDatabaseConfig(t))
}

func repairDatabaseConfig(t *testing.T) store.DatabaseConfig {
	t.Helper()
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	if config.Driver == "sqlite" {
		config.MaxOpenConns = 1
	}
	return config
}

func repairFixtureAt(t *testing.T, config store.DatabaseConfig) (scalePlatformFixture, documentSaves) {
	t.Helper()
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
	for _, mode := range []string{"standalone", "off", "on", "shadow"} {
		t.Run(mode, func(t *testing.T) {
			var f scalePlatformFixture
			var second *httptest.Server
			if mode == "standalone" {
				config := repairDatabaseConfig(t)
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
			if f.service.copyFollowsPeers() {
				if f.repository.WorkspaceUnpublished(ws) {
					t.Fatal("peer save requested a repair")
				}
				if err := f.service.ensureCurrentWorkspace(t.Context(), ws); err != nil {
					t.Fatal(err)
				}
			}
			awaitRepair(t, f.repository, ws, time.Second)
		})
	}
}

func missRepairSave(t *testing.T, f scalePlatformFixture, d documentSaves, n int) func() {
	t.Helper()
	return missRepairSaveThrough(t, f, d, n, d.host.Config.Handler)
}

func missRepairSaveThrough(t *testing.T, f scalePlatformFixture, d documentSaves, n int, handler http.Handler) func() {
	t.Helper()
	sign, _ := d.session(f.admin)
	var unlock func()
	defer store.SetResidentWriteBeforeCommitForTesting(func() {
		if unlock == nil {
			unlock = f.repository.HoldWriteLockForTesting()
			t.Cleanup(unlock)
		}
	})()
	w := d.saveThrough(handler, t.Context(), sign, fmt.Sprintf(`{"title":"Save %d"}`, n))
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
	f, d := repairFixture(t)
	attempts := repairAttempts(t)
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
	waitRepairRelease(t, f, d.workspace)
}

func TestBackgroundRepairSteady(t *testing.T) {
	config := repairDatabaseConfig(t)
	f, d := repairFixtureAt(t, config)
	// The worker and the one-second check share a clock. SQL and goroutine
	// scheduling take no time away from the worker's retry delays.
	withSessionServer(t, config, func(t *testing.T, s *server, handler http.Handler) {
		f.service, f.repository = s, s.store
		attempts := repairAttempts(t)
		for i := range 50 {
			missRepairSaveThrough(t, f, d, i, handler)()
			awaitRepair(t, f.repository, d.workspace, time.Second)
			waitRepairRelease(t, f, d.workspace)
		}
		if n := attempts.Load(); n < 50 || n > 200 {
			t.Fatalf("delta attempts %d for 50 repairs", n)
		}
	})
}

func waitRepairRelease(t *testing.T, f scalePlatformFixture, ws string) {
	t.Helper()
	v := &f.service.workspaceVersions
	v.mu.Lock()
	load := v.loading[ws]
	v.mu.Unlock()
	if load != nil {
		select {
		case <-load.done:
		case <-time.After(2 * time.Second):
			t.Fatal("worker did not release the slot")
		}
	}
}

func TestBackgroundRepairLifetime(t *testing.T) {
	for _, mode := range []string{"active", "timer", "shutdown"} {
		t.Run(mode, func(t *testing.T) {
			f, d := repairFixture(t)
			prev := diagnoseWorkspaceReload
			t.Cleanup(func() { diagnoseWorkspaceReload = prev })
			s, repo, ws := f.service, f.repository, d.workspace
			b := s.backgroundWork()
			timers := func() int { b.mu.Lock(); defer b.mu.Unlock(); return len(b.timers) }
			repo.SetSaveCatchUpSink(func(string) {}, nil)
			unlock := missRepairSave(t, f, d, 1)
			entered, release := make(chan struct{}, 1), make(chan struct{})
			resume := sync.OnceFunc(func() { close(release) })
			defer resume()
			if mode == "active" {
				diagnoseWorkspaceReload = func(time.Time, time.Duration, store.WorkspaceReloadTrace, error) {
					entered <- struct{}{}
					<-release
				}
			}
			load := s.startPeerRefresh(ws, nil)
			if load == nil {
				t.Fatal("missing worker")
			}
			if mode == "active" {
				select {
				case <-entered:
				case <-time.After(2 * time.Second):
					t.Fatal("worker did not finish its attempts")
				}
			} else {
				select {
				case <-load.done:
				case <-time.After(2 * time.Second):
					t.Fatal("worker did not release slot")
				}
				if timers() != 1 {
					t.Fatal("expected a retry timer")
				}
			}
			unlock()
			if mode == "shutdown" {
				if err := s.Shutdown(t.Context()); err != nil {
					t.Fatal(err)
				}
			} else {
				repo.SetSaveCatchUpSink(s.startSaveCatchUp, s.copyFollowsPeers)
				if err := repo.DeleteWorkspace(workspaceFixtureContext(t.Context()), ws); err != nil {
					t.Fatal(err)
				}
				f.resources.workspaces = nil
				if mode == "active" {
					select {
					case <-load.reader:
					case <-time.After(2 * time.Second):
						t.Fatal("active worker was not interrupted")
					}
					resume()
				}
				waitRepairRelease(t, f, ws)
			}
			if timers() != 0 {
				t.Fatalf("timers after retirement: %d", timers())
			}
		})
	}
}

// Let the next commit arrive after a successful refresh but before its
// worker releases the slot. Only the writer pauses between bursts.
func TestBackgroundRepairProgress(t *testing.T) {
	var attempts atomic.Int64
	var checkPause atomic.Bool
	installed, next := make(chan struct{}, 1), make(chan struct{})
	// Restore the observer after the fixture has stopped even on timeout.
	prev := diagnoseWorkspaceReload
	t.Cleanup(func() { diagnoseWorkspaceReload = prev })
	f, d := repairFixture(t)
	waitRepairRelease(t, f, d.workspace)
	v := &f.service.workspaceVersions
	release := sync.OnceFunc(func() { close(next) })
	defer release()
	diagnoseWorkspaceReload = func(_ time.Time, _ time.Duration, trace store.WorkspaceReloadTrace, err error) {
		attempts.Add(int64(trace.DeltaAttempts))
		// The first successor still sees the pause chosen by its predecessor.
		// Check it before this worker can schedule another attempt.
		if checkPause.Swap(false) {
			v.mu.Lock()
			if retry := v.retries[d.workspace]; retry != nil && retry.delay != 0 {
				t.Errorf("repair retained a %v pause after progress", retry.delay)
			}
			v.mu.Unlock()
		}
		if err != nil || trace.FullAttempts != 0 {
			t.Errorf("repair: %v, full %d", err, trace.FullAttempts)
		}
		if trace.RepairAdvanced && !f.repository.WorkspaceUnpublished(d.workspace) {
			select {
			case installed <- struct{}{}:
			case <-next:
				return
			}
			<-next
		}
	}
	missRepairSave(t, f, d, 0)()
	select {
	case <-installed:
	case <-time.After(time.Second):
		t.Fatal("no initial progress")
	}
	for burst := range 20 {
		for i := range 10 {
			missRepairSave(t, f, d, burst*10+i+1)()
		}
		before := attempts.Load()
		checkPause.Store(true)
		next <- struct{}{}
		select {
		case <-installed:
		case <-time.After(time.Second):
			v.mu.Lock()
			active, queued := v.loading[d.workspace] != nil, v.queued[d.workspace]
			var delay time.Duration
			var timer bool
			if retry := v.retries[d.workspace]; retry != nil {
				delay, timer = retry.delay, retry.timer != nil
			}
			v.mu.Unlock()
			t.Fatalf("no progress after burst %d: active=%t queued=%t timer=%t delay=%v pending=%t marked=%t successor finished=%t delta attempts=%d",
				burst+1, active, queued, timer, delay, f.repository.SaveCatchUpPending(d.workspace),
				f.repository.WorkspaceUnpublished(d.workspace), !checkPause.Load(), attempts.Load()-before)
		}
		awaitRepair(t, f.repository, d.workspace, time.Second)
	}
	release()
	waitRepairRelease(t, f, d.workspace)
	if n := attempts.Load(); n < 20 || n > 400 {
		t.Fatalf("delta attempts %d for 20 bursts", n)
	}
}

func TestBackgroundRepairSteadyPeers(t *testing.T) {
	p := newRevocationPeers(t, "on", false)
	p.seed(t)
	if !p.reader.copyFollowsPeers() {
		t.Fatal("peer synchronization unavailable")
	}
	read := revocationRequest{method: http.MethodGet, path: steadyLabelsPath}
	send := func(q revocationRequest) revocationAnswer { return p.send(t, p.admin, "", p.readerURL, q) }
	if a := send(read); a.status != http.StatusOK {
		t.Fatal(a.status)
	}
	var wakes atomic.Int64
	p.reader.store.SetSaveCatchUpSink(func(string) { wakes.Add(1) }, p.reader.copyFollowsPeers)
	defer p.reader.store.SetSaveCatchUpSink(p.reader.startSaveCatchUp, p.reader.copyFollowsPeers)
	held := make(chan func(), 1)
	restore := store.SetResidentWriteBeforeCommitForTesting(sync.OnceFunc(func() {
		unlock := p.reader.store.HoldWriteLockForTesting()
		t.Cleanup(unlock)
		held <- unlock
	}))
	defer restore()
	a := send(revocationRequest{method: http.MethodPatch, path: "/api/documents/seed-document", body: map[string]string{"title": "Local edit"}})
	restore()
	if len(held) != 1 || a.status != http.StatusOK {
		t.Fatalf("missed save status %d", a.status)
	}
	(<-held)()
	if p.reader.store.WorkspaceUnpublished(p.workspace) || wakes.Load() != 0 {
		t.Error("peer-followed save requested local repair")
	}
	hook := func(n int) {
		if n <= 6 {
			p.addSteadyLabel(t, fmt.Sprintf("Steady %d.", n))
		}
	}
	p.beforeInstall.Store(&hook)
	defer p.beforeInstall.Store(nil)
	for i := range 2 {
		name := fmt.Sprintf("Steady before %d.", i)
		p.addSteadyLabel(t, name)
		a = send(read)
		if a.status != http.StatusOK || !bytes.Contains(a.body, []byte(name)) || !p.copyHasLabel(name) {
			t.Fatalf("read %d: status %d, builds %d", i, a.status, p.builds.Load())
		}
	}
	if p.builds.Load() != 6 || wakes.Load() != 0 {
		t.Fatalf("builds %d wakes %d", p.builds.Load(), wakes.Load())
	}
	data, _ := p.reader.store.BootstrapFor(p.workspace)
	for _, doc := range data.Documents {
		if doc.ID == "seed-document" && doc.Title == "Local edit" {
			return
		}
	}
	t.Fatal("covering copy omitted the local save")
}

func TestBackgroundRepairLimit(t *testing.T) {
	f, d := repairFixture(t)
	repo := f.repository
	repo.SetSaveCatchUpSink(func(string) {}, nil)
	defer repo.SetSaveCatchUpSink(f.service.startSaveCatchUp, f.service.copyFollowsPeers)
	work := []documentSaves{d}
	for range 3 {
		data, err := repo.CreateWorkspace(store.ContextWithActor(t.Context(), f.data.Viewer), "Repair", idgen.New("repair-"), "us")
		if err != nil {
			t.Fatal(err)
		}
		ws := data.Workspace.URLKey
		f.resources.workspaces = append(f.resources.workspaces, ws)
		work = append(work, newDocumentSaves(t, f.admin, f.host, ws, data.Teams[0].ID))
	}
	for i, save := range work {
		missRepairSave(t, f, save, i)()
	}
	s := f.service
	v := &s.workspaceVersions
	v.mu.Lock()
	for _, save := range work {
		s.startPeerRefreshLocked(save.workspace, nil)
	}
	active := len(v.loading)
	reader := s.startPeerRefreshLocked(work[2].workspace, repo.RefreshUnpublishedWorkspace)
	v.mu.Unlock()
	if active != 2 || reader.reader != nil {
		t.Fatalf("optional loads %d, reader queued %t", active, reader.reader != nil)
	}
	select {
	case <-reader.done:
		if reader.err != nil {
			t.Fatal(reader.err)
		}
	case <-time.After(workspaceFreshnessTimeout):
		t.Fatal("queued reader did not finish")
	}
	for _, save := range work {
		awaitRepair(t, repo, save.workspace, 2*time.Second)
	}
}

func TestBackgroundRepairReaderPause(t *testing.T) {
	f, d := repairFixture(t)
	f.repository.SetSaveCatchUpSink(func(string) {}, nil)
	defer f.repository.SetSaveCatchUpSink(f.service.startSaveCatchUp, f.service.copyFollowsPeers)
	defer missRepairSave(t, f, d, 1)()
	synctest.Test(t, func(t *testing.T) {
		s := &server{}
		defer s.backgroundWork().stop()
		// The store closes outside this clock and must not wait for its channels.
		s.store = f.repository
		load := s.startPeerRefresh(d.workspace, nil)
		synctest.Wait()
		v := &s.workspaceVersions
		v.mu.Lock()
		load.joinReader()
		v.mu.Unlock()
		<-load.done
		v.mu.Lock()
		defer v.mu.Unlock()
		if retry := v.retries[d.workspace]; retry != nil && retry.delay != 0 {
			t.Fatalf("reader interruption raised pause to %v", retry.delay)
		}
	})
}

func TestBackgroundRepairIdle(t *testing.T) {
	f, d := repairFixture(t)
	repo := f.repository
	repo.SetSaveCatchUpSink(func(string) {}, nil)
	defer repo.SetSaveCatchUpSink(f.service.startSaveCatchUp, f.service.copyFollowsPeers)
	missRepairSave(t, f, d, 1)()
	store.SetColdIncrementalPublicationForTesting(false)
	defer store.SetColdIncrementalPublicationForTesting(true)
	s := f.service
	load := s.startPeerRefresh(d.workspace, nil)
	<-load.done
	v := &s.workspaceVersions
	v.mu.Lock()
	retry := v.retries[d.workspace]
	v.mu.Unlock()
	if retry != nil || !repo.WorkspaceNeedsRefresh(d.workspace) {
		t.Fatal("expected a reader mark without a retry timer")
	}
	if err := s.refreshUnpublishedWorkspace(t.Context(), d.workspace); err != nil || repo.WorkspaceUnpublished(d.workspace) {
		t.Fatal("reader did not settle", err)
	}
}

func TestBackgroundRepairReusedKey(t *testing.T) {
	for _, late := range []bool{false, true} {
		t.Run(fmt.Sprintf("late=%t", late), func(t *testing.T) {
			f, d := repairFixture(t)
			s, repo, ws := f.service, f.repository, d.workspace
			v := &s.workspaceVersions
			release := make(chan struct{})
			resume := sync.OnceFunc(func() { close(release) })
			defer resume()
			waitRepairRelease(t, f, ws)
			// Keep the previous owner's slot through the replacement's save.
			load := s.startPeerRefresh(ws, func(ctx context.Context, _ string) error {
				select {
				case <-release:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			})
			if err := repo.DeleteWorkspace(workspaceFixtureContext(t.Context()), ws); err != nil {
				t.Fatal(err)
			}
			f.resources.workspaces = nil
			if !late {
				s.forgetSaveRetry(ws)
			}
			data, err := repo.CreateWorkspace(store.ContextWithActor(t.Context(), f.data.Viewer), "Replacement", ws, "us")
			if err != nil {
				t.Fatal(err)
			}
			f.resources.workspaces = append(f.resources.workspaces, ws)
			if data.Workspace.ID == f.data.Workspace.ID || data.Workspace.URLKey != ws {
				t.Fatal("expected a reused key")
			}
			next := newDocumentSaves(t, f.admin, f.host, ws, data.Teams[0].ID)
			missRepairSave(t, f, next, 1)()
			if late {
				s.forgetSaveRetry(ws)
			}
			v.mu.Lock()
			joined := v.loading[ws] == load && load.savePending
			v.mu.Unlock()
			if !joined || !repo.SaveCatchUpPending(ws) {
				t.Fatal("replacement save did not join the old slot")
			}
			resume()
			<-load.done
			awaitRepair(t, repo, ws, time.Second)
		})
	}
}

// Delayed catalog cleanup can arrive while the replacement waits for a slot.
func TestBackgroundRepairQueuedKey(t *testing.T) {
	f, d := repairFixture(t)
	s := f.service
	f.repository.SetSaveCatchUpSink(func(string) {}, nil)
	defer f.repository.SetSaveCatchUpSink(s.startSaveCatchUp, s.copyFollowsPeers)
	missRepairSave(t, f, d, 1)()
	v := &s.workspaceVersions
	v.mu.Lock()
	v.repairs = 2
	s.startPeerRefreshLocked(d.workspace, nil)
	queued := v.queued[d.workspace]
	v.mu.Unlock()
	s.forgetSaveRetry(d.workspace)
	v.mu.Lock()
	defer v.mu.Unlock()
	v.repairs = 0
	if !queued || !v.queued[d.workspace] || !f.repository.SaveCatchUpPending(d.workspace) {
		t.Fatal("cleanup discarded a queued save")
	}
}

func TestBackgroundRepairKnownWorkspace(t *testing.T) {
	f, d := repairFixture(t)
	unlock := missRepairSave(t, f, d, 1)
	defer unlock()
	s := &server{store: f.repository}
	// A copy-dependent request would join this failed installation.
	done := make(chan struct{})
	close(done)
	s.workspaceVersions.loading = map[string]*workspaceReload{
		d.workspace: {done: done, err: context.DeadlineExceeded},
	}
	r := httptest.NewRequest(http.MethodGet, "/api/account/bootstrap", nil)
	r.Header.Set("X-Workspace-Key", d.workspace)
	if !s.authorizeWorkspaceRequest(httptest.NewRecorder(), r, f.data.Viewer) {
		t.Fatal("account bootstrap waited for the workspace copy")
	}
	ctx, cancel := context.WithCancel(r.Context())
	cancel()
	w := httptest.NewRecorder()
	if s.requireKnownWorkspace(w, r.WithContext(ctx), d.workspace) || w.Code != http.StatusServiceUnavailable {
		t.Fatal("expected cancellation to end the request")
	}
}
