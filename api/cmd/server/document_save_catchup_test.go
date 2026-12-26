package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"flow/api/internal/coordination"
	"flow/api/internal/store"
)

func TestDocumentSaveCatchUpWorker(t *testing.T) {
	for _, mode := range []string{"shutdown", "retry", "reader", "exhausted"} {
		t.Run(mode, func(t *testing.T) {
			repo := openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t))
			f := resourceAccessScaleFixture(t, repo)
			ws := f.data.Workspace.URLKey
			d := newDocumentSaves(t, f.admin, f.host, ws, f.data.Teams[0].ID)
			sign, _ := d.session(f.admin)
			if err := repo.RefreshUnpublishedWorkspace(t.Context(), ws); err != nil {
				t.Fatal(err)
			}
			if w := d.save(t.Context(), sign, `{"title":"Warm"}`); w.Code != http.StatusOK {
				t.Fatalf("warm save status %d", w.Code)
			}
			s := f.service
			miss := func(body string) (*workspaceReload, func()) {
				t.Helper()
				var unlock func()
				defer store.SetResidentWriteBeforeCommitForTesting(func() {
					if unlock == nil {
						unlock = repo.HoldWriteLockForTesting()
						t.Cleanup(unlock)
					}
				})()
				// The worker can exhaust its attempts and remove the load before
				// the HTTP response returns. Keep the first registration itself.
				started := make(chan *workspaceReload, 1)
				record := func(load *workspaceReload) {
					if load != nil {
						select {
						case started <- load:
						default:
						}
					}
				}
				repo.SetSaveCatchUpSink(func(key string) {
					if key != ws {
						s.startSaveCatchUp(key)
						return
					}
					// As in startSaveCatchUp, never wait under the publisher's locks.
					v := &s.workspaceVersions
					if v.mu.TryLock() {
						record(s.startPeerRefreshLocked(key, nil))
						v.mu.Unlock()
						return
					}
					s.goBackground(func(context.Context) { record(s.startPeerRefresh(key, nil)) })
				}, s.copyFollowsPeers)
				defer repo.SetSaveCatchUpSink(s.startSaveCatchUp, s.copyFollowsPeers)
				w := d.save(t.Context(), sign, body)
				if w.Code != http.StatusOK || unlock == nil || !repo.WorkspaceUnpublished(ws) {
					t.Fatalf("save status %d, marked %t", w.Code, repo.WorkspaceUnpublished(ws))
				}
				select {
				case load := <-started:
					return load, unlock
				case <-time.After(5 * time.Second):
					t.Fatal("save did not start a shared refresh")
					return nil, nil
				}
			}
			load, unlock := miss(`{"title":"Committed"}`)
			if mode == "retry" {
				if load.saveNow != nil {
					t.Fatal("a document save joined the key-use delay")
				}
				// The same missed save must also wake a worker already
				// waiting out a key interval, even before its timer starts.
				pending := &workspaceReload{saveNow: make(chan struct{}, 1)}
				joining := &server{store: repo}
				joining.workspaceVersions.loading = map[string]*workspaceReload{ws: pending}
				joining.startSaveCatchUp(ws)
				select {
				case <-pending.saveNow:
				default:
					t.Fatal("a document save did not interrupt the key-use delay")
				}
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			if mode == "shutdown" {
				if err := s.Shutdown(ctx); err != nil {
					t.Fatal(err)
				}
				select {
				case <-load.done:
				default:
					t.Fatal("refresh outlived shutdown")
				}
				if !repo.WorkspaceUnpublished(ws) {
					t.Fatal("shutdown cleared the mark")
				}
				return
			}
			if mode == "exhausted" {
				select {
				case <-load.done:
				case <-ctx.Done():
					t.Fatal("refused refresh did not stop")
				}
				if !repo.WorkspaceUnpublished(ws) {
					t.Fatal("refused refresh cleared the mark")
				}
				unlock()
				s.startSaveCatchUp(ws)
				v := &s.workspaceVersions
				v.mu.Lock()
				restarted := v.loading[ws] != nil
				v.mu.Unlock()
				if restarted {
					t.Fatal("exhausted worker restarted immediately")
				}
				attempt, stop := context.WithCancel(ctx)
				defer stop()
				waiting := &workspaceReload{reader: make(chan struct{}, 1), cancelSave: stop}
				waiting.joinReader()
				if attempt.Err() == nil {
					t.Fatal("reader did not interrupt optional work")
				}
				if err := s.catchUpSave(ctx, ws, waiting); err != nil || !repo.WorkspaceUnpublished(ws) {
					t.Fatalf("optional attempt ran before a waiting reader: %v", err)
				}
				if err := s.refreshUnpublishedWorkspace(ctx, ws); err != nil {
					t.Fatal(err)
				}
				v.mu.Lock()
				v.saveRetry[ws] = time.Now().Add(-time.Second)
				v.mu.Unlock()
				prior := load
				load, unlock = miss(`{"title":"Another save"}`)
				if load == prior {
					t.Fatal("expected a fresh cycle after the pause")
				}
			}
			if mode == "reader" {
				wait := &reloadWaitContext{Context: ctx, waiting: make(chan struct{})}
				done := make(chan error, 1)
				go func() { done <- s.refreshUnpublishedWorkspace(wait, ws) }()
				select {
				case <-wait.waiting:
				case <-ctx.Done():
					t.Fatal("reader did not join")
				}
				unlock()
				select {
				case err := <-done:
					if err != nil {
						t.Fatal(err)
					}
				case <-ctx.Done():
					t.Fatal("reader did not finish")
				}
			} else {
				unlock()
			}
			select {
			case <-load.done:
			case <-ctx.Done():
				t.Fatal("refresh did not finish")
			}
			if load.err != nil || repo.WorkspaceUnpublished(ws) {
				t.Fatalf("marked %t after refresh: %v", repo.WorkspaceUnpublished(ws), load.err)
			}
			before := store.ResidentWriteStatsForTesting()["installed-copy.used"]
			if w := d.save(ctx, sign, `{"title":"Next"}`); w.Code != http.StatusOK || store.ResidentWriteStatsForTesting()["installed-copy.used"] != before+1 {
				t.Fatalf("next save status %d, expected installed copy", w.Code)
			}
		})
	}
}

func TestDocumentSaveCatchUpPeerKey(t *testing.T) {
	t.Setenv("FLOW_RECORD_PEER_SYNC", "on")
	repo := openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t))
	f := resourceAccessScaleFixture(t, repo)
	ws := f.data.Workspace.URLKey
	key := scaleKey(t, f, []string{"read", "write"}, []string{f.data.Teams[0].ID})
	if err := repo.RefreshUnpublishedWorkspace(t.Context(), ws); err != nil {
		t.Fatal(err)
	}
	s := f.service
	s.coordinator = &coordination.Redis{}
	defer func() { s.coordinator = nil }()
	if !s.copyFollowsPeers() {
		t.Fatal("expected peer refresh")
	}
	unlock := repo.HoldWriteLockForTesting()
	defer unlock()
	scaleWarmCredential(t, repo, ws, key)
	unlock()
	if repo.WorkspaceUnpublished(ws) {
		t.Fatal("key use marked a peer-followed copy")
	}
}

func TestDocumentSaveCatchUpReaders(t *testing.T) {
	repo := openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t))
	f := resourceAccessScaleFixture(t, repo)
	s, ws := f.service, f.data.Workspace.URLKey
	key := scaleKey(t, f, []string{"read", "write"}, []string{f.data.Teams[0].ID})
	if err := repo.RefreshUnpublishedWorkspace(t.Context(), ws); err != nil {
		t.Fatal(err)
	}
	v := &s.workspaceVersions
	v.mu.Lock()
	if len(v.loading) != 0 {
		v.mu.Unlock()
		t.Fatal("unexpected refresh before readers")
	}
	v.loading = nil // Only an admitted refresh creates the loading map.
	v.saveRetry = map[string]time.Time{ws: time.Now().Add(time.Minute)}
	v.mu.Unlock()
	wakes := 0
	repo.SetSaveCatchUpSink(func(key string) { wakes++; s.startSaveCatchUp(key) }, s.copyFollowsPeers)
	defer repo.SetSaveCatchUpSink(s.startSaveCatchUp, s.copyFollowsPeers)
	unlock := repo.HoldWriteLockForTesting()
	defer unlock()
	scaleWarmCredential(t, repo, ws, key)
	if wakes != 1 || !repo.WorkspaceUnpublished(ws) {
		t.Fatal("expected a pending key use")
	}
	var trace store.WorkspaceReloadTrace
	ctx := store.WithWorkspaceReloadTrace(t.Context(), &trace)
	read := func() {
		w := httptest.NewRecorder()
		r := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/bootstrap", nil)
		if !s.requireCurrentWorkspace(w, r, ws) || w.Code != http.StatusOK {
			t.Fatalf("key-only read status %d", w.Code)
		}
	}
	for range 20 {
		if repo.TrySaveCatchUp(ctx, ws) {
			t.Fatal("busy worker succeeded")
		}
		read()
	}
	if wakes != 21 || !repo.WorkspaceUnpublished(ws) || trace.DeltaAttempts != 0 || trace.FullAttempts != 0 {
		t.Fatalf("wakes %d, trace %+v", wakes, trace)
	}
	v.mu.Lock()
	if v.loading != nil {
		v.mu.Unlock()
		t.Fatal("a reader started a build during the pause")
	}
	delete(v.saveRetry, ws)
	v.mu.Unlock()
	unlock()
	read()
	v.mu.Lock()
	load := v.loading[ws]
	v.mu.Unlock()
	if load != nil {
		select {
		case <-load.done:
		case <-time.After(5 * time.Second):
			t.Fatal("worker did not finish")
		}
	}
	if repo.WorkspaceUnpublished(ws) {
		t.Fatal("worker left key mark")
	}
}

func TestDocumentSaveCatchUpKeyInterval(t *testing.T) {
	repo := openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t))
	f := resourceAccessScaleFixture(t, repo)
	ws := f.data.Workspace.URLKey
	key := scaleKey(t, f, []string{"read", "write"}, []string{f.data.Teams[0].ID})
	if err := repo.RefreshUnpublishedWorkspace(t.Context(), ws); err != nil {
		t.Fatal(err)
	}
	repo.SetSaveCatchUpSink(nil, nil)
	unlock := repo.HoldWriteLockForTesting()
	defer unlock()
	scaleWarmCredential(t, repo, ws, key)
	if !repo.WorkspaceUnpublished(ws) || repo.WorkspaceNeedsRefresh(ws) {
		t.Fatal("expected only a missed key use")
	}

	// Hold the install lock so attempts return before touching the database.
	// The clock and the worker belong to this test alone.
	synctest.Test(t, func(t *testing.T) {
		s := &server{}
		defer s.backgroundWork().stop()
		s.store = repo
		attemptStarted := func(load *workspaceReload) bool {
			s.workspaceVersions.mu.Lock()
			defer s.workspaceVersions.mu.Unlock()
			return load.cancelSave != nil
		}
		load := s.startPeerRefresh(ws, nil)
		synctest.Wait()
		time.Sleep(49 * time.Millisecond)
		s.startSaveCatchUp(ws)
		synctest.Wait()
		if attemptStarted(load) {
			t.Error("key activity started a refresh before the interval ended")
		}
		time.Sleep(time.Millisecond)
		synctest.Wait()
		if !attemptStarted(load) {
			t.Error("another key use postponed the refresh")
		}
		s.startWorkspacePeerRefresh(ws)
		synctest.Wait()
		<-load.done

		load = s.startPeerRefresh(ws, nil)
		synctest.Wait()
		start := time.Now()
		if s.startWorkspacePeerRefresh(ws) != load {
			t.Fatal("reader did not join the pending refresh")
		}
		<-load.done
		if time.Since(start) != 0 || attemptStarted(load) {
			t.Error("reader waited for optional work")
		}
	})
}

func TestSaveRetryRetirement(t *testing.T) {
	p := newSyncChangesPair(t)
	s := p.peer
	v := &s.workspaceVersions
	ws := p.data.Workspace.URLKey
	missing := ws + "-gone"
	v.mu.Lock()
	v.retries = map[string]*repairRetry{ws: {}, missing: {}}
	v.saveRetry = map[string]time.Time{ws: time.Now().Add(-time.Second), missing: time.Now().Add(time.Minute)}
	v.mu.Unlock()
	if load := s.startPeerRefresh(ws, nil); load != nil {
		<-load.done
	}
	v.mu.Lock()
	_, expired := v.saveRetry[ws]
	_, active := v.saveRetry[missing]
	v.mu.Unlock()
	if expired || !active {
		t.Errorf("expired=%t active=%t", expired, active)
	}
	t.Setenv("FLOW_RECORD_PEER_SYNC", "on")
	if err := s.syncPeerWorkspace(t.Context(), missing); err != nil {
		t.Fatal(err)
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if len(v.saveRetry) != 0 || len(v.retries) != 0 {
		t.Error("retry retained after peer removal")
	}
}
