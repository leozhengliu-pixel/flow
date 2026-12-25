package store

import (
	"context"
	"flow/api/internal/domain"
	"reflect"
	"testing"
	"time"
)

func TestWebhookHealthRecoveryBeforeDisable(t *testing.T) {
	for _, path := range []string{"scoped", "dedicated"} {
		for _, mode := range []string{"uncoordinated", "coordinated"} {
			t.Run(path+"/"+mode, func(t *testing.T) {
				f, _, ws := coldIncrementalFixture(t)
				ctx := t.Context()
				now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
				since := now.Add(-24 * time.Hour)
				hook := domain.Webhook{ID: "webhook_health_recovery", Enabled: true, URL: "https://example.test/event", TeamRestriction: "all", FailingSince: &since, CreatorID: f.data.Viewer.ID}
				seedWebhookHealthForBounds(t, f, ws, hook)
				standby := coldIncrementalReloadedView(t, f, ws)
				peer := coldIncrementalReloadedView(t, f, ws)
				if mode == "coordinated" {
					standby.SetWorkspaceCoordinator(scaleColdWriteCoordinator(func(_ context.Context, _ string, apply func() error) error { return apply() }))
				}
				initial := webhookHealthCounts(t, f, ws, hook.ID)
				// The clear finishes before the decision. No legal ordering permits
				// a callback to disable on the strength of the old failure period.
				if handled, err := writeWebhookHealthForBounds(ctx, peer, ws, hook.ID, nil, path == "scoped"); !handled || err != nil {
					t.Fatalf("clear handled=%v err=%v", handled, err)
				}
				recovered := webhookHealthCounts(t, f, ws, hook.ID)
				hook.FailingSince = nil
				if got, err := standby.WebhookForDelivery(ctx, ws, hook.ID); err != nil || !resourceWireEqual(got, hook) || recovered.version <= initial.version || recovered.updates != initial.updates+1 {
					t.Fatalf("unconfirmed recovery: %v counts=%+v -> %+v", err, initial, recovered)
				}
				content := scaleDisableContent(t, standby, ws)
				disable := scaleDisableMutation(hook.ID, "recovery-check", now, nil)
				stale := 0
				err := standby.MutateFailingWebhookDisable(ctx, ws, hook.ID, func(b *domain.Bootstrap) error {
					if len(b.Webhooks) != 1 || b.Webhooks[0].ID != hook.ID {
						t.Fatal("unexpected disable target")
					}
					if b.Webhooks[0].FailingSince == nil {
						return ErrNoMutation
					}
					stale++
					return disable(b)
				})
				if err != nil {
					t.Fatal(err)
				}
				got, err := standby.WebhookForDelivery(ctx, ws, hook.ID)
				if err != nil {
					t.Fatal(err)
				}
				final := webhookHealthCounts(t, f, ws, hook.ID)
				entries, err := standby.ListAuditEntries(ctx, f.data.Workspace.ID, AuditQuery{ResourceID: hook.ID})
				if err != nil {
					t.Fatal(err)
				}
				contentChanged := !reflect.DeepEqual(content, scaleDisableContent(t, standby, ws))
				t.Logf("stale callbacks=%d enabled=%v failing=%v counts=%+v -> %+v audit=%d contentChanged=%v", stale, got.Enabled, got.FailingSince != nil, recovered, final, len(entries), contentChanged)
				if stale != 0 || !resourceWireEqual(got, hook) || recovered != final || len(entries) != 0 || contentChanged {
					t.Fatal("a completed recovery must not lead to an automatic disable or side effects")
				}
			})
		}
	}
}

func TestWebhookDisableUnpublished(t *testing.T) {
	for _, prior := range []string{"missing", "disabled"} {
		t.Run(prior, func(t *testing.T) {
			f, view, ws := coldIncrementalFixture(t)
			now := time.Now().UTC()
			since := now.Add(-48 * time.Hour)
			hook := domain.Webhook{ID: "webhook_unpublished", CreatorID: f.data.Viewer.ID, TeamRestriction: "all", URL: "https://example.test/event", FailingSince: &since}
			if prior == "disabled" {
				seedWebhookHealthForBounds(t, f, ws, hook)
				view = coldIncrementalReloadedView(t, f, ws)
			}
			disable := scaleDisableMutation(hook.ID, "notice-"+ws, now, nil)
			statements := 0
			ctx := WithSQLStatementObserver(t.Context(), func(string) { statements++ })
			if err := view.MutateFailingWebhookDisable(ctx, ws, hook.ID, disable); err != nil || statements != 0 {
				t.Fatalf("clean copy: statements=%d err=%v", statements, err)
			}
			hook.Enabled = true
			seedWebhookHealthForBounds(t, f, ws, hook)
			if prior == "disabled" {
				view.metadataResidency.logical[ws].behind.Store(true)
			} else {
				view.markUnpublished(ws)
			}
			if err := view.MutateFailingWebhookDisable(t.Context(), ws, hook.ID, disable); err != nil {
				t.Fatal(err)
			}
			if got, err := view.WebhookForDelivery(t.Context(), ws, hook.ID); err != nil || got.Enabled || got.DisabledReason != "deliveryFailures" {
				t.Fatalf("enabled=%v reason=%q err=%v", got.Enabled, got.DisabledReason, err)
			}
		})
	}
}
