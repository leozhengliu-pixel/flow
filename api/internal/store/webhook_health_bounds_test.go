package store

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// Exercise the scoped fallback separately. A declined dedicated operation
// is observable here before the caller falls back.
func writeWebhookHealthForBounds(ctx context.Context, s *SQLiteStore, ws, id string, since *time.Time, scoped bool) (bool, error) {
	ctx = WithMetadataFields(ctx, "webhooks")
	if !scoped {
		return s.TryWebhookHealth(ctx, ws, id, since)
	}
	scope := MetadataRecordScope{Write: []RecordKey{{Kind: "webhooks", ID: id}}}
	return true, s.MutateWorkspaceScoped(ctx, ws, "webhook.updated", id, map[string]any{"health": true}, scope, func(b *domain.Bootstrap) error {
		for i := range b.Webhooks {
			h := &b.Webhooks[i]
			if h.ID == id {
				if (h.FailingSince == nil) == (since == nil) {
					return ErrNoMutation
				}
				h.FailingSince = since
				return nil
			}
		}
		return ErrNoMutation
	})
}

type webhookHealthEvidence struct {
	version           int64
	updates, disables int
}

func webhookHealthCounts(t *testing.T, f scaleFixture, ws, id string) webhookHealthEvidence {
	t.Helper()
	var c webhookHealthEvidence
	err := f.db.QueryRowContext(t.Context(), `SELECT version,
  (SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND aggregate_id=? AND event_type='webhook.updated'),
  (SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND aggregate_id=? AND event_type='webhook.auto_disabled')
  FROM record_versions WHERE workspace_key=? AND field='webhooks' AND record_key=? AND deleted=0`,
		f.data.Workspace.ID, id, f.data.Workspace.ID, id, ws, id).Scan(&c.version, &c.updates, &c.disables)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func seedWebhookHealthForBounds(t *testing.T, f scaleFixture, ws string, hook domain.Webhook) {
	t.Helper()
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "health boundary fixture"), ws, "test.health", hook.ID, nil, func(b *domain.Bootstrap) error {
		b.Webhooks = []domain.Webhook{hook}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	scaleCompleteWorkspaceCatalog(t, f, ws)
}

func TestWebhookHealthReadableAfterSet(t *testing.T) {
	for _, path := range []string{"scoped", "dedicated"} {
		t.Run(path, func(t *testing.T) {
			f, _, ws := coldIncrementalFixture(t)
			ctx := t.Context()
			hook := domain.Webhook{ID: "webhook_health_boundary", Enabled: true, URL: "https://example.test/event", Name: "a", TeamRestriction: "all"}
			encode := func(h domain.Webhook) []byte {
				t.Helper()
				raw, err := marshalMetadataRecord(h)
				if err != nil {
					t.Fatal(err)
				}
				return raw
			}
			// Each plain ASCII character consumes eight more units without adding
			// tokens. Saturate the decoder's work allowance, not the byte ceiling.
			budget := newMetadataHydrationBudget()
			if err := budget.consume(encode(hook)); err != nil {
				t.Fatal(err)
			}
			hook.Name += strings.Repeat("x", budget.work/8)
			now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
			next := hook
			next.FailingSince = &now
			before, after := encode(hook), encode(next)
			budget = newMetadataHydrationBudget()
			if err := budget.consume(before); err != nil {
				t.Fatal(err)
			}
			budget = newMetadataHydrationBudget()
			if len(after) > MetadataRecordPageMaxBytes || !errors.Is(budget.consume(after), ErrMetadataPageBudget) {
				t.Fatal("fixture must cross only the delivery decoder work bound")
			}
			seedWebhookHealthForBounds(t, f, ws, hook)
			view := coldIncrementalReloadedView(t, f, ws)
			if got, err := view.WebhookForDelivery(ctx, ws, hook.ID); err != nil || !resourceWireEqual(got, hook) {
				t.Fatalf("preimage was not deliverable: %v", err)
			}
			initial := webhookHealthCounts(t, f, ws, hook.ID)
			handled, err := writeWebhookHealthForBounds(ctx, view, ws, hook.ID, &now, path == "scoped")
			final := webhookHealthCounts(t, f, ws, hook.ID)
			got, readErr := view.WebhookForDelivery(ctx, ws, hook.ID)
			t.Logf("bytes=%d->%d handled=%v write=%v version=%d->%d events=%d->%d read=%v", len(before), len(after), handled, err, initial.version, final.version, initial.updates, final.updates, readErr)
			if readErr != nil {
				t.Fatalf("a previously deliverable row became unreadable: %v", readErr)
			}
			if !handled || err != nil {
				if err != nil && !errors.Is(err, ErrMetadataPageBudget) && !errors.Is(err, ErrMetadataWorkBudget) {
					t.Fatal(err)
				}
				if initial != final || !resourceWireEqual(got, hook) {
					t.Fatal("declined write changed the row, version or events")
				}
				return
			}
			if !resourceWireEqual(got, next) || final.version <= initial.version || final.updates != initial.updates+1 || final.disables != initial.disables {
				t.Fatal("successful write must publish exactly one readable health change")
			}
		})
	}
}
