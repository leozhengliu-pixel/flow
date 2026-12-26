//go:build loadtest

package store

import (
	"flow/api/internal/domain"
	"testing"
	"time"
)

func TestProjectEventSeededSummary(t *testing.T) {
	f, view, ws := coldIncrementalFixture(t)
	ctx := t.Context()
	team := f.data.Teams[0].ID
	spec := SyntheticMetadata{Projects: 3, ProjectBytes: 12000, TeamIDs: []string{team}, UserIDs: []string{f.data.Viewer.ID}, Relations: true}
	if err := view.SeedSyntheticMetadata(ctx, ws, spec); err != nil {
		t.Fatal(err)
	}
	root, dep := SyntheticProjectID(2), SyntheticProjectID(1)
	edit := func(id, summary string) {
		t.Helper()
		scope := MetadataRecordScope{Write: []RecordKey{{"projects", id}}}
		err := view.MutateWorkspaceScoped(summaryEditContext(ctx, f.data.Viewer), ws, "project.updated", id, domain.ProjectMutationInput{Summary: &summary}, scope, func(data *domain.Bootstrap) error {
			if len(data.Projects) != 1 || data.Projects[0].ID != id {
				return ErrMetadataRecordQuery
			}
			data.Projects[0].Summary = summary
			data.Projects[0].UpdatedAt = time.Now().UTC()
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	for step := 0; step < 3; step++ {
		if step == 1 {
			edit(root, "root changed")
		}
		if step == 2 {
			edit(dep, "dependency changed")
		}
		head, epoch, err := view.RealtimeSourceVersionAndEpoch(ctx, ws)
		if err != nil {
			t.Fatal(err)
		}
		rev, err := view.RealtimeMetadataVersion(ctx, ws, RecordKey{"projects", root})
		if err != nil || rev == "" {
			t.Fatalf("version step=%d err=%v", step, err)
		}
		for _, id := range []string{root, dep} {
			var raw []byte
			if err := view.db.QueryRowContext(ctx, "SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND record_key=?", ws, id).Scan(&raw); err != nil {
				t.Fatal(err)
			}
			var project domain.Project
			ok, err := view.decodeProjectEvent(ctx, raw, id, &project)
			t.Logf("step=%d root=%t bytes=%d decoded=%t err=%v", step, id == root, len(raw), ok, err)
			if !ok || err != nil {
				t.Errorf("row rejected step=%d root=%t", step, id == root)
			}
		}
		before := view.MetadataWorkUsedForTesting()
		calls := 0
		measured := WithSQLStatementObserver(ctx, func(string) { calls++ })
		item, projects, refs, ok, err := view.ReadLinkedProjectEvent(measured, ws, head.WorkspaceID, epoch, root, rev)
		if !ok || err != nil || item.ID != root || len(projects) != 1 || projects[0].ID != dep || len(projects[0].TeamIDs) != 1 || projects[0].TeamIDs[0] != team || len(refs) != 1 || refs[0].ID != dep || calls != 2 {
			t.Errorf("linked step=%d ok=%v err=%v calls=%d", step, ok, err, calls)
			continue
		}
		if step >= 1 && item.Summary != "root changed" {
			t.Fatal("stale summary")
		}
		ok, err = view.LinkedProjectEventCurrent(measured, ws, head.WorkspaceID, epoch, root, rev, refs)
		if !ok || err != nil || calls != 3 || view.MetadataWorkUsedForTesting() != before {
			t.Errorf("current step=%d ok=%v err=%v calls=%d", step, ok, err, calls)
		}
	}
}
