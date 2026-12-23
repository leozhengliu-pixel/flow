package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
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
	close  context.CancelFunc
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
	stream := &scopeStream{close: cancel}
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

// lastChange is the number of the newest change that the stream has sent, or
// its first cursor. A client continues from it after the stream ended.
func (s *scopeStream) lastChange() string {
	last := ""
	for _, frame := range s.all() {
		var event struct {
			Seq     int64
			Payload struct {
				Cursor      any
				Transaction struct{ Seq string }
			}
		}
		if json.Unmarshal([]byte(frame), &event) != nil {
			continue
		}
		switch {
		case event.Seq > 0:
			last = strconv.FormatInt(event.Seq, 10)
		case event.Payload.Transaction.Seq != "":
			last = event.Payload.Transaction.Seq
		case last == "" && event.Payload.Cursor != nil:
			last = fmt.Sprint(event.Payload.Cursor)
		}
	}
	return last
}

// scopeFollower opens a new stream when its stream ended, like a client, and
// keeps the frames of all of them.
type scopeFollower struct {
	streams []*scopeStream
	open    func(*testing.T, string) *scopeStream
}

func (p *scopeFixture) follow(t *testing.T, client *http.Client, query string) *scopeFollower {
	t.Helper()
	f := &scopeFollower{open: func(t *testing.T, since string) *scopeStream {
		return openScopeStream(t, client, p.url(0), p.workspace, query, since)
	}}
	f.streams = append(f.streams, f.open(t, ""))
	return f
}

func (f *scopeFollower) renew(t *testing.T) {
	t.Helper()
	if last := f.streams[len(f.streams)-1]; last.ended() {
		f.streams = append(f.streams, f.open(t, last.lastChange()))
	}
}

func (f *scopeFollower) all() []string {
	frames := []string{}
	for _, stream := range f.streams {
		frames = append(frames, stream.all()...)
	}
	return frames
}

func (f *scopeFollower) changeSeqs() []int64 {
	found := []int64{}
	for _, stream := range f.streams {
		found = append(found, stream.changeSeqs()...)
	}
	return found
}

func (f *scopeFollower) names(value string) bool {
	return slices.ContainsFunc(f.all(), func(frame string) bool { return strings.Contains(frame, value) })
}

// undisturbed repeats act until none of the streams ended meanwhile: an event
// without a change number is not sent again on the next stream.
func (p *scopeFixture) undisturbed(t *testing.T, followers map[string]*scopeFollower, act func()) bool {
	t.Helper()
	for range 5 {
		opened := map[string]int{}
		for name, f := range followers {
			f.renew(t)
			opened[name] = len(f.streams)
		}
		act()
		marker := p.newIssue(t, p.admin, p.home, "Marker", nil)
		quiet := true
		for name, f := range followers {
			scopeWait(t, name+": the marker", func() bool { f.renew(t); return f.names(marker.ID) })
			if len(f.streams) != opened[name] {
				t.Logf("%s: the stream ended", name)
				quiet = false
			}
		}
		if quiet {
			return true
		}
	}
	return false
}

// reportEach fails with one line for each finding.
func reportEach(t *testing.T, what string, found []string) {
	t.Helper()
	for _, item := range found {
		t.Errorf("%s: %.400s", what, item)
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

// scopeFixture is a workspace with the public team home, the private team
// closing, a member of home and a loop of closing.
type scopeFixture struct {
	scalePlatformFixture
	peers                          peerServers
	workspace, home, closing, loop string
	client                         *http.Client
	member                         domain.User
}

func newScopeFixture(t *testing.T) *scopeFixture {
	t.Helper()
	p := &scopeFixture{peers: newScalePeerServers(t), home: idgen.New("scope_"), closing: idgen.New("scope_"), loop: idgen.New("scope_")}
	p.scalePlatformFixture = scaleCreateFixture(t, p.peers.stores[0], p.peers.servers[0], p.peers.first)
	p.workspace = p.data.Workspace.URLKey
	if err := p.peers.stores[0].MutateWorkspace(workspaceFixtureContext(store.ContextWithActor(t.Context(), p.data.Viewer)), p.workspace, "test.scope_seed", "", nil, func(data *domain.Bootstrap) error {
		data.Teams = append(data.Teams, domain.Team{ID: p.home, Key: "HOM", Name: "Home"}, domain.Team{ID: p.closing, Key: "CLO", Name: "Closed", Private: true})
		data.TeamSettings[p.home] = domain.TeamSettings{TeamID: p.home, Access: "public"}
		data.TeamSettings[p.closing] = domain.TeamSettings{TeamID: p.closing, Access: "private"}
		data.States = append(data.States, domain.WorkflowState{ID: idgen.New("state_"), Name: "Todo", Type: "unstarted"})
		now := time.Now().UTC()
		data.Loops = append(data.Loops, domain.Loop{ID: p.loop, Name: "Digest", Status: "published", TriggerType: "schedule", Instructions: "Summarize the open issues.", TeamID: p.closing, TeamAccess: "selected", CodeAccess: "disabled", Enabled: true, OwnerID: data.Viewer.ID, Creator: data.Viewer, CreatedAt: now, UpdatedAt: now})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, team := range []string{p.home, p.closing} {
		if err := p.peers.stores[0].SetTeamMembership(t.Context(), p.data.Workspace.ID, team, p.data.Viewer.ID, "owner", true); err != nil {
			t.Fatal(err)
		}
	}
	p.client, p.member = resourceAccessScaleJoin(t, p.scalePlatformFixture, "Reader", idgen.New("reader")+"@example.com", "member", p.home)
	return p
}

func (p *scopeFixture) url(index int) string {
	return []string{p.peers.first.URL, p.peers.second.URL}[index]
}

func (p *scopeFixture) status(t *testing.T, client *http.Client, path string) int {
	t.Helper()
	return authRequestStatus(t, client, http.MethodGet, p.url(0)+path, nil, p.workspace)
}

func (p *scopeFixture) keyClient(t *testing.T, teams ...string) *http.Client {
	t.Helper()
	return &http.Client{Transport: bearerTransport{scaleKey(t, p.scalePlatformFixture, []string{"read"}, teams), http.DefaultTransport}}
}

func (p *scopeFixture) newIssue(t *testing.T, client *http.Client, team, title string, extra map[string]any) domain.Issue {
	t.Helper()
	input := map[string]any{"title": title, "teamId": team}
	for key, value := range extra {
		input[key] = value
	}
	return authRequest[domain.Issue](t, client, http.MethodPost, p.url(0)+"/api/issues", input, p.workspace, http.StatusCreated)
}

// A key limited to one team receives nothing about a notification from
// another team, as in the same key's Inbox.
func TestRealtimeNotificationFollowsKeyTeams(t *testing.T) {
	p := newScopeFixture(t)
	author, _ := resourceAccessScaleJoin(t, p.scalePlatformFixture, "Assigner", idgen.New("assigner")+"@example.com", "member", p.home, p.closing)
	limited := p.keyClient(t, p.home)
	key, control := p.follow(t, limited, ""), p.follow(t, p.admin, "")
	hidden, notices := map[string]string{"hidden issue title": "Hidden assignment"}, []string{}
	quiet := p.undisturbed(t, map[string]*scopeFollower{"key": key, "administrator": control}, func() {
		issue := p.newIssue(t, author, p.closing, "Hidden assignment", nil)
		authRequest[domain.Issue](t, author, http.MethodPatch, p.url(0)+"/api/issues/"+issue.ID, map[string]any{"assigneeId": p.data.Viewer.ID}, p.workspace, http.StatusOK)
		notice := ""
		scopeWait(t, "the notification", func() bool {
			page := authRequest[store.NotificationPage](t, p.admin, http.MethodGet, p.url(0)+"/api/notifications", nil, p.workspace, http.StatusOK)
			index := slices.IndexFunc(page.Notifications, func(item domain.Notification) bool { return item.IssueID == issue.ID })
			if index >= 0 {
				notice = page.Notifications[index].ID
			}
			return index >= 0
		})
		inbox := authRequest[store.NotificationPage](t, limited, http.MethodGet, p.url(0)+"/api/notifications", nil, p.workspace, http.StatusOK)
		if slices.ContainsFunc(inbox.Notifications, func(item domain.Notification) bool { return item.ID == notice }) {
			t.Fatal("the key's Inbox lists the hidden notification")
		}
		authRequestStatus(t, p.admin, http.MethodPatch, p.url(0)+"/api/notifications/"+notice, map[string]any{"read": true}, p.workspace)
		notices = append(notices, notice)
		hidden["notification id "+notice], hidden["hidden issue id "+issue.ID], hidden["hidden issue number "+issue.Identifier] = notice, issue.ID, issue.Identifier
	})
	reportEach(t, "sent to a key without the team", scopeLeaks(key.all(), hidden))
	if !quiet {
		t.Fatal("a stream ended in every attempt")
	}
	if !control.names(notices[len(notices)-1]) {
		t.Fatal("no event about the notification was sent at all")
	}
}

// Progress of a loop of a private team reaches only those who can open it.
func TestRealtimeLoopRunFollowsLoopAccess(t *testing.T) {
	p := newScopeFixture(t)
	guest, _ := resourceAccessScaleJoin(t, p.scalePlatformFixture, "Guest", idgen.New("guest")+"@example.com", "guest", p.home)
	if status := p.status(t, p.admin, "/api/loops/"+p.loop); status != http.StatusOK {
		t.Fatalf("the owner's read of the loop: %d", status)
	}
	viewers := map[string]*http.Client{"guest": guest, "member outside the team": p.client, "key limited to another team": p.keyClient(t, p.home)}
	followers := map[string]*scopeFollower{"owner": p.follow(t, p.admin, "")}
	for name, client := range viewers {
		if status := p.status(t, client, "/api/loops/"+p.loop); status == http.StatusOK {
			t.Errorf("%s can open the loop", name)
		}
		followers[name] = p.follow(t, client, "")
	}
	run := ""
	quiet := p.undisturbed(t, followers, func() {
		run = idgen.New("loop_run_")
		for _, kind := range []string{"loop_run.progress", "loop_run.finished"} {
			p.peers.servers[0].publishLoopRunEvent(p.workspace, kind, domain.LoopRun{ID: run, LoopID: p.loop, Status: "running"})
		}
	})
	for name := range viewers {
		runs := slices.DeleteFunc(followers[name].all(), func(frame string) bool { return !strings.Contains(frame, `"loop_run.`) })
		reportEach(t, name+" received a run event", runs)
	}
	if !quiet {
		t.Fatal("a stream ended in every attempt")
	}
	if !followers["owner"].names(run) {
		t.Fatal("no event about the last run was sent at all")
	}
}
