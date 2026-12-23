package store

import (
	"testing"

	"flow/api/internal/domain"
)

func TestProjectSplitLargeRevision(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, workspace := t.Context(), f.data.Workspace.URLKey
	base := domain.Project{ID: "large-project"}
	next := base
	next.DescriptionRevisions = []domain.ProjectDescriptionRevision{{ID: "revision", ProjectID: base.ID, Author: f.data.Viewer}}
	before := integrationRootCopySpool(t, f.SQLiteStore, base)
	after := legacySessionSpoolPart(integrationRootCopySpool(t, f.SQLiteStore, next))
	apply := func(commit bool) {
		t.Helper()
		tx := projectSplitTx(t, f)
		owner := &ResourceRead{store: f.SQLiteStore}
		defer owner.Close()
		fields, err := legacySessionJSONObject(ctx, owner, after)
		if err != nil {
			t.Fatal(err)
		}
		plan := legacyMetadataWritePlan{store: f.SQLiteStore, tx: tx, workspace: workspace}
		journalScalePut(t, tx, workspace, "projects", next.ID, next)
		if err := plan.largeRowHooks(ctx, owner, "projects", next.ID, fields, after, before); err != nil {
			t.Fatal(err)
		}
		if commit {
			err = tx.Commit()
		} else {
			err = tx.Rollback()
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	apply(true)
	checkProjectChildRows(t, f, base)
	tx := projectSplitTx(t, f)
	if err := tx.advanceProjectSplitState(ctx, f.data.Workspace.ID, projectSplitState{}, projectSplitState{phase: projectSplitDualWrite}); err != nil {
		t.Fatal(err)
	}
	journalScalePut(t, tx, workspace, "projects", base.ID, base)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	apply(false)
	checkProjectChildRows(t, f, base)
	apply(true)
	checkProjectChildRows(t, f, next)
}
