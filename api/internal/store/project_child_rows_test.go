package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func projectChildTx(t *testing.T, f scaleFixture) *sqlTx {
	t.Helper()
	tx, err := f.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback() })
	return tx
}

func checkProjectChildRows(t *testing.T, f scaleFixture, want domain.Project) {
	t.Helper()
	got := want
	got.Comments, got.DescriptionRevisions = nil, nil
	if want.Comments != nil {
		got.Comments = []domain.Comment{}
	}
	if want.DescriptionRevisions != nil {
		got.DescriptionRevisions = []domain.ProjectDescriptionRevision{}
	}
	for _, kind := range []string{projectCommentKind, projectRevisionKind} {
		where, args := projectChildRowFilter(f.dialect, f.data.Workspace.URLKey, kind, want.ID, nil)
		rows, err := f.db.QueryContext(t.Context(), "SELECT id,owner_id,parent_id,data FROM workspace_content_records WHERE "+where+" ORDER BY id DESC", args...)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var ids, previous []string
		var comments []domain.Comment
		var revisions []domain.ProjectDescriptionRevision
		for rows.Next() {
			var id, owner, parent string
			var raw []byte
			if err := rows.Scan(&id, &owner, &parent, &raw); err != nil {
				t.Fatal(err)
			}
			ids = append(ids, id)
			if kind == projectCommentKind {
				var row projectCommentRow
				if err := json.Unmarshal(raw, &row); err != nil {
					t.Fatal(err)
				}
				if row.ID != id || owner != row.User.ID || row.ParentID == nil && parent != "" || row.ParentID != nil && parent != *row.ParentID {
					t.Fatal("wrong comment indexes")
				}
				previous = append(previous, row.PreviousID)
				comments = append(comments, row.Comment)
			} else {
				var row projectRevisionRow
				if err := json.Unmarshal(raw, &row); err != nil {
					t.Fatal(err)
				}
				if row.ID != id || owner != row.Author.ID || parent != "" {
					t.Fatal("wrong revision indexes")
				}
				previous = append(previous, row.PreviousID)
				revisions = append(revisions, row.ProjectDescriptionRevision)
			}
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		order, err := projectChildOrder(ids, previous, kind == projectRevisionKind)
		if err != nil {
			t.Fatal(err)
		}
		for _, i := range order {
			if kind == projectCommentKind {
				got.Comments = append(got.Comments, comments[i])
			} else {
				got.DescriptionRevisions = append(got.DescriptionRevisions, revisions[i])
			}
		}
	}
	a, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(a, b) {
		t.Fatal("project detail JSON changed")
	}
}

func TestProjectChildRowsDifferential(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, workspace := t.Context(), f.data.Workspace.URLKey
	root := "root"
	stamp := time.Unix(100, 0).UTC()
	before := domain.Project{ID: "project", Summary: "keep",
		Comments: []domain.Comment{
			{ID: "first", CreatedAt: stamp, User: domain.User{ID: "author"}},
			{ID: root, CreatedAt: stamp, AnchorID: "anchor"},
			{ID: "keep", CreatedAt: stamp.Add(-time.Hour), Reactions: map[string][]string{"star": {"user"}}},
			{ID: "reply", ParentID: &root, CreatedAt: stamp},
			{ID: "tail", CreatedAt: stamp, BodyData: map[string]any{"a": "b"}},
		},
		DescriptionRevisions: []domain.ProjectDescriptionRevision{
			{ID: "new", ProjectID: "project", Description: "最新", CreatedAt: stamp},
			{ID: "middle", ProjectID: "project", CreatedAt: stamp},
			{ID: root, ProjectID: "project", CreatedAt: stamp.Add(time.Hour), Author: domain.User{ID: "owner"}},
		}}
	other := domain.Project{ID: "other", Comments: []domain.Comment{{ID: root, Body: "unrelated"}}}
	tx := projectChildTx(t, f)
	for _, p := range []*domain.Project{&before, &other} {
		if err := f.writeProjectChildRows(ctx, tx, workspace, nil, p); err != nil {
			t.Fatal(err)
		}
	}
	if err := writeContentRecord(ctx, tx, workspace, "comment", before.ID, domain.Comment{ID: root, Body: "issue"}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	checkProjectChildRows(t, f, before)

	head := scaleHead(t, f)
	after := before
	after.Comments = []domain.Comment{before.Comments[0], before.Comments[2], before.Comments[4]}
	after.DescriptionRevisions = []domain.ProjectDescriptionRevision{before.DescriptionRevisions[0], before.DescriptionRevisions[2]}
	tx = projectChildTx(t, f)
	if err := f.writeProjectChildRows(ctx, tx, workspace, &before, &after); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	checkProjectChildRows(t, f, after)
	changes, err := f.ReadCommittedChanges(ctx, f.data.Workspace.ID, head, 100, 256<<10)
	if err != nil || len(changes.Transactions) != 1 {
		t.Fatalf("missing atomic child change: %v", err)
	}
	expected := map[[2]string]bool{
		{projectCommentKind, root}: true, {projectCommentKind, "reply"}: true,
		{projectCommentKind, "keep"}: false, {projectCommentKind, "tail"}: false,
		{projectRevisionKind, "middle"}: true, {projectRevisionKind, "new"}: false,
	}
	for _, d := range changes.Transactions[0].Records {
		var pair []string
		if err := json.Unmarshal([]byte(d.Key.ID), &pair); err != nil || len(pair) != 2 || pair[0] != before.ID {
			t.Fatalf("unexpected journal key %v", d.Key)
		}
		key := [2]string{d.Key.Kind, pair[1]}
		if deleted, ok := expected[key]; !ok || d.Deleted != deleted {
			t.Fatalf("unexpected delta %v", d)
		}
		delete(expected, key)
	}
	if len(expected) != 0 {
		t.Fatalf("missing deltas %v", expected)
	}

	edited := after
	edited.Comments = slices.Clone(after.Comments)
	edited.Comments[1].Reactions = map[string][]string{"star": {"user", "next"}}
	tx = projectChildTx(t, f)
	oldPart := domain.Project{ID: after.ID, Comments: after.Comments[1:2]}
	newPart := domain.Project{ID: edited.ID, Comments: edited.Comments[1:2]}
	if err := f.writeProjectChildSpan(ctx, tx, workspace, &oldPart, &newPart, "first", ""); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	checkProjectChildRows(t, f, edited)

	tx = projectChildTx(t, f)
	if err := f.writeProjectChildRows(ctx, tx, workspace, &edited, nil); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	checkProjectChildRows(t, f, domain.Project{ID: before.ID})
	checkProjectChildRows(t, f, other)
	if c, err := f.ResourceComment(ctx, workspace, before.ID, root); err != nil || c.Body != "issue" {
		t.Fatalf("issue comment changed: %v", err)
	}
}

func TestProjectChildRowsIncrementalWork(t *testing.T) {
	f := journalScaleDatabase(t)
	workspace := f.data.Workspace.URLKey
	var baseline int
	for _, n := range []int{0, 1000} {
		before := domain.Project{ID: fmt.Sprintf("p%04d", n)}
		for i := range n {
			before.Comments = append(before.Comments, domain.Comment{ID: fmt.Sprintf("c%04d", i), Body: "not backfilled"})
			before.DescriptionRevisions = append(before.DescriptionRevisions, domain.ProjectDescriptionRevision{ID: fmt.Sprintf("r%04d", i), ProjectID: before.ID})
		}
		after := before
		after.Summary = "changed"
		tx := projectChildTx(t, f)
		ctx := t.Context()
		if err := f.writeProjectChildRows(ctx, tx, workspace, &before, &after); err != nil {
			t.Fatal(err)
		}
		if tx.writtenBytes != 0 {
			t.Fatalf("summary wrote %d bytes of children", tx.writtenBytes)
		}
		after.Comments = append(slices.Clone(before.Comments), domain.Comment{ID: "added", Body: "new"})
		after.DescriptionRevisions = append([]domain.ProjectDescriptionRevision{{ID: "added", ProjectID: after.ID}}, before.DescriptionRevisions...)
		inserted, written := 0, 0
		observe := WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
			if strings.HasPrefix(q, contentRecordUpsertPrefix) {
				inserted += len(args) / 10
				for i := 5; i < len(args); i += 10 {
					written += len(args[i].([]byte))
				}
			}
		})
		if err := f.writeProjectChildRows(observe, tx, workspace, &before, &after); err != nil {
			t.Fatal(err)
		}
		if inserted != 2 || written == 0 {
			t.Fatalf("history=%d inserted=%d payload=%d", n, inserted, written)
		}
		if n == 0 {
			baseline = written
		} else if written != baseline+len("c0999")+len("r0000") {
			t.Fatalf("payload grew beyond two predecessor IDs: %d vs %d", written, baseline)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		var count int
		if err := f.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM workspace_content_records WHERE workspace_key=? AND resource_id=? AND kind IN (?,?)`, workspace, before.ID, projectCommentKind, projectRevisionKind).Scan(&count); err != nil || count != 2 {
			t.Fatalf("premature backfill: %d %v", count, err)
		}
		// A backfill must not turn an oversized record journal into a
		// workspace invalidation. Use bounded, independently replayable spans.
		empty := domain.Project{ID: after.ID}
		for start := 0; start < len(after.Comments); start += 100 {
			end := min(start+100, len(after.Comments))
			span := domain.Project{ID: after.ID, Comments: after.Comments[start:end], DescriptionRevisions: after.DescriptionRevisions[start:end]}
			var left, right string
			if start > 0 {
				left = after.Comments[start-1].ID
			}
			if end < len(after.DescriptionRevisions) {
				right = after.DescriptionRevisions[end].ID
			}
			tx = projectChildTx(t, f)
			if err := f.writeProjectChildSpan(ctx, tx, workspace, &empty, &span, left, right); err != nil {
				t.Fatal(err)
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
		}
		head := scaleHead(t, f)
		tx = projectChildTx(t, f)
		replay := domain.Project{ID: after.ID, Comments: after.Comments[n:], DescriptionRevisions: after.DescriptionRevisions[:1]}
		var left, right string
		if n != 0 {
			left = before.Comments[n-1].ID
			right = before.DescriptionRevisions[0].ID
		}
		if err := f.writeProjectChildSpan(ctx, tx, workspace, &empty, &replay, left, right); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		if head != scaleHead(t, f) {
			t.Fatal("replayed identical rows changed journal")
		}
		checkProjectChildRows(t, f, after)
	}
}

func TestProjectChildRowsRollback(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, workspace := t.Context(), f.data.Workspace.URLKey
	before := domain.Project{ID: "project", Comments: []domain.Comment{}, DescriptionRevisions: nil}
	tx := projectChildTx(t, f)
	journalScalePut(t, tx, workspace, "projects", before.ID, before)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	head := scaleHead(t, f)
	badParent := "parent\x00"
	for _, comments := range [][]domain.Comment{
		{{ID: "dup"}, {ID: "dup"}},
		{{ID: "reply", ParentID: &badParent}},
	} {
		tx = projectChildTx(t, f)
		after := domain.Project{ID: before.ID, Comments: comments}
		if err := f.writeProjectChildRows(ctx, tx, workspace, &before, &after); !errors.Is(err, errProjectChildRows) {
			t.Fatalf("invalid comment: %v", err)
		}
		if err := tx.Commit(); !errors.Is(err, errProjectChildRows) {
			t.Fatalf("poisoned commit: %v", err)
		}
	}
	for _, revisions := range [][]domain.ProjectDescriptionRevision{
		{{ID: "dup"}, {ID: "dup"}},
		{{ID: ""}},
		{{ID: "bad\x00"}},
		{{ID: "wrong", ProjectID: "other"}},
	} {
		tx = projectChildTx(t, f)
		after := before
		after.Summary = "must roll back"
		after.Comments = []domain.Comment{{ID: "staged"}}
		after.DescriptionRevisions = revisions
		// Stage a real parent change without the malformed child. PostgreSQL
		// rejects NUL in JSONB before the child writer gets to validate it.
		parent := after
		parent.DescriptionRevisions = before.DescriptionRevisions
		journalScalePut(t, tx, workspace, "projects", before.ID, parent)
		if err := f.writeProjectChildRows(ctx, tx, workspace, &before, &after); !errors.Is(err, errProjectChildRows) {
			t.Fatalf("bad revision error: %v", err)
		}
		if err := tx.Commit(); !errors.Is(err, errProjectChildRows) {
			t.Fatalf("poisoned commit: %v", err)
		}
	}
	if head != scaleHead(t, f) {
		t.Fatal("rollback advanced journal")
	}
	var raw []byte
	if err := f.db.QueryRowContext(ctx, `SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND record_key=?`, workspace, before.ID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var got domain.Project
	if err := json.Unmarshal(raw, &got); err != nil || got.Summary != before.Summary {
		t.Fatal("parent escaped rollback")
	}
	checkProjectChildRows(t, f, before)
}

func TestProjectChildRowsStoredKeyIdentity(t *testing.T) {
	f := journalScaleDatabase(t)
	for _, tc := range []struct{ project, alternate, id string }{
		{"case", "case", "CHILD"},
		{"space", "space", "child "},
		{"p", "P", "child"},
		{"q", "q ", "child"},
	} {
		t.Run(tc.project, func(t *testing.T) {
			ctx, workspace := t.Context(), f.data.Workspace.URLKey
			before := domain.Project{ID: tc.project, Comments: []domain.Comment{{ID: "child", Body: "original"}}}
			tx := projectChildTx(t, f)
			if err := f.writeProjectChildRows(ctx, tx, workspace, nil, &before); err != nil {
				t.Fatal(err)
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			var aliases int
			if err := f.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM workspace_content_records WHERE workspace_key=? AND kind=? AND resource_id=? AND id=?`, workspace, projectCommentKind, tc.alternate, tc.id).Scan(&aliases); err != nil {
				t.Fatal(err)
			}
			where, args := projectChildRowFilter(f.dialect, workspace, projectCommentKind, tc.alternate, []string{tc.id})
			var count int
			if err := f.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM workspace_content_records WHERE "+where, args...).Scan(&count); err != nil || count != 0 {
				t.Fatalf("aliased read: count=%d %v", count, err)
			}
			upper := domain.Project{ID: tc.alternate, Comments: []domain.Comment{{ID: tc.id, Body: "new"}}}
			tx = projectChildTx(t, f)
			// A pre-backfill alternate key may have no corresponding SQL row.
			if err := f.writeProjectChildRows(ctx, tx, workspace, &upper, nil); err != nil {
				t.Fatal(err)
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			checkProjectChildRows(t, f, before)
			after := upper
			var old *domain.Project
			if tc.project == tc.alternate {
				old = &before
				after.Comments = append(slices.Clone(before.Comments), upper.Comments...)
			}
			tx = projectChildTx(t, f)
			err := f.writeProjectChildRows(ctx, tx, workspace, old, &after)
			if aliases != 0 {
				if err == nil || tx.Commit() == nil {
					t.Fatal("colliding ID committed")
				}
				checkProjectChildRows(t, f, before)
			} else {
				if err != nil {
					t.Fatal(err)
				}
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
				checkProjectChildRows(t, f, after)
				if old == nil {
					checkProjectChildRows(t, f, before)
				}
			}
		})
	}
}

func TestProjectChildRowsRejectInvalidOrder(t *testing.T) {
	for _, tc := range []struct{ ids, prev []string }{
		{[]string{"a"}, nil},
		{[]string{""}, []string{""}},
		{[]string{"a", "a"}, []string{"", "a"}},
		{[]string{"a", "b"}, []string{"", ""}},
		{[]string{"a", "b"}, []string{"", "missing"}},
		{[]string{"a", "b"}, []string{"b", "a"}},
		{[]string{"a", "b", "c"}, []string{"", "c", "b"}},
	} {
		if _, err := projectChildOrder(tc.ids, tc.prev, false); !errors.Is(err, errProjectChildRows) {
			t.Fatalf("accepted invalid chain %v", tc)
		}
	}
}
