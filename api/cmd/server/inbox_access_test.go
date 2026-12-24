package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

// inboxStream collects the frames of an open realtime stream.
type inboxStream struct {
	mu   sync.Mutex
	text strings.Builder
}

func (s *inboxStream) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.text.String()
}

func openInboxStream(t *testing.T, client *http.Client, host, workspace, mode string) *inboxStream {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	request, _ := http.NewRequestWithContext(ctx, http.MethodGet, host+"/api/realtime/events"+mode, nil)
	request.Header.Set("X-Workspace-Key", workspace)
	response, err := client.Do(request)
	if err != nil || response.StatusCode != http.StatusOK {
		t.Fatalf("realtime stream: %v %v", response, err)
	}
	stream := &inboxStream{}
	go func() {
		defer response.Body.Close()
		lines := bufio.NewScanner(response.Body)
		lines.Buffer(make([]byte, 1<<20), 1<<22)
		for lines.Scan() {
			stream.mu.Lock()
			stream.text.WriteString(lines.Text() + "\n")
			stream.mu.Unlock()
		}
	}()
	return stream
}

// inboxNotices are a private team's sources, each with one notification that
// the recipient has not read, and one about nothing in particular.
func (p *noticePeers) inboxNotices(t *testing.T, recipient domain.User) (team string, sources map[string]string, other string) {
	t.Helper()
	team, notices := p.sourceNotices(t)
	delete(notices, "comment on an update without source") // the app always names it
	document, archived := domain.Document{ID: idgen.New("notice_document_")}, domain.Document{ID: idgen.New("notice_document_")}
	issue := ""
	now := time.Now().UTC()
	p.seed(t, func(data *domain.Bootstrap) {
		data.Documents = append(data.Documents,
			domain.Document{ID: document.ID, SlugID: document.ID, Title: noticeMarker + " document", Creator: data.Viewer, TeamIDs: []string{team}, CreatedAt: now, UpdatedAt: now},
			domain.Document{ID: archived.ID, SlugID: archived.ID, Title: noticeMarker + " archived document", Creator: data.Viewer, TeamIDs: []string{team}, CreatedAt: now, UpdatedAt: now, ArchivedAt: &now})
		for _, item := range data.Issues {
			if item.Team.ID == team {
				issue = item.ID
			}
		}
	})
	if issue == "" {
		page := authRequest[struct{ Items []domain.Issue }](t, p.admin, http.MethodGet, p.peers.first.URL+"/api/issue-records?teamId="+team, nil, p.workspace, http.StatusOK)
		issue = page.Items[0].ID
	}
	notices["document mention"] = domain.Notification{Type: "documentMention", Category: "mentions", SourceType: "document", SourceID: document.ID, Title: noticeMarker + " document", Text: "Ada mentioned you"}
	notices["archived document"] = domain.Notification{Type: "documentMention", Category: "mentions", SourceType: "document", SourceID: archived.ID, Title: noticeMarker + " archived document"}
	notices["agent reply on an issue"] = domain.Notification{Type: agentReplyNotificationType, Category: "comments", SourceType: "agentSession", SourceID: "task", IssueID: issue, Title: noticeMarker + " issue", Text: "Flow replied: " + noticeMarker}
	notices["issue"] = domain.Notification{Type: "comment", Category: "comments", SourceType: "issue", SourceID: issue, IssueID: issue}
	sources = map[string]string{}
	other = idgen.New("notice_")
	p.seed(t, func(data *domain.Bootstrap) {
		clear(sources)
		add := func(id string, notice domain.Notification) {
			notice.ID, notice.RecipientID, notice.Actor, notice.CreatedAt, notice.UpdatedAt = id, recipient.ID, data.Viewer, now, now
			data.Notifications = append(data.Notifications, notice)
		}
		for name, notice := range notices {
			id := idgen.New("notice_")
			sources[id] = name
			add(id, notice)
		}
		// About an issue that is gone: nobody can open it, with access or without.
		add(idgen.New("notice_"), domain.Notification{Type: "comment", Category: "comments", SourceType: "issue", SourceID: "gone_" + team, IssueID: "gone_" + team})
		add(other, domain.Notification{Type: "integration", Category: "integrations", SourceType: "integration", SourceID: "connection", Title: "Connected"})
	})
	return team, sources, other
}

// A person sees the notifications about what they can open now: in the list,
// its number, bootstrap, the open stream, the tools and the chat command. The
// others can neither be changed nor counted, and come back with the access.
func TestInboxFollowsCurrentAccess(t *testing.T) {
	p := newNoticePeers(t)
	client, user := resourceAccessScaleJoin(t, p.scalePlatformFixture, "Inbox reader", idgen.New("inbox-reader")+"@example.com", "member")
	team, sources, other := p.inboxNotices(t, user)
	member := func(on bool) {
		t.Helper()
		authRequest[any](t, p.admin, http.MethodPut, p.peers.first.URL+"/api/workspaces/"+p.workspace+"/teams/"+team+"/members/"+user.ID, map[string]any{"member": on}, "", http.StatusNoContent)
	}
	member(true)
	everything := append(slices.Collect(maps.Keys(sources)), other)
	slices.Sort(everything)
	named := func(ids []string) (names []string) {
		for _, id := range ids {
			names = append(names, sources[id])
		}
		return names
	}
	missing := func(want, got []string) (ids []string) {
		for _, id := range want {
			if !slices.Contains(got, id) {
				ids = append(ids, id)
			}
		}
		return ids
	}
	check := func(stage string, want []string) {
		t.Helper()
		for index, host := range []string{p.peers.first.URL, p.peers.second.URL} {
			page := store.NotificationPage{}
			ids := func(items []domain.Notification) (ids []string) {
				for _, item := range items {
					ids = append(ids, item.ID)
				}
				slices.Sort(ids)
				return ids
			}
			// The second server has the change a moment later.
			for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
				page = authRequest[store.NotificationPage](t, client, http.MethodGet, host+"/api/notifications?limit=100", nil, p.workspace, http.StatusOK)
				if index == 0 || slices.Equal(ids(page.Notifications), want) {
					break
				}
			}
			if got := ids(page.Notifications); !slices.Equal(got, want) || page.UnreadCount != len(want) {
				t.Errorf("%s, server %d: list misses %q and adds %q; %d unread, want %d", stage, index, named(missing(want, got)), named(missing(got, want)), page.UnreadCount, len(want))
			}
			state := authRequest[store.NotificationState](t, client, http.MethodGet, host+"/api/notifications/state", nil, p.workspace, http.StatusOK)
			if state.UnreadCount != len(want) {
				t.Errorf("%s, server %d: unread number %d, want %d", stage, index, state.UnreadCount, len(want))
			}
			data := authRequest[struct{ Notifications []domain.Notification }](t, client, http.MethodGet, host+"/api/bootstrap", nil, p.workspace, http.StatusOK)
			if got := ids(data.Notifications); !slices.Equal(got, want) {
				t.Errorf("%s, server %d: bootstrap misses %q and adds %q", stage, index, named(missing(want, got)), named(missing(got, want)))
			}
			service := p.peers.servers[index]
			actor := mcpActor{WorkspaceKey: p.workspace, User: user}
			view, err := service.store.PagedWorkspaceMetadata(store.WithColdWork(t.Context(), "delivery-scheduler"), p.workspace, user.ID)
			if err != nil {
				t.Fatal(err)
			}
			listed, err := service.listMCPNotifications(t.Context(), actor, view, map[string]any{"limit": 100})
			if err != nil {
				t.Fatal(err)
			}
			raw, _ := json.Marshal(listed)
			for id, name := range sources {
				if strings.Contains(string(raw), id) && !slices.Contains(want, id) {
					t.Errorf("%s, server %d: the tools list %q", stage, index, name)
				}
			}
		}
	}
	check("with access", everything)
	member(false)
	check("without access", []string{other})

	// Keep the position before the updates, as a client with this Inbox does.
	cursor, err := p.peers.stores[0].WorkspaceChangeHead(t.Context(), p.workspace)
	if err != nil {
		t.Fatal(err)
	}
	streams := map[string]*inboxStream{}
	for _, mode := range []string{"", "?sync=2"} {
		streams[mode] = openInboxStream(t, client, p.peers.first.URL, p.workspace, mode)
	}
	host := p.peers.first.URL + "/api/notifications"
	for id, name := range sources {
		if status := authRequestStatus(t, client, http.MethodPatch, host+"/"+id, map[string]any{"read": true}, p.workspace); status != http.StatusNotFound {
			t.Errorf("a change of the hidden %q answers %d", name, status)
		}
	}
	// The app changes the rows itself, for instance to add up reactions.
	for id := range sources {
		if _, err := p.peers.stores[0].UpdateNotificationRecord(t.Context(), p.workspace, user.ID, id, "notification.updated", nil, func(item *domain.Notification) { item.OccurrenceCount += 5 }); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := p.peers.stores[0].UpdateNotificationRecord(t.Context(), p.workspace, user.ID, other, "notification.updated", nil, func(item *domain.Notification) { item.OccurrenceCount += 5 }); err != nil {
		t.Fatal(err)
	}
	// A concurrent update can advance the issue revision during filtering.
	// Replay once on an explicit retry and check both connections below.
	plain := streams[""]
	retry := fmt.Sprintf("retry: %d\n\n", busyDeadlineRetryAfter.Milliseconds())
	scopeWait(t, "the open row on both Inbox streams", func() bool {
		if plain == streams[""] && strings.HasSuffix(plain.String(), retry) {
			plain = openInboxStream(t, client, p.peers.first.URL, p.workspace, fmt.Sprintf("?issues=paged&since=%d", cursor))
			streams["replay"] = plain
		}
		return strings.Contains(plain.String(), other) && strings.Contains(streams["?sync=2"].String(), other)
	})
	for mode, stream := range streams {
		for id, name := range sources {
			if strings.Contains(stream.String(), id) {
				t.Errorf("stream %q names the hidden %q", mode, name)
			}
		}
	}
	if result := authRequest[map[string]int](t, client, http.MethodPost, host+"/batch", map[string]any{"action": "markAllRead"}, p.workspace, http.StatusOK); result["updated"] != 1 {
		t.Errorf("mark all read changed %d rows, want 1", result["updated"])
	}
	if result := authRequest[map[string]int](t, client, http.MethodPost, host+"/batch", map[string]any{"action": "markUnread", "ids": everything}, p.workspace, http.StatusOK); result["updated"] != 1 {
		t.Errorf("a selection with hidden rows changed %d rows, want 1", result["updated"])
	}
	member(true)
	check("with access again", everything)
}

// A notification about a document is listed for those who can open its page.
func TestInboxFollowsTheDocumentPage(t *testing.T) {
	p := newNoticePeers(t)
	issue, now := p.issue(t, noticeMarker, "private", p.data.Viewer), time.Now().UTC()
	open := p.issue(t, noticeMarker, "public", p.data.Viewer)
	archived := idgen.New("notice_team_")
	grant := func(kind, id string) []domain.DocumentPermission {
		return []domain.DocumentPermission{{SubjectType: kind, SubjectID: id, Role: "viewer"}}
	}
	documents := map[string]domain.Document{
		"of no team":                       {},
		"of a private team":                {TeamIDs: []string{issue.Team.ID}},
		"of an archived private team":      {TeamIDs: []string{archived}},
		"of a public team":                 {TeamIDs: []string{open.Team.ID}},
		"granted to a private team":        {TeamIDs: []string{archived}, Permissions: grant("team", issue.Team.ID)},
		"granted to an archived team":      {TeamIDs: []string{issue.Team.ID}, Permissions: grant("team", archived)},
		"granted to the workspace":         {TeamIDs: []string{issue.Team.ID}, Permissions: grant("workspace", "")},
		"restricted to a private team":     {Restricted: true, Permissions: grant("team", issue.Team.ID)},
		"linked to a private team":         {InheritedTeamIDs: []string{issue.Team.ID}},
		"linked to an archived team":       {InheritedTeamIDs: []string{archived}},
		"linked, granted to a team":        {InheritedTeamIDs: []string{issue.Team.ID}, Permissions: grant("team", open.Team.ID)},
		"linked, granted to an archived":   {InheritedTeamIDs: []string{issue.Team.ID}, Permissions: grant("team", archived)},
		"linked, granted to all":           {InheritedTeamIDs: []string{issue.Team.ID}, Permissions: grant("workspace", "")},
		"of two teams, one of them closed": {TeamIDs: []string{issue.Team.ID, open.Team.ID}},
	}
	p.seed(t, func(data *domain.Bootstrap) {
		data.Teams = append(data.Teams, domain.Team{ID: archived, Key: "ARC", Name: "Archived", Private: true, ArchivedAt: &now})
		data.TeamSettings[archived] = domain.TeamSettings{TeamID: archived, Access: "private"}
		for name, document := range documents {
			document.ID, document.Title, document.Creator = idgen.New("notice_document_"), noticeMarker, data.Viewer
			document.SlugID, document.CreatedAt, document.UpdatedAt = document.ID, now, now
			documents[name] = document
			data.Documents = append(data.Documents, document)
		}
	})
	people, clients := map[string]domain.User{}, map[string]*http.Client{}
	for person, role := range map[string]string{"admin of the teams": "admin", "admin outside the teams": "admin", "member of the teams": "member", "member outside the teams": "member"} {
		clients[person], people[person] = resourceAccessScaleJoin(t, p.scalePlatformFixture, person, idgen.New("document-reader")+"@example.com", "member")
		if strings.HasSuffix(person, "of the teams") {
			for _, team := range []string{issue.Team.ID, archived} {
				if err := p.peers.stores[0].SetTeamMembership(t.Context(), p.data.Workspace.ID, team, people[person].ID, "member", true); err != nil {
					t.Fatal(err)
				}
			}
		}
		if role != "member" {
			authRequest[any](t, p.admin, http.MethodPatch, p.peers.first.URL+"/api/workspaces/"+p.workspace+"/members/"+people[person].ID, map[string]any{"role": role}, "", http.StatusOK)
		}
	}
	notices := map[string]string{}
	p.seed(t, func(data *domain.Bootstrap) {
		clear(notices)
		for _, user := range people {
			for name, document := range documents {
				id := idgen.New("notice_")
				notices[id] = name
				data.Notifications = append(data.Notifications, domain.Notification{ID: id, RecipientID: user.ID, Actor: data.Viewer, Type: "documentMention", Category: "mentions", SourceType: "document", SourceID: document.ID, Title: noticeMarker, CreatedAt: now, UpdatedAt: now})
			}
		}
	})
	opened := map[bool]int{}
	for person, user := range people {
		page, err := p.peers.servers[0].queryReadableNotifications(t.Context(), store.NotificationQuery{Workspace: p.workspace, UserID: user.ID, Limit: 100})
		if err != nil {
			t.Fatal(person, err)
		}
		listed := map[string]bool{}
		for _, notice := range page.Notifications {
			listed[notices[notice.ID]] = true
		}
		for name, document := range documents {
			want := authRequestStatus(t, clients[person], http.MethodGet, p.peers.first.URL+"/api/documents/"+document.ID, nil, p.workspace) == http.StatusOK
			opened[want]++
			// Only its members read a public team's document that is not shared.
			if person == "member outside the teams" && name == "of a public team" && want {
				t.Errorf("%s opens the document %s", person, name)
			}
			if listed[name] != want {
				t.Errorf("%s: document %s listed: %v, its page opens: %v", person, name, listed[name], want)
			}
		}
		if page.UnreadCount != len(page.Notifications) {
			t.Errorf("%s: %d unread, %d listed", person, page.UnreadCount, len(page.Notifications))
		}
	}
	if opened[true] == 0 || opened[false] == 0 {
		t.Errorf("the pages do not tell the people apart: %v", opened)
	}
}

// Notifications of one moment are listed once each, page by page, in the order
// of the database, which need not be that of their bytes.
func TestInboxPagesKeepTheOrderOfTheDatabase(t *testing.T) {
	p := newNoticePeers(t)
	_, user := resourceAccessScaleJoin(t, p.scalePlatformFixture, "Page reader", idgen.New("page-reader")+"@example.com", "member")
	want, now := []string{}, time.Now().UTC()
	prefix := idgen.New("notice_")
	for _, end := range []string{"_a", "_B", "_c", "-A", "-b", "1", "10", "Z", "z_", "e", "F"} {
		want = append(want, prefix+end)
	}
	p.seed(t, func(data *domain.Bootstrap) {
		for _, id := range want {
			data.Notifications = append(data.Notifications, domain.Notification{ID: id, RecipientID: user.ID, Actor: data.Viewer, Type: "integration", SourceType: "integration", SourceID: "connection", Title: noticeMarker, CreatedAt: now, UpdatedAt: now})
		}
	})
	slices.Sort(want)
	for _, limit := range []int{1, 2, 5} {
		got, query := []string{}, store.NotificationQuery{Workspace: p.workspace, UserID: user.ID, Limit: limit}
		for range want {
			page, err := p.peers.servers[0].queryReadableNotifications(t.Context(), query)
			if err != nil {
				t.Fatal(err)
			}
			for _, item := range page.Notifications {
				got = append(got, item.ID)
			}
			if query.Cursor = page.NextCursor; !page.HasMore {
				break
			}
		}
		if slices.Sort(got); !slices.Equal(got, want) {
			t.Errorf("pages of %d: %d notifications, want %d: %q", limit, len(got), len(want), got)
		}
	}
}

// Access that changes while the chat command reads the Inbox is no refusal: the
// command is tried again and says nothing.
func TestChatInboxReadsChangedAccessAgain(t *testing.T) {
	f, p := newChatWorkflowFixture(t), newNoticePeers(t)
	_, user := resourceAccessScaleJoin(t, p.scalePlatformFixture, "Chat reader", idgen.New("chat-reader")+"@example.com", "member")
	join := p.joinTeam(t, p.issue(t, "Open issue", "public", p.data.Viewer).Team.ID)
	f.identity.UserID = user.ID
	// The second server's own copy is behind the workspace, so it reads the
	// access twice. Each time it has moved on.
	p.peers.deafen[1]()
	reads := 0
	ctx := store.WithSQLStatementObserver(t.Context(), func(query string) {
		if strings.Contains(query, "FROM workspace_states") && strings.Contains(query, "workspace_authz_epochs") {
			reads++
			p.seed(t, func(data *domain.Bootstrap) {
				data.Projects = append(data.Projects, domain.Project{ID: idgen.New("notice_project_"), Name: "Another project"})
			})
			join()
		}
	})
	err := p.peers.servers[1].chatDMInbox(ctx, chatDMRequest{record: f.record, identity: f.identity, target: chatDMTarget{Workspace: p.workspace},
		command: chatInboundCommand{OpenID: f.identity.OpenID, MessageID: "message"}, job: domain.ChatJob{DedupKey: "command"}})
	if reads < 2 || !errors.Is(err, store.ErrResourceAccessChanged) {
		t.Errorf("%d reads of the access, error %v", reads, err)
	}
}

// A closed notification takes its deliveries along, also one that was archived
// or deleted before the access ended.
func TestNotificationDeliveriesFollowCurrentAccess(t *testing.T) {
	p := newNoticePeers(t)
	client, user := resourceAccessScaleJoin(t, p.scalePlatformFixture, "Delivery reader", idgen.New("delivery-reader")+"@example.com", "member")
	closed, open := p.issue(t, noticeMarker, "private", p.data.Viewer), p.issue(t, "Open issue", "public", p.data.Viewer)
	now, notices := time.Now().UTC(), map[string]string{}
	p.seed(t, func(data *domain.Bootstrap) {
		clear(notices)
		for name, issue := range map[string]string{"closed": closed.ID, "open": open.ID} {
			for state, notice := range map[string]domain.Notification{"current": {}, "archived": {ArchivedAt: &now}, "deleted": {DeletedAt: &now}} {
				notice.ID, notice.RecipientID, notice.Actor, notice.CreatedAt, notice.UpdatedAt = idgen.New("notice_"), user.ID, data.Viewer, now, now
				notice.Type, notice.Category, notice.SourceType, notice.SourceID, notice.IssueID = "comment", "comments", "issue", issue, issue
				notices[notice.ID] = name + ", " + state
				data.Notifications = append(data.Notifications, notice)
				data.NotificationDeliveries = append(data.NotificationDeliveries, domain.NotificationDelivery{ID: "delivery_" + notice.ID + "_desktop", NotificationID: notice.ID, RecipientID: user.ID, Channel: "desktop", Status: "delivered", CreatedAt: now, UpdatedAt: now})
			}
		}
	})
	check := func(place string, deliveries []domain.NotificationDelivery) {
		t.Helper()
		found := map[string]bool{}
		for _, delivery := range deliveries {
			found[notices[delivery.NotificationID]] = true
		}
		for _, name := range notices {
			if want := strings.HasPrefix(name, "open"); found[name] != want {
				t.Errorf("%s: the delivery of the notification %s is there: %v, want %v", place, name, found[name], want)
			}
		}
	}
	host := p.peers.first.URL
	check("list", authRequest[[]domain.NotificationDelivery](t, client, http.MethodGet, host+"/api/notification-deliveries", nil, p.workspace, http.StatusOK))
	check("bootstrap", authRequest[struct {
		NotificationDeliveries []domain.NotificationDelivery `json:"notificationDeliveries"`
	}](t, client, http.MethodGet, host+"/api/bootstrap", nil, p.workspace, http.StatusOK).NotificationDeliveries)
}
