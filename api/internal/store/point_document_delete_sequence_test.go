package store

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// A partly installed first deletion must not force the second writer to
// refresh the whole workspace. Both targets predate the unrelated rename.
// Keep one view and do no intervening application reads or explicit reloads.
func TestPointDocumentDeleteConsecutive(t *testing.T) {
	for _, mode := range []string{"current", "unrelated-peer"} {
		t.Run(mode, func(t *testing.T) {
			peer, _, workspace := coldIncrementalFixture(t)
			actor := peer.data.Viewer
			ids := []string{"document_delete_first", "document_delete_second"}
			at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
			err := peer.MutateWorkspace(WithColdWork(t.Context(), "consecutive deletion fixture"), workspace, "test.delete_seed", "", nil, func(data *domain.Bootstrap) error {
				// Normalize the default scope before the rename so that it
				// cannot cause a policy change on the other replica.
				data.APIKeys[0].TeamRestriction = "all"
				data.APIKeys[0].Name = "initial name"
				for _, id := range ids {
					data.Documents = append(data.Documents, domain.Document{ID: id, SlugID: id, Title: id, Creator: actor, CreatedAt: at, UpdatedAt: at, Version: 1})
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			view := coldIncrementalReloadedView(t, peer, workspace)
			if mode == "unrelated-peer" {
				renameDeletePeerKey(t, peer, workspace, "unrelated rename")
			}
			stamp, err := readMetadataStamp(t.Context(), peer.db, workspace)
			if err != nil || view.residentPeerSourceCurrent(workspace, stamp) != (mode == "current") {
				t.Fatalf("unexpected initial freshness in %s: %v", mode, err)
			}

			var locks int
			view.SetWorkspaceCoordinator(scaleColdWriteCoordinator(func(_ context.Context, _ string, apply func() error) error {
				locks++
				return apply()
			}))
			var published []string
			view.SetRealtimeSink(func(key string, event domain.RealtimeEvent) {
				if key != workspace || event.Type != "document.deleted" {
					t.Errorf("unexpected publication workspace=%q type=%q", key, event.Type)
				}
				published = append(published, event.AggregateID)
			})
			for i, id := range ids {
				var trace WorkspaceReloadTrace
				var callbacks, manifests int
				ctx := WithWorkspaceReloadTrace(ContextWithActor(scaleResourceOutputContext(t), actor), &trace)
				ctx = WithSQLStatementObserver(ctx, func(query string) {
					if strings.Contains(query, "r.field,r.record_key,r.collection_order,COALESCE(v.version,-1)") {
						manifests++
					}
				})
				delta, full, priorLocks := residentReloadIncrementals.Load(), residentReloadFulls.Load(), locks
				err := view.DeletePortfolioDocument(ctx, workspace, id, nil, func(data *domain.Bootstrap, resolved string) error {
					callbacks++
					if resolved != id || len(data.Documents) != 1 || data.Documents[0].ID != id {
						return fmt.Errorf("wrong input for deletion %d", i+1)
					}
					raw, err := json.Marshal(data.Documents[0])
					if err != nil {
						return err
					}
					deleted := at.Add(time.Duration(i+1) * time.Minute)
					data.Trash = []domain.TrashEntry{{ID: "trash-" + id, ResourceID: id, ResourceType: "document", Title: id,
						Payload: raw, DeletedBy: actor, DeletedAt: deleted, ExpiresAt: deleted.Add(30 * 24 * time.Hour)}}
					data.Documents = nil
					return nil
				})
				delta = residentReloadIncrementals.Load() - delta
				full = residentReloadFulls.Load() - full
				t.Logf("delete=%d callbacks=%d published=%v deltaAttempts=%d fullAttempts=%d incremental=%d full=%d lockedReload=%v coordinator=%d manifests=%d",
					i+1, callbacks, published, trace.DeltaAttempts, trace.FullAttempts, delta, full, trace.LockedReload, locks-priorLocks, manifests)
				if err != nil || callbacks != 1 || len(published) != i+1 || published[i] != id {
					t.Fatalf("delete=%d callbacks=%d published=%v err=%v", i+1, callbacks, published, err)
				}
				if trace.DeltaAttempts != 0 || trace.FullAttempts != 0 || delta != 0 || full != 0 || trace.LockedReload != 0 || locks != priorLocks {
					t.Errorf("delete=%d unexpected catch-up or coordinator lock: %+v incremental=%d full=%d locks=%d", i+1, trace, delta, full, locks-priorLocks)
				}
			}

			// Check both documents after the second commit to catch an
			// installation that reintroduces the first document.
			source, err := view.retainMetadataLogicalSource(t.Context(), workspace)
			if err != nil {
				t.Fatal(err)
			}
			defer source.Release()
			field, _, _ := metadataLogicalField("documents")
			index, err := buildDocumentPointIndex(t.Context(), source.fields[field], nil, nil)
			if err != nil || index == nil {
				t.Fatalf("installed document index unavailable: %v", err)
			}
			for _, id := range ids {
				if len(index.byID[id]) != 0 {
					t.Errorf("document=%s still present in installed view", id)
				}
				var count int
				if err := peer.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND aggregate_id=? AND event_type='document.deleted'", stamp.workspaceID, id).Scan(&count); err != nil || count != 1 {
					t.Errorf("document=%s persisted events=%d err=%v", id, count, err)
				}
				if _, deleted, err := view.RecordVersion(t.Context(), workspace, RecordKey{"documents", id}); err != nil || !deleted {
					t.Errorf("document=%s missing tombstone: %v", id, err)
				}
				if found, err := view.DocumentTrashRestoreCandidate(t.Context(), workspace, "trash-"+id); err != nil || !found {
					t.Errorf("document=%s missing trash entry: %v", id, err)
				}
			}
		})
	}
}
