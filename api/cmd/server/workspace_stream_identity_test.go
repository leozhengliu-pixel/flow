package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

// Pause the transport after the handshake. Keep the peer's installed copy
// in place so delivery must use the live identity even for a queued event.
func TestWorkspaceStreamIdentity(t *testing.T) {
	f := newStreamCredentialFixture(t)
	admin := f.admin
	member := f.signIn(t, f.member(t))
	key := scaleKey(t, f.scalePlatformFixture, []string{"read"}, nil)
	app := authRequest[domain.OAuthApplication](t, admin, "POST", f.host.URL+"/api/oauth-applications", map[string]any{"name": "Stream reader", "scopes": domain.ApplicationScopes()}, f.workspace, 201)
	token := authRequest[struct {
		Token string `json:"access_token"`
	}](t, admin, "POST", f.host.URL+"/api/oauth-applications/"+app.ID+"/developer-token", map[string]any{"actor": "app", "scopes": []string{"read"}}, f.workspace, 200).Token
	f.peers.stopListening(0)
	release := make(chan struct{})
	host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.host.Config.Handler.ServeHTTP(endAtFirstFlush{w, &sync.Once{}, func() { <-release }}, r)
	}))
	t.Cleanup(host.Close)
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	streams := map[string]*credentialStream{}
	for name, client := range map[string]*http.Client{
		"both": admin, "first only": member,
		"key":         {Transport: bearerTransport{key, http.DefaultTransport}},
		"application": {Transport: bearerTransport{token, http.DefaultTransport}},
	} {
		for _, query := range []string{"", "?sync=2"} {
			streams[name+query] = f.open(t, client, host.URL, query, "")
		}
	}
	reader := f.peers.servers[0]
	reader.realtime.publish(f.workspace, domain.RealtimeEvent{ID: idgen.New("evt_"), Type: "workspace_preferences.updated", CreatedAt: time.Now().UTC()})
	moved := normalizeWorkspaceKey(idgen.New("second-"))
	authRequest[domain.Bootstrap](t, admin, "PATCH", f.peers.second.URL+"/api/workspaces/"+f.workspace, map[string]string{"urlKey": moved}, f.workspace, 200)
	f.resources.workspaces[0] = moved
	other, err := f.peers.stores[1].CreateWorkspace(store.ContextWithActor(t.Context(), f.data.Viewer), "Replacement", f.workspace, "us")
	if err != nil {
		t.Fatal(err)
	}
	f.resources.workspaces = append(f.resources.workspaces, f.workspace)
	project := authRequest[domain.Project](t, admin, "POST", f.peers.second.URL+"/api/projects", map[string]any{"name": "New project", "teamIds": []string{other.Teams[0].ID}}, f.workspace, 201)
	reader.realtime.publish(f.workspace, domain.RealtimeEvent{ID: idgen.New("evt_"), Type: "project.created", AggregateID: project.ID, CreatedAt: time.Now().UTC()})
	unblock()
	for deadline := time.Now().Add(streamCredentialReadTimeout); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		done := true
		for _, stream := range streams {
			_, _, closed := stream.state()
			done = done && closed
		}
		if done {
			break
		}
	}
	for name, stream := range streams {
		text, frames, closed := stream.state()
		t.Logf("%s: frames=%d closed=%t replacement=%t", name, frames, closed, strings.Contains(text, project.ID))
		if frames != 1 || !closed || strings.Contains(text, project.ID) || strings.Contains(text, "event: keepalive") {
			t.Errorf("%s: expected only the handshake and end of stream", name)
		}
	}
	for name, client := range map[string]*http.Client{"both": admin, "first only": member} {
		response, err := client.Get(f.host.URL + "/api/realtime/events?workspace=" + f.workspace + "&workspaceId=" + f.data.Workspace.ID)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		if response.StatusCode != http.StatusNotFound {
			t.Errorf("%s reconnect after key change: status=%d, want 404", name, response.StatusCode)
		}
	}
	if err := reader.store.ReloadAllWorkspaces(t.Context()); err != nil {
		t.Fatal(err)
	}
}

// A reconnect carries the ID of the page that opened the original stream.
func TestWorkspaceStreamReconnect(t *testing.T) {
	f := newStreamCredentialFixture(t)
	server := f.peers.servers[0]
	events := f.host.URL + "/api/realtime/events?workspace=" + f.workspace + "&issues=paged&workspaceId="
	server.realtime.mu.Lock()
	before := server.realtime.nextID
	server.realtime.mu.Unlock()
	response, err := f.admin.Get(events + "other")
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	server.realtime.mu.Lock()
	after := server.realtime.nextID
	server.realtime.mu.Unlock()
	if response.StatusCode != 404 || before != after {
		t.Errorf("different workspace ID: status=%d subscribers registered=%d", response.StatusCode, after-before)
	}
	f.open(t, f.admin, f.host.URL, "?workspaceId="+f.data.Workspace.ID, "")
	f.open(t, f.admin, f.host.URL, "", "")
}

func TestWorkspaceStreamHeartbeat(t *testing.T) {
	for _, mode := range []string{"healthy", "slow sweep", "failed sweep", "late tick"} {
		t.Run(mode, func(t *testing.T) {
			f := newStreamCredentialFixture(t)
			service := f.peers.servers[0]
			streams := f.manualCredentialReads()
			streams.sweepEvery = 500 * time.Millisecond
			// Measure one idle tick, including any extra reads it causes.
			ticks, stop := context.WithCancel(t.Context())
			defer stop()
			var failing, opened atomic.Bool
			var extra, sweeps, reads atomic.Int64
			count := func(string) {
				if opened.Load() {
					extra.Add(1)
				}
			}
			first := make(chan *streamCredentialRead, 1)
			streams.readContext = func(ctx context.Context) context.Context {
				if opened.Load() {
					reads.Add(1)
				}
				streams.mu.Lock()
				read := streams.read
				sweep := read.sweep
				if sweep && mode == "slow sweep" {
					read.began = time.Now().Add(-streamCredentialAge - time.Millisecond)
				}
				streams.mu.Unlock()
				if sweep && sweeps.Add(1) == 1 {
					stop()
					first <- read
				}
				if failing.Load() {
					ctx, cancel := context.WithDeadline(ctx, time.Now().Add(-time.Second))
					cancel()
					return ctx
				}
				if !sweep {
					return store.WithSQLStatementObserver(ctx, count)
				}
				return ctx
			}
			release := make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w = endAtFirstFlush{w, &sync.Once{}, func() {
					opened.Store(true)
					failing.Store(mode == "failed sweep")
					service.goWorker(func(context.Context) { service.sweepStreamCredentials(ticks) })
					if mode == "late tick" {
						<-release
					}
				}}
				f.host.Config.Handler.ServeHTTP(w, r.WithContext(store.WithSQLStatementObserver(r.Context(), count)))
			}))
			t.Cleanup(host.Close)
			defer unblock()
			stream := f.open(t, f.admin, host.URL, "", "")
			select {
			case read := <-first:
				<-read.done
				if (len(read.failed) != 0) != (mode == "failed sweep") {
					t.Fatal("unexpected sweep result")
				}
				if mode == "late tick" {
					// The transport resumes after the sweep's answer has expired.
					streams.mu.Lock()
					for _, credential := range read.streams {
						credential.checkedAt = time.Time{}
					}
					streams.mu.Unlock()
					failing.Store(true)
					unblock()
				}
			case <-time.After(streamCredentialReadTimeout):
				t.Fatal("no sweep")
			}
			streamWait(t, "the first idle tick", func() bool {
				text, _, closed := stream.state()
				return closed || strings.Contains(text, "event: keepalive") || sweeps.Load() > 1
			})
			text, _, closed := stream.state()
			beats, retries := strings.Count(text, "event: keepalive"), strings.Count(text, "retry: ")
			if sweeps.Load() != 1 || reads.Load() != 1 || extra.Load() != 0 {
				t.Errorf("sweeps=%d reads=%d additional SQL=%d", sweeps.Load(), reads.Load(), extra.Load())
			}
			if mode != "failed sweep" {
				if closed || beats != 1 || retries != 0 {
					t.Errorf("heartbeats=%d retries=%d closed=%t", beats, retries, closed)
				}
			} else if !closed || beats != 0 || retries != 1 {
				t.Error("expected a retry and end of stream without a heartbeat")
			}
		})
	}
}

// Mark every read stale for data delivery. Each successful sweep must
// still wake the idle transport while the following read is in progress.
func TestWorkspaceStreamHeartbeatDuringMemberChanges(t *testing.T) {
	f := newStreamCredentialFixture(t)
	server := f.peers.servers[0]
	streams := f.manualCredentialReads()
	streams.sweepEvery = 100 * time.Millisecond
	var changing atomic.Bool
	resume := make(chan struct{})
	streams.readContext = func(ctx context.Context) context.Context {
		if changing.Load() {
			select {
			case <-resume:
			case <-ctx.Done():
			}
		}
		return ctx
	}
	stream := f.open(t, f.admin, f.host.URL, "", "")
	defer close(resume)
	changing.Store(true)
	change := func() {
		server.queueStreamCredentialCheck(f.workspace, domain.RealtimeEvent{Type: "workspace_member.updated"})
	}
	change()
	server.goWorker(server.sweepStreamCredentials)
	for i := 1; i <= 3; i++ {
		streamWait(t, "the sweep to join a membership check", func() bool {
			streams.mu.Lock()
			defer streams.mu.Unlock()
			return streams.read != nil && streams.read.sweep
		})
		change()
		select {
		case resume <- struct{}{}:
		case <-time.After(streamCredentialReadTimeout):
			t.Fatal("no membership check to resume")
		}
		streamWait(t, "a keepalive during membership checks", func() bool {
			text, _, _ := stream.state()
			return strings.Count(text, "event: keepalive") == i
		})
	}
}

func TestRealtimeRejectedSubscriptionKeepsNoWorkspaceID(t *testing.T) {
	hub := newRealtimeHub()
	sub, stop := hub.subscribeTransport("key", "id", "", false, func(int64) bool { return false })
	defer stop()
	if !sub.closed || len(hub.workspaceIDs) != 0 {
		t.Fatal("rejected subscription retained a workspace identity")
	}
}

// Use the HTTP handler directly so one thousand open SSE responses do not
// require two thousand sockets. All use the same workspace and session.
func TestWorkspaceStreamIdleSQL(t *testing.T) {
	f := newStreamCredentialFixture(t)
	server := f.peers.servers[0]
	credentials := f.manualCredentialReads()
	var count atomic.Int64
	credentials.readContext = func(ctx context.Context) context.Context {
		return store.WithSQLStatementObserver(ctx, func(string) { count.Add(1) })
	}
	var wg sync.WaitGroup
	ctx, cancel := context.WithCancel(t.Context())
	defer func() { cancel(); wg.Wait() }()
	for range 1000 {
		r := httptest.NewRequestWithContext(ctx, "GET", "/api/realtime/events", nil)
		r.Header.Set("X-Workspace-Key", f.workspace)
		for _, cookie := range f.admin.Jar.Cookies(mustParseURL(t, f.host.URL)) {
			r.AddCookie(cookie)
		}
		ready := make(chan struct{})
		w := endAtFirstFlush{httptest.NewRecorder(), &sync.Once{}, func() { close(ready) }}
		ended := make(chan struct{})
		wg.Go(func() { defer close(ended); f.host.Config.Handler.ServeHTTP(w, r) })
		select {
		case <-ready:
		case <-ended:
			t.Fatalf("opening returned %d", w.ResponseWriter.(*httptest.ResponseRecorder).Code)
		}
	}
	for i := range 2 {
		credentials.mu.Lock()
		count.Store(0)
		read := server.beginStreamCredentialReadLocked()
		credentials.mu.Unlock()
		<-read.done
		got := count.Load()
		t.Logf("sweep %d: %d streams, %d SQL statements", i+1, len(read.streams), got)
		if len(read.streams) != 1000 || len(read.failed) != 0 || got == 0 || i == 1 && got != 1 {
			t.Fatalf("unexpected credential sweep, failures=%d", len(read.failed))
		}
	}
}
