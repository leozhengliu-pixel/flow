package main

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

const streamTestPassword = "stream-fixture-password"

type streamCredentialFixture struct {
	scalePlatformFixture
	peers     peerServers
	workspace string
	issue     domain.Issue
	edits     int
}

func newStreamCredentialFixture(t *testing.T) *streamCredentialFixture {
	t.Helper()
	f := &streamCredentialFixture{peers: newScalePeerServers(t)}
	f.scalePlatformFixture = scaleCreateFixture(t, f.peers.stores[0], f.peers.servers[0], f.peers.first)
	f.workspace = f.data.Workspace.URLKey
	f.issue = setupCreate[domain.Issue](t, f.admin, f.peers.first.URL+"/api/issues", map[string]any{"title": "Before", "teamId": f.data.Teams[0].ID}, f.workspace)
	return f
}

// These tests drive credential reads themselves. Reserve the sweep slot before
// opening the first stream so a timer can't refresh the answer between steps.
func (f *streamCredentialFixture) manualCredentialReads() *streamCredentials {
	credentials := &f.peers.servers[0].realtime.credentials
	credentials.sweeping = true
	return credentials
}

// edit gives the issue a new title, which it returns.
func (f *streamCredentialFixture) edit(t *testing.T) string {
	t.Helper()
	f.edits++
	title := fmt.Sprintf("Edited-%d-", f.edits)
	authRequest[domain.Issue](t, f.admin, http.MethodPatch, f.peers.first.URL+"/api/issues/"+f.issue.ID, map[string]any{"title": title}, f.workspace, http.StatusOK)
	return title
}

func (f *streamCredentialFixture) member(t *testing.T) domain.User {
	t.Helper()
	repo := f.peers.stores[0]
	user, token, err := repo.Register(t.Context(), "Stream reader", idgen.New("stream-reader-")+"@example.test", streamTestPassword)
	if err != nil {
		t.Fatal(err)
	}
	f.resources.users = append(f.resources.users, user)
	if err := repo.VerifyEmail(t.Context(), token); err != nil {
		t.Fatal(err)
	}
	if err := repo.EnsureWorkspaceMembership(t.Context(), f.data.Workspace.ID, user.ID); err != nil {
		t.Fatal(err)
	}
	return user
}

// signIn returns a client with a session of its own for both servers.
func (f *streamCredentialFixture) signIn(t *testing.T, user domain.User) *http.Client {
	t.Helper()
	_, token, err := f.peers.stores[0].Login(t.Context(), user.Email, streamTestPassword)
	if err != nil {
		t.Fatal(err)
	}
	jar, _ := cookiejar.New(nil)
	for _, host := range []*httptest.Server{f.peers.first, f.peers.second} {
		origin, _ := url.Parse(host.URL)
		jar.SetCookies(origin, []*http.Cookie{{Name: sessionCookieName, Value: token, Path: "/"}})
	}
	return &http.Client{Jar: jar}
}

type credentialStream struct {
	mu     sync.Mutex
	text   strings.Builder
	frames int
	closed bool
}

func (s *credentialStream) state() (text string, frames int, closed bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.text.String(), s.frames, s.closed
}

func (f *streamCredentialFixture) open(t *testing.T, client *http.Client, base, mode, since string) *credentialStream {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	r, _ := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/realtime/events"+mode, nil)
	r.Header.Set("X-Workspace-Key", f.workspace)
	if since != "" {
		r.Header.Set("Last-Event-ID", since)
	}
	response, err := client.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusOK {
		t.Fatalf("realtime stream: %d", response.StatusCode)
	}
	stream := &credentialStream{}
	go func() {
		defer response.Body.Close()
		lines := bufio.NewScanner(response.Body)
		lines.Buffer(make([]byte, 1<<20), 1<<22)
		for lines.Scan() {
			stream.mu.Lock()
			stream.text.WriteString(lines.Text() + "\n")
			if strings.HasPrefix(lines.Text(), "data: ") && lines.Text() != "data: {}" {
				stream.frames++
			}
			stream.mu.Unlock()
		}
		stream.mu.Lock()
		stream.closed = true
		stream.mu.Unlock()
	}()
	streamWait(t, "the first frame", func() bool { _, frames, _ := stream.state(); return frames > 0 })
	return stream
}

func streamWait(t *testing.T, what string, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !done(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("waited 10 seconds for %s", what)
		}
	}
}

// cursor is where a stream of this kind continues from now.
func (f *streamCredentialFixture) cursor(t *testing.T, mode string) string {
	t.Helper()
	if mode != "" {
		since, err := f.peers.stores[0].RecordJournalHead(t.Context(), f.data.Workspace.ID)
		if err != nil {
			t.Fatal(err)
		}
		return since
	}
	head, err := f.peers.stores[0].WorkspaceChangeHead(t.Context(), f.workspace)
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprint(head)
}

// receives waits for a frame after the first ones. A stream whose access moved
// while a change was read for it ends, also for somebody else's change; its
// client connects again and continues from since. It returns the open stream.
func (f *streamCredentialFixture) receives(t *testing.T, what string, client *http.Client, stream *credentialStream, mode, since string, frames int) *credentialStream {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		text, now, closed := stream.state()
		if now > frames {
			return stream
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s is missing: closed=%v, last lines %q", what, closed, text[max(0, len(text)-400):])
		}
		if closed {
			stream, frames = f.open(t, client, f.peers.first.URL, mode, since), 1
		}
	}
}

// credentialEndings are the ways in which a stream loses its credential. Each
// opens the credential and returns how a server ends it.
var credentialEndings = []struct {
	name  string
	start func(*streamCredentialFixture, *testing.T) (*http.Client, func(server int))
}{
	{"sign-out", func(f *streamCredentialFixture, t *testing.T) (*http.Client, func(int)) {
		client := f.signIn(t, f.member(t))
		// The request signs a copy of the session out: the jar keeps its cookie.
		return client, func(server int) {
			host := []*httptest.Server{f.peers.first, f.peers.second}[server]
			origin, _ := url.Parse(host.URL)
			r, _ := http.NewRequest(http.MethodPost, host.URL+"/api/auth/logout", nil)
			r.Header.Set("Origin", host.URL)
			for _, cookie := range client.Jar.Cookies(origin) {
				r.AddCookie(cookie)
			}
			response, err := http.DefaultClient.Do(r)
			if err != nil {
				t.Fatal(err)
			}
			response.Body.Close()
			if response.StatusCode != http.StatusNoContent {
				t.Fatalf("sign out: %d", response.StatusCode)
			}
		}
	}},
	{"ended from the list", func(f *streamCredentialFixture, t *testing.T) (*http.Client, func(int)) {
		user := f.member(t)
		client, other := f.signIn(t, user), f.signIn(t, user)
		return client, func(server int) {
			host := []*httptest.Server{f.peers.first, f.peers.second}[server]
			for _, session := range authRequest[[]domain.AccountSession](t, other, http.MethodGet, host.URL+"/api/account/sessions", nil, "", http.StatusOK) {
				if !session.Current {
					if status := authRequestStatus(t, other, http.MethodDelete, host.URL+"/api/account/sessions/"+session.ID, nil, ""); status != http.StatusNoContent {
						t.Fatalf("end the session: %d", status)
					}
				}
			}
		}
	}},
	{"password reset", func(f *streamCredentialFixture, t *testing.T) (*http.Client, func(int)) {
		user := f.member(t)
		return f.signIn(t, user), func(server int) {
			token, err := f.peers.stores[server].RequestPasswordReset(t.Context(), user.Email)
			if err == nil {
				err = f.peers.stores[server].ResetPassword(t.Context(), token, "another-password")
			}
			if err != nil {
				t.Fatal(err)
			}
		}
	}},
	{"password changed elsewhere", func(f *streamCredentialFixture, t *testing.T) (*http.Client, func(int)) {
		user := f.member(t)
		client, other := f.signIn(t, user), f.signIn(t, user)
		return client, func(server int) {
			token := other.Jar.Cookies(mustParseURL(t, f.peers.first.URL))[0].Value
			if err := f.peers.stores[server].ChangePassword(t.Context(), user.ID, token, streamTestPassword, "another-password"); err != nil {
				t.Fatal(err)
			}
		}
	}},
	{"key revoked", func(f *streamCredentialFixture, t *testing.T) (*http.Client, func(int)) {
		key := authRequest[struct {
			Key    domain.APIKey
			Secret string
		}](t, f.admin, http.MethodPost, f.peers.first.URL+"/api/api-keys", map[string]any{"name": fmt.Sprintf("Stream key %d", time.Now().UnixNano()), "scopes": []string{"read"}}, f.workspace, http.StatusCreated)
		return &http.Client{Transport: bearerTransport{key.Secret, http.DefaultTransport}}, func(server int) {
			host := []*httptest.Server{f.peers.first, f.peers.second}[server]
			admin := f.adminOn(t, host)
			if status := authRequestStatus(t, admin, http.MethodDelete, host.URL+"/api/api-keys/"+key.Key.ID, nil, f.workspace); status != http.StatusNoContent && status != http.StatusOK {
				t.Fatalf("revoke the key: %d", status)
			}
		}
	}},
	{"member suspended", func(f *streamCredentialFixture, t *testing.T) (*http.Client, func(int)) {
		user := f.member(t)
		return f.signIn(t, user), func(server int) {
			if err := f.peers.stores[server].SuspendMember(t.Context(), f.data.Workspace.ID, user.ID); err != nil {
				t.Fatal(err)
			}
		}
	}},
	{"member removed", func(f *streamCredentialFixture, t *testing.T) (*http.Client, func(int)) {
		user := f.member(t)
		return f.signIn(t, user), func(server int) {
			if err := f.peers.stores[server].RemoveMember(t.Context(), f.data.Workspace.ID, user.ID); err != nil {
				t.Fatal(err)
			}
		}
	}},
}

// adminOn is the administrator's session on another host of the same database.
func (f *streamCredentialFixture) adminOn(t *testing.T, host *httptest.Server) *http.Client {
	t.Helper()
	from, _ := url.Parse(f.host.URL)
	to, _ := url.Parse(host.URL)
	jar, _ := cookiejar.New(nil)
	jar.SetCookies(to, f.admin.Jar.Cookies(from))
	return &http.Client{Jar: jar}
}

// A stream ends when its session or key does, and sends nothing that happened
// afterwards. Another server's change that is not announced here counts after
// at most streamCredentialAge.
func TestStreamEndsWithItsCredential(t *testing.T) {
	for _, change := range []struct {
		name   string
		server int
		silent bool
	}{{"this server", 0, false}, {"another server", 1, false}, {"another server, not announced", 1, true}} {
		t.Run(change.name, func(t *testing.T) {
			f := newStreamCredentialFixture(t)
			if change.silent {
				f.peers.deafen[0]()
			}
			for _, ending := range credentialEndings {
				for _, mode := range []struct{ name, query string }{{"events", ""}, {"summary", "?sync=2"}} {
					t.Run(ending.name+"/"+mode.name, func(t *testing.T) {
						client, end := ending.start(f, t)
						stream, watch := f.open(t, client, f.peers.first.URL, mode.query, ""), f.open(t, f.admin, f.peers.first.URL, mode.query, "")
						_, before, _ := stream.state()
						since := f.cursor(t, mode.query)
						f.edit(t)
						stream = f.receives(t, "a change while the credential is valid", client, stream, mode.query, since, before)
						end(change.server)
						if change.server != 0 {
							time.Sleep(streamCredentialAge + 100*time.Millisecond)
						}
						sent, frames, _ := stream.state()
						_, watched, _ := watch.state()
						since = f.cursor(t, mode.query)
						title := f.edit(t)
						f.receives(t, "the change on the administrator's stream", f.admin, watch, mode.query, since, watched)
						for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
							if _, _, closed := stream.state(); closed {
								break
							}
						}
						text, after, closed := stream.state()
						if after != frames || strings.Contains(text, title) {
							t.Errorf("sent after the credential ended: %.600s", text[len(sent):])
						}
						if !closed {
							t.Error("the stream is still open")
						}
					})
				}
			}
		})
	}
}

type endAtFirstFlush struct {
	http.ResponseWriter
	once *sync.Once
	end  func()
}

func (w endAtFirstFlush) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func (w endAtFirstFlush) Flush() {
	_ = http.NewResponseController(w.ResponseWriter).Flush()
	w.once.Do(w.end)
}

// A credential that ends after the stream has opened is not served the replay.
func TestStreamReplayStopsWithItsCredential(t *testing.T) {
	f := newStreamCredentialFixture(t)
	for _, ending := range credentialEndings {
		for _, mode := range []struct{ name, query string }{{"events", ""}, {"summary", "?sync=2"}} {
			t.Run(ending.name+"/"+mode.name, func(t *testing.T) {
				client, end := ending.start(f, t)
				since := f.cursor(t, mode.query)
				f.edit(t)
				valid := f.open(t, client, f.peers.first.URL, mode.query, since)
				f.receives(t, "the replay for the valid credential", client, valid, mode.query, since, 1)
				host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					f.peers.first.Config.Handler.ServeHTTP(endAtFirstFlush{w, &sync.Once{}, func() { end(0) }}, r)
				}))
				t.Cleanup(host.Close)
				if client.Jar != nil {
					from, _ := url.Parse(f.peers.first.URL)
					to, _ := url.Parse(host.URL)
					client.Jar.SetCookies(to, client.Jar.Cookies(from))
				}
				stream := f.open(t, client, host.URL, mode.query, since)
				streamWait(t, "the end of the stream", func() bool { _, _, closed := stream.state(); return closed })
				if text, frames, _ := stream.state(); frames != 1 {
					t.Errorf("replayed after the credential ended: %.900s", text)
				}
			})
		}
	}
}

// A session that ends on one server, unannounced, stops its stream on another
// one within streamCredentialAge while events flow, and with the next sweep
// when nothing is sent.
func TestStreamEndsAfterAnotherServersSignOut(t *testing.T) {
	f := newStreamCredentialFixture(t)
	f.peers.deafen[0]()
	signOut := credentialEndings[0].start
	t.Run("while events flow", func(t *testing.T) {
		client, end := signOut(f, t)
		stream := f.open(t, client, f.peers.first.URL, "", "")
		began := map[string]time.Time{}
		edit := func() {
			at := time.Now()
			began[f.edit(t)] = at
		}
		for start := time.Now(); time.Since(start) < 1500*time.Millisecond; {
			edit()
		}
		end(1)
		ended := time.Now()
		closed := false
		for ; !closed && time.Since(ended) < 5*time.Second; _, _, closed = stream.state() {
			edit()
		}
		if !closed {
			t.Fatal("the stream is still open")
		}
		text, _, _ := stream.state()
		var last time.Duration
		for title, at := range began {
			if strings.Contains(text, title) {
				last = max(last, at.Sub(ended))
			}
		}
		t.Logf("%d changes; the stream ended after %v; the last change it sent began %v after the sign-out", len(began), time.Since(ended), last)
		if last > streamCredentialAge {
			t.Errorf("a change that began %v after the sign-out was sent", last)
		}
	})
	t.Run("idle", func(t *testing.T) {
		client, end := signOut(f, t)
		stream := f.open(t, client, f.peers.first.URL, "", "")
		end(1)
		ended := time.Now()
		for closed := false; !closed; _, _, closed = stream.state() {
			if time.Since(ended) > streamCredentialSweep+streamCredentialReadTimeout {
				t.Fatal("the idle stream is still open")
			}
			time.Sleep(5 * time.Millisecond)
		}
		t.Logf("the idle stream ended after %v", time.Since(ended))
	})
}

func TestForcedSignInCommitReply(t *testing.T) {
	f := newStreamCredentialFixture(t)
	user := f.member(t)
	first := f.open(t, f.signIn(t, user), f.peers.first.URL, "", "")
	second := f.open(t, f.signIn(t, user), f.peers.first.URL, "?sync=2", "")
	repo := f.peers.stores[0]
	link, err := repo.RequestLoginToken(t.Context(), user.Email)
	if err != nil || link == "" {
		t.Fatal("request login link", err)
	}
	body := mustJSON(t, map[string]any{"email": user.Email, "authToken": link, "forceReauth": true})
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/auth/token-login", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	repo.SetWriteCommitForTesting(t, false, nil, func(tx *sql.Tx) error {
		if err := tx.Commit(); err != nil {
			return err
		}
		return context.DeadlineExceeded
	}, false)
	f.peers.servers[0].tokenLogin(w, req)
	if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") != "" || !strings.Contains(w.Body.String(), unconfirmedChangeMessage) || hasSessionCookie(w) {
		t.Errorf("sign-in returned %d, want unconfirmed 503 without retry or session cookie", w.Code)
	}
	streamWait(t, "both previous sessions to close", func() bool {
		_, _, firstClosed := first.state()
		_, _, secondClosed := second.state()
		return firstClosed && secondClosed
	})
}

// An idle stream ends as well, although nothing announced the change.
func TestIdleStreamEndsWithItsCredential(t *testing.T) {
	f := newStreamCredentialFixture(t)
	f.peers.deafen[0]()
	f.peers.servers[0].realtime.credentials.sweepEvery = 100 * time.Millisecond
	for _, ending := range credentialEndings {
		t.Run(ending.name, func(t *testing.T) {
			client, end := ending.start(f, t)
			stream := f.open(t, client, f.peers.first.URL, "", "")
			end(1)
			streamWait(t, "the end of the idle stream", func() bool { _, _, closed := stream.state(); return closed })
		})
	}
}

// Without an answer about the credential nothing is sent, and the client is
// asked to reconnect.
func TestStreamSendsNothingWithoutACredentialAnswer(t *testing.T) {
	f := newStreamCredentialFixture(t)
	var failing atomic.Bool
	f.manualCredentialReads().readContext = func(ctx context.Context) context.Context {
		if !failing.Load() {
			return ctx
		}
		ctx, cancel := context.WithDeadline(ctx, time.Now().Add(-time.Second))
		cancel()
		return ctx
	}
	stream := f.open(t, f.signIn(t, f.member(t)), f.peers.first.URL, "", "")
	failing.Store(true)
	time.Sleep(streamCredentialAge + 100*time.Millisecond)
	title := f.edit(t)
	streamWait(t, "the end of the stream", func() bool { _, _, closed := stream.state(); return closed })
	if text, _, _ := stream.state(); strings.Contains(text, title) || !strings.Contains(text, "retry: ") {
		t.Errorf("without an answer: %.900s", text)
	}
	failing.Store(false)
	streamWait(t, "the administrator's change on a new stream", func() bool {
		next := f.open(t, f.admin, f.peers.first.URL, "", "")
		title := f.edit(t)
		streamWait(t, "the change", func() bool { text, _, _ := next.state(); return strings.Contains(text, title) })
		return true
	})
}

func TestStreamViewerRetriesUnsavedKey(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &streamCredentialFixture{workspace: "test"}
		f.host = &httptest.Server{URL: "http://example.test"}
		calls, start := 0, time.Now()
		f.admin = &http.Client{Transport: chatTestTransport(func(r *http.Request) (*http.Response, error) {
			defer r.Body.Close()
			calls++
			if calls <= 5 {
				w := httptest.NewRecorder()
				w.Header().Set("Retry-After", "2")
				writeError(w, http.StatusServiceUnavailable, writeLockBusyMessage)
				return w.Result(), nil
			}
			return chatTestResponse(http.StatusCreated, `{"secret":"viewer"}`), nil
		})}
		f.viewers(t, f.host, 1)
		if calls != 6 || time.Since(start) != 10*time.Second {
			t.Fatalf("key setup took %d calls and %v", calls, time.Since(start))
		}
	})
}

// viewers are clients of host, every other one with a key.
func (f *streamCredentialFixture) viewers(t *testing.T, host *httptest.Server, count int) []*http.Client {
	t.Helper()
	clients := []*http.Client{}
	for i := range count {
		client := &http.Client{}
		if i%2 == 0 {
			input := map[string]any{"name": fmt.Sprintf("Stream viewer %d", time.Now().UnixNano()), "scopes": []string{"read"}}
			key := setupCreate[struct{ Secret string }](t, f.admin, f.host.URL+"/api/api-keys", input, f.workspace)
			client.Transport = bearerTransport{key.Secret, http.DefaultTransport}
		} else {
			client = f.signIn(t, f.member(t))
			from, _ := url.Parse(f.peers.first.URL)
			to, _ := url.Parse(host.URL)
			client.Jar.SetCookies(to, client.Jar.Cookies(from))
		}
		clients = append(clients, client)
	}
	return clients
}

// A sign-out during a read that has already seen the session marks its answer
// as outdated: the frame that waits for that read is judged by the next one.
func TestStreamWaiterTakesNoAnswerOlderThanASignOut(t *testing.T) {
	f := newStreamCredentialFixture(t)
	credentials := f.manualCredentialReads()
	var armed atomic.Bool
	reached, release := make(chan struct{}), make(chan struct{})
	credentials.readContext = func(ctx context.Context) context.Context {
		return store.WithSQLStatementObserver(ctx, func(statement string) {
			// The read asks for the sessions first and for the keys afterwards.
			if strings.Contains(statement, "api_key_lookup") && armed.CompareAndSwap(true, false) {
				close(reached)
				<-release
			}
		})
	}
	client, signOut := credentialEndings[0].start(f, t)
	stream := f.open(t, client, f.peers.first.URL, "", "")
	f.open(t, &http.Client{Transport: bearerTransport{scaleKey(t, f.scalePlatformFixture, []string{"read"}, nil), http.DefaultTransport}}, f.peers.first.URL, "", "")
	time.Sleep(streamCredentialAge + 100*time.Millisecond)
	armed.Store(true)
	title := f.edit(t)
	select {
	case <-reached:
	case <-time.After(5 * time.Second):
		t.Fatal("no read of the keys")
	}
	signOut(0)
	streamWait(t, "the request for another read", func() bool {
		credentials.mu.Lock()
		defer credentials.mu.Unlock()
		return credentials.again
	})
	close(release)
	streamWait(t, "the end of the stream", func() bool { _, _, closed := stream.state(); return closed })
	if text, _, _ := stream.state(); strings.Contains(text, title) {
		t.Errorf("sent on the answer from before the sign-out: %.900s", text)
	}
}

func waitForStreamReads(t *testing.T, credentials *streamCredentials, count uint64) {
	t.Helper()
	credentials.mu.Lock()
	target := credentials.reads + count
	credentials.mu.Unlock()
	streamWait(t, "credential reads", func() bool {
		credentials.mu.Lock()
		defer credentials.mu.Unlock()
		return credentials.reads > target || credentials.reads == target && credentials.read == nil
	})
}

// The token of an application follows the application's own workspace, whose
// epoch this stream does not watch, so each read looks at the token again.
func TestStreamReadsApplicationTokensEachTime(t *testing.T) {
	for _, kind := range []string{"key", "application token"} {
		t.Run(kind, func(t *testing.T) {
			f := newStreamCredentialFixture(t)
			credentials := &f.peers.servers[0].realtime.credentials
			credentials.sweepEvery = 50 * time.Millisecond
			var lookups atomic.Int64
			credentials.readContext = func(ctx context.Context) context.Context {
				return store.WithSQLStatementObserver(ctx, func(statement string) {
					if strings.Contains(statement, "api_key_lookup") {
						lookups.Add(1)
					}
				})
			}
			secret := ""
			if kind == "key" {
				secret = scaleKey(t, f.scalePlatformFixture, []string{"read"}, nil)
			} else {
				app := authRequest[domain.OAuthApplication](t, f.admin, http.MethodPost, f.peers.first.URL+"/api/oauth-applications", map[string]any{"name": "Reader", "scopes": domain.ApplicationScopes()}, f.workspace, http.StatusCreated)
				secret = authRequest[struct {
					Token string `json:"access_token"`
				}](t, f.admin, http.MethodPost, f.peers.first.URL+"/api/oauth-applications/"+app.ID+"/developer-token", map[string]any{"actor": "app", "scopes": []string{"read"}}, f.workspace, http.StatusOK).Token
			}
			stream := f.open(t, &http.Client{Transport: bearerTransport{secret, http.DefaultTransport}}, f.peers.first.URL, "", "")
			streamWait(t, "the first read", func() bool { return lookups.Load() > 0 })
			waitForStreamReads(t, credentials, 6)
			before := lookups.Load()
			waitForStreamReads(t, credentials, 10)
			if again := lookups.Load() > before; again != (kind != "key") {
				t.Errorf("%d further reads of the %s under the same epoch", lookups.Load()-before, kind)
			}
			if _, _, closed := stream.state(); closed {
				t.Error("the stream has ended")
			}
		})
	}
}

// When no credential can be read for a while, the streams that have something
// to send end together. The server takes all of them back at the same moment,
// and nobody misses the change.
func TestStreamsReturnTogetherAfterAnOutage(t *testing.T) {
	const viewers, streamsEach = 10, 5
	f := newStreamCredentialFixture(t)
	var failing atomic.Bool
	var statements atomic.Int64
	f.peers.servers[0].realtime.credentials.readContext = func(ctx context.Context) context.Context {
		if !failing.Load() {
			return ctx
		}
		ctx, cancel := context.WithDeadline(ctx, time.Now().Add(-time.Second))
		cancel()
		return ctx
	}
	host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.peers.first.Config.Handler.ServeHTTP(w, r.WithContext(store.WithSQLStatementObserver(r.Context(), func(string) { statements.Add(1) })))
	}))
	t.Cleanup(host.Close)
	clients, streams := []*http.Client{}, []*credentialStream{}
	for _, client := range f.viewers(t, host, viewers) {
		for range streamsEach {
			clients = append(clients, client)
			streams = append(streams, f.open(t, client, host.URL, "", ""))
		}
	}
	head, err := f.peers.stores[0].WorkspaceChangeHead(t.Context(), f.workspace)
	if err != nil {
		t.Fatal(err)
	}
	failing.Store(true)
	time.Sleep(streamCredentialAge + 100*time.Millisecond)
	title := f.edit(t)
	for _, stream := range streams {
		streamWait(t, "the end of every stream", func() bool { _, _, closed := stream.state(); return closed })
		if text, _, _ := stream.state(); strings.Contains(text, title) {
			t.Fatal("sent without an answer about the credential")
		}
	}
	failing.Store(false)
	statements.Store(0)
	began := time.Now()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	var refused, returned atomic.Int64
	var slowest atomic.Int64
	var waiting sync.WaitGroup
	for _, client := range clients {
		waiting.Go(func() {
			for ctx.Err() == nil {
				r, _ := http.NewRequestWithContext(ctx, http.MethodGet, host.URL+"/api/realtime/events", nil)
				r.Header.Set("X-Workspace-Key", f.workspace)
				r.Header.Set("Last-Event-ID", fmt.Sprint(head))
				response, err := client.Do(r)
				if err != nil {
					return
				}
				if response.StatusCode != http.StatusOK {
					response.Body.Close()
					refused.Add(1)
					time.Sleep(500 * time.Millisecond)
					continue
				}
				lines := bufio.NewScanner(response.Body)
				lines.Buffer(make([]byte, 1<<20), 1<<22)
				for lines.Scan() {
					if strings.Contains(lines.Text(), title) {
						returned.Add(1)
						for took := int64(time.Since(began)); ; {
							if last := slowest.Load(); took <= last || slowest.CompareAndSwap(last, took) {
								break
							}
						}
						break
					}
				}
				response.Body.Close()
				return
			}
		})
	}
	waiting.Wait()
	t.Logf("%d of %d streams returned with the change, the last after %v; %d refusals; %d statements", returned.Load(), len(clients), time.Duration(slowest.Load()), refused.Load(), statements.Load())
	if returned.Load() != int64(len(clients)) || refused.Load() != 0 {
		t.Errorf("%d of %d streams returned, %d refusals", returned.Load(), len(clients), refused.Load())
	}
}

// The credential reads of a server follow the seconds in which it sends
// something, whatever the number of streams and events.
func TestStreamCredentialReadsAreShared(t *testing.T) {
	const viewers, streamsEach, busy = 10, 5, 4 * time.Second
	f := newStreamCredentialFixture(t)
	var shared, delivery atomic.Int64
	f.peers.servers[0].realtime.credentials.readContext = func(ctx context.Context) context.Context {
		return store.WithSQLStatementObserver(ctx, func(string) { shared.Add(1) })
	}
	host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.peers.first.Config.Handler.ServeHTTP(w, r.WithContext(store.WithSQLStatementObserver(r.Context(), func(string) { delivery.Add(1) })))
	}))
	t.Cleanup(host.Close)
	streams := []*credentialStream{}
	for _, client := range f.viewers(t, host, viewers) {
		for range streamsEach {
			streams = append(streams, f.open(t, client, host.URL, "", ""))
		}
	}
	edit := func() {
		title := f.edit(t)
		for _, stream := range streams {
			streamWait(t, "the change on every stream", func() bool { text, _, _ := stream.state(); return strings.Contains(text, title) })
		}
	}
	time.Sleep(streamCredentialAge + 100*time.Millisecond)
	edit()
	reads := func() uint64 {
		credentials := &f.peers.servers[0].realtime.credentials
		credentials.mu.Lock()
		defer credentials.mu.Unlock()
		return credentials.reads
	}
	report := func(phase string, events int, began time.Time, readsBefore uint64) uint64 {
		took := time.Since(began)
		perMinute := func(n int64) float64 { return float64(n) / took.Minutes() }
		t.Logf("%s: %d streams, %d events in %.1f s: %d reads; statements per minute: delivery %.0f, credentials %.0f", phase, len(streams), events, took.Seconds(), reads()-readsBefore, perMinute(delivery.Load()), perMinute(shared.Load()))
		return reads() - readsBefore
	}
	time.Sleep(200 * time.Millisecond)
	shared.Store(0)
	delivery.Store(0)
	began, before := time.Now(), reads()
	time.Sleep(busy)
	if n := report("idle", 0, began, before); n > 1 {
		t.Errorf("%d credential reads while nothing was sent", n)
	}
	shared.Store(0)
	delivery.Store(0)
	began, before = time.Now(), reads()
	events := 0
	for ; time.Since(began) < busy; events++ {
		edit()
	}
	// One more for the sweep, and one that began just before the first second.
	if n, most := report("busy", events, began, before), uint64(time.Since(began)/streamCredentialAge)+2; n > most {
		t.Errorf("%d credential reads for %d events on %d streams, want at most %d", n, events, len(streams), most)
	}
}
