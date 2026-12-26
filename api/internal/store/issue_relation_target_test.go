package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// hasIndexedIssueRelationTarget reports a candidate, including archived or
// hidden sources. A miss cannot authorize deletion. Version 7 does not prove
// historical coverage, and this lookup does not serialize concurrent writers.
func hasIndexedIssueRelationTarget(ctx context.Context, tx *sqlTx, workspace, id string) (bool, error) {
	field := issueRelationTargetField(id)
	if field == "" {
		return false, ErrIssueQuery
	}
	var found bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM issue_attribute_records WHERE workspace_key=? AND field=? AND value='true')`, workspace, field).Scan(&found)
	return found, err
}

func TestIssueRelationTargetProjection(t *testing.T) {
	long := strings.Repeat("界", 256)
	for _, id := range []string{"", "\x00", "X", "x", " x ", "x\x00y", `x\u0000y`, "\xff\xfe", "\xc2\x00\xa2", long, long + "1"} {
		issue := domain.Issue{ID: "source", Relations: []domain.IssueRelation{{Type: "blocks", RelatedIssueID: id}}}
		raw, err := issueRecordDetail(issue)
		if err != nil {
			t.Fatal(err)
		}
		var stored domain.Issue
		if err := json.Unmarshal(raw, &stored); err != nil {
			t.Fatal(err)
		}
		want := map[string]string{"relation:blocks": "true"}
		if target := stored.Relations[0].RelatedIssueID; target != "" {
			field := "relationTarget:" + metadataFingerprint([]byte(target))
			if isIssueAttributeField(field) {
				t.Fatal("internal target is filterable")
			}
			remaining := 8
			_, _, err = compileIssueFilter("sqlite", IssueFilter{Field: field, Values: []string{"true"}}, 0, &remaining)
			if !errors.Is(err, ErrIssueQuery) {
				t.Fatalf("internal filter returned %v", err)
			}
			want[field] = "true"
		}
		if got := issueAttributes(issue); !maps.Equal(got, want) {
			t.Fatalf("%q: got %v, want %v", id, got, want)
		}
	}
}

func TestIssueRelationTargetIndex(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, ws := t.Context(), f.data.Workspace.URLKey
	now := time.Now().UTC()
	const target = "Imported"
	// The target does not yet exist. Archived sources and duplicate edges
	// of different kinds still contribute one row per source.
	issues := make([]domain.Issue, 310)
	for i := range issues {
		id := fmt.Sprintf("source-%03d", i)
		issues[i] = domain.Issue{ID: id, Identifier: fmt.Sprintf("EDGE-%d", i+1), Number: i + 1, Title: "Edge",
			Team: f.data.Teams[0], Creator: f.data.Viewer, CreatedAt: now, UpdatedAt: now, ArchivedAt: &now,
			Relations: []domain.IssueRelation{
				{ID: "r1", IssueID: id, Type: "blocked_by", RelatedIssueID: target},
				{ID: "r2", IssueID: id, Type: "", RelatedIssueID: target},
			},
		}
	}
	if err := f.ImportIssues(ctx, ws, issues); err != nil {
		t.Fatal(err)
	}
	count := func(field string, want int) {
		t.Helper()
		var n int
		if err := f.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM issue_attribute_records WHERE workspace_key=? AND field=? AND value='true'`, ws, field).Scan(&n); err != nil || n != want {
			t.Fatalf("count %q = %d, want %d: %v", field, n, want, err)
		}
	}
	count(issueRelationTargetField(target), len(issues))
	count("relation:blocked_by", len(issues))
	count("relation:blocks", 0)
	issue := issues[0]
	issue.Relations = issue.Relations[1:]
	if err := f.ImportIssues(ctx, ws, []domain.Issue{issue}); err != nil {
		t.Fatal(err)
	}
	count(issueRelationTargetField(target), len(issues))
	count("relation:blocked_by", len(issues)-1)
	issue.Relations[0].RelatedIssueID = "imported"
	if err := f.ImportIssues(ctx, ws, []domain.Issue{issue}); err != nil {
		t.Fatal(err)
	}
	count(issueRelationTargetField(target), len(issues)-1)
	count(issueRelationTargetField("imported"), 1)

	tx, err := f.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	check := func(workspace, id string, want bool) {
		t.Helper()
		got, err := hasIndexedIssueRelationTarget(ctx, tx, workspace, id)
		if err != nil || got != want {
			t.Fatalf("lookup %q in %q = %t, want %t: %v", id, workspace, got, want, err)
		}
	}
	check(ws, "imported", true)
	check(ws+"-other", "imported", false)
	check(ws, "IMPORTED", false)
	issue.Relations = nil
	if err := writeIssueAttributes(ctx, tx, ws, []domain.Issue{issue}); err != nil {
		t.Fatal(err)
	}
	check(ws, "imported", false)
	check(ws, target, true)
	var statements []string
	probe := WithSQLStatementObserver(ctx, func(query string) { statements = append(statements, query) })
	if err := writeIssueAttributes(probe, tx, ws, []domain.Issue{issue}); err != nil {
		t.Fatal(err)
	}
	if len(statements) != 1 || !strings.Contains(statements[0], "FROM issue_attribute_records") {
		t.Fatalf("unchanged attributes: %v", statements)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	count(issueRelationTargetField("imported"), 1)
}

func TestIssueRelationTargetLegacyFrame(t *testing.T) {
	f, view := legacyImportInputsFixture(t)
	ctx, ws := t.Context(), f.data.Workspace.URLKey
	frames, err := newMetadataLogicalBuilder(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer frames.Close()
	issue := domain.Issue{ID: "frame-source", Relations: []domain.IssueRelation{
		{ID: "first", IssueID: "ignored", Type: "blocks", RelatedIssueID: "a\x00b"},
		{ID: "second", Type: "blocks", RelatedIssueID: "peer"},
	}}
	node, err := frames.writeValue(reflect.ValueOf(issue), 0, false)
	if err != nil {
		t.Fatal(err)
	}
	owner := &ResourceRead{store: view}
	defer owner.Close()
	projected, err := legacyIssueFrameIndexInputs(ctx, owner, frames, node)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := issueAttributes(projected), issueAttributes(issue); !maps.Equal(got, want) || len(got) != 3 {
		t.Fatalf("legacy attributes %v, want %v", got, want)
	}

	// Exercise the bounded batch from a stored image without changing any
	// workspace's migration version or cursor.
	raw, err := issueRecordDetail(issue)
	if err != nil {
		t.Fatal(err)
	}
	batch := attributeBatch{store: view}
	defer batch.close()
	if err := view.decodeAttributeIssue(ctx, raw, 0, batch.add); err != nil {
		t.Fatal(err)
	}
	tx, err := f.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := batch.write(ctx, tx, ws); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"ab", "peer"} {
		if found, err := hasIndexedIssueRelationTarget(ctx, tx, ws, id); err != nil || !found {
			t.Fatalf("missing %q: %v", id, err)
		}
	}
}
