package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

func verifiedProjectFixture(t *testing.T, projects ...domain.Project) scaleFixture {
	t.Helper()
	f := projectBackfillFixture(t, projects...)
	ctx, w := t.Context(), f.data.Workspace
	for _, p := range projects {
		page, err := f.backfillProjectSplit(ctx, w.URLKey, w.ID, 1)
		if err != nil || page.completed != 1 {
			t.Fatalf("backfill %+v err=%v", page, err)
		}
		if err := f.verifyProjectSplit(ctx, w.URLKey, w.ID, p.ID); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

func TestProjectSplitVerifyStaleParent(t *testing.T) {
	// A pre-dual-write replica may have changed only the parent. Presence
	// and cardinality still match. Compare every kind, including nested data.
	p := domain.Project{ID: "p", Comments: []domain.Comment{{ID: "a", Body: "old"}, {ID: "b", User: domain.User{ID: "owner"}}},
		DescriptionRevisions: []domain.ProjectDescriptionRevision{{ID: "a", Description: "old"}, {ID: "b"}},
		Milestones:           []domain.ProjectMilestone{{ID: "a", DescriptionRevisions: []domain.ProjectDescriptionRevision{{ID: "inner", Description: "old"}}}, {ID: "b", ProjectID: "p"}}}
	f := verifiedProjectFixture(t, p)
	ctx, w := t.Context(), f.data.Workspace
	for _, tc := range []struct {
		name, kind string
		change     func(*domain.Project)
	}{
		{"same comment ID", projectCommentKind, func(p *domain.Project) { p.Comments[0].Body = "new" }},
		{"swapped comments", projectCommentKind, func(p *domain.Project) { p.Comments[0], p.Comments[1] = p.Comments[1], p.Comments[0] }},
		{"different key", projectCommentKind, func(p *domain.Project) { p.Comments[0].ID = "other" }},
		{"same revision ID", projectRevisionKind, func(p *domain.Project) { p.DescriptionRevisions[0].Description = "new" }},
		{"revision order", projectRevisionKind, func(p *domain.Project) {
			p.DescriptionRevisions[0], p.DescriptionRevisions[1] = p.DescriptionRevisions[1], p.DescriptionRevisions[0]
		}},
		{"milestone revision", projectMilestoneField, func(p *domain.Project) { p.Milestones[0].DescriptionRevisions[0].Description = "new" }},
		{"milestone order", projectMilestoneField, func(p *domain.Project) { p.Milestones[0], p.Milestones[1] = p.Milestones[1], p.Milestones[0] }},
		{"empty comments", projectCommentKind, func(p *domain.Project) { p.Comments = []domain.Comment{} }},
		{"null revisions", projectRevisionKind, func(p *domain.Project) { p.DescriptionRevisions = nil }},
		{"empty milestones", projectMilestoneField, func(p *domain.Project) { p.Milestones = []domain.ProjectMilestone{} }},
		{"missing comment", projectCommentKind, func(p *domain.Project) { p.Comments = append(p.Comments, domain.Comment{ID: "not-stored"}) }},
		{"duplicate parent key", projectCommentKind, func(p *domain.Project) { p.Comments[1].ID = "a" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			next := p
			next.Comments = append([]domain.Comment(nil), p.Comments...)
			next.DescriptionRevisions = append([]domain.ProjectDescriptionRevision(nil), p.DescriptionRevisions...)
			next.Milestones = append([]domain.ProjectMilestone(nil), p.Milestones...)
			next.Milestones[0].DescriptionRevisions = append([]domain.ProjectDescriptionRevision(nil), p.Milestones[0].DescriptionRevisions...)
			tc.change(&next)
			tx := projectSplitTx(t, f)
			journalScalePut(t, tx, w.URLKey, "projects", p.ID, next)
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			head := scaleHead(t, f)
			if err := f.verifyProjectSplit(ctx, w.URLKey, w.ID, p.ID); !errors.Is(err, errProjectSplitMismatch) || !strings.Contains(err.Error(), tc.kind) {
				t.Fatalf("unverified change accepted: %v", err)
			}
			if head != scaleHead(t, f) {
				t.Fatal("verification wrote journal")
			}
		})
	}
}

func TestProjectSplitVerifyPhysicalRows(t *testing.T) {
	long := strings.Repeat("中", 63)
	p := domain.Project{ID: "a:%_ ", Comments: []domain.Comment{{ID: "a"}, {ID: "b", User: domain.User{ID: "owner"}}},
		DescriptionRevisions: []domain.ProjectDescriptionRevision{{ID: "r", Author: domain.User{ID: "writer"}}},
		Milestones:           []domain.ProjectMilestone{{ID: "m"}, {ID: long}}}
	other := domain.Project{ID: "b:%_ ", Comments: []domain.Comment{{ID: "a"}}, Milestones: []domain.ProjectMilestone{{ID: "m"}, {ID: long}}}
	f := verifiedProjectFixture(t, p, other)
	ctx, w := t.Context(), f.data.Workspace
	check := func(kind string) {
		t.Helper()
		if err := f.verifyProjectSplit(ctx, w.URLKey, w.ID, p.ID); !errors.Is(err, errProjectSplitMismatch) || !strings.Contains(err.Error(), kind) {
			t.Fatalf("inconsistent %s passed: %v", kind, err)
		}
		if err := f.verifyProjectSplit(ctx, w.URLKey, w.ID, other.ID); err != nil {
			t.Fatalf("unrelated project affected: %v", err)
		}
	}
	write := func(query string, args ...any) {
		t.Helper()
		tx := projectSplitTx(t, f)
		if _, err := tx.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	const ownerSQL = "UPDATE workspace_content_records SET owner_id=? WHERE workspace_key=? AND kind=? AND resource_id=? AND id=?"
	write(ownerSQL, "wrong", w.URLKey, projectRevisionKind, p.ID, "r")
	check(projectRevisionKind)
	write(ownerSQL, "writer", w.URLKey, projectRevisionKind, p.ID, "r")
	const orderSQL = "UPDATE workspace_metadata_records SET collection_order=? WHERE workspace_key=? AND field=? AND record_key=?"
	key := projectMilestoneKey(p.ID, long)
	write(orderSQL, 0, w.URLKey, key.Kind, key.ID)
	check(projectMilestoneField)
	write(orderSQL, 1, w.URLKey, key.Kind, key.ID)
	tx := projectSplitTx(t, f)
	journalScalePut(t, tx, w.URLKey, key.Kind, key.ID, projectMilestoneRow{other.ID, p.Milestones[1]})
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	check(projectMilestoneField)
	// Correct the ordinal alone. The digest still resolves to the wrong parent.
	write(orderSQL, 1, w.URLKey, key.Kind, key.ID)
	check(projectMilestoneField)
	tx = projectSplitTx(t, f)
	if err := f.writeProjectMilestoneRow(ctx, tx, w.URLKey, p.ID, &p.Milestones[1], 1); err == nil {
		t.Fatal("collision overwritten")
	}
	_ = tx.Rollback()
	parentKey := projectMilestoneKey(p.ID, "m")
	tx = projectSplitTx(t, f)
	journalScalePut(t, tx, w.URLKey, key.Kind, key.ID, projectMilestoneRow{p.ID, p.Milestones[1]})
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	write(orderSQL, 1, w.URLKey, key.Kind, key.ID)
	if err := f.verifyProjectSplit(ctx, w.URLKey, w.ID, p.ID); err != nil {
		t.Fatal(err)
	}
	write("DELETE FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND record_key=?", w.URLKey, parentKey.Kind, parentKey.ID)
	check(projectMilestoneField)
}

func TestProjectSplitVerifyBoundaries(t *testing.T) {
	p := domain.Project{ID: "large", Description: strings.Repeat("x", projectSplitBatchBytes)}
	for i := range MetadataRecordBatchMaxKeys + 1 {
		p.Comments = append(p.Comments, domain.Comment{ID: fmt.Sprint(i)})
	}
	f := projectBackfillFixture(t, p)
	ctx, w := t.Context(), f.data.Workspace
	if err := f.verifyProjectSplit(ctx, w.URLKey, w.ID, p.ID); !errors.Is(err, errProjectSplitMismatch) {
		t.Fatalf("missing child set accepted: %v", err)
	}
	if _, err := f.backfillLargeProjectSplit(ctx, w.URLKey, w.ID); err != nil {
		t.Fatal(err)
	}
	groups := 0
	probe := WithSQLStatementObserver(ctx, func(q string) {
		if strings.HasPrefix(q, "SELECT COUNT(*) FROM workspace_content_records WHERE") {
			groups++
		}
		if strings.Contains(q, "FOR UPDATE") || strings.Contains(q, "FOR SHARE") || strings.HasPrefix(q, "UPDATE ") || strings.HasPrefix(q, "INSERT ") || strings.HasPrefix(q, "DELETE ") {
			t.Error("read-only verification acquired a fence or wrote data")
		}
	})
	if err := f.verifyProjectSplit(probe, w.URLKey, w.ID, p.ID); err != nil || groups != 2 {
		t.Fatalf("verify groups=%d err=%v", groups, err)
	}
	if err := f.verifyProjectSplit(ctx, w.URLKey, w.ID+"x", p.ID); !errors.Is(err, ErrConcurrentWrite) {
		t.Fatalf("wrong workspace: %v", err)
	}
	if err := f.verifyProjectSplit(ctx, w.URLKey, w.ID, "missing"); err == nil {
		t.Fatal("missing parent accepted")
	}
	stopped, cancel := context.WithCancel(ctx)
	cancel()
	if err := f.verifyProjectSplit(stopped, w.URLKey, w.ID, p.ID); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation: %v", err)
	}
	tx := projectSplitTx(t, f)
	if err := tx.advanceProjectSplitState(ctx, w.ID, projectSplitState{projectSplitBackfill, p.ID}, projectSplitState{phase: projectSplitReadRows}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := f.verifyProjectSplit(ctx, w.URLKey, w.ID, p.ID); !errors.Is(err, ErrConcurrentWrite) {
		t.Fatalf("wrong phase: %v", err)
	}
}

func TestProjectSplitVerifySnapshot(t *testing.T) {
	if journalScaleDatabaseConfig(t).Driver == "sqlite" {
		t.Skip("requires independent database connections")
	}
	p := domain.Project{ID: "p", Comments: []domain.Comment{{ID: "a", Body: "old"}}}
	f := verifiedProjectFixture(t, p)
	ctx, w := t.Context(), f.data.Workspace
	changed := false
	probe := WithSQLStatementObserver(ctx, func(q string) {
		if changed || !strings.HasPrefix(q, "SELECT COUNT(*) FROM (SELECT 1 FROM workspace_content_records") {
			return
		}
		changed = true
		// Commit a matching parent and child after the verification has
		// copied its parent. Mixing the old and new snapshots would fail.
		next := domain.Project{ID: p.ID, Comments: []domain.Comment{{ID: "a", Body: "new"}}}
		tx := projectSplitTx(t, f)
		journalScalePut(t, tx, w.URLKey, "projects", p.ID, next)
		if err := f.writeProjectChildRows(ctx, tx, w.URLKey, &p, &next); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	})
	if err := f.verifyProjectSplit(probe, w.URLKey, w.ID, p.ID); err != nil || !changed {
		t.Fatalf("mixed snapshots, changed=%t err=%v", changed, err)
	}
	if err := f.verifyProjectSplit(ctx, w.URLKey, w.ID, p.ID); err != nil {
		t.Fatal(err)
	}
}
