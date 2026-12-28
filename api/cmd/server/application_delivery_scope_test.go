package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	appconfig "flow/api/internal/config"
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

// selectedFixtureStore opens a fresh database of the selected kind with the
// test fixture.
func selectedFixtureStore(t *testing.T) *store.SQLiteStore {
	t.Helper()
	repo, err := store.OpenDatabase(selectedFixtureConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { repo.Close() })
	return repo
}

func selectedFixtureConfig(t *testing.T) store.DatabaseConfig {
	t.Helper()
	config := metadataPrepareDatabase(t)
	config.FixtureProfile, config.FixturePassword = "test", "test-password"
	if config.Driver == "sqlite" {
		config.MaxOpenConns = 1
	}
	return config
}

// newApplicationDeliveryFixture installs an application on one team, in a fresh
// database of the selected kind. Attempts run only when a test starts them.
func newApplicationDeliveryFixture(t *testing.T) *applicationDeliveryFixture {
	t.Helper()
	enableConnectorSecrets(t)
	oldSlots := webhookDeliverySlots
	webhookDeliverySlots = make(chan struct{})
	t.Cleanup(func() { webhookDeliverySlots = oldSlots })
	f := &applicationDeliveryFixture{workspace: "test-workspace", receiver: newWebhookReceiver(t, http.StatusOK)}
	repo := selectedFixtureStore(t)
	f.s = &server{store: repo, uploadPath: t.TempDir(), authDisabled: true, allowedOrigin: "https://flow.example"}
	f.handler = newTestHandler(t, f.s)
	seed, _ := repo.BootstrapFor(f.workspace)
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
			f.s.dispatchAppAssignmentNotifications(t.Context(), f.workspace, domain.DomainEvent{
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
	repeat := func(t *testing.T, hook domain.Webhook, delivery domain.WebhookDelivery, name string, allowed bool, before int) {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, "/api/webhooks/"+hook.ID+"/deliveries/"+delivery.ID+"/redeliver?workspace=test-workspace", nil)
		w := httptest.NewRecorder()
		f.handler.ServeHTTP(w, r)
		sent, want := f.received("Text of "+name)-before, 0
		if allowed {
			want = 1
		}
		if sent != want || (w.Code == http.StatusOK) != allowed {
			t.Errorf("repeat status=%d, sent %d times, want %d: %.200s", w.Code, sent, want, w.Body.String())
		}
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
			repeat(t, hook, delivery, name, spec.sent, 1)
		})
		// The worker stops after its claim. Another one takes over when the
		// lease ends, and checks again under its own.
		interrupted := func(t *testing.T, name string) (domain.Webhook, domain.WebhookDelivery, time.Time) {
			t.Helper()
			hook := f.grant(t, false, f.team.ID)
			delivery, now := enqueue(t, hook, name), time.Now().UTC()
			first, claimed, err := f.s.store.ClaimWebhookDelivery(t.Context(), delivery.ID, now, webhookDeliveryLease)
			if err != nil || !claimed {
				t.Fatalf("claimed=%t (%v)", claimed, err)
			}
			f.grant(t, false, spec.teams...)
			return hook, first, now
		}
		t.Run(spec.name+"/interrupted", func(t *testing.T) {
			name := "interrupted-" + spec.name
			hook, first, now := interrupted(t, name)
			now = now.Add(webhookDeliveryLease)
			second, claimed, err := f.s.store.ClaimWebhookDelivery(t.Context(), first.ID, now, webhookDeliveryLease)
			if err != nil || !claimed {
				t.Fatalf("not taken over: claimed=%t (%v)", claimed, err)
			}
			if !spec.sent {
				// The first worker goes on: its refusal is not the current worker's.
				_, err := f.s.attemptWebhookDelivery(t.Context(), first, now)
				if stored, _ := f.delivery(t, hook, name); !errors.Is(err, store.ErrIssueVersion) || stored.Status != domain.WebhookDeliveryDelivering {
					t.Errorf("refusal under an ended lease: %v, status=%s", err, stored.Status)
				}
			}
			got, err := f.s.attemptWebhookDelivery(t.Context(), second, now)
			if err != nil {
				t.Fatal(err)
			}
			check(t, name, got, 0)
			if _, err := f.s.store.CompleteWebhookDeliveryAttempt(t.Context(), first, store.WebhookDeliveryOutcome{Error: "late", At: now}); !errors.Is(err, store.ErrIssueVersion) {
				t.Errorf("late result of the first worker: %v", err)
			}
			stored, _ := f.delivery(t, hook, name)
			check(t, name, stored, 0)
			if !spec.sent && (stored.Error != "The application no longer has access to the event's team" || stored.Attempt != 0 || stored.NextAttemptAt != nil) {
				t.Errorf("refused delivery shows error=%q attempt=%d next=%v", stored.Error, stored.Attempt, stored.NextAttemptAt)
			}
		})
		t.Run(spec.name+"/interrupted and repeated by an admin", func(t *testing.T) {
			name := "interrupted-again-" + spec.name
			hook, first, _ := interrupted(t, name)
			repeat(t, hook, first, name, spec.sent, 0)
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
		f.s.dispatchAppAssignmentNotifications(t.Context(), f.workspace, domain.DomainEvent{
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

// present changes the installation's teams while the managed webhook still has
// those of the last reconcile.
func (f *applicationDeliveryFixture) present(t *testing.T, check func(), teams ...string) {
	t.Helper()
	applicationWebhookReconcile.Lock()
	defer applicationWebhookReconcile.Unlock()
	next := f.installed
	next.AllPublicTeams, next.TeamIDs = false, append([]string{}, teams...)
	requestJSON[any](t, f.handler, http.MethodPatch, "/api/application-installations/"+f.installed.ID+"?workspace=test-workspace", next, http.StatusOK)
	check()
}

// An attempt asks the installation for its teams, not the managed webhook,
// which learns of a change later.
func TestApplicationDeliveriesDoNotWaitForTheReconcile(t *testing.T) {
	f := newApplicationDeliveryFixture(t)
	viewer := f.s.store.Bootstrap().Viewer
	for name, spec := range map[string]struct {
		teams []string
		sent  bool
	}{"kept": {[]string{f.team.ID, f.other.ID}, true}, "taken": {[]string{f.other.ID}, false}} {
		// The reconcile of the case before can have run since.
		hook := f.grant(t, false, f.team.ID)
		f.present(t, func() {
			current, err := f.s.store.WebhookForDelivery(t.Context(), f.workspace, hook.ID)
			if err != nil || !slices.Equal(current.TeamIDs, []string{f.team.ID}) {
				t.Fatalf("webhook teams = %v (%v)", current.TeamIDs, err)
			}
			reason, err := f.s.webhookDeliveryRejection(t.Context(), current, domain.WebhookDelivery{WorkspaceKey: f.workspace, Kind: domain.WebhookDeliveryKindEvent, EventType: "Issue", PublicTeamIDs: []string{f.team.ID}})
			if err != nil || (reason == "") != spec.sent {
				t.Errorf("%s: rejection %q (%v), want sent=%t", name, reason, err, spec.sent)
			}
			for _, team := range []domain.Team{f.team, f.other} {
				event := name + "-" + team.Key
				issue := requestJSON[domain.Issue](t, f.handler, http.MethodPost, "/api/issues?workspace=test-workspace", map[string]any{"title": "Title of " + event, "teamId": team.ID}, http.StatusCreated)
				f.s.dispatchAppAssignmentNotifications(t.Context(), f.workspace, domain.DomainEvent{
					ID: event, Type: "issue.updated", AggregateID: issue.ID, ActorID: viewer.ID, CreatedAt: time.Now().UTC(), PreviousValues: json.RawMessage(`{"assignee":null}`),
				}, map[string]any{"assignee": map[string]any{"id": f.installed.UserID}})
				if _, queued := f.delivery(t, hook, "notification:"+event); queued != slices.Contains(spec.teams, team.ID) {
					t.Errorf("%s: queued=%t with teams %v", event, queued, spec.teams)
				}
			}
		}, spec.teams...)
	}
}

// Another workspace that is not loaded on this server holds up no delivery. The
// application's own workspace and its registration are still needed.
func TestApplicationDeliveriesDoNotNeedEveryWorkspace(t *testing.T) {
	type attempt func(name string, team domain.Team, failRegistry bool) (string, domain.WebhookDelivery, error)
	// start leaves one other workspace unloaded, after prepare.
	start := func(t *testing.T, prepare func(f *applicationDeliveryFixture)) (*applicationDeliveryFixture, attempt) {
		t.Helper()
		f := newApplicationDeliveryFixture(t)
		if !f.s.store.BoundedMetadataEnabled() {
			t.Skip("workspaces are always complete")
		}
		hook := f.grant(t, false, f.team.ID)
		const foreign = "not-loaded"
		requestJSON[any](t, f.handler, http.MethodPost, "/api/workspaces", map[string]any{"name": "Not loaded", "urlKey": foreign}, http.StatusCreated)
		if prepare != nil {
			prepare(f)
		}
		if err := f.s.store.WithdrawInstalledWorkspaceForTesting(foreign); err != nil {
			t.Fatal(err)
		}
		return f, func(name string, team domain.Team, failRegistry bool) (string, domain.WebhookDelivery, error) {
			t.Helper()
			current, err := f.s.store.WebhookForDelivery(t.Context(), f.workspace, hook.ID)
			if err != nil {
				t.Fatal(err)
			}
			delivery := domain.WebhookDelivery{ID: "whd-" + name, WorkspaceKey: f.workspace, WebhookID: hook.ID, URL: hook.URL, SecretRef: webhookSecretRef(hook), Kind: domain.WebhookDeliveryKindEvent, EventID: name, EventType: "Issue", Action: "update", Payload: json.RawMessage(`{"name":"` + name + `"}`), MaxAttempts: 3, PublicTeamIDs: []string{team.ID}}
			if _, err := f.s.store.EnqueueWebhookDelivery(t.Context(), delivery); err != nil {
				t.Fatal(err)
			}
			check := func(run func(context.Context)) {
				if !failRegistry {
					run(t.Context())
					return
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				run(store.WithSQLStatementObserver(ctx, func(query string) {
					if strings.Contains(query, "SELECT w.workspace_key,w.workspace_id,") && strings.Contains(query, "field='oauthApplications'") {
						cancel()
					}
				}))
				if ctx.Err() == nil {
					t.Fatal("did not check the live application registry")
				}
			}
			var reason string
			var checkErr error
			check(func(ctx context.Context) { reason, checkErr = f.s.webhookDeliveryRejection(ctx, current, delivery) })
			check(func(ctx context.Context) { f.s.runWebhookDelivery(ctx, delivery.ID, time.Now().UTC().Add(time.Second)) })
			if delivery, err = f.s.store.WebhookDelivery(t.Context(), f.workspace, delivery.ID); err != nil {
				t.Fatal(err)
			}
			return reason, delivery, checkErr
		}
	}
	retried := func(t *testing.T, f *applicationDeliveryFixture, attempt attempt, name string) {
		t.Helper()
		reason, delivery, err := attempt(name, f.team, true)
		if !errors.Is(err, context.Canceled) || reason != "" || delivery.Status == domain.WebhookDeliveryCanceled || delivery.CompletedAt != nil || f.received(name) != 0 {
			t.Errorf("rejection %q (%v), status %s", reason, err, delivery.Status)
		}
	}
	t.Run("another workspace", func(t *testing.T) {
		f, attempt := start(t, nil)
		if reason, delivery, err := attempt("foreign-withdrawn", f.team, false); err != nil || reason != "" || delivery.Status != domain.WebhookDeliverySucceeded || f.received("foreign-withdrawn") != 1 {
			t.Errorf("a team with access: rejection %q (%v), status %s", reason, err, delivery.Status)
		}
		if reason, delivery, err := attempt("foreign-team", f.other, false); err != nil || reason == "" || delivery.Status != domain.WebhookDeliveryCanceled {
			t.Errorf("a team without access: rejection %q (%v), status %s", reason, err, delivery.Status)
		}
		// The installed directory needs every workspace. The live lookup
		// can still verify the registration in the database.
		read, err := f.s.store.BeginApplicationAccessRead(t.Context(), f.installed.UserID, "user")
		if read != nil {
			read.Close()
		}
		if !errors.Is(err, store.ErrBoundedMetadataCoverage) {
			t.Errorf("installed directory: %v", err)
		}
		app, release, err := f.s.applicationAccessRead(t.Context(), f.installed.UserID, "user")
		defer release()
		if err != nil || !app.Active || app.ClientID != f.app.ClientID || app.Name != f.app.Name {
			t.Errorf("live registration: %v", err)
		}
	})
	t.Run("the registration's workspace", func(t *testing.T) {
		f, attempt := start(t, func(f *applicationDeliveryFixture) {
			if err := f.s.store.MutateWorkspace(workspaceFixtureContext(t.Context()), f.workspace, "content.fixture", "registration", nil, func(data *domain.Bootstrap) error {
				data.OAuthApplications = slices.DeleteFunc(data.OAuthApplications, func(app domain.OAuthApplication) bool { return app.ClientID == f.app.ClientID })
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
		retried(t, f, attempt, "registration-unread")
		if reason, delivery, err := attempt("registration-not-found", f.team, false); err != nil || reason == "" || delivery.Status != domain.WebhookDeliveryCanceled || f.received("registration-not-found") != 0 {
			t.Errorf("removed registration: rejection %q (%v), status %s", reason, err, delivery.Status)
		}
	})
	t.Run("the application's own workspace", func(t *testing.T) {
		f, attempt := start(t, nil)
		if err := f.s.store.WithdrawInstalledWorkspaceForTesting(f.workspace); err != nil {
			t.Fatal(err)
		}
		retried(t, f, attempt, "home-unread")
		if reason, delivery, err := attempt("home-withdrawn", f.team, false); err != nil || reason != "" || delivery.Status != domain.WebhookDeliverySucceeded || f.received("home-withdrawn") != 1 {
			t.Errorf("live home: rejection %q (%v), status %s", reason, err, delivery.Status)
		}
	})
}

// A notification whose issue could not be read is queued without its content.
// Each attempt looks for the issue's team then.
func TestApplicationNotificationsOfAnUnreadIssue(t *testing.T) {
	f := newApplicationDeliveryFixture(t)
	hook := f.grant(t, false, f.team.ID)
	issues := map[string]string{"removed": "no-such-issue"}
	for name, team := range map[string]string{"own": f.team.ID, "foreign": f.other.ID} {
		issues[name] = requestJSON[domain.Issue](t, f.handler, http.MethodPost, "/api/issues?workspace=test-workspace", map[string]any{"title": "Title of " + name, "teamId": team}, http.StatusCreated).ID
	}
	f.s.queueAppUserNotification(t.Context(), f.workspace, f.s.store.MustWorkspaceID(f.workspace), hook, f.installed, "issueUnassignedFromYou", "removed", map[string]any{"issueId": issues["removed"]}, issues["removed"], "", false)
	delivery, found := f.delivery(t, hook, "notification:removed")
	if !found || delivery.PublicTeamIDs != nil {
		t.Fatalf("queued=%t teams=%v, want unrecorded teams", found, delivery.PublicTeamIDs)
	}
	current, err := f.s.store.WebhookForDelivery(t.Context(), f.workspace, hook.ID)
	if err != nil {
		t.Fatal(err)
	}
	for name, id := range issues {
		delivery.Payload = json.RawMessage(`{"appUserId":"` + f.installed.UserID + `","notification":{"issueId":"` + id + `"}}`)
		reason, err := f.s.webhookDeliveryRejection(t.Context(), current, delivery)
		if err != nil || (reason == "") != (name == "own") {
			t.Errorf("%s: rejection %q (%v)", name, reason, err)
		}
	}
}

// A session event needs the session's team and access to its resource, which
// for a project or a document is one of the resource's teams.
func TestAgentSessionDeliveriesJudgeTheirResource(t *testing.T) {
	f := newApplicationDeliveryFixture(t)
	team := func(name, key string, private bool) string {
		return requestJSON[domain.Team](t, f.handler, http.MethodPost, "/api/workspaces/test-workspace/teams", map[string]any{"name": name, "key": key, "private": private}, http.StatusCreated).ID
	}
	own, other, third, closed := f.team.ID, f.other.ID, team("Third team", "THI", false), team("Closed team", "CLO", true)
	for _, spec := range []struct {
		name     string
		granted  []string
		resource map[string]any
		sent     bool
	}{
		{"issue of a granted team", []string{own, other}, map[string]any{"issue": domain.Issue{ID: "i", Team: domain.Team{ID: other}}}, true},
		{"issue of another team", []string{own}, map[string]any{"issue": domain.Issue{ID: "i", Team: domain.Team{ID: other}}}, false},
		{"project with one granted team", []string{own, other}, map[string]any{"project": domain.Project{ID: "p", TeamIDs: []string{other, third}}}, true},
		{"project without a granted team", []string{own}, map[string]any{"project": domain.Project{ID: "p", TeamIDs: []string{other, third}}}, false},
		{"project without the session's team", []string{other}, map[string]any{"project": domain.Project{ID: "p", TeamIDs: []string{own, other}}}, false},
		{"document with one granted team", []string{own, other}, map[string]any{"document": domain.Document{ID: "d", TeamIDs: []string{other, third}}}, true},
		{"document of another team's issue", []string{own}, map[string]any{"document": domain.Document{ID: "d", IssueTeamID: third, InheritedTeamIDs: []string{third}}}, false},
		{"document of granted teams' projects", []string{own, other}, map[string]any{"document": domain.Document{ID: "d", InheritedTeamIDs: []string{own, other}}}, true},
		{"document closed by another team", []string{own, other}, map[string]any{"document": domain.Document{ID: "d", InheritedTeamIDs: []string{other, closed}}}, false},
		{"document closed by a granted team", []string{own, closed}, map[string]any{"document": domain.Document{ID: "d", InheritedTeamIDs: []string{other, closed}}}, true},
	} {
		t.Run(spec.name, func(t *testing.T) {
			hook := f.grant(t, false, spec.granted...)
			current, err := f.s.store.WebhookForDelivery(t.Context(), f.workspace, hook.ID)
			if err != nil {
				t.Fatal(err)
			}
			spec.resource["teamId"] = own
			body, err := json.Marshal(map[string]any{"appUserId": f.installed.UserID, "agentSession": spec.resource})
			if err != nil {
				t.Fatal(err)
			}
			recorded := domain.WebhookDelivery{WorkspaceKey: f.workspace, Kind: domain.WebhookDeliveryKindEvent, EventType: "AgentSessionEvent", Payload: body, PublicTeamIDs: []string{own}}
			earlier := recorded
			earlier.PublicTeamIDs = nil
			for name, delivery := range map[string]domain.WebhookDelivery{"recorded": recorded, "earlier": earlier} {
				reason, err := f.s.webhookDeliveryRejection(t.Context(), current, delivery)
				if err != nil || (reason == "") != spec.sent {
					t.Errorf("%s: rejection %q (%v), want sent=%t", name, reason, err, spec.sent)
				}
			}
		})
	}
}

// A read that fails while a delivery's teams are looked up is tried again. It
// never decides about the delivery.
func TestDeliveryTeamsAreNotDecidedByAFailedRead(t *testing.T) {
	f := newApplicationDeliveryFixture(t)
	issue := requestJSON[domain.Issue](t, f.handler, http.MethodPost, "/api/issues?workspace=test-workspace", map[string]any{"title": "Looked up", "teamId": f.team.ID}, http.StatusCreated)
	hook := f.grant(t, false, f.team.ID)
	current, err := f.s.store.WebhookForDelivery(t.Context(), f.workspace, hook.ID)
	if err != nil {
		t.Fatal(err)
	}
	plain := domain.Webhook{ID: "plain", URL: "https://example.com/plain", Enabled: true}
	for kind, body := range map[string]string{
		"IssueRelation":       `{"eventType":"issue.relation_added","data":{"issueId":"` + issue.ID + `","relatedIssueId":"` + issue.ID + `"}}`,
		"CustomerNeed":        `{"eventType":"customer_request.created","data":{"id":"request","issueId":"` + issue.ID + `"}}`,
		"AppUserNotification": `{"notification":{"issueId":"` + issue.ID + `"}}`,
	} {
		for name, webhook := range map[string]domain.Webhook{"application": current, "workspace": plain} {
			if kind == "AppUserNotification" && name == "workspace" {
				continue
			}
			check := func(failAt int) (string, error, int) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				count := 0
				ctx = store.WithSQLStatementObserver(ctx, func(string) {
					if count++; count == failAt {
						cancel()
					}
				})
				reason, err := f.s.webhookDeliveryRejection(ctx, webhook, domain.WebhookDelivery{WorkspaceKey: f.workspace, Kind: domain.WebhookDeliveryKindEvent, EventType: kind, Payload: json.RawMessage(body)})
				return reason, err, count
			}
			reason, err, statements := check(0)
			if err != nil || reason != "" || statements == 0 {
				t.Fatalf("%s to %s: rejection %q (%v) after %d statements", kind, name, reason, err, statements)
			}
			for failAt := 1; failAt <= statements; failAt++ {
				if reason, err, _ := check(failAt); err == nil && reason != "" {
					t.Errorf("%s to %s: statement %d of %d failed and the delivery was refused: %s", kind, name, failAt, statements, reason)
				}
			}
		}
	}
}

func TestApplicationTaskAccessOnReplicaBehind(t *testing.T) {
	f := newApplicationDeliveryFixture(t)
	f.grant(t, true)
	peer, err := f.s.store.BoundedMetadataViewForWorkspacesForTesting(t.Context(), f.workspace)
	if err != nil {
		t.Fatal(err)
	}
	worker := &server{store: peer}
	task := domain.AgentTask{AppUserID: f.installed.UserID, WorkspaceKey: f.workspace, TeamID: f.other.ID}
	check := func(want bool) {
		t.Helper()
		if got, err := worker.applicationTaskAccess(t.Context(), task); err != nil || got != want {
			t.Fatalf("worker access = %v, want %v, err = %v", got, want, err)
		}
	}
	check(true)
	requestJSON[any](t, f.handler, http.MethodPatch, "/api/teams/"+f.other.ID+"/settings?workspace=test-workspace", map[string]any{"membershipRestriction": "members"}, http.StatusOK)
	check(false)
}

// An event of a team that is closed to people without membership reaches an
// application with all public teams only when the team is selected for it, also
// when the team is closed after the event was queued.
func TestApplicationDeliveriesOfAClosedTeam(t *testing.T) {
	f := newApplicationDeliveryFixture(t)
	restrict := func(t *testing.T, value string) {
		t.Helper()
		requestJSON[any](t, f.handler, http.MethodPatch, "/api/teams/"+f.other.ID+"/settings?workspace=test-workspace", map[string]any{"membershipRestriction": value}, http.StatusOK)
	}
	for _, spec := range []struct {
		restriction string
		teams       []string
		sent        bool
	}{{"open", nil, true}, {"members", nil, false}, {"owners", nil, false}, {"members", []string{f.other.ID}, true}} {
		name := fmt.Sprintf("%s-%d", spec.restriction, len(spec.teams))
		t.Run(name, func(t *testing.T) {
			restrict(t, "open")
			hook := f.grant(t, true, spec.teams...)
			f.s.enqueueWebhookEvent(t.Context(), f.workspace, []domain.Webhook{hook}, webhookEvent{
				eventID: name, eventType: "issue.updated", resource: "issues", legacy: "issues", action: "update", createdAt: time.Now().UTC(),
				data: json.RawMessage(`{"id":"issue","teamId":"` + f.other.ID + `","title":"Text of ` + name + `"}`), payload: json.RawMessage(`{"teamId":"` + f.other.ID + `"}`),
				teamIDs: []string{f.other.ID}, publicTeamIDs: []string{f.other.ID},
			})
			delivery, found := f.delivery(t, hook, name)
			if !found {
				t.Fatal("the event was not queued")
			}
			restrict(t, spec.restriction)
			got, claimed := f.s.runWebhookDelivery(t.Context(), delivery.ID, time.Now().UTC())
			if !claimed || (got.Status == domain.WebhookDeliverySucceeded) != spec.sent || (f.received("Text of "+name) == 1) != spec.sent {
				t.Errorf("claimed=%t status=%s error=%q, want sent=%t", claimed, got.Status, got.Error, spec.sent)
			}
			if hook := f.grant(t, true, spec.teams...); slices.Contains(hook.TeamIDs, f.other.ID) != spec.sent {
				t.Errorf("webhook teams = %v, want the team listed=%t", hook.TeamIDs, spec.sent)
			}
		})
	}
}

// An application with all public teams can be mentioned and delegated to in a
// team that people can read without being members, and in a selected one.
func TestApplicationsWorkInOpenTeams(t *testing.T) {
	f := newApplicationDeliveryFixture(t)
	viewer := f.s.store.Bootstrap().Viewer
	set := func(t *testing.T, values map[string]any) {
		t.Helper()
		requestJSON[any](t, f.handler, http.MethodPatch, "/api/teams/"+f.other.ID+"/settings?workspace=test-workspace", values, http.StatusOK)
	}
	create := func(t *testing.T, team domain.Team) domain.Issue {
		t.Helper()
		return requestJSON[domain.Issue](t, f.handler, http.MethodPost, "/api/issues?workspace=test-workspace", map[string]any{"title": "Work", "teamId": team.ID}, http.StatusCreated)
	}
	// send counts the reads of a team's access in the request.
	send := func(t *testing.T, method, path string, body any) (*httptest.ResponseRecorder, int) {
		t.Helper()
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		var mu sync.Mutex
		reads := 0
		ctx := store.WithSQLStatementObserver(t.Context(), func(query string) {
			mu.Lock()
			defer mu.Unlock()
			if strings.Contains(query, "field IN ('teams','teamSettings') AND record_key=") {
				reads++
			}
		})
		r := httptest.NewRequestWithContext(ctx, method, path+"?workspace=test-workspace", strings.NewReader(string(raw)))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		f.handler.ServeHTTP(w, r)
		mu.Lock()
		defer mu.Unlock()
		return w, reads
	}
	mention := func(id string) map[string]any {
		return map[string]any{"body": "Please look", "bodyData": map[string]any{"type": "doc", "content": []any{map[string]any{"type": "mention", "attrs": map[string]any{"mentionType": "user", "id": id, "label": "Name"}}}}}
	}
	open, closed := map[string]any{"membershipRestriction": "open", "access": "public"}, map[string]any{"membershipRestriction": "members"}
	for _, spec := range []struct {
		name string
		// saved is the team when the installation is saved, now when it is used.
		saved, now map[string]any
		teams      []string
		works      bool
		status     int // of a delegation
	}{
		{"open", open, open, nil, true, http.StatusOK},
		{"opened later", closed, open, nil, true, http.StatusOK},
		{"by invitation", closed, closed, nil, false, http.StatusBadRequest},
		{"by invitation later", open, closed, nil, false, http.StatusBadRequest},
		{"restricted", map[string]any{"access": "restricted"}, map[string]any{"access": "restricted"}, nil, false, http.StatusBadRequest},
		{"selected", closed, closed, []string{f.other.ID}, true, http.StatusOK},
	} {
		t.Run(spec.name, func(t *testing.T) {
			set(t, open)
			set(t, spec.saved)
			f.grant(t, true, spec.teams...)
			set(t, spec.now)
			t.Run("mention", func(t *testing.T) {
				issue := create(t, f.other)
				if w, reads := send(t, http.MethodPost, "/api/issues/"+issue.ID+"/comments", mention(viewer.ID)); w.Code != http.StatusCreated || reads != 0 {
					t.Errorf("a person's mention: status=%d, %d reads of the team", w.Code, reads)
				}
				w, reads := send(t, http.MethodPost, "/api/issues/"+issue.ID+"/comments", mention(f.installed.UserID))
				if w.Code != http.StatusCreated {
					t.Fatalf("comment: %d %s", w.Code, w.Body)
				}
				if (reads == 0) != (len(spec.teams) > 0) {
					t.Errorf("%d reads of the team", reads)
				}
				tasks, err := f.s.store.ListAgentTasks(t.Context(), f.workspace, issue.ID, f.installed.UserID)
				if err != nil || (len(tasks) == 1) != spec.works {
					t.Errorf("%d tasks (%v), want one=%t", len(tasks), err, spec.works)
				}
			})
			t.Run("tool", func(t *testing.T) {
				actor := mcpActor{WorkspaceKey: f.workspace, User: viewer, APIKey: domain.APIKey{Scopes: []string{"read", "write"}}}
				ctx, finish := beginMetadataOutputReads(store.ContextWithActor(t.Context(), viewer))
				defer finish()
				result, err := f.s.runFlowTool(ctx, actor, "save_comment", map[string]any{"issueId": create(t, f.other).ID, "body": "@" + f.installed.Name + " please look"})
				if err != nil {
					t.Fatal(err)
				}
				report, err := structToMap(result)
				if err != nil {
					t.Fatal(err)
				}
				notes, _ := json.Marshal(report["mentionNotes"])
				mentions, _ := json.Marshal(report["agentMentions"])
				if strings.Contains(string(mentions), `"started":true`) != spec.works || strings.Contains(string(notes), "the app has no access to this") == spec.works {
					t.Errorf("notes=%s mentions=%s, want a task=%t", notes, mentions, spec.works)
				}
				if !spec.works && spec.name != "by invitation later" && string(mentions) != "null" {
					t.Errorf("the text became a mention: %s", mentions)
				}
			})
			t.Run("delegation", func(t *testing.T) {
				issue := create(t, f.other)
				before, _ := send(t, http.MethodGet, "/api/issue-records/"+issue.ID, nil)
				w, _ := send(t, http.MethodPatch, "/api/issue-records/"+issue.ID, map[string]any{"delegateId": f.installed.UserID, "title": "Edited"})
				after, _ := send(t, http.MethodGet, "/api/issue-records/"+issue.ID, nil)
				if before.Code != http.StatusOK || after.Code != http.StatusOK || (before.Body.String() == after.Body.String()) == spec.works {
					t.Errorf("the issue before and after the edit: %s, %s", before.Body, after.Body)
				}
				if !spec.works && !strings.Contains(w.Body.String(), "invalid input: application cannot access or accept delegation in this team") {
					t.Errorf("refusal: %s", w.Body)
				}
				tasks, err := f.s.store.ListAgentTasks(t.Context(), f.workspace, issue.ID, f.installed.UserID)
				if w.Code != spec.status || err != nil || (len(tasks) == 1) != spec.works {
					t.Errorf("status=%d with %d tasks (%v), want %d: %s", w.Code, len(tasks), err, spec.status, w.Body)
				}
			})
		})
	}
}

// A task whose access cannot be read waits for its next attempt. Only a refusal
// ends it.
func TestApplicationTaskOutlivesAFailedAccessRead(t *testing.T) {
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Done\"}}]}\n\ndata: [DONE]\n\n")
	}))
	t.Cleanup(provider.Close)
	for _, kind := range []string{"external", "built-in"} {
		t.Run(kind, func(t *testing.T) {
			f := newApplicationDeliveryFixture(t)
			if !f.s.store.BoundedMetadataEnabled() {
				t.Fatal("the fixture has no metadata budget")
			}
			hook, app, viewer := f.grant(t, false, f.team.ID), f.installed, f.s.store.Bootstrap().Viewer
			if kind == "built-in" {
				f.s.agent = appconfig.AgentConfig{Enabled: true, ToolsEnabled: true, WriteTools: true, Protocol: "openai-chat-completions", BaseURL: provider.URL, Model: "test", APIKey: "test", Timeout: 5 * time.Second}
				f.s.agentClient = provider.Client()
				var err error
				if app, err = f.s.store.InstallApplication(t.Context(), f.workspace, domain.ApplicationInstallation{ClientID: "builtin-flow-agent", Name: "Flow Agent", Builtin: true, Active: true, InstalledBy: viewer.ID, Scopes: []string{"read", "write", "app:assignable"}, TeamIDs: []string{f.team.ID}}, ""); err != nil {
					t.Fatal(err)
				}
			}
			status := func(t *testing.T, task domain.AgentTask) domain.AgentTask {
				t.Helper()
				task, err := f.s.store.AgentTask(t.Context(), f.workspace, task.ID)
				if err != nil {
					t.Fatal(err)
				}
				return task
			}
			// attempt delivers a claimed task. From its statement failAt on, no
			// metadata can be read.
			attempt := func(t *testing.T, task domain.AgentTask, failAt int) int {
				t.Helper()
				if claimed, err := f.s.store.ClaimApplicationTask(t.Context(), &task); err != nil || !claimed {
					t.Fatalf("statement %d: claimed=%t (%v)", failAt, claimed, err)
				}
				var mu sync.Mutex
				count, restore := 0, func() {}
				ctx := store.WithSQLStatementObserver(t.Context(), func(string) {
					mu.Lock()
					defer mu.Unlock()
					if count++; count == failAt {
						restore = f.s.store.SetMetadataWorkLimitForTesting(1)
					}
				})
				f.s.authDisabled = false
				f.s.deliverApplicationTask(ctx, task)
				f.s.authDisabled = true
				mu.Lock()
				defer mu.Unlock()
				restore()
				return count
			}
			start := func(t *testing.T, name string) domain.AgentTask {
				t.Helper()
				issue := requestJSON[domain.Issue](t, f.handler, http.MethodPost, "/api/issues?workspace=test-workspace", map[string]any{"title": "Text of " + name, "teamId": f.team.ID}, http.StatusCreated)
				task, err := f.s.store.CreateAgentInitiatedTask(t.Context(), domain.AgentTask{ID: "session-" + name, WorkspaceKey: f.workspace, IssueID: issue.ID, TeamID: f.team.ID, AppUserID: app.UserID, CreatorID: viewer.ID, Prompt: "Prompt"})
				if err != nil {
					t.Fatal(err)
				}
				return task
			}
			done := func(t *testing.T, task domain.AgentTask) bool {
				t.Helper()
				if kind == "built-in" {
					return status(t, task).Status == "complete"
				}
				// With sign-in on, nothing is sent to a local address. The run
				// ends when its event is written.
				_, found := f.delivery(t, hook, task.ID)
				return found
			}
			whole := start(t, "whole")
			statements := attempt(t, whole, 0)
			if !done(t, whole) {
				t.Fatalf("a run without a failure: %+v", status(t, whole))
			}
			waited := 0
			for failAt := 1; failAt <= statements; failAt++ {
				task := start(t, fmt.Sprintf("failed-%d-", failAt))
				attempt(t, task, failAt)
				after := status(t, task)
				if after.Status == "canceled" {
					t.Errorf("statement %d of %d failed and the task was canceled", failAt, statements)
					continue
				}
				if after.Version != task.Version || done(t, task) {
					continue // The run had begun.
				}
				waited++
				attempt(t, task, 0)
				if !done(t, task) {
					t.Errorf("statement %d of %d failed and the next attempt did not run: %+v", failAt, statements, status(t, task))
				}
			}
			if waited < 3 {
				t.Errorf("%d of %d failures left the task waiting", waited, statements)
			}
			// Without access the task still ends.
			task := start(t, "refused")
			if kind == "built-in" {
				next := app
				next.TeamIDs = []string{f.other.ID}
				if _, err := f.s.store.InstallApplication(t.Context(), f.workspace, next, ""); err != nil {
					t.Fatal(err)
				}
			} else {
				f.grant(t, false, f.other.ID)
			}
			attempt(t, task, 0)
			if got := status(t, task); got.Status != "canceled" {
				t.Errorf("without access: status=%s", got.Status)
			}
		})
	}
}

func TestApplicationMentionWithChildTeamKey(t *testing.T) {
	f := newApplicationDeliveryFixture(t)
	f.grant(t, true)
	child := requestJSON[domain.Team](t, f.handler, http.MethodPost, "/api/workspaces/test-workspace/teams", map[string]any{"name": "Child", "key": "CHD", "parentTeamId": f.other.ID}, http.StatusCreated)
	issue := requestJSON[domain.Issue](t, f.handler, http.MethodPost, "/api/issues?workspace=test-workspace", map[string]any{"title": "Work", "teamId": child.ID}, http.StatusCreated)
	actor := mcpActor{WorkspaceKey: f.workspace, User: f.s.store.Bootstrap().Viewer, APIKey: domain.APIKey{Scopes: []string{"read", "write"}, TeamRestriction: "selected", TeamIDs: []string{child.ID}}}
	ctx, finish := beginMetadataOutputReads(store.ContextWithActor(t.Context(), actor.User))
	defer finish()
	result, err := f.s.runFlowTool(ctx, actor, "save_comment", map[string]any{"issueId": issue.ID, "body": "@" + f.installed.Name + " please look"})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(result)
	if err != nil || !strings.Contains(string(raw), `"started":true`) || strings.Contains(string(raw), f.other.ID) {
		t.Errorf("expected a started mention without the parent team, got %s (%v)", raw, err)
	}
}

func TestBuiltinApplicationWorkspaceRead(t *testing.T) {
	repo := selectedFixtureStore(t)
	data := repo.Bootstrap()
	ctx, closeOutputs := applicationOutputContext(t.Context())
	defer closeOutputs()
	s := &server{store: repo}
	check := func(workspace string) error {
		r := httptest.NewRequestWithContext(ctx, http.MethodGet, "/task?workspace="+workspace, nil)
		_, _, err := s.builtinApplicationContext(r, domain.ApplicationInstallation{}, domain.AgentTask{WorkspaceKey: workspace, CreatorID: data.Viewer.ID, IssueID: "issue_1"})
		return err
	}
	before := store.ColdAccessorReadsForTesting()
	if err := check(data.Workspace.URLKey); err != nil || store.ColdAccessorReadsForTesting() != before {
		t.Errorf("reading the workspace policy used a cold accessor or failed: %v", err)
	}
	view, err := repo.BoundedMetadataViewForWorkspacesForTesting(ctx, data.Workspace.URLKey)
	if err != nil {
		t.Fatal(err)
	}
	s.store = view
	const key = "another-workspace"
	if _, err := repo.CreateWorkspace(store.ContextWithActor(ctx, data.Viewer), "Another workspace", key, "us"); err != nil {
		t.Fatal(err)
	}
	if err := check(key); !accessReadFailed(err) {
		t.Errorf("workspace not yet installed: %v", err)
	}
	if err := repo.DeleteWorkspace(ctx, key); err != nil {
		t.Fatal(err)
	}
	if err := check(key); !errors.Is(err, store.ErrAuthForbidden) || accessReadFailed(err) {
		t.Errorf("deleted workspace: %v", err)
	}
}

func TestApplicationTaskRetriesChangedEpoch(t *testing.T) {
	repo := selectedFixtureStore(t)
	data := repo.Bootstrap()
	s := &server{store: repo}
	if err := repo.UpdateMemberRole(t.Context(), data.Workspace.ID, "usr_member", "member"); err != nil {
		t.Fatal(err)
	}
	ctx, closeOutputs := applicationOutputContext(context.WithValue(t.Context(), authUserContextKey{}, data.Viewer))
	defer closeOutputs()
	read := func(ctx context.Context) error {
		r := httptest.NewRequestWithContext(ctx, http.MethodGet, "/task?workspace="+data.Workspace.URLKey, nil)
		_, err := s.applicationTaskContext(r, domain.AgentTask{WorkspaceKey: data.Workspace.URLKey, ResourceType: "project", ResourceID: "project_aut", TeamID: data.Teams[0].ID}, taskContextOptions{})
		return err
	}
	changed := false
	err := read(store.WithSQLStatementObserver(ctx, func(query string) {
		if !changed && strings.HasPrefix(query, "SELECT COALESCE((SELECT epoch FROM workspace_authz_epochs") {
			changed = true
			if err := repo.UpdateMemberRole(t.Context(), data.Workspace.ID, "usr_member", "guest"); err != nil {
				t.Fatal(err)
			}
		}
	}))
	if !changed || !accessReadFailed(err) {
		t.Errorf("changed=%t, want a retry, got %v", changed, err)
	}
	if err := read(ctx); err != nil {
		t.Errorf("next attempt: %v", err)
	}
}

func TestOAuthConsentLargeTeamSettings(t *testing.T) {
	repo := selectedFixtureStore(t)
	data := repo.Bootstrap()
	workspace := data.Workspace.URLKey
	if err := repo.MutateWorkspace(store.WithMetadataFields(workspaceFixtureContext(t.Context()), "teams", "teamSettings"), workspace, "test.consent_teams", "", nil, func(d *domain.Bootstrap) error {
		for i := 0; i < 5; i++ {
			id := fmt.Sprintf("large-team-%d", i)
			d.Teams = append(d.Teams, domain.Team{ID: id, Key: fmt.Sprintf("LT%d", i), Name: id})
			d.TeamSettings[id] = domain.TeamSettings{TeamID: id, MembershipRestriction: "members", AgentGuidance: strings.Repeat("x", 512<<10)}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	_, host, admin, _ := applicationHTTPFixtureOn(t, repo)
	got := authRequest[struct {
		Closed []string `json:"closedTeamIds"`
	}](t, admin, http.MethodGet, host.URL+"/api/oauth/installation?workspace="+workspace+"&client_id=first-install", nil, "", http.StatusOK)
	if len(got.Closed) != 5 || !slices.Contains(got.Closed, "large-team-4") {
		t.Errorf("closed teams: %v", got.Closed)
	}
}

func TestApplicationTaskCountsOnlyFailedSends(t *testing.T) {
	f := newApplicationDeliveryFixture(t)
	ctx, repo := t.Context(), f.s.store
	issue := requestJSON[domain.Issue](t, f.handler, http.MethodPost, "/api/issues?workspace=test-workspace", map[string]any{"title": "Delivery check", "teamId": f.team.ID}, http.StatusCreated)
	viewer := repo.Bootstrap().Viewer
	for _, route := range []string{"managed", "direct"} {
		t.Run(route, func(t *testing.T) {
			app := f.installed
			if route == "direct" {
				var err error
				app, err = repo.InstallApplication(ctx, f.workspace, domain.ApplicationInstallation{
					ClientID: "direct-delivery", Name: "Direct delivery", Active: true, InstalledBy: viewer.ID, WebhookURL: f.receiver.server.URL,
					Scopes: []string{"read", "write", "app:assignable"}, TeamIDs: []string{f.team.ID},
				}, "")
				if err != nil {
					t.Fatal(err)
				}
			}
			task, err := repo.CreateAgentInitiatedTask(ctx, domain.AgentTask{ID: "session-" + route, WorkspaceKey: f.workspace, IssueID: issue.ID, TeamID: f.team.ID, AppUserID: app.UserID, CreatorID: viewer.ID, Prompt: "Delivery check"})
			if err != nil {
				t.Fatal(err)
			}
			deliver := func(failRead bool, wantSends int, wantStatus string) {
				t.Helper()
				if claimed, err := repo.ClaimApplicationTask(ctx, &task); err != nil || !claimed {
					t.Fatalf("claim: %t (%v)", claimed, err)
				}
				restore := func() {}
				if failRead {
					restore = repo.SetMetadataWorkLimitForTesting(1)
				}
				f.s.deliverApplicationTask(ctx, task)
				restore()
				task, err = repo.AgentTask(ctx, f.workspace, task.ID)
				if err != nil || task.Status != wantStatus || f.received(task.ID) != wantSends {
					t.Fatalf("got %s after %d sends, want %s after %d (%v)", task.Status, f.received(task.ID), wantStatus, wantSends, err)
				}
			}
			f.receiver.setStatus(http.StatusBadGateway)
			deliver(false, 1, "pending")
			deliver(false, 2, "pending")
			f.receiver.setStatus(http.StatusOK)
			deliver(false, 3, "pending")
			f.receiver.setStatus(http.StatusBadGateway)
			deliver(false, 4, "pending")
			deliver(true, 4, "pending")
			deliver(false, 5, "pending")
			deliver(false, 6, "pending")
			deliver(false, 7, "error")
			items, err := repo.AgentActivities(ctx, f.workspace, task.ID, "")
			if err != nil || len(items) != 1 || items[0].Type != "error" || !strings.Contains(strings.ToLower(items[0].Body), "retry") {
				t.Fatalf("expected one error explaining how to retry: %+v (%v)", items, err)
			}
		})
	}
}

func TestApplicationTaskUnresolvableEndpoint(t *testing.T) {
	f := newApplicationDeliveryFixture(t)
	ctx, repo := t.Context(), f.s.store
	previous := outboundPolicy
	outboundPolicy = previous.WithResolver(intranetDNS{"missing.example.test": "93.184.216.34"})
	t.Cleanup(func() { outboundPolicy = previous })
	const endpoint = "https://missing.example.test/events"
	issue := requestJSON[domain.Issue](t, f.handler, http.MethodPost, "/api/issues?workspace=test-workspace", map[string]any{"title": "Delivery check", "teamId": f.team.ID}, http.StatusCreated)
	viewer := repo.Bootstrap().Viewer
	// Change the registration so a concurrent reconcile uses the same URL.
	requestJSON[applicationWebhookSettingsResponse](t, f.handler, http.MethodPut, "/api/oauth-applications/"+f.app.ID+"/webhook?workspace=test-workspace", map[string]any{"url": endpoint}, http.StatusOK)
	f.grant(t, false, f.team.ID)
	outboundPolicy = previous.WithResolver(intranetDNS{})
	direct, err := repo.InstallApplication(ctx, f.workspace, domain.ApplicationInstallation{
		ClientID: "unreachable", Name: "Unreachable", Active: true, InstalledBy: viewer.ID, WebhookURL: endpoint,
		Scopes: []string{"read", "write", "app:assignable"}, TeamIDs: []string{f.team.ID},
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	for name, app := range map[string]domain.ApplicationInstallation{"managed": f.installed, "direct": direct} {
		t.Run(name, func(t *testing.T) {
			target, err := f.s.agentSessionTarget(ctx, app)
			if err != nil || target.url != endpoint {
				t.Fatalf("missing test endpoint (%v)", err)
			}
			task, err := repo.CreateAgentInitiatedTask(ctx, domain.AgentTask{ID: "missing-" + name, WorkspaceKey: f.workspace, IssueID: issue.ID, TeamID: f.team.ID, AppUserID: app.UserID, CreatorID: viewer.ID})
			if err != nil {
				t.Fatal(err)
			}
			for i, want := range []string{"pending", "pending", "pending", "error"} {
				if claimed, err := repo.ClaimApplicationTask(ctx, &task); err != nil || !claimed {
					t.Fatalf("claim: %t (%v)", claimed, err)
				}
				f.s.deliverApplicationTask(ctx, task)
				task, err = repo.AgentTask(ctx, f.workspace, task.ID)
				if err != nil || task.Status != want {
					t.Fatalf("attempt %d: got %s, want %s (%v)", i+1, task.Status, want, err)
				}
			}
			items, err := repo.AgentActivities(ctx, f.workspace, task.ID, "")
			if err != nil || len(items) != 1 || items[0].Type != "error" || items[0].Body != "The application did not accept this task after four attempts. Check its endpoint and select Retry." {
				t.Fatalf("expected the delivery error, got %+v (%v)", items, err)
			}
		})
	}
}

func TestApplicationTaskDeliveryOwnership(t *testing.T) {
	f := newApplicationDeliveryFixture(t)
	ctx, repo := t.Context(), f.s.store
	issue := requestJSON[domain.Issue](t, f.handler, http.MethodPost, "/api/issues?workspace=test-workspace", map[string]any{"title": "Deliver once", "teamId": f.team.ID}, http.StatusCreated)
	task := domain.AgentTask{ID: "mention_ownership", WorkspaceKey: f.workspace, IssueID: issue.ID, TeamID: f.team.ID, AppUserID: f.installed.UserID, CreatorID: repo.Bootstrap().Viewer.ID, Prompt: "Deliver once", Trigger: "mention", Version: 1, Status: "pending"}
	if err := repo.CreateMentionTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	claim := func() {
		t.Helper()
		if claimed, err := repo.ClaimApplicationTask(ctx, &task); err != nil || !claimed {
			t.Fatalf("claim: %t (%v)", claimed, err)
		}
	}
	other := task
	other.ID = "mention_cancel"
	if err := repo.CreateMentionTask(ctx, other); err != nil {
		t.Fatal(err)
	}
	if ok, err := repo.ClaimApplicationTask(ctx, &other); err != nil || !ok {
		t.Fatalf("claim: %t (%v)", ok, err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	f.s.deliverApplicationTask(canceled, other)
	if ok, err := repo.ClaimApplicationTask(ctx, &other); err != nil || !ok {
		t.Errorf("lease after cancellation: %t (%v)", ok, err)
	}
	claim()
	f.receiver.setStatus(http.StatusBadGateway)
	for i := range 4 {
		if i > 0 {
			claim()
		}
		var id string
		checked := false
		observed := store.WithSQLStatementArgsObserverForTesting(ctx, func(query string, args []any) {
			if strings.HasPrefix(query, "INSERT INTO webhook_deliveries(") && args[6] == "AgentSessionEvent" {
				id = args[0].(string)
			} else if id != "" && !checked {
				checked = true
				if _, taken := f.s.runWebhookDelivery(ctx, id, time.Now().Add(2*time.Minute)); taken {
					t.Error("webhook scheduler took a task delivery")
				}
			}
		})
		f.s.deliverApplicationTask(observed, task)
		got, err := repo.AgentTask(ctx, task.WorkspaceKey, task.ID)
		if err != nil || !checked || f.received(task.ID) != i+1 || (got.Status == "error") != (i == 3) {
			t.Fatalf("attempt %d: checked %t, sends %d, status %s (%v)", i+1, checked, f.received(task.ID), got.Status, err)
		}
		task = got
	}
}

func TestApplicationTaskDeliveryLog(t *testing.T) {
	f := newApplicationDeliveryFixture(t)
	ctx, repo := t.Context(), f.s.store
	issue := requestJSON[domain.Issue](t, f.handler, http.MethodPost, "/api/issues?workspace=test-workspace", map[string]any{"title": "Delivery log", "teamId": f.team.ID}, http.StatusCreated)
	for _, name := range []string{"shutdown", "conflict", "failed"} {
		t.Run(name, func(t *testing.T) {
			task := domain.AgentTask{ID: "mention_log_" + name, WorkspaceKey: f.workspace, IssueID: issue.ID, TeamID: f.team.ID, AppUserID: f.installed.UserID, CreatorID: repo.Bootstrap().Viewer.ID, Prompt: "Start", Trigger: "mention", Version: 1, Status: "pending"}
			if err := repo.CreateMentionTask(ctx, task); err != nil {
				t.Fatal(err)
			}
			if ok, err := repo.ClaimApplicationTask(ctx, &task); err != nil || !ok {
				t.Fatal(ok, err)
			}
			want, code := domain.WebhookDeliverySucceeded, http.StatusOK
			if name == "failed" {
				want, code = domain.WebhookDeliveryFailed, http.StatusBadGateway
			}
			f.receiver.setStatus(code)
			parent, cancel := context.WithCancel(ctx)
			defer cancel()
			id := ""
			writes := 0
			observed := store.WithSQLStatementArgsObserverForTesting(parent, func(query string, args []any) {
				if strings.HasPrefix(query, "UPDATE application_agent_tasks SET") {
					writes++
				}
				if !strings.HasPrefix(query, "INSERT INTO webhook_deliveries(") || args[6] != "AgentSessionEvent" {
					return
				}
				if id != "" || args[9] != want || f.received(task.ID) != 1 {
					t.Errorf("expected one finished insert after send, got %v", args[9])
				}
				id = args[0].(string)
				if name == "shutdown" {
					cancel()
				}
				if name == "conflict" {
					if ok, err := repo.EnqueueWebhookDelivery(ctx, domain.WebhookDelivery{ID: id, WebhookID: "existing", WorkspaceKey: f.workspace, Payload: []byte("{}"), Status: domain.WebhookDeliveryCanceled}); err != nil || !ok {
						t.Fatal(ok, err)
					}
				}
			})
			f.s.deliverApplicationTask(observed, task)
			got, err := repo.AgentTask(ctx, f.workspace, task.ID)
			if err != nil || writes != 1 || (got.DeliveredAt != nil) != (code == 200) || f.received(task.ID) != 1 {
				t.Errorf("task writes %d, delivered %v, sends %d (%v)", writes, got.DeliveredAt, f.received(task.ID), err)
			}
			if name == "conflict" {
				return
			}
			d, err := repo.WebhookDelivery(ctx, f.workspace, id)
			if err != nil || d.Status != want || d.Attempt != 1 || len(d.Attempts) != 1 || d.Attempts[0].ResponseStatus != code || d.ResponseStatus != code || d.ResponseBody != fmt.Sprintf("receiver says %d", code) || d.CompletedAt == nil || d.NextAttemptAt != nil || !strings.Contains(string(d.Payload), task.ID) {
				t.Errorf("history status %s, attempt %d, response %d (%v)", d.Status, d.Attempt, d.ResponseStatus, err)
			}
		})
	}
}

func TestApplicationTaskRetryCreated(t *testing.T) {
	f := newApplicationDeliveryFixture(t)
	ctx, repo := t.Context(), f.s.store
	issue := requestJSON[domain.Issue](t, f.handler, http.MethodPost, "/api/issues?workspace=test-workspace", map[string]any{"title": "Retry creation", "teamId": f.team.ID}, http.StatusCreated)
	task := domain.AgentTask{ID: "mention_create", WorkspaceKey: f.workspace, IssueID: issue.ID, TeamID: f.team.ID, AppUserID: f.installed.UserID, CreatorID: repo.Bootstrap().Viewer.ID, Prompt: "Start here", Trigger: "mention", Version: 1}
	if err := repo.CreateMentionTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	for range 4 {
		if claimed, err := repo.ClaimApplicationTask(ctx, &task); err != nil || !claimed {
			t.Fatalf("claim: %t (%v)", claimed, err)
		}
		if err := repo.FinishApplicationDelivery(ctx, task, false); err != nil {
			t.Fatal(err)
		}
	}
	failed, err := repo.AgentTask(ctx, task.WorkspaceKey, task.ID)
	if err != nil || failed.Status != "error" {
		t.Fatalf("status %s (%v)", failed.Status, err)
	}
	retried, err := repo.AppendAgentActivity(ctx, task.WorkspaceKey, task.ID, failed.Version, domain.AgentActivity{Type: "retry", ActorID: task.CreatorID})
	if err != nil || retried.Status != "pending" || retried.StaleAt() != nil || retried.DeliveredAt != nil {
		t.Errorf("retry: status %s, stale at %v (%v)", retried.Status, retried.StaleAt(), err)
	}
	if claimed, err := repo.ClaimApplicationTask(ctx, &retried); err != nil || !claimed {
		t.Fatalf("claim: %t (%v)", claimed, err)
	}
	f.s.deliverApplicationTask(ctx, retried)
	d, ok := f.delivery(t, f.grant(t, false, f.team.ID), task.ID)
	var body struct {
		Action       string
		AgentSession domain.AgentTask
		Issue        domain.Issue
	}
	if !ok || json.Unmarshal(d.Payload, &body) != nil || d.Action != "created" || body.Action != "created" || body.AgentSession.Prompt != task.Prompt || body.Issue.ID != issue.ID {
		t.Fatalf("retry: stored action %s, sent %s, prompt %q, issue %q", d.Action, body.Action, body.AgentSession.Prompt, body.Issue.ID)
	}

	for _, followup := range []bool{false, true} {
		if followup {
			retried, err = repo.AppendAgentActivity(ctx, task.WorkspaceKey, task.ID, retried.Version, domain.AgentActivity{Type: "prompt", Body: "Continue"})
			if err != nil {
				t.Fatal(err)
			}
		}
		stopped, err := repo.AppendAgentActivity(ctx, task.WorkspaceKey, task.ID, retried.Version, domain.AgentActivity{Type: "prompt", Signal: "stop"})
		if err != nil {
			t.Fatal(err)
		}
		retried, err = repo.AppendAgentActivity(ctx, task.WorkspaceKey, task.ID, stopped.Version, domain.AgentActivity{Type: "retry"})
		if err != nil {
			t.Fatal(err)
		}
		prompt, ok, err := f.s.latestAgentPrompt(ctx, retried)
		if err != nil || ok != followup || ok && (prompt.Signal == "stop" || prompt.Body != "Continue") {
			t.Errorf("follow-up %t, prompt %q, signal %q (%v)", followup, prompt.Body, prompt.Signal, err)
		}
	}
}

func TestApplicationDeliveryReplyDeadline(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), webhookDeliveryTimeout)
	defer cancel()
	want, _ := ctx.Deadline()
	write, closeWrite := agentReplyWriteContext(ctx)
	defer closeWrite()
	if got, ok := write.Deadline(); !ok || got.After(want) {
		t.Errorf("reply deadline %v, want no later than %v", got, want)
	}
}
