package main

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/coordination"
	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"

	"github.com/alicebob/miniredis/v2"
	"github.com/coder/websocket"
)

// Every name and text the member must lose holds this word.
const revokedMarker = "Nightjar"

// movedMarker is in the project of the open team, which a member who only
// loses the hidden team keeps.
const movedMarker = "Kestrel"

// revocationPeers runs two servers on one database. A workspace refresh of
// the reader stops after each image it built, before the version is compared
// for the installation: beforeInstall then runs with that attempt's number.
type revocationPeers struct {
	scalePlatformFixture
	writerURL, readerURL string
	reader               *server
	config               store.DatabaseConfig
	workspace            string
	builds               atomic.Int64
	beforeInstall        atomic.Pointer[func(int)]
}

func newRevocationPeers(t *testing.T, mode string, listening bool) *revocationPeers {
	t.Helper()
	t.Setenv("FLOW_DEV_AUTH_TOKENS", "true")
	t.Setenv("FLOW_RECORD_PEER_SYNC", mode)
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	redis, prefix, uploads := miniredis.RunT(t).Addr(), idgen.New("revocation"), t.TempDir()
	p := &revocationPeers{config: config}
	observe := func(query string) {
		// The comparison that decides an installation reads the journal
		// generation with the metadata version.
		if !strings.Contains(query, "COALESCE((SELECT generation FROM record_journal_mode WHERE id=1 AND enabled=1 AND capturing=1)") {
			return
		}
		hook := p.beforeInstall.Load()
		if hook != nil && insideWorkspaceReload() {
			(*hook)(int(p.builds.Add(1)))
		}
	}
	var services [2]*server
	var hosts [2]*httptest.Server
	for i := range 2 {
		repo := openScaleServerTestStore(t, config)
		coordinator, err := coordination.Open(t.Context(), coordination.Config{
			Mode: "standalone", Addrs: []string{redis}, Prefix: prefix, ConnectTimeout: time.Second, LockTTL: 5 * time.Second, LockWait: 5 * time.Second,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = coordinator.Close() })
		repo.SetWorkspaceCoordinator(coordinator)
		listen, deafen := context.WithCancel(context.Background())
		t.Cleanup(deafen)
		services[i] = &server{store: repo, coordinator: coordinator, uploadPath: uploads, coordinationContext: listen}
		if i == 1 {
			// Requests, the shared refresh and the event listener each start
			// reloads with their own context.
			services[i].coordinationContext = store.WithSQLStatementObserver(listen, observe)
			services[i].reloadWorkspaceFn = func(ctx context.Context, workspace string) error {
				return repo.ReloadWorkspace(store.WithSQLStatementObserver(ctx, observe), workspace)
			}
			background := services[i].backgroundWork()
			background.ctx = store.WithSQLStatementObserver(background.ctx, observe)
		}
		hosts[i] = httptest.NewServer(newTestHandler(t, services[i]))
		t.Cleanup(hosts[i].Close)
		if i == 1 && !listening {
			// The reader learns of changes only from its requests, so the
			// request under test runs the refresh.
			deafen()
			time.Sleep(50 * time.Millisecond)
		}
	}
	p.scalePlatformFixture = scaleCreateFixture(t, services[0].store, services[0], hosts[0])
	p.writerURL, p.readerURL, p.reader = hosts[0].URL, hosts[1].URL, services[1]
	p.workspace = p.data.Workspace.URLKey
	return p
}

func insideWorkspaceReload() bool {
	var callers [48]uintptr
	frames := runtime.CallersFrames(callers[:runtime.Callers(2, callers[:])])
	for {
		frame, more := frames.Next()
		if strings.HasSuffix(frame.Function, ").ReloadWorkspace") {
			return true
		}
		if !more {
			return false
		}
	}
}

// seed creates what a member of the team "seed-hidden" can read, and a
// project of the open team that the member loses when it moves to the private
// team "seed-closed".
func (p *revocationPeers) seed(t *testing.T) (*http.Client, domain.User) {
	t.Helper()
	err := p.service.store.MutateWorkspace(workspaceFixtureContext(store.ContextWithActor(t.Context(), p.data.Viewer)), p.workspace, "test.revocation_seed", "", nil, func(data *domain.Bootstrap) error {
		now := time.Now().UTC()
		for _, team := range []domain.Team{{ID: "seed-open", Key: "SDO", Name: "Open"}, {ID: "seed-hidden", Key: "SDH", Name: revokedMarker + " team", Private: true}, {ID: "seed-closed", Key: "SDC", Name: "Closed", Private: true}} {
			access := "public"
			if team.Private {
				access = "private"
			}
			data.Teams = append(data.Teams, team)
			data.TeamSettings[team.ID] = domain.TeamSettings{TeamID: team.ID, Access: access, IssueSharingEnabled: true}
		}
		state := domain.WorkflowState{ID: "seed-state", Name: "Todo", Type: "unstarted"}
		data.States = append(data.States, state)
		data.Labels = append(data.Labels, domain.IssueLabel{ID: "seed-label", Name: revokedMarker + " label", Scope: "seed-hidden"})
		if data.ProjectUpdates == nil {
			data.ProjectUpdates = map[string][]domain.ProjectUpdate{}
		}
		for _, item := range []struct{ id, team, marker string }{{"seed-project", "seed-hidden", revokedMarker}, {"seed-moved", "seed-open", movedMarker}} {
			data.Projects = append(data.Projects, domain.Project{ID: item.id, Name: item.marker + " " + item.id, SlugID: item.id, TeamIDs: []string{item.team}})
			data.ProjectUpdates[item.id] = []domain.ProjectUpdate{{ID: item.id + "-update", ProjectID: item.id, Body: item.marker + " update", User: data.Viewer, CreatedAt: now}}
		}
		data.Cycles = append(data.Cycles, domain.Cycle{ID: "seed-cycle", TeamID: "seed-hidden", Name: revokedMarker + " cycle", Status: "active", StartsAt: now.Add(-time.Hour), EndsAt: now.Add(240 * time.Hour)})
		data.Issues = append(data.Issues,
			domain.Issue{ID: "seed-issue", Identifier: "SDH-1", Number: 1, Title: revokedMarker + " issue", Team: data.Teams[len(data.Teams)-2], State: state, Creator: data.Viewer, CreatedAt: now, UpdatedAt: now},
			domain.Issue{ID: "seed-public", Identifier: "SDO-1", Number: 1, Title: "Public issue", Team: data.Teams[len(data.Teams)-3], State: state, Creator: data.Viewer, CreatedAt: now, UpdatedAt: now},
		)
		data.Documents = append(data.Documents,
			domain.Document{ID: "seed-document", SlugID: "seed-document", Title: revokedMarker + " document", Content: revokedMarker, Creator: data.Viewer, TeamIDs: []string{"seed-hidden"},
				Permissions: []domain.DocumentPermission{{SubjectType: "team", SubjectID: "seed-hidden", Role: "editor"}}, CreatedAt: now, UpdatedAt: now})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, team := range []string{"seed-open", "seed-hidden", "seed-closed"} {
		if err := p.service.store.SetTeamMembership(t.Context(), p.data.Workspace.ID, team, p.data.Viewer.ID, "member", true); err != nil {
			t.Fatal(err)
		}
	}
	return resourceAccessScaleJoin(t, p.scalePlatformFixture, "Revoked reader", idgen.New("revoked-reader")+"@example.com", "member", "seed-open", "seed-hidden")
}

type revocationRequest struct {
	kind, method, path string
	body               any
	// list answers 200 without the revoked records.
	list bool
	// token sends the member's personal key instead of the session.
	token bool
	// marker is in what the member loses; revokedMarker when empty.
	marker string
}

func (q revocationRequest) shows(a revocationAnswer) bool {
	return bytes.Contains(a.body, []byte(cmp.Or(q.marker, revokedMarker)))
}

func revocationReads(kind string, list bool, paths ...string) (requests []revocationRequest) {
	for _, path := range paths {
		requests = append(requests, revocationRequest{kind: kind, method: http.MethodGet, path: path, list: list})
	}
	return requests
}

func revocationToolCall(name string, args map[string]any) revocationRequest {
	return revocationRequest{kind: "tool", method: http.MethodPost, path: "/mcp", token: true, list: true,
		body: map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": name, "arguments": args}}}
}

func teamRevocationRequests() []revocationRequest {
	const issue, project, document, team = "/api/issue-records/seed-issue", "/api/projects/seed-project", "/api/documents/seed-document", "/api/teams/seed-hidden"
	requests := revocationReads("snapshot", false, issue, issue+"/history", document, project+"/progress-history")
	requests = append(requests, revocationReads("snapshot", true, "/api/issue-records?limit=50", "/api/projects", "/api/documents", "/api/teams")...)
	// The answer repeats the member's own search word, so look for the word
	// inside a title.
	requests = append(requests, revocationRequest{kind: "snapshot", method: http.MethodGet, path: "/api/search?q=" + revokedMarker, list: true, marker: revokedMarker + " "})
	requests = append(requests, revocationReads("installed", false,
		issue+"/context", issue+"/permissions", issue+"/comment-actions", "/api/comments?issueId=seed-issue",
		project, project+"/updates", project+"/history", project+"/relations", "/api/comments?projectId=seed-project",
		document+"/history", document+"/comments", document+"/access", document+"/permissions",
		"/api/cycles/seed-cycle", team, team+"/labels", team+"/members", team+"/settings", team+"/resources")...)
	requests = append(requests, revocationReads("installed", true, "/api/bootstrap", "/api/issues", "/api/issue-records/bootstrap", "/api/projects?first=50", "/api/documents?first=50", "/api/cycles", "/api/pulse/feed")...)
	for _, path := range []string{issue, project, document} {
		requests = append(requests, revocationRequest{kind: "key", method: http.MethodGet, path: path, token: true})
	}
	requests = append(requests, revocationToolCall("get_issue", map[string]any{"id": "SDH-1"}), revocationToolCall("get_project", map[string]any{"query": "seed-project"}), revocationToolCall("list_teams", map[string]any{}))
	return append(requests,
		revocationRequest{kind: "write", method: http.MethodPatch, path: issue, body: map[string]any{"title": revokedMarker + " issue"}},
		revocationRequest{kind: "write", method: http.MethodPost, path: issue + "/comments", body: map[string]any{"body": "After"}},
		revocationRequest{kind: "write", method: http.MethodPost, path: "/api/issues", body: map[string]any{"title": revokedMarker + " new", "teamId": "seed-hidden"}},
		revocationRequest{kind: "write", method: http.MethodPatch, path: project, body: map[string]any{"name": revokedMarker + " seed-project"}},
		revocationRequest{kind: "write", method: http.MethodPost, path: project + "/updates", body: map[string]any{"body": revokedMarker + " update"}},
		revocationRequest{kind: "write", method: http.MethodPatch, path: document, body: map[string]any{"title": revokedMarker + " document"}},
		revocationRequest{kind: "write", method: http.MethodPatch, path: "/api/cycles/seed-cycle", body: map[string]any{"description": "After"}},
	)
}

func projectRevocationRequests() []revocationRequest {
	const project = "/api/projects/seed-moved"
	requests := revocationReads("snapshot", false, project+"/progress-history")
	requests = append(requests, revocationReads("snapshot", true, "/api/projects")...)
	requests = append(requests, revocationReads("installed", false, project, project+"/updates", project+"/history", project+"/relations", "/api/comments?projectId=seed-moved")...)
	requests = append(requests, revocationRequest{kind: "key", method: http.MethodGet, path: project, token: true}, revocationToolCall("get_project", map[string]any{"query": "seed-moved"}))
	requests = append(requests,
		revocationRequest{kind: "write", method: http.MethodPatch, path: project, body: map[string]any{"name": movedMarker + " seed-moved"}},
		revocationRequest{kind: "write", method: http.MethodPost, path: project + "/updates", body: map[string]any{"body": movedMarker + " update"}},
	)
	for i := range requests {
		// The member keeps the project of the other team.
		requests[i].marker = movedMarker
	}
	return requests
}

type revocationAnswer struct {
	status int
	body   []byte
}

func (p *revocationPeers) send(t *testing.T, client *http.Client, token, base string, q revocationRequest) revocationAnswer {
	var body io.Reader
	if q.body != nil {
		raw, _ := json.Marshal(q.body)
		body = bytes.NewReader(raw)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	r, err := http.NewRequestWithContext(ctx, q.method, base+q.path, body)
	if err != nil {
		t.Error(err)
		return revocationAnswer{}
	}
	r.Header.Set("X-Workspace-Key", p.workspace)
	r.Header.Set("Content-Type", "application/json")
	if q.token {
		r.Header.Set("Accept", "application/json, text/event-stream")
		r.Header.Set("Authorization", "Bearer "+token)
		client = &http.Client{}
	}
	response, err := client.Do(r)
	if err != nil {
		t.Errorf("%s %s: %v", q.method, q.path, err)
		return revocationAnswer{}
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(response.Body)
	if err != nil {
		t.Errorf("%s %s: %v", q.method, q.path, err)
	}
	return revocationAnswer{response.StatusCode, raw}
}

// served reports that the answer let the member use what was revoked.
func (q revocationRequest) served(a revocationAnswer) bool {
	return q.shows(a) || a.status < 300 && !q.list
}

func (q revocationRequest) refused(a revocationAnswer, everything bool) bool {
	switch a.status {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound:
		return !q.shows(a)
	case http.StatusOK:
		return q.list && !q.served(a) && (!everything || q.kind == "tool" && bytes.Contains(a.body, []byte("rror")))
	}
	return false
}

type revocationCase struct {
	name string
	// everything is lost, not only the records of one team or project.
	everything bool
	requests   func() []revocationRequest
	revoke     func(*testing.T, *revocationPeers, domain.User) int
}

func (p *revocationPeers) adminStatus(t *testing.T, method, path string, body any) int {
	return authRequestStatus(t, p.admin, method, p.writerURL+path, body, p.workspace)
}

var revocationCases = []revocationCase{
	{name: "team membership removed", requests: teamRevocationRequests, revoke: func(t *testing.T, p *revocationPeers, member domain.User) int {
		return p.adminStatus(t, http.MethodPut, "/api/workspaces/"+p.workspace+"/teams/seed-hidden/members/"+member.ID, map[string]any{"member": false, "role": "member"})
	}},
	{name: "member suspended", everything: true, requests: teamRevocationRequests, revoke: func(t *testing.T, p *revocationPeers, member domain.User) int {
		return p.adminStatus(t, http.MethodPost, "/api/workspaces/"+p.workspace+"/members/"+member.ID+"/suspend", nil)
	}},
	{name: "project made private", requests: projectRevocationRequests, revoke: func(t *testing.T, p *revocationPeers, _ domain.User) int {
		return p.adminStatus(t, http.MethodPatch, "/api/projects/seed-moved", map[string]any{"teamIds": []string{"seed-closed"}})
	}},
}

// revokeInLastBuild makes every attempt of one refresh meet a change of the
// other server. The change during the last attempt is the revocation; started
// runs right after its commit, before the attempt can install its older image.
func (p *revocationPeers) revokeInLastBuild(t *testing.T, tc revocationCase, member domain.User, trigger, started func()) {
	t.Helper()
	const last = 3
	change := func(n int) {
		if status := p.adminStatus(t, http.MethodPost, "/api/labels", map[string]any{"name": fmt.Sprintf("Steady %d", n), "color": "#5e6ad2"}); status != http.StatusCreated {
			t.Errorf("change %d: %d", n, status)
		}
	}
	var active, revoked atomic.Bool
	hook := func(n int) {
		// Another refresh of this server can compare at the same time.
		if n > last || !active.CompareAndSwap(false, true) {
			return
		}
		defer active.Store(false)
		if n < last {
			change(n)
			return
		}
		if status := tc.revoke(t, p, member); status >= 300 {
			t.Errorf("revocation: %d", status)
		}
		revoked.Store(true)
		started()
	}
	p.builds.Store(0)
	p.beforeInstall.Store(&hook)
	change(1000)
	for deadline := time.Now().Add(20 * time.Second); !revoked.Load() && time.Now().Before(deadline); {
		trigger()
	}
	if !revoked.Load() {
		t.Fatalf("no refresh reached its last attempt after %d builds", p.builds.Load())
	}
}

// Another server commits a revocation while the last attempt of a refresh is
// already built. That image still grants the access. Requests that start after
// the commit never use it, whether they join the refresh or follow it.
func TestRevocationDuringLastRefreshBuild(t *testing.T) {
	for _, mode := range []string{"off", "on"} {
		for _, tc := range revocationCases {
			t.Run("peer sync "+mode+"/"+tc.name, func(t *testing.T) {
				p := newRevocationPeers(t, mode, false)
				client, member := p.seed(t)
				token := authRequest[struct{ Secret string }](t, client, http.MethodPost, p.writerURL+"/api/api-keys", map[string]any{"name": "Revoked key", "scopes": []string{"read", "write"}}, p.workspace, http.StatusCreated).Secret
				requests := tc.requests()
				for _, q := range requests {
					a := p.send(t, client, token, p.readerURL, q)
					if a.status >= 300 || q.list && !q.shows(a) {
						t.Errorf("before: %s %s %s: %d: %.300s", q.kind, q.method, q.path, a.status, a.body)
					}
				}
				if t.Failed() {
					t.FailNow()
				}
				var joined sync.WaitGroup
				during := make([]revocationAnswer, len(requests))
				p.revokeInLastBuild(t, tc, member, func() {
					p.send(t, client, token, p.readerURL, revocationRequest{method: http.MethodGet, path: "/api/projects/seed-moved/relations"})
				}, func() {
					for i, q := range requests {
						joined.Go(func() { during[i] = p.send(t, client, token, p.readerURL, q) })
					}
					// Let them reach the refresh that is still running.
					time.Sleep(200 * time.Millisecond)
				})
				joined.Wait()
				counts := map[int]int{}
				for i, q := range requests {
					counts[during[i].status]++
					if q.served(during[i]) || during[i].status == 0 {
						t.Errorf("started during the build: %s %s %s: %d: %.300s", q.kind, q.method, q.path, during[i].status, during[i].body)
					}
				}
				t.Logf("%d builds; statuses during the last one: %v", p.builds.Load(), counts)
				for _, q := range requests {
					if a := p.send(t, client, token, p.readerURL, q); !q.refused(a, tc.everything) {
						peer := p.send(t, client, token, p.writerURL, q)
						t.Errorf("after: %s %s %s: %d: %.300s\nthe server that wrote the revocation: %d: %.300s", q.kind, q.method, q.path, a.status, a.body, peer.status, peer.body)
					}
				}
			})
		}
	}
}

// Streams and sockets opened before the revocation stop delivering what it
// covers, and a stream opened after it delivers none of it.
func TestRevocationDuringLastRefreshBuildReachesStreams(t *testing.T) {
	for _, mode := range []string{"off", "on"} {
		for _, tc := range revocationCases[:2] {
			t.Run("peer sync "+mode+"/"+tc.name, func(t *testing.T) {
				p := newRevocationPeers(t, mode, true)
				client, member := p.seed(t)
				before, status := p.stream(t, client)
				if status != http.StatusOK {
					t.Fatalf("stream before the revocation: %d", status)
				}
				owner, status := p.stream(t, p.admin)
				if status != http.StatusOK {
					t.Fatalf("owner's stream: %d", status)
				}
				socket := p.socket(t, client)
				raw, _ := json.Marshal(map[string]string{"type": "document.join", "documentId": "seed-document"})
				writeSocket(t, socket, websocket.MessageText, raw)
				_, message := readSocketMessage(t, socket)
				if !bytes.Contains(message, []byte("document.sync")) {
					t.Fatalf("join before the revocation: %s", message)
				}

				p.revokeInLastBuild(t, tc, member, func() {
					p.send(t, client, "", p.readerURL, revocationRequest{method: http.MethodGet, path: "/api/projects/seed-moved/relations"})
				}, func() {})
				after, status := p.stream(t, client)
				if tc.everything && status < 300 {
					t.Errorf("a suspended member opened a stream: %d", status)
				}
				if !tc.everything && status != http.StatusOK {
					t.Errorf("stream after the revocation: %d", status)
				}
				expectDocumentRevoked(t, socket, "seed-document")

				const hidden, visible = revokedMarker + " after", "Visible after"
				if status := p.adminStatus(t, http.MethodPatch, "/api/issue-records/seed-issue", map[string]any{"title": hidden}); status != http.StatusOK {
					t.Fatalf("change after the revocation: %d", status)
				}
				if status := p.adminStatus(t, http.MethodPatch, "/api/issue-records/seed-public", map[string]any{"title": visible}); status != http.StatusOK {
					t.Fatalf("public change: %d", status)
				}
				if !owner.waitFor(hidden, 10*time.Second) {
					t.Fatal("the owner's stream never carried the change")
				}
				if !tc.everything && (!before.waitFor(visible, 10*time.Second) || !after.waitFor(visible, 10*time.Second)) {
					t.Error("the member's streams stopped for records the member still has")
				}
				if tc.everything {
					time.Sleep(500 * time.Millisecond)
				}
				for name, stream := range map[string]*revocationStream{"before": before, "after": after} {
					if text := stream.text(); strings.Contains(text, hidden) {
						t.Errorf("the stream opened %s the revocation delivered the change: %.300s", name, text)
					}
				}
			})
		}
	}
}

type revocationStream struct {
	mu   sync.Mutex
	read strings.Builder
}

func (s *revocationStream) text() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.read.String()
}

func (s *revocationStream) waitFor(text string, wait time.Duration) bool {
	for deadline := time.Now().Add(wait); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if strings.Contains(s.text(), text) {
			return true
		}
	}
	return false
}

func (p *revocationPeers) stream(t *testing.T, client *http.Client) (*revocationStream, int) {
	t.Helper()
	r, err := http.NewRequestWithContext(t.Context(), http.MethodGet, p.readerURL+"/api/realtime/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("X-Workspace-Key", p.workspace)
	response, err := client.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	stream := &revocationStream{}
	t.Cleanup(func() { response.Body.Close() })
	if response.StatusCode == http.StatusOK {
		go func() {
			lines := bufio.NewScanner(response.Body)
			lines.Buffer(make([]byte, 1<<20), 1<<20)
			for lines.Scan() {
				stream.mu.Lock()
				stream.read.WriteString(lines.Text() + "\n")
				stream.mu.Unlock()
			}
		}()
	}
	return stream, response.StatusCode
}

func (p *revocationPeers) socket(t *testing.T, client *http.Client) *websocket.Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	url := strings.Replace(p.readerURL, "http://", "ws://", 1) + "/api/realtime/socket?workspace=" + p.workspace + "&clientId=revoked-socket"
	socket, _, err := websocket.Dial(ctx, url, &websocket.DialOptions{HTTPClient: client})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { socket.CloseNow() })
	return socket
}
