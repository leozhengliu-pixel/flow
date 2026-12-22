package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"flow/api/internal/coordination"
	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"

	"github.com/alicebob/miniredis/v2"
)

// Throwaway: does the peer's key use write make a membership change fail?
func TestMembershipChangeAfterPeerKeyUse(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	writer := openScaleServerTestStore(t, config)
	f := setupPolicyDifferential(t, writer)
	workspace := f.data.Workspace.URLKey
	redis := miniredis.RunT(t)
	coordinator, err := coordination.Open(t.Context(), coordination.Config{
		Mode: "standalone", Addrs: []string{redis.Addr()}, Prefix: workspace, ConnectTimeout: time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = coordinator.Close() })
	config.MaxOpenConns = 1
	peer := &server{store: openScaleServerTestStore(t, config), coordinator: coordinator, uploadPath: t.TempDir()}
	peer.coordinationStarted.Store(true)
	cleanupTestServer(t, peer)

	prefix := idgen.New("directory-peer-")
	private, _ := seedPublicDirectory(t, f, prefix)
	_, user := resourceAccessScaleJoin(t, f.scalePlatformFixture, "Directory member", prefix+"@example.test", "member", f.public)
	if err := writer.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "test.directory_lag", "", nil, func(data *domain.Bootstrap) error {
		data.Labels = append(data.Labels,
			domain.IssueLabel{ID: prefix + "label", Scope: "workspace", Name: "Directory label", ResourceType: "issue"},
			domain.IssueLabel{ID: prefix + "hidden", Scope: private, Name: "Restricted label", ResourceType: "issue"})
		data.Initiatives = append(data.Initiatives, domain.Initiative{
			ID: prefix + "initiative", Name: "Directory initiative", LeadTeamID: f.public, Creator: data.Viewer,
		})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := coordinator.CacheIncr(t.Context(), peer.workspaceVersionKey(workspace)); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	close(done)
	peer.workspaceVersions.mu.Lock()
	peer.workspaceVersions.loading = map[string]*workspaceReload{workspace: {done: done, err: errors.New("directory install unavailable")}}
	peer.workspaceVersions.mu.Unlock()
	behind := func() {
		t.Helper()
		if state, err := peer.store.WorkspacePeerState(t.Context(), workspace); err != nil || state.Current {
			t.Fatalf("expected a lagging replica, current=%t err=%v", state.Current, err)
		}
	}
	behind()
	gate := newMetadataReadGate(1, 0, 50*time.Millisecond, 0)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/teams", peer.listTeamsConnection)
	handler := gate.holdProjections(peer.withColdMetadataRouteMux(mux, peer.authenticate(mux)))
	drain := func(stores ...*store.SQLiteStore) {
		t.Helper()
		for _, repo := range stores {
			if err := repo.DrainCredentialActivity(t.Context()); err != nil {
				t.Fatal(err)
			}
		}
	}
	const rounds = 300
	failed, overlapped := map[bool]int{}, map[bool]int{}
	for i := range 2 * rounds {
		drained := i%2 == 1
		key := scaleKey(t, f.scalePlatformFixture, []string{"read"}, []string{f.public})
		drain(writer, peer.store)
		store.KeyWriteForProbe.Store(nil)
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, f.host.URL+"/api/teams?first=100", nil)
		r.Header.Set("X-Workspace-Key", workspace)
		r.Header.Set("Authorization", "Bearer "+key)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("round %d: key read %d %.200s", i, w.Code, w.Body)
		}
		if drained {
			drain(peer.store)
		}
		started := time.Now()
		err := writer.SetTeamMembership(t.Context(), f.data.Workspace.ID, private, user.ID, "member", true)
		ended := time.Now()
		drain(writer, peer.store)
		write := store.KeyWriteForProbe.Load()
		if write == nil {
			t.Fatalf("round %d: the peer wrote no key use", i)
		}
		overlap := write[0].Before(ended) && (write[1].IsZero() || write[1].After(started))
		if overlap {
			overlapped[drained]++
		}
		if err != nil {
			failed[drained]++
			code := -1
			var sqlite interface{ Code() int }
			if errors.As(err, &sqlite) {
				code = sqlite.Code()
			}
			t.Logf("round %d drained=%t code=%d overlap=%t call=%s key write from %s to %s of the call: %v", i, drained, code, overlap,
				ended.Sub(started), write[0].Sub(started), write[1].Sub(started), err)
			continue
		}
		if err := writer.SetTeamMembership(t.Context(), f.data.Workspace.ID, private, user.ID, "member", false); err != nil {
			t.Fatalf("round %d: removal: %v", i, err)
		}
	}
	behind()
	t.Logf("RESULT rounds=%d per arm; not drained: failed=%d overlapped=%d; drained: failed=%d overlapped=%d",
		rounds, failed[false], overlapped[false], failed[true], overlapped[true])
}
