package store

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

type progressRenameObjects func() error

func (copyObjects progressRenameObjects) CopyWorkspaceKeyObjects(context.Context, WorkspaceKeyMove) error {
	return copyObjects()
}

func (progressRenameObjects) DeleteWorkspaceKeyObjects(context.Context, string, []string) error {
	return nil
}

// An administrator has already read the workspace when the external object
// copy begins. A different replica can publish progress before the move's SQL
// transaction starts. Once its job is gone, no future write is guaranteed.
func TestProjectProgressOutboxWorkspaceRename(t *testing.T) {
	f, issue := scaleIssuePersistenceFixture(t, []domain.Project{{ID: "p21-project", Name: "Selected"}}, nil)
	ctx, old := t.Context(), f.data.Workspace
	next := old
	next.URLKey = idgen.New("progress-move-")
	insertCodingSession(t, f.SQLiteStore, old.URLKey, idgen.New("progress-session-"))
	worker := scaleIssuePersistenceView(t, f, true, false)
	scaleIssuePersistenceUpdate(t, worker, old.URLKey, issue, true)
	job := claimProjectProgressFixture(t, worker, old.URLKey)
	seq, err := f.RecordJournalEventSeq(ctx, job.Subject)
	if err != nil {
		t.Fatal(err)
	}

	history := func(key string) domain.ProjectProgressHistory {
		t.Helper()
		read, err := worker.BeginProjectProgressRead(ctx, key, "", nil, issue.Project.ID, ProjectProgressWindow{Limit: ProjectProgressMaxPage})
		if err != nil {
			t.Fatal(err)
		}
		defer read.Close()
		return read.History
	}
	var published domain.ProjectProgressHistory
	copied := false
	f.SetWorkspaceKeyObjects(progressRenameObjects(func() error {
		if copied {
			return nil
		}
		if err := worker.RunProjectProgressJob(ctx, job); err != nil {
			return err
		}
		published = history(old.URLKey)
		points := published.ProgressHistory
		if len(points) == 0 || points[len(points)-1].CompletedEstimate != 7 {
			t.Fatal("worker did not publish the completed issue before the move")
		}
		copied = true
		return nil
	}))
	defer f.SetWorkspaceKeyObjects(nil)

	_, err = f.UpdateWorkspace(ctx, old.URLKey, next)
	if errors.Is(err, ErrConcurrentWrite) && copied {
		if err := f.ReloadWorkspace(ctx, old.URLKey); err != nil {
			t.Fatal(err)
		}
		_, err = f.UpdateWorkspace(ctx, old.URLKey, next)
	}
	if err != nil {
		t.Fatal(err)
	}
	// The fixture owns and cleans up the original key.
	defer func() {
		f.SetWorkspaceKeyObjects(nil)
		if _, err := f.UpdateWorkspace(ctx, next.URLKey, old); err != nil {
			t.Errorf("restore workspace key: %v", err)
		}
	}()
	if !copied {
		t.Fatal("rename did not copy session objects")
	}
	var pending int
	if err := f.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM post_commit_jobs WHERE id=?", job.ID).Scan(&pending); err != nil {
		t.Fatal(err)
	}
	if cursor := projectProgressFixtureCursor(t, f, issue.Project.ID); cursor != seq || pending != 0 {
		t.Fatalf("coverage=%s want=%s pending=%d", cursor, seq, pending)
	}
	if got := history(next.URLKey); !reflect.DeepEqual(got, published) {
		t.Fatalf("rename overwrote committed progress at cursor %s with no pending job: points=%d want=%d", seq, len(got.ProgressHistory), len(published.ProgressHistory))
	}
}

// A replica may still have an old project copy when a worker has already
// acknowledged its job. Neither an ordinary settings change nor its optional
// team-name update owns any of the project's stored fields.
func TestProjectProgressOutboxWorkspaceEdit(t *testing.T) {
	for _, inline := range []bool{false, true} {
		name := "row"
		if inline {
			name = "inline"
		}
		t.Run(name, func(t *testing.T) {
			f, issue := scaleIssuePersistenceFixture(t, []domain.Project{{ID: "p21-project", Name: "Selected"}}, nil)
			ctx, key := t.Context(), f.data.Workspace.URLKey
			worker := scaleIssuePersistenceView(t, f, true, false)
			scaleIssuePersistenceUpdate(t, worker, key, issue, true)
			if inline {
				err := f.MutateWorkspace(WithColdWork(ctx, "inline progress fixture"), key, "test.progress_transition", "", nil, func(data *domain.Bootstrap) error {
					data.Projects = append(data.Projects, domain.Project{ID: issue.Project.ID, Name: "Second"})
					return nil
				})
				if err != nil {
					t.Fatal(err)
				}
			}
			runProjectProgressFixture(t, worker, key)
			before := scaleIssuePhysical(t, worker, key, "projects")
			projects := scaleIssueStoredProjects(t, before)
			if len(projects) == 0 || len(projects[0].ProgressHistory) == 0 || (len(before.Rows) == 0) != inline {
				t.Fatal("missing published history or unexpected storage")
			}
			next := f.data.Workspace
			next.Name += " renamed"
			updated, err := f.UpdateWorkspace(ctx, key, next)
			if err != nil || updated.Workspace.Name != next.Name {
				t.Fatalf("workspace edit: %v", err)
			}
			if !reflect.DeepEqual(before, scaleIssuePhysical(t, worker, key, "projects")) {
				t.Fatal("workspace edit rewrote the published project")
			}
		})
	}
}

func TestProjectProgressOutboxClaimAcrossRename(t *testing.T) {
	f, issue := scaleIssuePersistenceFixture(t, []domain.Project{{ID: "p21-project", Name: "Selected"}}, nil)
	ctx, old := t.Context(), f.data.Workspace
	worker := scaleIssuePersistenceView(t, f, true, false)
	scaleIssuePersistenceUpdate(t, worker, old.URLKey, issue, false)
	job := claimProjectProgressFixture(t, worker, old.URLKey)
	owner, page := prepareProgressFixturePage(t, worker, job)
	next := old
	next.URLKey = idgen.New("progress-next-")
	if _, err := f.UpdateWorkspace(ctx, old.URLKey, next); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, err := f.UpdateWorkspace(ctx, next.URLKey, old); err != nil {
			t.Errorf("restore workspace key: %v", err)
		}
	}()
	if err := worker.publishProjectProgress(ctx, job, owner, page); !errors.Is(err, ErrPostCommitLeaseLost) {
		t.Fatalf("old-key worker published after move: %v", err)
	}
	// The original lease expired on the fixture's logical clock. Its
	// replacement has the same source but must read the new key.
	replacement, err := worker.ClaimPostCommitJob(ctx, time.UnixMilli(-1).Add(progressClaimLease), progressClaimLease)
	if err != nil || replacement.ID != job.ID || replacement.Token == job.Token || replacement.Workspace != next.URLKey {
		t.Fatalf("moved job unavailable: %v", err)
	}
	if err := worker.RunProjectProgressJob(ctx, replacement); err != nil {
		t.Fatal(err)
	}
	history, err := worker.BeginProjectProgressRead(ctx, next.URLKey, "", nil, issue.Project.ID, ProjectProgressWindow{Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer history.Close()
	if pts := history.History.ProgressHistory; len(pts) != 1 || pts[0].CompletedEstimate != 7 {
		t.Fatal("the moved job did not converge")
	}
}

// Publication takes the job before it can touch the root or version rows.
// A move that has locked the root must decline a busy job, never wait on it.
func TestProjectProgressOutboxRenameBusyJob(t *testing.T) {
	f, issue := scaleIssuePersistenceFixture(t, []domain.Project{{ID: "p21-project", Name: "Selected"}}, nil)
	if f.dialect == "sqlite" {
		t.Skip("SQLite serializes writers")
	}
	ctx, key := t.Context(), f.data.Workspace.URLKey
	worker := scaleIssuePersistenceView(t, f, true, false)
	scaleIssuePersistenceUpdate(t, worker, key, issue, false)
	job := claimProjectProgressFixture(t, worker, key)
	publish, err := worker.db.BeginTx(ctx, worker.recordTxOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer publish.Rollback()
	if err := takeProgressJobs(ctx, publish, job, nil); err != nil {
		t.Fatal(err)
	}
	check, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	move, err := f.db.BeginTx(check, f.recordTxOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer move.Rollback()
	if err := lockProgressJobsForMove(check, move, key); !errors.Is(err, ErrConcurrentWrite) {
		t.Fatalf("expected a rename conflict during publication: %v", err)
	}
}
