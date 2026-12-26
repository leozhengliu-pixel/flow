package main

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/outbound"
	"flow/api/internal/store"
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
}

// Each attempt checks the people again: a delivery queued before one of them
// lost a team is not sent, without waiting for the webhook's own team list.
func TestAuthorizedApplicationDeliveriesFollowTheirPeople(t *testing.T) {
	f := scaleTeamCreateSetup(t)
	oldSlots := webhookDeliverySlots
	webhookDeliverySlots = make(chan struct{})
	t.Cleanup(func() { webhookDeliverySlots = oldSlots })
	var mu sync.Mutex
	received := map[string]bool{}
	receiver := httptest.NewTLSServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		received[r.Header.Get("Flow-Delivery")] = true
	}))
	t.Cleanup(receiver.Close)
	useOutboundPolicy(t, outbound.Config{}, intranetDNS{"example.com": "93.184.216.34"}, receiver)
	roots := x509.NewCertPool()
	roots.AddCert(receiver.Certificate())
	outboundPolicy = outboundPolicy.WithRoots(roots)
	workspace, workspaceID, other := f.data.Workspace.URLKey, f.data.Workspace.ID, f.data.Teams[0].ID
	at := time.Date(2026, 4, 5, 6, 7, 8, 0, time.UTC)
	_, member := resourceAccessScaleJoin(t, f.scalePlatformFixture, "follow-member", idgen.New("follow-")+"@example.test", "member", f.public)
	_, guest := resourceAccessScaleJoin(t, f.scalePlatformFixture, "follow-guest", idgen.New("follow-")+"@example.test", "guest", f.public, other)
	const people, memberships = "field='oauthAuthorizations'", "FROM workspace_memberships m JOIN auth_users u"
	const installation = "FROM application_installations WHERE user_id=?"
	app := domain.ApplicationInstallation{ClientID: "follow-installed", Name: "Installed", InstalledBy: f.data.Viewer.ID, Scopes: []string{"read"}, TeamIDs: []string{f.public}, Active: true}
	for _, source := range []string{"legacy", "warm"} {
		t.Run(source, func(t *testing.T) {
			if err := errors.Join(f.repository.UpdateMemberRole(t.Context(), workspaceID, member.ID, "member"), f.repository.SetTeamMembership(t.Context(), workspaceID, other, guest.ID, "member", true)); err != nil {
				t.Fatal(err)
			}
			f.scaleTriageWriterFixture.prepare = f.prepare(func(t *testing.T) {
				f.mutate(t, "application_grants.seed", func(data *domain.Bootstrap) {
					for client, person := range map[string]string{"follow-member": member.ID, "follow-guest": guest.ID, "follow-installed": ""} {
						data.OAuthApplications = append(data.OAuthApplications, domain.OAuthApplication{ID: "app-" + client, ClientID: client, Name: client, Scopes: []string{"read"}, WebhookEnabled: true, WebhookURL: "https://example.com/" + client, WebhookResourceTypes: []string{"Issue"}, CreatorID: f.data.Viewer.ID, RedirectURIs: []string{}, CreatedAt: at, UpdatedAt: at})
						if person != "" {
							data.OAuthAuthorizations = append(data.OAuthAuthorizations, domain.OAuthAuthorization{ID: client + person, ClientID: client, UserID: person, Scopes: []string{"read"}, CreatedAt: at})
						}
					}
				})
				if _, err := f.repository.InstallApplication(t.Context(), workspace, app, ""); err != nil {
					t.Fatal(err)
				}
			})
			defer func() { f.scaleTriageWriterFixture.prepare = nil }()
			s := f.service(t, source)
			s.reconcileApplicationWebhooks(t.Context(), workspace)
			hook := func(client string) domain.Webhook {
				t.Helper()
				hook, err := s.store.WebhookForDelivery(t.Context(), workspace, managedWebhookID(workspace, client))
				if err != nil {
					t.Fatal(err)
				}
				return hook
			}
			queue := func(client, step, teams string) string {
				t.Helper()
				webhook := hook(client)
				id := strings.Join([]string{"whd", source, step, teams}, "-")
				if _, err := s.store.EnqueueWebhookDelivery(t.Context(), domain.WebhookDelivery{ID: id, WorkspaceKey: workspace, WebhookID: webhook.ID, URL: webhook.URL, SecretRef: webhookSecretRef(webhook), Kind: domain.WebhookDeliveryKindEvent, EventID: id, EventType: "Issue", Action: "update", Payload: json.RawMessage(`{}`), MaxAttempts: 3, PublicTeamIDs: strings.Split(teams, ",")}); err != nil {
					t.Fatal(err)
				}
				return id
			}
			sent := func(id string) (bool, domain.WebhookDelivery) {
				t.Helper()
				delivery, err := s.store.WebhookDelivery(t.Context(), workspace, id)
				if err != nil {
					t.Fatal(err)
				}
				mu.Lock()
				defer mu.Unlock()
				return received[id], delivery
			}
			// attempt queues and attempts one delivery per team list after the
			// change. No reconcile runs in between.
			attempt := func(client, step string, change error, want map[string]bool) {
				t.Helper()
				if change != nil {
					t.Fatal(change)
				}
				for teams, wanted := range want {
					id := queue(client, step, teams)
					s.runWebhookDelivery(t.Context(), id, time.Now().UTC().Add(time.Second))
					if got, delivery := sent(id); got != wanted || (delivery.Status == domain.WebhookDeliveryCanceled) == wanted {
						t.Errorf("%s: event of %s sent=%t status=%s, want sent=%t", step, teams, got, delivery.Status, wanted)
					}
				}
			}
			attempt("follow-member", "a-member", nil, map[string]bool{f.public: true, "tm-parent": true, f.private: false})
			attempt("follow-guest", "a-guest", nil, map[string]bool{f.public: true, other: true, "tm-parent": false})
			attempt("follow-installed", "installed", nil, map[string]bool{f.public: true, other: false})

			// A failed read leaves the delivery to a later attempt.
			for name, marker := range map[string]string{"people": people, "memberships": memberships} {
				id := queue("follow-member", "failed-"+name, f.public)
				ctx, cancel := context.WithCancel(t.Context())
				reached := false
				now := time.Now().UTC().Add(time.Second)
				s.runWebhookDelivery(store.WithSQLStatementObserver(ctx, func(query string) {
					if strings.Contains(query, marker) {
						reached = true
						cancel()
					}
				}), id, now)
				cancel()
				if got, delivery := sent(id); !reached || got || delivery.Status == domain.WebhookDeliveryCanceled || delivery.CompletedAt != nil || delivery.Attempt != 0 {
					t.Errorf("failed %s read: reached=%t sent=%t status=%s attempt=%d", name, reached, got, delivery.Status, delivery.Attempt)
				}
				s.runWebhookDelivery(t.Context(), id, now.Add(webhookDeliveryLease+time.Second))
				if got, delivery := sent(id); !got || delivery.Status != domain.WebhookDeliverySucceeded {
					t.Errorf("after a failed %s read: sent=%t status=%s", name, got, delivery.Status)
				}
			}

			// The statements this check adds.
			for client, want := range map[string]int{"follow-installed": 1, "follow-member": 1, "": 0} {
				webhook := domain.Webhook{ID: "plain", URL: "https://example.com/plain", Enabled: true}
				if client != "" {
					webhook = hook(client)
				}
				all, added, home, registry := 0, 0, 0, 0
				ctx := store.WithSQLStatementObserver(t.Context(), func(query string) {
					all++
					// The installation snapshot also verifies the home team's
					// metadata revision and finds current client registrations.
					if strings.Contains(query, "SELECT workspace_id,(SELECT COALESCE(SUM(revision),0) FROM workspace_cache_revisions") {
						home++
					}
					if strings.Contains(query, "SELECT w.workspace_key,w.workspace_id,") {
						registry++
					}
					if strings.Contains(query, people) || strings.Contains(query, memberships) || strings.Contains(query, installation) {
						added++
					}
				})
				reason, err := s.webhookDeliveryRejection(ctx, webhook, domain.WebhookDelivery{WorkspaceKey: workspace, Kind: domain.WebhookDeliveryKindEvent, EventType: "Issue", PublicTeamIDs: []string{f.public}})
				policy := 0
				if client == "follow-installed" {
					policy = 1
				}
				if err != nil || reason != "" || added != want || client != "" && (home != policy || registry != policy || all != want+home+registry) {
					t.Errorf("%q: %d grant, %d home, %d registry of %d statements, want %d grant and %d each policy (%q %v)", client, added, home, registry, all, want, policy, reason, err)
				}
			}

			queued := []string{queue("follow-member", "queued", "tm-parent"), queue("follow-guest", "queued", other)}
			attempt("follow-member", "member-to-guest", s.store.UpdateMemberRole(t.Context(), workspaceID, member.ID, "guest"), map[string]bool{f.public: true, "tm-parent": false, "tm-parent," + f.public: true})
			attempt("follow-guest", "guest-left-team", s.store.SetTeamMembership(t.Context(), workspaceID, other, guest.ID, "member", false), map[string]bool{f.public: true, other: false})
			for _, id := range queued {
				s.runWebhookDelivery(t.Context(), id, time.Now().UTC().Add(time.Second))
				if got, delivery := sent(id); got || delivery.Status != domain.WebhookDeliveryCanceled {
					t.Errorf("%s queued before the change: sent=%t status=%s", id, got, delivery.Status)
				}
			}

			// An archived or a retired team's events are not sent until the team is back.
			for name, end := range map[string]func(*domain.Team, *time.Time){
				"archived": func(team *domain.Team, at *time.Time) { team.ArchivedAt = at },
				"retired":  func(team *domain.Team, at *time.Time) { team.RetiredAt = at },
			} {
				for _, step := range []struct {
					name string
					at   *time.Time
					sent bool
				}{{name, &at, false}, {name + "-returned", nil, true}} {
					f.mutate(t, "application_grants.team", func(data *domain.Bootstrap) {
						end(&data.Teams[slices.IndexFunc(data.Teams, func(team domain.Team) bool { return team.ID == f.public })], step.at)
					})
					attempt("follow-member", step.name, nil, map[string]bool{f.public: step.sent})
				}
			}

			// Sessions and notifications are for installed applications only. An
			// installation is asked again when the webhook has been read.
			refused := func(webhook domain.Webhook, eventType string) {
				t.Helper()
				reason, err := s.webhookDeliveryRejection(t.Context(), webhook, domain.WebhookDelivery{WorkspaceKey: workspace, Kind: domain.WebhookDeliveryKindEvent, EventType: eventType, PublicTeamIDs: []string{f.public}, Payload: json.RawMessage(`{}`)})
				if err != nil || reason == "" {
					t.Errorf("%s of %s: rejection %q (%v)", eventType, webhook.ApplicationClientID, reason, err)
				}
			}
			refused(hook("follow-member"), "AgentSessionEvent")
			refused(hook("follow-member"), "AppUserNotification")
			installed := hook("follow-installed")
			inactive := app
			inactive.Active = false
			inactive, err := f.repository.InstallApplication(t.Context(), workspace, inactive, "")
			if err != nil {
				t.Fatal(err)
			}
			refused(installed, "Issue")
			if _, err := f.repository.UninstallApplication(t.Context(), workspace, inactive.ID); err != nil {
				t.Fatal(err)
			}
			refused(installed, "Issue")
		})
	}
}

// A change of a member's access reconciles the application webhooks once it is
// committed. Many changes share few reconciles, and none of them is missed.
func TestMemberChangesReconcileApplicationWebhooks(t *testing.T) {
	f := scaleTeamCreateSetup(t)
	oldSlots, oldPause := webhookDeliverySlots, applicationMemberPause
	webhookDeliverySlots, applicationMemberPause = make(chan struct{}), 100*time.Millisecond
	t.Cleanup(func() { webhookDeliverySlots, applicationMemberPause = oldSlots, oldPause })
	workspace, workspaceID, guest := f.data.Workspace.URLKey, f.data.Workspace.ID, f.principals[3].user
	at := time.Date(2026, 4, 5, 6, 7, 8, 0, time.UTC)
	const people = "LEFT JOIN team_memberships t ON t.workspace_id=m.workspace_id AND t.user_id=m.user_id AND m.role IN ('guest','app')"
	for _, source := range []string{"legacy", "warm"} {
		t.Run(source, func(t *testing.T) {
			_, member := resourceAccessScaleJoin(t, f.scalePlatformFixture, "changed-member", idgen.New("changed-")+"@example.test", "member", f.public)
			f.scaleTriageWriterFixture.prepare = f.prepare(func(t *testing.T) {
				f.mutate(t, "application_grants.seed", func(data *domain.Bootstrap) {
					data.OAuthApplications = append(data.OAuthApplications, domain.OAuthApplication{ID: "app-changed", ClientID: "changed", Name: "changed", Scopes: []string{"read"}, WebhookEnabled: true, WebhookURL: "https://hooks.example.test/changed", WebhookResourceTypes: []string{"Issue"}, CreatorID: f.data.Viewer.ID, RedirectURIs: []string{}, CreatedAt: at, UpdatedAt: at})
					// So many that a reconcile reads the last ones in a second statement.
					persons := []string{member.ID, guest.ID}
					for index := range 500 {
						persons = append(persons, fmt.Sprintf("zz-left-%03d", index))
					}
					for _, person := range persons {
						data.OAuthAuthorizations = append(data.OAuthAuthorizations, domain.OAuthAuthorization{ID: "changed-" + person, ClientID: "changed", UserID: person, Scopes: []string{"read"}, CreatedAt: at})
					}
				})
			})
			defer func() { f.scaleTriageWriterFixture.prepare = nil }()
			s := f.service(t, source)
			var statements atomic.Int64
			var held atomic.Pointer[chan struct{}]
			background := s.backgroundWork()
			defer func() { <-background.stop() }()
			background.ctx = store.WithSQLStatementObserver(background.ctx, func(query string) {
				if !strings.Contains(query, people) {
					return
				}
				if statements.Add(1)%2 == 0 {
					if release := held.Swap(nil); release != nil {
						select {
						case <-*release:
						case <-background.ctx.Done():
						}
					}
				}
			})
			waiting := func() bool {
				value, ok := s.webhookReconciles.Load(applicationReconcileKey{workspace, true})
				return ok && value.(*applicationReconcile).waiting.Load()
			}
			// The worker clears waiting before reading either page. It stays
			// counted through the write and any handoff to another pass.
			idle := func() bool {
				background.mu.Lock()
				defer background.mu.Unlock()
				return background.running == 0
			}
			settle := func() int64 {
				t.Helper()
				streamWait(t, "member webhook reconciles", idle)
				pages := statements.Load()
				if waiting() || pages%2 != 0 {
					t.Fatalf("incomplete reconcile: waiting=%t, pages=%d", waiting(), pages)
				}
				return pages / 2
			}
			reaches := func(step string, want bool) {
				t.Helper()
				settle()
				for _, row := range f.rows(t, `SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='webhooks'`, workspace) {
					var hook domain.Webhook
					if err := json.Unmarshal([]byte(row[0].(string)), &hook); err != nil {
						t.Fatal(err)
					}
					if hook.ApplicationClientID == "changed" {
						if slices.Contains(hook.TeamIDs, "tm-parent") != want {
							t.Fatalf("%s: webhook teams=%v, want tm-parent=%t", step, hook.TeamIDs, want)
						}
						return
					}
				}
				t.Fatalf("%s: missing application webhook", step)
			}
			event := func(kind string) {
				_ = s.dispatchWebhookEvent(t.Context(), &routedEvent{workspace: workspace, event: domain.DomainEvent{ID: "event-" + kind, Type: kind}})
			}
			event("team_member.updated")
			reaches("authorized", true)

			// The role is committed first, and a refused role starts nothing.
			queued := 0
			ctx := store.WithSQLStatementObserver(t.Context(), func(string) {
				if waiting() {
					queued++
				}
			})
			before := statements.Load()
			if err := s.setMemberRole(ctx, workspaceID, workspace, member.ID, "nobody"); err == nil || waiting() || statements.Load() != before {
				t.Errorf("a refused role: %v, waiting=%t", err, waiting())
			}
			if err := s.setMemberRole(ctx, workspaceID, workspace, member.ID, "guest"); err != nil || queued != 0 {
				t.Fatalf("role: %v, %d statements after the reconcile was started", err, queued)
			}
			reaches("guest", false)

			// The reconcile has read the member already when the role changes back.
			hold := func() chan struct{} {
				t.Helper()
				settle()
				release := make(chan struct{})
				held.Store(&release)
				event("team_member.updated")
				streamWait(t, "second member page", func() bool { return held.Load() == nil || idle() })
				if idle() {
					close(release)
					t.Fatal("reconcile reported idle during the second member page")
				}
				return release
			}
			release := hold()
			err := s.setMemberRole(t.Context(), workspaceID, workspace, member.ID, "member")
			close(release)
			if err != nil {
				t.Fatal(err)
			}
			reaches("changed during a reconcile", true)

			// A directory that changes a thousand people one by one.
			release = hold()
			start := statements.Load()/2 - 1 // the one held has not ended
			for range 1000 {
				event("scim.audited")
			}
			close(release)
			if runs := settle() - start; runs != 2 {
				t.Errorf("1000 changes during a reconcile led to %d, want that one and one more", runs)
			}
			// Keep changes arriving across successive starts, even on a fast machine.
			const batches = 10
			start = settle()
			began := time.Now()
			for range batches {
				for range 1000 / batches {
					event("scim.audited")
				}
				streamWait(t, "next member reconcile start", func() bool { return !waiting() })
			}
			elapsed := time.Since(began)
			most := int64(elapsed/applicationMemberPause) + 2
			if runs := settle() - start; runs < batches || runs > most {
				t.Errorf("1000 changes in %s led to %d reconciles, want %d to %d", elapsed, runs, batches, most)
			}

			// Without a reconcile the role changes all the same.
			<-background.stop()
			if err := s.setMemberRole(t.Context(), workspaceID, workspace, member.ID, "guest"); err != nil || waiting() {
				t.Errorf("role during a shutdown: %v, waiting=%t", err, waiting())
			}
			if role, _, err := s.store.WorkspaceRole(t.Context(), workspaceID, member.ID); err != nil || role != "guest" {
				t.Errorf("role = %q (%v), want guest", role, err)
			}
			// The regular sweep of the next server start catches up.
			(&server{store: s.store}).reconcileAllApplicationWebhooks(t.Context())
			reaches("sweep", false)
		})
	}
}
