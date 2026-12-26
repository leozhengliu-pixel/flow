package store

import (
	"context"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

// Without a webhook, loop or connection that wants previous values, a failure
// write asks whether chat does. That question uses the pool the write uses.
func TestWebhookFailureChatLookupSingleConnection(t *testing.T) {
	f := journalScaleDatabase(t)
	workspace := f.data.Workspace.URLKey
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), workspace, "application_policy.updated", "", nil, func(data *domain.Bootstrap) error {
		data.Webhooks, data.Loops, data.IntegrationConnections = nil, nil, nil
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	scaleCompleteWorkspaceCatalog(t, f, workspace)
	view := coldIncrementalReloadedView(t, f, workspace)
	view.forgetChatSnapshotFlag(workspace)
	// The webhook was deleted while its delivery was still being sent.
	failure := domain.WebhookFailureEvent{ID: idgen.New("webhook_failure_"), WebhookID: idgen.New("webhook_"), ExecutionID: "execution", URL: "https://example.test/hook", ResponseOrError: "failed", CreatedAt: time.Now().UTC()}
	var events []domain.DomainEvent
	view.SetWebhookSink(func(_ string, event domain.DomainEvent) { events = append(events, event) })
	defer view.SetWebhookSink(nil)

	limit := view.db.Stats().MaxOpenConnections
	defer view.db.SetMaxOpenConns(limit)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	lookups, held := 0, 0
	observed := WithSQLStatementObserver(ctx, func(query string) {
		if strings.Contains(query, "FROM chat_integrations") {
			// Leave the lookup only the connection the write may already hold.
			lookups, held = lookups+1, view.db.Stats().InUse
			view.db.SetMaxOpenConns(1)
			return
		}
		view.db.SetMaxOpenConns(limit)
	})
	err := view.RecordWebhookDeliveryFailure(observed, workspace, failure, 503)
	if lookups != 1 {
		t.Fatalf("chat lookups=%d err=%v", lookups, err)
	}
	if err != nil {
		t.Fatalf("chat lookup waited with %d connections of its own write in use: %v", held, err)
	}
	if len(events) != 1 || events[0].Type != "webhook.delivery_failed" || events[0].AggregateID != failure.WebhookID {
		t.Fatalf("events=%+v", events)
	}
	var stored int
	if err := view.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND id=?", f.data.Workspace.ID, events[0].ID).Scan(&stored); err != nil || stored != 1 {
		t.Fatalf("stored events=%d err=%v", stored, err)
	}
}
