package main

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/outbound"
	"flow/api/internal/store"
)

// A retry of the same delivery follows what another server changed since the
// attempt before it.
func TestApplicationDeliveryRetriesReadPresentAccess(t *testing.T) {
	f := scaleTeamCreateSetup(t)
	oldSlots := webhookDeliverySlots
	webhookDeliverySlots = make(chan struct{})
	t.Cleanup(func() { webhookDeliverySlots = oldSlots })
	var mu sync.Mutex
	received, down := map[string]int{}, true
	var during func(string)
	receiver := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if during != nil {
			during(r.Header.Get("Flow-Delivery"))
		}
		mu.Lock()
		defer mu.Unlock()
		received[r.Header.Get("Flow-Delivery")]++
		if down {
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	t.Cleanup(receiver.Close)
	useOutboundPolicy(t, outbound.Config{}, intranetDNS{"example.com": "93.184.216.34"}, receiver)
	roots := x509.NewCertPool()
	roots.AddCert(receiver.Certificate())
	outboundPolicy = outboundPolicy.WithRoots(roots)
	const client, child, root = "retry-app", "retry-child", "retry-root"
	workspace, workspaceID := f.data.Workspace.URLKey, f.data.Workspace.ID
	at := time.Date(2026, 4, 5, 6, 7, 8, 0, time.UTC)
	_, first := resourceAccessScaleJoin(t, f.scalePlatformFixture, "retry-first", idgen.New("retry-")+"@example.test", "member", f.public)
	_, second := resourceAccessScaleJoin(t, f.scalePlatformFixture, "retry-second", idgen.New("retry-")+"@example.test", "member", f.public)
	grant := func(person string) domain.OAuthAuthorization {
		return domain.OAuthAuthorization{ID: client + person, ClientID: client, UserID: person, Scopes: []string{"read"}, CreatedAt: at}
	}
	role := func(t *testing.T, person, role string) {
		t.Helper()
		if err := f.repository.UpdateMemberRole(t.Context(), workspaceID, person, role); err != nil {
			t.Fatal(err)
		}
	}
	for _, source := range []string{"legacy", "warm"} {
		t.Run(source, func(t *testing.T) {
			role(t, first.ID, "member")
			f.scaleTriageWriterFixture.prepare = f.prepare(func(t *testing.T) {
				f.mutate(t, "application_retry.seed", func(data *domain.Bootstrap) {
					data.Teams = append(data.Teams, domain.Team{ID: root, Key: "RTR", Name: "Root"}, domain.Team{ID: child, Key: "RTC", Name: "Child"})
					data.TeamSettings[root] = domain.TeamSettings{TeamID: root}
					data.TeamSettings[child] = domain.TeamSettings{TeamID: child, ParentTeamID: root}
					data.OAuthApplications = append(data.OAuthApplications, domain.OAuthApplication{ID: "app-" + client, ClientID: client, Name: client, Scopes: []string{"read"}, WebhookEnabled: true, WebhookURL: "https://example.com/" + client, WebhookResourceTypes: []string{"Issue"}, CreatorID: f.data.Viewer.ID, RedirectURIs: []string{}, CreatedAt: at, UpdatedAt: at})
					data.OAuthAuthorizations = append(data.OAuthAuthorizations, grant(first.ID))
				})
			})
			defer func() { f.scaleTriageWriterFixture.prepare = nil }()
			s := f.service(t, source)
			s.reconcileApplicationWebhooks(t.Context(), workspace)
			webhook, err := s.store.WebhookForDelivery(t.Context(), workspace, managedWebhookID(workspace, client))
			if err != nil {
				t.Fatal(err)
			}
			queueFor := func(name, team string) string {
				t.Helper()
				id := "whd-retry-" + source + "-" + name
				if _, err := s.store.EnqueueWebhookDelivery(t.Context(), domain.WebhookDelivery{ID: id, WorkspaceKey: workspace, WebhookID: webhook.ID, URL: webhook.URL, SecretRef: webhookSecretRef(webhook), Kind: domain.WebhookDeliveryKindEvent, EventID: id, EventType: "Issue", Action: "update", Payload: json.RawMessage(`{}`), MaxAttempts: 5, PublicTeamIDs: []string{team}}); err != nil {
					t.Fatal(err)
				}
				return id
			}
			queue := func(name string) string {
				t.Helper()
				return queueFor(name, child)
			}
			attempt := func(id string, answer bool, now time.Time) (int, domain.WebhookDelivery) {
				t.Helper()
				mu.Lock()
				down = !answer
				mu.Unlock()
				s.runWebhookDelivery(t.Context(), id, now)
				delivery, err := s.store.WebhookDelivery(t.Context(), workspace, id)
				if err != nil {
					t.Fatal(err)
				}
				mu.Lock()
				defer mu.Unlock()
				return received[id], delivery
			}
			team := func(id string, private bool) func(*domain.Bootstrap) {
				return func(data *domain.Bootstrap) {
					data.Teams[slices.IndexFunc(data.Teams, func(item domain.Team) bool { return item.ID == id })].Private = private
				}
			}
			access := func(value string) func(*domain.Bootstrap) {
				return func(data *domain.Bootstrap) {
					settings := data.TeamSettings[child]
					settings.Access = value
					data.TeamSettings[child] = settings
				}
			}
			revoked := func(when *time.Time) func(*domain.Bootstrap) {
				return func(data *domain.Bootstrap) {
					data.OAuthAuthorizations[slices.IndexFunc(data.OAuthAuthorizations, func(item domain.OAuthAuthorization) bool { return item.ID == client+first.ID })].RevokedAt = when
				}
			}
			// f.repository is the other server.
			change := func(edit func(*domain.Bootstrap)) func() {
				return func() { f.mutate(t, "application_retry.change", edit) }
			}
			for _, item := range []struct {
				name         string
				change, undo func()
				sent         bool
			}{
				{name: "unchanged", change: func() {}, undo: func() {}, sent: true},
				{name: "guest", change: func() { role(t, first.ID, "guest") }, undo: func() { role(t, first.ID, "member") }},
				{name: "private-team", change: change(team(child, true)), undo: change(team(child, false))},
				{name: "restricted-team", change: change(access("restricted")), undo: change(access(""))},
				{name: "private-parent", change: change(team(root, true)), undo: change(team(root, false))},
				{name: "revoked", change: change(revoked(&at)), undo: change(revoked(nil))},
				{name: "another-person", sent: true, change: func() {
					role(t, first.ID, "guest")
					f.mutate(t, "application_retry.change", func(data *domain.Bootstrap) {
						data.OAuthAuthorizations = append(data.OAuthAuthorizations, grant(second.ID))
					})
				}, undo: func() {}},
			} {
				id, now := queue(item.name), time.Now().UTC().Add(time.Second)
				if count, delivery := attempt(id, false, now); count != 1 || delivery.CompletedAt != nil || delivery.Status == domain.WebhookDeliveryCanceled {
					t.Fatalf("%s: first attempt count=%d status=%s", item.name, count, delivery.Status)
				}
				if len(s.applicationGrants.get([2]string{workspace, client}).grants) == 0 {
					t.Fatalf("%s: the first attempt remembered nobody", item.name)
				}
				item.change()
				count, delivery := attempt(id, true, now.Add(48*time.Hour))
				if item.sent && (count != 2 || delivery.Status != domain.WebhookDeliverySucceeded) || !item.sent && (count != 1 || delivery.Status != domain.WebhookDeliveryCanceled) {
					t.Errorf("%s: retry count=%d status=%s, want sent=%t", item.name, count, delivery.Status, item.sent)
				}
				if item.name == "revoked" && len(s.applicationGrants.entries) != 0 {
					t.Error("an application without authorizations is still remembered")
				}
				item.undo()
			}

			// Nobody is left: the deliveries of a batch share the full read.
			role(t, second.ID, "guest")
			defer role(t, second.ID, "member")
			const queued = 60
			for i := range queued {
				queue(fmt.Sprintf("batch-%d", i))
			}
			scans := 0
			ctx := store.WithSQLStatementObserver(t.Context(), func(query string) {
				if strings.Contains(query, "field='oauthAuthorizations' AND") && strings.Contains(query, "LIKE") {
					scans++
				}
			})
			for range 2 {
				s.processDueWebhookDeliveries(ctx, time.Now().UTC().Add(time.Second))
			}
			for i := range queued {
				delivery, err := s.store.WebhookDelivery(t.Context(), workspace, fmt.Sprintf("whd-retry-%s-batch-%d", source, i))
				if err != nil || delivery.Status != domain.WebhookDeliveryCanceled {
					t.Fatalf("batch delivery %d: status=%s (%v), want canceled", i, delivery.Status, err)
				}
			}
			if scans == 0 || scans > queued/3 {
				t.Errorf("%d full reads for %d deliveries nobody may read", scans, queued)
			}

			// A run refuses one delivery. While it sends the next, a person
			// authorizes the application and new events are queued. The refusal
			// is not theirs.
			f.mutate(t, "application_retry.change", func(data *domain.Bootstrap) {
				data.OAuthAuthorizations = slices.DeleteFunc(data.OAuthAuthorizations, func(item domain.OAuthAuthorization) bool { return item.ID == client+second.ID })
			})
			role(t, second.ID, "member")
			status := func(id string) string {
				t.Helper()
				delivery, err := s.store.WebhookDelivery(t.Context(), workspace, id)
				if err != nil {
					t.Fatal(err)
				}
				return delivery.Status
			}
			refused, open := queue("late-1"), queueFor("late-2", f.public)
			var kicked, later string
			during = func(id string) {
				if id != open {
					return
				}
				if got := status(refused); got != domain.WebhookDeliveryCanceled {
					t.Errorf("the delivery before has status %s, want canceled", got)
				}
				f.mutate(t, "application_retry.change", func(data *domain.Bootstrap) {
					again := grant(second.ID)
					again.ID += "-again"
					data.OAuthAuthorizations = append(data.OAuthAuthorizations, again)
				})
				kicked, later = queue("late-3"), queue("late-4")
				s.runWebhookDelivery(t.Context(), kicked, time.Now().UTC().Add(time.Second))
			}
			s.processDueWebhookDeliveries(t.Context(), time.Now().UTC().Add(time.Second))
			during = nil
			s.processDueWebhookDeliveries(t.Context(), time.Now().UTC().Add(time.Second))
			for _, id := range []string{open, kicked, later} {
				if id == "" || status(id) != domain.WebhookDeliverySucceeded {
					t.Errorf("%q queued after a person authorized the application was not sent", id)
				}
			}

			// Unused entries go on the scheduler's tick, on any server.
			if len(s.applicationGrants.entries) != 1 {
				t.Fatalf("%d applications remembered, want 1", len(s.applicationGrants.entries))
			}
			stopped, stop := context.WithCancel(t.Context())
			stop()
			for _, age := range []time.Duration{0, 2 * applicationGrantIdle} {
				element := s.applicationGrants.order.Front()
				entry := element.Value.(applicationGrantEntry)
				entry.used = time.Now().Add(-age)
				element.Value = entry
				s.settingsLastSweep.Store(time.Now().Unix() / 60)
				_ = s.runDeliverySchedulerTick(stopped)
				if kept := len(s.applicationGrants.entries) == 1; kept != (age == 0) {
					t.Errorf("entry unused for %s kept=%t", age, kept)
				}
			}
		})
	}
}

func TestApplicationGrantMemoryIsBounded(t *testing.T) {
	var memory applicationGrantMemory
	key := func(i int) [2]string { return [2]string{"workspace", fmt.Sprint(i)} }
	people := make([]store.ApplicationGrant, applicationGrantPeople+5)
	for i := range people {
		people[i] = store.ApplicationGrant{ID: fmt.Sprint("grant-", i), UserID: fmt.Sprint("person-", i)}
	}
	for i := range applicationGrantEntries {
		memory.put(applicationGrantEntry{key: key(i), grants: people})
	}
	if got := memory.get(key(0)); len(got.grants) != applicationGrantPeople {
		t.Errorf("%d people kept, want %d", len(got.grants), applicationGrantPeople)
	}
	memory.put(applicationGrantEntry{key: key(applicationGrantEntries), grants: people[:1]})
	if len(memory.entries) != applicationGrantEntries || memory.order.Len() != applicationGrantEntries {
		t.Errorf("%d entries, want %d", len(memory.entries), applicationGrantEntries)
	}
	if memory.get(key(0)).grants == nil || memory.get(key(1)).grants != nil {
		t.Error("the entry not used for the longest time should have gone")
	}
}
