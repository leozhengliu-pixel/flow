package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"

	"flow/api/internal/coordination"
	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

type sseFrameEvent struct {
	idLine string
	event  domain.RealtimeEvent
}

func startLiveSSEReader(t *testing.T, handler http.Handler, req *http.Request) (<-chan sseFrameEvent, <-chan struct{}, func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(req.Context())
	req = req.WithContext(ctx)
	pr, pw := io.Pipe()
	frames := make(chan sseFrameEvent, 64)
	done := make(chan struct{})
	rec := &pipeSSEWriter{header: make(http.Header), pw: pw}
	go func() {
		defer close(done)
		defer pw.Close()
		handler.ServeHTTP(rec, req)
	}()
	go func() {
		defer close(frames)
		scanner := bufio.NewScanner(pr)
		scanner.Buffer(make([]byte, 64<<10), 4<<20)
		var idLine string
		for scanner.Scan() {
			line := scanner.Text()
			if v, ok := strings.CutPrefix(line, "id: "); ok {
				idLine = v
				continue
			}
			if raw, ok := strings.CutPrefix(line, "data: "); ok {
				var ev domain.RealtimeEvent
				if err := json.Unmarshal([]byte(raw), &ev); err == nil && ev.Type != "" {
					frames <- sseFrameEvent{idLine: idLine, event: ev}
				}
				idLine = ""
			}
		}
	}()
	stop := func() {
		cancel()
		_ = pr.Close()
		<-done
	}
	return frames, done, stop
}

type pipeSSEWriter struct {
	header http.Header
	code   int
	pw     *io.PipeWriter
	mu     sync.Mutex
}

func (w *pipeSSEWriter) Header() http.Header { return w.header }
func (w *pipeSSEWriter) WriteHeader(code int) {
	w.mu.Lock()
	if w.code == 0 {
		w.code = code
	}
	w.mu.Unlock()
}
func (w *pipeSSEWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	if w.code == 0 {
		w.code = http.StatusOK
	}
	w.mu.Unlock()
	return w.pw.Write(p)
}
func (w *pipeSSEWriter) Flush() {}

func waitSSEFrame(t *testing.T, ch <-chan sseFrameEvent, match func(sseFrameEvent) bool) sseFrameEvent {
	t.Helper()
	deadline := time.After(8 * time.Second)
	for {
		select {
		case frame, ok := <-ch:
			if !ok {
				t.Fatal("SSE stream closed before expected event")
			}
			if match(frame) {
				return frame
			}
		case <-deadline:
			t.Fatal("timed out waiting for SSE event")
		}
	}
}

func openLaggingPeerServer(t *testing.T) (writer *store.SQLiteStore, f scalePlatformFixture, reader *store.SQLiteStore, peer *server, handler http.Handler, reloads *atomic.Int64, committed chan domain.RealtimeEvent) {
	t.Helper()
	t.Setenv("FLOW_RECORD_PEER_SYNC", "off")
	cfg := platformDatabaseFixtureScaleDatabaseConfig(t)
	writer = openScaleServerTestStore(t, cfg)
	f = apiKeyScopeFixture(t, writer)
	redis := miniredis.RunT(t)
	coord, err := coordination.Open(t.Context(), coordination.Config{
		Mode: "standalone", Addrs: []string{redis.Addr()}, Prefix: idgen.New("sql-live-"), ConnectTimeout: time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = coord.Close() })
	committed = make(chan domain.RealtimeEvent, 64)
	ws := f.data.Workspace.URLKey
	writer.SetRealtimeSink(func(workspace string, event domain.RealtimeEvent) {
		if workspace != ws {
			return
		}
		if event.Seq == 0 && !ephemeralRealtimeEvent(event.Type) {
			event.Seq = writer.DomainEventSeq(t.Context(), event.ID)
		}
		select {
		case committed <- event:
		default:
		}
	})
	reader = openScaleServerTestStore(t, cfg)
	reloads = &atomic.Int64{}
	peer = &server{
		store:       reader,
		coordinator: coord,
		uploadPath:  t.TempDir(),
		reloadWorkspaceFn: func(context.Context, string) error {
			reloads.Add(1)
			return errors.New("peer reload blocked")
		},
	}
	peer.coordinationStarted.Store(true)
	// Also pre-populate a failed reload entry so any legacy freshness barrier fails fast.
	done := make(chan struct{})
	close(done)
	peer.workspaceVersions.mu.Lock()
	peer.workspaceVersions.loading = map[string]*workspaceReload{ws: {done: done, err: errors.New("peer reload blocked")}}
	peer.workspaceVersions.mu.Unlock()
	handler = newTestHandler(t, peer)
	if err := peer.stopDeliveryScheduler(t.Context()); err != nil {
		t.Fatal(err)
	}
	return writer, f, reader, peer, handler, reloads, committed
}

func drainCommittedOfType(t *testing.T, ch <-chan domain.RealtimeEvent, kind string) domain.RealtimeEvent {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case ev := <-ch:
			if ev.Type == kind {
				return ev
			}
		case <-deadline:
			t.Fatalf("did not capture committed %s event", kind)
		}
	}
}

func authClientRequest[T any](t *testing.T, client *http.Client, method, url string, input any, workspaceKey, clientID string, wantStatus int) T {
	t.Helper()
	var body io.Reader
	if input != nil {
		encoded, err := json.Marshal(input)
		if err != nil {
			t.Fatal(err)
		}
		body = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(t.Context(), method, url, body)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Workspace-Key", workspaceKey)
	if input != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if clientID != "" {
		req.Header.Set("X-Client-ID", clientID)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != wantStatus {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("%s %s status=%d want=%d body=%s", method, url, resp.StatusCode, wantStatus, string(raw))
	}
	var out T
	if wantStatus != http.StatusNoContent {
		_ = json.NewDecoder(resp.Body).Decode(&out)
	}
	return out
}

func sessionSSERequest(t *testing.T, client *http.Client, baseURL, ws string) *http.Request {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, baseURL+"/api/realtime/events", nil)
	req.Header.Set("X-Workspace-Key", ws)
	for _, cookie := range client.Jar.Cookies(req.URL) {
		req.AddCookie(cookie)
	}
	return req
}

func TestRealtimeSQLSnapshotBehindReplicaBlockedRefresh(t *testing.T) {
	writer, f, reader, peer, handler, reloads, committed := openLaggingPeerServer(t)
	ws := f.data.Workspace.URLKey
	memberClient, _ := resourceAccessScaleJoin(t, f, "Public Viewer", idgen.New("pub-viewer-")+"@example.test", "member", "scope-public")

	// Move writer ahead before the stream opens so reader starts behind and stays behind.
	authRequest[domain.Project](t, f.admin, http.MethodPatch, f.host.URL+"/api/projects/scope-allowed-project", map[string]string{"name": "Ahead before stream"}, ws, http.StatusOK)
	_ = drainCommittedOfType(t, committed, "project.updated")
	if _, err := peer.coordinator.CacheIncr(t.Context(), peer.workspaceVersionKey(ws)); err != nil {
		t.Fatal(err)
	}
	beforeDecodes := reader.WorkspaceMetadataDecodes()

	frames, _, stop := startLiveSSEReader(t, handler, sessionSSERequest(t, memberClient, f.host.URL, ws))
	defer stop()
	waitSSEFrame(t, frames, func(fe sseFrameEvent) bool { return fe.event.Type == "connected" })

	// 1. project.updated on a project WITH dependencies (scope-project has both allowed and hidden deps).
	authClientRequest[domain.Project](t, f.admin, http.MethodPatch, f.host.URL+"/api/projects/scope-project",
		map[string]string{"name": "Project With Deps v2"}, ws, "rig-client-1", http.StatusOK)
	projEv := drainCommittedOfType(t, committed, "project.updated")
	peer.receiveRemoteEvent(coordination.EventEnvelope{Workspace: ws, Event: projEv})
	got := waitSSEFrame(t, frames, func(fe sseFrameEvent) bool { return fe.event.ID == projEv.ID })
	if got.event.Type != "project.updated" || got.event.ClientID != "rig-client-1" {
		t.Fatalf("unexpected project frame: %+v", got.event)
	}
	var projPayload struct {
		Entity domain.Project `json:"entity"`
	}
	if err := json.Unmarshal(got.event.Payload, &projPayload); err != nil {
		t.Fatal(err)
	}
	if projPayload.Entity.Name != "Project With Deps v2" ||
		!slices.Contains(projPayload.Entity.DependencyIDs, "scope-allowed-project") ||
		slices.Contains(projPayload.Entity.DependencyIDs, "scope-hidden-project") {
		t.Fatalf("wrong projected project: name=%q deps=%v", projPayload.Entity.Name, projPayload.Entity.DependencyIDs)
	}

	// 2. Late / out-of-order project.updated arriving after a later seq already delivered.
	authClientRequest[domain.Project](t, f.admin, http.MethodPatch, f.host.URL+"/api/projects/scope-allowed-project",
		map[string]string{"name": "Late Peer Project"}, ws, "rig-client-late", http.StatusOK)
	lateProjEv := drainCommittedOfType(t, committed, "project.updated")
	authRequest[domain.Issue](t, f.admin, http.MethodPatch, f.host.URL+"/api/issue-records/scope-issue",
		map[string]string{"title": "Later Issue Seq"}, ws, http.StatusOK)
	laterIssueEv := drainCommittedOfType(t, committed, "issue.updated")
	if lateProjEv.Seq <= 0 || laterIssueEv.Seq <= lateProjEv.Seq {
		t.Fatalf("expected increasing seqs, got project=%d issue=%d", lateProjEv.Seq, laterIssueEv.Seq)
	}
	// Deliver the higher seq first, then the lower seq from the peer.
	peer.realtime.publish(ws, laterIssueEv)
	gotIssue := waitSSEFrame(t, frames, func(fe sseFrameEvent) bool { return fe.event.ID == laterIssueEv.ID })
	if !strings.Contains(string(gotIssue.event.Payload), "Later Issue Seq") {
		t.Fatalf("missing updated issue payload: %s", string(gotIssue.event.Payload))
	}
	peer.receiveRemoteEvent(coordination.EventEnvelope{Workspace: ws, Event: lateProjEv})
	gotLate := waitSSEFrame(t, frames, func(fe sseFrameEvent) bool { return fe.event.ID == lateProjEv.ID })
	if gotLate.event.Type != "project.updated" || gotLate.event.ClientID != "rig-client-late" || gotLate.event.Seq != 0 ||
		!strings.Contains(string(gotLate.event.Payload), "Late Peer Project") {
		t.Fatalf("late peer project dropped or corrupted: %+v payload=%s", gotLate.event, string(gotLate.event.Payload))
	}

	// 3. comment.created on visible issue while replica stays behind.
	authRequest[domain.Comment](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records/scope-issue/comments",
		map[string]string{"body": "Peer comment on lagging replica"}, ws, http.StatusCreated)
	commentEv := drainCommittedOfType(t, committed, "comment.created")
	peer.receiveRemoteEvent(coordination.EventEnvelope{Workspace: ws, Event: commentEv})
	gotComment := waitSSEFrame(t, frames, func(fe sseFrameEvent) bool { return fe.event.ID == commentEv.ID })
	if gotComment.event.Type != "comment.created" || gotComment.event.AggregateID != "scope-issue" {
		t.Fatalf("unexpected comment frame: %+v", gotComment.event)
	}

	// 4. document.created & document.updated (brand new doc never present in reader's installed image).
	createdDoc := authRequest[domain.Document](t, f.admin, http.MethodPost, f.host.URL+"/api/documents",
		map[string]any{"title": "Brand New Remote Doc", "teamIds": []string{"scope-public"}}, ws, http.StatusCreated)
	docCreatedEv := drainCommittedOfType(t, committed, "document.created")
	peer.receiveRemoteEvent(coordination.EventEnvelope{Workspace: ws, Event: docCreatedEv})
	gotDocCreate := waitSSEFrame(t, frames, func(fe sseFrameEvent) bool { return fe.event.ID == docCreatedEv.ID })
	if !strings.Contains(string(gotDocCreate.event.Payload), "Brand New Remote Doc") {
		t.Fatalf("missing created document payload: %s", string(gotDocCreate.event.Payload))
	}
	authRequest[domain.Document](t, f.admin, http.MethodPatch, f.host.URL+"/api/documents/"+createdDoc.ID,
		map[string]any{"title": "Updated Remote Doc"}, ws, http.StatusOK)
	docUpdatedEv := drainCommittedOfType(t, committed, "document.updated")
	peer.receiveRemoteEvent(coordination.EventEnvelope{Workspace: ws, Event: docUpdatedEv})
	gotDocUpdate := waitSSEFrame(t, frames, func(fe sseFrameEvent) bool { return fe.event.ID == docUpdatedEv.ID })
	if !strings.Contains(string(gotDocUpdate.event.Payload), "Updated Remote Doc") {
		t.Fatalf("missing updated document payload: %s", string(gotDocUpdate.event.Payload))
	}

	// 5. presence.updated with both visible new doc and private hidden issue.
	presPayload, _ := json.Marshal(map[string]any{"presence": []domain.Presence{
		{ClientID: "vis-doc-client", User: f.data.Viewer, DocumentID: createdDoc.ID},
		{ClientID: "hid-issue-client", User: f.data.Viewer, IssueID: "scope-hidden-issue"},
	}})
	presEv := domain.RealtimeEvent{ID: idgen.New("pres_"), Type: "presence.updated", Payload: presPayload, CreatedAt: time.Now().UTC()}
	peer.receiveRemoteEvent(coordination.EventEnvelope{Workspace: ws, Event: presEv})
	gotPres := waitSSEFrame(t, frames, func(fe sseFrameEvent) bool { return fe.event.ID == presEv.ID })
	if !strings.Contains(string(gotPres.event.Payload), "vis-doc-client") || strings.Contains(string(gotPres.event.Payload), "hid-issue-client") {
		t.Fatalf("wrong lagging presence filtering: %s", string(gotPres.event.Payload))
	}

	// Verify zero reloads, zero metadata decodes, and replica stayed permanently behind.
	if reloads.Load() != 0 {
		t.Fatalf("blocked peer reload was called %d times", reloads.Load())
	}
	if gotDecodes := reader.WorkspaceMetadataDecodes(); gotDecodes != beforeDecodes {
		t.Fatalf("metadata decodes increased %d -> %d", beforeDecodes, gotDecodes)
	}
	state, err := reader.WorkspacePeerState(t.Context(), ws)
	if err != nil || state.Current {
		t.Fatalf("expected reader to remain behind: state=%+v err=%v", state, err)
	}
	_ = writer
}

func TestRealtimeSQLSnapshotRecordAdvancesDuringDelivery(t *testing.T) {
	_, f, _, peer, _, reloads, _ := openLaggingPeerServer(t)
	ws := f.data.Workspace.URLKey
	_, viewer := resourceAccessScaleJoin(t, f, "Adv Viewer", idgen.New("adv-viewer-")+"@example.test", "member", "scope-public")

	// Advance both an unrelated project and the target project during ReadLiveRealtimeProject.
	var fired atomic.Bool
	r := scaleRequest(ws, viewer)
	r = r.WithContext(store.WithSQLStatementObserver(r.Context(), func(stmt string) {
		if strings.Contains(stmt, "JOIN workspace_metadata_records p ON") && strings.Contains(stmt, "JOIN record_versions v ON") && fired.CompareAndSwap(false, true) {
			authRequest[domain.Project](t, f.admin, http.MethodPatch, f.host.URL+"/api/projects/scope-hidden-project",
				map[string]string{"name": "Concurrent Unrelated"}, ws, http.StatusOK)
			authRequest[domain.Project](t, f.admin, http.MethodPatch, f.host.URL+"/api/projects/scope-allowed-project",
				map[string]string{"name": "Advanced Target v3"}, ws, http.StatusOK)
		}
	}))
	w := httptest.NewRecorder()
	ev := domain.RealtimeEvent{ID: idgen.New("evt_adv_"), Type: "project.updated", AggregateID: "scope-allowed-project", ClientID: "adv-client", Payload: json.RawMessage(`{}`), CreatedAt: time.Now().UTC()}
	if !peer.writeProjectedRealtime(w, r, ev) {
		t.Fatalf("stream broke when record advanced concurrently: body=%s", w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "Advanced Target v3") || !strings.Contains(w.Body.String(), "adv-client") || strings.Contains(w.Body.String(), "resync_required") {
		t.Fatalf("did not deliver current project version: %s", w.Body.String())
	}
	if reloads.Load() != 0 {
		t.Fatalf("unexpected reloads: %d", reloads.Load())
	}
}

func TestRealtimeSQLSnapshotRevocationBetweenAdmissionAndDelivery(t *testing.T) {
	writer, f, _, peer, handler, reloads, committed := openLaggingPeerServer(t)
	ws := f.data.Workspace.URLKey

	// Lag reader behind before tests.
	authRequest[domain.Project](t, f.admin, http.MethodPatch, f.host.URL+"/api/projects/scope-allowed-project", map[string]string{"name": "Revocation Lag"}, ws, http.StatusOK)
	_ = drainCommittedOfType(t, committed, "project.updated")

	t.Run("member-removed", func(t *testing.T) {
		client, user := resourceAccessScaleJoin(t, f, "Removed Member", idgen.New("rm-mem-")+"@example.test", "member", "scope-public")
		frames, done, stop := startLiveSSEReader(t, handler, sessionSSERequest(t, client, f.host.URL, ws))
		defer stop()
		waitSSEFrame(t, frames, func(fe sseFrameEvent) bool { return fe.event.Type == "connected" })

		if err := writer.RemoveMember(t.Context(), f.data.Workspace.ID, user.ID); err != nil {
			t.Fatal(err)
		}
		authRequest[domain.Project](t, f.admin, http.MethodPatch, f.host.URL+"/api/projects/scope-allowed-project", map[string]string{"name": "Secret After Removal"}, ws, http.StatusOK)
		ev := drainCommittedOfType(t, committed, "project.updated")
		peer.receiveRemoteEvent(coordination.EventEnvelope{Workspace: ws, Event: ev})
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("stream did not close after member removal")
		}
		for frame := range frames {
			if strings.Contains(string(frame.event.Payload), "Secret After Removal") || frame.event.ID == ev.ID {
				t.Fatalf("revoked member received event: %+v", frame.event)
			}
		}
	})

	t.Run("session-logged-out", func(t *testing.T) {
		client, _ := resourceAccessScaleJoin(t, f, "Logged Out", idgen.New("logout-mem-")+"@example.test", "member", "scope-public")
		req := sessionSSERequest(t, client, f.host.URL, ws)
		cookie, err := req.Cookie(sessionCookieName)
		if err != nil {
			t.Fatal(err)
		}
		frames, done, stop := startLiveSSEReader(t, handler, req)
		defer stop()
		waitSSEFrame(t, frames, func(fe sseFrameEvent) bool { return fe.event.Type == "connected" })

		if err := writer.Logout(t.Context(), cookie.Value); err != nil {
			t.Fatal(err)
		}
		authRequest[domain.Project](t, f.admin, http.MethodPatch, f.host.URL+"/api/projects/scope-allowed-project", map[string]string{"name": "Secret After Logout"}, ws, http.StatusOK)
		ev := drainCommittedOfType(t, committed, "project.updated")
		peer.receiveRemoteEvent(coordination.EventEnvelope{Workspace: ws, Event: ev})
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("stream did not close after logout")
		}
		for frame := range frames {
			if strings.Contains(string(frame.event.Payload), "Secret After Logout") || frame.event.ID == ev.ID {
				t.Fatalf("logged-out session received event: %+v", frame.event)
			}
		}
	})

	t.Run("api-key-revoked", func(t *testing.T) {
		_, key := apiKeyScopeCredential(t, f, "user", "selected", []string{"scope-public"}, []string{"read"})
		r := (scalePrincipal{user: f.data.Viewer, key: &key}).request(ws)
		// Warm the live cache before revocation.
		w1 := httptest.NewRecorder()
		ev1 := domain.RealtimeEvent{ID: idgen.New("key_warm_"), Type: "project.updated", AggregateID: "scope-allowed-project", Payload: json.RawMessage(`{}`), CreatedAt: time.Now().UTC()}
		if !peer.writeProjectedRealtime(w1, r, ev1) || !strings.Contains(w1.Body.String(), "scope-allowed-project") {
			t.Fatalf("warm API key delivery failed: %s", w1.Body.String())
		}
		now := time.Now().UTC()
		if err := writer.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.revoke_key", key.ID, nil, func(data *domain.Bootstrap) error {
			for i := range data.APIKeys {
				if data.APIKeys[i].ID == key.ID {
					data.APIKeys[i].RevokedAt = &now
					return nil
				}
			}
			return errors.New("key missing")
		}); err != nil {
			t.Fatal(err)
		}
		w2 := httptest.NewRecorder()
		ev2 := domain.RealtimeEvent{ID: idgen.New("key_revoked_"), Type: "project.updated", AggregateID: "scope-allowed-project", Payload: json.RawMessage(`{}`), CreatedAt: time.Now().UTC()}
		if peer.writeProjectedRealtime(w2, r, ev2) || w2.Body.Len() != 0 {
			t.Fatalf("revoked API key delivered data: body=%s", w2.Body.String())
		}
	})

	t.Run("private-team-revoked-keeps-stream-alive", func(t *testing.T) {
		client, user := resourceAccessScaleJoin(t, f, "Private Member", idgen.New("priv-mem-")+"@example.test", "member", "scope-public")
		if err := writer.SetTeamMembership(t.Context(), f.data.Workspace.ID, "scope-private", user.ID, "member", true); err != nil {
			t.Fatal(err)
		}
		frames, _, stop := startLiveSSEReader(t, handler, sessionSSERequest(t, client, f.host.URL, ws))
		defer stop()
		waitSSEFrame(t, frames, func(fe sseFrameEvent) bool { return fe.event.Type == "connected" })

		// Revoke private team membership while keeping workspace membership.
		if err := writer.SetTeamMembership(t.Context(), f.data.Workspace.ID, "scope-private", user.ID, "member", false); err != nil {
			t.Fatal(err)
		}
		authRequest[domain.Issue](t, f.admin, http.MethodPatch, f.host.URL+"/api/issue-records/scope-hidden-issue",
			map[string]string{"title": "Top Secret Private Issue"}, ws, http.StatusOK)
		hiddenEv := drainCommittedOfType(t, committed, "issue.updated")
		peer.receiveRemoteEvent(coordination.EventEnvelope{Workspace: ws, Event: hiddenEv})

		authRequest[domain.Project](t, f.admin, http.MethodPatch, f.host.URL+"/api/projects/scope-allowed-project",
			map[string]string{"name": "Public After Private Revoke"}, ws, http.StatusOK)
		publicEv := drainCommittedOfType(t, committed, "project.updated")
		peer.receiveRemoteEvent(coordination.EventEnvelope{Workspace: ws, Event: publicEv})

		got := waitSSEFrame(t, frames, func(fe sseFrameEvent) bool {
			if fe.event.ID == hiddenEv.ID || strings.Contains(string(fe.event.Payload), "Top Secret Private Issue") {
				t.Fatalf("private issue leaked after team revocation: %+v", fe.event)
			}
			return fe.event.ID == publicEv.ID
		})
		if !strings.Contains(string(got.event.Payload), "Public After Private Revoke") {
			t.Fatalf("stream did not stay alive for public event: %s", string(got.event.Payload))
		}
	})

	t.Run("revoked-before-budget-fallback", func(t *testing.T) {
		_, user := resourceAccessScaleJoin(t, f, "Revoked Fallback", idgen.New("rev-fb-")+"@example.test", "member", "scope-public")
		if err := writer.RemoveMember(t.Context(), f.data.Workspace.ID, user.ID); err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		oversized := domain.RealtimeEvent{
			ID: idgen.New("big_rev_"), Type: "project.updated", AggregateID: "scope-allowed-project",
			Payload: bytes.Repeat([]byte("a"), 300<<10), CreatedAt: time.Now().UTC(),
		}
		if peer.writeProjectedRealtime(w, scaleRequest(ws, user), oversized) || w.Body.Len() != 0 {
			t.Fatalf("revoked user received fallback marker: body=%s", w.Body.String())
		}
	})

	if reloads.Load() != 0 {
		t.Fatalf("unexpected reloads during revocation tests: %d", reloads.Load())
	}
}

func TestRealtimeSQLSnapshotSharedBoundedProjection(t *testing.T) {
	writer, f, _, peer, _, reloads, _ := openLaggingPeerServer(t)
	ws := f.data.Workspace.URLKey

	// Create 3 public-only viewers and 3 private+public viewers (stays under the 8-login auth limiter).
	var viewers []struct {
		user       domain.User
		seePrivate bool
	}
	for i := range 3 {
		_, pub := resourceAccessScaleJoin(t, f, "Pub Cohort", idgen.New("pub-c-")+"@example.test", "member", "scope-public")
		viewers = append(viewers, struct {
			user       domain.User
			seePrivate bool
		}{pub, false})
		_, priv := resourceAccessScaleJoin(t, f, "Priv Cohort", idgen.New("priv-c-")+"@example.test", "member", "scope-public")
		if err := writer.SetTeamMembership(t.Context(), f.data.Workspace.ID, "scope-private", priv.ID, "member", true); err != nil {
			t.Fatal(err)
		}
		viewers = append(viewers, struct {
			user       domain.User
			seePrivate bool
		}{priv, true})
		_ = i
	}
	// Lag reader behind.
	authRequest[domain.Project](t, f.admin, http.MethodPatch, f.host.URL+"/api/projects/scope-project",
		map[string]string{"name": "Shared Fanout Project"}, ws, http.StatusOK)

	// Warm viewer access once so we measure fan-out source reads cleanly.
	warmEv := domain.RealtimeEvent{ID: idgen.New("warm_"), Type: "project.updated", AggregateID: "scope-allowed-project", Payload: json.RawMessage(`{}`), CreatedAt: time.Now().UTC()}
	for _, v := range viewers {
		w := httptest.NewRecorder()
		if !peer.writeProjectedRealtime(w, scaleRequest(ws, v.user), warmEv) {
			t.Fatal("warm delivery failed")
		}
	}
	for range viewers {
		_, stop := peer.realtime.subscribe(ws)
		t.Cleanup(stop)
	}
	baselineBudget := peer.realtime.budget.used.Load()

	ev := domain.RealtimeEvent{ID: idgen.New("fanout_proj_"), Type: "project.updated", AggregateID: "scope-project", ClientID: "fanout-client", Payload: json.RawMessage(`{}`), CreatedAt: time.Now().UTC()}
	var projectReads atomic.Int64
	var wg sync.WaitGroup
	start := make(chan struct{})
	for _, v := range viewers {
		wg.Go(func() {
			r := scaleRequest(ws, v.user)
			ctx := store.WithSQLStatementObserver(r.Context(), func(stmt string) {
				if strings.Contains(stmt, "JOIN workspace_metadata_records p ON") && strings.Contains(stmt, "JOIN record_versions v ON") {
					projectReads.Add(1)
				}
			})
			<-start
			w := httptest.NewRecorder()
			if !peer.writeProjectedRealtime(w, r.WithContext(ctx), ev) {
				t.Errorf("fan-out delivery failed for %s", v.user.ID)
				return
			}
			body := w.Body.String()
			if !strings.Contains(body, "Shared Fanout Project") || !strings.Contains(body, "scope-allowed-project") {
				t.Errorf("missing expected project payload for %s: %s", v.user.ID, body)
			}
			if strings.Contains(body, "scope-hidden-project") != v.seePrivate {
				t.Errorf("wrong private dependency visibility for %s (want %t): %s", v.user.ID, v.seePrivate, body)
			}
		})
	}
	close(start)
	wg.Wait()

	// Expect exactly 1 shared SQL root project read across all 8 streams.
	if projectReads.Load() != 1 {
		t.Fatalf("expected 1 shared project SQL read across %d streams, got %d queries", len(viewers), projectReads.Load())
	}
	if peer.realtime.budget.used.Load() != baselineBudget {
		t.Fatalf("realtime budget leaked: before=%d after=%d", baselineBudget, peer.realtime.budget.used.Load())
	}
	if reloads.Load() != 0 {
		t.Fatalf("unexpected reloads: %d", reloads.Load())
	}
}

func TestRealtimeSQLSnapshotOversizedFallbackKeepsStreamAlive(t *testing.T) {
	writer, f, _, peer, handler, reloads, committed := openLaggingPeerServer(t)
	ws := f.data.Workspace.URLKey
	client, _ := resourceAccessScaleJoin(t, f, "Fallback Viewer", idgen.New("fb-viewer-")+"@example.test", "member", "scope-public")

	frames, _, stop := startLiveSSEReader(t, handler, sessionSSERequest(t, client, f.host.URL, ws))
	defer stop()
	waitSSEFrame(t, frames, func(fe sseFrameEvent) bool { return fe.event.Type == "connected" })

	// Make the stored project body exceed ProjectEventProofBytes so the live
	// SQL reader returns ErrEventSourceBudget and emits a live-validated resync
	// marker without a cursor id, keeping the stream open for later events.
	if err := writer.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "project.updated", "scope-allowed-project", map[string]string{"name": "Huge"}, func(data *domain.Bootstrap) error {
		for i := range data.Projects {
			if data.Projects[i].ID == "scope-allowed-project" {
				data.Projects[i].Description = strings.Repeat("x", store.ProjectEventProofBytes+4096)
				return nil
			}
		}
		return errors.New("project missing")
	}); err != nil {
		t.Fatal(err)
	}
	oversizedEv := drainCommittedOfType(t, committed, "project.updated")
	peer.receiveRemoteEvent(coordination.EventEnvelope{Workspace: ws, Event: oversizedEv})
	resync := waitSSEFrame(t, frames, func(fe sseFrameEvent) bool { return fe.event.Type == "workspace.resync_required" })
	if resync.idLine != "" {
		t.Fatalf("fallback resync must not emit cursor id line, got %q", resync.idLine)
	}

	// Shrink the project back and verify the same stream delivers the next event.
	if err := writer.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "project.updated", "scope-allowed-project", map[string]string{"name": "Compact"}, func(data *domain.Bootstrap) error {
		for i := range data.Projects {
			if data.Projects[i].ID == "scope-allowed-project" {
				data.Projects[i].Description = "small"
				return nil
			}
		}
		return errors.New("project missing")
	}); err != nil {
		t.Fatal(err)
	}
	_ = drainCommittedOfType(t, committed, "project.updated")
	authClientRequest[domain.Project](t, f.admin, http.MethodPatch, f.host.URL+"/api/projects/scope-allowed-project",
		map[string]string{"name": "Alive After Fallback"}, ws, "after-fallback", http.StatusOK)
	nextEv := drainCommittedOfType(t, committed, "project.updated")
	peer.receiveRemoteEvent(coordination.EventEnvelope{Workspace: ws, Event: nextEv})
	got := waitSSEFrame(t, frames, func(fe sseFrameEvent) bool { return fe.event.ID == nextEv.ID })
	if got.event.ClientID != "after-fallback" || !strings.Contains(string(got.event.Payload), "Alive After Fallback") {
		t.Fatalf("stream did not stay alive after fallback: %+v", got.event)
	}
	if reloads.Load() != 0 {
		t.Fatalf("unexpected reloads: %d", reloads.Load())
	}
}

func TestRealtimePeerBackgroundReload(t *testing.T) {
	t.Run("blocked-failed-and-coalesced-reload", func(t *testing.T) {
		t.Setenv("FLOW_RECORD_PEER_SYNC", "off")
		cfg := platformDatabaseFixtureScaleDatabaseConfig(t)
		writer := openScaleServerTestStore(t, cfg)
		f := apiKeyScopeFixture(t, writer)
		ws := f.data.Workspace.URLKey
		redis := miniredis.RunT(t)
		coord, err := coordination.Open(t.Context(), coordination.Config{
			Mode: "standalone", Addrs: []string{redis.Addr()}, Prefix: idgen.New("bg-reload-"), ConnectTimeout: time.Second,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = coord.Close() })
		committed := make(chan domain.RealtimeEvent, 64)
		writer.SetRealtimeSink(func(workspace string, event domain.RealtimeEvent) {
			if workspace != ws {
				return
			}
			if event.Seq == 0 && !ephemeralRealtimeEvent(event.Type) {
				event.Seq = writer.DomainEventSeq(t.Context(), event.ID)
			}
			committed <- event
		})
		reader := openScaleServerTestStore(t, cfg)
		reloadStarted := make(chan struct{})
		unblockReload := make(chan struct{})
		var reloadCalls atomic.Int32
		var sawPeerPriority atomic.Bool
		peer := &server{
			store:       reader,
			coordinator: coord,
			uploadPath:  t.TempDir(),
			reloadWorkspaceFn: func(ctx context.Context, key string) error {
				if store.PeerInstall(ctx) {
					sawPeerPriority.Store(true)
				}
				n := reloadCalls.Add(1)
				if n == 1 {
					close(reloadStarted)
					select {
					case <-unblockReload:
					case <-ctx.Done():
						return ctx.Err()
					}
					return errors.New("simulated peer reload failure")
				}
				return reader.ReloadWorkspace(ctx, key)
			},
		}
		peer.coordinationStarted.Store(true)
		handler := newTestHandler(t, peer)
		if err := peer.stopDeliveryScheduler(t.Context()); err != nil {
			t.Fatal(err)
		}

		viewer, _ := resourceAccessScaleJoin(t, f, "Reload Viewer", idgen.New("bg-viewer-")+"@example.test", "member", "scope-public")
		frames, _, stop := startLiveSSEReader(t, handler, sessionSSERequest(t, viewer, f.host.URL, ws))
		defer stop()
		waitSSEFrame(t, frames, func(fe sseFrameEvent) bool { return fe.event.Type == "connected" })

		sendEdit := func(name, clientID string) domain.RealtimeEvent {
			authClientRequest[domain.Project](t, f.admin, http.MethodPatch, f.host.URL+"/api/projects/scope-allowed-project",
				map[string]string{"name": name}, ws, clientID, http.StatusOK)
			ev := drainCommittedOfType(t, committed, "project.updated")
			if _, err := coord.CacheIncr(t.Context(), peer.workspaceVersionKey(ws)); err != nil {
				t.Fatal(err)
			}
			peer.receiveRemoteEvent(coordination.EventEnvelope{Workspace: ws, Event: ev})
			return ev
		}

		// (a) First event starts the background reload which blocks; SSE still delivers immediately.
		ev1 := sendEdit("Blocked 1", "bg-1")
		got1 := waitSSEFrame(t, frames, func(fe sseFrameEvent) bool { return fe.event.ID == ev1.ID })
		if !strings.Contains(string(got1.event.Payload), "Blocked 1") {
			t.Fatalf("unexpected payload while reload blocked: %s", string(got1.event.Payload))
		}
		select {
		case <-reloadStarted:
		case <-time.After(5 * time.Second):
			t.Fatal("background peer reload did not start")
		}

		// While the first reload is still blocked, three more events arrive immediately and coalesce.
		for i, name := range []string{"Blocked 2", "Blocked 3", "Blocked 4"} {
			ev := sendEdit(name, "bg-more-"+strconv.Itoa(i))
			got := waitSSEFrame(t, frames, func(fe sseFrameEvent) bool { return fe.event.ID == ev.ID })
			if !strings.Contains(string(got.event.Payload), name) {
				t.Fatalf("event %s delayed or altered while reload blocked: %s", name, string(got.event.Payload))
			}
		}
		// Installed copy is still behind while blocked.
		if state, err := reader.WorkspacePeerState(t.Context(), ws); err != nil || state.Current {
			t.Fatalf("expected installed copy to still be behind while blocked: state=%+v err=%v", state, err)
		}

		// (b) Unblock the failing first reload: the coalesced follow-up reload runs and catches up
		// with NO HTTP request to the peer at all.
		close(unblockReload)
		if err := peer.remoteEvents.waitReloadIdle(t.Context(), ws); err != nil {
			t.Fatal(err)
		}
		if calls := reloadCalls.Load(); calls != 2 {
			t.Fatalf("expected 1 failed + 1 coalesced follow-up reload, got %d", calls)
		}
		if !sawPeerPriority.Load() {
			t.Fatal("background peer reload did not use store.WithPeerInstall priority")
		}
		// Verify installed copy became current without any request.
		if state, err := reader.WorkspacePeerState(t.Context(), ws); err != nil || !state.Current {
			t.Fatalf("replica installed copy did not catch up without a request: state=%+v err=%v", state, err)
		}
		installed, ok := reader.BootstrapFor(ws)
		if !ok {
			t.Fatal("workspace missing from reader installed map")
		}
		foundCurrent := false
		for _, p := range installed.Projects {
			if p.ID == "scope-allowed-project" && p.Name == "Blocked 4" {
				foundCurrent = true
			}
		}
		if !foundCurrent {
			t.Fatalf("installed copy did not reflect latest project name without a request")
		}
	})

	t.Run("peer-sync-sidechannel-reloads-without-request", func(t *testing.T) {
		t.Setenv("FLOW_RECORD_PEER_SYNC", "on")
		cfg := platformDatabaseFixtureScaleDatabaseConfig(t)
		writer := openScaleServerTestStore(t, cfg)
		f := apiKeyScopeFixture(t, writer)
		ws := f.data.Workspace.URLKey
		reader := openScaleServerTestStore(t, cfg)
		peer := &server{store: reader, uploadPath: t.TempDir()}
		peer.coordinationStarted.Store(true)
		_ = newTestHandler(t, peer)
		if err := peer.stopDeliveryScheduler(t.Context()); err != nil {
			t.Fatal(err)
		}
		// Advance writer, then deliver an unsequenced side-channel event (Seq==0) to peer.
		authRequest[domain.Project](t, f.admin, http.MethodPatch, f.host.URL+"/api/projects/scope-allowed-project",
			map[string]string{"name": "Sidechannel Current"}, ws, http.StatusOK)
		side := domain.RealtimeEvent{ID: idgen.New("side_"), Type: "project.updated", AggregateID: "scope-allowed-project", CreatedAt: time.Now().UTC()}
		peer.remoteEvents.push(ws, side, true, func(string) {})
		peer.applyRemoteEvents(ws)
		if err := peer.remoteEvents.waitReloadIdle(t.Context(), ws); err != nil {
			t.Fatal(err)
		}
		if state, err := reader.WorkspacePeerState(t.Context(), ws); err != nil || !state.Current {
			t.Fatalf("peer-sync sidechannel did not refresh installed copy: state=%+v err=%v", state, err)
		}
	})

	t.Run("workspace-catalog-create-rename-delete-without-request", func(t *testing.T) {
		t.Setenv("FLOW_RECORD_PEER_SYNC", "off")
		cfg := platformDatabaseFixtureScaleDatabaseConfig(t)
		redis := miniredis.RunT(t)
		coord, err := coordination.Open(t.Context(), coordination.Config{
			Mode: "standalone", Addrs: []string{redis.Addr()}, Prefix: idgen.New("ws-cat-"), ConnectTimeout: time.Second, LockTTL: 5 * time.Second, LockWait: 5 * time.Second,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = coord.Close() })
		writer := openScaleServerTestStore(t, cfg)
		writer.SetWorkspaceCoordinator(coord)
		f := apiKeyScopeFixture(t, writer)
		reader := openScaleServerTestStore(t, cfg)
		reader.SetWorkspaceCoordinator(coord)
		peer := &server{store: reader, coordinator: coord, uploadPath: t.TempDir()}
		peer.coordinationStarted.Store(true)
		_ = newTestHandler(t, peer)
		if err := peer.stopDeliveryScheduler(t.Context()); err != nil {
			t.Fatal(err)
		}
		writer.SetRealtimeSink(func(workspace string, event domain.RealtimeEvent) {
			peer.receiveRemoteEvent(coordination.EventEnvelope{Workspace: workspace, Event: event})
		})

		createdKey := idgen.New("peer-ws-")
		renamedKey := idgen.New("peer-ws-moved-")
		t.Cleanup(func() {
			_ = writer.DeleteWorkspace(context.Background(), createdKey)
			_ = writer.DeleteWorkspace(context.Background(), renamedKey)
		})
		waitCatalog := func(desc string, check func() bool) {
			t.Helper()
			deadline := time.Now().Add(8 * time.Second)
			for time.Now().Before(deadline) {
				if check() {
					return
				}
				time.Sleep(25 * time.Millisecond)
			}
			t.Fatalf("timed out waiting for peer catalog: %s", desc)
		}

		// 1. Create on peer -> appears here without a request.
		created, err := writer.CreateWorkspace(store.ContextWithActor(t.Context(), f.data.Viewer), "Peer Space", createdKey, "us")
		if err != nil {
			t.Fatal(err)
		}
		waitCatalog("created workspace appears", func() bool { return reader.HasWorkspace(createdKey) })

		// 2. Rename on peer -> moves from old key to new key without a request.
		renamed := created.Workspace
		renamed.Name = "Peer Space Renamed"
		renamed.URLKey = renamedKey
		if _, err := writer.UpdateWorkspace(store.ContextWithActor(t.Context(), f.data.Viewer), createdKey, renamed); err != nil {
			t.Fatal(err)
		}
		waitCatalog("renamed workspace moves", func() bool {
			return !reader.HasWorkspace(createdKey) && reader.HasWorkspace(renamedKey)
		})

		// 3. Delete on peer -> disappears here without a request.
		if err := writer.DeleteWorkspace(store.ContextWithActor(t.Context(), f.data.Viewer), renamedKey); err != nil {
			t.Fatal(err)
		}
		waitCatalog("deleted workspace disappears", func() bool { return !reader.HasWorkspace(renamedKey) })
	})
}
