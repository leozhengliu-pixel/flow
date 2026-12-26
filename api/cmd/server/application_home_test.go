package main

import (
	"net/http"
	"testing"

	"flow/api/internal/domain"
)

func TestApplicationDeliveryWithForeignResync(t *testing.T) {
	f := newApplicationDeliveryFixture(t)
	hook := f.grant(t, false, f.team.ID)
	const foreign = "foreign-app"
	requestJSON[any](t, f.handler, http.MethodPost, "/api/workspaces",
		map[string]string{"name": "Other directory", "urlKey": foreign}, http.StatusCreated)
	repo := f.s.store
	if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), foreign, "content.fixture", "registration", nil, func(data *domain.Bootstrap) error {
		data.OAuthApplications = append(data.OAuthApplications, domain.OAuthApplication{ID: "other-app", ClientID: "flow_client_other", Name: "Other"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if n, err := repo.ScheduleRecordJournalResync(t.Context(), foreign); err != nil || n != 1 {
		t.Fatalf("scheduled %d workspaces: %v", n, err)
	}
	if err := repo.WithdrawInstalledWorkspaceForTesting(foreign); err != nil {
		t.Fatal(err)
	}
	delivery := domain.WebhookDelivery{WorkspaceKey: f.workspace, Kind: domain.WebhookDeliveryKindEvent, EventType: "Issue", PublicTeamIDs: []string{f.team.ID}}
	if reason, err := f.s.webhookDeliveryRejection(t.Context(), hook, delivery); err != nil || reason != "" {
		t.Fatalf("home team delivery: %q (%v)", reason, err)
	}
}
