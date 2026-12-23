package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

type applicationDeliveryFixture struct {
	s         *server
	handler   http.Handler
	receiver  *webhookReceiver
	app       domain.OAuthApplication
	installed domain.ApplicationInstallation
	workspace string
	team      domain.Team
	other     domain.Team
}

// newApplicationDeliveryFixture installs an application on one team. Attempts
// run only when a test starts them.
func newApplicationDeliveryFixture(t *testing.T) *applicationDeliveryFixture {
	t.Helper()
	enableConnectorSecrets(t)
	oldSlots := webhookDeliverySlots
	webhookDeliverySlots = make(chan struct{})
	t.Cleanup(func() { webhookDeliverySlots = oldSlots })
	f := &applicationDeliveryFixture{workspace: "test-workspace", receiver: newWebhookReceiver(t, http.StatusOK)}
	var seed domain.Bootstrap
	f.s, f.handler, seed, _ = webhookTestServer(t)
	if err := f.s.stopDeliveryScheduler(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.team = seed.Teams[0]
	f.other = requestJSON[domain.Team](t, f.handler, http.MethodPost, "/api/workspaces/test-workspace/teams", map[string]any{"name": "Second team", "key": "SEC"}, http.StatusCreated)
	f.app, _ = installableApplication(t, f.handler, f.receiver.server.URL, []string{"Issue", "Comment", "AppUserNotification", "AgentSessionEvent"})
	f.installed = requestJSON[struct {
		Application domain.ApplicationInstallation `json:"application"`
	}](t, f.handler, http.MethodPost, "/api/application-installations?workspace=test-workspace", map[string]any{
		"clientId": f.app.ClientID, "teamIds": []string{f.team.ID}, "scopes": []string{"read", "write", "app:assignable", "app:mentionable"}, "active": true,
	}, http.StatusOK).Application
	f.grant(t, false, f.team.ID)
	return f
}

// grant sets the application's teams and returns its refreshed webhook.
func (f *applicationDeliveryFixture) grant(t *testing.T, allPublic bool, teams ...string) domain.Webhook {
	t.Helper()
	next := f.installed
	next.AllPublicTeams, next.TeamIDs = allPublic, append([]string{}, teams...)
	slices.Sort(next.TeamIDs)
	requestJSON[any](t, f.handler, http.MethodPatch, "/api/application-installations/"+f.installed.ID+"?workspace=test-workspace", next, http.StatusOK)
	f.s.reconcileApplicationWebhooks(t.Context(), f.workspace)
	hook, ok := managedWebhook(f.s, f.app.ClientID)
	if !ok {
		t.Fatal("no managed webhook")
	}
	if !allPublic && !slices.Equal(hook.TeamIDs, next.TeamIDs) {
		t.Fatalf("webhook teams = %v, want %v", hook.TeamIDs, next.TeamIDs)
	}
	return hook
}

func (f *applicationDeliveryFixture) delivery(t *testing.T, hook domain.Webhook, eventID string) (domain.WebhookDelivery, bool) {
	t.Helper()
	page, err := f.s.store.WebhookDeliveries(t.Context(), store.WebhookDeliveryQuery{Workspace: f.workspace, WebhookID: hook.ID, Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range page.Items {
		if strings.HasPrefix(item.EventID, eventID) {
			full, err := f.s.store.WebhookDelivery(t.Context(), f.workspace, item.ID)
			if err != nil {
				t.Fatal(err)
			}
			return full, true
		}
	}
	return domain.WebhookDelivery{}, false
}

func (f *applicationDeliveryFixture) received(text string) int {
	f.receiver.mu.Lock()
	defer f.receiver.mu.Unlock()
	count := 0
	for _, item := range f.receiver.received {
		if strings.Contains(string(item.body), text) {
			count++
		}
	}
	return count
}

// An application's inbox deliveries name an issue or a comment only for a team
// the application may read. No team access is an empty list.
func TestApplicationNotificationDeliveriesFollowTeams(t *testing.T) {
	f := newApplicationDeliveryFixture(t)
	issue := requestJSON[domain.Issue](t, f.handler, http.MethodPost, "/api/issues?workspace=test-workspace", map[string]any{"title": "Notified issue", "teamId": f.team.ID}, http.StatusCreated)
	comment := requestJSON[domain.Comment](t, f.handler, http.MethodPost, "/api/issues/"+issue.ID+"/comments?workspace=test-workspace", map[string]any{"body": "Notified comment"}, http.StatusCreated)
	viewer := f.s.store.Bootstrap().Viewer
	for index, spec := range []struct {
		name      string
		allPublic bool
		teams     []string
		sent      bool
	}{
		{"the issue's team", false, []string{f.team.ID}, true},
		{"all public teams", true, nil, true},
		{"another team", false, []string{f.other.ID}, false},
		{"no team", false, nil, false},
	} {
		t.Run(spec.name, func(t *testing.T) {
			hook := f.grant(t, spec.allPublic, spec.teams...)
			id := "app-inbox-" + string(rune('a'+index))
			now := time.Now().UTC()
			if err := f.s.store.MutateWorkspace(workspaceFixtureContext(t.Context()), f.workspace, "notification.fixture", id, nil, func(data *domain.Bootstrap) error {
				data.Notifications = append(data.Notifications, domain.Notification{
					ID: id, RecipientID: f.installed.UserID, Category: "mentions", IssueID: issue.ID, CommentID: comment.ID, Actor: viewer, CreatedAt: now, UpdatedAt: now,
				})
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			f.s.sweepAppUserNotifications(t.Context(), f.workspace, now)
			f.s.dispatchAppAssignmentNotifications(f.workspace, domain.DomainEvent{
				ID: id + "-assigned", Type: "issue.updated", AggregateID: issue.ID, ActorID: viewer.ID, CreatedAt: now, PreviousValues: json.RawMessage(`{"assignee":null}`),
			}, map[string]any{"assignee": map[string]any{"id": f.installed.UserID}})
			for event, text := range map[string]string{"notification:" + id + ":": "Notified comment", "notification:" + id + "-assigned": "Notified issue"} {
				delivery, found := f.delivery(t, hook, event)
				if found != spec.sent {
					t.Errorf("%s queued=%t, want %t", event, found, spec.sent)
				}
				if spec.sent && !strings.Contains(string(delivery.Payload), text) {
					t.Errorf("%s misses %q: %s", event, text, delivery.Payload)
				}
				if !spec.sent && strings.Contains(string(delivery.Payload), "Notified") {
					t.Errorf("%s carries the text of a team the application cannot read: %s", event, delivery.Payload)
				}
			}
		})
	}
}

// A queued, retried or repeated delivery is sent while the application may
// still read the event's team.
func TestApplicationDeliveriesUseCurrentTeams(t *testing.T) {
	f := newApplicationDeliveryFixture(t)
	issue := requestJSON[domain.Issue](t, f.handler, http.MethodPost, "/api/issues?workspace=test-workspace", map[string]any{"title": "Delivered issue", "teamId": f.team.ID}, http.StatusCreated)
	enqueue := func(t *testing.T, hook domain.Webhook, name string) domain.WebhookDelivery {
		t.Helper()
		f.s.enqueueWebhookEvent(t.Context(), f.workspace, []domain.Webhook{hook}, webhookEvent{
			eventID: name, eventType: "issue.updated", resource: "issues", legacy: "issues", action: "update", createdAt: time.Now().UTC(),
			data: json.RawMessage(`{"id":"` + issue.ID + `","teamId":"` + f.team.ID + `","title":"Text of ` + name + `"}`), payload: json.RawMessage(`{"teamId":"` + f.team.ID + `"}`),
			teamIDs: []string{f.team.ID}, publicTeamIDs: []string{f.team.ID},
		})
		delivery, found := f.delivery(t, hook, name)
		if !found || delivery.Status != domain.WebhookDeliveryPending {
			t.Fatalf("%s was not queued: %+v", name, delivery)
		}
		return delivery
	}
	run := func(t *testing.T, delivery domain.WebhookDelivery, at time.Time) domain.WebhookDelivery {
		t.Helper()
		result, claimed := f.s.runWebhookDelivery(t.Context(), delivery.ID, at)
		if !claimed {
			t.Fatalf("delivery %s was not due: %+v", delivery.EventID, result)
		}
		return result
	}
	for _, spec := range []struct {
		name  string
		teams []string
		sent  bool
	}{
		{"same", []string{f.team.ID}, true},
		{"wider", []string{f.team.ID, f.other.ID}, true},
		{"other", []string{f.other.ID}, false},
		{"none", nil, false},
	} {
		check := func(t *testing.T, name string, got domain.WebhookDelivery, before int) {
			t.Helper()
			sent := f.received("Text of "+name) - before
			if spec.sent && (sent != 1 || got.Status != domain.WebhookDeliverySucceeded) || !spec.sent && (sent != 0 || got.Status != domain.WebhookDeliveryCanceled) {
				t.Errorf("sent %d times, status=%s error=%q, want sent=%t", sent, got.Status, got.Error, spec.sent)
			}
		}
		t.Run(spec.name+"/first attempt", func(t *testing.T) {
			name := "first-" + spec.name
			delivery := enqueue(t, f.grant(t, false, f.team.ID), name)
			f.grant(t, false, spec.teams...)
			check(t, name, run(t, delivery, time.Now().UTC()), 0)
		})
		t.Run(spec.name+"/retry", func(t *testing.T) {
			name := "retry-" + spec.name
			delivery := enqueue(t, f.grant(t, false, f.team.ID), name)
			f.receiver.setStatus(http.StatusInternalServerError)
			failed := run(t, delivery, time.Now().UTC())
			f.receiver.setStatus(http.StatusOK)
			if failed.Status != domain.WebhookDeliveryRetrying || failed.NextAttemptAt == nil || f.received("Text of "+name) != 1 {
				t.Fatalf("first attempt: %+v", failed)
			}
			f.grant(t, false, spec.teams...)
			check(t, name, run(t, delivery, failed.NextAttemptAt.Add(time.Second)), 1)
		})
		t.Run(spec.name+"/repeated by an admin", func(t *testing.T) {
			name := "again-" + spec.name
			hook := f.grant(t, false, f.team.ID)
			delivery := enqueue(t, hook, name)
			if first := run(t, delivery, time.Now().UTC()); first.Status != domain.WebhookDeliverySucceeded || f.received("Text of "+name) != 1 {
				t.Fatalf("first attempt: %+v", first)
			}
			f.grant(t, false, spec.teams...)
			r := httptest.NewRequest(http.MethodPost, "/api/webhooks/"+hook.ID+"/deliveries/"+delivery.ID+"/redeliver?workspace=test-workspace", nil)
			w := httptest.NewRecorder()
			f.handler.ServeHTTP(w, r)
			sent, want := f.received("Text of "+name)-1, 0
			if spec.sent {
				want = 1
			}
			if sent != want || (w.Code == http.StatusOK) != spec.sent {
				t.Errorf("repeat status=%d, sent %d times, want %d: %.200s", w.Code, sent, want, w.Body.String())
			}
		})
	}
}

// A delivery queued before its teams were recorded names them in its body.
func TestApplicationDeliveriesWithoutRecordedTeams(t *testing.T) {
	f := newApplicationDeliveryFixture(t)
	issue := requestJSON[domain.Issue](t, f.handler, http.MethodPost, "/api/issues?workspace=test-workspace", map[string]any{"title": "Earlier issue", "teamId": f.team.ID}, http.StatusCreated)
	for _, spec := range []struct {
		eventType, body string
		withoutTeam     bool
	}{
		{"Issue", `{"type":"Issue","action":"update","data":{"id":"` + issue.ID + `","teamId":"` + f.team.ID + `"}`, false},
		{"AppUserNotification", `{"type":"AppUserNotification","appUserId":"` + f.installed.UserID + `","notification":{"issueId":"` + issue.ID + `","issue":{"id":"` + issue.ID + `","teamId":"` + f.team.ID + `"}}`, false},
		{"AgentSessionEvent", `{"type":"AgentSessionEvent","appUserId":"` + f.installed.UserID + `","agentSession":{"issueId":"` + issue.ID + `","teamId":"` + f.team.ID + `"}`, false},
		{"AppUserNotification", `{"type":"AppUserNotification","appUserId":"` + f.installed.UserID + `","notification":{"type":"issueMention"}`, true},
		{"PermissionChange", `{"type":"PermissionChange","data":{"teamIds":[]}`, true},
	} {
		for _, granted := range []bool{true, false} {
			teams := []string{}
			if granted {
				teams = append(teams, f.team.ID)
			}
			hook := f.grant(t, false, teams...)
			text := "earlier-" + strings.ToLower(spec.eventType) + "-" + map[bool]string{true: "granted", false: "removed"}[granted] + map[bool]string{true: "-plain", false: "-team"}[spec.withoutTeam]
			t.Run(text, func(t *testing.T) {
				now := time.Now().UTC()
				delivery := domain.WebhookDelivery{
					ID: webhookDeliveryID(hook.ID, text), WorkspaceKey: f.workspace, WebhookID: hook.ID, SecretRef: webhookSecretRef(hook), Kind: domain.WebhookDeliveryKindEvent,
					EventID: text, EventType: spec.eventType, URL: hook.URL, Payload: json.RawMessage(spec.body + `,"marker":"` + text + `"}`), MaxAttempts: 1, CreatedAt: now, NextAttemptAt: &now,
				}
				if inserted, err := f.s.store.EnqueueWebhookDelivery(t.Context(), delivery); err != nil || !inserted {
					t.Fatalf("queue: inserted=%t err=%v", inserted, err)
				}
				result, claimed := f.s.runWebhookDelivery(t.Context(), delivery.ID, now)
				want, status := 0, domain.WebhookDeliveryCanceled
				if granted || spec.withoutTeam {
					want, status = 1, domain.WebhookDeliverySucceeded
				}
				if sent := f.received(text); !claimed || sent != want || result.Status != status {
					t.Errorf("claimed=%t sent=%d status=%s error=%q, want %d %s", claimed, sent, result.Status, result.Error, want, status)
				}
			})
		}
	}
}

// Events of a public team created a moment ago reach an application with all
// public teams, also when its managed webhook does not list the team yet.
func TestApplicationDeliveriesOfANewPublicTeam(t *testing.T) {
	f := newApplicationDeliveryFixture(t)
	viewer := f.s.store.Bootstrap().Viewer
	assign := func(t *testing.T, hook domain.Webhook, team domain.Team, name string) (domain.WebhookDelivery, bool) {
		t.Helper()
		issue := requestJSON[domain.Issue](t, f.handler, http.MethodPost, "/api/issues?workspace=test-workspace", map[string]any{"title": "Title of " + name, "teamId": team.ID}, http.StatusCreated)
		f.s.dispatchAppAssignmentNotifications(f.workspace, domain.DomainEvent{
			ID: name, Type: "issue.updated", AggregateID: issue.ID, ActorID: viewer.ID, CreatedAt: time.Now().UTC(), PreviousValues: json.RawMessage(`{"assignee":null}`),
		}, map[string]any{"assignee": map[string]any{"id": f.installed.UserID}})
		return f.delivery(t, hook, "notification:"+name)
	}
	empty := func(t *testing.T, hook domain.Webhook) {
		t.Helper()
		if err := f.s.store.MutateWorkspace(workspaceFixtureContext(t.Context()), f.workspace, "webhook.fixture", hook.ID, nil, func(data *domain.Bootstrap) error {
			for index := range data.Webhooks {
				if data.Webhooks[index].ID == hook.ID {
					data.Webhooks[index].TeamIDs = []string{}
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	sent := func(t *testing.T, delivery domain.WebhookDelivery, name string) {
		t.Helper()
		result, claimed := f.s.runWebhookDelivery(t.Context(), delivery.ID, time.Now().UTC())
		if !claimed || result.Status != domain.WebhookDeliverySucceeded || f.received("Title of "+name) != 1 {
			t.Errorf("claimed=%t status=%s error=%q", claimed, result.Status, result.Error)
		}
	}
	hook := f.grant(t, true)
	created := requestJSON[domain.Team](t, f.handler, http.MethodPost, "/api/workspaces/test-workspace/teams", map[string]any{"name": "New team", "key": "NEW"}, http.StatusCreated)

	t.Run("before the first reconcile", func(t *testing.T) {
		empty(t, hook)
		delivery, found := assign(t, hook, created, "unlisted")
		if !found {
			t.Fatal("the assignment was not queued")
		}
		empty(t, hook)
		sent(t, delivery, "unlisted")
	})
	t.Run("after the reconcile", func(t *testing.T) {
		hook := f.grant(t, true)
		if !slices.Contains(hook.TeamIDs, created.ID) {
			t.Fatalf("webhook teams = %v, want the new team %s", hook.TeamIDs, created.ID)
		}
		delivery, found := assign(t, hook, created, "listed")
		if !found {
			t.Fatal("the assignment was not queued")
		}
		sent(t, delivery, "listed")
	})
	t.Run("without teams", func(t *testing.T) {
		if delivery, found := assign(t, f.grant(t, false), created, "withheld"); found {
			t.Errorf("an application without teams got %s", delivery.Payload)
		}
	})
}

// A session keeps the team it was started in. Its events carry the present
// issue, so they also follow the team the issue has moved to.
func TestAgentSessionDeliveriesFollowAMovedIssue(t *testing.T) {
	f := newApplicationDeliveryFixture(t)
	both := []string{f.team.ID, f.other.ID}
	started := func(t *testing.T, name string) domain.AgentTask {
		t.Helper()
		issue := requestJSON[domain.Issue](t, f.handler, http.MethodPost, "/api/issues?workspace=test-workspace", map[string]any{"title": "Before " + name, "teamId": f.team.ID}, http.StatusCreated)
		task, err := f.s.store.CreateAgentInitiatedTask(t.Context(), domain.AgentTask{ID: "session-" + name, WorkspaceKey: f.workspace, IssueID: issue.ID, TeamID: f.team.ID, AppUserID: f.installed.UserID, CreatorID: f.installed.UserID, Prompt: "Prompt"})
		if err != nil {
			t.Fatal(err)
		}
		moved := requestJSON[domain.Issue](t, f.handler, http.MethodPatch, "/api/issues/"+issue.ID+"?workspace=test-workspace", map[string]any{"title": "Text of " + name, "teamId": f.other.ID}, http.StatusOK)
		if moved.Team.ID != f.other.ID {
			t.Fatalf("issue team = %s, want %s", moved.Team.ID, f.other.ID)
		}
		return task
	}
	// With sign-in on, the issue is read again within the application's teams
	// before its event is written.
	for name, teams := range map[string][]string{"readable": both, "unreadable": {f.team.ID}} {
		t.Run("first/"+name, func(t *testing.T) {
			task := started(t, "first-"+name)
			hook := f.grant(t, false, teams...)
			f.s.authDisabled = false
			f.s.deliverApplicationTask(t.Context(), task)
			f.s.authDisabled = true
			delivery, found := f.delivery(t, hook, task.ID)
			if found != (name == "readable") || found && !strings.Contains(string(delivery.Payload), "Text of first-"+name) {
				t.Errorf("event written=%t: %s", found, delivery.Payload)
			}
		})
	}
	for name, spec := range map[string]struct {
		teams  []string
		status int
	}{
		"same teams":               {both, http.StatusOK},
		"without the issue's team": {[]string{f.team.ID}, http.StatusConflict},
		"without its first team":   {[]string{f.other.ID}, http.StatusConflict},
	} {
		t.Run("repeated/"+name, func(t *testing.T) {
			name = strings.ReplaceAll(strings.ReplaceAll(name, " ", "-"), "'", "")
			task := started(t, name)
			hook := f.grant(t, false, both...)
			f.s.deliverApplicationTask(t.Context(), task)
			delivery, found := f.delivery(t, hook, task.ID)
			if !found || f.received("Text of "+name) != 1 {
				t.Fatalf("first event written=%t: %+v", found, delivery)
			}
			f.grant(t, false, spec.teams...)
			w := httptest.NewRecorder()
			f.handler.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/webhooks/"+hook.ID+"/deliveries/"+delivery.ID+"/redeliver?workspace=test-workspace", nil))
			sent, want := f.received("Text of "+name)-1, 0
			if spec.status == http.StatusOK {
				want = 1
			}
			if sent != want || w.Code != spec.status {
				t.Errorf("repeat status=%d, sent %d times, want %d and %d: %.200s", w.Code, sent, spec.status, want, w.Body.String())
			}
		})
	}
}
