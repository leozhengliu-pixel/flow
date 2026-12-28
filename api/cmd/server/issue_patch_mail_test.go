package main

import (
	"net/http"
	"slices"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func immediateIssueMail(t *testing.T, service *server, workspace string, recipient domain.User) {
	t.Helper()
	scope := store.MetadataRecordScope{Write: []store.RecordKey{{Kind: "notificationPreferences", ID: recipient.ID}}}
	if err := service.store.MutateWorkspaceScoped(t.Context(), workspace, "notification_preferences.updated", recipient.ID, nil, scope, func(data *domain.Bootstrap) error {
		prefs := defaultPreferences(recipient.ID)
		prefs.EmailFormat = "immediate"
		if data.NotificationPreferences == nil {
			data.NotificationPreferences = map[string]domain.NotificationPreferences{}
		}
		data.NotificationPreferences[recipient.ID] = prefs
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestIssuePatchQueuesCommittedMail(t *testing.T) {
	f := scaleIssueUpdateSetup(t)
	recipient := f.principals[2].user
	f.scaleTriageWriterFixture.prepare = f.prepare(scaleIssueUpdateCase{issue: f.triage.ID, edit: func(issue *domain.Issue) {
		issue.SubscriberIDs = nil
	}})
	service := f.reset(t, "installed")
	immediateIssueMail(t, service, f.data.Workspace.URLKey, recipient)
	sent := make(chan struct{}, 1)
	service.mailer = &smtpMailer{from: "sender@example.test", appURL: "https://example.test", transport: func(_ string, to []string, _ []byte) error {
		if slices.Contains(to, recipient.Email) {
			select {
			case sent <- struct{}{}:
			default:
			}
		}
		return nil
	}}
	defer func() { <-service.backgroundWork().stop() }()
	patch := func(title string, subscribers ...string) {
		t.Helper()
		w := f.patch(service, f.data.Viewer, nil, f.triage.ID, map[string]any{"title": title, "subscriberIds": subscribers}, false)
		if w.Code != http.StatusOK {
			t.Fatalf("PATCH status %d", w.Code)
		}
	}
	// A request-only server starts its background work on the first dispatch.
	patch("Edit without subscribers")
	if service.background != nil {
		t.Fatal("edit without deliveries started background work")
	}
	patch("Subscribed issue edit", recipient.ID)
	select {
	case <-sent:
	case <-time.After(3 * time.Second):
		data, ok := f.repository.BootstrapFor(f.data.Workspace.URLKey)
		if !ok || !slices.ContainsFunc(data.NotificationDeliveries, func(d domain.NotificationDelivery) bool {
			return d.RecipientID == recipient.ID && d.Channel == "email" && d.Status == "pending"
		}) {
			t.Fatal("expected a pending email delivery")
		}
		t.Fatal("PATCH committed a pending email without starting dispatch")
	}
}
