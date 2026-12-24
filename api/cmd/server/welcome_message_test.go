package main

import (
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestWelcomeNoticeChecksCurrentMembership(t *testing.T) {
	s, _, db, people := integrationNoticeFixture(t, false)
	ctx := workspaceFixtureContext(t.Context())
	if err := db.repo.MutateWorkspace(ctx, db.key, "test.welcome", "", nil, func(data *domain.Bootstrap) error {
		data.WorkspaceSettings.WelcomeMessageEnabled = true
		data.WorkspaceSettings.WelcomeMessage = "Welcome"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.repo.SuspendMember(ctx, db.workspaceID, people[1].ID); err != nil {
		t.Fatal(err)
	}
	for _, person := range people {
		s.sendWelcomeMessage(ctx, db.key, person.ID)
	}
	got := noticesOf(t, db, db.workspaceID)
	if _, ok := got[people[0].ID]; !ok || len(got) != 1 {
		t.Fatalf("expected only the active member to receive a welcome notice, got %v", got)
	}
}

func TestAppendWelcomeNotification(t *testing.T) {
	data := domain.Bootstrap{
		Workspace: domain.Workspace{ID: "workspace_1"},
		Viewer:    domain.User{ID: "user_admin"},
		Users:     []domain.User{{ID: "user_admin"}, {ID: "user_editor", DisplayName: "Editor"}},
	}
	if appendWelcomeNotification(&data, "user_new", time.Now()) {
		t.Fatal("an empty welcome message must not be sent")
	}
	data.WorkspaceSettings.WelcomeMessage = "Hello"
	data.WorkspaceSettings.WelcomeMessageEditedByID = "user_editor"
	if !appendWelcomeNotification(&data, "user_new", time.Now()) {
		t.Fatal("expected the welcome message to be sent")
	}
	if len(data.Notifications) != 1 {
		t.Fatalf("expected one notification, got %d", len(data.Notifications))
	}
	notification := data.Notifications[0]
	if notification.Type != "welcomeMessage" || notification.RecipientID != "user_new" || notification.SourceID != "workspace_1" || notification.Actor.ID != "user_editor" {
		t.Fatalf("unexpected notification: %+v", notification)
	}
}

func TestAppendOnboardingAnnouncement(t *testing.T) {
	data := domain.Bootstrap{Workspace: domain.Workspace{ID: "workspace_1"}, Viewer: domain.User{ID: "admin"}, Settings: map[string]any{}}
	if appendOnboardingAnnouncement(&data, "new_member", time.Now()) {
		t.Fatal("missing announcements must not produce notifications")
	}
	data.Settings["onboardingAnnouncement"] = map[string]any{"enabled": true, "title": " Team news ", "message": " Read our handbook "}
	if !appendOnboardingAnnouncement(&data, "new_member", time.Now()) || len(data.Notifications) != 1 {
		t.Fatal("expected the enabled announcement")
	}
	n := data.Notifications[0]
	if n.RecipientID != "new_member" || n.Title != "Team news" || n.Text != "Read our handbook" || n.SourceID != "workspace_1" {
		t.Fatal("announcement content or recipient is incorrect")
	}
	data.Settings["onboardingAnnouncement"] = map[string]any{"enabled": false, "title": "News", "message": "Content"}
	if appendOnboardingAnnouncement(&data, "new_member", time.Now()) {
		t.Fatal("disabled announcements must not be delivered")
	}
}
