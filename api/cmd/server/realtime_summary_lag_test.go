package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func TestRealtimeSummaryDuringPeerLag(t *testing.T) {
	p := newSyncChangesPair(t)
	ws := p.data.Workspace
	member, user := resourceAccessScaleJoin(t, p.scalePlatformFixture, "Reader", idgen.New("reader-")+"@example.test", "member")
	second, viewer := resourceAccessScaleJoin(t, p.scalePlatformFixture, "Viewer", idgen.New("viewer-")+"@example.test", "member", p.data.Teams[0].ID)
	handler := holdBrowserPeer(t, p)
	addProject := func(name string) {
		t.Helper()
		if err := p.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), ws.URLKey, "test.sync_changes", "", nil, func(data *domain.Bootstrap) error {
			data.Projects = append(data.Projects, domain.Project{ID: idgen.New("project-"), Name: name, TeamIDs: []string{p.data.Teams[0].ID}})
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	start := p.head(t)
	addProject("Before registration")
	first := p.head(t)
	base := p.host.URL + "/api/realtime/events?workspace=" + ws.URLKey + "&issues=paged&sync=2&workspaceId=" + ws.ID
	connect := func(client *http.Client, query string, atHead func(), done func(string) bool, status int) string {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
		defer cancel()
		ctx = store.WithSQLStatementObserver(ctx, func(q string) {
			if atHead != nil && strings.Contains(q, "SELECT head FROM workspace_record_journal_heads WHERE workspace_id") {
				change := atHead
				atHead = nil
				change()
			}
		})
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, base+query, nil)
		req.Header.Set("Accept", "text/event-stream")
		for _, cookie := range client.Jar.Cookies(req.URL) {
			req.AddCookie(cookie)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(encodingFlushRecorder{ResponseRecorder: rec, onFlush: func() {
			if done == nil || done(rec.Body.String()) {
				cancel()
			}
		}}, req)
		body := rec.Body.String()
		if rec.Code != status || ctx.Err() == context.DeadlineExceeded || atHead != nil {
			t.Fatalf("summary opening status=%d want=%d err=%v missed head=%t", rec.Code, status, ctx.Err(), atHead != nil)
		}
		if status == http.StatusOK {
			if rec.Header().Get("X-Flow-Sync") != "summary" || strings.Count(body, `"type":"connected"`) != 1 || strings.Contains(body, "retry:") {
				t.Fatal("expected a single summary greeting without a retry")
			}
		} else if strings.Contains(body, "connected") || strings.Contains(body, "sync.delta") {
			t.Fatal("unexpected stream on refusal")
		}
		return body
	}
	epoch, err := p.repository.AuthzEpoch(t.Context(), ws.ID)
	if err != nil {
		t.Fatal(err)
	}
	window := "&surface=projects-page&authzEpoch=" + url.QueryEscape(epoch) + "&since=" + start
	body := connect(p.admin, window, nil, func(body string) bool { return strings.Contains(body, "sync.delta") }, http.StatusOK)
	if !strings.Contains(body, "Before registration") || !strings.Contains(body, `"cursor":"`+first+`"`) {
		t.Fatal("expected the current project summary and journal head")
	}

	// Queue the next wake while the replay tail is being flushed.
	var next string
	body = connect(p.admin, "&since="+start, nil, func(body string) bool {
		if next == "" && strings.Contains(body, "Before registration") {
			addProject("During replay")
			next = p.head(t)
			p.peer.realtime.publish(ws.URLKey, domain.RealtimeEvent{ID: "wake", Type: "project.updated", Seq: 1})
			p.peer.realtime.publish(ws.URLKey, domain.RealtimeEvent{ID: "personal", Type: "notifications.batch_updated", ActorID: p.data.Viewer.ID, Payload: []byte("{}")})
		}
		return strings.Contains(body, `"txId":"personal"`)
	}, http.StatusOK)
	if next == "" || next == first || strings.Count(body, "id: "+first+"\n") != 1 || strings.Count(body, "id: "+next+"\n") != 1 ||
		strings.Count(body, "During replay") != 1 || strings.Count(body, "sync.delta") != 3 || strings.Contains(body, "resync_required") {
		t.Fatal("expected replay and live summaries in order with one cursor per journal transaction")
	}
	body = connect(p.admin, "&surface=initiatives-page&authzEpoch=old%3A1&since="+start, nil, func(body string) bool {
		return strings.Contains(body, "workspace.resync_required")
	}, http.StatusOK)
	if strings.Contains(body, "sync.delta") || strings.Count(body, `"cursor":"`+next+`"`) != 2 {
		t.Fatal("expected a reset at the current journal head")
	}
	connect(p.admin, "-other&since="+start, nil, nil, http.StatusNotFound)
	body = connect(second, "&since="+start, nil, func(body string) bool {
		if strings.Contains(body, "sync.delta") {
			return true
		}
		if err := p.repository.RemoveMember(t.Context(), ws.ID, viewer.ID); err != nil {
			t.Fatal(err)
		}
		return false
	}, http.StatusOK)
	if strings.Contains(body, "sync.delta") || strings.Contains(body, "resync_required") {
		t.Fatal("unexpected replay after membership ended at the greeting")
	}
	connect(member, window, func() {
		if err := p.repository.RemoveMember(t.Context(), ws.ID, user.ID); err != nil {
			t.Fatal(err)
		}
	}, nil, http.StatusForbidden)
	p.assertBehind(t)
}

func TestRealtimeSummaryProjectSessionVisibility(t *testing.T) {
	p := newSyncChangesPair(t)
	ws, team := p.data.Workspace, p.data.Teams[0].ID
	_, reader := resourceAccessScaleJoin(t, p.scalePlatformFixture, "Reader", idgen.New("reader-")+"@example.test", "member", team)
	public := peerTaskSession(t, p.repository, peerProjectTask(t, p, team, reader.ID))
	private := peerTaskSession(t, p.repository, peerProjectTask(t, p, p.private, reader.ID))
	if err := p.peer.store.ReloadPeerWorkspace(t.Context(), ws.URLKey); err != nil {
		t.Fatal(err)
	}
	// Project the entire batch synchronously after installation. A filtered
	// signal is a successful batch write, so also check the delivered IDs.
	r := scaleRequest(ws.URLKey, reader)
	r.URL.RawQuery += "&issues=paged&sync=2&workspaceId=" + ws.ID
	ctx := store.WithStreamWorkspace(r.Context(), ws.URLKey, ws.ID)
	r = r.WithContext(context.WithValue(ctx, realtimeSessionKey{}, &realtimeSession{workspaceID: ws.ID}))
	r = p.peer.attachSyncStream(r, ws.ID, 0)
	state := r.Context().Value(syncV2StreamKey{}).(*syncV2Stream)
	w := httptest.NewRecorder()
	batch := []domain.RealtimeEvent{
		{ID: "public-session", Type: "coding_session.updated", AggregateID: public.ID, Payload: []byte("{}")},
		{ID: "private-session", Type: "coding_session.updated", AggregateID: private.ID, Payload: []byte("{}")},
	}
	if !p.peer.writeSyncV2Batch(w, r, state, batch) || strings.Count(w.Body.String(), "public-session") != 1 ||
		strings.Contains(w.Body.String(), "private-session") || strings.Contains(w.Body.String(), "resync_required") {
		t.Fatal("expected only the session on the visible project")
	}
}

func TestRealtimeSummaryActivityDuringPeerLag(t *testing.T) {
	for _, install := range []bool{false, true} {
		p := newSyncChangesPair(t)
		ws := p.data.Workspace
		task := peerProjectTask(t, p, p.data.Teams[0].ID, p.data.Viewer.ID)
		session := peerTaskSession(t, p.repository, task)
		handler := newHandler(p.peer)
		if err := p.peer.stopDeliveryScheduler(t.Context()); err != nil {
			t.Fatal(err)
		}
		p.assertBehind(t)
		ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
		defer cancel()
		joined := make(chan struct{})
		if install {
			release := holdRouteRefresh(t, p.peer, ws.URLKey)
			done := make(chan error, 1)
			go func() {
				select {
				case <-joined:
					if v := p.peer.realtime.eventDeliveryViewers(ws.URLKey, "during-install", false); v.total != 1 || v.ready != 0 {
						t.Errorf("installing stream: total=%d ready=%d", v.total, v.ready)
					}
					done <- p.peer.store.ReloadPeerWorkspace(ctx, ws.URLKey)
				case <-ctx.Done():
					done <- ctx.Err()
				}
				release()
			}()
			defer func() {
				cancel()
				if err := <-done; err != nil {
					t.Error(err)
				}
			}()
		} else {
			p.refuseRefresh(t)
		}
		head := p.head(t)
		path := "/api/realtime/events?workspace=" + ws.URLKey + "&issues=paged&sync=2&workspaceId=" + ws.ID + "&since=" + head
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, p.host.URL+path, nil)
		req.Header.Set("Accept", "text/event-stream")
		for _, cookie := range p.admin.Jar.Cookies(req.URL) {
			req.AddCookie(cookie)
		}
		rec := httptest.NewRecorder()
		sent := false
		handler.ServeHTTP(encodingFlushRecorder{ResponseRecorder: rec, onFlush: func() {
			if !sent {
				sent = true
				if install {
					v := &p.peer.workspaceVersions
					v.mu.Lock()
					v.loading[ws.URLKey].reader = joined
					v.mu.Unlock()
				}
				p.peer.realtime.publish(ws.URLKey, domain.RealtimeEvent{ID: "first-task", Type: "agent_task.updated", AggregateID: task.ID, Payload: []byte(`{"taskId":"` + task.ID + `"}`)})
				p.peer.realtime.publish(ws.URLKey, domain.RealtimeEvent{ID: "second-session", Type: "coding_session.updated", AggregateID: session.ID, Payload: []byte("{}")})
			} else if strings.Contains(rec.Body.String(), "second-session") {
				if v := p.peer.realtime.eventDeliveryViewers(ws.URLKey, "after-install", false); v.total != 1 || v.ready != 1 {
					t.Errorf("resumed stream: total=%d ready=%d", v.total, v.ready)
				}
				cancel()
			}
		}}, req)
		body := rec.Body.String()
		if rec.Code != http.StatusOK || !strings.Contains(body, `"type":"connected"`) || ctx.Err() == context.DeadlineExceeded {
			t.Fatalf("summary status=%d err=%v", rec.Code, ctx.Err())
		}
		if install {
			if strings.Count(body, "first-task") != 1 || strings.Count(body, "second-session") != 1 || strings.Index(body, "first-task") > strings.Index(body, "second-session") || strings.Contains(body, "resync_required") {
				t.Fatal("expected both activity signals once, in order")
			}
		} else if strings.Count(body, "workspace.resync_required") != 1 || strings.Count(body, `"cursor":"`+head+`"`) != 2 || strings.Contains(body, "first-task") || strings.Contains(body, "second-session") {
			t.Fatal("expected a reset at the previous cursor when installation failed")
		}
	}
}

func summaryResetStream(t *testing.T, p syncChangesPair, since string, onGreeting func()) string {
	t.Helper()
	handler := newHandler(p.peer)
	if err := p.peer.stopDeliveryScheduler(t.Context()); err != nil {
		t.Fatal(err)
	}
	p.refuseRefresh(t)
	ws := p.data.Workspace
	path := "/api/realtime/events?workspace=" + ws.URLKey + "&issues=paged&sync=2&workspaceId=" + ws.ID + "&surface=projects-page&authzEpoch=old%3A1" + since
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, p.host.URL+path, nil)
	req.Header.Set("Accept", "text/event-stream")
	for _, cookie := range p.admin.Jar.Cookies(req.URL) {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(encodingFlushRecorder{ResponseRecorder: rec, onFlush: func() {
		if onGreeting != nil && strings.Contains(rec.Body.String(), `"type":"connected"`) {
			onGreeting()
			onGreeting = nil
		} else if since != "" {
			cancel()
		}
	}}, req)
	if rec.Code != http.StatusOK || ctx.Err() == context.DeadlineExceeded || onGreeting != nil {
		t.Fatalf("summary status=%d err=%v missed greeting=%t", rec.Code, ctx.Err(), onGreeting != nil)
	}
	return rec.Body.String()
}

func TestRealtimeSummarySingleBatchReset(t *testing.T) {
	p := newSyncChangesPair(t)
	task := peerProjectTask(t, p, p.data.Teams[0].ID, p.data.Viewer.ID)
	head := p.head(t)
	body := summaryResetStream(t, p, "", func() {
		// Queue a journal wake and an activity signal before the live loop starts.
		p.peer.realtime.publish(p.data.Workspace.URLKey, domain.RealtimeEvent{ID: "wake", Type: "project.updated", Seq: 1})
		p.peer.realtime.publish(p.data.Workspace.URLKey, domain.RealtimeEvent{ID: "activity", Type: "agent_task.updated", AggregateID: task.ID, Payload: []byte(`{"taskId":"` + task.ID + `"}`)})
	})
	if strings.Count(body, "workspace.resync_required") != 1 || strings.Count(body, `"cursor":"`+head+`"`) != 2 || !strings.Contains(body, "retry:") || strings.Index(body, "retry:") < strings.Index(body, "workspace.resync_required") {
		t.Fatal("expected one journal reset before the activity retry")
	}
}

func TestRealtimeSummaryResetAfterLogout(t *testing.T) {
	p := newSyncChangesPair(t)
	peerProjectTask(t, p, p.data.Teams[0].ID, p.data.Viewer.ID)
	token := sessionTokenOf(t, p.admin, p.host.URL)
	body := summaryResetStream(t, p, "&since="+p.head(t), func() {
		if err := p.repository.Logout(t.Context(), token); err != nil {
			t.Fatal(err)
		}
	})
	if strings.Contains(body, "workspace.resync_required") || strings.Contains(body, "sync.delta") || strings.Contains(body, "retry:") {
		t.Fatal("expected the stream to stop after the greeting")
	}
}

func TestRealtimeSummaryResetAfterFrameRefusal(t *testing.T) {
	p := newSyncChangesPair(t)
	s, ws := p.peer, p.data.Workspace
	r := scaleRequest(ws.URLKey, p.data.Viewer)
	r.URL.RawQuery += "&sync=2&authzEpoch=old%3A1"
	r = r.WithContext(context.WithValue(r.Context(), realtimeSessionKey{}, &realtimeSession{workspaceID: ws.ID}))
	r = s.attachSyncStream(r, ws.ID, 0)
	state := r.Context().Value(syncV2StreamKey{}).(*syncV2Stream)
	// Replay owns the full allowance until it returns. Only the batch
	// fallback can reserve and flush a reset for the unsent activity.
	budget := &realtimeBudget{limit: 1 << 20}
	s.realtime.budget = budget
	rec := httptest.NewRecorder()
	flushes := 0
	w := &realtimeBudgetWriter{budget: budget, ResponseWriter: encodingFlushRecorder{rec, func() { flushes++ }}}
	defer w.releaseFrames()
	batch := []domain.RealtimeEvent{{Type: "project.updated", Seq: 1}, {Type: "agent_task.updated"}}
	if s.writeSyncV2Batch(w, r, state, batch) {
		t.Fatal("expected the stream to end on frame refusal")
	}
	if budget.peak.Load() != budget.limit || flushes != 1 || strings.Count(rec.Body.String(), "workspace.resync_required") != 1 || !strings.Contains(rec.Body.String(), `"cursor":"0"`) {
		t.Fatalf("expected one flushed reset at the original cursor, got %d flushes", flushes)
	}
}

func TestRealtimeProjectSessionReadFailure(t *testing.T) {
	p := newSyncChangesPair(t)
	ws := p.data.Workspace
	task := peerProjectTask(t, p, p.data.Teams[0].ID, p.data.Viewer.ID)
	session := peerTaskSession(t, p.repository, task)
	if err := p.peer.store.ReloadPeerWorkspace(t.Context(), ws.URLKey); err != nil {
		t.Fatal(err)
	}
	r := scaleRequest(ws.URLKey, p.data.Viewer)
	event := domain.RealtimeEvent{ID: "project-progress", Type: "coding_session.updated", AggregateID: session.ID, Payload: []byte("{}")}
	check := func(t *testing.T, r *http.Request, wantVisible bool, failed func(error) bool) {
		t.Helper()
		_, visible, err := p.peer.legacyPagedRealtimeEvent(r, event)
		if visible != wantVisible || errors.Is(err, store.ErrAuthForbidden) || (failed == nil && err != nil) || (failed != nil && !failed(err)) {
			t.Fatalf("session visibility = %v, read error = %v", visible, err)
		}
	}
	check(t, r, true, nil)
	t.Run("database", func(t *testing.T) {
		check(t, r.WithContext(interruptStoreLookup(t, r.Context(), "ReadAgentTaskResource")), false, databaseReadUnavailable)
	})

	t.Run("memory", func(t *testing.T) {
		repo := p.peer.store
		release, err := repo.HoldMetadataReadWorkForTesting(repo.MetadataWorkReadRoomForTesting())
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		check(t, r, false, func(err error) bool { return errors.Is(err, store.ErrMetadataWorkBudget) })

		stream := r.Clone(store.WithStreamWorkspace(r.Context(), ws.URLKey, ws.ID))
		stream.URL.RawQuery += "&issues=paged&sync=2&workspaceId=" + ws.ID
		stream = stream.WithContext(context.WithValue(stream.Context(), realtimeSessionKey{}, &realtimeSession{workspaceID: ws.ID}))
		stream = p.peer.attachSyncStream(stream, ws.ID, 0)
		state := stream.Context().Value(syncV2StreamKey{}).(*syncV2Stream)
		w := httptest.NewRecorder()
		if p.peer.writeSyncV2Batch(w, stream, state, []domain.RealtimeEvent{event}) ||
			!strings.Contains(w.Body.String(), "retry:") || strings.Count(w.Body.String(), "workspace.resync_required") != 1 ||
			strings.Contains(w.Body.String(), event.ID) || strings.Contains(w.Body.String(), session.ID) {
			t.Fatal("expected a retry and a reset without session data")
		}
	})
	check(t, r, true, nil)
	event.AggregateID = "missing"
	check(t, r, false, nil)
}
