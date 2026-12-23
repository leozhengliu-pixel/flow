package store

import (
	"context"
	"testing"

	"flow/api/internal/idgen"
)

type pausedRenameObjects struct {
	recordingKeyObjects
	beforeCleanup func()
}

func (o *pausedRenameObjects) DeleteWorkspaceKeyObjects(context.Context, string, []string) error {
	o.beforeCleanup()
	return nil
}

// Object deletion runs after commit. Let a second store finish maintenance
// and return the same workspace to its original key during that pause.
func TestWorkspaceRenameCleanupKeepsCurrentRevisions(t *testing.T) {
	config := journalScaleDatabaseConfig(t)
	first := openJournalScaleDatabase(t, config)
	ctx := WithColdWork(t.Context(), "workspace fixture")
	second, err := OpenDatabaseContext(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	original := first.data.Workspace
	a, b := original.URLKey, idgen.New("rename-")
	insertTestSession(t, first.SQLiteStore, idgen.New("session-"), a, first.data.Viewer.ID, "issue", "issue")
	var returned int64
	first.SetWorkspaceKeyObjects(&pausedRenameObjects{beforeCleanup: func() {
		rev, err := second.cacheRevision(ctx, second.db, a, cacheKindMetadata)
		if err != nil {
			t.Fatalf("previous key revision after commit = %d, err=%v", rev, err)
		}
		if rev != 0 {
			t.Errorf("previous key revision after commit = %d, want 0", rev)
		}
		// Run maintenance before the return, including any remaining rows.
		if _, err := second.adoptWorkspaceKey(ctx, original.ID, a, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := second.UpdateWorkspace(ctx, b, original); err != nil {
			t.Fatal(err)
		}
		current, err := second.WorkspacePeerState(ctx, a)
		if err != nil || current.WorkspaceID != original.ID || current.MetadataRevision <= rev {
			t.Fatalf("returned workspace: %+v, err=%v", current, err)
		}
		returned = current.MetadataRevision
		t.Logf("previous key after commit=%d, after return=%d", rev, returned)
	}})
	moved := original
	moved.URLKey = b
	if _, err := first.UpdateWorkspace(ctx, a, moved); err != nil {
		t.Fatal(err)
	}
	got, err := second.WorkspacePeerState(ctx, a)
	if err != nil || returned == 0 || got.MetadataRevision != returned {
		t.Errorf("after cleanup: revision=%d, want %d, err=%v", got.MetadataRevision, returned, err)
	}
	if err := first.ReloadAllWorkspaces(ctx); err != nil {
		t.Fatal(err)
	}
}
