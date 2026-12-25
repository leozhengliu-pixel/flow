package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/coordination"
	"flow/api/internal/domain"
	"flow/api/internal/store"

	"github.com/alicebob/miniredis/v2"
)

// A name-only edit uses the ordinary scoped writer. It can install a current
// source without the summary writer's event receipt. The first protected GET
// must establish freshness independently, then reuse that proof on the next GET.
func TestProjectInstallReceiptRename(t *testing.T) {
	t.Setenv("FLOW_RECORD_PEER_SYNC", "off")
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	f := apiKeyScopeFixture(t, openScaleServerTestStore(t, config))
	ws := f.data.Workspace.URLKey
	redis := miniredis.RunT(t)
	coordinator, err := coordination.Open(t.Context(), coordination.Config{
		Mode: "standalone", Addrs: []string{redis.Addr()}, Prefix: "rename-receipt", ConnectTimeout: time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = coordinator.Close() })
	repo := openScaleServerTestStore(t, config)
	repo.SetWorkspaceCoordinator(coordinator)
	var reloads atomic.Int64
	s := &server{store: repo, coordinator: coordinator, uploadPath: t.TempDir(),
		reloadWorkspaceFn: func(ctx context.Context, workspace string) error {
			reloads.Add(1)
			return repo.ReloadWorkspace(ctx, workspace)
		},
	}
	// Isolate the demand-driven check from the listener's initial reload.
	s.coordinationStarted.Store(true)
	handler := newTestHandler(t, s)
	if err := s.stopDeliveryScheduler(t.Context()); err != nil {
		t.Fatal(err)
	}

	const project = "scope-allowed-project"
	request := func(method, body string) int64 {
		t.Helper()
		var probes atomic.Int64
		ctx := store.WithSQLStatementObserver(t.Context(), func(query string) {
			if strings.Contains(query, "workspace_record_journal_heads") && strings.Contains(query, "domain_event_sequencing") {
				probes.Add(1)
			}
		})
		req := httptest.NewRequestWithContext(ctx, method, f.host.URL+"/api/projects/"+project, strings.NewReader(body))
		req.Header.Set("X-Workspace-Key", ws)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		for _, cookie := range f.admin.Jar.Cookies(req.URL) {
			req.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		var got domain.Project
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &got) != nil || got.ID != project || got.Name != "Receipt rename" {
			t.Fatalf("%s status=%d project=%q name=%q", method, w.Code, got.ID, got.Name)
		}
		return probes.Load()
	}
	request(http.MethodPatch, `{"name":"Receipt rename"}`)
	shared, err := s.sharedWorkspaceVersion(t.Context(), ws)
	if applied := s.workspaceVersions.current(ws); err != nil || shared != 1 || applied != 0 {
		t.Fatalf("rename without receipt shared=%d applied=%d err=%v", shared, applied, err)
	}
	state, err := repo.WorkspacePeerState(t.Context(), ws)
	if err != nil || !state.Current {
		t.Fatalf("ordinary edit did not install an exact source: current=%t err=%v", state.Current, err)
	}
	before := reloads.Load()
	for _, want := range []int64{1, 0} {
		probes := request(http.MethodGet, "")
		applied := s.workspaceVersions.current(ws)
		if count := reloads.Load() - before; probes != want || applied != shared || count != 0 {
			t.Fatalf("protected read probes=%d want=%d applied=%d shared=%d reloads=%d", probes, want, applied, shared, count)
		}
	}
}
