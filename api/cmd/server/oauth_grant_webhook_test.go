package main

import (
	"encoding/json"
	"slices"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

// The managed webhook of an application that people authorized for themselves
// follows the access those people have now.
func TestAuthorizedApplicationWebhooksFollowTheirPeople(t *testing.T) {
	f := scaleTeamCreateSetup(t)
	oldSlots := webhookDeliverySlots
	webhookDeliverySlots = make(chan struct{})
	t.Cleanup(func() { webhookDeliverySlots = oldSlots })
	workspace, guest := f.data.Workspace.URLKey, f.principals[3].user
	const restricted, sub = "grant-restricted", "grant-private-sub"
	at := time.Date(2026, 4, 5, 6, 7, 8, 0, time.UTC)
	for _, source := range []string{"legacy", "warm"} {
		t.Run(source, func(t *testing.T) {
			_, member := resourceAccessScaleJoin(t, f.scalePlatformFixture, "grant-member", idgen.New("grant-")+"@example.test", "member", f.public)
			f.scaleTriageWriterFixture.prepare = f.prepare(func(t *testing.T) {
				f.mutate(t, "application_grants.seed", func(data *domain.Bootstrap) {
					data.Teams = append(data.Teams, domain.Team{ID: restricted, Key: "GRR", Name: "Restricted"}, domain.Team{ID: sub, Key: "GRS", Name: "Sub-team"})
					data.TeamSettings[restricted] = domain.TeamSettings{TeamID: restricted, Access: "restricted"}
					data.TeamSettings[sub] = domain.TeamSettings{TeamID: sub, ParentTeamID: f.private}
					for client, people := range map[string][]string{"grant-member": {member.ID}, "grant-guest": {guest.ID}, "grant-both": {guest.ID, member.ID}} {
						data.OAuthApplications = append(data.OAuthApplications, domain.OAuthApplication{ID: "app-" + client, ClientID: client, Name: client, Scopes: []string{"read"}, WebhookEnabled: true, WebhookURL: "https://hooks.example.test/" + client, WebhookResourceTypes: []string{"Issue"}, CreatorID: f.data.Viewer.ID, RedirectURIs: []string{}, CreatedAt: at, UpdatedAt: at})
						for _, person := range people {
							data.OAuthAuthorizations = append(data.OAuthAuthorizations, domain.OAuthAuthorization{ID: client + person, ClientID: client, UserID: person, Scopes: []string{"read"}, CreatedAt: at})
						}
					}
				})
			})
			defer func() { f.scaleTriageWriterFixture.prepare = nil }()
			s := f.service(t, source)
			hook := func(client string) (domain.Webhook, bool) {
				t.Helper()
				for _, row := range f.rows(t, `SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='webhooks'`, workspace) {
					var hook domain.Webhook
					if err := json.Unmarshal([]byte(row[0].(string)), &hook); err != nil {
						t.Fatal(err)
					}
					if hook.ApplicationClientID == client {
						return hook, true
					}
				}
				return domain.Webhook{}, false
			}
			// check reconciles and names the teams each application should have:
			// "public" stands for every public team, "guest" for the guest's.
			check := func(step string, want map[string]string) {
				t.Helper()
				s.reconcileApplicationWebhooks(t.Context(), workspace)
				for _, client := range []string{"grant-member", "grant-guest", "grant-both"} {
					got, found := hook(client)
					if found != (want[client] != "") {
						t.Errorf("%s: %s webhook=%t, want %t", step, client, found, want[client] != "")
						continue
					}
					switch want[client] {
					case "public":
						for team, readable := range map[string]bool{f.public: true, "tm-parent": true, "tm-sub": true, f.private: false, restricted: false, sub: false} {
							if slices.Contains(got.TeamIDs, team) != readable {
								t.Errorf("%s: %s has team %s=%t, want %t", step, client, team, !readable, readable)
							}
						}
					case "guest":
						if !slices.Equal(got.TeamIDs, []string{f.public}) {
							t.Errorf("%s: %s teams=%v, want the guest's", step, client, got.TeamIDs)
						}
					}
				}
			}
			all := map[string]string{"grant-member": "public", "grant-guest": "guest", "grant-both": "public"}
			left := map[string]string{"grant-guest": "guest", "grant-both": "guest"}
			check("authorized", all)
			current, _ := hook("grant-member")
			if _, err := s.store.EnqueueWebhookDelivery(t.Context(), domain.WebhookDelivery{ID: "whd_grant_" + source, WorkspaceKey: workspace, WebhookID: current.ID, URL: current.URL, Kind: domain.WebhookDeliveryKindEvent, EventID: "grant-event", EventType: "Issue", Action: "create", Payload: json.RawMessage(`{}`), MaxAttempts: 3}); err != nil {
				t.Fatal(err)
			}
			if err := s.store.SuspendMember(t.Context(), f.data.Workspace.ID, member.ID); err != nil {
				t.Fatal(err)
			}
			check("suspended", left)
			if delivery, err := s.store.WebhookDelivery(t.Context(), workspace, "whd_grant_"+source); err != nil || delivery.Status != "canceled" {
				t.Errorf("queued delivery status=%q (%v), want canceled", delivery.Status, err)
			}
			if err := s.store.ResumeMember(t.Context(), f.data.Workspace.ID, member.ID); err != nil {
				t.Fatal(err)
			}
			check("resumed", all)
			if err := s.store.RemoveMember(t.Context(), f.data.Workspace.ID, member.ID); err != nil {
				t.Fatal(err)
			}
			check("removed", left)
		})
	}
	for _, eventType := range []string{"workspace_member.suspended", "workspace_member.resumed", "workspace_member.removed"} {
		if !applicationWebhookLifecycleEvent(eventType) {
			t.Errorf("%s does not reconcile application webhooks", eventType)
		}
	}
}
