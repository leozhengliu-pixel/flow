package store

import (
	"errors"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

func TestProjectSplitMilestoneWrite(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, ws := t.Context(), f.data.Workspace.URLKey
	p := domain.Project{ID: "p"}
	save := func(p domain.Project) {
		t.Helper()
		tx := projectSplitTx(t, f)
		if err := writeMetadataRecordRow(ctx, tx, ws, metadataRecordKey{"projects", p.ID}, splitWriteRecord(t, p), nil); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	save(p) // old nil milestones
	enableProjectSplitWrites(t, f)
	p.Milestones = []domain.ProjectMilestone{{ID: "same"}, {ID: strings.Repeat("m", 190), ProjectID: p.ID}}
	save(p)
	assertMilestoneRows(t, f, p)
	other := domain.Project{ID: "p2", Milestones: []domain.ProjectMilestone{{ID: "same"}}}
	save(other)
	p.Milestones[0].DescriptionRevisions = []domain.ProjectDescriptionRevision{{ID: "history", Description: "old"}}
	p.Milestones[0], p.Milestones[1] = p.Milestones[1], p.Milestones[0]
	save(p)
	assertMilestoneRows(t, f, p)
	head := scaleHead(t, f)
	for _, bad := range [][]domain.ProjectMilestone{nil, {{ID: "same", ProjectID: "wrong"}}} {
		q := p
		q.Milestones = bad
		q.Comments = []domain.Comment{{ID: "rollback"}}
		tx := projectSplitTx(t, f)
		err := writeMetadataRecordRow(ctx, tx, ws, metadataRecordKey{"projects", q.ID}, splitWriteRecord(t, q), nil)
		if !errors.Is(err, errProjectChildRows) && !errors.Is(err, errProjectMilestoneRow) {
			t.Fatalf("invalid milestones: %v", err)
		}
		if err := tx.Commit(); err == nil {
			t.Fatal("invalid milestones committed")
		}
	}
	if scaleHead(t, f) != head {
		t.Fatal("journal changed on rollback")
	}
	checkProjectChildRows(t, f, p)
	assertMilestoneRows(t, f, p)
	for _, viaImport := range []bool{false, true} {
		if viaImport {
			save(p)
		}
		tx := projectSplitTx(t, f)
		var err error
		if viaImport {
			err = writeMetadataRecordChanges(ctx, tx, ws, newIssueReferences(f.data), []metadataRecordChange{{field: "projects", key: p.ID, drop: true}})
		} else {
			err = deleteMetadataRecordRow(ctx, tx, ws, metadataRecordKey{"projects", p.ID})
		}
		if err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		for _, m := range p.Milestones {
			_, deleted, err := f.RecordVersion(ctx, ws, projectMilestoneKey(p.ID, m.ID))
			if err != nil || !deleted {
				t.Fatalf("missing milestone tombstone: %v", err)
			}
		}
		assertMilestoneRows(t, f, other)
	}
}

func TestProjectSplitMilestoneFullSync(t *testing.T) {
	f, view, _ := legacyDeltaBudgetFixture(t)
	ctx, ws := t.Context(), f.data.Workspace.URLKey
	enableProjectSplitWrites(t, f)
	p := domain.Project{ID: "full", Milestones: []domain.ProjectMilestone{{ID: "keep"}}}
	for _, bounded := range []bool{false, true} {
		tx := projectSplitTx(t, f)
		owner := &ResourceRead{store: view}
		defer owner.Close()
		op := ctx
		if bounded {
			op = withLegacyMetadataDeltaReadBudget(ctx, owner)
		}
		journalScalePut(t, tx, ws, "projects", p.ID, p)
		if err := f.writeProjectMilestoneRows(ctx, tx, ws, nil, &p); err != nil {
			t.Fatal(err)
		}
		image := legacyDeltaBudgetImage(t, tx, ws)
		k := projectMilestoneKey(p.ID, "keep")
		key := metadataRecordKey{k.Kind, k.ID}
		delete(image.Rows, key)
		if err := syncMetadataRecords(op, tx, ws, newIssueReferences(f.data), map[string]string{}, image.Rows, nil, nil); err != nil {
			t.Fatal(err)
		}
		if _, ok := legacyDeltaBudgetImage(t, tx, ws).Rows[key]; !ok {
			t.Errorf("full sync removed owned milestone, bounded=%t", bounded)
		}
		if err := tx.Rollback(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestProjectSplitMilestoneLarge(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, ws := t.Context(), f.data.Workspace.URLKey
	enableProjectSplitWrites(t, f)
	before := domain.Project{ID: "large"}
	next := domain.Project{ID: before.ID, Milestones: []domain.ProjectMilestone{{ID: "m", Name: "added"}}}
	for _, omitted := range []bool{false, true} {
		next.DescriptionOmitted = omitted
		tx := projectSplitTx(t, f)
		owner := &ResourceRead{store: f.SQLiteStore}
		defer owner.Close()
		after := legacySessionSpoolPart(integrationRootCopySpool(t, f.SQLiteStore, next))
		fields, err := legacySessionJSONObject(ctx, owner, after)
		if err != nil {
			t.Fatal(err)
		}
		plan := legacyMetadataWritePlan{store: f.SQLiteStore, tx: tx, workspace: ws}
		journalScalePut(t, tx, ws, "projects", next.ID, next)
		err = plan.largeRowHooks(ctx, owner, "projects", next.ID, fields, after, integrationRootCopySpool(t, f.SQLiteStore, before))
		if omitted {
			if !errors.Is(err, errProjectChildRows) || tx.Commit() == nil {
				t.Fatalf("projected large write: %v", err)
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		assertMilestoneRows(t, f, next)
		before = next
	}
}
