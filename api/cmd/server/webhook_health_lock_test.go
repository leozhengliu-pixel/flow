package main

import (
	"database/sql"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

// The worker keeps the webhook it read before sending. A second replica can
// commit the same health transition, remove the hook or replace it while the
// request is in flight. Exercise that ordering without a live HTTP worker.
func TestScaleWebhookHealthNoOpLocks(t *testing.T) { checkWebhookHealthLocks(t, false) }

func TestScaleWebhookHealthTransitions(t *testing.T) { checkWebhookHealthLocks(t, true) }

func checkWebhookHealthLocks(t *testing.T, canonical bool) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo := openScaleServerTestStore(t, config)
	resources := platformDatabaseFixtureScaleTrackResources(t, repo)
	user, token, err := repo.Register(t.Context(), "Webhook owner", idgen.New("health-")+"@example.test", "webhook-health-password")
	if err != nil {
		t.Fatal(err)
	}
	resources.users = append(resources.users, user)
	if err := repo.VerifyEmail(t.Context(), token); err != nil {
		t.Fatal(err)
	}
	user.EmailVerified = true
	data, err := repo.CreateWorkspace(store.ContextWithActor(t.Context(), user), "Webhook health", idgen.New("health-"), "us")
	if err != nil {
		t.Fatal(err)
	}
	workspace := data.Workspace.URLKey
	resources.workspaces = append(resources.workspaces, workspace)
	peer := openScaleServerTestStore(t, config)
	service := &server{store: repo}
	target := domain.Webhook{ID: idgen.New("hook-"), Name: "Target", URL: "https://example.test/target", Enabled: true, TeamRestriction: "all"}
	if canonical {
		target.ID = idgen.New("webhook_")
	}
	legacy := target
	legacy.Name, legacy.TeamRestriction = "Legacy", ""
	other := domain.Webhook{ID: idgen.New("hook-"), Name: "Other", URL: "https://example.test/other", Enabled: true}
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	earlier := now.Add(-time.Minute)
	failing := target
	failing.FailingSince = &earlier
	replacement := target
	replacement.Name, replacement.URL = "Replacement", "https://example.test/new"
	replacedFailing := replacement
	replacedFailing.FailingSince = &earlier

	install := func(t *testing.T, writer *store.SQLiteStore, hook *domain.Webhook) {
		t.Helper()
		if err := writer.ReloadWorkspace(t.Context(), workspace); err != nil {
			t.Fatal(err)
		}
		ctx := store.WithMetadataFields(workspaceFixtureContext(t.Context()), "webhooks")
		if err := writer.MutateWorkspace(ctx, workspace, "test.webhook_health_seed", "", nil, func(b *domain.Bootstrap) error {
			b.Webhooks = []domain.Webhook{other}
			if hook != nil {
				b.Webhooks = append(b.Webhooks, *hook)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	read := func(t *testing.T, id string) *domain.Webhook {
		t.Helper()
		item, err := repo.WebhookForDelivery(t.Context(), workspace, id)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			t.Fatal(err)
		}
		return &item
	}
	head := func(t *testing.T) int64 {
		t.Helper()
		cursor, err := repo.WorkspaceChangeHead(t.Context(), workspace)
		if err != nil {
			t.Fatal(err)
		}
		return cursor
	}
	// The counters are process-wide. Keep the test serial and count only
	// holds attributed to the scoped writer during the synchronous call.
	scopedHolds := func() int64 {
		var n int64
		for name, stats := range store.WriteLockHoldsSnapshot() {
			if strings.HasPrefix(name, "mutateWorkspaceScopedWithAggregate") {
				n += stats[0]
			}
		}
		return n
	}

	for _, tc := range []struct {
		name, status  string
		sent, current *domain.Webhook
		recreate      bool
		wantSince     *time.Time
		change        bool
	}{
		{"healthy_success", domain.WebhookDeliverySucceeded, &target, &target, false, nil, false},
		{"first_retry", domain.WebhookDeliveryRetrying, &target, &target, false, &now, true},
		{"first_failure", domain.WebhookDeliveryFailed, &target, &target, false, &now, true},
		{"recovery", domain.WebhookDeliverySucceeded, &failing, &failing, false, nil, true},
		{"peer_failed_before_retry", domain.WebhookDeliveryRetrying, &target, &failing, false, &earlier, false},
		{"peer_failed_before_failure", domain.WebhookDeliveryFailed, &target, &failing, false, &earlier, false},
		{"peer_recovered", domain.WebhookDeliverySucceeded, &failing, &target, false, nil, false},
		{"deleted", domain.WebhookDeliveryFailed, &target, nil, false, nil, false},
		{"recreated_failing", domain.WebhookDeliveryFailed, &target, &replacedFailing, true, &earlier, false},
		{"recreated_healthy", domain.WebhookDeliveryFailed, &target, &replacement, true, &now, true},
		{"legacy_failure", domain.WebhookDeliveryFailed, &legacy, &legacy, false, &now, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			install(t, repo, tc.sent)
			sent := read(t, target.ID)
			if !reflect.DeepEqual(sent, tc.sent) {
				t.Fatalf("pre-send webhook got %#v, want %#v", sent, tc.sent)
			}
			if tc.recreate {
				install(t, peer, nil)
			}
			if tc.current != tc.sent {
				install(t, peer, tc.current)
			}
			if canonical {
				for {
					p, err := repo.BackfillMetadataCatalog(t.Context(), workspace, "webhooks")
					if err != nil {
						t.Fatal(err)
					}
					if p.Complete {
						break
					}
				}
			}
			want := read(t, target.ID)
			if !reflect.DeepEqual(want, tc.current) {
				t.Fatalf("canonical preimage got %#v, want %#v", want, tc.current)
			}
			if want != nil {
				want.FailingSince = tc.wantSince
				// A legacy hook without a restriction or team IDs becomes
				// "all" on load. Only an actual edit persists that default.
				if tc.change && tc.current == &legacy {
					want.TeamRestriction = "all"
				}
			}
			neighbor := read(t, other.ID)
			if neighbor == nil {
				t.Fatal("missing neighbor")
			}
			coordinator := &deliveryOutcomesCoordinator{}
			repo.SetWorkspaceCoordinator(coordinator)
			defer repo.SetWorkspaceCoordinator(nil)
			var events, realtime int
			repo.SetWebhookSink(func(key string, e domain.DomainEvent) {
				if key != workspace || e.Type != "webhook.updated" || e.AggregateID != target.ID {
					t.Errorf("unexpected event %s/%s/%s", key, e.Type, e.AggregateID)
				}
				events++
			})
			defer repo.SetWebhookSink(nil)
			repo.SetRealtimeSink(func(key string, e domain.RealtimeEvent) {
				if key != workspace || e.Type != "webhook.updated" || e.AggregateID != target.ID {
					t.Errorf("unexpected realtime event %s/%s/%s", key, e.Type, e.AggregateID)
				}
				realtime++
			})
			defer repo.SetRealtimeSink(nil)
			before, holds := head(t), scopedHolds()
			service.recordWebhookHealth(workspace, *sent, domain.WebhookDelivery{
				Kind: domain.WebhookDeliveryKindEvent, WebhookID: target.ID, Status: tc.status,
			}, now)
			local := scopedHolds() - holds
			coordinator.mu.Lock()
			locks := coordinator.locks
			coordinator.mu.Unlock()
			t.Logf("workspace coordinator calls=%d scoped write lock holds=%d", locks, local)
			if (!tc.change || canonical && tc.current != &legacy) && (locks != 0 || local != 0) {
				t.Errorf("health acquired unexpected locks: coordinator=%d local=%d", locks, local)
			}
			wantEvents := 0
			if tc.change {
				wantEvents = 1
			}
			if delta := head(t) - before; delta != int64(wantEvents) || events != wantEvents || realtime != wantEvents {
				t.Errorf("cursor delta=%d events=%d realtime=%d, want %d each", delta, events, realtime, wantEvents)
			}
			if got := read(t, target.ID); !reflect.DeepEqual(got, want) {
				t.Error("canonical target differs from expected state")
			}
			if got := read(t, other.ID); !reflect.DeepEqual(got, neighbor) {
				t.Error("canonical neighbor changed")
			}
		})
	}
}
