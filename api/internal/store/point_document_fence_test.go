package store

import (
	"context"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

// A commit outside the create callback's scope must neither reload the
// workspace nor make this replica claim it contains that commit.
func TestPointDocumentCreateAfterUnrelatedPeerCommit(t *testing.T) {
	peer, view, workspace := coldIncrementalFixture(t)
	if err := peer.MutateWorkspace(WithColdWork(t.Context(), "unrelated credential"), workspace, "api_key.updated", "", nil, func(data *domain.Bootstrap) error {
		data.APIKeys[0].Name = "peer changed this key"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	peerStamp, err := readMetadataStamp(t.Context(), peer.db, workspace)
	if err != nil || view.residentPeerSourceCurrent(workspace, peerStamp) {
		t.Fatalf("expected lagging replica: %v", err)
	}
	var callbacks, events, probes int
	view.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) {
		if event.Type == "document.created" {
			events++
		}
	})
	var trace WorkspaceReloadTrace
	beforeDelta, beforeFull := residentReloadIncrementals.Load(), residentReloadFulls.Load()
	projectLinkWrite(t, func(ctx context.Context) error {
		ctx = WithWorkspaceReloadTrace(ctx, &trace)
		ctx = WithSQLStatementObserver(ctx, func(query string) {
			if strings.HasPrefix(query, "SELECT field,record_key,version,deleted FROM record_versions WHERE ") {
				probes++
			}
		})
		return view.CreatePortfolioDocument(ctx, workspace, PortfolioDocumentCreate{}, nil, func(data *domain.Bootstrap) (string, error) {
			callbacks++
			doc := domain.Document{ID: "create-after-peer", SlugID: "create-after-peer", Title: "Standalone", Creator: data.Viewer, Version: 1}
			data.Documents = append([]domain.Document{doc}, data.Documents...)
			return doc.ID, nil
		})
	})
	delta, full := residentReloadIncrementals.Load()-beforeDelta, residentReloadFulls.Load()-beforeFull
	if callbacks != 1 || events != 1 || probes != 1 || delta != 0 || full != 0 || trace.DeltaAttempts != 0 || trace.FullAttempts != 0 {
		t.Fatalf("callbacks=%d events=%d key probes=%d delta=%d full=%d trace=%+v", callbacks, events, probes, delta, full, trace)
	}
	final, err := readMetadataStamp(t.Context(), peer.db, workspace)
	if err != nil || final.revision <= peerStamp.revision || view.residentPeerSourceCurrent(workspace, final) {
		t.Fatalf("partial installation certified as current: %v", err)
	}
	source, err := view.retainMetadataLogicalSource(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Release()
	if !source.behind.Load() {
		t.Fatal("partial installation lost its lag marker")
	}
	var persisted int
	if err := peer.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND event_type='document.created' AND aggregate_id=?", peer.data.Workspace.ID, "create-after-peer").Scan(&persisted); err != nil || persisted != 1 {
		t.Fatalf("events=%d err=%v", persisted, err)
	}
}
