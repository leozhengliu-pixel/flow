package store

import (
	"errors"
	"testing"

	"flow/api/internal/domain"
)

// Keep the payload, row identity and cardinality unchanged. A reader would
// reject these queue columns, so switching to that reader must fail too.
func TestProjectSplitCutoverColumns(t *testing.T) {
	for _, tc := range []struct{ name, kind, status, next string }{
		{"comment", projectCommentKind, "pending", ""},
		{"revision", projectRevisionKind, "", "unexpected"},
		{"progress", projectProgressKind, "\x00suffix", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := domain.Project{ID: "p", Comments: []domain.Comment{{ID: "one"}}, DescriptionRevisions: []domain.ProjectDescriptionRevision{{ID: "prev"}}}
			f := verifiedProjectFixture(t, p)
			if tc.kind == projectProgressKind && f.dialect != "sqlite" {
				t.Skip("SQLite text length stops at NUL")
			}
			ctx, w := t.Context(), f.data.Workspace
			tx := projectSplitTx(t, f)
			res, err := tx.ExecContext(ctx, "UPDATE workspace_content_records SET status=?,next_attempt_at=? WHERE workspace_key=? AND kind=? AND resource_id=?", tc.status, tc.next, w.URLKey, tc.kind, p.ID)
			if err != nil {
				t.Fatal(err)
			}
			if n, err := res.RowsAffected(); err != nil || n != 1 {
				t.Fatalf("changed %d rows: %v", n, err)
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			before, err := readProjectSplitState(ctx, f.db, w.ID)
			if err != nil {
				t.Fatal(err)
			}
			head := scaleHead(t, f)
			if err := f.verifyProjectSplit(ctx, w.URLKey, w.ID, p.ID); !errors.Is(err, errProjectSplitMismatch) {
				t.Errorf("verification accepted unreadable row: %v", err)
			}
			d := &testProjectDeployment{id: w.ID}
			if err := f.switchProjectSplitReads(ctx, w.URLKey, w.ID, d); !errors.Is(err, errProjectSplitMismatch) {
				t.Errorf("switch accepted unreadable row: %v", err)
			}
			if state, err := readProjectSplitState(ctx, f.db, w.ID); err != nil || state != before || scaleHead(t, f) != head || d.held || d.released != 1 {
				t.Fatalf("state=%+v before=%+v deployment=%+v err=%v", state, before, d, err)
			}
		})
	}
}
