package store

import (
	"errors"
	"testing"

	"flow/api/internal/domain"
)

func TestProjectSplitPatchRejectStale(t *testing.T) {
	p := domain.Project{ID: "patch-stale", Name: "Before"}
	f := projectBackfillFixture(t, p)
	ctx, w := t.Context(), f.data.Workspace
	for _, change := range []string{"version", "generation", "coverage", "binary"} {
		t.Run(change, func(t *testing.T) {
			tx := projectSplitTx(t, f)
			stamp, err := readMetadataStampWithCoverage(ctx, tx, w.URLKey)
			if err != nil {
				t.Fatal(err)
			}
			owner := &ResourceRead{store: f.SQLiteStore}
			defer owner.Close()
			a := newSmallRecordAttempt(f.SQLiteStore, tx, owner, w.URLKey, stamp, nil)
			if change == "binary" {
				patch, err := a.prepareProjectResourcePatch(ctx, &projectResourceFence{project: p, blob: true}, p)
				if patch != nil || !errors.Is(err, errProjectChildRows) || tx.metadataWritten {
					t.Fatalf("binary parent accepted during dual write: %v", err)
				}
				return
			}
			patch, err := a.prepareProjectResourcePatch(ctx, &projectResourceFence{project: p}, p)
			if err != nil {
				t.Fatal(err)
			}
			// Change only the fence inside this rolled-back fixture. The bytes
			// and workspace stamp stay identical, so neither can mask a missed check.
			want := ErrConcurrentWrite
			switch change {
			case "version":
				_, err = tx.ExecContext(ctx, "UPDATE record_versions SET version=version+1 WHERE workspace_key=? AND field='projects' AND record_key=?", w.URLKey, p.ID)
			case "generation":
				_, err = tx.ExecContext(ctx, "UPDATE record_journal_mode SET generation=? WHERE id=1", "changed-generation")
			case "coverage":
				_, err = tx.ExecContext(ctx, "INSERT INTO record_journal_coverage(workspace_key,phase,last_field,last_key) VALUES(?,0,'','')", w.URLKey)
				want = ErrRecordJournalCoverage
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := a.lockArrayRecord(ctx, "projects", p.ID); err != nil {
				t.Fatal(err)
			}
			if err := patch(); !errors.Is(err, want) || tx.metadataWritten {
				t.Fatalf("stale patch: %v, wrote=%v", err, tx.metadataWritten)
			}
		})
	}
}
