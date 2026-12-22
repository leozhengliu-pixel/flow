package store

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

func TestWebhookRefreshOutsideLocks(t *testing.T) {
	for _, operation := range []string{"failure", "disable"} {
		for _, mode := range []string{"current", "delta", "no-base", "coordinator-race", "cancel"} {
			t.Run(operation+"/"+mode, func(t *testing.T) {
				f, _, ws := coldIncrementalFixture(t)
				now := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
				since := now.Add(-24 * time.Hour)
				hook := domain.Webhook{ID: "webhook_refresh", Enabled: true, URL: "https://example.test/event", TeamRestriction: "all", FailingSince: &since, CreatorID: f.data.Viewer.ID}
				seedWebhookHealthForBounds(t, f, ws, hook)
				view := coldIncrementalReloadedView(t, f, ws)
				if mode == "delta" || mode == "no-base" || mode == "cancel" {
					writerPeerChange(t, f, ws, 1)
				}
				if mode == "current" || mode == "no-base" || mode == "cancel" {
					forgetColdPublications(view.metadataResidency, ws)
				}

				var coordinated bool
				var attempts, callbacks, scans int
				view.SetWorkspaceCoordinator(scaleColdWriteCoordinator(func(_ context.Context, key string, apply func() error) error {
					attempts++
					if key != ws {
						t.Fatal("changed workspace")
					}
					if mode == "coordinator-race" && attempts == 1 {
						// A recovery commits between preflight and lock acquisition.
						peer := coldIncrementalReloadedView(t, f, ws)
						if handled, err := peer.TryWebhookHealth(t.Context(), ws, hook.ID, nil); err != nil || !handled {
							t.Fatalf("peer recovery handled=%v err=%v", handled, err)
						}
					}
					coordinated = true
					defer func() { coordinated = false }()
					return apply()
				}))
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				ctx = WithSQLStatementObserver(ctx, func(q string) {
					if !strings.Contains(q, "FROM workspace_metadata_records r LEFT JOIN record_versions v") {
						return
					}
					scans++
					if coordinated || !view.writeMu.TryLock() {
						t.Error("version directory scanned under coordinator or write lock")
					} else {
						view.writeMu.Unlock()
					}
					if mode == "cancel" {
						cancel()
					}
				})
				var events, realtime []string
				view.SetWebhookSink(func(_ string, e domain.DomainEvent) {
					if coordinated {
						t.Error("published under coordinator")
					}
					events = append(events, e.ID)
				})
				view.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) { realtime = append(realtime, e.ID) })
				var err error
				// The network databases share a global audit primary key across
				// these otherwise independent workspace fixtures.
				notificationID := idgen.New("refresh-disable-")
				eventType := "webhook.delivery_failed"
				if operation == "failure" {
					err = view.RecordWebhookDeliveryFailure(ctx, ws, domain.WebhookFailureEvent{ID: "refresh-failure", WebhookID: hook.ID, CreatedAt: now}, 503)
				} else {
					eventType = "webhook.auto_disabled"
					disable := scaleDisableMutation(hook.ID, notificationID, now, nil)
					err = view.MutateFailingWebhookDisable(ctx, ws, hook.ID, func(b *domain.Bootstrap) error {
						callbacks++
						if !coordinated || len(b.Webhooks) != 1 || b.Webhooks[0].ID != hook.ID {
							t.Fatal("unexpected callback context")
						}
						if b.Webhooks[0].FailingSince == nil {
							return ErrNoMutation
						}
						return disable(b)
					})
				}
				wantAttempts, wantCallbacks, wantEvents := 1, 0, 1
				if operation == "disable" {
					wantCallbacks = 1
				}
				switch mode {
				case "cancel":
					wantAttempts, wantCallbacks, wantEvents = 0, 0, 0
					if !errors.Is(err, context.Canceled) {
						t.Fatalf("expected cancellation, got %v", err)
					}
				case "coordinator-race":
					wantAttempts = 2
					if operation == "disable" {
						wantEvents = 0
					}
				}
				if mode != "cancel" && err != nil {
					t.Fatal(err)
				}
				if (scans == 0) != (mode == "current") || attempts != wantAttempts || callbacks != wantCallbacks {
					t.Fatalf("scans=%d attempts=%d callbacks=%d", scans, attempts, callbacks)
				}
				var count int
				var id string
				if err := f.db.QueryRowContext(t.Context(), "SELECT COUNT(*), COALESCE(MAX(id),'') FROM domain_events WHERE workspace_id=? AND event_type=? AND aggregate_id=?", f.data.Workspace.ID, eventType, hook.ID).Scan(&count, &id); err != nil {
					t.Fatal(err)
				}
				if count != wantEvents || len(events) != count || len(realtime) != count || count == 1 && (events[0] != id || realtime[0] != id) {
					t.Fatalf("stored=%d id=%q events=%v realtime=%v", count, id, events, realtime)
				}
				if operation == "disable" {
					var auditCount int
					if err := f.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM audit_events WHERE workspace_id=? AND id=?", f.data.Workspace.ID, notificationID+"-audit").Scan(&auditCount); err != nil || auditCount != wantEvents {
						t.Fatalf("stored audits=%d, want %d: %v", auditCount, wantEvents, err)
					}
				}
				got, err := view.WebhookForDelivery(t.Context(), ws, hook.ID)
				if err != nil || got.Enabled != (operation == "failure" || wantEvents == 0) || (got.FailingSince == nil) != (mode == "coordinator-race") {
					t.Fatalf("unexpected webhook state enabled=%v since=%v err=%v", got.Enabled, got.FailingSince, err)
				}
				if operation == "failure" && count == 1 {
					failures := scaleWebhookFailureSource(t, view, ws)
					if len(failures) != 1 || failures[0].ID != "refresh-failure" {
						t.Fatalf("unexpected failures %v", failures)
					}
				}
			})
		}
	}
}
