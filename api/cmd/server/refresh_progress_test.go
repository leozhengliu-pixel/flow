package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestUnpublishedHTTPRefresh(t *testing.T) {
	for _, mode := range []string{"standalone", "on", "off"} {
		t.Run(mode, func(t *testing.T) {
			var f scalePlatformFixture
			var other *store.SQLiteStore
			var second *httptest.Server
			if mode == "standalone" {
				config := platformDatabaseFixtureScaleDatabaseConfig(t)
				f = resourceAccessScaleFixture(t, openScaleServerTestStore(t, config))
				other = openScaleServerTestStore(t, config)
				second = httptest.NewServer(newTestHandler(t, &server{store: other, uploadPath: t.TempDir()}))
				t.Cleanup(second.Close)
			} else {
				t.Setenv("FLOW_RECORD_PEER_SYNC", mode)
				peers := newScalePeerServers(t)
				peers.deafen[0]()
				peers.deafen[1]()
				f = scaleCreateFixture(t, peers.stores[0], peers.servers[0], peers.first)
				other, second = peers.stores[1], peers.second
			}
			repo := f.repository
			ws := f.data.Workspace.URLKey
			disable := func(host *httptest.Server) {
				settings := authRequest[domain.WorkspaceSettings](t, f.admin, http.MethodPatch, host.URL+"/api/workspace/preferences", map[string]any{"featureFlags": map[string]bool{"documents": false}}, ws, http.StatusOK)
				if workspaceFeatureEnabled(settings, "documents") {
					t.Fatal("feature change not acknowledged")
				}
			}
			missRefreshStatus(t, repo, ws)
			if mode == "standalone" {
				limit := repo.MetadataWorkLimitForTesting()
				defer repo.SetMetadataWorkLimitForTesting(limit)
				store.SetColdInstallHookForTesting(func() { repo.SetMetadataWorkLimitForTesting(1) })
				defer store.SetColdInstallHookForTesting(nil)
				disable(f.host)
				store.SetColdInstallHookForTesting(nil)
				repo.SetMetadataWorkLimitForTesting(limit)
				if policy, ok := repo.WorkspaceSettingsMetadata(ws); !ok || !workspaceFeatureEnabled(policy.WorkspaceSettings, "documents") || !repo.WorkspaceNeedsRefresh(ws) {
					t.Fatal("expected the switch-off itself to be pending")
				}
			}
			if err := other.ReloadWorkspace(t.Context(), ws); err != nil {
				t.Fatal(err)
			}
			var builds atomic.Int32
			var writing atomic.Bool
			store.SetReloadBeforeInstallForTesting(t, func() {
				if !writing.CompareAndSwap(false, true) {
					return
				}
				defer writing.Store(false)
				n := builds.Add(1)
				body := fmt.Sprintf(`{"name":"Peer %d","type":"started","color":"#123456"}`, n)
				req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, second.URL+"/api/project-statuses", strings.NewReader(body))
				if err != nil {
					t.Error(err)
					return
				}
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("X-Workspace-Key", ws)
				resp, err := f.admin.Do(req)
				if err != nil {
					t.Error(err)
					return
				}
				defer resp.Body.Close()
				if resp.StatusCode != http.StatusCreated {
					t.Errorf("peer write %d status %d", n, resp.StatusCode)
				}
			})
			for wave := 1; wave <= 2; wave++ {
				if wave == 2 && mode != "standalone" {
					disable(second)
				}
				before := builds.Load()
				data := authRequest[domain.Bootstrap](t, f.admin, http.MethodGet, f.host.URL+"/api/bootstrap", nil, ws, http.StatusOK)
				if !slices.ContainsFunc(data.ProjectStatuses, func(status domain.ProjectStatus) bool { return status.ID == "missed-status" }) {
					t.Fatal("bootstrap omitted the missed status")
				}
				if mode == "standalone" || wave == 2 {
					policy, ok := repo.WorkspaceSettingsMetadata(ws)
					if !ok || workspaceFeatureEnabled(policy.WorkspaceSettings, "documents") || workspaceFeatureEnabled(data.WorkspaceSettings, "documents") {
						t.Fatal("request after switch-off used earlier settings")
					}
				}
				if n := builds.Load() - before; n != 3 {
					t.Errorf("wave %d prepared %d builds, want 3", wave, n)
				}
			}
		})
	}
}

func missRefreshStatus(t *testing.T, repo *store.SQLiteStore, ws string) {
	t.Helper()
	repo.SetSaveCatchUpSink(nil, nil)
	restore := func() {}
	defer func() { restore() }()
	const id, event = "missed-status", "project_status.created"
	err := repo.WithColdMetadataMutation(t.Context(), "server/settings_features.go:createProjectStatus", ws, event, nil, func(ctx context.Context, facade *store.SQLiteStore) error {
		return facade.MutateWorkspace(ctx, ws, event, id, nil, func(data *domain.Bootstrap) error {
			data.ProjectStatuses = append(data.ProjectStatuses, domain.ProjectStatus{ID: id, Name: "Missed", Type: "planned", Position: 90})
			restore = repo.SetMetadataWorkLimitForTesting(1)
			return nil
		})
	})
	restore()
	if err != nil || !repo.WorkspaceNeedsRefresh(ws) {
		t.Fatal("missed publication", err)
	}
}

func TestUnpublishedRefreshSharedProgress(t *testing.T) {
	t.Setenv("FLOW_RECORD_PEER_SYNC", "off")
	f := scaleNewFixture(t, 1)
	s, ws := f.service, f.workspace
	f.peer.SetWorkspaceCoordinator(s.coordinator)
	defer s.Shutdown(t.Context())
	missRefreshStatus(t, f.peer, ws)
	if err := f.writer.ReloadWorkspace(t.Context(), ws); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	const waiters = 3
	var loads, builds, probes atomic.Int32
	old := diagnoseWorkspaceReload
	t.Cleanup(func() { diagnoseWorkspaceReload = old })
	diagnoseWorkspaceReload = func(time.Time, time.Duration, store.WorkspaceReloadTrace, error) { loads.Add(1) }
	prepared, resume := make(chan struct{}), make(chan struct{})
	var active atomic.Bool
	store.SetReloadBeforeInstallForTesting(t, func() {
		if !active.CompareAndSwap(false, true) {
			return
		}
		defer active.Store(false)
		if builds.Add(1) <= 6 {
			select {
			case prepared <- struct{}{}:
			case <-ctx.Done():
				return
			}
			select {
			case <-resume:
			case <-ctx.Done():
			}
		}
	})
	probe := store.WithSQLStatementObserver(ctx, func(string) { probes.Add(1) })
	results := make(chan error, waiters+1)
	read := func(wait context.Context) {
		first, err := f.peer.WorkspacePeerState(probe, ws)
		if err == nil {
			err = s.refreshUnpublishedWorkspace(wait, ws, &first)
		}
		if err == nil {
			err = s.awaitCoveringCopy(probe, ws, first)
		}
		results <- err
	}
	joined := make(chan struct{}, waiters*2)
	go read(ctx)
	for attempt := 1; attempt <= 6; attempt++ {
		select {
		case <-prepared:
		case <-ctx.Done():
			t.Fatalf("build %d: %v", attempt, ctx.Err())
		}
		if attempt == 1 {
			for range waiters {
				go read(eventAccessWaiting{Context: ctx, waiting: joined})
			}
		}
		// All waiters join the older load, then its single successor.
		if attempt == 1 || attempt == 4 {
			for range waiters {
				select {
				case <-joined:
				case <-ctx.Done():
					t.Fatalf("waiters did not share build %d", attempt)
				}
			}
		}
		if attempt == 4 {
			// Finish the leader's comparison before the second install.
			if err := <-results; err != nil {
				t.Fatal(err)
			}
		}
		scaleRename(t, f, fmt.Sprintf("Peer %d", attempt))
		select {
		case resume <- struct{}{}:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	for range waiters {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}
	if loads.Load() != 2 || builds.Load() != 6 || probes.Load() != 2*(waiters+1) {
		t.Fatalf("loads=%d builds=%d reader probes=%d", loads.Load(), builds.Load(), probes.Load())
	}
}

func TestUnpublishedRefreshParticipants(t *testing.T) {
	for _, mode := range []string{"cancel", "write deadline", "last leaves"} {
		t.Run(mode, func(t *testing.T) {
			f := resourceAccessScaleFixture(t, openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t)))
			repo, s, ws := f.repository, f.service, f.data.Workspace.URLKey
			missRefreshStatus(t, repo, ws)
			release, err := repo.HoldMetadataWorkForTesting(repo.MetadataWorkLimitForTesting())
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
			defer stop()
			first, cancel := context.WithCancel(ctx)
			defer cancel()
			want := context.Canceled
			if mode == "write deadline" {
				first, _ = store.WithInteractiveWrite(first, time.Now().Add(time.Second))
				want = context.DeadlineExceeded
				previous := diagnoseWorkspaceReload
				defer func() { diagnoseWorkspaceReload = previous }()
				diagnoseWorkspaceReload = func(_ time.Time, _ time.Duration, _ store.WorkspaceReloadTrace, err error) {
					// Installed, but the worker has not yet signaled completion.
					if current, probeErr := s.waitForPeerRefresh(first, ws); err != nil || !current || probeErr != nil {
						t.Errorf("expired write probe current=%t err=%v load=%v", current, probeErr, err)
					}
				}
			}
			wait := store.ObserveRefreshWaitForTesting(t)
			leader := make(chan error, 1)
			go func() { leader <- s.refreshUnpublishedWorkspace(first, ws) }()
			var worker context.Context
			select {
			case worker = <-wait:
			case err := <-leader:
				t.Fatal("leader did not wait", err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			v := &s.workspaceVersions
			v.mu.Lock()
			load := v.loading[ws]
			v.mu.Unlock()
			if load == nil {
				t.Fatal("no shared load")
			}
			joined := make(chan error, 3)
			readers, leave := context.WithCancel(ctx)
			defer leave()
			for _, join := range []func(context.Context, string) error{
				func(ctx context.Context, key string) error { return s.refreshUnpublishedWorkspace(ctx, key) },
				func(ctx context.Context, key string) error { _, err := s.waitForPeerRefresh(ctx, key); return err },
				func(ctx context.Context, key string) error { return s.reloadWorkspaceTo(ctx, key, 0) },
			} {
				reader := &reloadWaitContext{Context: readers, waiting: make(chan struct{})}
				go func() { joined <- join(reader, ws) }()
				select {
				case <-reader.waiting:
				case <-ctx.Done():
					t.Fatal("reader did not join")
				}
			}
			if mode != "write deadline" {
				cancel()
			}
			if err := <-leader; !errors.Is(err, want) || mode == "write deadline" && storeBusyRetryAfter(err) == 0 {
				t.Errorf("leader returned %v, want %v and a retry for a deadline", err, want)
			}
			if mode == "last leaves" {
				ready, resume := make(chan struct{}), make(chan struct{})
				store.SetReloadBeforeInstallForTesting(t, sync.OnceFunc(func() { close(ready); <-resume }))
				release()
				select {
				case <-ready:
				case <-ctx.Done():
					close(resume)
					t.Fatal("worker did not prepare the copy")
				}
				if s.startWorkspacePeerRefresh(ws) != load {
					t.Error("background reader started a separate load")
				}
				leave()
				for range 3 {
					if err := <-joined; !errors.Is(err, context.Canceled) {
						t.Error("departing reader", err)
					}
				}
				later := &reloadWaitContext{Context: ctx, waiting: make(chan struct{})}
				go func() { joined <- s.refreshUnpublishedWorkspace(later, ws) }()
				select {
				case <-later.waiting:
					if s.startWorkspacePeerRefresh(ws) != load {
						t.Error("last departure retired the load")
					}
				case <-ctx.Done():
					t.Error("late reader did not join")
				}
				close(resume)
				if err := <-joined; err != nil {
					t.Error("late reader", err)
				}
			} else {
				if worker.Err() != nil || store.WriteAdmissionFrom(worker) != nil {
					t.Error("shared wait inherited the departing request")
				}
				release()
				for range 3 {
					if err := <-joined; err != nil {
						t.Error("joined reader", err)
					}
				}
			}
			<-load.done
			if load.err != nil || repo.WorkspaceNeedsRefresh(ws) || !installedStatus(t, repo, ws, "missed-status") {
				t.Fatal("original load did not install the missed write", load.err)
			}
		})
	}
}

func TestWorkspaceReloadFinished(t *testing.T) {
	expired, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	write, _ := store.WithInteractiveWrite(expired, time.Now())
	for _, result := range []error{nil, sql.ErrNoRows} {
		load := &workspaceReload{done: make(chan struct{}), err: result}
		close(load.done)
		for _, ctx := range []context.Context{expired, write} {
			if err := load.wait(ctx); err != result {
				t.Fatalf("finished reload returned %v, want %v", err, result)
			}
		}
	}
}

func TestUnpublishedRefreshDocumentDeadline(t *testing.T) {
	for _, mode := range []string{"start", "join", "deleted"} {
		t.Run(mode, func(t *testing.T) { checkRefreshDocumentDeadline(t, mode) })
	}
}

func checkRefreshDocumentDeadline(t *testing.T, mode string) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	base := resourceAccessScaleFixture(t, openScaleServerTestStore(t, config))
	f := initiativeLinkFixture{scalePlatformFixture: base, key: base.data.Workspace.URLKey}
	doc := authRequest[domain.Document](t, f.admin, http.MethodPost, f.host.URL+"/api/documents", map[string]any{
		"title": "Draft", "content": "Before", "teamIds": []string{f.data.Teams[0].ID},
	}, f.key, http.StatusCreated)
	if err := f.repository.RegisterDocumentBodyGeneration(t.Context(), f.key, doc.ID, firstNonEmpty(doc.CollaborationID, doc.ID), nil); err != nil {
		t.Fatal(err)
	}
	peer := f
	peer.repository = openScaleServerTestStore(t, config)
	db := rtSQL(t, config)
	defer db.Close()
	resume := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(resume) })
	defer unblock()
	v := &f.service.workspaceVersions
	var existing *workspaceReload
	// The generation lookup needs a document row. Move the collection
	// inline before the following access snapshot reads its first row.
	found, moved := false, false
	parent, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	ctx, _ := store.WithInteractiveWrite(parent, time.Now().Add(time.Second))
	ctx = store.WithSQLStatementObserver(ctx, func(q string) {
		if found && !moved {
			moved = true
			inlineCollections(t, peer, db, "duplicate", "documents")
			if mode == "start" {
				store.SetReloadBeforeInstallForTesting(t, func() { <-resume })
			} else {
				existing = &workspaceReload{done: resume}
				if mode == "deleted" {
					existing.err = sql.ErrNoRows
					unblock()
				}
				v.mu.Lock()
				if v.loading == nil {
					v.loading = make(map[string]*workspaceReload)
				}
				v.loading[f.key] = existing
				v.mu.Unlock()
			}
		} else if strings.Contains(q, "SELECT g.record_id,g.collaboration_id,g.seed") {
			found = true
			missRefreshStatus(t, f.repository, f.key)
		}
	})
	w := f.serve(ctx, f.admin, "", http.MethodPatch, "/api/documents/"+doc.ID, `{"content":"After"}`)
	requestErr := parent.Err()
	v.mu.Lock()
	load := v.loading[f.key]
	if existing != nil {
		delete(v.loading, f.key)
	}
	v.mu.Unlock()
	unblock()
	if load != nil {
		<-load.done
	}
	if !moved || load == nil || existing != nil && existing != load || requestErr != nil {
		t.Fatalf("inline=%t loading=%t request=%v", moved, load != nil, requestErr)
	}
	if mode == "deleted" {
		if w.Code != http.StatusNotFound || w.Header().Get("Retry-After") != "" {
			t.Fatalf("deleted workspace status=%d retry=%q", w.Code, w.Header().Get("Retry-After"))
		}
	} else if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" {
		t.Fatalf("inline=%t loading=%t status=%d retry=%q", moved, load != nil, w.Code, w.Header().Get("Retry-After"))
	}
}

func TestIssueCreateDuringProjectProgressRefresh(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo := openScaleServerTestStore(t, config)
	f := resourceAccessScaleFixture(t, repo)
	ws, team := f.data.Workspace.URLKey, f.data.Teams[0].ID
	api := f.host.URL + "/api"
	create := func(p domain.Project, title string) domain.Issue {
		t.Helper()
		return authRequest[domain.Issue](t, f.admin, http.MethodPost, api+"/issues", map[string]string{
			"title": title, "teamId": team, "projectId": p.ID, "projectMilestoneId": p.Milestones[0].ID,
		}, ws, http.StatusCreated)
	}
	var project domain.Project
	for i := range 4 {
		name := fmt.Sprintf("Timeline %d", i)
		project = authRequest[domain.Project](t, f.admin, http.MethodPost, api+"/projects", map[string]any{
			"name": name, "teamIds": []string{team}, "milestoneDetails": []map[string]string{{"name": "Launch"}},
		}, ws, http.StatusCreated)
		if len(project.Milestones) != 1 {
			t.Fatal("missing milestone")
		}
		create(project, name)
	}

	// Claim only this workspace's jobs, one per project, before starting the refresh.
	db := rtSQL(t, config)
	defer db.Close()
	due := pinnedRequestRebind(config.Driver, "UPDATE post_commit_jobs SET due_at=-1 WHERE workspace_key=? AND kind=? AND claim_token=''")
	if _, err := db.ExecContext(t.Context(), due, ws, store.PostCommitProjectProgress); err != nil {
		t.Fatal(err)
	}
	var jobs [4]store.PostCommitJob
	for i := range jobs {
		job, err := repo.ClaimPostCommitJob(t.Context(), time.UnixMilli(-1), postCommitLease)
		if err != nil || job.Workspace != ws || job.Kind != store.PostCommitProjectProgress {
			t.Fatalf("progress job %d: %v", i, err)
		}
		jobs[i] = job
	}

	// Leave the first publication to the next request. Each of its three
	// snapshots then overlaps another committed progress update.
	repo.SetSaveCatchUpSink(nil, nil)
	release := repo.HoldWriteLockForTesting()
	err := repo.RunProjectProgressJob(t.Context(), jobs[0])
	release()
	if err != nil || !repo.WorkspaceNeedsRefresh(ws) {
		t.Fatal("expected a pending progress update", err)
	}
	var builds, races atomic.Int32
	store.SetReloadBeforeInstallForTesting(t, func() {
		if n := builds.Add(1); n <= 3 {
			if err := repo.RunProjectProgressJob(t.Context(), jobs[n]); err != nil {
				t.Errorf("progress job %d: %v", n, err)
			}
		}
	})
	old := diagnoseWorkspaceReload
	defer func() { diagnoseWorkspaceReload = old }()
	diagnoseWorkspaceReload = func(_ time.Time, _ time.Duration, _ store.WorkspaceReloadTrace, err error) {
		if errors.Is(err, store.ErrWorkspaceReloadRace) {
			races.Add(1)
		}
	}
	created := create(project, "After progress")
	if races.Load() != 1 || builds.Load() != 4 || repo.WorkspaceNeedsRefresh(ws) || created.Project == nil || created.Project.ID != project.ID {
		t.Fatalf("races=%d builds=%d pending=%t project=%v", races.Load(), builds.Load(), repo.WorkspaceNeedsRefresh(ws), created.Project)
	}
}
