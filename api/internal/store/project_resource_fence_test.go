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

func TestPointProjectResourceRefreshKeepsProgress(t *testing.T) {
	f, _, ws := coldIncrementalFixture(t)
	project := documentPointStoredProject(t, f, summaryProjectID)
	points := []domain.ProjectProgressHistoryPoint{{Date: project.CreatedAt, Value: 7}}
	project.IssueCountHistory, project.ScopeHistory, project.ProgressHistory = points, points, points
	project.CompletedScopeHistory, project.InProgressScopeHistory = points, points
	writeIncrementalSplitProject(t, f, project)
	view := coldIncrementalReloadedView(t, f, ws)
	peer := coldIncrementalReloadedView(t, f, ws)
	_, session, err := f.createSession(t.Context(), f.data.Viewer)
	if err != nil {
		t.Fatal(err)
	}
	ctx := WithProjectResourceSession(ContextWithActor(t.Context(), f.data.Viewer), session, allowProjectFixtureMethod)
	check := func(links ...string) {
		t.Helper()
		source, err := view.retainMetadataLogicalSource(ctx, ws)
		if err != nil {
			t.Fatal(err)
		}
		defer source.Release()
		data, err := source.Select(ctx, MetadataRecordScope{Read: []RecordKey{{"projects", project.ID}}}, metadataWorkBytes())
		if err != nil || len(data.Projects) != 1 || !sameProjectProgressHistories(data.Projects[0], project) {
			t.Fatalf("installed project lost progress: %v", err)
		}
		requirePointResources(t, data.Projects[0], links...)
	}
	check()
	for _, add := range []bool{true, false} {
		if add {
			err = pointProjectAdd(ctx, peer, ws, "ci-project-08", "other", nil)
		} else {
			err = pointProjectRemove(ctx, peer, ws, "ci-project-08", "other")
		}
		if err != nil {
			t.Fatal(err)
		}
		var before, after []string
		if add {
			after = []string{"link"}
			err = pointProjectAdd(ctx, view, ws, project.ID, "link", nil)
		} else {
			before = []string{"link"}
			err = pointProjectRemove(ctx, view, ws, project.ID, "link")
		}
		if err != nil {
			t.Fatal(err)
		}
		check(before...)
		requirePointResources(t, documentPointStoredProject(t, f, project.ID), after...)
		assertUnpublishedThenRefreshed(t, f, view, ws)
		check(after...)
	}
}
