package main

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

func seedAdminPanels(t *testing.T, p syncChangesPair) {
	t.Helper()
	key := p.data.Workspace.URLKey
	hook := domain.Webhook{ID: "panel-hook", Name: "Panel hook", URL: "https://example.test/panel", CreatorID: p.data.Viewer.ID, TeamIDs: []string{p.data.Teams[0].ID}, TeamRestriction: "selected", ResourceTypes: []string{"Issue"}}
	if err := p.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), key, "test.webhooks", hook.ID, nil, func(data *domain.Bootstrap) error {
		data.Webhooks = append(data.Webhooks, hook)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	delivery := domain.WebhookDelivery{ID: idgen.New("panel-delivery-"), WorkspaceKey: key, WebhookID: hook.ID, URL: hook.URL, Kind: domain.WebhookDeliveryKindEvent, EventID: idgen.New("panel-event-"), EventType: "Issue", Action: "update", Payload: []byte("{}"), Status: "failed"}
	if inserted, err := p.repository.EnqueueWebhookDelivery(t.Context(), delivery); err != nil || !inserted {
		t.Fatalf("delivery inserted=%t err=%v", inserted, err)
	}
	if err := p.repository.AppendAuditEntries(t.Context(), p.data.Workspace.ID, domain.AuditLogEntry{ID: idgen.New("audit-"), Actor: p.data.Viewer, Action: "updated", ResourceType: "project", ResourceID: "panel-audit", CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
}

func TestAdminPanelsDuringPeerLag(t *testing.T) {
	for _, tc := range []struct {
		pattern, path, want string
		handle              func(*server, http.ResponseWriter, *http.Request)
	}{
		{"/api/application-installations", "/api/application-installations", "Current installation", (*server).listApplicationInstallations},
		{"/api/webhooks", "/api/webhooks", "panel-hook", (*server).listWebhooks},
		{"/api/webhooks/{id}/deliveries", "/api/webhooks/panel-hook/deliveries", "panel-delivery", (*server).listWebhookDeliveries},
		{"/api/webhooks/{id}/deliveries", "/api/webhooks/panel-hook/deliveries?status=failed", "panel-delivery", (*server).listWebhookDeliveries},
		{"/api/workspace/audit-log", "/api/workspace/audit-log", "panel-audit", (*server).listAuditLog},
	} {
		t.Run(tc.path, func(t *testing.T) {
			p := newBrowserPeer(t)
			clients, _ := peerReaders(t, p)
			admin, user := resourceAccessScaleJoin(t, p.scalePlatformFixture, "Operator", idgen.New("operator-")+"@example.test", "admin", p.data.Teams[0].ID)
			installBrowserPrincipals(t, p)
			seedAdminPanels(t, p)
			if tc.path == "/api/application-installations" {
				key := p.data.Workspace.URLKey
				app, err := p.repository.InstallApplication(workspaceFixtureContext(t.Context()), key, domain.ApplicationInstallation{ClientID: idgen.New("panel-"), Name: "Original name", InstalledBy: p.data.Viewer.ID, Active: true, AllPublicTeams: true, Scopes: []string{"read"}}, "")
				if err != nil {
					t.Fatal(err)
				}
				p.resources.appUsers = append(p.resources.appUsers, struct{ workspace, id string }{key, app.UserID})
				if err := p.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), key, "test.registration", app.ClientID, nil, func(data *domain.Bootstrap) error {
					data.OAuthApplications = append(data.OAuthApplications, domain.OAuthApplication{ID: idgen.New("registration-"), ClientID: app.ClientID, Name: tc.want, Scopes: []string{"read"}})
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			handler := holdBrowserPeer(t, p)
			checkBrowserPeerPage(t, p, handler, admin, tc.path, tc.want)
			comparePeerDetails(t, p, handler, append(clients, admin), tc.path)
			changeBrowserPeerRead(t, p, admin, tc.pattern, tc.path, func(w http.ResponseWriter, r *http.Request) { tc.handle(p.peer, w, r) }, tc.want, func() error {
				return p.repository.UpdateMemberRole(t.Context(), p.data.Workspace.ID, user.ID, "member")
			})
		})
	}
}

func TestApplicationListDeliveryDuringPeerLag(t *testing.T) {
	const path = "/api/application-installations"
	checkBrowserPanelDelivery(t, path, func(t *testing.T, p syncChangesPair) (string, http.HandlerFunc) {
		return path, p.peer.listApplicationInstallations
	})
}

func TestApplicationListExtraQueryWaitsForInstallation(t *testing.T) {
	p := newBrowserPeer(t)
	handler := newHandler(p.peer)
	if err := p.peer.stopDeliveryScheduler(t.Context()); err != nil {
		t.Fatal(err)
	}
	seedAdminPanels(t, p)
	w := browserInstallGET(t, p, handler, p.admin, "/api/application-installations?extra=1")
	if w.Code != http.StatusOK || !strings.HasPrefix(w.Body.String(), "[") {
		t.Fatalf("installation list status=%d", w.Code)
	}
}
