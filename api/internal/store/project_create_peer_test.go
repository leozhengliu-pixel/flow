package store

import (
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestPointProjectCreateAfterUnrelatedPeerCommit(t *testing.T) {
	peer, view, workspace := coldIncrementalFixture(t)
	if err := peer.MutateWorkspace(WithColdWork(t.Context(), "unrelated credential"), workspace, "api_key.updated", "", nil, func(data *domain.Bootstrap) error {
		data.APIKeys[0].Name = "peer update"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	const id = "project_new"
	var trace WorkspaceReloadTrace
	ctx := WithWorkspaceReloadTrace(ContextWithActor(t.Context(), peer.data.Viewer), &trace)
	var callbacks, events int
	view.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) {
		if e.Type == "project.created" && e.AggregateID == id {
			events++
		}
	})
	delta, full := residentReloadIncrementals.Load(), residentReloadFulls.Load()
	if err := view.CreateProjectRecord(ctx, workspace, domain.ProjectMutationInput{}, func(data *domain.Bootstrap, position *float64) (string, error) {
		callbacks++
		if position == nil {
			t.Fatal("missing position")
		}
		now := time.Now().UTC()
		data.Projects = []domain.Project{{ID: id, Name: "Created", Position: *position, CreatedAt: now, UpdatedAt: now}}
		return id, nil
	}); err != nil {
		t.Fatal(err)
	}
	delta, full = residentReloadIncrementals.Load()-delta, residentReloadFulls.Load()-full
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
		t.Fatal("partial installation lost lag marker")
	}
}
