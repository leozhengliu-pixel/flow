package store

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// Deferred audits describe an already committed operation. Legacy callers
// retain the original actor even if membership changes before the audit runs.
func TestScaleDeferredAuditSharedPrerequisite(t *testing.T) {
	f := journalScaleDatabase(t)
	workspace := f.data.Workspace.URLKey
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		for _, table := range []string{"audit_events", "audit_chain_heads"} {
			if _, err := f.db.ExecContext(ctx, `DELETE FROM `+table+` WHERE workspace_id=?`, f.data.Workspace.ID); err != nil {
				t.Errorf("clean up owned audit fixture: %v", err)
			}
		}
	})
	probe, err := f.BoundedMetadataViewForTesting(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(t.Context(), `UPDATE workspace_memberships SET status='suspended' WHERE workspace_id=? AND user_id=?`, f.data.Workspace.ID, f.data.Viewer.ID); err != nil {
		t.Fatal(err)
	}
	ctx := WithMetadataFields(ContextWithActor(t.Context(), f.data.Viewer), "auditLog")
	called := false
	entryID := "m1-deferred-old-" + f.data.Workspace.ID
	appendEntry := func(data *domain.Bootstrap) error {
		called = true
		data.AuditLog = append(data.AuditLog, domain.AuditLogEntry{ID: entryID, Actor: data.Viewer, Action: "m1.deferred", ResourceType: "account", ResourceID: f.data.Viewer.ID})
		return nil
	}
	if err := f.MutateWorkspaceScoped(ctx, workspace, "audit.workspace_member", f.data.Viewer.ID, nil, MetadataRecordScope{}, appendEntry); err != nil || !called {
		t.Fatalf("legacy deferred audit: called=%v err=%v", called, err)
	}
	called = false
	entryID = "m1-deferred-bounded-" + f.data.Workspace.ID
	if err := probe.MutateWorkspaceScoped(ctx, workspace, "audit.workspace_member", f.data.Viewer.ID, nil, MetadataRecordScope{}, appendEntry); err != nil || !called {
		t.Fatalf("bounded deferred audit: called=%v err=%v", called, err)
	}
}

func TestScaleActorDirectorySharedPrerequisite(t *testing.T) {
	f := journalScaleDatabase(t)
	workspace := f.data.Workspace.URLKey
	scope := MetadataRecordScope{Write: []RecordKey{{Kind: "settings", ID: "m1-target"}}}
	for i, name := range []string{"Current account name", "Updated account name after reload"} {
		if i > 0 {
			if err := f.ReloadWorkspace(t.Context(), workspace); err != nil {
				t.Fatal(err)
			}
		}
		actor := f.data.Viewer
		actor.DisplayName = name
		ctx := ContextWithActor(t.Context(), actor)
		if err := f.MutateWorkspaceScoped(ctx, workspace, "application_policy.updated", "m1-target", nil, scope, func(data *domain.Bootstrap) error {
			data.Settings["m1-target"] = name
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		var raw []byte
		if err := f.db.QueryRowContext(ctx, `SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='users' AND record_key=?`, workspace, actor.ID).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var got domain.User
		if err := json.Unmarshal(raw, &got); err != nil || got.ID != actor.ID || got.DisplayName != name {
			t.Fatalf("actor refresh lost the committed account name: %#v err=%v", got, err)
		}
		if err := f.db.QueryRowContext(ctx, `SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='settings' AND record_key='m1-target'`, workspace).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var setting string
		if err := json.Unmarshal(raw, &setting); err != nil || setting != name {
			t.Fatalf("actor refresh lost the setting write: %q err=%v", setting, err)
		}
	}
}
