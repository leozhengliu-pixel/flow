package store

import (
	"flow/api/internal/domain"
	"testing"
)

func TestProjectSplitDirectoryBaseline(t *testing.T) {
	for _, mode := range []string{"absent", "zero", "advanced"} {
		t.Run(mode, func(t *testing.T) {
			u := domain.User{ID: "existing", Name: "Existing"}
			p := domain.Project{ID: "has-role", Lead: &u, Creator: &u}
			f := verifiedProjectFixture(t, p)
			ctx, w := t.Context(), f.data.Workspace
			tx := projectSplitTx(t, f)
			journalScalePut(t, tx, w.URLKey, "users", u.ID, u)
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			splitDetailCompactPhase(t, f, projectSplitReadRows)
			q := "DELETE FROM metadata_field_versions WHERE workspace_key=? AND field='users'"
			if mode == "zero" {
				q = "UPDATE metadata_field_versions SET version=0 WHERE workspace_key=? AND field='users'"
			}
			if mode == "advanced" {
				q = "UPDATE metadata_field_versions SET version=77 WHERE workspace_key=? AND field='users'"
			}
			if _, err := f.db.ExecContext(ctx, q, w.URLKey); err != nil {
				t.Fatal(err)
			}
			for from := projectSplitReadRows; from < projectSplitComplete; from++ {
				c := ProjectSplitChange{w.URLKey, w.ID, from, from + 1}
				if from == projectSplitCompact {
					splitDetailCompactOne(t, f)
				}
				if err := f.switchProjectSplitFinal(ctx, c, &phaseDeploymentProbe{pool: f.SQLiteStore, change: c}); err != nil {
					t.Fatalf("phase %d→%d: %v", from, from+1, err)
				}
			}
			var version int64
			if err := f.db.QueryRowContext(ctx, "SELECT version FROM metadata_field_versions WHERE workspace_key=? AND field='users'", w.URLKey).Scan(&version); err != nil || version < 1 || mode == "advanced" && version != 77 {
				t.Fatalf("directory version=%d err=%v", version, err)
			}
			if !scrubCompactMarker(t, projectCompactData(t, f, p.ID), p.ID).v2 {
				t.Fatal("display references were not compacted")
			}
		})
	}
}
