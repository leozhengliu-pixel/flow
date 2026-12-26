package store

import (
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// Conflict refreshes patch selected rows onto the generation they started
// from. If a lock-free writer installs a newer generation while the refresh
// reads SQL, the refresh must not replace that newer generation or hide its
// committed change.
func TestConflictRefreshDoesNotReplaceNewerGeneration(t *testing.T) {
	for _, kind := range []struct {
		name  string
		field string
		id    string
	}{
		{name: "logical", field: "savedViews", id: "ci-view-0"},
		{name: "agent-session", field: "agentSessions", id: "cr-session-0"},
		{name: "integration-delivery", field: "integrationDeliveries", id: "cr-delivery-0"},
	} {
		t.Run(kind.name, func(t *testing.T) {
			f, _, workspace := coldIncrementalFixture(t)
			ctx := t.Context()
			now := time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC)
			if err := f.MutateWorkspace(WithColdWork(ctx, "workspace fixture"), workspace, "test.conflict_refresh_seed", "", nil, func(data *domain.Bootstrap) error {
				data.AgentSessions = append(data.AgentSessions, domain.AgentSession{
					ID: "cr-session-0", SlugID: "cr-sess-0", UserID: data.Viewer.ID, Title: "Before session",
					Location: "workspace", IssueIDs: []string{},
				})
				data.IntegrationDeliveries = append(data.IntegrationDeliveries, domain.IntegrationDelivery{
					ID: "cr-delivery-0", ConnectionID: "cr-conn-0", EventType: "issue.created",
					ResourceID: "res-0", Payload: json.RawMessage(`{"ok":true}`), Status: "pending", Attempts: 0,
				})
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			view := coldIncrementalReloadedView(t, f, workspace)

			base, err := view.retainMetadataLogicalSource(ctx, workspace)
			if err != nil {
				t.Fatal(err)
			}
			defer base.Release()
			baseStamp := base.Stamp()
			if baseStamp.revision < 0 {
				t.Fatalf("expected exact base stamp, got %+v", baseStamp)
			}

			// Commit a newer change to an unrelated project so SQL advances to base+1,
			// and prepare the exact lock-free candidate that installs it.
			const newerName = "Committed after conflict refresh started"
			if err := f.MutateWorkspace(WithColdWork(ctx, "workspace fixture"), workspace, "test.conflict_refresh_peer", "", nil, func(data *domain.Bootstrap) error {
				data.Projects[0].Name = newerName
				data.Projects[0].UpdatedAt = now
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			newerStamp, err := readMetadataStamp(ctx, f.db, workspace)
			if err != nil || newerStamp.revision <= baseStamp.revision {
				t.Fatalf("expected advanced stamp: base=%+v newer=%+v err=%v", baseStamp, newerStamp, err)
			}
			projectScope := MetadataRecordScope{Write: []RecordKey{{Kind: "projects", ID: "ci-project-00"}}}
			before, err := base.Select(ctx, projectScope, 2<<20)
			if err != nil {
				t.Fatal(err)
			}
			after := cloneBootstrap(before)
			after.Projects[0].Name = newerName
			after.Projects[0].UpdatedAt = now
			newer, err := base.Fork(ctx, before, after, projectScope, newerStamp, nil)
			if err != nil {
				t.Fatal(err)
			}
			if err := newer.setPublicationStamp(newerStamp, newerStamp, false, true); err != nil {
				newer.Release()
				t.Fatal(err)
			}

			// Install the lock-free candidate while the conflict refresh queries SQL
			// (after it retained base and before it installs its patched copy).
			var swapped atomic.Bool
			refreshCtx := WithSQLStatementObserver(ctx, func(query string) {
				if strings.Contains(query, "workspace_metadata_records") && swapped.CompareAndSwap(false, true) {
					view.installLogicalCandidate(workspace, newer, base, nil)
				}
			})
			var refresh func(error) error
			switch kind.name {
			case "logical":
				refresh = view.refreshConflictedLogicalMetadata(refreshCtx, workspace)
			case "agent-session":
				refresh = view.refreshAgentSessionLifecycleConflict(refreshCtx, workspace)
			case "integration-delivery":
				refresh = view.refreshIntegrationDeliveryConflict(refreshCtx, workspace)
			}
			if err := refresh(&metadataConflictError{keys: []metadataRecordKey{{field: kind.field, key: kind.id}}}); err != nil {
				t.Fatalf("conflict refresh returned error: %v", err)
			}
			if !swapped.Load() {
				newer.Release()
				t.Fatal("observer did not fire during conflict refresh")
			}

			installed, err := view.retainMetadataLogicalSource(ctx, workspace)
			if err != nil {
				t.Fatal(err)
			}
			defer installed.Release()
			if installed != newer || installed.Stamp() != newerStamp {
				t.Fatalf("conflict refresh replaced newer generation: same=%t stamp=%+v want=%+v unpublished=%t",
					installed == newer, installed.Stamp(), newerStamp, view.WorkspaceUnpublished(workspace))
			}
			selected, err := installed.Select(ctx, projectScope, 2<<20)
			if err != nil {
				t.Fatal(err)
			}
			if len(selected.Projects) != 1 || selected.Projects[0].Name != newerName {
				t.Fatalf("newer committed project hidden: got %+v, want %q", selected.Projects, newerName)
			}
		})
	}
}

func TestIntegrationDeliveryConflictRefreshMarksBehindOnPeerChange(t *testing.T) {
	f, _, workspace := coldIncrementalFixture(t)
	ctx := t.Context()
	if err := f.MutateWorkspace(WithColdWork(ctx, "workspace fixture"), workspace, "test.delivery_seed", "", nil, func(data *domain.Bootstrap) error {
		data.IntegrationDeliveries = append(data.IntegrationDeliveries, domain.IntegrationDelivery{
			ID: "cr-delivery-peer", ConnectionID: "cr-conn-0", EventType: "issue.created",
			ResourceID: "res-0", Payload: json.RawMessage(`{"v":1}`), Status: "pending", Attempts: 0,
		})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	view := coldIncrementalReloadedView(t, f, workspace)

	// Another server modifies both the delivery row and an unrelated project.
	if err := f.MutateWorkspace(WithColdWork(ctx, "workspace fixture"), workspace, "test.delivery_peer_edit", "", nil, func(data *domain.Bootstrap) error {
		for i := range data.IntegrationDeliveries {
			if data.IntegrationDeliveries[i].ID == "cr-delivery-peer" {
				data.IntegrationDeliveries[i].Status = "delivered"
				data.IntegrationDeliveries[i].Attempts = 1
			}
		}
		data.Projects[1].Name = "Peer project change"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	refresh := view.refreshIntegrationDeliveryConflict(ctx, workspace)
	if err := refresh(&metadataConflictError{keys: []metadataRecordKey{{field: "integrationDeliveries", key: "cr-delivery-peer"}}}); err != nil {
		t.Fatalf("refreshIntegrationDeliveryConflict returned %v", err)
	}
	installed, err := view.retainMetadataLogicalSource(ctx, workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer installed.Release()
	if !installed.behind.Load() || !view.WorkspaceUnpublished(workspace) {
		t.Fatalf("integration delivery conflict refresh did not mark peer-changed generation behind=%t unpublished=%t",
			installed.behind.Load(), view.WorkspaceUnpublished(workspace))
	}
}
