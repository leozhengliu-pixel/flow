package store

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

func TestLogicalWebhookPredicates(t *testing.T) {
	f := journalScaleDatabase(t)
	workspace := f.data.Workspace.URLKey
	for _, item := range []struct {
		name string
		data domain.Bootstrap
	}{
		{"empty", domain.Bootstrap{}},
		{"unicode-space", domain.Bootstrap{Webhooks: []domain.Webhook{{Enabled: true, URL: "\u2000\u00a0\u0085"}}}},
		{"invalid-byte-url", domain.Bootstrap{Webhooks: []domain.Webhook{{Enabled: true, URL: "\xff"}}}},
		{"large-url", domain.Bootstrap{Webhooks: []domain.Webhook{{Enabled: true, URL: strings.Repeat(" ", 2<<20) + "https://example.test"}}}},
		{"disabled-webhook", domain.Bootstrap{Webhooks: []domain.Webhook{{URL: "https://example.test"}}}},
		{"draft-loop", domain.Bootstrap{Loops: []domain.Loop{{Enabled: true, Status: "draft", TriggerType: "event"}}}},
		{"warm-nul-loop", domain.Bootstrap{Loops: []domain.Loop{{Enabled: true, Status: "dra\x00ft", TriggerType: "event"}}}},
		{"schedule-loop", domain.Bootstrap{Loops: []domain.Loop{{Enabled: true, Status: "published", TriggerType: "schedule"}}}},
		{"warm-trigger", domain.Bootstrap{Loops: []domain.Loop{{Enabled: true, Status: "published", TriggerType: "sche\x00dule"}}}},
		{"connected", domain.Bootstrap{IntegrationConnections: []domain.IntegrationConnection{{Provider: "feishu", Status: "connected"}}}},
		{"warm-provider", domain.Bootstrap{IntegrationConnections: []domain.IntegrationConnection{{Provider: "fei\x00shu", Status: "connected"}}}},
		{"warm-status", domain.Bootstrap{IntegrationConnections: []domain.IntegrationConnection{{Provider: "lark", Status: "con\x00nected"}}}},
	} {
		t.Run(item.name, func(t *testing.T) {
			repo := &SQLiteStore{db: f.db, dialect: f.dialect, workspaces: map[string]domain.Bootstrap{workspace: item.data}}
			repo.chatSnapshotFlags.Store(workspace, false)
			source, err := captureMetadataLogicalSource(t.Context(), item.data, copyStamp{})
			if err != nil {
				t.Fatal(err)
			}
			defer source.Release()
			want := repo.webhookNeeded(t.Context(), workspace)
			got, err := repo.logicalWebhookNeeded(t.Context(), source, workspace)
			if err != nil || got != want {
				t.Fatalf("logical webhook needed=%v want=%v err=%v", got, want, err)
			}
			repo.chatSnapshotFlags.Store(workspace, true)
			got, err = repo.logicalWebhookNeeded(t.Context(), source, workspace)
			if err != nil || !got {
				t.Fatalf("authoritative chat flag lost: %v %v", got, err)
			}
		})
	}
}

func TestLogicalWebhookWarmLoopProducer(t *testing.T) {
	f := journalScaleDatabase(t)
	workspace, target, loopID := f.data.Workspace.URLKey, idgen.New("sw29-target_"), idgen.New("loop_")
	loop := domain.Loop{ID: loopID, Enabled: true, Status: "dra\x00ft", TriggerType: "event"}
	seedCtx := WithMetadataFields(WithColdWork(t.Context(), "workspace fixture"), "settings", "loops", "webhooks", "integrationConnections")
	if err := f.MutateWorkspace(seedCtx, workspace, "application_policy.updated", "", nil, func(data *domain.Bootstrap) error {
		data.Settings[target] = map[string]any{"id": target, "name": "before"}
		data.Loops = []domain.Loop{loop}
		data.Webhooks = nil
		data.IntegrationConnections = nil
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	f.chatSnapshotFlags.Store(workspace, false)
	var loopRow []byte
	if err := f.db.QueryRowContext(t.Context(), `SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='loops' AND record_key=?`, workspace, loopID).Scan(&loopRow); err != nil {
		t.Fatal(err)
	}
	if canonical, err := f.residentWebhookNeeded(t.Context(), workspace); err != nil || canonical {
		t.Fatalf("fixture failed to distinguish canonical draft loop: %v %v", canonical, err)
	}
	native, found := f.WorkspaceMetadata(workspace)
	if !found || len(native.Loops) != 1 || native.Loops[0].ID != loopID {
		t.Fatal("fixture did not install its loop")
	}
	native.Loops[0] = loop
	scaleInstallNativeSource(t, f.SQLiteStore, workspace, native)
	if needed, err := f.residentWebhookNeeded(t.Context(), workspace); err != nil || !needed {
		t.Fatalf("native loop did not request previous values: %v %v", needed, err)
	}
	var sent []domain.DomainEvent
	f.SetWebhookSink(func(_ string, event domain.DomainEvent) { sent = append(sent, event) })
	scope := MetadataRecordScope{Write: []RecordKey{{Kind: "settings", ID: target}}}
	callback := func(data *domain.Bootstrap) error {
		data.Settings[target].(map[string]any)["name"] = "after"
		return nil
	}
	ctx := WithMetadataFields(t.Context(), "settings")
	if err := f.MutateWorkspaceScoped(ctx, workspace, "application_policy.updated", target, nil, scope, callback); err != nil {
		t.Fatal(err)
	}
	if len(sent) != 1 || sent[0].Type != "application_policy.updated" || sent[0].AggregateID != target ||
		!bytes.Equal(sent[0].PreviousValues, []byte(`{"name":"before"}`)) {
		t.Fatalf("scoped writer lost previous values for %q: %+v", target, sent)
	}
	var raw []byte
	if err := f.db.QueryRowContext(t.Context(), `SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='settings' AND record_key=?`, workspace, target).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var persisted map[string]string
	if err := json.Unmarshal(raw, &persisted); err != nil || len(persisted) != 2 || persisted["id"] != target || persisted["name"] != "after" {
		t.Fatalf("scoped writer changed the wrong settings row: %s, %v", raw, err)
	}
	var afterLoop []byte
	if err := f.db.QueryRowContext(t.Context(), `SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='loops' AND record_key=?`, workspace, loopID).Scan(&afterLoop); err != nil || !bytes.Equal(afterLoop, loopRow) {
		t.Fatalf("unselected warm loop canonical row changed: %v", err)
	}
}
