package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// Keep the reader on the first workspace while the writer reuses its key.
func reuseEventWorkspace(t *testing.T, f *eventReceiverFixture, rename bool) domain.Workspace {
	t.Helper()
	ctx := WithColdWork(ContextWithActor(t.Context(), f.data.Viewer), "workspace fixture")
	if rename {
		moved := f.data.Workspace
		moved.URLKey += "-moved"
		if _, err := f.UpdateWorkspace(ctx, f.ws, moved); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := f.DeleteWorkspace(context.WithoutCancel(ctx), moved.URLKey); err != nil {
				t.Error(err)
			}
		})
	} else if err := f.DeleteWorkspace(ctx, f.ws); err != nil {
		t.Fatal(err)
	}
	next, err := f.CreateWorkspace(ctx, "New owner", f.ws, "us")
	if err != nil || next.Workspace.ID == f.data.Workspace.ID {
		t.Fatalf("create replacement: %v", err)
	}
	f.write(t, func(data *domain.Bootstrap) {
		data.Webhooks = []domain.Webhook{{ID: "webhook_shared", URL: "https://example.test/new", Enabled: true, TeamRestriction: "all"}}
		data.Loops = []domain.Loop{receiverLoop("new-loop", true)}
		data.IntegrationConnections = receiverSlack("connected")
		data.Users = append(data.Users, domain.User{ID: "actor", Name: "New actor", Active: true})
	})
	return next.Workspace
}

func TestEventReceiversWorkspaceIdentity(t *testing.T) {
	for _, action := range []string{"rename", "delete"} {
		t.Run(action, func(t *testing.T) {
			f := newEventReceiverFixture(t)
			f.write(t, func(data *domain.Bootstrap) {
				data.Webhooks = []domain.Webhook{receiverWebhook("old-hook", true)}
				data.Loops = []domain.Loop{receiverLoop("old-loop", true)}
				data.Users = append(data.Users, domain.User{ID: "actor", Name: "Old actor", Active: true})
			})
			f.view = coldIncrementalReloadedView(t, f.scaleFixture, f.ws)
			if got := f.route(t); got.statements != 1 || got.webhooks != 1 || got.loops != 1 || got.actor != "Old actor" {
				t.Fatalf("ordinary event: %+v", got)
			}
			// Cache a behind check before the key changes. Subsequent users and
			// collections still have to check the owner in their own snapshots.
			f.write(t, func(data *domain.Bootstrap) { data.Workspace.Name += " changed" })
			ctx, done := f.view.WithEventReceivers(t.Context(), EventReach{Webhooks: true}, false)
			defer done()
			read, _, err := f.view.BeginWebhookDeliveryRead(ctx, f.ws, true)
			if err != nil {
				t.Fatal(err)
			}
			defer read.Close()
			reuseEventWorkspace(t, f, action == "rename")
			if err := read.LoadUsers(ctx, "actor", "", false); err != nil && !errors.Is(err, ErrResourceAccessChanged) || len(read.Data.Users) != 0 && read.Data.Users[0].Name != "Old actor" {
				t.Errorf("actor from another workspace: %v", err)
			}
			probe, _, err := f.view.BeginLoopScheduleRead(ctx, f.ws, "event-probe")
			defer probe.Close()
			if !errors.Is(err, ErrResourceAccessChanged) || probe != nil {
				t.Errorf("cached event probe: %v", err)
			}
			for _, shared := range []bool{false, true} {
				ctx := t.Context()
				if shared {
					var release func() error
					ctx, release = f.view.WithEventReceivers(ctx, EventReach{Webhooks: true, Loops: true, Slack: true}, true)
					defer release()
				}
				hooks, _, err := f.view.BeginWebhookDeliveryRead(ctx, f.ws, true)
				defer hooks.Close()
				if !errors.Is(err, ErrResourceAccessChanged) || hooks != nil {
					t.Errorf("webhooks shared=%v: %v", shared, err)
				}
				loops, _, err := f.view.BeginLoopScheduleRead(ctx, f.ws, "event")
				defer loops.Close()
				if !errors.Is(err, ErrResourceAccessChanged) || loops != nil {
					t.Errorf("loops shared=%v: %v", shared, err)
				}
				chat, _, err := f.view.BeginSlackNotificationRead(ctx, f.ws)
				defer chat.Close()
				if !errors.Is(err, ErrResourceAccessChanged) || chat != nil {
					t.Errorf("connections shared=%v: %v", shared, err)
				}
				actor, _, err := f.view.BeginWebhookDeliveryRead(ctx, f.ws, false)
				if err != nil {
					t.Fatal(err)
				}
				defer actor.Close()
				if err := actor.LoadUsers(ctx, "", "actor", true); !errors.Is(err, ErrResourceAccessChanged) || len(actor.Data.Users) != 0 {
					t.Errorf("subject shared=%v: %v", shared, err)
				}
			}
		})
	}
}

func TestWebhookWritersRefreshWorkspaceIdentity(t *testing.T) {
	for _, writer := range []string{"health", "failure"} {
		t.Run(writer, func(t *testing.T) {
			f := newEventReceiverFixture(t)
			next := reuseEventWorkspace(t, f, true)
			scaleCompleteWorkspaceCatalog(t, f.scaleFixture, f.ws)
			const id = "webhook_shared"
			now := time.Now().UTC()
			var handled bool
			var err error
			if writer == "health" {
				handled, err = f.view.TryWebhookHealth(t.Context(), f.ws, id, &now)
			} else {
				handled, err = f.view.tryWebhookFailure(t.Context(), f.ws, domain.WebhookFailureEvent{ID: "failure", WebhookID: id, CreatedAt: now}, 503)
			}
			if err != nil || !handled {
				t.Fatalf("handled=%v err=%v", handled, err)
			}
			if f.view.MustWorkspaceID(f.ws) != next.ID {
				t.Fatal("current workspace was not installed")
			}
			fresh := coldIncrementalReloadedView(t, f.scaleFixture, f.ws)
			data := scaleColdTeamNative(t, fresh, f.ws)
			if writer == "health" {
				if at := data.Webhooks[0].FailingSince; at == nil || !at.Equal(now) {
					t.Fatal("missing failing period")
				}
			} else if len(data.WebhookFailureEvents) != 1 || data.WebhookFailureEvents[0].ID != "failure" {
				t.Fatal("missing failure")
			}
		})
	}
}

func TestDeliveryRowsWorkspaceIdentity(t *testing.T) {
	f := newEventReceiverFixture(t)
	ctx := t.Context()
	loops, _, err := f.view.BeginLoopScheduleRead(ctx, f.ws, "event")
	if err != nil {
		t.Fatal(err)
	}
	defer loops.Close()
	next := reuseEventWorkspace(t, f, false)
	now := time.Now().UTC()
	f.write(t, func(data *domain.Bootstrap) {
		data.Projects = append(data.Projects, domain.Project{ID: "replacement-project", Name: "Replacement"})
		for _, channel := range []string{"email", "chat", "desktop", "push"} {
			data.NotificationDeliveries = append(data.NotificationDeliveries, domain.NotificationDelivery{ID: channel, NotificationID: "notice", RecipientID: f.data.Viewer.ID, Channel: channel, Status: "pending", CreatedAt: now, UpdatedAt: now})
		}
	})
	if err := loops.LoadTriggerEntity(ctx, domain.DomainEvent{Type: "project.updated", AggregateID: "replacement-project"}); !errors.Is(err, ErrResourceAccessChanged) || len(loops.Data.Projects) > 0 {
		t.Errorf("delayed trigger read: %v", err)
	}
	for _, current := range []bool{false, true} {
		view, owner, count := f.view, f.data.Workspace.ID, 0
		if current {
			view, owner, count = coldIncrementalReloadedView(t, f.scaleFixture, f.ws), next.ID, 4
		}
		read, err := view.BeginNotificationDeliveryContextRead(ctx, f.ws, pendingDeliverySelection, now)
		if err != nil {
			t.Fatal(err)
		}
		if len(read.Data.NotificationDeliveries) != count {
			t.Errorf("current=%v: got %d due deliveries", current, len(read.Data.NotificationDeliveries))
		}
		read.Close()
		payload, err := json.Marshal(map[string]string{"organizationId": owner})
		if err != nil {
			t.Fatal(err)
		}
		queued, err := view.EnqueueWebhookDelivery(ctx, domain.WebhookDelivery{ID: "whd_" + f.ws, WorkspaceKey: f.ws, WebhookID: "webhook_shared", Kind: domain.WebhookDeliveryKindEvent, Payload: payload})
		if err != nil || queued != current {
			t.Errorf("current=%v: queued=%v err=%v", current, queued, err)
		}
	}
	d, ok, err := f.ClaimWebhookDelivery(ctx, "whd_"+f.ws, time.Now().UTC().Add(time.Second), time.Minute)
	if err != nil || !ok {
		t.Fatalf("claim=%v err=%v", ok, err)
	}
	outcome := WebhookDeliveryOutcome{Succeeded: true, At: time.Now().UTC()}
	if _, err := f.CompleteWebhookDeliveryAttempt(WithDeliveryWorkspace(ctx, f.data.Workspace.ID), d, outcome); !errors.Is(err, ErrIssueVersion) {
		t.Errorf("earlier owner: %v", err)
	}
	if _, err := f.CompleteWebhookDeliveryAttempt(WithDeliveryWorkspace(ctx, next.ID), d, outcome); err != nil {
		t.Fatal(err)
	}
}

func TestDeliveryWorkspaceHandoffs(t *testing.T) {
	f := newEventReceiverFixture(t)
	ctx := WithDeliveryWorkspace(t.Context(), f.data.Workspace.ID)
	reuseEventWorkspace(t, f, true)
	f.write(t, func(data *domain.Bootstrap) {
		data.IntegrationDeliveries = []domain.IntegrationDelivery{{ID: "delivery", ConnectionID: "connection", Status: "pending"}}
		data.NotificationDeliveries = []domain.NotificationDelivery{{ID: "chat", NotificationID: "notice", RecipientID: f.data.Viewer.ID, Channel: "chat", Status: "pending"}}
	})
	current := coldIncrementalReloadedView(t, f.scaleFixture, f.ws)
	hooks, _, err := current.BeginWebhookDeliveryRead(ctx, f.ws, true)
	defer hooks.Close()
	if !errors.Is(err, ErrResourceAccessChanged) {
		t.Errorf("retried event: %v", err)
	}
	start, _, err := current.BeginLoopRunStartRead(ctx, f.ws, "new-loop")
	defer start.Close()
	if !errors.Is(err, ErrResourceAccessChanged) {
		t.Errorf("retried loop: %v", err)
	}
	profile, err := current.prepareIntegrationDeliveryProfile(ctx, current.metadataResidency.logical[f.ws], "delivery", "integration_delivery.claimed")
	if profile != nil {
		profile.Close()
	}
	if !errors.Is(err, ErrResourceAccessChanged) {
		t.Errorf("integration claim: %v", err)
	}
	if err := current.MutateNotificationDelivery(ctx, f.ws, "chat", func(*domain.NotificationDelivery) error {
		t.Error("changed a replacement delivery")
		return ErrNoMutation
	}); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("notification claim: %v", err)
	}
}

func TestDeliveryWorkspaceDetails(t *testing.T) {
	f := newEventReceiverFixture(t)
	now := time.Now().UTC()
	f.write(t, func(data *domain.Bootstrap) {
		data.Issues = []domain.Issue{{ID: "issue", Identifier: "TEST-1", Title: "Test", Team: data.Teams[0], State: data.States[0], Creator: data.Viewer, CreatedAt: now, UpdatedAt: now}}
		data.Comments = map[string][]domain.Comment{"issue": {{ID: "comment", Body: "Reply", User: data.Viewer, CreatedAt: now}}}
		data.Notifications = []domain.Notification{{ID: "notice", RecipientID: data.Viewer.ID, Actor: data.Viewer, Type: "comment", CreatedAt: now}}
	})
	for _, id := range []string{f.data.Workspace.ID, "previous-workspace"} {
		ctx := WithDeliveryWorkspace(t.Context(), id)
		match := id == f.data.Workspace.ID
		check := func(name string, err error) {
			t.Helper()
			if match && err != nil || !match && !errors.Is(err, sql.ErrNoRows) {
				t.Errorf("%s match=%v: %v", name, match, err)
			}
		}
		_, err := f.view.IssueRecord(ctx, f.ws, "issue")
		check("issue", err)
		_, err = f.view.ResourceComment(ctx, f.ws, "issue", "comment")
		check("comment", err)
		_, err = f.view.NotificationRecord(ctx, f.ws, f.data.Viewer.ID, "notice")
		check("notice", err)
		page, err := f.view.QueryNotifications(ctx, NotificationQuery{Workspace: f.ws, UserID: f.data.Viewer.ID, IncludeArchived: true, IncludeSnoozed: true, SkipUnreadCount: true})
		if err != nil || (len(page.Notifications) == 1) != match || !match && len(page.Notifications) != 0 {
			t.Errorf("inbox match=%v count=%d err=%v", match, len(page.Notifications), err)
		}
		_, err = f.view.WebhookDeliveryIssueTeam(ctx, f.ws, "issue")
		check("team", err)
		_, err = f.view.WebhookDeliveryCommentParent(ctx, f.ws, "comment")
		check("parent", err)
		reason, err := f.view.WebhookTeamScopeRejection(ctx, f.ws, []string{f.team}, []string{f.team})
		if err != nil || (reason == "") != match {
			t.Errorf("team scope match=%v: %q %v", match, reason, err)
		}
	}
}
