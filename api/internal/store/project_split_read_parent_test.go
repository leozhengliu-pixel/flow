package store

import (
	"context"
	"database/sql"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

func TestProjectSplitReadParent(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, w := t.Context(), f.data.Workspace.URLKey
	other, err := f.CreateWorkspace(ContextWithActor(ctx, f.data.Viewer), "Other", idgen.New("s3-parent-"), "us")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := f.DeleteWorkspace(context.Background(), other.Workspace.URLKey); err != nil {
			t.Error(err)
		}
	})
	history := []domain.ProjectProgressHistoryPoint{{Date: time.Unix(12, 0).UTC(), Value: 1}}
	p := domain.Project{ID: strings.Repeat("x", 188) + "中", Name: "名字", Summary: "null", Description: "保留完整的父描述", Position: 2.75, Progress: 0.5,
		TeamIDs: []string{"visible"}, Lead: &domain.User{ID: "lead"}, Creator: &domain.User{ID: "creator"}, Resources: []domain.ProjectResource{{ID: "resource", PinnedTeamIDs: []string{"team"}}},
		Comments: []domain.Comment{{ID: "a", Body: "first"}, {ID: "b", Body: "second"}}, DescriptionRevisions: []domain.ProjectDescriptionRevision{{ID: "r", Description: "old"}},
		Milestones:      []domain.ProjectMilestone{{ID: "m1"}, {ID: "m2"}, {ID: "m3"}},
		ProgressHistory: history, ScopeHistory: history, IssueCountHistory: history, CompletedScopeHistory: history, InProgressScopeHistory: history, ProgressHistoryCompact: true}
	tx := projectSplitTx(t, f)
	defer tx.Rollback()
	// Uncommitted rows, including a second workspace with the same project ID,
	// must be visible only through the supplied transaction and workspace.
	journalScalePut(t, tx, w, "projects", p.ID, p)
	journalScalePut(t, tx, other.Workspace.URLKey, "projects", p.ID, domain.Project{ID: p.ID, Name: "different"})
	scoped := context.WithValue(ctx, workspaceReadKey{}, workspaceRead{database: f.db, workspace: w, reader: tx})
	view := scaleResidentProbe(f.SQLiteStore)
	reference := &ResourceRead{store: view}
	defer reference.Close()
	want, err := reference.projectDetailRecord(scoped, w, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	reference.Close()
	want.Comments, want.DescriptionRevisions, want.Milestones = nil, nil, nil
	read := &ResourceRead{store: view}
	defer read.Close()
	statements := 0
	observed := WithSQLStatementObserver(scoped, func(query string) {
		statements++
		if !strings.HasPrefix(query, "SELECT ") || !strings.Contains(query, "FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND record_key=") || strings.Contains(query, "FOR UPDATE") || strings.Contains(query, "FOR SHARE") {
			t.Errorf("unexpected parent query %s", query)
		}
	})
	got, shape, err := read.readProjectSplitParent(observed, tx, w, p.ID)
	if err != nil || !reflect.DeepEqual(got, want) || got.Name != p.Name || got.Summary != p.Summary || got.ProgressHistoryCompact || got.ProgressHistory != nil || got.ScopeHistory != nil || got.IssueCountHistory != nil || got.CompletedScopeHistory != nil || got.InProgressScopeHistory != nil {
		t.Fatalf("parent differs from the original detail projection: %v", err)
	}
	if statements != 2 || shape != (projectSplitParentShape{projectSplitContentShape: projectSplitContentShape{comments: 2, revisions: 1}, milestones: 3}) {
		t.Fatalf("unexpected shape %+v in %d queries", shape, statements)
	}
	if view.metadataResidency.work.used == 0 {
		t.Fatal("unaccounted output")
	}
	read.Close()
	if view.metadataResidency.work.used != 0 {
		t.Fatal("leaked parent allowance")
	}
}

func TestProjectSplitReadParentShape(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, w := t.Context(), f.data.Workspace.URLKey
	tx := projectSplitTx(t, f)
	defer tx.Rollback()
	for mask := 0; mask < 8; mask++ {
		p := domain.Project{ID: "p"}
		if mask&1 != 0 {
			p.Comments = []domain.Comment{}
		}
		if mask&2 != 0 {
			p.DescriptionRevisions = []domain.ProjectDescriptionRevision{}
		}
		if mask&4 != 0 {
			p.Milestones = []domain.ProjectMilestone{}
		}
		journalScalePut(t, tx, w, "projects", p.ID, p)
		read := &ResourceRead{store: f.SQLiteStore}
		got, shape, err := read.readProjectSplitParent(ctx, tx, w, p.ID)
		read.Close()
		want := projectSplitParentShape{projectSplitContentShape: projectSplitContentShape{commentsNil: p.Comments == nil, revisionsNil: p.DescriptionRevisions == nil}, milestonesNil: p.Milestones == nil}
		if err != nil || shape != want || got.Comments != nil || got.DescriptionRevisions != nil || got.Milestones != nil {
			t.Fatalf("mask %d: shape %+v, error %v", mask, shape, err)
		}
	}
}

func TestProjectSplitReadParentInvalid(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, w := t.Context(), f.data.Workspace.URLKey
	tx := projectSplitTx(t, f)
	defer tx.Rollback()
	view := scaleResidentProbe(f.SQLiteStore)
	read := &ResourceRead{store: view}
	defer read.Close()
	check := func(ctx context.Context, key string, want error) {
		t.Helper()
		got, shape, err := read.readProjectSplitParent(ctx, tx, w, key)
		if !errors.Is(err, want) || !reflect.DeepEqual(got, domain.Project{}) || shape != (projectSplitParentShape{}) || view.metadataResidency.work.used != 0 {
			t.Fatalf("rejected parent: got %v, want %v, retained %d", err, want, view.metadataResidency.work.used)
		}
	}
	check(ctx, "missing-project", sql.ErrNoRows)
	check(ctx, "a\x00", ErrMetadataRecordQuery)
	check(ctx, "", ErrMetadataRecordQuery)
	for _, name := range []string{"comments", "descriptionRevisions", "milestones", "missing", "key", "omitted", "alias"} {
		row := map[string]any{"id": "a", "comments": nil, "descriptionRevisions": nil, "milestones": nil}
		switch name {
		case "missing":
			delete(row, "comments")
		case "key":
			row["id"] = "b"
		case "omitted":
			row["descriptionOmitted"] = true
		case "alias":
			row["COMMENTS"] = []any{}
		default:
			row[name] = "null"
		}
		journalScalePut(t, tx, w, "projects", "a", row)
		check(ctx, "a", errProjectChildRows)
	}
	journalScalePut(t, tx, w, "projects", "a", domain.Project{ID: "a"})
	for _, snap := range []workspaceRead{{database: f.db, reader: tx, workspace: "other"}, {database: f.db, workspace: w}} {
		check(context.WithValue(ctx, workspaceReadKey{}, snap), "a", ErrResourceAccessChanged)
	}
	stopped, cancel := context.WithCancel(ctx)
	defer cancel()
	queries := 0
	check(WithSQLStatementObserver(stopped, func(string) {
		queries++
		if queries == 2 {
			cancel()
		}
	}), "a", context.Canceled)
	if queries != 2 {
		t.Fatal("cancellation did not reach the body read")
	}
}

func TestProjectSplitReadParentBound(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, w := t.Context(), f.data.Workspace.URLKey
	tx := projectSplitTx(t, f)
	defer tx.Rollback()
	view := scaleResidentProbe(f.SQLiteStore)
	view.metadataResidency.work.limit = 512 << 10
	charge := func(p domain.Project, wantError bool) int {
		t.Helper()
		journalScalePut(t, tx, w, "projects", p.ID, p)
		read := &ResourceRead{store: view}
		defer read.Close()
		statements := 0
		got, shape, err := read.readProjectSplitParent(WithSQLStatementObserver(ctx, func(string) { statements++ }), tx, w, p.ID)
		retained := view.metadataResidency.work.used
		if wantError {
			if !errors.Is(err, ErrMetadataWorkBudget) || statements != 1 || retained != 0 || got.ID != "" || shape != (projectSplitParentShape{}) {
				t.Fatalf("oversize parent: statements=%d work=%d err=%v", statements, retained, err)
			}
		} else if err != nil || got.ID != p.ID || shape.comments != len(p.Comments) || statements != 2 || retained == 0 {
			t.Fatalf("bounded parent: statements=%d work=%d err=%v", statements, retained, err)
		}
		return retained
	}
	p := domain.Project{ID: "bound"}
	small := charge(p, false)
	p.Comments = []domain.Comment{{ID: "big", Body: strings.Repeat("x", MetadataRecordPageMaxBytes)}}
	if large := charge(p, false); large != small {
		t.Fatalf("parent allowance changed with child content: %d -> %d", small, large)
	}
	p.Comments = nil
	p.Description = strings.Repeat("x", MetadataRecordPageMaxBytes)
	charge(p, true)
}

// A size check cannot catch a same-length update between the two point
// queries. The shape and the parent must come from the same snapshot.
func TestProjectSplitReadParentSnapshot(t *testing.T) {
	old := domain.Project{ID: "p", Name: "old", Comments: []domain.Comment{{ID: "a"}}}
	next := domain.Project{ID: "p", Name: "new", Comments: []domain.Comment{}}
	f := projectBackfillFixture(t, old)
	ctx, w := t.Context(), f.data.Workspace.URLKey
	calls := 0
	changed := WithSQLStatementObserver(ctx, func(query string) {
		calls++
		if calls != 2 {
			return
		}
		writer := projectSplitTx(t, f)
		journalScalePut(t, writer, w, "projects", next.ID, next)
		if err := writer.Commit(); err != nil {
			t.Fatal(err)
		}
	})
	check := func(scoped context.Context, want domain.Project) {
		t.Helper()
		tx, err := f.db.BeginTx(ctx, metadataReadOptions(f.dialect))
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		scoped = context.WithValue(scoped, workspaceReadKey{}, workspaceRead{database: f.db, workspace: w, reader: tx})
		read := &ResourceRead{store: f.SQLiteStore}
		defer read.Close()
		got, shape, err := read.readProjectSplitParent(scoped, tx, w, want.ID)
		if err != nil || got.Name != want.Name || shape.commentsNil || shape.comments != len(want.Comments) {
			t.Fatalf("unexpected parent or shape in %s snapshot: %+v, %v", want.Name, shape, err)
		}
	}
	check(changed, old)
	if calls != 2 {
		t.Fatalf("expected two point reads, got %d", calls)
	}
	check(ctx, next)
}
