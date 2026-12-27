package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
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

func personalStreamRefresh(peer *server, key string) *workspaceReload {
	v := &peer.workspaceVersions
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.loading[key]
}

// Observe only a refresh the stream started. It may already have finished.
func awaitPersonalStreamRefresh(t *testing.T, peer *server, key string) {
	t.Helper()
	if load := personalStreamRefresh(peer, key); load != nil {
		select {
		case <-load.done:
			if load.err != nil {
				t.Fatal(load.err)
			}
		case <-time.After(8 * time.Second):
			t.Fatal("personal stream refresh did not finish")
		}
	}
}

func TestRealtimePersonalStreamReconnect(t *testing.T) {
	p := newSyncChangesPair(t)
	handler := newHandler(p.peer)
	if err := p.peer.stopDeliveryScheduler(t.Context()); err != nil {
		t.Fatal(err)
	}
	data := authRequest[domain.Bootstrap](t, p.admin, http.MethodPost, p.host.URL+"/api/workspaces",
		map[string]any{"urlKey": normalizeWorkspaceKey(idgen.New("stream-")), "name": "Stream", "tutorial": false}, "", http.StatusCreated)
	key := data.Workspace.URLKey
	p.resources.workspaces = append(p.resources.workspaces, key)
	if p.peer.store.HasWorkspace(key) {
		t.Fatal("expected an uninstalled workspace")
	}
	connect := func(id string) string {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
		defer cancel()
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, p.host.URL+"/api/realtime/events", nil)
		req.Header.Set("X-Workspace-Key", key)
		for _, cookie := range p.admin.Jar.Cookies(req.URL) {
			req.AddCookie(cookie)
		}
		rec := httptest.NewRecorder()
		sent := false
		w := encodingFlushRecorder{ResponseRecorder: rec, onFlush: func() {
			if sent {
				cancel()
				return
			}
			sent = true
			p.peer.realtime.publish(key, domain.RealtimeEvent{ID: id, Type: "notifications.batch_updated",
				ActorID: data.Viewer.ID, Payload: []byte("{}"), CreatedAt: time.Now().UTC()})
		}}
		handler.ServeHTTP(w, req)
		if rec.Code != http.StatusOK || ctx.Err() == context.DeadlineExceeded || !strings.Contains(rec.Body.String(), `"type":"connected"`) {
			t.Fatalf("stream %s: status=%d err=%v", id, rec.Code, ctx.Err())
		}
		return rec.Body.String()
	}
	if body := connect("first-batch"); strings.Count(body, "retry:") != 1 || strings.Contains(body, "first-batch") {
		t.Fatal("expected one retry on the cold stream")
	}
	awaitPersonalStreamRefresh(t, p.peer, key)
	if body := connect("next-batch"); strings.Contains(body, "retry:") || strings.Count(body, `"id":"next-batch"`) != 1 {
		t.Fatal("expected the next stream to deliver the personal event without a retry")
	}
}

func TestRealtimeSessionPreferenceReplay(t *testing.T) {
	p := newSyncChangesPair(t)
	handler := newHandler(p.peer)
	if err := p.peer.stopDeliveryScheduler(t.Context()); err != nil {
		t.Fatal(err)
	}
	ws := p.data.Workspace
	since, err := p.repository.RealtimeSubscriptionHead(t.Context(), ws.ID)
	if err != nil {
		t.Fatal(err)
	}
	const kind = "workspace_preferences.updated"
	if err := p.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), ws.URLKey, kind, "workspace", nil, func(data *domain.Bootstrap) error {
		data.WorkspaceSettings.DisableAdminBypass = !data.WorkspaceSettings.DisableAdminBypass
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	p.assertBehind(t)
	release := holdRouteRefresh(t, p.peer, ws.URLKey)
	target := p.host.URL + "/api/realtime/events?workspace=" + ws.URLKey + "&issues=paged&workspaceId=" + ws.ID + "&since=" + strconv.FormatInt(since, 10)
	connect := func() string {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
		defer cancel()
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, target, nil)
		req.Header.Set("Accept", "text/event-stream")
		for _, cookie := range p.admin.Jar.Cookies(req.URL) {
			req.AddCookie(cookie)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(encodingFlushRecorder{ResponseRecorder: rec, onFlush: func() {
			release()
			if strings.Contains(rec.Body.String(), kind) {
				cancel()
			}
		}}, req)
		body := rec.Body.String()
		if rec.Code != http.StatusOK || ctx.Err() == context.DeadlineExceeded || !strings.Contains(body, `"type":"connected"`) || strings.Contains(body, "workspace.resync_required") {
			t.Fatalf("preference replay status=%d err=%v", rec.Code, ctx.Err())
		}
		return body
	}
	if body := connect(); strings.Count(body, "retry:") != 1 || strings.Contains(body, kind) {
		t.Fatal("expected one retry while the peer refreshes")
	}
	awaitPersonalStreamRefresh(t, p.peer, ws.URLKey)
	if body := connect(); strings.Contains(body, "retry:") || strings.Count(body, kind) != 1 || !strings.Contains(body, `"settingsChanged":true`) {
		t.Fatal("expected one preference update from the same cursor after refresh")
	}
}

func TestRealtimePersonalWorkspaceIdentity(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	writer := openScaleServerTestStore(t, config)
	f := resourceAccessScaleFixture(t, writer)
	peer := syncChangesPeer(t, f, config, "").peer
	key := normalizeWorkspaceKey(idgen.New("personal-"))
	create := func() domain.Bootstrap {
		data := authRequest[domain.Bootstrap](t, f.admin, "POST", f.host.URL+"/api/workspaces",
			map[string]any{"urlKey": key, "name": "Personal events", "tutorial": false}, "", http.StatusCreated)
		f.resources.workspaces = append(f.resources.workspaces, data.Workspace.URLKey)
		return data
	}
	f.data = create()
	check := func(name string, user domain.User, want error) {
		t.Helper()
		ctx := context.WithValue(t.Context(), authUserContextKey{}, user)
		r := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/realtime/events", nil)
		r.Header.Set("X-Workspace-Key", key)
		event := domain.RealtimeEvent{Type: "notifications.batch_updated", ActorID: user.ID}
		_, visible, err := peer.sessionEventFallback(r, &realtimeSession{workspaceID: f.data.Workspace.ID}, event)
		w := httptest.NewRecorder()
		if !errors.Is(err, want) || visible != (want == nil) || writeRealtimeRetry(w, err) != (want == store.ErrEventAccessStale) {
			t.Errorf("%s: visible=%t err=%v retry=%q, want %v", name, visible, err, w.Body.String(), want)
		}
	}
	_, member := resourceAccessScaleJoin(t, f, "Reader", idgen.New("personal-")+"@example.test", "member")
	if err := writer.RemoveMember(t.Context(), f.data.Workspace.ID, member.ID); err != nil {
		t.Fatal(err)
	}
	// Keep installation pending while another stream joins the same load.
	unlock := peer.store.HoldWriteLockForTesting()
	defer unlock()
	check("removed", member, store.ErrAuthForbidden)
	if personalStreamRefresh(peer, key) != nil {
		t.Fatal("refused stream requested installation")
	}
	check("not installed", f.data.Viewer, store.ErrEventAccessStale)
	load := personalStreamRefresh(peer, key)
	check("still installing", f.data.Viewer, store.ErrEventAccessStale)
	if load == nil || personalStreamRefresh(peer, key) != load {
		t.Fatal("expected both streams to share one installation")
	}
	unlock()
	awaitPersonalStreamRefresh(t, peer, key)
	check("installed", f.data.Viewer, nil)
	authRequest[domain.Project](t, f.admin, "POST", f.host.URL+"/api/projects",
		map[string]any{"name": "New project", "teamIds": []string{f.data.Teams[0].ID}}, key, http.StatusCreated)
	check("behind", f.data.Viewer, nil)
	if state, err := peer.store.WorkspacePeerState(t.Context(), key); err != nil || state.Current || personalStreamRefresh(peer, key) != nil {
		t.Fatal("expected the installed workspace to remain behind", err)
	}
	moved := authRequest[domain.Bootstrap](t, f.admin, "PATCH", f.host.URL+"/api/workspaces/"+key,
		map[string]string{"urlKey": normalizeWorkspaceKey(idgen.New("moved-")), "name": "Moved"}, key, http.StatusOK)
	f.resources.workspaces[len(f.resources.workspaces)-1] = moved.Workspace.URLKey
	f.data = create()
	if peer.store.MustWorkspaceID(key) != moved.Workspace.ID || f.data.Workspace.ID == moved.Workspace.ID {
		t.Fatal("expected the previous workspace at the reused address on the peer")
	}
	check("reused", f.data.Viewer, store.ErrEventAccessStale)
	awaitPersonalStreamRefresh(t, peer, key)
	check("replacement installed", f.data.Viewer, nil)
}

func TestRealtimeSessionPeerLag(t *testing.T) {
	t.Setenv("FLOW_RECORD_PEER_SYNC", "off")
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	writer := openScaleServerTestStore(t, config)
	f := apiKeyScopeFixture(t, writer)
	ws := f.data.Workspace.URLKey
	member, user := resourceAccessScaleJoin(t, f, "Stream member", idgen.New("stream-member-")+"@example.test", "member", "scope-public")
	other, bystander := resourceAccessScaleJoin(t, f, "Other stream", idgen.New("other-stream-")+"@example.test", "member", "scope-public")
	redis := miniredis.RunT(t)
	coordinator, err := coordination.Open(t.Context(), coordination.Config{Mode: "standalone", Addrs: []string{redis.Addr()}, Prefix: idgen.New("stream-lag"), ConnectTimeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = coordinator.Close() })
	reader := openScaleServerTestStore(t, config)
	var reloads atomic.Int64
	peer := &server{store: reader, coordinator: coordinator, uploadPath: t.TempDir(), reloadWorkspaceFn: func(context.Context, string) error {
		reloads.Add(1)
		return errors.New("unexpected reload during stream setup")
	}}
	peer.coordinationStarted.Store(true)
	handler := newTestHandler(t, peer)
	if err := peer.stopDeliveryScheduler(t.Context()); err != nil {
		t.Fatal(err)
	}
	var whenHead func()
	var atValidation func(int32)
	var stopAtValidation bool
	var queued string
	var showPrivate bool
	var live *domain.RealtimeEvent
	var roster, documents bool
	var browserQuery string
	var browserDone func(*httptest.ResponseRecorder) bool
	connect := func(t *testing.T, want int, preceding ...domain.RealtimeEvent) string {
		t.Helper()
		before := reloads.Load()
		ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
		defer cancel()
		var heads, validations atomic.Int32
		ctx = store.WithSQLStatementObserver(ctx, func(q string) {
			if strings.Contains(q, "SELECT head FROM workspace_event_seq WHERE workspace_id") || strings.Contains(q, "COALESCE(e.pruned,0)") {
				heads.Add(1)
			}
			if strings.Contains(q, "FROM auth_sessions s") && strings.Contains(q, "JOIN workspace_memberships m") && strings.Contains(q, "workspace_authz_epochs") {
				if heads.Load() == 0 {
					t.Error("session recheck before subscription head")
				}
				n := validations.Add(1)
				if stopAtValidation {
					peer.backgroundWork().stopServing()
				}
				if atValidation != nil {
					atValidation(n)
				}
			}
			if whenHead != nil && strings.Contains(q, "SELECT head FROM workspace_event_seq WHERE workspace_id") {
				op := whenHead
				whenHead = nil
				op()
			}
		})
		target := f.host.URL + "/api/realtime/events" + browserQuery
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, target, nil)
		if browserQuery != "" {
			req.Header.Set("Accept", "text/event-stream")
		} else {
			req.Header.Set("X-Workspace-Key", ws)
		}
		for _, cookie := range member.Jar.Cookies(req.URL) {
			req.AddCookie(cookie)
		}
		rec := httptest.NewRecorder()
		sent := false
		var handshakeChecks int32
		w := encodingFlushRecorder{ResponseRecorder: rec, onFlush: func() {
			if browserDone != nil && !browserDone(rec) {
				return
			}
			if queued != "" && !sent {
				sent = true
				return
			}
			if live != nil && !sent {
				sent = true
				handshakeChecks = validations.Load()
				for _, event := range preceding {
					peer.realtime.publish(ws, event)
				}
				peer.realtime.publish(ws, *live)
				return
			}
			cancel()
		}}
		handler.ServeHTTP(w, req)
		if browserDone != nil && (heads.Load() != 1 || ctx.Err() == context.DeadlineExceeded) {
			t.Fatalf("browser replay head reads=%d, context=%v", heads.Load(), ctx.Err())
		}
		if stopAtValidation {
			if validations.Load() != 1 || heads.Load() != 1 {
				t.Fatalf("shutdown after %d head reads and %d validations", heads.Load(), validations.Load())
			}
			assertRetryableOutage(t, rec)
		}
		if atValidation != nil {
			if validations.Load() != 2 || heads.Load() != 1 {
				t.Fatalf("status=%d validation reads=%d head reads=%d, want 2 and 1", rec.Code, validations.Load(), heads.Load())
			}
		} else if len(preceding) > 0 || live != nil && live.Type == "notification.created" {
			// Notification delivery may recheck the session after the handshake.
			if handshakeChecks != 1 {
				t.Fatalf("session checks at connected frame = %d, want 1", handshakeChecks)
			}
		} else if want == http.StatusOK && validations.Load() != 1 {
			t.Fatalf("live session checks after registration = %d, want 1", validations.Load())
		}
		if queued != "" && strings.Count(rec.Body.String(), `"id":"`+queued+`"`) != 1 {
			t.Fatal("event queued during authorization not delivered exactly once")
		}
		if strings.Contains(rec.Body.String(), "private-session") != (showPrivate && want == http.StatusOK) {
			t.Fatal("incorrect private issue visibility")
		}
		peer.realtime.mu.Lock()
		remaining := len(peer.realtime.subscribers[ws])
		peer.realtime.mu.Unlock()
		if live != nil {
			if !sent || ctx.Err() == context.DeadlineExceeded || !strings.Contains(rec.Body.String(), live.Type) || !strings.Contains(rec.Body.String(), live.ID) || strings.Contains(rec.Body.String(), "resync_required") || strings.Contains(rec.Body.String(), "hidden-update") {
				t.Fatalf("no valid live %s response: sent=%t timeout=%t retry=%t", live.Type, sent, ctx.Err() == context.DeadlineExceeded, strings.Contains(rec.Body.String(), "retry:"))
			}
			if live.Type == "project.updated" && !strings.Contains(rec.Body.String(), "Committed remotely") {
				t.Fatal("missing current project")
			}
			if live.Type == "presence.updated" && !strings.Contains(rec.Body.String(), "visible-update") {
				t.Fatal("missing visible presence")
			}
		}
		if remaining != 0 {
			t.Fatal("subscriber not released")
		}
		if strings.Contains(rec.Body.String(), "hidden-session") || strings.Contains(rec.Body.String(), "public-session") != (roster && want == http.StatusOK) {
			t.Fatal("incorrect initial presence visibility")
		}
		if strings.Contains(rec.Body.String(), "missing-doc-session") || strings.Contains(rec.Body.String(), "visible-doc-session") != (documents && want == http.StatusOK) {
			t.Fatalf("incorrect document visibility, status=%d", rec.Code)
		}
		connected := strings.Contains(rec.Body.String(), `"type":"connected"`)
		if rec.Code != want || connected != (want == http.StatusOK) || reloads.Load() != before {
			t.Fatalf("handshake status=%d connected=%t reloads=%d want=%d", rec.Code, connected, reloads.Load()-before, want)
		}
		return rec.Body.String()
	}
	t.Run("current", func(t *testing.T) { connect(t, http.StatusOK) })
	authRequest[domain.Project](t, f.admin, http.MethodPatch, f.host.URL+"/api/projects/scope-allowed-project", map[string]string{"name": "Committed remotely"}, ws, http.StatusOK)
	if _, err := coordinator.CacheIncr(t.Context(), peer.workspaceVersionKey(ws)); err != nil {
		t.Fatal(err)
	}
	lag := func() {
		state, err := reader.WorkspacePeerState(t.Context(), ws)
		if err != nil || state.Current || state.MetadataRevision <= state.InstalledRevision || peer.workspaceVersions.current(ws) != 0 {
			t.Fatalf("expected an uninstalled peer revision: %v", err)
		}
	}
	lag()
	t.Run("lagging", func(t *testing.T) { connect(t, http.StatusOK) })
	lag()
	for _, entry := range []domain.Presence{
		{ClientID: "public-session", User: f.data.Viewer, LastSeenAt: time.Now()},
		{ClientID: "hidden-session", User: f.data.Viewer, IssueID: "nonexistent-issue", LastSeenAt: time.Now()},
	} {
		if _, err := coordinator.UpdatePresence(t.Context(), ws, entry.ClientID, entry, presenceTTL); err != nil {
			t.Fatal(err)
		}
	}
	roster = true
	t.Run("lagging-roster", func(t *testing.T) { connect(t, http.StatusOK) })
	t.Run("paged-browser", func(t *testing.T) {
		holdRouteRefresh(t, peer, ws)
		defer func() { browserQuery, browserDone = "", nil }()
		browserQuery = "?workspace=" + ws + "&issues=paged"
		connect(t, http.StatusOK)
		browserQuery += "&workspaceId=other"
		if body := connect(t, http.StatusNotFound); !strings.Contains(body, "workspace not found") {
			t.Fatal("unexpected workspace mismatch response")
		}
		browserQuery += "&since=7"
		connect(t, http.StatusNotFound)
		id := f.data.Workspace.ID
		confirmed := "?workspace=" + ws + "&issues=paged&workspaceId=" + id
		browserQuery = confirmed
		connect(t, http.StatusOK)

		d := &scaleDatabase{config: config, workspaceID: id}
		db := replayLimitDB(t, d)
		defer db.Close()
		number := func(seq int64) string { return strconv.FormatInt(seq, 10) }
		appendBatch := func() domain.RealtimeEvent {
			seq := seedReplayRows(t, d, 1, false) + 1
			event := domain.RealtimeEvent{ID: id + "-" + number(seq), Seq: seq, Type: "notifications.batch_updated", ActorID: user.ID, Payload: []byte("{}"), CreatedAt: time.Now().UTC()}
			if _, err := db.Exec("UPDATE domain_events SET event_type=?,actor_id=? WHERE workspace_id=? AND seq=?", event.Type, user.ID, id, seq); err != nil {
				t.Fatal(err)
			}
			return event
		}
		replayOnly, last := appendBatch(), appendBatch()
		browserQuery = confirmed + "&since=" + number(replayOnly.Seq-1)
		var next domain.RealtimeEvent
		browserDone = func(rec *httptest.ResponseRecorder) bool {
			if next.ID == "" {
				// The subscriber buffers a live copy of the replay tail and the next commit.
				next = appendBatch()
				peer.realtime.publish(ws, last)
				peer.realtime.publish(ws, next)
			}
			return strings.Contains(rec.Body.String(), next.ID)
		}
		body := connect(t, http.StatusOK)
		if !strings.Contains(body, `"cursor":`+number(last.Seq)) || strings.Contains(body, "resync_required") {
			t.Fatal("expected replay through the registered head")
		}
		previous := -1
		for _, event := range []domain.RealtimeEvent{replayOnly, last, next} {
			frame := `"id":"` + event.ID + `"`
			if strings.Count(body, frame) != 1 || strings.Index(body, frame) <= previous {
				t.Fatalf("expected batch %d exactly once in order", event.Seq)
			}
			previous = strings.Index(body, frame)
		}
		browserDone = nil
		browserQuery = confirmed + "&since=" + number(next.Seq)
		connect(t, http.StatusOK)

		if _, err := db.Exec("UPDATE workspace_event_seq SET pruned=? WHERE workspace_id=?", last.Seq, id); err != nil {
			t.Fatal(err)
		}
		browserQuery = confirmed + "&since=" + number(last.Seq-1)
		browserDone = func(rec *httptest.ResponseRecorder) bool {
			if !strings.Contains(rec.Body.String(), "workspace.resync_required") {
				return false
			}
			checkReplayReset(t, rec, next.Seq, 0)
			return true
		}
		if body := connect(t, http.StatusOK); strings.Count(body, "workspace.resync_required") != 1 || strings.Contains(body, "notifications.batch_updated") {
			t.Fatal("expected only a reset after the greeting for a pruned cursor")
		}
	})
	lag()
	t.Run("single-viewer-project", func(t *testing.T) {
		live = &domain.RealtimeEvent{ID: "session-live-project", Type: "project.updated", AggregateID: "scope-allowed-project", Payload: []byte("{}"), CreatedAt: time.Now().UTC()}
		defer func() { live = nil }()
		connect(t, http.StatusOK)
	})
	// Both users can see scope-issue, but only the administrator owns
	// scope-notification. The signal's recipient and entity can be stale.
	t.Run("lagging-foreign-notification-before-project", func(t *testing.T) {
		notification := func(id, recipient string) domain.RealtimeEvent {
			return domain.RealtimeEvent{
				ID: id, Type: "notification.created", AggregateID: "scope-notification", CreatedAt: time.Now().UTC(),
				Payload: mustJSON(t, map[string]string{"id": "scope-notification", "recipientId": recipient}),
			}
		}
		live = &domain.RealtimeEvent{ID: "project-after-notification", Type: "project.updated", AggregateID: "scope-allowed-project", Payload: []byte("{}"), CreatedAt: time.Now().UTC()}
		defer func() { live = nil }()
		body := connect(t, http.StatusOK, notification("foreign-signal", f.data.Viewer.ID), notification("misdirected-signal", user.ID))
		if strings.Contains(body, "notification.created") || strings.Contains(body, "scope-notification") || strings.Contains(body, "retry:") ||
			strings.Count(body, `"id":"project-after-notification"`) != 1 {
			t.Fatal("foreign notification leaked or interrupted the following project update")
		}
	})
	lag()
	t.Run("lagging-inbox-updates", func(t *testing.T) {
		defer func() { live = nil }()
		live = &domain.RealtimeEvent{ID: "own-batch", Type: "notifications.batch_updated", ActorID: user.ID, Payload: []byte("{}"), CreatedAt: time.Now().UTC()}
		var preceding []domain.RealtimeEvent
		for _, kind := range []string{"notification.updated", "notification.desktop_acknowledged", "notification.delivery_retried", live.Type,
			"favorite.added", "favorite_folder.created", "subscription.added", "draft.updated", "drafts.deleted", "ai.conversation_updated", "document.draft_updated"} {
			preceding = append(preceding, domain.RealtimeEvent{ID: "foreign-" + kind, Type: kind, AggregateID: "scope-notification", ActorID: f.data.Viewer.ID, Payload: []byte("{}"), CreatedAt: time.Now().UTC()})
		}
		body := connect(t, http.StatusOK, preceding...)
		if strings.Contains(body, "foreign-") || strings.Contains(body, "scope-notification") || strings.Contains(body, "retry:") ||
			strings.Count(body, `"id":"own-batch"`) != 1 {
			t.Fatal("expected only the reader's batch on the open stream")
		}
	})
	lag()
	t.Run("lagging-own-notification", func(t *testing.T) {
		original := member
		member = f.admin
		defer func() { member, live = original, nil }()
		live = &domain.RealtimeEvent{
			ID: "owner-signal", Type: "notification.created", AggregateID: "scope-notification", CreatedAt: time.Now().UTC(),
			Payload: mustJSON(t, map[string]any{"id": "stale-id", "recipientId": user.ID, "entity": map[string]string{"issueId": "stale-issue"}}),
		}
		body := connect(t, http.StatusOK)
		if strings.Contains(body, "retry:") || strings.Count(body, `"type":"notification.created"`) != 1 {
			t.Fatal("expected one notification without a retry")
		}
		for line := range strings.SplitSeq(body, "\n") {
			raw, ok := strings.CutPrefix(line, "data: ")
			if !ok {
				continue
			}
			var frame domain.RealtimeEvent
			if err := json.Unmarshal([]byte(raw), &frame); err != nil {
				t.Fatal(err)
			}
			if frame.ID != live.ID {
				continue
			}
			var payload struct {
				ID          string              `json:"id"`
				RecipientID string              `json:"recipientId"`
				Entity      domain.Notification `json:"entity"`
			}
			if err := json.Unmarshal(frame.Payload, &payload); err != nil {
				t.Fatal(err)
			}
			if frame.Type != live.Type || frame.AggregateID != live.AggregateID || payload.ID != live.AggregateID || payload.RecipientID != f.data.Viewer.ID ||
				payload.Entity.ID != live.AggregateID || payload.Entity.RecipientID != f.data.Viewer.ID || payload.Entity.IssueID != "scope-issue" {
				t.Fatal("notification did not reflect the stored record")
			}
			return
		}
		t.Fatal("missing notification frame")
	})
	lag()
	t.Run("lagging-presence-update", func(t *testing.T) {
		live = &domain.RealtimeEvent{ID: "session-live-presence", Type: "presence.updated", Payload: []byte(`{"presence":[{"clientId":"visible-update"},{"clientId":"hidden-update","issueId":"missing"}]}`), CreatedAt: time.Now().UTC()}
		defer func() { live = nil }()
		connect(t, http.StatusOK)
	})
	lag()
	t.Run("epoch-changes-twice", func(t *testing.T) {
		atValidation = func(n int32) {
			role := "admin"
			if n == 2 {
				role = "member"
			}
			if err := writer.UpdateMemberRole(t.Context(), f.data.Workspace.ID, bystander.ID, role); err != nil {
				t.Fatal(err)
			}
		}
		defer func() { atValidation = nil }()
		connect(t, http.StatusServiceUnavailable)
	})
	t.Run("epoch-retry-keeps-events-and-refilters-roster", func(t *testing.T) {
		private := func(join bool) {
			if err := writer.SetTeamMembership(t.Context(), f.data.Workspace.ID, "scope-private", user.ID, "member", join); err != nil {
				t.Fatal(err)
			}
		}
		private(true)
		item := domain.Presence{ClientID: "private-session", User: f.data.Viewer, IssueID: "scope-hidden-issue", LastSeenAt: time.Now()}
		if _, err := coordinator.UpdatePresence(t.Context(), ws, item.ClientID, item, presenceTTL); err != nil {
			t.Fatal(err)
		}
		showPrivate = true
		defer func() { showPrivate, queued, atValidation = false, "", nil }()
		connect(t, http.StatusOK)
		showPrivate = false
		queued = "queued-during-validation"
		atValidation = func(n int32) {
			if n == 1 {
				private(false)
				peer.realtime.publish(ws, domain.RealtimeEvent{ID: queued, Type: "project.updated", AggregateID: "scope-allowed-project", Payload: []byte("{}"), CreatedAt: time.Now().UTC()})
			}
		}
		connect(t, http.StatusOK)
	})
	t.Run("logout-during-registration", func(t *testing.T) {
		original := member
		member = other
		defer func() { member = original }()
		for _, cookie := range other.Jar.Cookies(httptest.NewRequest(http.MethodGet, f.host.URL, nil).URL) {
			if cookie.Name == sessionCookieName {
				var logoutErr error
				whenHead = func() { logoutErr = writer.Logout(t.Context(), cookie.Value) }
				connect(t, http.StatusUnauthorized)
				if whenHead != nil || logoutErr != nil {
					t.Fatalf("logout at head: %v", logoutErr)
				}
				// An already ended session must be refused even with no room to open.
				budget := peer.realtime.budget
				held := budget.limit - budget.used.Load()
				if !budget.acquire(held) {
					t.Fatal("could not hold the remaining stream budget")
				}
				defer budget.release(held)
				connect(t, http.StatusUnauthorized)
				return
			}
		}
		t.Fatal("missing session")
	})
	for _, entry := range []domain.Presence{
		{ClientID: "visible-doc-session", User: f.data.Viewer, DocumentID: "scope-document", LastSeenAt: time.Now()},
		{ClientID: "missing-doc-session", User: f.data.Viewer, DocumentID: "missing-doc", LastSeenAt: time.Now()},
	} {
		if _, err := coordinator.UpdatePresence(t.Context(), ws, entry.ClientID, entry, presenceTTL); err != nil {
			t.Fatal(err)
		}
	}
	documents = true
	t.Run("lagging-documents", func(t *testing.T) { connect(t, http.StatusOK) })
	lag()
	t.Run("revoked-between-registration-and-response", func(t *testing.T) {
		var removeErr error
		whenHead = func() { removeErr = writer.RemoveMember(t.Context(), f.data.Workspace.ID, user.ID) }
		connect(t, http.StatusForbidden)
		if whenHead != nil || removeErr != nil {
			t.Fatalf("membership change during head read: %v", removeErr)
		}
	})
	t.Run("removed", func(t *testing.T) { connect(t, http.StatusForbidden) })
	t.Run("shutdown-during-session-check", func(t *testing.T) {
		member = f.admin
		stopAtValidation = true
		connect(t, http.StatusServiceUnavailable)
	})
}

func TestRealtimeSessionSignInResponse(t *testing.T) {
	p := newSyncChangesPair(t)
	key := p.data.Workspace.URLKey
	token := sessionTokenOf(t, p.admin, p.host.URL)
	if err := p.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), key, "workspace_preferences.updated", "workspace", nil, func(data *domain.Bootstrap) error {
		data.WorkspaceSettings.DisableAdminBypass = true
		data.WorkspaceSettings.RequireTwoFactor = true
		data.IdentityProviders = []domain.IdentityProvider{{ID: "idp", Issuer: "https://sso.example.test", Enabled: true, Enforced: true}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	handler := newHandler(p.peer)
	for _, test := range []struct {
		name, provider, code string
		status               int
	}{
		{"method", "password", "authentication_method_required", http.StatusForbidden},
		{"second factor", "enterprise:idp", "mfa_required", http.StatusForbidden},
		{"logout", "", "AUTHENTICATION_ERROR", http.StatusUnauthorized},
	} {
		t.Run(test.name, func(t *testing.T) {
			if err := p.repository.SetSessionAuthentication(t.Context(), token, "enterprise:idp", "", true); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			changed := false
			ctx = store.WithSQLStatementObserver(ctx, func(q string) {
				if changed || !strings.Contains(q, "SELECT head FROM workspace_event_seq WHERE workspace_id") {
					return
				}
				changed = true
				var err error
				if test.provider == "" {
					err = p.repository.Logout(t.Context(), token)
				} else {
					err = p.repository.SetSessionAuthentication(t.Context(), token, test.provider, "", false)
				}
				if err != nil {
					t.Fatal(err)
				}
			})
			req := httptest.NewRequestWithContext(ctx, http.MethodGet, p.host.URL+"/api/realtime/events", nil)
			req.Header.Set("X-Workspace-Key", key)
			req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: token})
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			var body map[string]string
			if !changed || rec.Code != test.status || json.Unmarshal(rec.Body.Bytes(), &body) != nil || body["code"] != test.code ||
				test.name == "logout" && body["error"] != "Your session has expired" {
				t.Fatalf("session changed=%t, status=%d, code=%q, error=%q, want %d %q", changed, rec.Code, body["code"], body["error"], test.status, test.code)
			}
		})
	}
}

func TestRealtimeSessionRosterRetry(t *testing.T) {
	p := newSyncChangesPair(t)
	ws, team := p.data.Workspace, p.data.Teams[0].ID
	document := func(team string) string {
		return authRequest[domain.Document](t, p.admin, http.MethodPost, p.host.URL+"/api/documents", map[string]any{"title": "Notes", "teamIds": []string{team}}, ws.URLKey, http.StatusCreated).ID
	}
	open, restricted := document(team), document(p.private)
	issue := authRequest[domain.Issue](t, p.admin, http.MethodPost, p.host.URL+"/api/issues", map[string]any{"title": "Before", "teamId": team}, ws.URLKey, http.StatusCreated)
	_, other := resourceAccessScaleJoin(t, p.scalePlatformFixture, "Other member", idgen.New("other-")+"@example.test", "member", team)
	handler := newHandler(p.peer)
	if err := p.peer.stopDeliveryScheduler(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		change                   string
		delivered, hidden, retry bool
	}{
		// An unrelated edit moves the revision, not what the viewer may see.
		{change: "issue-title", delivered: true},
		{change: "other-role", delivered: true},
		{change: "left-team", delivered: true, hidden: true},
		{change: "issue-title-each-time", retry: true},
		{change: "logout"},
		{change: "removed"},
	} {
		t.Run(test.change, func(t *testing.T) {
			member, user := resourceAccessScaleJoin(t, p.scalePlatformFixture, "Reader", idgen.New("reader-")+"@example.test", "member", team)
			if err := p.repository.SetTeamMembership(t.Context(), ws.ID, p.private, user.ID, "member", true); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			var sent atomic.Bool
			var changes atomic.Int32
			ctx = store.WithSQLStatementObserver(ctx, func(string) {
				if !sent.Load() || !calledFrom("validatePointRead") {
					return
				}
				if n := changes.Add(1); n > 1 && test.change != "issue-title-each-time" {
					return
				}
				// Commit on the writer just before the live roster checks its epoch.
				var err error
				switch test.change {
				case "issue-title", "issue-title-each-time":
					authRequest[domain.Issue](t, p.admin, http.MethodPatch, p.host.URL+"/api/issues/"+issue.ID, map[string]any{"title": idgen.New("After ")}, ws.URLKey, http.StatusOK)
				case "other-role":
					err = p.repository.UpdateMemberRole(t.Context(), ws.ID, other.ID, "admin")
				case "left-team":
					err = p.repository.SetTeamMembership(t.Context(), ws.ID, p.private, user.ID, "", false)
				case "logout":
					authRequest[any](t, member, http.MethodPost, p.host.URL+"/api/auth/logout", nil, "", http.StatusNoContent)
				case "removed":
					err = p.repository.RemoveMember(t.Context(), ws.ID, user.ID)
				}
				if err != nil {
					t.Fatal(err)
				}
			})
			req := httptest.NewRequestWithContext(ctx, http.MethodGet, p.host.URL+"/api/realtime/events", nil)
			req.Header.Set("X-Workspace-Key", ws.URLKey)
			for _, cookie := range member.Jar.Cookies(req.URL) {
				req.AddCookie(cookie)
			}
			rec := httptest.NewRecorder()
			var received atomic.Bool
			w := encodingFlushRecorder{ResponseRecorder: rec, onFlush: func() {
				if sent.CompareAndSwap(false, true) {
					payload := mustJSON(t, map[string]any{"presence": []domain.Presence{{ClientID: "in-open", DocumentID: open}, {ClientID: "in-restricted", DocumentID: restricted}}})
					p.peer.realtime.publish(ws.URLKey, domain.RealtimeEvent{ID: "roster-" + test.change, Type: "presence.updated", Payload: payload, CreatedAt: time.Now().UTC()})
				} else if strings.Contains(rec.Body.String(), "presence.updated") {
					received.Store(true)
					cancel()
				}
			}}
			handler.ServeHTTP(w, req)
			body := rec.Body.String()
			if changes.Load() == 0 || ctx.Err() == context.DeadlineExceeded || !strings.Contains(body, `"type":"connected"`) {
				t.Fatalf("roster was not checked: changes=%d error=%v", changes.Load(), ctx.Err())
			}
			if received.Load() != test.delivered || strings.Contains(body, "presence.updated") != test.delivered {
				t.Fatalf("roster delivered=%v, want %v", received.Load(), test.delivered)
			}
			if test.delivered && (!strings.Contains(body, "in-open") || strings.Contains(body, "in-restricted") == test.hidden) {
				t.Fatal("roster does not match the viewer's current access")
			}
			if strings.Contains(body, "retry:") != test.retry {
				t.Fatalf("unexpected retry decision after %s", test.change)
			}
		})
	}
}

func TestRealtimeSessionNotificationRace(t *testing.T) {
	p := newNoticePeers(t)
	client, user := resourceAccessScaleJoin(t, p.scalePlatformFixture, "Inbox reader", idgen.New("reader-")+"@example.test", "member")
	team, sources, visible := p.inboxNotices(t, user)
	var hidden, unrelated string
	for id, name := range sources {
		switch name {
		case "issue":
			hidden = id
		case "document mention":
			unrelated = id
		}
	}
	if hidden == "" || unrelated == "" {
		t.Fatal("missing private notifications")
	}
	writer := p.peers.stores[0]
	const writes = 20
	for _, race := range []string{"hidden", "visible", "continuous", "source-closed", "removed"} {
		t.Run(race, func(t *testing.T) {
			if race == "source-closed" {
				if err := writer.SetTeamMembership(t.Context(), p.data.Workspace.ID, team, user.ID, "member", true); err != nil {
					t.Fatal(err)
				}
				if readable, err := p.peers.servers[0].notificationReadable(t.Context(), p.workspace, user.ID, hidden); err != nil || !readable {
					t.Fatalf("expected access before the change: %v", err)
				}
			}
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			// Change access or another row just before the closing check.
			at := 2
			if race == "visible" || race == "removed" {
				at = 4
			}
			var checks atomic.Int32
			ctx = store.WithSQLStatementObserver(ctx, func(string) {
				if race == "continuous" {
					if !calledFrom("validatePointRead") || checks.Add(1) > writes {
						return
					}
				} else if !calledFrom("ReadMemberJournalStamp") || int(checks.Add(1)) != at {
					return
				}
				var err error
				switch race {
				case "source-closed":
					err = writer.SetTeamMembership(t.Context(), p.data.Workspace.ID, team, user.ID, "member", false)
				case "removed":
					err = writer.RemoveMember(t.Context(), p.data.Workspace.ID, user.ID)
				default:
					_, err = writer.UpdateNotificationRecord(t.Context(), p.workspace, user.ID, unrelated, "notification.updated", nil, func(n *domain.Notification) { n.OccurrenceCount++ })
				}
				if err != nil {
					t.Fatal(err)
				}
			})
			host := p.peers.first
			req := httptest.NewRequestWithContext(ctx, http.MethodGet, host.URL+"/api/realtime/events", nil)
			req.Header.Set("X-Workspace-Key", p.workspace)
			for _, cookie := range client.Jar.Cookies(req.URL) {
				req.AddCookie(cookie)
			}
			send := func(id, row string) {
				p.peers.servers[0].realtime.publish(p.workspace, domain.RealtimeEvent{ID: id, Type: "notification.updated", AggregateID: row, CreatedAt: time.Now().UTC()})
			}
			rec := httptest.NewRecorder()
			started, followed := false, false
			w := encodingFlushRecorder{ResponseRecorder: rec, onFlush: func() {
				switch {
				case !started:
					started = true
					if race == "continuous" {
						// Include the hidden and visible updates below in the 20.
						for range writes - 2 {
							send(idgen.New("private-update-"), hidden)
						}
					}
					send("private-update", hidden)
					send("open-update", visible)
				case strings.Contains(rec.Body.String(), "next-update"):
					cancel()
				case !followed && strings.Contains(rec.Body.String(), "open-update"):
					if race == "continuous" && checks.Load() != writes {
						t.Fatalf("visible update after %d projections, want %d", checks.Load(), writes)
					}
					followed = true
					send("next-update", visible)
				}
			}}
			host.Config.Handler.ServeHTTP(w, req)
			body := rec.Body.String()
			if int(checks.Load()) < at || strings.Contains(body, hidden) || strings.Contains(body, unrelated) || strings.Contains(body, "private-update") {
				t.Fatalf("expected a concurrent write and only readable rows, version checks=%d", checks.Load())
			}
			if race == "removed" {
				if ctx.Err() == context.DeadlineExceeded || !strings.Contains(body, `"type":"connected"`) || strings.Contains(body, visible) || strings.Contains(body, "open-update") || strings.Contains(body, "retry:") {
					t.Fatal("expected the stream to end without an update after removal")
				}
				return
			}
			if strings.Count(body, `"id":"open-update"`) != 1 || !strings.Contains(body, visible) || !strings.Contains(body, "next-update") || strings.Contains(body, "retry:") || strings.Contains(body, "workspace.resync_required") {
				t.Fatalf("expected both visible updates on one stream, version checks=%d retry=%t", checks.Load(), strings.Contains(body, "retry:"))
			}
		})
	}
}

func TestRealtimeSessionMembershipResponse(t *testing.T) {
	p := newSyncChangesPair(t)
	client, user := resourceAccessScaleJoin(t, p.scalePlatformFixture, "Stream reader", idgen.New("reader-")+"@example.test", "member")
	ws := p.data.Workspace
	token := sessionTokenOf(t, client, p.host.URL)
	if err := p.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), ws.URLKey, "workspace_preferences.updated", "workspace", nil, func(data *domain.Bootstrap) error {
		data.IdentityProviders = []domain.IdentityProvider{{ID: "idp", Issuer: "https://sso.example.test", Enabled: true, Enforced: true}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := p.repository.SetSessionAuthentication(t.Context(), token, "enterprise:idp", "", true); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	changed := false
	ctx = store.WithSQLStatementObserver(ctx, func(q string) {
		if changed || !strings.Contains(q, "SELECT head FROM workspace_event_seq WHERE workspace_id") {
			return
		}
		changed = true
		if err := p.repository.SetSessionAuthentication(t.Context(), token, "password", "", false); err != nil {
			t.Fatal(err)
		}
		if err := p.repository.SuspendMember(t.Context(), ws.ID, user.ID); err != nil {
			t.Fatal(err)
		}
	})
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, p.host.URL+"/api/realtime/events", nil)
	req.Header.Set("X-Workspace-Key", ws.URLKey)
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: token})
	rec := httptest.NewRecorder()
	newHandler(p.peer).ServeHTTP(rec, req)
	var body map[string]string
	if !changed || rec.Code != http.StatusForbidden || json.Unmarshal(rec.Body.Bytes(), &body) != nil || body["error"] != "You don't have access to this workspace" || body["code"] != "FORBIDDEN" {
		t.Fatalf("changed=%t status=%d code=%q error=%q", changed, rec.Code, body["code"], body["error"])
	}
}

func TestRealtimeSessionWaitReleasesPolicy(t *testing.T) {
	p := newSyncChangesPair(t)
	handler := newHandler(p.peer)
	if err := p.peer.stopDeliveryScheduler(t.Context()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, p.host.URL+"/api/realtime/events", nil)
	req.Header.Set("X-Workspace-Key", p.data.Workspace.URLKey)
	for _, cookie := range p.admin.Jar.Cookies(req.URL) {
		req.AddCookie(cookie)
	}
	budget := p.peer.realtime.budget
	held := budget.limit - budget.used.Load()
	if !budget.acquire(held) {
		t.Fatal("realtime budget already in use")
	}
	before := p.peer.store.MetadataWorkUsedForTesting()
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		handler.ServeHTTP(encodingFlushRecorder{ResponseRecorder: rec, onFlush: cancel}, req)
	}()
	streamWait(t, "session opening", func() bool { return budget.waiters.Load() > 0 })
	waiting := p.peer.store.MetadataWorkUsedForTesting()
	budget.release(held)
	<-done
	if waiting != before || rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"type":"connected"`) {
		t.Fatalf("metadata before=%d waiting=%d status=%d", before, waiting, rec.Code)
	}
}
