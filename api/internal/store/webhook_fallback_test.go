package store

import (
	"errors"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestWebhookFallbackAfterRollback(t *testing.T) {
	for _, writer := range []string{"health", "failure"} {
		t.Run(writer, func(t *testing.T) {
			f, _, ws := coldIncrementalFixture(t)
			hook := domain.Webhook{ID: "webhook_fallback", Enabled: true, URL: "https://example.test/event", TeamRestriction: "all"}
			seedWebhookHealthForBounds(t, f, ws, hook)
			view := coldIncrementalReloadedView(t, f, ws)
			now := time.Now().UTC()
			write := func() (bool, error) {
				if writer == "health" {
					return view.TryWebhookHealth(t.Context(), ws, hook.ID, &now)
				}
				return view.tryWebhookFailure(t.Context(), ws, domain.WebhookFailureEvent{ID: "failure", WebhookID: hook.ID, CreatedAt: now}, 503)
			}
			attempts := 0
			view.SetWriteCommitForTesting(t, true, func() error {
				attempts++
				if attempts == 1 {
					return ErrConcurrentWrite
				}
				return ErrRecordJournalCoverage
			}, nil, false)
			if handled, err := write(); handled || err != nil || attempts != 2 {
				t.Fatalf("rollback: attempts=%d handled=%v err=%v", attempts, handled, err)
			}
			view.SetWriteCommitForTesting(t, true, func() error {
				return errors.Join(ErrCommitOutcomeUnknown, errWebhookHealthLayout)
			}, nil, false)
			if handled, err := write(); !handled || !MayHaveCommitted(err) {
				t.Fatalf("uncertain result: handled=%v err=%v", handled, err)
			}
		})
	}
}
