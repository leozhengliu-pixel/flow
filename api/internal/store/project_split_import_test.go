package store

import (
	"encoding/json"
	"testing"

	"flow/api/internal/domain"
)

func TestProjectSplitImport(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, workspace := t.Context(), f.data.Workspace.URLKey
	tx := projectSplitTx(t, f)
	if err := tx.advanceProjectSplitState(ctx, f.data.Workspace.ID, projectSplitState{}, projectSplitState{phase: projectSplitDualWrite}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	p := domain.Project{ID: "imported", Name: "test project", Milestones: []domain.ProjectMilestone{{ID: "imported-milestone"}}, Comments: []domain.Comment{{ID: "first", Body: "one"}}}
	raw := func(value domain.Project) []byte {
		t.Helper()
		data, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	change := func(base, next []byte, commit bool) {
		t.Helper()
		tx := projectSplitTx(t, f)
		updates := []metadataRecordChange{{field: "projects", key: p.ID, raw: next, base: base, insert: base == nil, drop: next == nil}}
		if err := writeMetadataRecordChanges(ctx, tx, workspace, newIssueReferences(f.data), updates); err != nil {
			t.Fatal(err)
		}
		if commit {
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
		} else if err := tx.Rollback(); err != nil {
			t.Fatal(err)
		}
	}
	change(nil, raw(p), true)
	checkProjectChildRows(t, f, p)
	assertMilestoneRows(t, f, p)
	peer := p
	peer.Comments = []domain.Comment{{ID: "second", Body: "two"}}
	change(raw(p), raw(peer), true)
	ours := p
	ours.Name = "imported name"
	change(raw(p), raw(ours), true)
	peer.Name = ours.Name
	checkProjectChildRows(t, f, peer)
	assertMilestoneRows(t, f, peer)
	var saved []byte
	if err := f.db.QueryRowContext(ctx, "SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND record_key=?", workspace, p.ID).Scan(&saved); err != nil {
		t.Fatal(err)
	}
	var actual domain.Project
	if err := json.Unmarshal(saved, &actual); err != nil || actual.Name != peer.Name || len(actual.Comments) != 1 || actual.Comments[0].ID != "second" {
		t.Fatalf("incorrect parent after rebase: %v", err)
	}
	change(raw(peer), nil, false)
	checkProjectChildRows(t, f, peer)
	assertMilestoneRows(t, f, peer)
	change(raw(peer), nil, true)
	checkProjectChildRows(t, f, domain.Project{ID: p.ID})
	key := projectMilestoneKey(p.ID, p.Milestones[0].ID)
	if _, deleted, err := f.RecordVersion(ctx, workspace, key); err != nil || !deleted {
		t.Fatalf("project deletion left an imported milestone: %v", err)
	}
	change(nil, raw(p), true)
	checkProjectChildRows(t, f, p)
	assertMilestoneRows(t, f, p)
}
