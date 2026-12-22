package store

import (
	"errors"
	"reflect"
	"testing"

	"flow/api/internal/domain"
)

func TestProjectSplitProgressPublication(t *testing.T) {
	for _, stale := range []bool{false, true} {
		name := "publish"
		if stale {
			name = "rollback"
		}
		t.Run(name, func(t *testing.T) {
			const id = "p21-project"
			f, issue := scaleIssuePersistenceFixture(t, []domain.Project{{ID: id, Name: "Selected"}}, nil)
			ws, ctx := f.data.Workspace.URLKey, t.Context()
			view := scaleIssuePersistenceView(t, f, true, false)
			scaleIssuePersistenceUpdate(t, view, ws, issue, true)
			job := claimProjectProgressFixture(t, view, ws)
			enableProjectSplitWrites(t, f)
			before := documentPointStoredProject(t, f, id)
			if stale {
				bad := domain.Project{ID: id, ProgressHistoryCompact: !before.ProgressHistoryCompact}
				tx := projectSplitTx(t, f)
				if err := f.writeProjectSplitProgress(ctx, tx, ws, nil, &bad); err != nil {
					t.Fatal(err)
				}
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
			}
			head := scaleHead(t, f)
			if stale {
				if err := view.reconcileProjectProgress(ctx, job); !errors.Is(err, errProjectSplitProgress) || !errors.Is(err, ErrConcurrentWrite) {
					t.Fatalf("expected stale history conflict, got %v", err)
				}
			}
			// The public worker reports the common conflict after three attempts.
			err := view.RunProjectProgressJob(ctx, job)
			saved := documentPointStoredProject(t, f, id)
			if stale {
				if !errors.Is(err, ErrConcurrentWrite) || !reflect.DeepEqual(before, saved) || head != scaleHead(t, f) {
					t.Fatalf("stale mirror did not roll back: %v", err)
				}
				var jobs int
				if err := f.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM post_commit_jobs WHERE id=?", job.ID).Scan(&jobs); err != nil || jobs != 1 {
					t.Fatalf("lost job count=%d err=%v", jobs, err)
				}
				return
			}
			if err != nil || len(saved.ProgressHistory) == 0 || saved.Name != "Selected" {
				t.Fatalf("missing parent update: %v", err)
			}
			tx := projectSplitTx(t, f)
			defer tx.Rollback()
			if err := f.verifyProjectSplitProgress(ctx, tx, ws, &saved); err != nil {
				t.Fatalf("missing or stale progress mirror: %v", err)
			}
		})
	}
}
