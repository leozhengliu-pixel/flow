package store

import (
	"reflect"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

func TestScaleInlinePostimageUnicodeBytes(t *testing.T) {
	target, duplicate := idgen.New("unicode-hook-"), idgen.New("unicode-duplicate-")
	at := time.Date(2026, 11, 14, 12, 0, 0, 0, time.UTC)
	failure := domain.WebhookFailureEvent{
		ID: idgen.New("unicode-new-"), WebhookID: target, ExecutionID: "execution",
		ResponseOrError: "\u4e2d\u6587 \u00e9", CreatedAt: at,
	}
	for _, reload := range []bool{false, true} {
		f := journalScaleDatabase(t)
		workspace := f.data.Workspace.URLKey
		item := domain.WebhookFailureEvent{ID: duplicate, WebhookID: target, ResponseOrError: "\u4e2d\u6587", CreatedAt: at}
		if err := f.MutateWorkspace(WithMetadataFields(WithColdWork(t.Context(), "workspace fixture"), "webhooks", "webhookFailureEvents"), workspace, "application_policy.updated", "", nil, func(data *domain.Bootstrap) error {
			data.Webhooks = []domain.Webhook{{ID: target, URL: "https://example.test/hook", Enabled: true}}
			data.WebhookFailureEvents = []domain.WebhookFailureEvent{item, item}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if f.dialect == "sqlite" {
			if _, err := f.db.ExecContext(t.Context(), `UPDATE workspace_states SET data=CAST(data AS TEXT) WHERE workspace_key=?`, workspace); err != nil {
				t.Fatal(err)
			}
			var characters, octets int
			if err := f.db.QueryRowContext(t.Context(), `SELECT LENGTH(data),LENGTH(CAST(data AS BLOB)) FROM workspace_states WHERE workspace_key=?`, workspace).Scan(&characters, &octets); err != nil || characters >= octets {
				t.Fatal("Unicode TEXT fixture did not distinguish bytes from characters", characters, octets, err)
			}
		}
		view := scaleIssuePersistenceView(t, f, true, reload)
		if err := view.RecordWebhookDeliveryFailure(t.Context(), workspace, failure, 502); err != nil {
			t.Fatal("Unicode root byte preflight rejected the write", err)
		}
		want := []domain.WebhookFailureEvent{item, item, failure}
		if got := scaleWebhookFailureSource(t, view, workspace); !reflect.DeepEqual(got, want) {
			t.Fatalf("Unicode inline postimage changed on reload=%v: %+v", reload, got)
		}
		if got := storedState(t, f.SQLiteStore, workspace).WebhookFailureEvents; !reflect.DeepEqual(got, want) {
			t.Fatalf("Unicode inline write changed persisted rows on reload=%v: %+v", reload, got)
		}
		if view.metadataResidency.work.used != 0 {
			t.Fatal("Unicode inline write leaked work admission")
		}
	}
}
