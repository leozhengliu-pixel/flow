package main

import (
	"reflect"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestWebhookDisableRequiresSameFailurePeriod(t *testing.T) {
	now := time.Date(2026, 12, 19, 11, 0, 0, 0, time.UTC)
	start := now.Add(-webhookDisableAfter)
	later := start.Add(time.Minute)
	older := start.Add(-time.Hour)
	sent := domain.Webhook{ID: "webhook_failure_period", Name: "Target", URL: "https://example.test/hook", Enabled: true, TeamRestriction: "all", FailingSince: &start}
	for _, tc := range []struct {
		name           string
		since          *time.Time
		moved, disable bool
	}{
		{"recovered", nil, false, false},
		{"new failure", &later, false, false},
		{"different period over threshold", &older, false, false},
		{"endpoint edited", &start, true, false},
		{"at threshold", &start, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t))
			f := resourceAccessScaleFixture(t, repo)
			service := &server{store: repo, uploadPath: t.TempDir(), authDisabled: true}
			workspace := f.data.Workspace.URLKey
			current := sent
			current.FailingSince = tc.since
			if tc.moved {
				current.URL = "https://example.test/replacement"
			}
			if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "test.webhook", sent.ID, nil, func(next *domain.Bootstrap) error {
				next.Webhooks = []domain.Webhook{current}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			before, ok := repo.BootstrapFor(workspace)
			if !ok {
				t.Fatal("missing workspace bootstrap before webhook health")
			}
			service.recordWebhookHealth(workspace, sent, domain.WebhookDelivery{Kind: domain.WebhookDeliveryKindEvent, WebhookID: sent.ID, Status: domain.WebhookDeliveryFailed}, now)
			after, ok := repo.BootstrapFor(workspace)
			if !ok {
				t.Fatal("missing workspace bootstrap after webhook health")
			}
			if len(after.Webhooks) != 1 || after.Webhooks[0].Enabled == tc.disable {
				t.Fatalf("unexpected automatic disable, want disable=%t", tc.disable)
			}
			if !tc.disable && (!reflect.DeepEqual(before.Webhooks, after.Webhooks) || !reflect.DeepEqual(before.Notifications, after.Notifications)) {
				t.Fatal("obsolete failure changed hook or notifications")
			}
		})
	}
}
