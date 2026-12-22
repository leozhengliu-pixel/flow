package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

func milestoneRowsTx(t *testing.T, f scaleFixture) *sqlTx {
	t.Helper()
	tx, err := f.db.BeginTx(t.Context(), f.recordTxOptions())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback() })
	return tx
}

func assertMilestoneRows(t *testing.T, f scaleFixture, project domain.Project) {
	t.Helper()
	ctx, workspace := t.Context(), f.data.Workspace.URLKey
	for i, want := range project.Milestones {
		key := projectMilestoneKey(project.ID, want.ID)
		batch, err := f.ReadCanonicalRecords(ctx, workspace, []RecordKey{key}, "detail")
		if err != nil || len(batch.Items) != 1 || batch.Items[0].Missing || batch.Items[0].Omitted {
			t.Fatalf("missing canonical milestone %d: %v", i, err)
		}
		row := batch.Items[0]
		version, deleted, err := f.RecordVersion(ctx, workspace, key)
		if err != nil || deleted || version == "" || row.Version != version {
			t.Fatalf("milestone version %q, canonical %q, deleted %t: %v", version, row.Version, deleted, err)
		}
		var got projectMilestoneRow
		if err := json.Unmarshal(row.Data, &got); err != nil || got.ParentID != project.ID {
			t.Fatalf("wrong milestone parent: %v", err)
		}
		a, err := json.Marshal(got.ProjectMilestone)
		if err != nil {
			t.Fatal(err)
		}
		b, err := json.Marshal(want)
		if err != nil || !bytes.Equal(a, b) {
			t.Fatalf("API value changed for milestone %d: %v", i, err)
		}
		var ordinal, catalogOrdinal int
		var summary []byte
		err = f.db.QueryRowContext(ctx, `SELECT m.collection_order,c.collection_order,c.summary
			FROM workspace_metadata_records m JOIN metadata_catalog c ON c.workspace_key=m.workspace_key AND c.field=m.field AND c.record_key=m.record_key
			WHERE m.workspace_key=? AND m.field=? AND m.record_key=?`, workspace, key.Kind, key.ID).Scan(&ordinal, &catalogOrdinal, &summary)
		if err != nil || ordinal != i || catalogOrdinal != i || bytes.Contains(summary, []byte("private")) {
			t.Fatalf("milestone %d order %d catalog order %d or unexpected detail: %v", i, ordinal, catalogOrdinal, err)
		}
	}
}

func TestProjectMilestoneRowsDifferential(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, workspace := t.Context(), f.data.Workspace.URLKey
	a := domain.Project{ID: "p", Milestones: []domain.ProjectMilestone{
		{ID: "same", Name: "One", Description: "private"},
		{ID: "second", ProjectID: "p", Name: "Two"},
	}}
	b := domain.Project{ID: "P", Milestones: []domain.ProjectMilestone{{ID: "same", ProjectID: "P", Name: "Other"}}}
	tx := milestoneRowsTx(t, f)
	for _, project := range []*domain.Project{&a, &b} {
		if err := f.writeProjectMilestoneRows(ctx, tx, workspace, nil, project); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	assertMilestoneRows(t, f, a)
	assertMilestoneRows(t, f, b)
	head := scaleHead(t, f)
	next := domain.Project{ID: a.ID, Milestones: slices.Clone(a.Milestones)}
	next.Milestones[0].DescriptionRevisions = []domain.ProjectDescriptionRevision{{ID: "revision", Description: "private history"}}
	next.Milestones = append(next.Milestones, domain.ProjectMilestone{ID: "last", Name: "Three"})
	tx = milestoneRowsTx(t, f)
	journalScalePut(t, tx, workspace, "projects", next.ID, next)
	if err := f.writeProjectMilestoneRows(ctx, tx, workspace, &a, &next); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	assertMilestoneRows(t, f, next)
	page, err := f.ReadCommittedChanges(ctx, f.data.Workspace.ID, head, 100, 256<<10)
	if err != nil || len(page.Transactions) != 1 || page.ResyncRequired || page.HasMore {
		t.Fatalf("expected one parent and children transaction: %v", err)
	}
	versions := map[RecordKey]string{
		{Kind: "projects", ID: a.ID}:      "1",
		projectMilestoneKey(a.ID, "same"): "2",
		projectMilestoneKey(a.ID, "last"): "1",
	}
	for _, d := range page.Transactions[0].Records {
		if v, ok := versions[d.Key]; !ok || d.Deleted || v != d.Version {
			t.Fatalf("unexpected milestone delta %+v", d)
		}
		delete(versions, d.Key)
	}
	if len(versions) != 0 {
		t.Fatalf("missing journal deltas %v", versions)
	}
	ordered := domain.Project{ID: a.ID, Milestones: []domain.ProjectMilestone{next.Milestones[1], next.Milestones[0]}}
	tx = milestoneRowsTx(t, f)
	if err := f.writeProjectMilestoneRows(ctx, tx, workspace, &next, &ordered); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	assertMilestoneRows(t, f, ordered)
	tx = milestoneRowsTx(t, f)
	if err := f.writeProjectMilestoneRows(ctx, tx, workspace, &ordered, nil); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	for _, m := range next.Milestones {
		if _, deleted, err := f.RecordVersion(ctx, workspace, projectMilestoneKey(a.ID, m.ID)); err != nil || !deleted {
			t.Fatalf("missing tombstone for %q: %v", m.ID, err)
		}
	}
	assertMilestoneRows(t, f, b)
}

func TestProjectMilestoneRowsLongIdentity(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, workspace := t.Context(), f.data.Workspace.URLKey
	project := strings.Repeat("界", 60) + ":<&"
	id := strings.Repeat("m", 190) + " "
	key := projectMilestoneKey(project, id)
	if !validMetadataKey(key) || len(key.ID) != 130 || key.ID[0] != 'h' {
		t.Fatalf("invalid long key: %d", len(key.ID))
	}
	a := domain.Project{ID: project, Milestones: []domain.ProjectMilestone{{ID: id, Name: "before"}}}
	b := domain.Project{ID: project, Milestones: []domain.ProjectMilestone{{ID: id, Name: "after"}}}
	tx := milestoneRowsTx(t, f)
	if err := f.writeProjectMilestoneRows(ctx, tx, workspace, nil, &a); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	assertMilestoneRows(t, f, a)
	tx = milestoneRowsTx(t, f)
	if err := f.writeProjectMilestoneRows(ctx, tx, workspace, &a, &b); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	assertMilestoneRows(t, f, b)

	// Simulate a mismatching physical row without assuming how its key arose.
	for _, foreign := range []projectMilestoneRow{
		{ParentID: "other", ProjectMilestone: b.Milestones[0]},
		{ParentID: project, ProjectMilestone: domain.ProjectMilestone{ID: id + "x"}},
	} {
		tx = milestoneRowsTx(t, f)
		journalScalePut(t, tx, workspace, key.Kind, key.ID, foreign)
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		head := scaleHead(t, f)
		for _, target := range []*domain.Project{&a, nil} {
			tx = milestoneRowsTx(t, f)
			if err := f.writeProjectMilestoneRows(ctx, tx, workspace, &b, target); !errors.Is(err, errProjectMilestoneRow) {
				t.Fatalf("wrong identity accepted: %v", err)
			}
			if err := tx.Commit(); !errors.Is(err, errProjectMilestoneRow) || head != scaleHead(t, f) {
				t.Fatalf("identity mismatch changed journal: %v", err)
			}
		}
	}
}

func TestProjectMilestoneRowsPartialAndRollback(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, workspace := t.Context(), f.data.Workspace.URLKey
	project := "p"
	a := domain.Project{ID: project, Milestones: []domain.ProjectMilestone{{ID: "1"}, {ID: "2"}}}
	b := domain.Project{ID: project, Milestones: []domain.ProjectMilestone{{ID: "2"}, {ID: "1"}}}
	tx := milestoneRowsTx(t, f)
	// Both moved records are missing before backfill. A position-only
	// UPDATE would silently lose them.
	if err := f.writeProjectMilestoneRows(ctx, tx, workspace, &a, &b); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	assertMilestoneRows(t, f, b)
	head := scaleHead(t, f)
	for _, bad := range []domain.ProjectMilestone{
		{ID: "added"}, {ID: "other", ProjectID: "wrong"}, {}, {ID: "a\x00"}, {ID: "\xff"}, {ID: strings.Repeat("x", 192)},
	} {
		tx = milestoneRowsTx(t, f)
		next := domain.Project{ID: project, Milestones: []domain.ProjectMilestone{{ID: "added"}, bad}}
		// Keep the staged parent valid JSONB even when the child contains
		// NUL. Pass the original, invalid input to the milestone writer.
		parent := next
		parent.Milestones = next.Milestones[:1]
		journalScalePut(t, tx, workspace, "projects", project, parent)
		if err := f.writeProjectMilestoneRows(ctx, tx, workspace, &b, &next); !errors.Is(err, errProjectMilestoneRow) {
			t.Fatalf("invalid input: %v", err)
		}
		if err := tx.Commit(); !errors.Is(err, errProjectMilestoneRow) {
			t.Fatalf("should reject commit: %v", err)
		}
	}
	if head != scaleHead(t, f) {
		t.Fatal("journal advanced after rollback")
	}
	for _, key := range []RecordKey{{Kind: "projects", ID: project}, projectMilestoneKey(project, "added")} {
		if version, _, err := f.RecordVersion(ctx, workspace, key); err != nil || version != "" {
			t.Fatalf("rolled back key has version %q: %v", version, err)
		}
	}
	assertMilestoneRows(t, f, b)
}

func TestProjectMilestoneRowsWork(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, workspace := t.Context(), f.data.Workspace.URLKey
	var baseline int
	for _, count := range []int{0, 1000} {
		a := domain.Project{ID: "p", Comments: make([]domain.Comment, count), Milestones: []domain.ProjectMilestone{
			{ID: "one", Description: strings.Repeat("x", count)},
		}}
		b := domain.Project{ID: a.ID, Summary: "new", Milestones: slices.Clone(a.Milestones)}
		tx := milestoneRowsTx(t, f)
		statements := 0
		probe := WithSQLStatementObserver(ctx, func(string) { statements++ })
		if err := f.writeProjectMilestoneRows(probe, tx, workspace, &a, &b); err != nil {
			t.Fatal(err)
		}
		if statements != 0 || tx.writtenBytes != 0 {
			t.Fatalf("summary touched milestones: %d statements, %d bytes", statements, tx.writtenBytes)
		}
		b.Milestones = append(b.Milestones, domain.ProjectMilestone{ID: "new"})
		if err := f.writeProjectMilestoneRows(ctx, tx, workspace, &a, &b); err != nil {
			t.Fatal(err)
		}
		if count == 0 {
			baseline = tx.writtenBytes
		}
		if tx.writtenBytes == 0 || tx.writtenBytes != baseline {
			t.Fatalf("append writes grew with history: %d vs %d", tx.writtenBytes, baseline)
		}
		if err := tx.Rollback(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestProjectMilestoneRowsKeyBoundary(t *testing.T) {
	if projectMilestoneKey("a:", "b") == projectMilestoneKey("a", ":b") {
		t.Fatal("ambiguous parent boundary")
	}
	for n, want := range map[int]int{187: 191, 188: 130} {
		key := projectMilestoneKey("p", strings.Repeat("x", n))
		if len(key.ID) != want || !validMetadataKey(key) {
			t.Fatalf("invalid key size for %d: %d", n, len(key.ID))
		}
	}
}
