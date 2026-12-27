package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func mustParseURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	parsed, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}

// openingStatus is the answer to a stream that waited for room until its
// credential had to be read again. waits runs while it waits, and before when
// that read begins. Without before, an earlier check may answer the opening.
func (f *streamCredentialFixture) openingStatus(t *testing.T, service *server, host *httptest.Server, client *http.Client, waits, before func()) (int, http.Header) {
	t.Helper()
	var armed atomic.Bool
	setStreamReadContext(t, &service.realtime.credentials, func(ctx context.Context) context.Context {
		if armed.CompareAndSwap(true, false) && before != nil {
			before()
		}
		return ctx
	})
	budget := service.realtime.budget
	held := budget.limit - budget.used.Load()
	if !budget.acquire(held) {
		t.Fatal("the realtime budget is in use")
	}
	waiting := budget.waiters.Load()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r, _ := http.NewRequestWithContext(ctx, http.MethodGet, host.URL+"/api/realtime/events", nil)
	r.Header.Set("X-Workspace-Key", f.workspace)
	answered := make(chan *http.Response, 1)
	go func() {
		response, _ := client.Do(r)
		answered <- response
	}()
	streamWait(t, "the opening that waits for room", func() bool { return budget.waiters.Load() > waiting })
	time.Sleep(streamCredentialAge + 100*time.Millisecond)
	// The change can itself start the read this waits for.
	armed.Store(true)
	waits()
	budget.release(held)
	select {
	case response := <-answered:
		if response == nil {
			t.Fatal("no answer")
		}
		defer response.Body.Close()
		if before != nil && armed.Load() {
			t.Fatal("the opening did not read its credential again")
		}
		return response.StatusCode, response.Header
	case <-time.After(20 * time.Second):
		t.Fatal("no answer")
		return 0, nil
	}
}

// An opening that is refused answers as the same credential's requests do: 401
// asks for a new sign-in and is for a session or key that has ended.
func TestStreamOpeningIsRefusedLikeARequest(t *testing.T) {
	endings := append(credentialEndings[:len(credentialEndings):len(credentialEndings)], struct {
		name  string
		start func(*streamCredentialFixture, *testing.T) (*http.Client, func(server int))
	}{"second factor required", func(f *streamCredentialFixture, t *testing.T) (*http.Client, func(int)) {
		return f.signIn(t, f.member(t)), func(server int) {
			if err := f.peers.stores[server].MutateWorkspace(workspaceFixtureContext(t.Context()), f.workspace, "workspace_preferences.updated", "workspace", nil, func(data *domain.Bootstrap) error {
				data.WorkspaceSettings.RequireTwoFactor = true
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
	}})
	statuses := map[int]int{}
	for _, waiting := range []bool{true, false} {
		// The last case in each pass changes the whole workspace's sign-in rules.
		f := newStreamCredentialFixture(t)
		for _, ending := range endings {
			t.Run(fmt.Sprintf("%s/waiting=%t", ending.name, waiting), func(t *testing.T) {
				client, end := ending.start(f, t)
				change := func() { end(0) }
				waits, before := change, (func())(nil)
				if !waiting {
					waits, before = func() {}, change
				}
				got, _ := f.openingStatus(t, f.peers.servers[0], f.peers.first, client, waits, before)
				want := authRequestStatus(t, client, http.MethodGet, f.peers.first.URL+"/api/issue-records", nil, f.workspace)
				statuses[want]++
				if got != want {
					t.Errorf("the opening answered %d, a request %d", got, want)
				}
			})
		}
	}
	if statuses[http.StatusUnauthorized] < 2 || statuses[http.StatusForbidden] < 2 {
		t.Errorf("the requests' answers do not tell the cases apart: %v", statuses)
	}
}

// An idle stream follows the sign-in rules without waiting for the sweep, and
// a server whose copy of the workspace is old reads them from the database.
func TestIdleStreamFollowsSignInRules(t *testing.T) {
	for _, rule := range []struct {
		name, event string
		apply       func(*domain.Bootstrap)
	}{
		{"single sign-on", "identity_provider.updated", func(data *domain.Bootstrap) {
			data.IdentityProviders = []domain.IdentityProvider{{ID: "idp", Issuer: "https://sso.example.test", Enabled: true, Enforced: true}}
		}},
		{"second factor", "workspace_preferences.updated", func(data *domain.Bootstrap) { data.WorkspaceSettings.RequireTwoFactor = true }},
		{"shorter duration", "workspace.settings_updated", func(data *domain.Bootstrap) { data.WorkspaceSettings.SessionDurationDays = 7 }},
	} {
		for server, where := range []string{"this server", "another server, not announced"} {
			t.Run(rule.name+"/"+where, func(t *testing.T) {
				f := newStreamCredentialFixture(t)
				if server != 0 {
					f.peers.deafen[0]()
					f.peers.servers[0].realtime.credentials.sweepEvery = 100 * time.Millisecond
				}
				client := f.signIn(t, f.member(t))
				token := client.Jar.Cookies(mustParseURL(t, f.peers.first.URL))[0].Value
				if err := f.peers.stores[0].BackdateSessionForTesting(t.Context(), token, 10*24*time.Hour); err != nil {
					t.Fatal(err)
				}
				stream := f.open(t, client, f.peers.first.URL, "", "")
				if err := f.peers.stores[server].MutateWorkspace(workspaceFixtureContext(t.Context()), f.workspace, rule.event, "workspace", nil, func(data *domain.Bootstrap) error {
					rule.apply(data)
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				for deadline := time.Now().Add(streamCredentialSweep / 3); ; time.Sleep(5 * time.Millisecond) {
					if _, _, closed := stream.state(); closed {
						return
					}
					if time.Now().After(deadline) {
						t.Fatal("the idle stream is still open")
					}
				}
			})
		}
	}
}

// A busy server gives no answer about a credential. The stream stays open and
// is judged later, the other streams get their answers from the same read, and
// an opening is asked to come back. When there is still no answer and something
// to send, the streams end with the request to come back, and their clients get
// what they missed.
func TestStreamCredentialReadOnABusyServer(t *testing.T) {
	f := newStreamCredentialFixture(t)
	service, host, repo := f.peers.servers[0], f.peers.first, f.peers.stores[0]
	app := authRequest[domain.OAuthApplication](t, f.admin, http.MethodPost, f.peers.first.URL+"/api/oauth-applications", map[string]any{"name": "Reader", "scopes": domain.ApplicationScopes()}, f.workspace, http.StatusCreated)
	secret := authRequest[struct {
		Token string `json:"access_token"`
	}](t, f.admin, http.MethodPost, f.peers.first.URL+"/api/oauth-applications/"+app.ID+"/developer-token", map[string]any{"actor": "user", "scopes": []string{"read"}}, f.workspace, http.StatusOK).Token
	application := &http.Client{Transport: bearerTransport{secret, http.DefaultTransport}}
	member := f.signIn(t, f.member(t))

	restoreWait := store.SetMetadataWorkRetryWaitForTesting(50 * time.Millisecond)
	defer restoreWait()
	busy := func() func() {
		held := []func(){}
		streamWait(t, "a full work budget", func() bool {
			room := repo.MetadataWorkLimitForTesting() - repo.MetadataWorkUsedForTesting()
			if room > 0 {
				if release, err := repo.HoldMetadataWorkForTesting(room); err == nil {
					held = append(held, release)
				}
			}
			return repo.MetadataWorkUsedForTesting() == repo.MetadataWorkLimitForTesting()
		})
		return func() {
			for _, release := range held {
				release()
			}
		}
	}
	credentials := f.manualCredentialReads()
	clients := map[string]*http.Client{"application": application, "session": member}
	streams := map[string]*credentialStream{}
	for name, client := range clients {
		streams[name] = f.open(t, client, host.URL, "", "")
	}
	// After this edit nothing that happened before is left to send.
	shown := f.edit(t)
	for name, stream := range streams {
		streamWait(t, "the first edit on the stream of the "+name, func() bool { text, _, _ := stream.state(); return strings.Contains(text, shown) })
	}
	idle := func() bool {
		credentials.mu.Lock()
		defer credentials.mu.Unlock()
		return credentials.read == nil && !credentials.again
	}
	streamWait(t, "the reads of the opening", idle)
	release := busy()
	service.recheckStreamCredentials(func(*streamCredential) bool { return true })
	streamWait(t, "the read on the busy server", idle)
	release()
	credentials.mu.Lock()
	for credential := range credentials.open {
		if credential.admitted.apiKey == nil && credential.checkedAt.IsZero() {
			t.Error("the session got no answer because the application's token could not be read")
		}
	}
	if len(credentials.open) != len(streams) {
		t.Errorf("%d of %d streams are left", len(credentials.open), len(streams))
	}
	credentials.mu.Unlock()
	for name, stream := range streams {
		if text, _, closed := stream.state(); closed {
			t.Errorf("the %s's stream was closed: %.300s", name, text[max(0, len(text)-300):])
		}
	}

	var held func()
	status, header := f.openingStatus(t, service, host, application, func() {}, func() { held = busy() })
	held()
	if status != http.StatusServiceUnavailable || header.Get("Retry-After") == "" {
		t.Errorf("the opening on the busy server answered %d with Retry-After %q", status, header.Get("Retry-After"))
	}
	if got := authRequestStatus(t, application, http.MethodGet, host.URL+"/api/issue-records", nil, f.workspace); got != http.StatusOK {
		t.Errorf("the application's request afterwards: %d", got)
	}

	// Without an answer that is young enough, nothing is written.
	var waiting *streamCredential
	credentials.mu.Lock()
	for credential := range credentials.open {
		if credential.admitted.apiKey != nil {
			waiting = credential
		}
	}
	credentials.mu.Unlock()
	if waiting == nil {
		t.Fatal("the application's first stream has ended")
	}
	time.Sleep(streamCredentialAge + 100*time.Millisecond)
	release = busy()
	w := httptest.NewRecorder()
	if service.streamWritable(w, waiting.request.WithContext(context.WithValue(waiting.request.Context(), streamCredentialKey{}, waiting))) || !strings.HasPrefix(w.Body.String(), "retry: ") {
		t.Errorf("a frame without an answer about the credential: %q", w.Body)
	}
	release()

	// The same two streams are still open. When their own answers have run out
	// and cannot be read again, the next change ends them with the request to
	// come back, and their clients get that change when they return.
	var failing atomic.Bool
	failing.Store(true)
	setStreamReadContext(t, credentials, func(ctx context.Context) context.Context {
		if failing.Load() {
			var cancel context.CancelFunc
			ctx, cancel = context.WithDeadline(ctx, time.Now().Add(-time.Second))
			cancel()
		}
		return ctx
	})
	for name, stream := range streams {
		if _, _, closed := stream.state(); closed {
			t.Fatalf("the %s's first stream has ended", name)
		}
	}
	time.Sleep(streamCredentialAge + 100*time.Millisecond)
	missed, last := f.edit(t), map[string]string{}
	for name, stream := range streams {
		streamWait(t, "the end of the stream of the "+name, func() bool { _, _, closed := stream.state(); return closed })
		text, _, _ := stream.state()
		lines := strings.Split(strings.TrimSpace(text), "\n")
		for _, line := range lines {
			if id, found := strings.CutPrefix(line, "id: "); found {
				last[name] = id
			}
		}
		if !strings.HasPrefix(lines[len(lines)-1], "retry: ") || strings.Contains(text, missed) {
			t.Errorf("the %s's stream ended with %.300q", name, text[max(0, len(text)-300):])
		}
	}
	failing.Store(false)
	for name, client := range clients {
		stream := f.open(t, client, host.URL, "", last[name])
		streamWait(t, "the missed edit on the return of the "+name, func() bool { text, _, _ := stream.state(); return strings.Contains(text, missed) })
	}
}

// The worker uses readContext outside the lock for the duration of a read.
func setStreamReadContext(t *testing.T, streams *streamCredentials, hook func(context.Context) context.Context) {
	t.Helper()
	streamWait(t, "the previous credential read", func() bool {
		streams.mu.Lock()
		defer streams.mu.Unlock()
		if streams.read != nil {
			return false
		}
		streams.readContext = hook
		return true
	})
}
