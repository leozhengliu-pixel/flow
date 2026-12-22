package store

import (
	"encoding/json"
	"testing"
	"time"

	"flow/api/internal/domain"
)

const restorePeerDocumentID = "document_standalone_restore"
const restorePeerEntryID = "trash_standalone_restore"

func pointRestoreFixture(t *testing.T) (scaleFixture, *SQLiteStore, string) {
	t.Helper()
	return pointRestoreFixtureWithKey(t, true)
}

func pointRestoreFixtureWithKey(t *testing.T, persistScope bool) (scaleFixture, *SQLiteStore, string) {
	t.Helper()
	peer, _, workspace := coldIncrementalFixture(t)
	var keyID string
	if err := peer.MutateWorkspace(WithColdWork(t.Context(), "trash fixture"), workspace, "document.deleted", restorePeerDocumentID, nil, func(data *domain.Bootstrap) error {
		if persistScope {
			// A load normalizes an omitted scope to "all" in memory. Change the
			// name too so this seed writes the normalized field to the physical row.
			keyID = data.APIKeys[0].ID
			data.APIKeys[0].Name = "initialized"
			data.APIKeys[0].TeamRestriction = "all"
		}
		now := time.Now().UTC()
		doc := domain.Document{ID: restorePeerDocumentID, SlugID: restorePeerDocumentID, Version: 2, Creator: data.Viewer, Title: "Restore me", CreatedAt: now, UpdatedAt: now}
		raw, err := json.Marshal(doc)
		if err != nil {
			return err
		}
		data.Trash = append([]domain.TrashEntry{{ID: restorePeerEntryID, ResourceType: "document", ResourceID: doc.ID, Title: doc.Title, DeletedBy: data.Viewer, DeletedAt: now, ExpiresAt: now.Add(24 * time.Hour), Payload: raw}}, data.Trash...)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if persistScope {
		var scope string
		if err := peer.db.QueryRowContext(t.Context(), "SELECT COALESCE("+peer.jsonText("data", "teamRestriction")+",'') FROM workspace_metadata_records WHERE workspace_key=? AND field='apiKeys' AND record_key=?", workspace, keyID).Scan(&scope); err != nil || scope != "all" {
			t.Fatalf("fixture did not persist unrestricted scope: %v", err)
		}
	}
	return peer, coldIncrementalReloadedView(t, peer, workspace), workspace
}

func TestPointDocumentRestoreAfterUnrelatedPeerCommit(t *testing.T) {
	peer, view, workspace := pointRestoreFixture(t)
	epoch, err := peer.AuthzEpoch(t.Context(), peer.data.Workspace.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := peer.MutateWorkspace(WithColdWork(t.Context(), "unrelated credential"), workspace, "api_key.updated", "", nil, func(data *domain.Bootstrap) error {
		data.APIKeys[0].Name = "unrelated peer change"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if current, err := peer.AuthzEpoch(t.Context(), peer.data.Workspace.ID); err != nil || current != epoch {
		t.Fatalf("unrelated write changed authorization: %v", err)
	}
	stamp, err := readMetadataStamp(t.Context(), peer.db, workspace)
	if err != nil || view.residentPeerSourceCurrent(workspace, stamp) {
		t.Fatalf("expected stale replica: %v", err)
	}
	var callbacks, events int
	view.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) {
		if e.Type == "trash.restored" && e.AggregateID == restorePeerEntryID {
			events++
		}
	})
	var trace WorkspaceReloadTrace
	delta, full := residentReloadIncrementals.Load(), residentReloadFulls.Load()
	ctx := WithWorkspaceReloadTrace(ContextWithActor(scaleResourceOutputContext(t), peer.data.Viewer), &trace)
	err = view.RestorePortfolioDocument(ctx, workspace, restorePeerEntryID, func(data *domain.Bootstrap, doc *domain.Document) error {
		callbacks++
		if len(data.Trash) != 1 || doc == nil || doc.ID != restorePeerDocumentID || doc.ID != data.Trash[0].ResourceID || doc.Version != 2 {
			t.Fatal("wrong restore source")
		}
		doc.Version++
		data.Documents = []domain.Document{*doc}
		data.Trash = nil
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if callbacks != 1 || events != 1 || trace.DeltaAttempts != 0 || trace.FullAttempts != 0 || residentReloadIncrementals.Load() != delta || residentReloadFulls.Load() != full {
		t.Fatalf("callbacks=%d events=%d delta=%d full=%d", callbacks, events, residentReloadIncrementals.Load()-delta, residentReloadFulls.Load()-full)
	}
	final, err := readMetadataStamp(t.Context(), peer.db, workspace)
	if err != nil || final.revision <= stamp.revision || view.residentPeerSourceCurrent(workspace, final) {
		t.Fatalf("uncertified partial source: %v", err)
	}
	for key, want := range map[RecordKey]bool{{"documents", restorePeerDocumentID}: false, {"trash", restorePeerEntryID}: true} {
		if _, deleted, err := view.RecordVersion(t.Context(), workspace, key); err != nil || deleted != want {
			t.Fatalf("%v deleted=%v want=%v err=%v", key, deleted, want, err)
		}
	}
}
