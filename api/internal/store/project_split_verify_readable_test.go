package store

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

func TestProjectSplitVerifyReadable(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, w := t.Context(), f.data.Workspace.URLKey
	tx := projectSplitTx(t, f)
	defer tx.Rollback()
	view := scaleResidentProbe(f.SQLiteStore)
	// Less work than decoding the child body alone would require.
	view.metadataResidency.work.limit = 2 << 20
	p := domain.Project{ID: "p", Comments: []domain.Comment{{ID: "one", Body: strings.Repeat("x", 2*MetadataRecordPageMaxBytes)}}}
	for _, teams := range [][]string{nil, {}, {"second", "first", "second", "中"}} {
		p.TeamIDs = teams
		journalScalePut(t, tx, w, "projects", p.ID, p)
		statements := 0
		probe := WithSQLStatementObserver(ctx, func(query string) {
			statements++
			if !strings.HasPrefix(query, "SELECT ") || !strings.Contains(query, "FROM workspace_metadata_records WHERE workspace_key") || strings.HasPrefix(query, "SELECT data ") || strings.Contains(query, "SUBSTR(") || strings.Contains(query, "FOR SHARE") || strings.Contains(query, "FOR UPDATE") {
				t.Errorf("unexpected query %s", query)
			}
		})
		if err := view.verifyProjectSplitReadable(probe, tx, w, p.ID); err != nil || statements != 3 || view.MetadataWorkUsedForTesting() != 0 {
			t.Fatalf("teams %v, statements %d, retained %d: %v", teams, statements, view.MetadataWorkUsedForTesting(), err)
		}
	}
	scoped := context.WithValue(ctx, workspaceReadKey{}, workspaceRead{database: f.db, workspace: w, reader: tx})
	if err := view.verifyProjectSplitReadable(scoped, tx, w, p.ID); err != nil {
		t.Fatal(err)
	}
}

func TestProjectSplitVerifyReadableInvalid(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, w := t.Context(), f.data.Workspace.URLKey
	tx := projectSplitTx(t, f)
	defer tx.Rollback()
	view := scaleResidentProbe(f.SQLiteStore)
	for _, tc := range []struct{ name, fields string }{
		{"missing teams", `"id":"p"`},
		{"missing ID", `"teamIds":[]`},
		{"wrong ID", `"id":"P","teamIds":[]`},
		{"ambiguous ID", `"id":"p","ID":"p","teamIds":[]`},
		{"aliased teams", `"id":"p","TeamIDs":["private"]`},
		{"conflicting teams", `"id":"p","teamIds":[],"teamIdſ":["private"]`},
		{"invalid team", `"id":"p","teamIds":[""]`},
		{"omitted", `"id":"p","teamIds":null,"descriptionOmitted":true`},
		{"child alias", `"id":"p","teamIds":["first"],"COMMENTS":[]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row := json.RawMessage(`{` + tc.fields + `,"comments":[],"descriptionRevisions":null,"milestones":[]}`)
			journalScalePut(t, tx, w, "projects", "p", row)
			if err := view.verifyProjectSplitReadable(ctx, tx, w, "p"); !errors.Is(err, errProjectSplitMismatch) || view.MetadataWorkUsedForTesting() != 0 {
				t.Fatal("accepted unreadable parent or leaked work", err)
			}
		})
	}
}

func TestProjectSplitVerifyReadableCancellation(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, w := t.Context(), f.data.Workspace.URLKey
	view := scaleResidentProbe(f.SQLiteStore)
	for _, stage := range []int{0, 2, 3} {
		tx := projectSplitTx(t, f)
		journalScalePut(t, tx, w, "projects", "p", domain.Project{ID: "p", TeamIDs: []string{"one"}})
		stopped, cancel := context.WithCancel(ctx)
		defer cancel()
		if stage == 0 {
			cancel()
		}
		calls := 0
		probe := WithSQLStatementObserver(stopped, func(string) {
			calls++
			if calls == stage {
				cancel()
			}
		})
		err := view.verifyProjectSplitReadable(probe, tx, w, "p")
		if !errors.Is(err, context.Canceled) || calls != stage || view.MetadataWorkUsedForTesting() != 0 {
			t.Fatalf("stage %d, calls %d, retained %d: %v", stage, calls, view.MetadataWorkUsedForTesting(), err)
		}
		_ = tx.Rollback()
	}
}

func TestProjectSplitVerifyReadableScope(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, w := t.Context(), f.data.Workspace.URLKey
	tx := projectSplitTx(t, f)
	defer tx.Rollback()
	view := scaleResidentProbe(f.SQLiteStore)
	probe := WithSQLStatementObserver(ctx, func(string) { t.Fatal("unexpected SQL before scope and work checks") })
	for _, snap := range []workspaceRead{{database: f.db, workspace: "other", reader: tx}, {database: f.db, workspace: w}, {workspace: w, reader: tx}} {
		scoped := context.WithValue(probe, workspaceReadKey{}, snap)
		if err := view.verifyProjectSplitReadable(scoped, tx, w, "p"); !errors.Is(err, ErrResourceAccessChanged) {
			t.Fatal("mismatched snapshot", err)
		}
	}
	view.metadataResidency.work.limit = 1
	if err := view.verifyProjectSplitReadable(probe, tx, w, "p"); !errors.Is(err, ErrMetadataWorkBudget) || view.MetadataWorkUsedForTesting() != 0 {
		t.Fatal("admission", err)
	}
}
