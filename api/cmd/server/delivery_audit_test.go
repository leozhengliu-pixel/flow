package main

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func TestDeliveryAuditOutcomes(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		f := setupPolicyDifferential(t, repo)
		workspace := f.data.Workspace.URLKey
		target := idgen.New("sw45-hook-")
		fixed := time.Unix(1700000000, 0).UTC()
		f.matrix(t, func(t *testing.T, user domain.User, key *domain.APIKey) {
			for _, operation := range []string{"cursor", "audit"} {
				t.Run(operation, func(t *testing.T) {
					var outcomes []any
					for _, reload := range []bool{false, true} {
						repo.SetWebhookSink(nil)
						repo.SetRealtimeSink(nil)
						hook := domain.Webhook{ID: target, AuditLog: true, Enabled: true, CreatedAt: fixed, UpdatedAt: fixed}
						if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "scale_p21_sw45.reset", "", nil, func(data *domain.Bootstrap) error {
							data.Webhooks = []domain.Webhook{hook}
							data.Drafts = []domain.Draft{{ID: target + "-draft", ContentData: map[string]any{
								"id": target, "marker": "earlier nested aggregate", "hiddenCount": 37,
							}}}
							return nil
						}); err != nil {
							t.Fatal(err)
						}
						if reload {
							if err := repo.ReloadWorkspace(t.Context(), workspace); err != nil {
								t.Fatal(err)
							}
						}
						var webhook domain.DomainEvent
						var realtime domain.RealtimeEvent
						webhookCount, realtimeCount := 0, 0
						repo.SetWebhookSink(func(_ string, event domain.DomainEvent) {
							webhook, webhookCount = event, webhookCount+1
						})
						repo.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) {
							realtime, realtimeCount = event, realtimeCount+1
						})
						service := &server{store: repo}
						started := time.Now().UTC()
						wantEvent := "webhook.audit_stream_progress"
						wantCursor, wantSeq := "", int64(0)
						switch operation {
						case "cursor":
							wantCursor, wantSeq = "exact-cursor", 7
							service.mutateAuditStream(service.store.MustWorkspaceID(workspace), workspace, hook, true, func(item *domain.Webhook) {
								item.AuditCursorID, item.AuditCursorSeq = "exact-cursor", 7
								item.NextAttemptAt = &fixed
							})
						case "audit":
							wantEvent = "audit.chat_integration"
							ctx := f.literalRequest(user, key, nil).Context()
							ctx, cancel := context.WithCancel(ctx)
							cancel()
							service.auditChatIntegrationContext(ctx, workspace, "sw45", "chat_binding", target, map[string]any{"team": f.public})
						}
						repo.SetWebhookSink(nil)
						repo.SetRealtimeSink(nil)
						if webhookCount != 1 || realtimeCount != 1 || webhook.Type != wantEvent || realtime.Type != wantEvent || webhook.AggregateID != target || realtime.AggregateID != target {
							t.Fatal("delivery helper did not publish its original effects", webhookCount, realtimeCount)
						}
						key := store.RecordKey{Kind: "webhooks", ID: target}
						batch, err := repo.ReadCanonicalRecords(t.Context(), workspace, []store.RecordKey{key}, "detail")
						if err != nil || len(batch.Items) != 1 || batch.Items[0].Missing || batch.Items[0].Omitted {
							t.Fatal("missing canonical delivery webhook", err)
						}
						var row domain.Webhook
						if err := json.Unmarshal(batch.Items[0].Data, &row); err != nil || row.AuditCursorID != wantCursor || row.AuditCursorSeq != wantSeq || !row.Enabled || !row.AuditLog {
							t.Fatal("persisted webhook cursor changed", row.AuditCursorID, row.AuditCursorSeq, err)
						}
						if operation == "cursor" && (row.NextAttemptAt == nil || !row.NextAttemptAt.Equal(fixed)) || operation == "audit" && row.NextAttemptAt != nil {
							t.Fatal("persisted webhook retry deadline changed", row.NextAttemptAt)
						}
						var payload struct {
							Entity struct {
								Marker      string `json:"marker"`
								HiddenCount int    `json:"hiddenCount"`
							} `json:"entity"`
						}
						if err := json.Unmarshal(realtime.Payload, &payload); err != nil || payload.Entity.Marker != "earlier nested aggregate" || payload.Entity.HiddenCount != 37 {
							t.Fatalf("nested aggregate precedence changed: %s (%v)", realtime.Payload, err)
						}
						audits, err := repo.ListAuditEntries(t.Context(), f.data.Workspace.ID, store.AuditQuery{Since: started, ResourceID: target})
						if err != nil {
							t.Fatal(err)
						}
						expectedAudits := 0
						if operation == "audit" {
							expectedAudits = 1
						}
						if len(audits) != expectedAudits {
							t.Fatalf("audits=%d want=%d", len(audits), expectedAudits)
						}
						for i := range audits {
							if audits[i].Action != "sw45" || audits[i].ResourceID != target || audits[i].Metadata["team"] != f.public || audits[i].Actor.ID != user.ID || audits[i].Seq <= 0 {
								t.Fatal("detached audit attribution or sequence changed", audits[i].Action, audits[i].Actor.ID, audits[i].Seq)
							}
							audits[i].ID, audits[i].Hash, audits[i].Seq, audits[i].CreatedAt = "", "", 0, time.Time{}
						}
						webhook.ID, webhook.CreatedAt = "", time.Time{}
						realtime.ID, realtime.Seq, realtime.CreatedAt = "", 0, time.Time{}
						outcomes = append(outcomes, []any{
							normalizePolicyJSON(t, row, false),
							webhook, realtime, audits,
						})
						if repo.MetadataWorkUsedForTesting() != 0 {
							t.Fatal("delivery helper retained work after publication")
						}
					}
					if !reflect.DeepEqual(outcomes[0], outcomes[1]) {
						t.Fatalf("warm/reloaded delivery effects differ: %s", policyFirstDifference(outcomes[0], outcomes[1]))
					}
				})
			}
		})
		if repo.WorkspaceMetadataDecodes() != 0 {
			t.Fatal("delivery helper decoded full metadata")
		}
	}
}
