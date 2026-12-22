package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

// scopeStream keeps every frame of one viewer's realtime stream as it was sent.
type scopeStream struct {
	mu     sync.Mutex
	frames []string
	closed bool
}

func (s *scopeStream) all() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.frames)
}

func (s *scopeStream) ended() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

func (s *scopeStream) names(value string) bool {
	return slices.ContainsFunc(s.all(), func(frame string) bool { return strings.Contains(frame, value) })
}

// waitFor waits until the stream names value and shows what it got otherwise.
func (s *scopeStream) waitFor(t *testing.T, value string) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !s.names(value); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			frames := s.all()
			for i := range frames {
				frames[i] = fmt.Sprintf("%.600s", frames[i])
			}
			t.Fatalf("%s did not arrive (stream ended=%v):\n%s", value, s.ended(), strings.Join(frames, "\n"))
		}
	}
}

// cursor is the change cursor of the stream's first frame.
func (s *scopeStream) cursor(t *testing.T) string {
	t.Helper()
	var event struct {
		Payload struct{ Cursor any }
	}
	if err := json.Unmarshal([]byte(s.all()[0]), &event); err != nil || event.Payload.Cursor == nil {
		t.Fatalf("no cursor: %v", err)
	}
	return fmt.Sprint(event.Payload.Cursor)
}

func openScopeStream(t *testing.T, client *http.Client, base, workspace, query, since string) *scopeStream {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	r, _ := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/realtime/events"+query, nil)
	r.Header.Set("X-Workspace-Key", workspace)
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
	stream := &scopeStream{}
	go func() {
		defer response.Body.Close()
		scanner := bufio.NewScanner(response.Body)
		scanner.Buffer(make([]byte, 1<<20), 1<<22)
		for scanner.Scan() {
			if frame, ok := strings.CutPrefix(scanner.Text(), "data: "); ok && frame != "{}" {
				stream.mu.Lock()
				stream.frames = append(stream.frames, frame)
				stream.mu.Unlock()
			}
		}
		stream.mu.Lock()
		stream.closed = true
		stream.mu.Unlock()
	}()
	scopeWait(t, "the first frame", func() bool { return len(stream.all()) > 0 })
	return stream
}

func scopeWait(t *testing.T, what string, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !done(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%s did not arrive", what)
		}
	}
}

// changeSeqs lists the change numbers that a summary stream has sent. Its
// frames may name only the kind of record that changed.
func (s *scopeStream) changeSeqs() []int64 {
	found := []int64{}
	for _, frame := range s.all() {
		var event struct {
			Type    string
			Payload struct {
				Transaction struct {
					Seq int64 `json:",string"`
				}
			}
		}
		if json.Unmarshal([]byte(frame), &event) == nil && event.Type == "sync.delta" {
			found = append(found, event.Payload.Transaction.Seq)
		}
	}
	return found
}

// waitForHead waits until a summary stream has sent every change so far.
func (p *policyPeers) waitForHead(t *testing.T, stream *scopeStream) {
	t.Helper()
	head, err := strconv.ParseInt(openScopeStream(t, p.admin, p.url(0), p.workspace, "?sync=2", "").cursor(t), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	scopeWait(t, fmt.Sprintf("change %d", head), func() bool {
		return slices.ContainsFunc(stream.changeSeqs(), func(seq int64) bool { return seq >= head })
	})
}

// scopeLeaks lists "event type: field = what" for each place in the frames
// that holds a hidden value.
func scopeLeaks(frames []string, hidden map[string]string) []string {
	found := []string{}
	for _, frame := range frames {
		var event any
		if json.Unmarshal([]byte(frame), &event) != nil {
			continue
		}
		kind := fmt.Sprint(event.(map[string]any)["type"])
		var walk func(string, any)
		walk = func(path string, value any) {
			switch value := value.(type) {
			case map[string]any:
				for key, item := range value {
					walk(path+"."+key, item)
				}
			case []any:
				for _, item := range value {
					walk(path+"[]", item)
				}
			case string:
				for name, secret := range hidden {
					if strings.Contains(value, secret) {
						found = append(found, kind+": "+strings.TrimPrefix(path, ".")+" = "+name)
					}
				}
			}
		}
		walk("", event)
	}
	slices.Sort(found)
	return slices.Compact(found)
}

// newScopeFixture is the policy workspace with its closing team private.
func newScopeFixture(t *testing.T) *policyPeers {
	t.Helper()
	p := newPolicyPeers(t)
	p.closeTeam(t)
	return p
}

func (p *policyPeers) keyClient(t *testing.T, teams ...string) *http.Client {
	t.Helper()
	return &http.Client{Transport: bearerTransport{scaleKey(t, p.scalePlatformFixture, []string{"read"}, teams), http.DefaultTransport}}
}

func (p *policyPeers) newIssue(t *testing.T, client *http.Client, team, title string, extra map[string]any) domain.Issue {
	t.Helper()
	input := map[string]any{"title": title, "teamId": team}
	for key, value := range extra {
		input[key] = value
	}
	return authRequest[domain.Issue](t, client, http.MethodPost, p.url(0)+"/api/issues", input, p.workspace, http.StatusCreated)
}

// sessionCopy is a client with the same browser session, kept apart from the
// jar that a sign-out clears.
func (p *policyPeers) sessionCopy(t *testing.T, client *http.Client) (*http.Client, string) {
	t.Helper()
	origin, _ := url.Parse(p.url(0))
	jar, _ := cookiejar.New(nil)
	jar.SetCookies(origin, client.Jar.Cookies(origin))
	for _, cookie := range jar.Cookies(origin) {
		if cookie.Name == sessionCookieName {
			return &http.Client{Jar: jar}, cookie.Value
		}
	}
	t.Fatal("no session cookie")
	return nil, ""
}

// A key limited to one team receives nothing about a notification from
// another team, as in the same key's Inbox.
func TestRealtimeNotificationFollowsKeyTeams(t *testing.T) {
	p := newScopeFixture(t)
	author, _ := resourceAccessScaleJoin(t, p.scalePlatformFixture, "Assigner", idgen.New("assigner")+"@example.com", "member", p.home, p.closing)
	limited := p.keyClient(t, p.home)
	stream := openScopeStream(t, limited, p.url(0), p.workspace, "", "")
	session := openScopeStream(t, p.admin, p.url(0), p.workspace, "", "")

	hidden := p.newIssue(t, author, p.closing, "Hidden assignment", nil)
	authRequest[domain.Issue](t, author, http.MethodPatch, p.url(0)+"/api/issues/"+hidden.ID, map[string]any{"assigneeId": p.data.Viewer.ID}, p.workspace, http.StatusOK)
	var notice domain.Notification
	scopeWait(t, "the notification", func() bool {
		page := authRequest[store.NotificationPage](t, p.admin, http.MethodGet, p.url(0)+"/api/notifications", nil, p.workspace, http.StatusOK)
		index := slices.IndexFunc(page.Notifications, func(item domain.Notification) bool { return item.IssueID == hidden.ID })
		if index >= 0 {
			notice = page.Notifications[index]
		}
		return index >= 0
	})
	inbox := authRequest[store.NotificationPage](t, limited, http.MethodGet, p.url(0)+"/api/notifications", nil, p.workspace, http.StatusOK)
	if slices.ContainsFunc(inbox.Notifications, func(item domain.Notification) bool { return item.ID == notice.ID }) {
		t.Fatal("the key's Inbox lists the hidden notification")
	}
	authRequestStatus(t, p.admin, http.MethodPatch, p.url(0)+"/api/notifications/"+notice.ID, map[string]any{"read": true}, p.workspace)
	marker := p.newIssue(t, p.admin, p.home, "Marker", nil)
	stream.waitFor(t, marker.ID)
	session.waitFor(t, marker.ID)
	if !session.names(notice.ID) {
		t.Fatal("no event about the notification was sent at all")
	}
	if leaks := scopeLeaks(stream.all(), map[string]string{"notification id": notice.ID, "hidden issue id": hidden.ID, "hidden issue title": "Hidden assignment", "hidden issue number": hidden.Identifier}); len(leaks) > 0 {
		t.Fatalf("sent to a key without the team:\n%s", strings.Join(leaks, "\n"))
	}
}

// revokeAtFirstFlush signs the session out once the stream has opened and
// before it replays anything.
type revokeAtFirstFlush struct {
	http.ResponseWriter
	once   *sync.Once
	revoke func()
}

func (w revokeAtFirstFlush) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func (w revokeAtFirstFlush) Flush() {
	_ = http.NewResponseController(w.ResponseWriter).Flush()
	w.once.Do(w.revoke)
}

// A signed-out session receives no more changes, on an open stream and in the
// replay of a stream that has just opened.
func TestRealtimeStopsForSignedOutSession(t *testing.T) {
	for _, mode := range []struct{ name, query string }{{"events", ""}, {"summary", "?sync=2"}} {
		for _, replay := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/replay=%v", mode.name, replay), func(t *testing.T) {
				p := newScopeFixture(t)
				repo := p.peers.stores[0]
				client, token := p.sessionCopy(t, p.client)
				issue := p.newIssue(t, p.admin, p.home, "Before", nil)
				watch := openScopeStream(t, p.admin, p.url(0), p.workspace, mode.query, "")
				edit := func() {
					authRequest[domain.Issue](t, p.admin, http.MethodPatch, p.url(0)+"/api/issues/"+issue.ID, map[string]any{"title": "Afterwards"}, p.workspace, http.StatusOK)
				}
				signOut := func() {
					if err := repo.Logout(context.Background(), token); err != nil {
						t.Error(err)
					}
				}
				var stream *scopeStream
				if replay {
					since := watch.cursor(t)
					edit()
					base := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						p.peers.first.Config.Handler.ServeHTTP(revokeAtFirstFlush{w, &sync.Once{}, signOut}, r)
					}))
					t.Cleanup(base.Close)
					stream = openScopeStream(t, client, base.URL, p.workspace, mode.query, since)
				} else {
					stream = openScopeStream(t, client, p.url(0), p.workspace, mode.query, "")
					signOut()
					edit()
				}
				if mode.query == "" {
					watch.waitFor(t, issue.ID)
				} else {
					p.waitForHead(t, watch)
				}
				for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline) && !stream.ended() && !stream.names(issue.ID); {
					time.Sleep(10 * time.Millisecond)
				}
				if status, _ := p.get(t, client, p.url(0)+"/api/projects", "", p.workspace); status != http.StatusUnauthorized {
					t.Fatalf("the session still works: %d", status)
				}
				if leaks := scopeLeaks(stream.all(), map[string]string{"issue id": issue.ID, "new title": "Afterwards"}); len(leaks) > 0 {
					t.Fatalf("sent after sign-out (stream ended=%v):\n%s", stream.ended(), strings.Join(leaks, "\n"))
				}
				if len(stream.all()) > 1 || !stream.ended() {
					t.Fatalf("after sign-out (stream ended=%v):\n%s", stream.ended(), strings.Join(stream.all(), "\n"))
				}
			})
		}
	}
}

// An event names no issue that the viewer cannot read, wherever it is in the
// frame.
func TestRealtimeEventsNameOnlyReadableIssues(t *testing.T) {
	for _, delivery := range []struct {
		name, query string
		alone       bool
	}{{"one stream", "", true}, {"several streams", "", false}, {"summary", "?sync=2", false}} {
		for _, viewer := range []string{"guest", "key"} {
			t.Run(delivery.name+"/"+viewer, func(t *testing.T) {
				p := newScopeFixture(t)
				client := (*http.Client)(nil)
				if viewer == "key" {
					client = p.keyClient(t, p.home)
				} else {
					client, _ = resourceAccessScaleJoin(t, p.scalePlatformFixture, "Guest", idgen.New("guest")+"@example.com", "guest", p.home)
				}
				_, grantee := resourceAccessScaleJoin(t, p.scalePlatformFixture, "Grantee", idgen.New("grantee")+"@example.com", "member", p.home)
				open := p.newIssue(t, p.admin, p.home, "Open", nil)
				secret := p.newIssue(t, p.admin, p.closing, "Secret batch", nil)
				shared := p.newIssue(t, p.admin, p.closing, "Secret shared", nil)
				parent := p.newIssue(t, p.admin, p.closing, "Secret parent", nil)
				child := p.newIssue(t, p.admin, p.home, "Child", map[string]any{"parentId": parent.ID})
				hidden := map[string]string{"batch issue": secret.ID, "shared issue": shared.ID, "parent issue": parent.ID, "hidden title": "Secret "}
				for _, id := range []string{secret.ID, shared.ID, parent.ID} {
					if status, _ := p.get(t, client, p.url(0)+"/api/issues/"+id, "", p.workspace); status == http.StatusOK {
						t.Fatal("the viewer can read a hidden issue")
					}
				}
				stream := openScopeStream(t, client, p.url(0), p.workspace, delivery.query, "")
				if !delivery.alone {
					openScopeStream(t, p.admin, p.url(0), p.workspace, delivery.query, "")
				}
				failures := []string{}
				seen := len(stream.all())
				step := func(name, method, path string, body any, want int) {
					t.Helper()
					if status := authRequestStatus(t, p.admin, method, p.url(0)+path, body, p.workspace); status != want {
						t.Fatalf("%s: %d", name, status)
					}
					marker := p.newIssue(t, p.admin, p.home, "Marker", nil)
					if delivery.query == "" {
						stream.waitFor(t, marker.ID)
					} else {
						p.waitForHead(t, stream)
					}
					frames := stream.all()
					for _, leak := range scopeLeaks(frames[seen:], hidden) {
						failures = append(failures, name+" | "+leak)
					}
					seen = len(frames)
				}
				step("batch of an open and a hidden issue", http.MethodPost, "/api/issues/batch", map[string]any{"issueIds": []string{open.ID, secret.ID}, "update": map[string]any{"priority": 2}}, http.StatusOK)
				step("batch of a hidden issue", http.MethodPost, "/api/issues/batch", map[string]any{"issueIds": []string{secret.ID}, "update": map[string]any{"priority": 3}}, http.StatusOK)
				step("hidden issue shared with someone else", http.MethodPut, "/api/issues/"+shared.ID+"/permissions", map[string]any{"permissions": []map[string]string{{"subjectType": "user", "subjectId": grantee.ID, "role": "viewer"}}}, http.StatusOK)
				step("open issue put under a hidden parent", http.MethodPatch, "/api/issues/"+open.ID, map[string]any{"parentId": parent.ID}, http.StatusOK)
				step("child of a hidden parent edited", http.MethodPatch, "/api/issues/"+child.ID, map[string]any{"priority": 1}, http.StatusOK)
				step("hidden parent deleted", http.MethodDelete, "/api/issues/"+parent.ID, nil, http.StatusNoContent)
				if delivery.query != "" {
					t.Logf("summary frames:\n%s", strings.Join(stream.all(), "\n"))
				}
				if len(failures) > 0 {
					t.Fatalf("sent to a viewer without access:\n%s", strings.Join(failures, "\n"))
				}
			})
		}
	}
}

// A project or initiative event shows a credential no more than the same
// credential's detail answer.
func TestRealtimeEntitiesMatchCredentialDetail(t *testing.T) {
	for _, alone := range []bool{true, false} {
		for _, credential := range []string{"application", "key"} {
			t.Run(fmt.Sprintf("%s/one stream=%v", credential, alone), func(t *testing.T) {
				p := newPolicyPeers(t)
				label, customer, free := idgen.New("label_"), idgen.New("customer_"), idgen.New("initiative_")
				if err := p.peers.stores[0].MutateWorkspace(workspaceFixtureContext(store.ContextWithActor(t.Context(), p.data.Viewer)), p.workspace, "test.scope_seed", "", nil, func(data *domain.Bootstrap) error {
					data.Labels = append(data.Labels, domain.IssueLabel{ID: label, Name: "Closing label", ResourceType: "project", Scope: p.closing})
					data.Customers = append(data.Customers, domain.Customer{ID: customer, Name: "Customer"})
					data.Initiatives = append(data.Initiatives, domain.Initiative{ID: free, Name: "Free initiative", SlugID: free, Owner: &data.Viewer})
					for i := range data.Projects {
						if data.Projects[i].ID == p.project {
							project := &data.Projects[i]
							project.LabelIDs, project.Customers, project.Initiatives, project.Progress = []string{label}, []string{customer}, []string{p.initiative, free}, 0.5
							project.Resources = []domain.ProjectResource{{ID: project.ID + "-link", ProjectID: project.ID, Type: "link", Title: "Link", URL: "https://example.com", PinnedTeamIDs: []string{p.home, p.closing}}}
						}
					}
					for i := range data.Initiatives {
						if data.Initiatives[i].ID == p.initiative {
							data.Initiatives[i].LabelIDs, data.Initiatives[i].ProjectIDs = []string{label}, []string{p.project}
						}
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				p.closeTeam(t)
				var client *http.Client
				if credential == "key" {
					client = p.keyClient(t, p.home)
				} else {
					app := authRequest[domain.OAuthApplication](t, p.admin, http.MethodPost, p.url(0)+"/api/oauth-applications", map[string]any{"name": "Reader", "scopes": domain.ApplicationScopes()}, p.workspace, http.StatusCreated)
					token := authRequest[struct {
						Token string `json:"access_token"`
					}](t, p.admin, http.MethodPost, p.url(0)+"/api/oauth-applications/"+app.ID+"/developer-token", map[string]any{"actor": "app", "scopes": []string{"read"}}, p.workspace, http.StatusOK).Token
					client = &http.Client{Transport: bearerTransport{token, http.DefaultTransport}}
					for _, installed := range authRequest[[]domain.ApplicationInstallation](t, p.admin, http.MethodGet, p.url(0)+"/api/application-installations", nil, p.workspace, http.StatusOK) {
						if installed.ClientID == app.ClientID {
							authRequest[domain.ApplicationInstallation](t, p.admin, http.MethodPatch, p.url(0)+"/api/application-installations/"+installed.ID, map[string]any{"scopes": []string{"read"}, "teamIds": []string{p.home}, "active": true}, p.workspace, http.StatusOK)
						}
					}
				}
				stream := openScopeStream(t, client, p.url(0), p.workspace, "", "")
				control := stream
				if !alone {
					control = openScopeStream(t, p.admin, p.url(0), p.workspace, "", "")
				}
				failures := []string{}
				for _, item := range []struct{ kind, id, field string }{{"projects", p.project, "summary"}, {"initiatives", p.initiative, "description"}, {"initiatives", free, "description"}} {
					from := 0
					// A stream may end when the policy moves; its client opens a new one.
					for attempt := 1; ; attempt++ {
						if stream.ended() {
							stream = openScopeStream(t, client, p.url(0), p.workspace, "", "")
						}
						if alone {
							control = stream
						}
						from = len(stream.all())
						authRequest[any](t, p.admin, http.MethodPatch, p.url(0)+"/api/"+item.kind+"/"+item.id, map[string]any{item.field: fmt.Sprintf("Edited %d", attempt)}, p.workspace, http.StatusOK)
						marker := p.newIssue(t, p.admin, p.home, "Marker", nil)
						if !alone {
							control.waitFor(t, marker.ID)
						}
						scopeWait(t, "the marker", func() bool { return stream.names(marker.ID) || stream.ended() })
						if stream.names(marker.ID) {
							break
						}
						if attempt == 3 {
							t.Fatalf("the stream ended %d times", attempt)
						}
					}
					status, body := p.get(t, client, p.url(0)+"/api/"+item.kind+"/"+item.id, "", p.workspace)
					adminStatus, adminBody := p.get(t, p.admin, p.url(0)+"/api/"+item.kind+"/"+item.id, "", p.workspace)
					if adminStatus != http.StatusOK {
						t.Fatalf("administrator reads %s: %d", item.kind, adminStatus)
					}
					var detail, full map[string]json.RawMessage
					_ = json.Unmarshal([]byte(adminBody), &full)
					if status == http.StatusOK {
						_ = json.Unmarshal([]byte(body), &detail)
					}
					for _, frame := range stream.all()[from:] {
						var event struct {
							Type        string
							AggregateID string `json:"aggregateId"`
							Payload     struct{ Entity map[string]json.RawMessage }
						}
						_ = json.Unmarshal([]byte(frame), &event)
						if event.AggregateID != item.id {
							continue
						}
						t.Logf("%s: detail %d, customers in the event %s, in the detail %s", event.Type, status, event.Payload.Entity["customers"], detail["customers"])
						if status != http.StatusOK {
							failures = append(failures, fmt.Sprintf("%s: detail answers %d, the event sends %d fields", event.Type, status, len(event.Payload.Entity)))
							continue
						}
						for field, value := range event.Payload.Entity {
							// A field that the detail hides from this credential and not from the
							// administrator, and that the event holds.
							if string(value) != string(detail[field]) && string(full[field]) != string(detail[field]) {
								failures = append(failures, fmt.Sprintf("%s: %s = %.300s, detail %.300s", event.Type, field, value, detail[field]))
							}
						}
					}
				}
				slices.Sort(failures)
				if len(failures) > 0 {
					t.Fatalf("more than the detail answer:\n%s", strings.Join(failures, "\n"))
				}
			})
		}
	}
}

// Progress of a loop of a private team reaches only those who can open it.
func TestRealtimeLoopRunFollowsLoopAccess(t *testing.T) {
	p := newScopeFixture(t)
	if err := p.peers.stores[0].MutateWorkspace(workspaceFixtureContext(store.ContextWithActor(t.Context(), p.data.Viewer)), p.workspace, "test.private_loop", "", nil, func(data *domain.Bootstrap) error {
		for i := range data.Loops {
			if data.Loops[i].ID == p.loop {
				data.Loops[i].TeamID, data.Loops[i].OwnerID, data.Loops[i].Creator, data.Loops[i].TeamAccess = p.closing, p.data.Viewer.ID, p.data.Viewer, "selected"
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	guest, _ := resourceAccessScaleJoin(t, p.scalePlatformFixture, "Guest", idgen.New("guest")+"@example.com", "guest", p.home)
	viewers := map[string]*http.Client{"guest": guest, "member outside the team": p.client, "key limited to another team": p.keyClient(t, p.home)}
	streams := map[string]*scopeStream{}
	for name, client := range viewers {
		if status, _ := p.get(t, client, p.url(0)+"/api/loops/"+p.loop, "", p.workspace); status == http.StatusOK {
			t.Errorf("%s can open the loop", name)
		}
		streams[name] = openScopeStream(t, client, p.url(0), p.workspace, "", "")
	}
	owner := openScopeStream(t, p.admin, p.url(0), p.workspace, "", "")
	for _, kind := range []string{"loop_run.progress", "loop_run.finished"} {
		p.peers.servers[0].publishLoopRunEvent(p.workspace, kind, domain.LoopRun{ID: idgen.New("loop_run_"), LoopID: p.loop, Status: "running"})
	}
	marker := p.newIssue(t, p.admin, p.home, "Marker", nil)
	owner.waitFor(t, marker.ID)
	if !owner.names(`"loop_run.`) {
		t.Fatal("no event about the run was sent at all")
	}
	for name, stream := range streams {
		stream.waitFor(t, marker.ID)
		runs := slices.DeleteFunc(stream.all(), func(frame string) bool { return !strings.Contains(frame, `"loop_run.`) })
		if len(runs) > 0 {
			t.Errorf("%s received %d run events, such as %s", name, len(runs), runs[len(runs)-1])
		}
	}
}

// Two viewers who see different people get different rosters, also when the
// client ids read alike.
func TestRealtimePresenceStaysWithItsViewer(t *testing.T) {
	p := newScopeFixture(t)
	other := authRequest[domain.Team](t, p.admin, http.MethodPost, p.url(0)+"/api/workspaces/"+p.workspace+"/teams", map[string]any{"name": "Other", "key": "OTH", "private": true}, "", http.StatusCreated)
	first, _ := resourceAccessScaleJoin(t, p.scalePlatformFixture, "First", idgen.New("first")+"@example.com", "member", p.closing)
	second, _ := resourceAccessScaleJoin(t, p.scalePlatformFixture, "Second", idgen.New("second")+"@example.com", "member", other.ID)
	issues := map[string]string{}
	for _, item := range []struct{ client, team string }{{"a", p.closing}, {"b", p.closing}, {"a|b", other.ID}} {
		issues[item.client] = p.newIssue(t, p.admin, item.team, "On "+item.client, nil).ID
	}
	streams := map[string]*scopeStream{"first": openScopeStream(t, first, p.url(0), p.workspace, "", ""), "second": openScopeStream(t, second, p.url(0), p.workspace, "", "")}
	for _, id := range []string{"a|b", "a", "b"} {
		authRequest[[]domain.Presence](t, p.admin, http.MethodPost, p.url(0)+"/api/realtime/presence", map[string]any{"clientId": id, "issueId": issues[id], "route": "/issue/" + issues[id]}, p.workspace, http.StatusOK)
	}
	time.Sleep(3 * time.Second)
	marker := p.newIssue(t, p.admin, p.home, "Marker", nil)
	for name, client := range map[string]*http.Client{"first": first, "second": second} {
		hidden := map[string]string{"issue of client a|b": issues["a|b"]}
		if name == "second" {
			hidden = map[string]string{"issue of client a": issues["a"], "issue of client b": issues["b"]}
		}
		streams[name].waitFor(t, marker.ID)
		if !streams[name].names(`"presence.updated"`) {
			t.Fatal("no roster was sent")
		}
		_, roster := p.get(t, client, p.url(0)+"/api/realtime/presence", "", p.workspace)
		for _, id := range hidden {
			if strings.Contains(roster, id) {
				t.Fatalf("%s reads the other viewer's issue in the roster answer", name)
			}
		}
		if leaks := scopeLeaks(streams[name].all(), hidden); len(leaks) > 0 {
			t.Errorf("%s viewer received the other viewer's roster:\n%s", name, strings.Join(leaks, "\n"))
		}
	}
}
