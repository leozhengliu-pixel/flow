package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/coordination"
	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"

	"github.com/alicebob/miniredis/v2"
)

// The test observes the server's committed events on an isolated writer.
// This is not a write-response cursor or a production request correlation ID.
func TestBootstrapProjectBarrierBoundary(t *testing.T) {
	t.Setenv("FLOW_RECORD_PEER_SYNC", "off")
	enableLocalStoreShadowTest(t)
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	writer := openScaleServerTestStore(t, config)
	f := resourceAccessScaleFixture(t, writer)
	workspace, workspaceID := f.data.Workspace.URLKey, f.data.Workspace.ID
	viewer := f.data.Viewer.ID
	create := func(name string) domain.Project {
		t.Helper()
		return authRequest[domain.Project](t, f.admin, http.MethodPost, f.host.URL+"/api/projects",
			map[string]any{"name": name, "teamIds": []string{f.data.Teams[0].ID}}, workspace, http.StatusCreated)
	}
	a, b := create("Before A"), create("Before B")
	redis := miniredis.RunT(t)
	coordinator, err := coordination.Open(t.Context(), coordination.Config{
		Mode: "standalone", Addrs: []string{redis.Addr()}, Prefix: idgen.New("bootstrap-peer-"), ConnectTimeout: time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = coordinator.Close() })
	reader := openScaleServerTestStore(t, config)
	if !reader.BoundedMetadataEnabled() || !reader.RecordJournalReady() {
		t.Fatal("expected bounded metadata and a ready journal")
	}
	var reloads atomic.Int64
	peer := &server{
		store: reader, coordinator: coordinator, uploadPath: t.TempDir(),
		reloadWorkspaceFn: func(context.Context, string) error {
			// Fail immediately instead of making the test depend on the
			// workspace timeout while the local writer holds the lock.
			reloads.Add(1)
			return errors.New("bootstrap joined a workspace reload")
		},
	}
	// The working memory compared below is the request's own, so the refresh of the copy that follows a request
	// is held back. TestCatchUpWhileTheWriterIsBusy covers the memory of that refresh.
	peer.workspaceCatchUps.grace = time.Hour
	peer.coordinationStarted.Store(true) // Miss pubsub, but observe the real Redis version.
	handler := newTestHandler(t, peer)
	if err := peer.stopDeliveryScheduler(t.Context()); err != nil {
		t.Fatal(err)
	}
	state := func(t *testing.T) store.PeerWorkspaceState {
		t.Helper()
		got, err := reader.WorkspacePeerState(t.Context(), workspace)
		if err != nil || got.WorkspaceID != workspaceID {
			t.Fatalf("read peer state: workspace match=%t error=%v", got.WorkspaceID == workspaceID, err)
		}
		return got
	}
	initial := state(t)
	if !initial.Current {
		t.Fatal("reader must start current")
	}
	var first, second atomic.Pointer[domain.RealtimeEvent]
	writer.SetRealtimeSink(func(ws string, event domain.RealtimeEvent) {
		if event.Type == "project.updated" && ws == workspace {
			switch event.AggregateID {
			case a.ID:
				first.Store(&event)
			case b.ID:
				second.Store(&event)
			}
		}
		f.service.publishRealtime(ws, event)
	})
	defer writer.SetRealtimeSink(f.service.publishRealtime)
	edit := func(id, name string, slot *atomic.Pointer[domain.RealtimeEvent]) (store.JournalBarrier, int64) {
		t.Helper()
		updated := authRequest[domain.Project](t, f.admin, http.MethodPatch, f.host.URL+"/api/projects/"+id,
			map[string]string{"name": name}, workspace, http.StatusOK)
		event := slot.Load()
		if updated.ID != id || updated.Name != name || event == nil || event.ActorID != viewer || event.ID == "" {
			t.Fatal("expected committed edit and its actor's event")
		}
		proof, err := writer.ReadJournalBarrier(t.Context(), workspace, workspaceID, viewer, event.ID)
		if err != nil || proof.UserID != viewer || proof.WorkspaceID != workspaceID || proof.Generation == "" ||
			!strings.HasPrefix(proof.AuthzEpoch, proof.Generation+":") {
			t.Fatalf("missing event-specific commit proof: %v", err)
		}
		seq, err := strconv.ParseInt(proof.Head, 10, 64)
		if err != nil || seq <= initial.Head {
			t.Fatalf("missing transaction position: %d %v", seq, err)
		}
		return proof, seq
	}
	earlier, low := edit(a.ID, "After A", &first)
	latest, high := edit(b.ID, "After B", &second)
	if high <= low || earlier.Generation != latest.Generation {
		t.Fatal("expected two ordered positions in the same generation")
	}
	// The first position can still be confirmed only if its authority
	// remains valid. Neither a later event nor a new epoch can replace it.
	prior, err := writer.ReadJournalBarrier(t.Context(), workspace, workspaceID, viewer, first.Load().ID)
	if earlier.AuthzEpoch == latest.AuthzEpoch {
		if err != nil || prior != earlier {
			t.Fatalf("first edit moved to a different position: %v", err)
		}
	} else if !errors.Is(err, store.ErrRecordJournalUnavailable) || prior != (store.JournalBarrier{}) {
		t.Fatalf("first edit acquired another epoch: %v", err)
	}
	if _, err := coordinator.CacheIncr(t.Context(), peer.workspaceVersionKey(workspace)); err != nil {
		t.Fatal(err)
	}
	before := state(t)
	if before.Current || before.Head < high || latest.Generation+":"+before.AuthzEpoch != latest.AuthzEpoch {
		t.Fatal("expected unapplied journal positions at the reader")
	}
	release := reader.HoldWriteLockForTesting()
	defer release()
	var trace store.WorkspaceReloadTrace
	ctx := store.WithWorkspaceReloadTrace(t.Context(), &trace)
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, f.host.URL+"/api/issue-records/bootstrap", nil)
	req.Header.Set("X-Workspace-Key", workspace)
	req.Header.Set(localStoreHeader, localStoreShadowCapability)
	for _, cookie := range f.admin.Jar.Cookies(req.URL) {
		req.AddCookie(cookie)
	}
	w := httptest.NewRecorder()
	work := reader.MetadataWorkUsedForTesting()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusOK || reloads.Load() != 0 || trace.InstallWait != 0 || trace.LockedReload != 0 {
		t.Fatalf("status=%d reloads=%d trace=%+v", w.Code, reloads.Load(), trace)
	}
	if after := state(t); after.Current || after.InstalledRevision != before.InstalledRevision || reader.MetadataWorkUsedForTesting() != work {
		t.Fatal("read changed installed state or retained work")
	}
	var data domain.Bootstrap
	if err := json.Unmarshal(w.Body.Bytes(), &data); err != nil {
		t.Fatal(err)
	}
	var stamp localStoreStamp
	if err := json.Unmarshal([]byte(w.Header().Get(localStoreHeader)), &stamp); err != nil {
		t.Fatal(err)
	}
	head, err := strconv.ParseInt(stamp.Head, 10, 64)
	if err != nil || head < high || head > before.Head || stamp.AuthzEpoch != latest.AuthzEpoch ||
		stamp.ViewerID != viewer || stamp.WorkspaceID != workspaceID || data.Workspace.ID != workspaceID || data.Viewer.ID != viewer {
		t.Fatalf("snapshot does not cover the latest commit: head=%d lower=%d err=%v", head, high, err)
	}
	for id, name := range map[string]string{a.ID: "After A", b.ID: "After B"} {
		if !slices.ContainsFunc(data.Projects, func(p domain.Project) bool { return p.ID == id && p.Name == name }) {
			t.Fatal("journal position was returned with a stale project")
		}
	}
	t.Logf("first=%d second=%d snapshot=%d reloads=%d", low, high, head, reloads.Load())
}
