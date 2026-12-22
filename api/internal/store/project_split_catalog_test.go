package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// With a single compact row, a missing predicate projection skips a, changes
// the total and loses page two. Check the catalog and the raw fallback.
func TestProjectSplitCatalogDirectory(t *testing.T) {
	date := "2026-11-30"
	long := strings.Repeat("z", 190)
	a := domain.Project{ID: "a", TeamIDs: []string{"t"}, Milestones: []domain.ProjectMilestone{
		{ID: long, Name: "上线", TargetDate: &date, Description: strings.Repeat("x", 64<<10), DescriptionRevisions: []domain.ProjectDescriptionRevision{{ID: "history"}}},
		{ID: "a", Name: "last", ProjectID: "a"},
	}}
	b := domain.Project{ID: "b", TeamIDs: []string{"t"}, Milestones: []domain.ProjectMilestone{{ID: "b", Name: "上线"}}}
	f := projectCompactFixture(t, a, b)
	ctx, w := t.Context(), f.data.Workspace
	key := RecordKey{Kind: "projects", ID: a.ID}
	summary := func() []byte {
		t.Helper()
		raw := projectCompactData(t, f, a.ID)
		var got []byte
		var version string
		var size, omitted int
		if err := f.db.QueryRowContext(ctx, "SELECT summary,version,body_bytes,omitted FROM metadata_catalog WHERE workspace_key=? AND field='projects' AND record_key=?", w.URLKey, a.ID).Scan(&got, &version, &size, &omitted); err != nil {
			t.Fatal(err)
		}
		if size != len(raw) || version != metadataFingerprint(raw) || omitted != 0 {
			t.Fatalf("physical metadata %d %s %d", size, version, omitted)
		}
		var n int
		if err := f.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM metadata_catalog_relations WHERE workspace_key=? AND field='projects' AND record_key=? AND relation='milestones'", w.URLKey, a.ID).Scan(&n); err != nil || n != 4 {
			t.Fatalf("relations %d: %v", n, err)
		}
		return got
	}
	before := summary()
	if pass, err := f.runProjectCompactPass(ctx, w.URLKey, w.ID, 1, time.Millisecond); err != nil || pass.written != 1 {
		t.Fatalf("compact %+v: %v", pass, err)
	}
	raw := projectCompactData(t, f, a.ID)
	if len(raw) > 8192 || !bytes.Contains(raw, []byte(projectSplitCompactKey)) {
		t.Fatal("expected compact SQLite small record")
	}
	row := recordJournalProjection{Kind: key.Kind, ID: key.ID}
	if err := projectRecordJournalSummary(raw, &row); err == nil || !strings.Contains(err.Error(), recordJournalSmallFallback) {
		t.Fatalf("small projection: %v", err)
	}
	if got := summary(); !bytes.Equal(got, before) {
		t.Fatalf("summary changed: %s vs %s", got, before)
	}
	if err := f.ResetMetadataCatalogBackfill(ctx, w.URLKey, key.Kind); err != nil {
		t.Fatal(err)
	}
	if progress, err := f.BackfillMetadataCatalog(ctx, w.URLKey, key.Kind); err != nil || progress.Processed < 1 {
		t.Fatalf("backfill %+v: %v", progress, err)
	}
	if got := summary(); !bytes.Equal(got, before) {
		t.Fatalf("backfill changed summary: %s", got)
	}
	for _, table := range []string{"metadata_catalog", "workspace_metadata_records"} {
		query := ProjectRecordQuery{Workspace: w.URLKey, Admin: true, Limit: 1, IncludeTotal: true, Filters: []ProjectDirectoryFilter{{Field: "milestones", Values: []string{"上线"}}}}
		page := func() ProjectRecordPage {
			t.Helper()
			tx := projectSplitTx(t, f)
			defer tx.Rollback()
			read, err := newProjectDirectoryQueryRead(ctx, f.SQLiteStore, query)
			if err != nil {
				t.Fatal(err)
			}
			defer read.Close()
			payload := "data"
			if table == "metadata_catalog" {
				payload = "summary"
			}
			if err := read.queryRecords(ctx, tx, query, table, payload); err != nil {
				t.Fatal(err)
			}
			return read.Page
		}
		first := page()
		want := []domain.ProjectMilestone{{ID: long, Name: "上线", TargetDate: &date}, {ID: "a", Name: "last", ProjectID: "a"}}
		if first.Total != 2 || !first.HasMore || first.NextCursor == "" || len(first.Items) != 1 || first.Items[0].ID != "a" || !reflect.DeepEqual(first.Items[0].Milestones, want) {
			t.Fatalf("%s first page %+v", table, first)
		}
		query.Cursor = first.NextCursor
		if next := page(); next.Total != 2 || next.HasMore || len(next.Items) != 1 || next.Items[0].ID != "b" {
			t.Fatalf("%s second page %+v", table, next)
		}
		query.Cursor = ""
		query.Filters[0].Values = []string{long}
		if only := page(); only.Total != 1 || len(only.Items) != 1 || only.Items[0].ID != "a" {
			t.Fatalf("%s by id %+v", table, only)
		}
	}
	tx := projectSplitTx(t, f)
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "DELETE FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND record_key=?", w.URLKey, projectMilestoneField, projectMilestoneKey(a.ID, long).ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.projectCanonicalMetadata(ctx, tx, w.URLKey, key, int64(len(raw))); !errors.Is(err, errProjectMilestoneRow) {
		t.Fatalf("missing milestone: %v", err)
	}
	// A hidden parent must be rejected before resolving its broken child.
	hidden := ProjectRecordQuery{Workspace: w.URLKey, AllowedTeamIDs: []string{"another-team"}, IncludeTotal: true, Filters: []ProjectDirectoryFilter{{Field: "milestones", Values: []string{"上线"}}}}
	read, err := newProjectDirectoryQueryRead(ctx, f.SQLiteStore, hidden)
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	if err := read.queryRecords(ctx, tx, hidden, "workspace_metadata_records", "data"); err != nil || read.Page.Total != 0 {
		t.Fatalf("hidden parent %+v: %v", read.Page, err)
	}
}

func TestProjectSplitCatalogMilestoneShapes(t *testing.T) {
	projects := []domain.Project{{ID: "a"}, {ID: "b", Milestones: []domain.ProjectMilestone{}}, {ID: "c", Milestones: []domain.ProjectMilestone{{ID: "m", Name: strings.Repeat("x", metadataSummaryMaxBytes)}}}}
	f := projectCompactFixture(t, projects...)
	ctx, w := t.Context(), f.data.Workspace
	if pass, err := f.runProjectCompactPass(ctx, w.URLKey, w.ID, 3, time.Millisecond); err != nil || pass.written != 3 {
		t.Fatalf("compact %+v: %v", pass, err)
	}
	for i, p := range projects {
		var summary []byte
		var omitted int
		if err := f.db.QueryRowContext(ctx, "SELECT summary,omitted FROM metadata_catalog WHERE workspace_key=? AND field='projects' AND record_key=?", w.URLKey, p.ID).Scan(&summary, &omitted); err != nil {
			t.Fatal(err)
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(summary, &fields); err != nil {
			t.Fatal(err)
		}
		if got := string(fields["milestones"]); got != []string{"null", "[]", ""}[i] || omitted != []int{0, 0, 1}[i] {
			t.Fatalf("project %s milestones %q omitted %d", p.ID, got, omitted)
		}
	}
	// An omitted summary must still be searchable from the raw records.
	query := ProjectRecordQuery{Workspace: w.URLKey, Admin: true, IncludeTotal: true, Filters: []ProjectDirectoryFilter{{Field: "milestones", Values: []string{"m"}}}}
	read, err := f.canonicalProjectDirectoryQueryOwned(ctx, query, false)
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	if read.Page.Total != 1 || len(read.Page.Items) != 1 || read.Page.Items[0].ID != "c" || !reflect.DeepEqual(read.Page.Items[0].Milestones, projects[2].Milestones) {
		t.Fatal("omission changed raw milestone filtering")
	}
}
