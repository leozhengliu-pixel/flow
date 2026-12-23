package store

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestWebhookDeliveryLeaseTakeover(t *testing.T) {
	for name, repo := range textLimitStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			now := time.Now().UTC()
			id := fmt.Sprintf("hook_%d", now.UnixNano())
			d := domain.WebhookDelivery{ID: id, WorkspaceKey: "test-workspace", WebhookID: id, Kind: "event", Payload: []byte("{}"), NextAttemptAt: &now}
			if ok, err := repo.EnqueueWebhookDelivery(ctx, d); err != nil || !ok {
				t.Fatal(ok, err)
			}
			claim := func(at time.Time) domain.WebhookDelivery {
				t.Helper()
				item, ok, err := repo.ClaimWebhookDelivery(ctx, id, at, time.Minute)
				if err != nil || !ok {
					t.Fatal(ok, err)
				}
				return item
			}
			first := claim(now)
			second := claim(now.Add(time.Minute))
			if _, err := repo.CompleteWebhookDeliveryAttempt(ctx, first, WebhookDeliveryOutcome{Canceled: true, At: now}); !errors.Is(err, ErrIssueVersion) {
				t.Errorf("superseded completion = %v", err)
			}
			if _, err := repo.CompleteWebhookDeliveryAttempt(ctx, second, WebhookDeliveryOutcome{Succeeded: true, At: now.Add(time.Minute)}); err != nil {
				t.Fatal("current completion", err)
			}
		})
	}
}
