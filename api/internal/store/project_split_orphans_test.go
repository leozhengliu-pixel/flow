package store

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

func TestProjectSplitOrphansPages(t *testing.T) {
	a := domain.Project{ID: "A", Comments: []domain.Comment{{ID: "B"}, {ID: "a"}}, DescriptionRevisions: []domain.ProjectDescriptionRevision{{ID: "r", ProjectID: "A"}}, Milestones: []domain.ProjectMilestone{{ID: "m"}}}
	b := domain.Project{ID: "中", Comments: []domain.Comment{{ID: "a"}}, DescriptionRevisions: []domain.ProjectDescriptionRevision{{ID: "r"}}, Milestones: []domain.ProjectMilestone{{ID: strings.Repeat("x", 191)}}}
	f := verifiedProjectFixture(t, a, b)
	ctx, w := t.Context(), f.data.Workspace
	head := scaleHead(t, f)
	var cursor projectOrphanCursor
	var got []string
	probe := WithSQLStatementObserver(ctx, func(q string) {
		if strings.Contains(q, "FOR UPDATE") || strings.Contains(q, "FOR SHARE") || strings.HasPrefix(q, "UPDATE ") || strings.HasPrefix(q, "INSERT ") || strings.HasPrefix(q, "DELETE ") {
			t.Fatal("non-read operation")
		}
	})
	pages := 0
	for ; cursor.source != projectOrphanEnd; pages++ {
		if pages >= 13 {
			t.Fatal("scan did not terminate")
		}
		next, err := f.checkProjectSplitOrphans(probe, w.URLKey, w.ID, cursor, 1)
		if err != nil {
			t.Fatal(err)
		}
		if next == cursor || next.start != next.head || next.generation == "" {
			t.Fatalf("no stable progress %+v", next)
		}
		if next.key != "" {
			got = append(got, next.parent+"/"+next.key)
		}
		cursor = next
	}
	expected := []string{"A/B", "A/a", "中/a", "A/r", "中/r", "/" + projectMilestoneKey("A", "m").ID, "/" + projectMilestoneKey("中", b.Milestones[0].ID).ID, "A/" + projectProgressRowID("A"), "中/" + projectProgressRowID("中")}
	if pages != 13 || strings.Join(got, "|") != strings.Join(expected, "|") || head != scaleHead(t, f) {
		t.Fatalf("wrong physical scan %v", got)
	}
	if _, err := f.checkProjectSplitOrphans(ctx, w.URLKey, w.ID, cursor, 1); !errors.Is(err, ErrMetadataRecordQuery) {
		t.Fatalf("resumed terminal cursor: %v", err)
	}
}

func TestProjectSplitOrphansAcrossPages(t *testing.T) {
	p := domain.Project{ID: "p", Comments: []domain.Comment{{ID: "b"}, {ID: "c"}}}
	f := verifiedProjectFixture(t, p)
	ctx, w := t.Context(), f.data.Workspace
	first, err := f.checkProjectSplitOrphans(ctx, w.URLKey, w.ID, projectOrphanCursor{}, 1)
	if err != nil || first.key != "b" {
		t.Fatalf("first %+v err=%v", first, err)
	}
	// Insert a physical orphan *behind* the cursor. The second short
	// snapshot can only flag journal advancement for reconciliation.
	tx := projectSplitTx(t, f)
	orphan := domain.Project{ID: "a", Comments: []domain.Comment{{ID: "hidden"}}}
	if err := f.writeProjectChildRows(ctx, tx, w.URLKey, nil, &orphan); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	second, err := f.checkProjectSplitOrphans(ctx, w.URLKey, w.ID, first, 1)
	if err != nil || second.key != "c" || second.start != first.start || second.head <= first.head {
		t.Fatalf("journal movement not retained %+v err=%v", second, err)
	}
	if next, err := f.checkProjectSplitOrphans(ctx, w.URLKey, w.ID, projectOrphanCursor{}, 2); !errors.Is(err, errProjectSplitMismatch) || next != (projectOrphanCursor{}) {
		t.Fatalf("orphan accepted %+v err=%v", next, err)
	}
	invalid := first
	invalid.generation += "-other"
	if _, err := f.checkProjectSplitOrphans(ctx, w.URLKey, w.ID, invalid, 1); !errors.Is(err, ErrRecordJournalCoverage) {
		t.Fatalf("changed journal generation: %v", err)
	}
	invalid = second
	invalid.head++
	if _, err := f.checkProjectSplitOrphans(ctx, w.URLKey, w.ID, invalid, 1); !errors.Is(err, ErrRecordJournalCoverage) {
		t.Fatalf("head regressed: %v", err)
	}
	if _, err := f.checkProjectSplitOrphans(ctx, w.URLKey, w.ID+"x", second, 1); !errors.Is(err, ErrMetadataRecordQuery) {
		t.Fatalf("transferred cursor: %v", err)
	}
	if _, err := f.checkProjectSplitOrphans(ctx, w.URLKey, w.ID, projectOrphanCursor{}, MetadataRecordBatchMaxKeys+1); !errors.Is(err, ErrMetadataRecordQuery) {
		t.Fatalf("oversized page: %v", err)
	}
	stopped, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := f.checkProjectSplitOrphans(stopped, w.URLKey, w.ID, second, 1); !errors.Is(err, context.Canceled) {
		t.Fatalf("ignored cancellation: %v", err)
	}
	tx = projectSplitTx(t, f)
	if err := tx.advanceProjectSplitState(ctx, w.ID, projectSplitState{projectSplitBackfill, p.ID}, projectSplitState{phase: projectSplitReadRows}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := f.checkProjectSplitOrphans(ctx, w.URLKey, w.ID, second, 1); !errors.Is(err, ErrConcurrentWrite) {
		t.Fatalf("crossed phase: %v", err)
	}
}

func TestProjectSplitOrphansMilestoneOwnership(t *testing.T) {
	p := domain.Project{ID: "live", Milestones: []domain.ProjectMilestone{{ID: strings.Repeat("m", 191)}}}
	f := verifiedProjectFixture(t, p)
	ctx, w := t.Context(), f.data.Workspace
	var cursor projectOrphanCursor
	for cursor.source != projectOrphanMilestones {
		next, err := f.checkProjectSplitOrphans(ctx, w.URLKey, w.ID, cursor, 1)
		if err != nil {
			t.Fatal(err)
		}
		cursor = next
	}
	m := p.Milestones[0]
	key := projectMilestoneKey(p.ID, m.ID)
	tx := projectSplitTx(t, f)
	journalScalePut(t, tx, w.URLKey, key.Kind, key.ID, projectMilestoneRow{"wrong", m})
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := f.checkProjectSplitOrphans(ctx, w.URLKey, w.ID, cursor, 1); !errors.Is(err, errProjectSplitMismatch) {
		t.Fatalf("wrong digest owner: %v", err)
	}
	tx = projectSplitTx(t, f)
	journalScalePut(t, tx, w.URLKey, key.Kind, key.ID, projectMilestoneRow{p.ID, m})
	if _, err := tx.ExecContext(ctx, "DELETE FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND record_key=?", w.URLKey, p.ID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := f.checkProjectSplitOrphans(ctx, w.URLKey, w.ID, cursor, 1); !errors.Is(err, errProjectSplitMismatch) {
		t.Fatalf("no live parent: %v", err)
	}
}

func TestProjectSplitOrphansPhysicalIdentity(t *testing.T) {
	if journalScaleDatabaseConfig(t).Driver != "sqlite" {
		t.Skip("SQLite storage classes")
	}
	p := domain.Project{ID: "p", Comments: []domain.Comment{{ID: "a"}, {ID: "b"}}}
	f := verifiedProjectFixture(t, p)
	ctx, w := t.Context(), f.data.Workspace
	first, err := f.checkProjectSplitOrphans(ctx, w.URLKey, w.ID, projectOrphanCursor{}, 1)
	if err != nil || first.key != "a" {
		t.Fatalf("first %+v err=%v", first, err)
	}
	if _, err := f.db.ExecContext(ctx, "UPDATE workspace_content_records SET resource_id=CAST(resource_id AS BLOB) WHERE workspace_key=? AND kind=? AND id=?", w.URLKey, projectCommentKind, "b"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.checkProjectSplitOrphans(ctx, w.URLKey, w.ID, first, 1); !errors.Is(err, errProjectSplitMismatch) {
		t.Fatalf("blob skipped: %v", err)
	}
}

func TestProjectSplitOrphansPrefixes(t *testing.T) {
	id := strings.Repeat("<", 191)
	m := domain.ProjectMilestone{ID: id, ProjectID: id, Description: strings.Repeat("x", 4096)}
	body, err := json.Marshal(projectMilestoneRow{id, m})
	if err != nil {
		t.Fatal(err)
	}
	key := projectMilestoneKey(id, id)
	if got, err := projectOrphanOwner(key.Kind, "", key.ID, body[:projectOrphanPrefixBytes]); err != nil || got != id {
		t.Fatalf("maximally escaped milestone: %v", err)
	}
	for _, tc := range []struct{ kind, parent, key, raw string }{
		{projectCommentKind, "p", "a", `{"id":"b"}`},
		{projectProgressKind, "p", "other", `{"id":"other","projectId":"p"}`},
		{projectProgressKind, "p", projectProgressRowID("p"), `{"id":"` + projectProgressRowID("p") + `","projectId":"other"}`},
		{projectProgressKind, "p", projectProgressRowID("p"), `{"id":"` + projectProgressRowID("p") + `","projectId":""}`},
		{projectRevisionKind, "p", "r", `{"id":"r","projectId":"other"}`},
		{projectMilestoneField, "", projectMilestoneKey("p", "m").ID, `{"milestoneProjectId":"p","id":"m","projectId":"other"}`},
		{projectMilestoneField, "", "malformed", `{"milestoneProjectId":"p","id":"m","projectId":"p"}`},
	} {
		if _, err := projectOrphanOwner(tc.kind, tc.parent, tc.key, []byte(tc.raw)); !errors.Is(err, errProjectSplitMismatch) {
			t.Fatalf("accepted %s: %v", tc.kind, err)
		}
	}
}
