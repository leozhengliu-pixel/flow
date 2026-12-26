package main

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

// noticeMarker is in the title of every issue whose access is withdrawn.
const noticeMarker = "Nightjar"

// noticePeers is a workspace on two servers with one database. Server 0
// changes access; both servers send what was queued before the change.
type noticePeers struct {
	scalePlatformFixture
	peers     peerServers
	workspace string
	sinks     [2]*mailSink
}

func newNoticePeers(t *testing.T) *noticePeers {
	t.Helper()
	return newNoticePeersCapturing(t, "")
}

func newNoticePeersCapturing(t *testing.T, capture string) *noticePeers {
	t.Helper()
	return newNoticePeersOn(t, newScalePeerServersCapturing(t, capture))
}

func newNoticePeersOn(t *testing.T, peers peerServers) *noticePeers {
	t.Helper()
	p := &noticePeers{peers: peers}
	for _, service := range p.peers.servers {
		if err := service.stopDeliveryScheduler(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	p.scalePlatformFixture = scaleCreateFixture(t, p.peers.stores[0], p.peers.servers[0], p.peers.first)
	p.workspace = p.data.Workspace.URLKey
	for index, service := range p.peers.servers {
		service.mailer, p.sinks[index] = newSinkMailer(t)
	}
	return p
}

func (p *noticePeers) seed(t *testing.T, change func(*domain.Bootstrap)) {
	t.Helper()
	ctx := workspaceFixtureContext(store.ContextWithActor(t.Context(), p.data.Viewer))
	if err := p.peers.stores[0].MutateWorkspace(ctx, p.workspace, "test.notice_seed", "", nil, func(data *domain.Bootstrap) error {
		change(data)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// issue adds a team with one issue.
func (p *noticePeers) issue(t *testing.T, title, access string, creator domain.User, subscribers ...string) domain.Issue {
	t.Helper()
	now := time.Now().UTC()
	id := idgen.New("notice_issue_")
	team := domain.Team{ID: idgen.New("notice_team_"), Key: strings.ToUpper(id[len(id)-5:]), Name: "Notice team", Private: access == "private"}
	issue := domain.Issue{ID: id, Identifier: team.Key + "-1", Number: 1, Title: title, Team: team, Creator: creator, SubscriberIDs: subscribers, CreatedAt: now, UpdatedAt: now}
	p.seed(t, func(data *domain.Bootstrap) {
		data.Teams = append(data.Teams, team)
		data.TeamSettings[team.ID] = domain.TeamSettings{TeamID: team.ID, Access: access}
		issue.State = domain.WorkflowState{ID: idgen.New("notice_state_"), TeamID: team.ID, Name: "Todo", Type: "unstarted"}
		data.States = append(data.States, issue.State)
		data.Issues = append(data.Issues, issue)
	})
	return issue
}

// queue stores one notification about each issue with an email delivery that
// is due now, or that waits for release in mode "held".
func (p *noticePeers) queue(t *testing.T, recipient domain.User, mode string, issues ...domain.Issue) []domain.Notification {
	t.Helper()
	now := time.Now().UTC()
	due := now.Add(-time.Minute)
	status := map[string]string{"single": "pending", "digest": "digest", "held": "held"}[mode]
	notifications := []domain.Notification{}
	p.seed(t, func(data *domain.Bootstrap) {
		notifications = notifications[:0]
		for _, issue := range issues {
			notice := domain.Notification{ID: idgen.New("notice_"), RecipientID: recipient.ID, Category: "comments", Type: "comment", SourceType: "issue", SourceID: issue.ID, IssueID: issue.ID, Actor: data.Viewer, CreatedAt: now, UpdatedAt: now}
			notifications = append(notifications, notice)
			data.Notifications = append(data.Notifications, notice)
			data.NotificationDeliveries = append(data.NotificationDeliveries, domain.NotificationDelivery{ID: "delivery_" + notice.ID, NotificationID: notice.ID, RecipientID: recipient.ID, Channel: "email", Status: status, NextAttemptAt: &due, CreatedAt: now, UpdatedAt: now})
		}
	})
	return notifications
}

// release makes a held delivery due.
func (p *noticePeers) release(t *testing.T, notice domain.Notification, mode string) {
	t.Helper()
	if err := p.peers.stores[0].MutateNotificationDelivery(t.Context(), p.workspace, "delivery_"+notice.ID, func(item *domain.NotificationDelivery) error {
		item.Status = map[string]string{"single": "pending", "digest": "digest"}[mode]
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func (p *noticePeers) send(t *testing.T, index int, mode string) []parsedMail {
	t.Helper()
	if mode == "digest" {
		p.peers.servers[index].dispatchNotificationDigests(t.Context(), p.workspace, time.Now().UTC())
	} else {
		p.peers.servers[index].dispatchNotificationEmails(t.Context(), p.workspace)
	}
	return p.sent(index)
}

// sent takes the notification mails that a server has sent since the last look.
func (p *noticePeers) sent(index int) []parsedMail {
	// Joining the workspace and signing in send mail of their own.
	return slices.DeleteFunc(p.sinks[index].take(), func(mail parsedMail) bool {
		return !strings.Contains(mail.text, "unread notification")
	})
}

func (p *noticePeers) readStatus(t *testing.T, client *http.Client, index int, issue domain.Issue) int {
	t.Helper()
	host := []string{p.peers.first.URL, p.peers.second.URL}[index]
	return authRequestStatus(t, client, http.MethodGet, host+"/api/issue-records/"+issue.ID, nil, p.workspace)
}

// Mail and personal chat messages queued before their recipient lost access
// to the issue say nothing about it afterwards, whichever server sends them.
func TestNotificationDeliveryFollowsIssueAccess(t *testing.T) {
	p := newNoticePeers(t)
	host := p.peers.first.URL
	admin := p.data.Viewer
	for _, tc := range []struct {
		name string
		// before is the team's access while the notice is queued.
		before         string
		join, authored bool
		withdraw       func(t *testing.T, user domain.User, issue domain.Issue)
		keepsAccess    bool
		neverHadAccess bool
	}{
		{name: "still a member", before: "private", join: true, keepsAccess: true},
		{name: "removed from the private team", before: "private", join: true, withdraw: func(t *testing.T, user domain.User, issue domain.Issue) {
			authRequest[any](t, p.admin, http.MethodPut, host+"/api/workspaces/"+p.workspace+"/teams/"+issue.Team.ID+"/members/"+user.ID, map[string]any{"member": false}, "", http.StatusNoContent)
		}},
		{name: "team made private", before: "public", withdraw: func(t *testing.T, _ domain.User, issue domain.Issue) {
			if status := authRequestStatus(t, p.admin, http.MethodPatch, host+"/api/workspaces/"+p.workspace+"/teams/"+issue.Team.ID, map[string]any{"private": true}, p.workspace); status != http.StatusOK {
				t.Fatalf("make the team private: %d", status)
			}
		}},
		{name: "suspended", before: "public", withdraw: func(t *testing.T, user domain.User, _ domain.Issue) {
			if status := authRequestStatus(t, p.admin, http.MethodPost, host+"/api/workspaces/"+p.workspace+"/members/"+user.ID+"/suspend", map[string]any{}, p.workspace); status >= 300 {
				t.Fatalf("suspend the member: %d", status)
			}
		}},
		// An issue created by email names a stored person as its creator and
		// subscriber, on the team or not.
		{name: "creator and subscriber outside the private team", before: "private", authored: true, neverHadAccess: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// One person per case: sign-ins are rate limited.
			client, user := resourceAccessScaleJoin(t, p.scalePlatformFixture, "Notice reader", idgen.New("notice-reader")+"@example.com", "member")
			creator, subscribers := admin, []string{}
			if tc.authored {
				creator, subscribers = user, []string{user.ID}
			}
			issue := p.issue(t, noticeMarker+" "+tc.name, tc.before, creator, subscribers...)
			if tc.join {
				if err := p.peers.stores[0].SetTeamMembership(t.Context(), p.data.Workspace.ID, issue.Team.ID, user.ID, "member", true); err != nil {
					t.Fatal(err)
				}
			}
			modes := []string{"single", "digest", "chat"}
			notices := p.queue(t, user, "held", issue, issue, issue, issue, issue, issue)
			if status := p.readStatus(t, client, 0, issue); (status == http.StatusOK) == tc.neverHadAccess {
				t.Fatalf("the recipient's own read before the change: %d", status)
			}
			if tc.withdraw != nil {
				tc.withdraw(t, user, issue)
			}
			for index, notice := range notices {
				mode, sender := modes[index/2], index%2
				t.Run(fmt.Sprintf("%s/server %d", mode, sender), func(t *testing.T) {
					if mode == "chat" {
						ctx, done := beginIndependentMetadataOutputReads(t.Context())
						defer done()
						item, code, err := p.peers.servers[sender].chatPersonalNotificationItem(ctx, domain.ChatIntegrationRecord{WorkspaceKey: p.workspace, Provider: "lark"}, chatPersonalJob{UserID: user.ID, NotificationID: notice.ID})
						if err != nil {
							t.Fatal(err)
						}
						if shown := strings.Contains(item.Title+item.Line+item.URL, noticeMarker); shown != tc.keepsAccess || (code == "") != tc.keepsAccess {
							t.Fatalf("shown=%v code=%q", shown, code)
						}
						return
					}
					p.release(t, notice, mode)
					mails := p.send(t, sender, mode)
					shown := fmt.Sprint(mails)
					title, identifier := strings.Contains(shown, noticeMarker), strings.Contains(shown, issue.Identifier)
					if tc.keepsAccess {
						if len(mails) != 1 || !title {
							t.Fatalf("the recipient with access got %d mails, title=%v", len(mails), title)
						}
						return
					}
					if len(mails) != 0 || title || identifier {
						t.Fatalf("the recipient without access got %d mails, title=%v identifier=%v", len(mails), title, identifier)
					}
					if again := p.send(t, 1-sender, mode); len(again) != 0 {
						t.Fatalf("the other server sent %d mails", len(again))
					}
				})
			}
		})
	}
}

// A digest names and counts only the entries its recipient can read, and its
// access costs the same however many entries it has.
func TestNotificationDigestLeavesOutUnreadableIssues(t *testing.T) {
	p := newNoticePeers(t)
	_, user := resourceAccessScaleJoin(t, p.scalePlatformFixture, "Digest reader", idgen.New("digest-reader")+"@example.com", "member")
	issues := []domain.Issue{}
	for i := range 20 {
		title, access := fmt.Sprintf("Readable %02d", i), "public"
		if i%2 == 1 {
			title, access = fmt.Sprintf("%s %02d", noticeMarker, i), "private"
		}
		issues = append(issues, p.issue(t, title, access, p.data.Viewer))
	}
	notices := p.queue(t, user, "digest", issues...)
	service := p.peers.servers[0]
	statements := func(entries []domain.Notification) (all, principals int) {
		ctx := store.WithSQLStatementArgsObserverForTesting(t.Context(), func(query string, _ []any) {
			all++
			if strings.Contains(query, "FROM workspace_memberships m JOIN auth_users") {
				principals++
			}
		})
		if _, err := service.deliverableNotifications(ctx, p.workspace, user.ID, entries); err != nil {
			t.Fatal(err)
		}
		return all, principals
	}
	few, _ := statements(notices[:2])
	many, principals := statements(notices)
	t.Logf("access statements: 2 entries %d, 20 entries %d", few, many)
	if principals != 1 || many != few {
		t.Errorf("20 entries took %d statements with %d access resolutions, 2 entries took %d", many, principals, few)
	}
	mails := p.send(t, 0, "digest")
	if len(mails) != 1 {
		t.Fatalf("%d mails", len(mails))
	}
	if subject := mailSubject(t, mails[0]); subject != "Flow: 10 notifications" {
		t.Errorf("subject=%q", subject)
	}
	text := mails[0].text + mails[0].html
	if strings.Contains(text, noticeMarker) || strings.Count(mails[0].text, "Readable") != 10 {
		t.Errorf("digest text=%q", mails[0].text)
	}
	selection := store.NotificationDeliverySelection{Channel: "email", Statuses: []string{"failed", "digest"}}
	left, err := p.peers.stores[0].BeginDueNotificationDeliveryRead(t.Context(), p.workspace, selection, time.Now().UTC().Add(72*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	defer left.Close()
	dropped := 0
	for _, delivery := range left.Deliveries {
		if delivery.RecipientID != user.ID {
			continue
		}
		if delivery.Status != "failed" || delivery.Error != errNotificationNoAccess || delivery.NextAttemptAt != nil {
			t.Errorf("hidden entry is %q (%s), retry %v", delivery.Status, delivery.Error, delivery.NextAttemptAt)
		}
		dropped++
	}
	if dropped != 10 {
		t.Errorf("%d entries were dropped, want 10", dropped)
	}
}

// A failed access check sends nothing, retries like any failure and stops
// after its last attempt. Temporary mail failures follow the same limit.
func TestNotificationAccessFailureEndsAfterItsAttempts(t *testing.T) {
	p := newNoticePeers(t)
	_, user := resourceAccessScaleJoin(t, p.scalePlatformFixture, "Retry reader", idgen.New("retry-reader")+"@example.com", "member")
	issue := p.issue(t, "Readable", "public", p.data.Viewer)
	failure := &notificationAccessError{errors.New("the database is unavailable")}
	smtp := errors.New("the mail server is unavailable")
	for _, tc := range []struct {
		mode     string
		attempts int
		err      error
		// status is the stored outcome, last whether no attempt follows it.
		status string
		last   bool
	}{
		{"digest", 0, failure, "digest", false}, {"digest", notificationAccessAttempts - 2, failure, "digest", false}, {"digest", notificationAccessAttempts - 1, failure, "failed", true},
		{"digest", notificationAccessAttempts - 2, smtp, "digest", false}, {"digest", notificationAccessAttempts - 1, smtp, "failed", true},
		{"single", 0, failure, "failed", false}, {"single", notificationAccessAttempts - 2, failure, "failed", false}, {"single", notificationAccessAttempts - 1, failure, "failed", true},
		{"single", notificationAccessAttempts - 2, smtp, "failed", false}, {"single", notificationAccessAttempts - 1, smtp, "failed", true},
	} {
		notice := p.queue(t, user, tc.mode, issue)[0]
		delivery := domain.NotificationDelivery{ID: "delivery_" + notice.ID}
		if err := p.peers.stores[0].MutateNotificationDelivery(t.Context(), p.workspace, delivery.ID, func(item *domain.NotificationDelivery) error {
			item.Status, item.Attempts = "delivering", tc.attempts
			delivery = *item
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if tc.mode == "digest" {
			p.peers.servers[0].finishNotificationDigest(t.Context(), p.workspace, []domain.NotificationDelivery{delivery}, tc.err)
		} else {
			p.peers.servers[0].finishNotificationEmail(t.Context(), p.workspace, delivery, "failed", tc.err.Error(), tc.err)
		}
		if err := p.peers.stores[0].MutateNotificationDelivery(t.Context(), p.workspace, delivery.ID, func(item *domain.NotificationDelivery) error {
			if item.Status != tc.status || item.Attempts != tc.attempts+1 || item.Error != tc.err.Error() || (item.NextAttemptAt == nil) != tc.last {
				t.Errorf("%s after %d attempts and %v: %+v", tc.mode, tc.attempts, tc.err, *item)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
}

// Invitations, sign-in links and password mail go to people who are not, or
// not yet, members. The recipient check would refuse them, and they arrive.
func TestAccountMailIsNotJudgedByWorkspaceAccess(t *testing.T) {
	p := newNoticePeers(t)
	host, sink := p.peers.first.URL, p.sinks[0]
	_, outsider := platformDatabaseFixtureScaleRegisteredClient(t, p.resources, host, "Outside person", idgen.New("outside-person")+"@example.com")
	notice := domain.Notification{ID: "notice", RecipientID: outsider.ID, Type: "announcement"}
	if deliverable, err := p.peers.servers[0].deliverableNotifications(t.Context(), p.workspace, outsider.ID, []domain.Notification{notice}); err != nil || deliverable[notice.ID] {
		t.Fatalf("a person outside the workspace is deliverable=%v err=%v", deliverable[notice.ID], err)
	}
	sink.take()
	for _, tc := range []struct {
		name, subject string
		send          func()
	}{
		{"invitation", "invited", func() {
			authRequest[[]domain.Invitation](t, p.admin, http.MethodPost, host+"/api/workspaces/"+p.workspace+"/invitations", map[string]any{"emails": []string{outsider.Email}, "role": "member"}, "", http.StatusCreated)
		}},
		{"sign-in link", "sign in", func() {
			authRequest[map[string]any](t, authClient(t), http.MethodPost, host+"/api/auth/magic-link", map[string]string{"email": outsider.Email}, "", http.StatusOK)
		}},
		{"password reset", "password", func() {
			authRequest[map[string]any](t, authClient(t), http.MethodPost, host+"/api/auth/forgot-password", map[string]string{"email": outsider.Email}, "", http.StatusOK)
		}},
	} {
		tc.send()
		got := subjectsTo(t, sink.take(), outsider.Email)
		if !slices.ContainsFunc(got, func(subject string) bool { return strings.Contains(strings.ToLower(subject), tc.subject) }) {
			t.Errorf("%s: mail=%v", tc.name, got)
		}
	}
}
