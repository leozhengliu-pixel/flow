package store

import (
	"context"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

func replaceCacheWorkspace(t *testing.T, f scaleFixture) domain.Bootstrap {
	t.Helper()
	ctx := t.Context()
	key := f.data.Workspace.URLKey
	if err := f.DeleteWorkspace(ctx, key); err != nil {
		t.Fatal(err)
	}
	data, err := f.CreateWorkspace(ContextWithActor(ctx, f.data.Viewer), "Replacement", key, "us")
	if err != nil {
		t.Fatal(err)
	}
	if data.Workspace.ID == f.data.Workspace.ID {
		t.Fatal("expected a new workspace identity")
	}
	return data
}

func TestChatSnapshotFlagPublication(t *testing.T) {
	f := journalScaleDatabase(t)
	key := f.data.Workspace.URLKey
	record := chatIntegrationFixtureRecord()
	record.WorkspaceKey, record.ConnectionID, record.AppID = key, idgen.New("chat-"), idgen.New("app-")
	f.forgetChatSnapshotFlag(key)
	// Run the write after the query has closed its rows and before the cache fill.
	ctx := context.WithValue(t.Context(), cachePublishHookKey{}, func() {
		if err := f.PutChatIntegration(t.Context(), record); err != nil {
			t.Fatal(err)
		}
	})
	if f.chatSnapshotFlag(ctx, key) || !f.chatSnapshotFlag(t.Context(), key) {
		t.Fatal("expected the next read to see the connected application")
	}
	f.forgetChatSnapshotFlag(key)
	ctx = context.WithValue(t.Context(), cachePublishHookKey{}, func() {
		replaceCacheWorkspace(t, f)
	})
	if !f.chatSnapshotFlag(ctx, key) || f.chatSnapshotFlag(t.Context(), key) {
		t.Fatal("expected the replacement workspace to have no connected application")
	}
}
