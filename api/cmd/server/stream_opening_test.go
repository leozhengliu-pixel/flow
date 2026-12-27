package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"flow/api/internal/coordination"
	"flow/api/internal/domain"
	"flow/api/internal/store"

	"github.com/alicebob/miniredis/v2"
)

// fillRealtimeBudget leaves room for the share of one opening and no more.
func fillRealtimeBudget(t *testing.T, budget *realtimeBudget, left int64) {
	t.Helper()
	held := budget.limit - budget.used.Load() - left
	if !budget.acquire(held) {
		t.Fatal("the budget is in use")
	}
	t.Cleanup(func() { budget.release(held) })
}

func checkStreamOpeningRetry(t *testing.T, r *http.Request, handler http.HandlerFunc, message string) {
	t.Helper()
	w := httptest.NewRecorder()
	requestLog(nil, apiErrorEnvelope(handler)).ServeHTTP(w, r)
	assertRetryableOutage(t, w)
	body := decodeErrorBody(t, w)
	if !strings.HasPrefix(w.Header().Get("Content-Type"), "application/json") || body["error"] != message ||
		body["type"] != apiErrorUnavailable || body["code"] != apiErrorUnavailable ||
		body["requestId"] != w.Header().Get("X-Request-ID") || body["requestId"] == "" {
		t.Fatalf("unexpected opening error: %s", w.Body.String())
	}
}

func TestStreamOpeningRetryWhenBudgetIsFull(t *testing.T) {
	s := &server{realtime: newRealtimeHub()}
	cleanupTestServer(t, s)
	fillRealtimeBudget(t, s.realtime.budget, 0)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()
	r := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/realtime/events", nil)
	r.Header.Set("Last-Event-ID", "42")
	checkStreamOpeningRetry(t, r, s.realtimeEvents, "Realtime is temporarily unavailable")
}

func TestStreamOpeningRetryDuringAuthentication(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/api/realtime/events?sync=2", nil)
	checkStreamOpeningRetry(t, r, func(w http.ResponseWriter, r *http.Request) {
		failure := (&server{}).workspaceAuthenticationFailure(r.Context(), "", domain.Bootstrap{}, "", policyPrincipal{err: context.Canceled}, false)
		failure.write(w)
	}, "could not validate authentication policy")
	checkStreamOpeningRetry(t, r, func(w http.ResponseWriter, _ *http.Request) {
		writeAuthCheckFailure(w, context.DeadlineExceeded)
	}, databaseUnavailableMessage)

	w := httptest.NewRecorder()
	handler := apiErrorEnvelope(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeAuthCheckFailure(w, context.DeadlineExceeded)
	}))
	handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/realtime/presence", nil))
	assertDatabaseOutage(t, w)
	decodeErrorBody(t, w)
}

func TestStreamOpeningRetryHeaders(t *testing.T) {
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		for _, upgrade := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/upgrade=%t", method, upgrade), func(t *testing.T) {
				r := httptest.NewRequest(method, "/api/realtime/events?sync=2", nil)
				if upgrade {
					r.Header.Set("Upgrade", "other")
				}
				for _, delay := range []string{"", "7"} {
					w := httptest.NewRecorder()
					handler := apiErrorEnvelope(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						if delay != "" {
							w.Header().Set("Retry-After", delay)
							writeError(w, http.StatusServiceUnavailable, "Realtime is temporarily unavailable")
							return
						}
						failure := (&server{}).workspaceAuthenticationFailure(r.Context(), "", domain.Bootstrap{}, "", policyPrincipal{err: context.Canceled}, false)
						failure.write(w)
					}))
					handler.ServeHTTP(w, r)
					assertRetryableOutage(t, w)
					if got := w.Result().Header.Get("Retry-After"); got == "" || delay != "" && got != delay {
						t.Fatal("the opening lost its specific delay")
					}
					if method == http.MethodHead && w.Body.Len() != 0 {
						t.Fatal("HEAD included a response body")
					}
				}
			})
		}
	}
}

func TestStreamOpeningRetryDuringShutdown(t *testing.T) {
	d := newScaleDatabase(t)
	for _, stage := range []string{"metadata", "head", "presence", "summary", "summary-head"} {
		t.Run(stage, func(t *testing.T) {
			s := &server{store: d.repo, realtime: newTestRealtimeHub(t)}
			cleanupTestServer(t, s)
			r := scaleRequest(d.key, d.users[0])
			if strings.HasPrefix(stage, "summary") {
				r.URL.RawQuery += "&sync=2"
				r.Proto, r.ProtoMajor, r.ProtoMinor = "HTTP/2.0", 2, 0
			}
			if stage == "summary-head" {
				r.Method = http.MethodHead
				r.Header.Set("Upgrade", "other")
			}
			ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
			defer cancel()
			background := s.backgroundWork()
			reads := 0
			ctx = store.WithSQLStatementObserver(ctx, func(query string) {
				if strings.Contains(query, "SELECT role,status FROM workspace_memberships") {
					reads++
					if stage == "metadata" && reads == 1 || (stage == "presence" || strings.HasPrefix(stage, "summary")) && reads == 2 {
						background.stopServing()
					}
				}
				if stage == "head" && strings.Contains(query, "SELECT head FROM workspace_event_seq WHERE workspace_id") {
					background.stopServing()
				}
			})
			w := httptest.NewRecorder()
			apiErrorEnvelope(http.HandlerFunc(s.realtimeEvents)).ServeHTTP(w, r.WithContext(ctx))
			if background.serving.Err() == nil || ctx.Err() != nil {
				t.Fatalf("expected shutdown during %s with the request still active", stage)
			}
			assertRetryableOutage(t, w)
			for _, name := range []string{"Connection", "X-Flow-Sync", "X-Accel-Buffering", "Cache-Control"} {
				if value := w.Result().Header.Get(name); value != "" {
					t.Fatalf("unexpected %s on shutdown response: %s", name, value)
				}
			}
			if r.Method == http.MethodHead {
				if w.Body.Len() != 0 {
					t.Fatal("HEAD included a response body")
				}
				return
			}
			if body := decodeErrorBody(t, w); body["type"] != apiErrorUnavailable {
				t.Fatalf("expected a JSON unavailable response during %s", stage)
			}
		})
	}
}

func TestStreamOpeningRetryDuringReads(t *testing.T) {
	d := newScaleDatabase(t)
	s := &server{store: d.repo, realtime: newTestRealtimeHub(t)}
	cleanupTestServer(t, s)
	t.Run("workspace", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		r := scaleRequest(d.key, d.users[0]).WithContext(ctx)
		checkStreamOpeningRetry(t, r, func(w http.ResponseWriter, r *http.Request) {
			s.matchStreamWorkspace(w, r, d.key, d.workspaceID)
		}, "Workspace is temporarily unavailable")
	})
	t.Run("journal", func(t *testing.T) {
		r := scaleRequest(d.key, d.users[0])
		r.URL.RawQuery += "&sync=2"
		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		defer cancel()
		ctx = store.WithSQLStatementObserver(ctx, func(q string) {
			if strings.Contains(q, "SELECT head FROM workspace_record_journal_heads") {
				cancel()
			}
		})
		checkStreamOpeningRetry(t, r.WithContext(ctx), s.realtimeEvents, "Realtime is temporarily unavailable")
		if ctx.Err() != context.Canceled {
			t.Fatal("the journal head read was not reached")
		}
	})
	t.Run("presence", func(t *testing.T) {
		redis := miniredis.RunT(t)
		coordinator, err := coordination.Open(t.Context(), coordination.Config{Mode: "standalone", Addrs: []string{redis.Addr()}})
		if err != nil {
			t.Fatal(err)
		}
		if err := coordinator.Close(); err != nil {
			t.Fatal(err)
		}
		s.coordinator = coordinator
		r := scaleRequest(d.key, d.users[0])
		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		defer cancel()
		checkStreamOpeningRetry(t, r.WithContext(ctx), s.realtimeEvents, "Presence is temporarily unavailable")
	})
}

// A stream that is let in gets its first frame and stays open, even when the
// openings hold the whole budget between them.
func TestStreamOpensOnItsOwnShare(t *testing.T) {
	f := newStreamCredentialFixture(t)
	client := f.signIn(t, f.member(t))
	budget := f.peers.servers[0].realtime.budget
	fillRealtimeBudget(t, budget, 4<<20)
	for _, mode := range []string{"", "?sync=2"} {
		t.Run("mode"+mode, func(t *testing.T) {
			before := budget.used.Load()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			r, _ := http.NewRequestWithContext(ctx, http.MethodGet, f.peers.first.URL+"/api/realtime/events"+mode, nil)
			r.Header.Set("X-Workspace-Key", f.workspace)
			response, err := client.Do(r)
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			if response.StatusCode != http.StatusOK {
				t.Fatalf("answered %d", response.StatusCode)
			}
			ended := make(chan string, 1)
			first := make(chan struct{})
			go func() {
				received, seen := "", false
				lines := bufio.NewScanner(response.Body)
				lines.Buffer(make([]byte, 1<<20), 1<<22)
				for lines.Scan() {
					received += lines.Text() + "\n"
					if !seen && strings.Contains(lines.Text(), `"connected"`) {
						seen = true
						close(first)
					}
				}
				ended <- received
			}()
			select {
			case <-first:
			case received := <-ended:
				t.Fatalf("ended without a first frame, received %q", received)
			case <-time.After(10 * time.Second):
				t.Fatal("no first frame")
			}
			select {
			case received := <-ended:
				t.Fatalf("ended after the first frame, received %q", received)
			case <-time.After(200 * time.Millisecond):
			}
			// Only the queue of the open stream is still held.
			if held := budget.used.Load() - before; held <= 0 || held >= 4<<20 {
				t.Errorf("the open stream holds %d bytes", held)
			}
			cancel()
			streamWait(t, "the stream's bytes to come back", func() bool { return budget.used.Load() == before })
		})
	}
}

// A first frame larger than the share, with no room beside it, is refused
// before the answer starts. An empty stream would look like one that ended.
func TestStreamRefusesAFirstFrameWithoutRoom(t *testing.T) {
	f := newStreamCredentialFixture(t)
	service := f.peers.servers[0]
	client := f.signIn(t, f.member(t))
	if _, err := service.coordinator.UpdatePresence(t.Context(), f.workspace, "large", domain.Presence{ClientID: "large", User: f.data.Viewer, Route: strings.Repeat("r", 5<<20), LastSeenAt: time.Now().UTC()}, time.Minute); err != nil {
		t.Fatal(err)
	}
	fillRealtimeBudget(t, service.realtime.budget, 4<<20)
	r, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, f.peers.first.URL+"/api/realtime/events", nil)
	r.Header.Set("X-Workspace-Key", f.workspace)
	response, err := client.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusServiceUnavailable || response.Header.Get("Retry-After") == "" {
		body, _ := io.ReadAll(io.LimitReader(response.Body, 200))
		t.Fatalf("answered %d, Retry-After %q, %q", response.StatusCode, response.Header.Get("Retry-After"), body)
	}
	var body apiErrorBody
	if response.Header.Get("Retry-After") != "1" || !strings.HasPrefix(response.Header.Get("Content-Type"), "application/json") ||
		json.NewDecoder(response.Body).Decode(&body) != nil || body.Type != apiErrorUnavailable || body.Code != apiErrorUnavailable {
		t.Fatal("expected the one-second retry and a JSON unavailable error")
	}
}

// Fifty streams that open at the same moment all get their first frame on
// their first connection, within the budget.
func TestStreamsOpenTogether(t *testing.T) {
	const rounds, viewers, streamsEach = 20, 10, 5
	f := newStreamCredentialFixture(t)
	budget := f.peers.servers[0].realtime.budget
	clients := []*http.Client{}
	for _, client := range f.viewers(t, f.peers.first, viewers) {
		for range streamsEach {
			clients = append(clients, client)
		}
	}
	failed := 0
	for range rounds {
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		start := make(chan struct{})
		var mu sync.Mutex
		wrong := map[string]int{}
		var waiting sync.WaitGroup
		for _, client := range clients {
			waiting.Go(func() {
				r, _ := http.NewRequestWithContext(ctx, http.MethodGet, f.peers.first.URL+"/api/realtime/events", nil)
				r.Header.Set("X-Workspace-Key", f.workspace)
				<-start
				answer := "no answer"
				if response, err := client.Do(r); err == nil {
					defer response.Body.Close()
					answer = fmt.Sprintf("status %d without a first frame", response.StatusCode)
					lines := bufio.NewScanner(response.Body)
					lines.Buffer(make([]byte, 1<<20), 1<<22)
					for lines.Scan() {
						if strings.Contains(lines.Text(), `"connected"`) {
							return
						}
					}
				}
				mu.Lock()
				defer mu.Unlock()
				wrong[answer]++
			})
		}
		close(start)
		waiting.Wait()
		cancel()
		if len(wrong) > 0 {
			failed++
			t.Errorf("of %d streams: %v", len(clients), wrong)
		}
	}
	t.Logf("%d of %d rounds failed; highest use of the budget %d MB of %d MB", failed, rounds, budget.peak.Load()>>20, budget.limit>>20)
	if budget.peak.Load() > budget.limit {
		t.Errorf("the budget was exceeded: %d of %d bytes", budget.peak.Load(), budget.limit)
	}
}

func TestStreamOpeningCredentialDuringPresence(t *testing.T) {
	d := newScaleDatabase(t)
	for _, tc := range []struct {
		reason  error
		status  int
		message string
	}{
		{errStreamCredentialEnded, http.StatusUnauthorized, "Your session has expired"},
		{errStreamAccessRefused, http.StatusForbidden, "You don't have access to this workspace"},
	} {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			s := &server{store: d.repo, realtime: newTestRealtimeHub(t)}
			cleanupTestServer(t, s)
			r := scaleRequest(d.key, d.users[0])
			ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
			defer cancel()
			ctx = context.WithValue(ctx, authenticatedCredentialKey{}, authenticatedCredential{userID: d.users[0].ID, checkedAt: time.Now()})
			ended := false
			ctx = store.WithSQLStatementObserver(ctx, func(q string) {
				if ended || !strings.Contains(q, "SELECT role,status FROM workspace_memberships") {
					return
				}
				streams := &s.realtime.credentials
				streams.mu.Lock()
				var end context.CancelFunc
				for credential := range streams.open {
					credential.ended = tc.reason
					end = credential.end
				}
				streams.mu.Unlock()
				if end != nil {
					ended = true
					end()
				}
			})
			w := httptest.NewRecorder()
			requestLog(nil, apiErrorEnvelope(http.HandlerFunc(s.realtimeEvents))).ServeHTTP(w, r.WithContext(ctx))
			if !ended || ctx.Err() != nil || w.Code != tc.status {
				t.Fatalf("ended %v, client %v, status %d", ended, ctx.Err(), w.Code)
			}
			body := decodeErrorBody(t, w)
			if body["error"] != tc.message || body["type"] != apiErrorType(tc.status) || body["code"] != apiErrorType(tc.status) || body["requestId"] == "" || body["requestId"] != w.Header().Get("X-Request-ID") || !strings.HasPrefix(w.Header().Get("Content-Type"), "application/json") || w.Header().Get("X-Accel-Buffering") != "" {
				t.Fatal("expected credential refusal before stream headers")
			}
		})
	}
}

func TestStreamOpeningLegacyHeadAndSocketShutdown(t *testing.T) {
	d := newScaleDatabase(t)
	s := &server{store: d.repo, realtime: newTestRealtimeHub(t)}
	cleanupTestServer(t, s)
	t.Run("legacy head", func(t *testing.T) {
		r := scaleRequest(d.key, d.users[0])
		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		defer cancel()
		hit := false
		ctx = store.WithSQLStatementObserver(ctx, func(q string) {
			if hit {
				t.Error("continued opening after failed head read")
			}
			if strings.Contains(q, "SELECT head FROM workspace_event_seq") {
				hit = true
				cancel()
			}
		})
		checkStreamOpeningRetry(t, r.WithContext(ctx), s.realtimeEvents, "Realtime is temporarily unavailable")
		if !hit {
			t.Fatal("missing legacy head read")
		}
	})
	t.Run("socket shutdown", func(t *testing.T) {
		s.backgroundWork().stopServing()
		r := httptest.NewRequest(http.MethodGet, "/api/realtime/socket?workspace="+d.key+"&clientId=opening", nil)
		r.Header.Set("Connection", "Upgrade")
		r.Header.Set("Upgrade", "websocket")
		checkStreamOpeningRetry(t, r, s.realtimeSocket, "Realtime is temporarily unavailable")
	})
}

func TestStreamOpeningSocketPolicyRetry(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/api/realtime/socket", nil)
	r.Header.Set("Connection", "Upgrade")
	r.Header.Set("Upgrade", "websocket")
	failure := (&server{}).workspaceAuthenticationFailure(r.Context(), "", domain.Bootstrap{}, "", policyPrincipal{err: context.Canceled}, false)
	checkStreamOpeningRetry(t, r, func(w http.ResponseWriter, _ *http.Request) { failure.write(w) }, "could not validate authentication policy")
	for _, delay := range []string{"", "7"} {
		w := httptest.NewRecorder()
		apiErrorEnvelope(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if delay != "" {
				w.Header().Set("Retry-After", delay)
			}
			failure.write(w)
		})).ServeHTTP(w, r)
		want := delay
		if want == "" {
			want = fmt.Sprint(int(busyDeadlineRetryAfter / time.Second))
		}
		if got := w.Result().Header.Get("Retry-After"); got != want {
			t.Fatalf("retry delay %q, want %q", got, want)
		}
	}
}

func TestStreamGreetingAfterIdleSweep(t *testing.T) {
	d := newScaleDatabase(t)
	h := newTestRealtimeHub(t)
	s := &server{store: d.repo, realtime: h}
	cleanupTestServer(t, s)
	r := scaleRequest(d.key, d.users[0])
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	left := domain.Presence{ClientID: "departed-client", User: d.users[0], LastSeenAt: time.Now()}
	h.presence[d.key] = map[string]domain.Presence{
		left.ClientID:    left,
		"present-client": {ClientID: "present-client", User: d.users[0], LastSeenAt: time.Now()},
	}
	swept := false
	ctx = store.WithSQLStatementObserver(ctx, func(query string) {
		// The workspace identity check runs just before registration.
		if swept || !strings.Contains(query, "SELECT workspace_id FROM workspace_states WHERE ") {
			return
		}
		h.mu.Lock()
		left.LastSeenAt = time.Now().Add(-2 * presenceTTL)
		h.presence[d.key][left.ClientID] = left
		h.mu.Unlock()
		s.pruneWorkspaceState()
		swept = true
	})
	w := httptest.NewRecorder()
	s.realtimeEvents(endAtFirstFlush{w, &sync.Once{}, cancel}, r.WithContext(ctx))
	body := w.Body.String()
	if !swept || !strings.Contains(body, "connected_") || !strings.Contains(body, "present-client") {
		t.Fatalf("missing sweep or greeting: swept=%t status=%d", swept, w.Code)
	}
	if strings.Contains(body, left.ClientID) {
		t.Fatal("greeting included a client removed before registration")
	}
}

func TestPresenceSnapshotAnnouncesExpiry(t *testing.T) {
	expired := domain.Presence{ClientID: "gone", LastSeenAt: time.Now().Add(-2 * presenceTTL)}
	h := newTestRealtimeHub(t)
	s := &server{realtime: h}
	h.sendPresence("local", nil) // A greeting can see a join before the broadcast.
	h.presence["local"] = map[string]domain.Presence{expired.ClientID: expired}
	events, stop := h.subscribe("local")
	defer stop()
	if roster, err := s.snapshotPresence(t.Context(), "local"); err != nil || len(roster) != 0 {
		t.Fatalf("snapshot = %v, %v", roster, err)
	}
	select {
	case event := <-events:
		if event.Type != "presence.updated" || string(event.Payload) != `{"presence":[]}` {
			t.Fatalf("unexpected expiry: %v", event)
		}
	default:
		t.Error("existing stream missed local expiry")
	}

	redis := miniredis.RunT(t)
	open := func() *coordination.Redis {
		c, err := coordination.Open(t.Context(), coordination.Config{Mode: "standalone", Addrs: []string{redis.Addr()}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close() })
		return c
	}
	s.coordinator = open()
	peer := open()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	ready, done := make(chan struct{}), make(chan struct{})
	messages := make(chan coordination.EventEnvelope, 2)
	go func() {
		defer close(done)
		_ = peer.Listen(ctx, func(e coordination.EventEnvelope) { messages <- e }, func(again bool) {
			if !again {
				close(ready)
			}
		})
	}()
	defer func() { cancel(); <-done }()
	select {
	case <-ready:
	case <-ctx.Done():
		t.Fatal("peer did not subscribe")
	}
	// This server last sent an empty roster. Only the peer saw the client join.
	h.sendPresence("shared", nil)
	if _, err := peer.TouchPresence(ctx, "shared", expired.ClientID, expired, presenceTTL); err != nil {
		t.Fatal(err)
	}
	if roster, err := s.snapshotPresence(ctx, "shared"); err != nil || len(roster) != 0 {
		t.Fatalf("shared snapshot = %v, %v", roster, err)
	}
	// A second message marks the end of the synchronous snapshot publication.
	if err := s.coordinator.Publish(ctx, "shared", domain.RealtimeEvent{Type: "marker"}); err != nil {
		t.Fatal(err)
	}
	select {
	case msg := <-messages:
		if msg.Workspace != "shared" || msg.Event.Type != "presence.updated" || string(msg.Event.Payload) != `{"presence":[]}` {
			t.Fatalf("peer missed expiry: %v", msg.Event)
		}
	case <-ctx.Done():
		t.Fatal("peer received no message")
	}
}
