package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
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

// Ask for the position of one actual PATCH. A no-op must not carry
// evidence from the previous edit to the same project.
func TestBootstrapProjectBarrierHTTP(t *testing.T) {
	checkProjectBarrier(t, "name", func(p domain.Project) string { return p.Name })
}

func TestBootstrapProjectBarrierSummary(t *testing.T) {
	checkProjectBarrier(t, "summary", func(p domain.Project) string { return p.Summary })
}

func checkProjectBarrier(t *testing.T, field string, value func(domain.Project) string) {
	t.Helper()
	const header = "X-Flow-Journal-Head"
	t.Setenv("FLOW_RECORD_PEER_SYNC", "off")
	enableLocalStoreShadowTest(t)
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	writer := openScaleServerTestStore(t, config)
	f := resourceAccessScaleFixture(t, writer)
	workspace, workspaceID, viewer := f.data.Workspace.URLKey, f.data.Workspace.ID, f.data.Viewer.ID
	project := authRequest[domain.Project](t, f.admin, http.MethodPost, f.host.URL+"/api/projects",
		map[string]any{"name": "Before", "teamIds": []string{f.data.Teams[0].ID}}, workspace, http.StatusCreated)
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
	// Both barrier tests count the request's own working memory, so the refresh that follows a request is held back.
	peer.workspaceCatchUps.grace = time.Hour
	peer.coordinationStarted.Store(true) // Miss pubsub, but observe the real Redis version.
	handler := newTestHandler(t, peer)
	if err := peer.stopDeliveryScheduler(t.Context()); err != nil {
		t.Fatal(err)
	}
	var published atomic.Pointer[domain.RealtimeEvent]
	writer.SetRealtimeSink(func(ws string, event domain.RealtimeEvent) {
		if event.Type == "project.updated" && event.AggregateID == project.ID && ws == workspace {
			published.Store(&event)
		}
		f.service.publishRealtime(ws, event)
	})
	defer writer.SetRealtimeSink(f.service.publishRealtime)
	edit := func(name string, negotiate bool) string {
		t.Helper()
		raw, err := json.Marshal(map[string]string{field: name})
		if err != nil {
			t.Fatal(err)
		}
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPatch, f.host.URL+"/api/projects/"+project.ID, strings.NewReader(string(raw)))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Workspace-Key", workspace)
		if negotiate {
			req.Header.Set(header, "request")
		}
		resp, err := f.admin.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var updated domain.Project
		if resp.StatusCode != http.StatusOK || json.NewDecoder(resp.Body).Decode(&updated) != nil || updated.ID != project.ID || value(updated) != name {
			t.Fatalf("unexpected project edit: status=%d", resp.StatusCode)
		}
		return resp.Header.Get(header)
	}
	if edit("Ordinary", false) != "" {
		t.Fatal("ordinary edit acquired a barrier header")
	}
	previous := published.Load()
	token := edit("Negotiated", true)
	event := published.Load()
	if event == nil || previous == event || event.ActorID != viewer {
		t.Fatal("missing committed event")
	}
	proof, err := writer.ReadJournalBarrier(t.Context(), workspace, workspaceID, viewer, event.ID)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal([3]string{workspaceID, viewer, proof.AuthzEpoch})
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(raw)
	tag := base64.RawURLEncoding.EncodeToString(sum[:])
	if token != tag+"."+proof.Head {
		t.Fatal("response did not identify this committed transaction")
	}
	if edit("Negotiated", true) != "" || published.Load() != event {
		t.Fatal("no-op replayed evidence of another commit")
	}
	if _, err := coordinator.CacheIncr(t.Context(), peer.workspaceVersionKey(workspace)); err != nil {
		t.Fatal(err)
	}
	before, err := reader.WorkspacePeerState(t.Context(), workspace)
	if err != nil || before.Current || before.WorkspaceID != workspaceID {
		t.Fatalf("reader must be behind: %v", err)
	}
	release := reader.HoldWriteLockForTesting()
	defer release()
	for _, tc := range []struct {
		name, value   string
		shadow, match bool
	}{
		{"covered", token, false, true},
		{"shadow", token, true, true},
		{"future", tag + ".9223372036854775807", false, false},
		{"other-authority", "other." + proof.Head, false, false},
		{"malformed", tag + ".0" + proof.Head, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var trace store.WorkspaceReloadTrace
			ctx := store.WithWorkspaceReloadTrace(t.Context(), &trace)
			req := httptest.NewRequestWithContext(ctx, http.MethodGet, f.host.URL+"/api/issue-records/bootstrap", nil)
			req.Header.Set("X-Workspace-Key", workspace)
			req.Header.Set(header, tc.value)
			if tc.shadow {
				req.Header.Set(localStoreHeader, localStoreShadowCapability)
			}
			for _, cookie := range f.admin.Jar.Cookies(req.URL) {
				req.AddCookie(cookie)
			}
			w := httptest.NewRecorder()
			work := reader.MetadataWorkUsedForTesting()
			handler.ServeHTTP(w, req)
			if w.Code != http.StatusOK || reloads.Load() != 0 || trace.InstallWait != 0 || trace.LockedReload != 0 {
				t.Fatalf("status=%d reloads=%d trace=%+v", w.Code, reloads.Load(), trace)
			}
			if reader.MetadataWorkUsedForTesting() != work {
				t.Fatal("retained work")
			}
			var data domain.Bootstrap
			if err := json.Unmarshal(w.Body.Bytes(), &data); err != nil {
				t.Fatal(err)
			}
			if data.Viewer.ID != viewer || data.Workspace.ID != workspaceID || !slices.ContainsFunc(data.Projects, func(p domain.Project) bool {
				return p.ID == project.ID && value(p) == "Negotiated"
			}) {
				t.Fatal("missing committed project or wrong scope")
			}
			ack := w.Header().Get(header)
			if tc.match {
				if ack != tag+"."+strconv.FormatInt(before.Head, 10) {
					t.Fatal("wrong snapshot acknowledgement")
				}
			} else if ack != "" {
				t.Fatal("confirmed an unsupported floor")
			}
			if (w.Header().Get(localStoreHeader) != "") != tc.shadow || w.Header().Get(changeCursorHeader) == "" {
				t.Fatal("existing cursors changed")
			}
		})
	}
}

// Hold an HTTP response after its transaction commits. A new head from a
// second project must not replace the first transaction's journal position.
func TestBootstrapProjectBarrierInterleaved(t *testing.T) {
	writer := openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t))
	f := resourceAccessScaleFixture(t, writer)
	ws, id, actor := f.data.Workspace.URLKey, f.data.Workspace.ID, f.data.Viewer.ID
	create := func(name string) string {
		return authRequest[domain.Project](t, f.admin, http.MethodPost, f.host.URL+"/api/projects", map[string]any{"name": name, "teamIds": []string{f.data.Teams[0].ID}}, ws, http.StatusCreated).ID
	}
	a, b := create("One"), create("Two")
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	committed, release := make(chan string, 1), make(chan struct{})
	var second atomic.Pointer[domain.RealtimeEvent]
	writer.SetRealtimeSink(func(key string, e domain.RealtimeEvent) {
		if key != ws || e.Type != "project.updated" || e.ActorID != actor {
			return
		}
		switch e.AggregateID {
		case a:
			committed <- e.ID
			select {
			case <-release:
			case <-ctx.Done():
			}
		case b:
			second.Store(&e)
		}
	})
	defer writer.SetRealtimeSink(f.service.publishRealtime)
	edit := func(project string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(ctx, http.MethodPatch, f.host.URL+"/api/projects/"+project, strings.NewReader(`{"summary":"edited"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Workspace-Key", ws)
		req.Header.Set(journalBarrierHeader, "request")
		for _, cookie := range f.admin.Jar.Cookies(req.URL) {
			req.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		f.host.Config.Handler.ServeHTTP(w, req)
		return w
	}
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- edit(a) }()
	var firstID string
	select {
	case firstID = <-committed:
	case w := <-done:
		t.Fatalf("no first commit, status=%d", w.Code)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	later := edit(b)
	close(release)
	first := <-done
	if ctx.Err() != nil || second.Load() == nil || later.Code != http.StatusOK || first.Code != http.StatusOK {
		t.Fatalf("edits failed: first=%d second=%d err=%v", first.Code, later.Code, ctx.Err())
	}
	check := func(w *httptest.ResponseRecorder, event string) int64 {
		t.Helper()
		proof, err := writer.ReadJournalBarrier(ctx, ws, id, actor, event)
		if err != nil || w.Header().Get(journalBarrierHeader) != journalBarrierTag(id, actor, proof.AuthzEpoch)+"."+proof.Head {
			t.Fatalf("response did not identify its own commit: %v", err)
		}
		pos, err := strconv.ParseInt(proof.Head, 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		return pos
	}
	if check(first, firstID) >= check(later, second.Load().ID) {
		t.Fatal("expected two strictly ordered journal positions")
	}
}
