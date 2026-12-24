package main

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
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

// namesSecret does not take issue_12 for issue_1.
func namesSecret(value, secret string) bool {
	_, rest, found := strings.Cut(value, secret)
	if found && rest != "" && rest[0] >= '0' && rest[0] <= '9' {
		return namesSecret(rest, secret)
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
					if namesSecret(value, secret) {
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
					if status := p.status(t, client, "/api/issue-records/"+id); status == http.StatusOK {
						t.Fatal("the viewer can read a hidden issue")
					}
				}
				if status := p.status(t, client, "/api/issue-records/"+open.ID); status != http.StatusOK {
					t.Fatalf("the viewer cannot read the open issue: %d", status)
				}
				// A summary stream ends when access moves while it is being resolved,
				// and its client goes on from the last change on a new one.
				stream := p.follow(t, client, delivery.query)
				beside := stream
				if !delivery.alone {
					beside = p.follow(t, p.admin, delivery.query)
				}
				failures := []string{}
				seen := len(stream.all())
				step := func(name, method, path string, body any, want int) {
					t.Helper()
					if status := authRequestStatus(t, p.admin, method, p.url(0)+path, body, p.workspace); status != want {
						t.Fatalf("%s: %d", name, status)
					}
					before, err := p.peers.stores[0].RecordJournalHead(t.Context(), p.data.Workspace.ID)
					if err != nil {
						t.Fatal(err)
					}
					seq, _ := strconv.ParseInt(before, 10, 64)
					marker := p.newIssue(t, p.admin, p.home, "Marker", nil)
					scopeWait(t, name+": the marker", func() bool {
						if delivery.query == "" {
							return stream.names(marker.ID)
						}
						stream.renew(t)
						beside.renew(t)
						return slices.ContainsFunc(stream.changeSeqs(), func(change int64) bool { return change > seq })
					})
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
					// A summary says that something changed, not which step it was.
					time.Sleep(time.Second)
					failures = scopeLeaks(stream.all(), hidden)
					t.Logf("viewer: %d changes; administrator: %d changes, hidden values %q", len(stream.changeSeqs()), len(beside.changeSeqs()), scopeLeaks(beside.all(), hidden))
				}
				if delivery.query == "" && stream.streams[0].ended() {
					t.Error("the viewer's stream ended before the last step was checked")
				}
				reportEach(t, "sent to a viewer without access", failures)
			})
		}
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

// A viewer who loses an issue is told its id and nothing else about it, in the
// two lists that clients read, on whichever server the viewer is connected.
// One who never saw it gets no event, or an event that does not name it.
func TestRealtimeWithdrawnIssueReachesItsReaders(t *testing.T) {
	p := newScopeFixture(t)
	other, otherUser := resourceAccessScaleJoin(t, p.scalePlatformFixture, "Granted", idgen.New("granted")+"@example.com", "guest", p.home)
	outsider, _ := resourceAccessScaleJoin(t, p.scalePlatformFixture, "Outsider", idgen.New("outsider")+"@example.com", "guest", p.data.Teams[0].ID)
	permissions := func(id string, users ...string) {
		t.Helper()
		grants := []map[string]string{}
		for _, user := range users {
			grants = append(grants, map[string]string{"subjectType": "user", "subjectId": user, "role": "viewer"})
		}
		if status := authRequestStatus(t, p.admin, http.MethodPut, p.url(0)+"/api/issues/"+id+"/permissions", map[string]any{"permissions": grants}, p.workspace); status != http.StatusOK {
			t.Fatalf("permissions: %d", status)
		}
	}
	batch := func(update map[string]any, ids ...string) {
		t.Helper()
		if status := authRequestStatus(t, p.admin, http.MethodPost, p.url(0)+"/api/issues/batch", map[string]any{"issueIds": ids, "update": update}, p.workspace); status != http.StatusOK {
			t.Fatalf("batch: %d", status)
		}
	}
	root := p.newIssue(t, p.admin, p.closing, "Shared root", nil)
	middle := p.newIssue(t, p.admin, p.closing, "Middle", map[string]any{"parentId": root.ID})
	leaf := p.newIssue(t, p.admin, p.closing, "Leaf", map[string]any{"parentId": middle.ID})
	elsewhere := p.newIssue(t, p.admin, p.closing, "Elsewhere", nil)
	shared := p.newIssue(t, p.admin, p.closing, "Shared", nil)
	moved := p.newIssue(t, p.admin, p.home, "Moved", nil)
	far := authRequest[domain.Team](t, p.admin, http.MethodPost, p.url(0)+"/api/workspaces/"+p.workspace+"/teams", map[string]any{"name": "Far", "key": "FAR", "private": true}, "", http.StatusCreated)
	kept := p.newIssue(t, p.admin, p.home, "Kept", nil)
	lost := p.newIssue(t, p.admin, p.home, "Lost", nil)
	never := p.newIssue(t, p.admin, far.ID, "Never seen", nil)
	permissions(kept.ID, p.member.ID)
	permissions(root.ID, otherUser.ID)
	permissions(shared.ID, otherUser.ID)

	type viewer struct {
		client *http.Client
		loses  bool
	}
	for _, change := range []struct {
		name        string
		issue       domain.Issue
		undo, apply func()
		viewers     map[string]viewer
		// Issues of the same batch that a loser still reads, and never could.
		kept, never string
	}{
		{"moved to a private team", moved, func() { batch(map[string]any{"teamId": p.home}, moved.ID) }, func() { batch(map[string]any{"teamId": p.closing}, moved.ID) }, map[string]viewer{"member of the old team": {p.client, true}, "guest without the team": {outsider, false}}, "", ""},
		{"taken from under a shared root", leaf, func() { batch(map[string]any{"parentId": middle.ID}, leaf.ID) }, func() { batch(map[string]any{"parentId": elsewhere.ID}, leaf.ID) }, map[string]viewer{"grantee of the root": {other, true}, "guest without a grant": {outsider, false}}, "", ""},
		{"grant removed", shared, func() { permissions(shared.ID, otherUser.ID) }, func() { permissions(shared.ID) }, map[string]viewer{"former grantee": {other, true}, "guest without a grant": {outsider, false}}, "", ""},
		{"three issues moved", lost, func() {
			batch(map[string]any{"teamId": p.home}, kept.ID, lost.ID)
			batch(map[string]any{"teamId": far.ID}, never.ID)
		}, func() { batch(map[string]any{"teamId": p.closing}, kept.ID, lost.ID, never.ID) }, map[string]viewer{"member of the old team": {p.client, true}, "guest without the team": {outsider, false}}, kept.ID, never.ID},
	} {
		fiscalMonth := func(month string) {
			t.Helper()
			authRequest[domain.WorkspaceSettings](t, p.admin, http.MethodPatch, p.url(0)+"/api/workspace/preferences", map[string]any{"fiscalMonth": month}, p.workspace, http.StatusOK)
		}
		check := func(server int, names ...string) {
			t.Helper()
			change.undo()
			streams := map[string]*scopeStream{}
			for _, name := range names {
				viewer := change.viewers[name]
				if reads := p.status(t, viewer.client, "/api/issue-records/"+change.issue.ID) == http.StatusOK; reads != viewer.loses {
					t.Fatalf("%s: %s reads the issue before: %v", change.name, name, reads)
				}
				if change.kept != "" && viewer.loses && p.status(t, viewer.client, "/api/issue-records/"+change.never) == http.StatusOK {
					t.Fatalf("%s: %s reads the issue of the other team", change.name, name)
				}
				streams[name] = openScopeStream(t, viewer.client, p.url(server), p.workspace, "", "")
			}
			// Everyone hears of the settings: the first event ends what the other
			// server still sends of the undo, the second ends the wait.
			const settled = `"workspace_preferences.updated"`
			fiscalMonth("February")
			from := map[string]int{}
			for name, stream := range streams {
				stream.waitFor(t, settled)
				from[name] = len(stream.all())
			}
			change.apply()
			fiscalMonth("January")
			for name, stream := range streams {
				scopeWait(t, change.name+": the settings after the change", func() bool {
					return slices.ContainsFunc(stream.all()[from[name]:], func(frame string) bool { return strings.Contains(frame, settled) })
				})
				found := slices.DeleteFunc(stream.all()[from[name]:], func(frame string) bool { return !strings.Contains(frame, `"type":"issue.`) })
				stream.close()
				loses := change.viewers[name].loses
				name = fmt.Sprintf("%s on server %d", name, server+1)
				if !loses {
					reportEach(t, change.name+": sent to a "+name, found)
					continue
				}
				var event struct{ Payload map[string]any }
				if len(found) != 1 || json.Unmarshal([]byte(found[0]), &event) != nil {
					t.Errorf("%s: %s received %d issue events: %.900s", change.name, name, len(found), strings.Join(found, "\n"))
					continue
				}
				shown := change.issue.ID
				if change.kept != "" {
					shown = change.kept
					rows, _ := event.Payload["issues"].([]any)
					if len(rows) != 1 || rows[0].(map[string]any)["id"] != change.kept || strings.Contains(found[0], change.never) {
						t.Errorf("%s: %s received %.900s", change.name, name, found[0])
					}
					delete(event.Payload, "issues")
				}
				if got, _ := json.Marshal(event.Payload); string(got) != fmt.Sprintf(`{"issueIds":[%q],"removedIssueIds":[%q]}`, shown, change.issue.ID) {
					t.Errorf("%s: %s received %.600s", change.name, name, found[0])
				}
			}
		}
		// A single stream projects its events itself; several share them.
		names := slices.Sorted(maps.Keys(change.viewers))
		for server := range 2 {
			for _, name := range names {
				check(server, name)
			}
			check(server, names...)
		}
	}
}

// An issue with more grants than an event records is withdrawn without a name:
// everyone who cannot read it is told to look again, once for each event,
// however many issues that event hides from them.
func TestRealtimeWithdrawnIssueWithManyReadersIsNotNamed(t *testing.T) {
	p := newScopeFixture(t)
	granted, grantee := resourceAccessScaleJoin(t, p.scalePlatformFixture, "Granted", idgen.New("granted")+"@example.com", "guest", p.home)
	outsider, _ := resourceAccessScaleJoin(t, p.scalePlatformFixture, "Outsider", idgen.New("outsider")+"@example.com", "guest", p.home)
	parent := p.newIssue(t, p.admin, p.closing, "Shared parent", nil)
	child, sibling := p.newIssue(t, p.admin, p.closing, "Child", nil), p.newIssue(t, p.admin, p.closing, "Sibling", nil)
	open := p.newIssue(t, p.admin, p.home, "Open", nil)
	now := time.Now().UTC()
	grants := []domain.IssuePermission{{ID: idgen.New("grant_"), IssueID: parent.ID, SubjectType: "user", SubjectID: grantee.ID, Role: "viewer", CreatedAt: now, UpdatedAt: now}}
	for range issueEventGrantLimit {
		grants = append(grants, domain.IssuePermission{ID: idgen.New("grant_"), IssueID: parent.ID, SubjectType: "user", SubjectID: idgen.New("user_"), Role: "viewer", CreatedAt: now, UpdatedAt: now})
	}
	batch := func(parentID string, ids ...string) {
		t.Helper()
		if status := authRequestStatus(t, p.admin, http.MethodPost, p.url(0)+"/api/issues/batch", map[string]any{"issueIds": ids, "update": map[string]any{"parentId": parentID}}, p.workspace); status != http.StatusOK {
			t.Fatalf("batch: %d", status)
		}
	}
	for _, change := range []struct {
		name  string
		issue string
		apply func()
	}{
		{"taken from under the shared parent", child.ID, func() { batch("", child.ID, sibling.ID, open.ID) }},
		{"every grant removed", parent.ID, func() {
			if status := authRequestStatus(t, p.admin, http.MethodPut, p.url(0)+"/api/issues/"+parent.ID+"/permissions", map[string]any{"permissions": []any{}}, p.workspace); status != http.StatusOK {
				t.Fatalf("permissions: %d", status)
			}
		}},
	} {
		for _, alone := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/one stream %v", change.name, alone), func(t *testing.T) {
				if err := p.peers.stores[0].MutateWorkspace(workspaceFixtureContext(store.ContextWithActor(t.Context(), p.data.Viewer)), p.workspace, "test.scope_grants", "", nil, func(data *domain.Bootstrap) error {
					data.Issues[issueIndexByID(data, parent.ID)].Permissions = grants
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				batch(parent.ID, child.ID, sibling.ID)
				viewers := map[string]*http.Client{"former reader": granted, "never a reader": outsider}
				if alone {
					delete(viewers, "never a reader")
				}
				streams := map[string]*scopeStream{}
				for name, client := range viewers {
					if reads := p.status(t, client, "/api/issue-records/"+change.issue) == http.StatusOK; reads != (name == "former reader") {
						t.Fatalf("%s reads the issue before: %v", name, reads)
					}
					streams[name] = openScopeStream(t, client, p.url(0), p.workspace, "", "")
				}
				before := p.newIssue(t, p.admin, p.home, "Before", nil)
				from := map[string]int{}
				for name, stream := range streams {
					stream.waitFor(t, before.ID)
					from[name] = len(stream.all())
				}
				change.apply()
				marker := p.newIssue(t, p.admin, p.home, "Marker", nil)
				for name, stream := range streams {
					stream.waitFor(t, marker.ID)
					frames := stream.all()[from[name]:]
					reportEach(t, "sent to a "+name, scopeLeaks(frames, map[string]string{"parent": parent.ID, "child": child.ID, "sibling": sibling.ID}))
					// What makes a client check every issue that it holds.
					asked := 0
					for _, frame := range frames {
						var event domain.RealtimeEvent
						if json.Unmarshal([]byte(frame), &event) == nil && event.Type == "issue.permissions_updated" && event.AggregateID == "" && event.ActorID == "" && len(event.Payload) == 0 {
							asked++
						}
					}
					if asked != 1 {
						t.Errorf("a %s was told %d times to look again, want once", name, asked)
					}
					stream.close()
				}
			})
		}
	}
}

// inheritedGrantsRead begins the read of an issue's ancestors that a batch
// makes before it locks them.
const inheritedGrantsRead = `SELECT DISTINCT i.id,COALESCE(i.parent_id`

// Another server changes who can open an issue after the batch that takes the
// issue away has read its ancestors and before it locks them. The new reader
// is told to drop the issue too; ancestors that changed repeat the write, and
// only a write that never finds them at rest is refused.
func TestRealtimeWithdrawnIssueReachesAReaderAddedMeanwhile(t *testing.T) {
	p := newScopeFixture(t)
	client, reader := resourceAccessScaleJoin(t, p.scalePlatformFixture, "Late", idgen.New("late")+"@example.com", "guest", p.home)
	elsewhere := p.newIssue(t, p.admin, p.closing, "Elsewhere", nil)
	grant := map[string]any{"permissions": []map[string]string{{"subjectType": "user", "subjectId": reader.ID, "role": "viewer"}}}
	shared := p.newIssue(t, p.admin, p.closing, "Shared", nil)
	if status := authRequestStatus(t, p.admin, http.MethodPut, p.url(1)+"/api/issues/"+shared.ID+"/permissions", grant, p.workspace); status != http.StatusOK {
		t.Fatalf("permissions: %d", status)
	}
	// The hook runs between two statements of the batch, on its goroutine.
	var meanwhile func()
	var reads atomic.Int64
	var between atomic.Bool
	batches := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.peers.first.Config.Handler.ServeHTTP(w, r.WithContext(store.WithSQLStatementObserver(r.Context(), func(query string) {
			if between.CompareAndSwap(true, false) {
				meanwhile()
			}
			if strings.Contains(query, inheritedGrantsRead) {
				reads.Add(1)
				between.Store(true)
			}
		})))
	}))
	t.Cleanup(batches.Close)
	f := &scopeFollower{open: func(t *testing.T, since string) *scopeStream {
		return openScopeStream(t, client, p.url(1), p.workspace, "", since)
	}}
	f.streams = append(f.streams, f.open(t, ""))
	for _, test := range []struct {
		name string
		// change runs on the other server at the numbered read of the ancestors.
		change func(read int64, root, middle string) (method, path string, input any)
		reads  int64
		status int
	}{
		{"a grant above the issue", func(read int64, root, _ string) (string, string, any) {
			if read > 1 {
				return "", "", nil
			}
			return http.MethodPut, "/api/issues/" + root + "/permissions", grant
		}, 0, http.StatusOK},
		{"another ancestor", func(read int64, _, middle string) (string, string, any) {
			if read > 1 {
				return "", "", nil
			}
			return http.MethodPatch, "/api/issues/" + middle, map[string]any{"parentId": shared.ID}
		}, 2, http.StatusOK},
		{"another ancestor every time", func(read int64, root, middle string) (string, string, any) {
			return http.MethodPatch, "/api/issues/" + middle, map[string]any{"parentId": []string{root, shared.ID}[read%2]}
		}, 5, http.StatusConflict},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := p.newIssue(t, p.admin, p.closing, "Root", nil)
			middle := p.newIssue(t, p.admin, p.closing, "Middle", map[string]any{"parentId": root.ID})
			leaf := p.newIssue(t, p.admin, p.closing, "Leaf", map[string]any{"parentId": middle.ID})
			read := func() int {
				return authRequestStatus(t, client, http.MethodGet, p.url(1)+"/api/issue-records/"+leaf.ID, nil, p.workspace)
			}
			if status := read(); status == http.StatusOK {
				t.Fatal("the reader opens the issue before the change")
			}
			reads.Store(0)
			between.Store(false)
			// On SQLite the batch reserves the writer before its second
			// read. Probe that reservation without waiting for the batch
			// from inside its own statement observer.
			reserved := p.peers.sqlitePath != "" && test.status == http.StatusConflict
			var probe *sql.DB
			if reserved {
				var err error
				probe, err = sql.Open("sqlite", p.peers.sqlitePath)
				if err != nil {
					t.Fatal(err)
				}
				defer probe.Close()
				test.reads, test.status = 2, http.StatusOK
			}
			meanwhile = func() {
				method, path, input := test.change(reads.Load(), root.ID, middle.ID)
				if method == "" {
					return
				}
				if reserved && reads.Load() == 2 {
					_, err := probe.ExecContext(t.Context(), "UPDATE record_journal_context SET tx_id=tx_id WHERE 0")
					if store.DatabaseErrorCode(err) != "sqlite_5" {
						t.Errorf("expected the batch to hold the SQLite writer, got %v", err)
					}
					return
				}
				if status := authRequestStatus(t, p.admin, method, p.url(1)+path, input, p.workspace); status != http.StatusOK {
					t.Errorf("%s %s: %d", method, path, status)
				}
				if status := read(); reads.Load() == 1 && status != http.StatusOK {
					t.Errorf("the new reader cannot open the issue: %d", status)
				}
			}
			body, _ := json.Marshal(map[string]any{"issueIds": []string{leaf.ID}, "update": map[string]any{"parentId": elsewhere.ID}})
			request, _ := http.NewRequest(http.MethodPost, batches.URL+"/api/issues/batch", bytes.NewReader(body))
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set("X-Workspace-Key", p.workspace)
			response, err := p.admin.Do(request)
			if err != nil {
				t.Fatal(err)
			}
			answer, _ := io.ReadAll(response.Body)
			response.Body.Close()
			if response.StatusCode != test.status || test.status == http.StatusConflict && !strings.Contains(string(answer), store.ErrConcurrentWrite.Error()) {
				t.Fatalf("batch: %d %.300s", response.StatusCode, answer)
			}
			if got := reads.Load(); got == 0 || test.reads != 0 && got != test.reads {
				t.Errorf("the batch read the ancestors %d times, want %d", got, test.reads)
			}
			if test.status != http.StatusOK {
				return
			}
			if status := read(); status == http.StatusOK {
				t.Fatal("the reader still opens the issue")
			}
			if reserved {
				if between.Load() {
					t.Fatal("missed the writer probe after the second ancestor read")
				}
				method, path, input := test.change(2, root.ID, middle.ID)
				if status := authRequestStatus(t, p.admin, method, p.url(1)+path, input, p.workspace); status != http.StatusOK {
					t.Fatalf("ancestor edit after the batch: %d", status)
				}
			}
			marker := p.newIssue(t, p.admin, p.home, "Marker", nil)
			scopeWait(t, "the marker", func() bool { f.renew(t); return f.names(marker.ID) })
			if want := fmt.Sprintf(`"removedIssueIds":[%q]`, leaf.ID); !f.names(want) {
				t.Errorf("the reader was not told to drop the issue: %.900s", strings.Join(f.all(), "\n"))
			}
		})
	}
}

// Only known fields accompany the projected issue.
func TestProjectedIssuePayloadKeepsKnownFields(t *testing.T) {
	event := domain.RealtimeEvent{Type: "issue.updated", AggregateID: "issue", Payload: json.RawMessage(`{"parentId":"hidden","title":"Title","issueIds":["hidden"],"issueAccess":[{"id":"hidden"}],"issue":{"id":"stored"},"commentActionsChanged":true,"commentId":"other"}`)}
	raw, _ := json.Marshal(projectedIssuePayload(event, map[string]string{"id": "issue"}))
	if want := `{"commentActionsChanged":true,"entity":{"id":"issue"},"issue":{"id":"issue"}}`; string(raw) != want {
		t.Errorf("payload = %s, want %s", raw, want)
	}
	event.Payload = nil
	raw, _ = json.Marshal(projectedIssuePayload(event, map[string]string{"id": "issue"}))
	if want := `{"entity":{"id":"issue"}}`; string(raw) != want {
		t.Errorf("payload = %s, want %s", raw, want)
	}
	event.Type = "comment.actions_updated"
	event.Payload = json.RawMessage(`{"commentId":"comment","parentId":"parent","body":"text"}`)
	raw, _ = json.Marshal(projectedIssuePayload(event, map[string]string{"id": "issue"}))
	if want := `{"commentId":"comment","entity":{"id":"issue"}}`; string(raw) != want {
		t.Errorf("payload = %s, want %s", raw, want)
	}
	event.Payload = json.RawMessage(`{"commentId":{"id":"other"}}`)
	if _, ok := projectedIssuePayload(event, nil)["commentId"]; ok {
		t.Error("expected only a string comment ID")
	}
}

// The record that an event carries stays small, and past its limit nobody who
// cannot read the issue is told its name.
func TestIssueEventAccessIsBounded(t *testing.T) {
	size := func(access issueEventAccess) int {
		raw, err := json.Marshal(access)
		if err != nil {
			t.Fatal(err)
		}
		return len(raw)
	}
	grants := func(count int) []deletedIssueSubject {
		subjects := []deletedIssueSubject{}
		for range count {
			subjects = append(subjects, deletedIssueSubject{Type: "user", ID: idgen.New("user_")})
		}
		return subjects
	}
	var none, one, most, over, moved issueEventAccess
	none.reset()
	one.add(idgen.New("issue_"), idgen.New("team_"), grants(1))
	most.add(idgen.New("issue_"), idgen.New("team_"), grants(issueEventGrantLimit))
	over.add("issue", "team", grants(issueEventGrantLimit+1))
	for range 1000 {
		moved.add(idgen.New("issue_"), idgen.New("team_"), nil)
	}
	t.Logf("recorded access: none %d bytes; one issue with 1 grant %d, with %d grants %d; 1000 moved issues %d", size(none), size(one), issueEventGrantLimit, size(most), size(moved))
	query := store.IssueRecordQuery{Access: &store.IssueRecordAccess{UserID: "stranger", WorkspaceID: "workspace"}}
	if got, unknown := withdrawnIssueIDs(over.IssueAccess, true, query, []string{"issue"}); len(got) != 0 || !unknown {
		t.Errorf("past the limit: %v, unknown %v", got, unknown)
	}
	member := store.IssueRecordQuery{Access: &store.IssueRecordAccess{UserID: "member", WorkspaceID: "workspace", VisibleTeamIDs: []string{"team"}}}
	if got, unknown := withdrawnIssueIDs(over.IssueAccess, true, member, []string{"issue"}); len(got) != 1 || unknown {
		t.Errorf("past the limit, for a member of the team: %v, unknown %v", got, unknown)
	}
	if got, unknown := withdrawnIssueIDs(none.IssueAccess, true, query, []string{"issue"}); len(got) != 0 || unknown {
		t.Errorf("nobody lost the issue: %v, unknown %v", got, unknown)
	}
	if got, unknown := withdrawnIssueIDs(nil, false, query, []string{"issue"}); len(got) != 1 || unknown {
		t.Errorf("an older server's event: %v, unknown %v", got, unknown)
	}
}
