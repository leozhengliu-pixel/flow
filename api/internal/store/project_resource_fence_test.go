package store

import (
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestPointProjectResourceAfterUnrelatedPeerCommit(t *testing.T) {
	peer, view, workspace := coldIncrementalFixture(t)
	if err := peer.MutateWorkspace(WithColdWork(t.Context(), "unrelated credential"), workspace, "api_key.updated", "", nil, func(data *domain.Bootstrap) error {
		data.APIKeys[0].Name = "peer changed this key"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	const id = "ci-project-05"
	var callbacks, events int
	view.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) {
		if event.Type == "project.resource_created" {
			events++
		}
	})
	var trace WorkspaceReloadTrace
	ctx := WithWorkspaceReloadTrace(ContextWithActor(t.Context(), peer.data.Viewer), &trace)
	beforeDelta, beforeFull := residentReloadIncrementals.Load(), residentReloadFulls.Load()
	link := domain.ProjectResource{ID: "resource-a", ProjectID: id, URL: "https://example.test/a"}
	if err := view.AddProjectResource(ctx, workspace, id, domain.ProjectResourceMutationInput{URL: &link.URL}, func(data *domain.Bootstrap) error {
		callbacks++
		project := &data.Projects[0]
		project.Resources = append(project.Resources, link)
		project.UpdatedAt = time.Now().UTC()
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	delta, full := residentReloadIncrementals.Load()-beforeDelta, residentReloadFulls.Load()-beforeFull
	if callbacks != 1 || events != 1 || delta != 0 || full != 0 || trace.DeltaAttempts != 0 || trace.FullAttempts != 0 {
		t.Fatalf("callbacks=%d events=%d delta=%d full=%d trace=%+v", callbacks, events, delta, full, trace)
	}
	final, err := readMetadataStamp(t.Context(), peer.db, workspace)
	if err != nil || view.residentPeerSourceCurrent(workspace, final) {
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
}
