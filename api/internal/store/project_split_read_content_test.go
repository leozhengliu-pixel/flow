package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

func TestProjectSplitReadContent(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, workspace := t.Context(), f.data.Workspace.URLKey
	other, err := f.CreateWorkspace(ContextWithActor(ctx, f.data.Viewer), "Other", idgen.New("s3-read-"), "us")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := f.DeleteWorkspace(context.Background(), other.Workspace.URLKey); err != nil {
			t.Error(err)
		}
	})
	project := domain.Project{ID: strings.Repeat("x", 188) + "中"}
	root := "z"
	stamp := time.Unix(25, 25).UTC()
	project.Comments = []domain.Comment{
		{ID: root, CreatedAt: stamp, BodyData: map[string]any{"n": json.Number("9007199254740993")}, User: domain.User{ID: "actor"}},
		{ID: "a", ParentID: &root, CreatedAt: stamp.Add(-time.Hour), Body: "reply", Reactions: map[string][]string{"ok": {"actor"}}},
	}
	project.DescriptionRevisions = []domain.ProjectDescriptionRevision{
		{ID: "a", ProjectID: project.ID, CreatedAt: stamp, Description: "new", Author: domain.User{ID: "actor"}},
		{ID: root, CreatedAt: stamp.Add(time.Hour), Description: "old"},
	}
	for i := 0; i < MetadataRecordBatchMaxKeys; i++ {
		id := fmt.Sprintf("m%02d", i)
		project.Comments = append(project.Comments, domain.Comment{ID: id, CreatedAt: stamp})
		project.DescriptionRevisions = append(project.DescriptionRevisions, domain.ProjectDescriptionRevision{ID: id, CreatedAt: stamp})
	}
	// Uncommitted rows must be observed on this very connection. Duplicate
	// suffixes are legal across workspaces, projects and content kinds.
	tx := projectChildTx(t, f)
	defer tx.Rollback()
	for _, pair := range []struct {
		workspace string
		p         domain.Project
	}{
		{workspace, project},
		{other.Workspace.URLKey, domain.Project{ID: project.ID, Comments: []domain.Comment{{ID: root, Body: "other workspace"}}}},
		{workspace, domain.Project{ID: "other", Comments: []domain.Comment{{ID: root, Body: "other project"}}}},
	} {
		if err := f.writeProjectChildRows(ctx, tx, pair.workspace, nil, &pair.p); err != nil {
			t.Fatal(err)
		}
	}
	if err := writeContentRecord(ctx, tx, workspace, "comment", project.ID, domain.Comment{ID: root, Body: "issue"}); err != nil {
		t.Fatal(err)
	}
	view := scaleResidentProbe(f.SQLiteStore)
	read := &ResourceRead{store: view}
	defer read.Close()
	statements := 0
	observed := WithSQLStatementObserver(ctx, func(q string) {
		statements++
		if !strings.HasPrefix(q, "SELECT ") || !strings.Contains(q, " FROM workspace_content_records WHERE ") || strings.Contains(q, "FOR UPDATE") || strings.Contains(q, "FOR SHARE") {
			t.Errorf("unexpected query %s", q)
		}
	})
	shape := projectSplitContentShape{comments: len(project.Comments), revisions: len(project.DescriptionRevisions)}
	c, r, err := read.readProjectSplitContent(observed, tx, workspace, project.ID, shape)
	if err != nil {
		t.Fatal(err)
	}
	if statements != 6 {
		t.Fatalf("expected one header and two body queries per kind, got %d", statements)
	}
	got, err := json.Marshal(domain.Project{ID: project.ID, Comments: c, DescriptionRevisions: r})
	if err != nil {
		t.Fatal(err)
	}
	want, err := json.Marshal(project)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("project content changed: %v", err)
	}
	if view.metadataResidency.work.used == 0 {
		t.Fatal("missing retained output allowance")
	}
	read.Close()
	if view.metadataResidency.work.used != 0 {
		t.Fatal("leaked output allowance")
	}
}

func TestProjectSplitReadContentShape(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, w := t.Context(), f.data.Workspace.URLKey
	tx := projectChildTx(t, f)
	defer tx.Rollback()
	read := &ResourceRead{store: scaleResidentProbe(f.SQLiteStore)}
	defer read.Close()
	for _, cn := range []bool{true, false} {
		for _, rn := range []bool{true, false} {
			shape := projectSplitContentShape{commentsNil: cn, revisionsNil: rn}
			comments, revisions, err := read.readProjectSplitContent(ctx, tx, w, "empty", shape)
			if err != nil || (comments == nil) != cn || (revisions == nil) != rn || len(comments)+len(revisions) != 0 {
				t.Fatalf("wrong empty shape %+v: %v", shape, err)
			}
		}
	}
	for _, shape := range []projectSplitContentShape{{comments: -1}, {comments: 1, commentsNil: true}, {revisions: 1, revisionsNil: true}, {comments: metadataWorkBytes()}, {comments: 1}, {revisions: 1}} {
		if c, r, err := read.readProjectSplitContent(ctx, tx, w, "empty", shape); err == nil || c != nil || r != nil {
			t.Fatalf("accepted invalid shape %+v", shape)
		}
	}
	for _, snap := range []workspaceRead{{database: f.db, workspace: "other", reader: tx}, {database: f.db, workspace: w}} {
		scoped := context.WithValue(ctx, workspaceReadKey{}, snap)
		if _, _, err := read.readProjectSplitContent(scoped, tx, w, "empty", projectSplitContentShape{}); !errors.Is(err, ErrResourceAccessChanged) {
			t.Fatalf("accepted wrong snapshot: %v", err)
		}
	}
}

func TestProjectSplitReadContentCorruption(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, w := t.Context(), f.data.Workspace.URLKey
	p := domain.Project{ID: "p", Comments: []domain.Comment{{ID: "one"}, {ID: "two"}}, DescriptionRevisions: []domain.ProjectDescriptionRevision{{ID: "r", ProjectID: "p"}}}
	shape := projectSplitContentShape{comments: 2, revisions: 1}
	view := scaleResidentProbe(f.SQLiteStore)
	for _, tc := range []struct {
		name, kind, id, column string
		value                  any
	}{
		{"owner", projectCommentKind, "one", "owner_id", "wrong"},
		{"parent", projectCommentKind, "two", "parent_id", "one"},
		{"created", projectCommentKind, "one", "created_at", "wrong"},
		{"status", projectCommentKind, "one", "status", " "},
		{"version", projectCommentKind, "one", "record_version", 2},
		{"dangling", projectCommentKind, "two", "data", projectCommentRow{p.Comments[1], "absent"}},
		{"fork", projectCommentKind, "two", "data", projectCommentRow{p.Comments[1], ""}},
		{"cycle", projectCommentKind, "one", "data", projectCommentRow{p.Comments[0], "two"}},
		{"id", projectCommentKind, "one", "data", projectCommentRow{domain.Comment{ID: "wrong"}, ""}},
		{"wrong project", projectRevisionKind, "r", "data", projectRevisionRow{domain.ProjectDescriptionRevision{ID: "r", ProjectID: "other"}, ""}},
		{"revision owner", projectRevisionKind, "r", "owner_id", "wrong"},
		{"duplicate", projectRevisionKind, "r", "data", []byte(`{"id":"r","id":"r"}`)},
		{"unknown", projectRevisionKind, "r", "data", []byte(`{"id":"r","extra":true}`)},
		{"absent tail", projectCommentKind, "two", "", nil},
		{"extra", projectCommentKind, "", "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tx := projectChildTx(t, f)
			defer tx.Rollback()
			if err := f.writeProjectChildRows(ctx, tx, w, nil, &p); err != nil {
				t.Fatal(err)
			}
			where, args := projectChildRowFilter(tx.dialect, w, tc.kind, p.ID, []string{tc.id})
			switch {
			case tc.id == "":
				if err := writeContentRecord(ctx, tx, w, tc.kind, p.ID, projectCommentRow{domain.Comment{ID: "extra"}, "two"}); err != nil {
					t.Fatal(err)
				}
			case tc.column == "":
				if _, err := tx.ExecContext(ctx, "DELETE FROM workspace_content_records WHERE "+where, args...); err != nil {
					t.Fatal(err)
				}
			default:
				value := tc.value
				switch value.(type) {
				case projectCommentRow, projectRevisionRow:
					raw, err := json.Marshal(value)
					if err != nil {
						t.Fatal(err)
					}
					value = raw
				}
				result, err := tx.ExecContext(ctx, "UPDATE workspace_content_records SET "+tc.column+"=? WHERE "+where, append([]any{value}, args...)...)
				if err != nil {
					t.Fatal(err)
				}
				if n, err := result.RowsAffected(); err != nil || n != 1 {
					t.Fatalf("corruption missed: %d %v", n, err)
				}
			}
			read := &ResourceRead{store: view}
			defer read.Close()
			c, r, err := read.readProjectSplitContent(ctx, tx, w, p.ID, shape)
			if !errors.Is(err, errProjectChildRows) || c != nil || r != nil || view.metadataResidency.work.used != 0 {
				t.Fatalf("expected atomic refusal, got %v", err)
			}
		})
	}
}

func TestProjectSplitReadContentCancellation(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, w := t.Context(), f.data.Workspace.URLKey
	p := domain.Project{ID: "cancel", Comments: []domain.Comment{{ID: "one"}}, DescriptionRevisions: []domain.ProjectDescriptionRevision{{ID: "r"}}}
	view := scaleResidentProbe(f.SQLiteStore)
	tx := projectChildTx(t, f)
	defer tx.Rollback()
	if err := f.writeProjectChildRows(ctx, tx, w, nil, &p); err != nil {
		t.Fatal(err)
	}
	read := &ResourceRead{store: view}
	defer read.Close()
	shape := projectSplitContentShape{comments: 1, revisions: 1}
	limit := view.metadataResidency.work.limit
	view.metadataResidency.work.limit = 1
	queries := 0
	counted := WithSQLStatementObserver(ctx, func(string) { queries++ })
	_, _, err := read.readProjectSplitContent(counted, tx, w, p.ID, shape)
	view.metadataResidency.work.limit = limit
	if !errors.Is(err, ErrMetadataWorkBudget) || queries != 0 || view.metadataResidency.work.used != 0 {
		t.Fatalf("queried before admission: %d %v", queries, err)
	}
	stopped, cancel := context.WithCancel(ctx)
	defer cancel()
	observed := WithSQLStatementObserver(stopped, func(string) {
		queries++
		if queries == 3 {
			cancel()
		}
	})
	c, r, err := read.readProjectSplitContent(observed, tx, w, p.ID, shape)
	if err == nil || stopped.Err() == nil || c != nil || r != nil || view.metadataResidency.work.used != 0 {
		t.Fatalf("canceled read returned partial values or leaked work: %v", err)
	}
}

func TestProjectSplitReadContentSnapshot(t *testing.T) {
	project := func(value string) domain.Project {
		return domain.Project{ID: "p", Comments: []domain.Comment{{ID: "c", Body: value}}, DescriptionRevisions: []domain.ProjectDescriptionRevision{{ID: "r", Description: value}}}
	}
	old, next := project("old"), project("new")
	f := verifiedProjectFixture(t, old)
	ctx, w := t.Context(), f.data.Workspace.URLKey
	changed := false
	during := WithSQLStatementObserver(ctx, func(q string) {
		if changed || !strings.HasPrefix(q, "SELECT id,created_at,owner_id,parent_id,data ") {
			return
		}
		// Equal sizes defeat a length-only check. Both the current body
		// and the following revision headers must use the prior snapshot.
		changed = true
		writer := projectSplitTx(t, f)
		journalScalePut(t, writer, w, "projects", next.ID, next)
		if err := f.writeProjectChildRows(ctx, writer, w, &old, &next); err != nil {
			t.Fatal(err)
		}
		if err := writer.Commit(); err != nil {
			t.Fatal(err)
		}
	})
	check := func(scoped context.Context, want string) {
		t.Helper()
		tx, err := f.db.BeginTx(ctx, metadataReadOptions(f.dialect))
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		owner := &ResourceRead{store: f.SQLiteStore}
		defer owner.Close()
		scoped = context.WithValue(scoped, workspaceReadKey{}, workspaceRead{database: f.db, workspace: w, reader: tx})
		c, r, err := owner.readProjectSplitContent(scoped, tx, w, old.ID, projectSplitContentShape{comments: 1, revisions: 1})
		if err != nil || len(c) != 1 || len(r) != 1 || c[0].Body != want || r[0].Description != want {
			t.Fatalf("mixed project snapshots: %v", err)
		}
	}
	check(during, "old")
	if !changed {
		t.Fatal("peer update was not reached")
	}
	check(ctx, "new")
}

func TestProjectSplitReadContentLargeRevision(t *testing.T) {
	// Backfill accepts a parent item exactly at the batch byte bound.
	// The stored body also includes a predecessor property.
	r := domain.ProjectDescriptionRevision{ID: "r"}
	raw, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	r.Description = strings.Repeat("x", projectSplitBatchBytes-len(raw))
	p := domain.Project{ID: "large", DescriptionRevisions: []domain.ProjectDescriptionRevision{r}}
	f := journalScaleDatabase(t)
	ctx, w := t.Context(), f.data.Workspace.URLKey
	tx := projectChildTx(t, f)
	defer tx.Rollback()
	if err := f.writeProjectChildRows(ctx, tx, w, nil, &p); err != nil {
		t.Fatal(err)
	}
	view := scaleResidentProbe(f.SQLiteStore)
	owner := &ResourceRead{store: view}
	defer owner.Close()
	_, revisions, err := owner.readProjectSplitContent(ctx, tx, w, p.ID, projectSplitContentShape{revisions: 1})
	if err != nil || len(revisions) != 1 || revisions[0].Description != r.Description {
		t.Fatalf("wrapped revision rejected: %v", err)
	}
	owner.Close()
	if view.metadataResidency.work.used != 0 {
		t.Fatal("leaked work for large revision")
	}
}
