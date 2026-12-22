package store

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

// Count content statements only, so independent parent and progress
// prefetches cannot mask a missing or over-broad optimization.
func TestProjectSplitBulkHeaders(t *testing.T) {
	p := domain.Project{
		ID:                   "child-headers",
		Comments:             []domain.Comment{{ID: "z"}, {ID: "a"}},
		DescriptionRevisions: []domain.ProjectDescriptionRevision{{ID: "a"}, {ID: "z"}},
	}
	f := compactProgressFixture(t, p)
	view := scaleResidentProbe(f.SQLiteStore)
	ctx, w := t.Context(), f.data.Workspace.URLKey
	check := func(phase int, opts *sql.TxOptions) {
		t.Helper()
		tx, err := f.db.BeginTx(ctx, opts)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		expand := func(cold bool) ([]byte, int) {
			t.Helper()
			calls := 0
			observe := WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
				if !strings.Contains(q, " FROM workspace_content_records WHERE ") || strings.HasPrefix(q, "SELECT EXISTS(") {
					return
				}
				for _, arg := range args {
					if kind, ok := arg.(string); ok && (kind == projectCommentKind || kind == projectRevisionKind) {
						if strings.Contains(q, "FOR UPDATE") || strings.Contains(q, "FOR SHARE") {
							t.Fatal("locking read")
						}
						calls++
						break
					}
				}
			})
			owner := &ResourceRead{store: view}
			defer owner.Close()
			var out bytes.Buffer
			var err error
			if cold {
				err = owner.transcodeProjectSplitRows(observe, tx, w, p.ID, phase, false, &out, nil, nil, nil)
			} else {
				err = owner.writeExpandedProject(observe, tx, w, p.ID, phase, &out)
			}
			if err != nil {
				t.Fatal(err)
			}
			return out.Bytes(), calls
		}
		before, ordinary := expand(false)
		after, bulk := expand(true)
		want := 4
		if tx.repeatableRead && phase == projectSplitComplete {
			want--
		}
		if ordinary != 4 || bulk != want || len(before) == 0 || !bytes.Equal(before, after) || view.MetadataWorkUsedForTesting() != 0 {
			t.Fatalf("phase=%d repeatable=%t SQL=%d -> %d want=%d equivalent=%t retained=%d", phase, tx.repeatableRead, ordinary, bulk, want, bytes.Equal(before, after), view.MetadataWorkUsedForTesting())
		}
	}
	fixed := metadataReadOptions(f.dialect)
	check(projectSplitCompact, fixed)
	splitDetailCompactPhase(t, f, projectSplitComplete)
	check(projectSplitComplete, fixed)
	check(projectSplitComplete, nil)
}

func TestProjectSplitBulkHeadersLimits(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, w := t.Context(), f.data.Workspace.URLKey
	view := scaleResidentProbe(f.SQLiteStore)
	for _, count := range []int{0, 1, MetadataRecordBatchMaxKeys, MetadataRecordBatchMaxKeys + 1} {
		p := domain.Project{ID: fmt.Sprintf("content-%d", count)}
		for i := 0; i < count; i++ {
			id := fmt.Sprintf("id-%02d", i/2)
			if i%2 == 0 {
				p.Comments = append(p.Comments, domain.Comment{ID: id})
			} else {
				p.DescriptionRevisions = append(p.DescriptionRevisions, domain.ProjectDescriptionRevision{ID: id})
			}
		}
		writer := projectChildTx(t, f)
		if err := f.writeProjectChildRows(ctx, writer, w, nil, &p); err != nil {
			t.Fatal(err)
		}
		if err := writer.Commit(); err != nil {
			t.Fatal(err)
		}
		tx, err := f.db.BeginTx(ctx, metadataReadOptions(f.dialect))
		if err != nil {
			t.Fatal(err)
		}
		shape := projectSplitContentShape{comments: len(p.Comments), revisions: len(p.DescriptionRevisions), commentsNil: count == 0}
		headers := 0
		observed := WithSQLStatementObserver(ctx, func(q string) {
			if strings.Contains(q, "CASE WHEN ") {
				headers++
			}
		})
		r := &ResourceRead{store: view}
		c, rev, err := r.readProjectSplitContentMode(observed, tx, w, p.ID, shape, true)
		want := 2
		if tx.repeatableRead && count <= MetadataRecordBatchMaxKeys {
			want--
		}
		if err != nil || len(c) != shape.comments || len(rev) != shape.revisions || (c == nil) != shape.commentsNil || rev == nil || headers != want {
			t.Fatalf("count=%d got %d/%d headers=%d want=%d err=%v", count, len(c), len(rev), headers, want, err)
		}
		for i, v := range c {
			if v.ID != p.Comments[i].ID {
				t.Fatal("comment order changed")
			}
		}
		for i, v := range rev {
			if v.ID != p.DescriptionRevisions[i].ID {
				t.Fatal("revision order changed")
			}
		}
		r.Close()
		if view.MetadataWorkUsedForTesting() != 0 {
			t.Fatal("retained content work")
		}
		// Equal total but wrong per-kind counts and orphaned siblings.
		if count > 0 {
			for _, bad := range []projectSplitContentShape{{comments: shape.comments - 1, revisions: shape.revisions + 1}, {}} {
				r := &ResourceRead{store: view}
				c, rev, err := r.readProjectSplitContentMode(ctx, tx, w, p.ID, bad, true)
				if !errors.Is(err, errProjectChildRows) || c != nil || rev != nil || view.MetadataWorkUsedForTesting() != 0 {
					t.Fatalf("bad shape %+v returned partial result or wrong error: %v", bad, err)
				}
				r.Close()
			}
		}
		if err := tx.Rollback(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestProjectSplitBulkHeadersSnapshot(t *testing.T) {
	project := func(value string) domain.Project {
		return domain.Project{ID: "parent", Comments: []domain.Comment{{ID: "child", Body: value}}, DescriptionRevisions: []domain.ProjectDescriptionRevision{{ID: "child", Description: value}}}
	}
	old, next := project("old"), project("new")
	f := verifiedProjectFixture(t, old)
	ctx, w := t.Context(), f.data.Workspace.URLKey
	changed := false
	during := WithSQLStatementObserver(ctx, func(q string) {
		if changed || !strings.HasPrefix(q, "SELECT id,created_at,owner_id,parent_id,data ") {
			return
		}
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
		r := &ResourceRead{store: f.SQLiteStore}
		defer r.Close()
		shape := projectSplitContentShape{comments: 1, revisions: 1}
		scoped = context.WithValue(scoped, workspaceReadKey{}, workspaceRead{database: f.db, workspace: w, reader: tx})
		c, rev, err := r.readProjectSplitContentMode(scoped, tx, w, old.ID, shape, true)
		if err != nil || len(c) != 1 || len(rev) != 1 || c[0].Body != want || rev[0].Description != want {
			t.Fatalf("different snapshots: %v", err)
		}
	}
	check(during, "old")
	if !changed {
		t.Fatal("missing peer write")
	}
	check(ctx, "new")
}
