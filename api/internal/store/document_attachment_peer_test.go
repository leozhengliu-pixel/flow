package store

import (
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestPointDocumentAttachmentAfterUnrelatedPeerCommit(t *testing.T) {
	peer, initial, workspace := coldIncrementalFixture(t)
	const id = "document_attachment_target"
	projectLinkWrite(t, projectLinkCreate(initial, workspace, id, nil, time.Now().UTC()))
	view := coldIncrementalReloadedView(t, peer, workspace)
	if err := peer.MutateWorkspace(WithColdWork(t.Context(), "unrelated credential"), workspace, "api_key.updated", "", nil, func(data *domain.Bootstrap) error {
		data.APIKeys[0].Name = "unrelated change"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	stamp, err := readMetadataStamp(t.Context(), peer.db, workspace)
	if err != nil || view.residentPeerSourceCurrent(workspace, stamp) {
		t.Fatalf("expected lagging replica: %v", err)
	}
	var trace WorkspaceReloadTrace
	ctx := WithWorkspaceReloadTrace(ContextWithActor(t.Context(), peer.data.Viewer), &trace)
	var callbacks, events int
	view.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) {
		if event.Type == "document.attachment_created" && event.AggregateID == id {
			events++
		}
	})
	delta, full := residentReloadIncrementals.Load(), residentReloadFulls.Load()
	for _, key := range []string{"first", "second"} {
		err := view.AppendDocumentAttachment(ctx, workspace, id, key, func(data *domain.Bootstrap) error {
			callbacks++
			if len(data.Documents) != 1 || data.Documents[0].ID != id {
				t.Fatal("missing attachment target")
			}
			doc := &data.Documents[0]
			if doc.Content != "" || len(doc.Revisions) != 0 || len(doc.Attachments) != callbacks-1 {
				t.Fatal("attachment header lost prior changes or loaded document body")
			}
			doc.Attachments = append(doc.Attachments, domain.Attachment{ID: key})
			doc.MarkUpdated(data.Viewer, time.Now().UTC())
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if callbacks != 2 || events != 2 || trace.DeltaAttempts != 0 || trace.FullAttempts != 0 || residentReloadIncrementals.Load() != delta || residentReloadFulls.Load() != full {
		t.Fatalf("callbacks=%d events=%d delta=%d full=%d", callbacks, events, residentReloadIncrementals.Load()-delta, residentReloadFulls.Load()-full)
	}
	final, err := readMetadataStamp(t.Context(), peer.db, workspace)
	if err != nil || view.residentPeerSourceCurrent(workspace, final) {
		t.Fatalf("certified partial installation: %v", err)
	}
	source, err := view.retainMetadataLogicalSource(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Release()
	if !source.behind.Load() {
		t.Fatal("attachment lost lag marker")
	}
}
