package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

func splitDetailFixture(t *testing.T) (scaleFixture, DatabaseConfig, domain.Project) {
	t.Helper()
	config := journalScaleDatabaseConfig(t)
	f := openJournalScaleDatabase(t, config)
	p := domain.Project{ID: "split-p", Name: "detail", TeamIDs: []string{f.data.Teams[0].ID}, Status: f.data.ProjectStatuses[0], SlugID: "project-0123456789ab",
		Comments:             []domain.Comment{{ID: "first", Body: "first", User: f.data.Viewer}, {ID: "second", Body: "second", User: f.data.Viewer}},
		DescriptionRevisions: []domain.ProjectDescriptionRevision{{ID: "r2", Description: "latest"}, {ID: "r1", Description: "before"}},
		Milestones:           []domain.ProjectMilestone{{ID: strings.Repeat("m", 190), Name: "first"}, {ID: "m", Name: "second", ProjectID: "split-p"}}}
	ctx, w := t.Context(), f.data.Workspace
	tx := projectSplitTx(t, f)
	journalScalePut(t, tx, w.URLKey, "projects", p.ID, p)
	dual := projectSplitState{phase: projectSplitDualWrite}
	if err := tx.advanceProjectSplitState(ctx, w.ID, projectSplitState{}, dual); err != nil {
		t.Fatal(err)
	}
	if err := tx.advanceProjectSplitState(ctx, w.ID, dual, projectSplitState{phase: projectSplitBackfill}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if batch, err := f.backfillProjectSplit(ctx, w.URLKey, w.ID, 1); err != nil || batch.completed != 1 {
		t.Fatalf("backfill=%+v: %v", batch, err)
	}
	if err := f.verifyProjectSplitWorkspace(ctx, w.URLKey, w.ID); err != nil {
		t.Fatal(err)
	}
	return f, config, p
}

// The isolated fixture has one writer. This is not a live cutover.
func enableSplitDetailForTest(t *testing.T, f scaleFixture, p domain.Project) {
	t.Helper()
	tx := projectSplitTx(t, f)
	if err := tx.advanceProjectSplitState(t.Context(), f.data.Workspace.ID, projectSplitState{phase: projectSplitBackfill, checkpoint: p.ID}, projectSplitState{phase: projectSplitReadRows}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func TestProjectSplitDetailRecovery(t *testing.T) {
	f, config, p := splitDetailFixture(t)
	enableSplitDetailForTest(t, f, p)
	ctx, w := t.Context(), f.data.Workspace
	head := scaleHead(t, f)
	reopened, err := OpenDatabaseContext(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	source, err := reopened.retainMetadataLogicalSource(ctx, w.URLKey)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Release()
	data, err := source.Select(ctx, MetadataRecordScope{Fields: []string{"projects"}}, 2<<20)
	if err != nil || len(data.Projects) != 1 || len(data.Projects[0].Milestones) != 2 || data.Projects[0].Milestones[0].ID != p.Milestones[0].ID {
		t.Fatalf("incomplete recovered parent: %v", err)
	}
	if scaleHead(t, f) != head {
		t.Fatal("recovery changed the journal")
	}
}

func TestProjectSplitDetailSnapshot(t *testing.T) {
	f, _, p := splitDetailFixture(t)
	ctx, w := t.Context(), f.data.Workspace
	view, err := f.BoundedMetadataViewForWorkspacesForTesting(ctx, w.URLKey)
	if err != nil {
		t.Fatal(err)
	}
	defer view.releaseMetadataLogicalSources()
	read := func(scoped context.Context, ref string) []byte {
		t.Helper()
		result, access, err := view.PrepareProjectRead(scoped, w.URLKey, f.data.Viewer.ID, nil, ref)
		if err != nil {
			t.Fatal(err)
		}
		defer result.Close()
		if err := view.ValidateAccess(scoped, access); err != nil {
			t.Fatal(err)
		}
		if !result.Allowed || len(result.Data.Projects) != 1 {
			t.Fatal("expected one authorized project")
		}
		got := result.Data.Projects[0]
		if len(got.Comments) != 2 || len(got.DescriptionRevisions) != 2 || len(got.Milestones) != 2 {
			t.Fatal("missing project children")
		}
		raw, err := json.Marshal(got)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	before := read(ctx, p.ID)
	enableSplitDetailForTest(t, f, p)
	var content int
	observe := WithSQLStatementObserver(ctx, func(q string) {
		if strings.Contains(q, "FROM workspace_content_records") && strings.Contains(q, "resource_id") {
			content++
		}
	})
	after := read(observe, p.SlugID)
	if !bytes.Equal(before, after) {
		t.Error("project response changed")
	}
	if content < 4 {
		t.Errorf("expected two independent content lookups, got %d queries", content)
	}
	denied := &domain.APIKey{ID: "limited", Scopes: []string{"read"}, TeamRestriction: "selected", TeamIDs: []string{"other"}}
	content = 0
	blocked, _, err := view.PrepareProjectRead(observe, w.URLKey, f.data.Viewer.ID, denied, p.ID)
	if blocked != nil {
		defer blocked.Close()
	}
	if err != nil && !errors.Is(err, ErrAuthForbidden) || blocked != nil && blocked.Allowed || content != 0 {
		t.Fatalf("inaccessible project read children: queries=%d err=%v", content, err)
	}
	result, access, err := view.PrepareProjectRead(ctx, w.URLKey, f.data.Viewer.ID, nil, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	result.Close()
	if _, err = f.db.ExecContext(ctx, "UPDATE workspace_authz_epochs SET epoch=epoch+1 WHERE workspace_id=?", w.ID); err != nil {
		t.Fatal(err)
	}
	if err = view.ValidateAccess(ctx, access); !errors.Is(err, ErrResourceAccessChanged) && !errors.Is(err, ErrAuthForbidden) {
		t.Errorf("accepted a stale grant: %v", err)
	}
	tx := projectSplitTx(t, f)
	if _, err := tx.ExecContext(ctx, "DELETE FROM workspace_content_records WHERE workspace_key=? AND kind=? AND resource_id=? AND id=?", w.URLKey, projectCommentKind, p.ID, "second"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	broken, _, err := view.PrepareProjectRead(ctx, w.URLKey, f.data.Viewer.ID, nil, p.ID)
	if broken != nil {
		broken.Close()
	}
	if !errors.Is(err, errProjectChildRows) || broken != nil {
		t.Fatalf("missing comment did not fail closed: %v", err)
	}
}
