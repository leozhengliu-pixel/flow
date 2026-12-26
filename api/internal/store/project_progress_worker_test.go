package store

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// Claim only rows from this fixture, even on shared network databases.
func claimProjectProgressFixture(t *testing.T, view *SQLiteStore, workspace string) PostCommitJob {
	t.Helper()
	var id string
	if err := view.db.QueryRowContext(t.Context(), `SELECT id FROM post_commit_jobs WHERE workspace_key=? AND kind='project_progress' AND claim_token='' ORDER BY due_at,id LIMIT 1`, workspace).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if _, err := view.db.ExecContext(t.Context(), `UPDATE post_commit_jobs SET due_at=-1 WHERE id=?`, id); err != nil {
		t.Fatal(err)
	}
	job, err := view.ClaimPostCommitJob(t.Context(), time.UnixMilli(-1), time.Hour)
	if err != nil || job.ID != id || job.Kind != PostCommitProjectProgress || len(job.IDs) != 1 {
		t.Fatalf("claim matched=%t kind=%s ids=%d err=%v", job.ID == id, job.Kind, len(job.IDs), err)
	}
	return job
}

func runProjectProgressFixture(t *testing.T, view *SQLiteStore, workspace string) {
	t.Helper()
	if err := view.RunProjectProgressJob(t.Context(), claimProjectProgressFixture(t, view, workspace)); err != nil {
		t.Fatal(err)
	}
}

func TestProjectProgressOutboxCoalesces(t *testing.T) {
	f, issue := scaleIssuePersistenceFixture(t, []domain.Project{{ID: "p21-project", Name: "Selected"}}, nil)
	workspace := f.data.Workspace.URLKey
	view := scaleIssuePersistenceView(t, f, true, false)
	updated := scaleIssuePersistenceUpdate(t, view, workspace, issue, true)
	estimate := float64(11)
	_, err := view.UpdateIssueRecord(t.Context(), workspace, issue.ID, &updated.Version, IssueMutationScope{Payload: domain.IssueUpdateInput{Estimate: &estimate}}, func(_ *domain.Bootstrap, current *domain.Issue) error { current.Estimate = &estimate; return nil })
	if err != nil {
		t.Fatal(err)
	}
	want := scaleHead(t, f)
	job := claimProjectProgressFixture(t, view, workspace)
	var jobs int
	count := func() int {
		if err := f.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM post_commit_jobs WHERE workspace_key=? AND kind='project_progress'`, workspace).Scan(&jobs); err != nil {
			t.Fatal(err)
		}
		return jobs
	}
	if count() != 2 {
		t.Fatalf("jobs=%d", jobs)
	}
	var events, outbound int
	view.SetWebhookSink(func(_ string, _ domain.DomainEvent) { outbound++ })
	view.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) {
		if e.Type == "project.updated" && e.AggregateID == "p21-project" {
			events++
		}
	})
	lost := job
	lost.Token = "stale"
	if err := view.RunProjectProgressJob(t.Context(), lost); !errors.Is(err, ErrPostCommitLeaseLost) || count() != 2 || events != 0 {
		t.Fatalf("stale lease err=%v jobs=%d events=%d", err, jobs, events)
	}
	if err := view.RunProjectProgressJob(t.Context(), job); err != nil {
		t.Fatal(err)
	}
	if count() != 0 || events != 1 {
		t.Fatalf("jobs=%d events=%d", jobs, events)
	}
	saved := documentPointStoredProject(t, f, "p21-project")
	if len(saved.ProgressHistory) == 0 || saved.ProgressHistory[len(saved.ProgressHistory)-1].CompletedEstimate != estimate || saved.Name != "Selected" {
		t.Fatal("wrong project after replay")
	}
	var seq int64
	if err := f.db.QueryRowContext(t.Context(), `SELECT source_seq FROM project_progress_coverage WHERE workspace_id=? AND project_hash=?`, f.data.Workspace.ID, progressJobKey(f.data.Workspace.ID, "p21-project")).Scan(&seq); err != nil || strconv.FormatInt(seq, 10) != want {
		t.Fatalf("source=%d want=%s err=%v", seq, want, err)
	}
	if err := view.RunProjectProgressJob(t.Context(), job); !errors.Is(err, ErrPostCommitLeaseLost) || events != 1 {
		t.Fatalf("duplicate delivery events=%d err=%v", events, err)
	}
	if outbound != 0 {
		t.Fatalf("derived progress triggered %d outbound project mutations", outbound)
	}
	if view.MetadataWorkUsedForTesting() != 0 {
		t.Fatal("worker leaked metadata work")
	}
}

// A worker from before progress jobs existed claims every due row and fails
// the kinds it does not know. It must never see a progress job, in any state.
func TestProjectProgressHiddenFromOlderWorkers(t *testing.T) {
	f, issue := scaleIssuePersistenceFixture(t, []domain.Project{{ID: "p21-project", Name: "Selected"}}, nil)
	ctx, workspace := t.Context(), f.data.Workspace.URLKey
	view := scaleIssuePersistenceView(t, f, true, false)
	scaleIssuePersistenceUpdate(t, view, workspace, issue, true)
	hidden := func(state string) {
		t.Helper()
		// The older claim, without its LIMIT and with a clock years ahead.
		var visible, all int
		if err := f.db.QueryRowContext(ctx, `SELECT COUNT(CASE WHEN due_at<=? THEN 1 END),COUNT(*) FROM post_commit_jobs WHERE workspace_key=? AND kind=?`,
			time.Now().AddDate(100, 0, 0).UnixMilli(), workspace, PostCommitProjectProgress).Scan(&visible, &all); err != nil || visible != 0 || all != 1 {
			t.Fatalf("%s: older worker sees %d of %d progress jobs, err=%v", state, visible, all, err)
		}
	}
	hidden("queued")
	// A logical clock before other fixtures' jobs on a shared database.
	at := time.UnixMilli(-90000)
	if _, err := f.db.ExecContext(ctx, `UPDATE post_commit_jobs SET due_at=? WHERE workspace_key=? AND kind=?`, postCommitDue(PostCommitProjectProgress, at), workspace, PostCommitProjectProgress); err != nil {
		t.Fatal(err)
	}
	claim := func(now time.Time) PostCommitJob {
		t.Helper()
		job, err := view.ClaimPostCommitJob(ctx, now, time.Hour)
		if err != nil || job.Workspace != workspace || job.Kind != PostCommitProjectProgress {
			t.Fatalf("current worker claimed %q err=%v", job.Kind, err)
		}
		return job
	}
	job := claim(at)
	hidden("claimed")
	if err := view.renewProgressClaim(ctx, job, at.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	hidden("renewed")
	if err := view.RetryPostCommitJob(ctx, job, at.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	hidden("retried")
	if err := view.RunProjectProgressJob(ctx, claim(at.Add(2*time.Second))); err != nil {
		t.Fatal(err)
	}
}

func TestProjectProgressOutboxRollback(t *testing.T) {
	f, issue := scaleIssuePersistenceFixture(t, []domain.Project{{ID: "p21-project", Name: "Selected"}}, nil)
	workspace := f.data.Workspace.URLKey
	view := scaleIssuePersistenceView(t, f, true, false)
	ctx := t.Context()
	fail := errors.New("rollback after staging progress")
	seen := false
	f.db.commitHooks.Store(&commitHooks{beforeCommit: func(tx *sqlTx) {
		var jobs int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM post_commit_jobs WHERE workspace_key=? AND kind='project_progress'`, workspace).Scan(&jobs); err != nil || jobs != 1 {
			t.Fatalf("staged jobs=%d err=%v", jobs, err)
		}
		seen = true
		tx.writeErr = fail
	}})
	defer f.db.commitHooks.Store(nil)
	estimate := float64(13)
	_, err := view.UpdateIssueRecord(ctx, workspace, issue.ID, &issue.Version, IssueMutationScope{Payload: domain.IssueUpdateInput{Estimate: &estimate}}, func(_ *domain.Bootstrap, current *domain.Issue) error { current.Estimate = &estimate; return nil })
	f.db.commitHooks.Store(nil)
	if !seen || !errors.Is(err, fail) {
		t.Fatalf("before commit seen=%v err=%v", seen, err)
	}
	var count int
	if err := f.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM post_commit_jobs WHERE workspace_key=? AND kind='project_progress'`, workspace).Scan(&count); err != nil || count != 0 {
		t.Fatal(count, err)
	}
	saved, err := view.IssueRecord(ctx, workspace, issue.ID)
	if err != nil || saved.Version != issue.Version {
		t.Fatal("issue rollback failed", err)
	}
}

func TestProjectProgressOutboxWorkerRecovery(t *testing.T) {
	f, issue := scaleIssuePersistenceFixture(t, []domain.Project{{ID: "p21-project", Name: "Selected"}}, nil)
	workspace := f.data.Workspace.URLKey
	view := scaleIssuePersistenceView(t, f, true, false)
	scaleIssuePersistenceUpdate(t, view, workspace, issue, false)
	first := claimProjectProgressFixture(t, view, workspace)
	recovered, err := view.ClaimPostCommitJob(t.Context(), time.Now(), time.Minute)
	if err != nil || recovered.ID != first.ID || recovered.Token == first.Token {
		t.Fatal("claim was not recovered", err)
	}
	if err := view.RunProjectProgressJob(t.Context(), first); !errors.Is(err, ErrPostCommitLeaseLost) {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := view.RunProjectProgressJob(ctx, recovered); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if err := view.RunProjectProgressJob(t.Context(), recovered); err != nil {
		t.Fatal(err)
	}
}

// The project event must not queue for a replica refresh after commit.
// Observe the attempted admission directly. The timeout is a deadlock guard.
func TestProjectProgressOutboxBusyReplica(t *testing.T) {
	f, issue := scaleIssuePersistenceFixture(t, []domain.Project{{ID: "p21-project", Name: "Selected"}}, nil)
	workspace := f.data.Workspace.URLKey
	view := scaleIssuePersistenceView(t, f, true, false)
	scaleIssuePersistenceUpdate(t, view, workspace, issue, true)
	job := claimProjectProgressFixture(t, view, workspace)
	builds := &view.metadataResidency.reloadBuilds
	release, ok := builds.tryLock(workspace)
	if !ok {
		t.Fatal("unexpected competing refresh")
	}
	defer func() {
		if release != nil {
			release()
		}
	}()
	var events int
	view.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) {
		if e.Type == "project.updated" && e.AggregateID == issue.Project.ID {
			events++
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- view.RunProjectProgressJob(ctx, job) }()
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case err := <-done:
			if err != nil || events != 1 {
				t.Fatalf("delivery events=%d err=%v", events, err)
			}
			if got := view.MetadataWorkUsedForTesting(); got != 0 {
				t.Fatalf("retained work after delivery: %d", got)
			}
			return
		case <-tick.C:
			builds.mu.Lock()
			n := builds.locks[workspace].waiters
			builds.mu.Unlock()
			if n > 1 {
				release()
				release = nil
				err := <-done
				t.Fatalf("publisher queued behind replica refresh: waiters=%d err=%v", n, err)
			}
		case <-ctx.Done():
			release()
			release = nil
			t.Fatalf("stuck progress worker: %v", <-done)
		}
	}
}

func TestProjectProgressOutboxRenewalAndTakeover(t *testing.T) {
	f, issue := scaleIssuePersistenceFixture(t, []domain.Project{{ID: "p21-project", Name: "Selected"}}, nil)
	ctx, ws := t.Context(), f.data.Workspace.URLKey
	first := scaleIssuePersistenceView(t, f, true, false)
	second := scaleIssuePersistenceView(t, f, true, false)
	scaleIssuePersistenceUpdate(t, first, ws, issue, false)
	// Use a logical clock before other fixtures' work so there is no
	// sleeping or accidental claim of another workspace's queued task.
	at := time.UnixMilli(-60000)
	if _, err := f.db.ExecContext(ctx, `UPDATE post_commit_jobs SET due_at=? WHERE workspace_key=? AND kind=?`, at.UnixMilli(), ws, PostCommitProjectProgress); err != nil {
		t.Fatal(err)
	}
	claim, err := first.ClaimPostCommitJob(ctx, at, 210*time.Second)
	if err != nil || claim.ID == "" || claim.Workspace != ws {
		t.Fatal("missing progress claim", err)
	}
	if err := first.renewProgressClaim(ctx, claim, at.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if other, err := second.ClaimPostCommitJob(ctx, at.Add(3*time.Second), 210*time.Second); err != nil || other.ID != "" {
		t.Fatal("live claim stolen", err)
	}
	other, err := second.ClaimPostCommitJob(ctx, at.Add(4*time.Second), 210*time.Second)
	if err != nil || other.ID != claim.ID || other.Token == claim.Token {
		t.Fatal("crash recovery requires more than four seconds", err)
	}
	if err := first.renewProgressClaim(ctx, claim, at.Add(5*time.Second)); !errors.Is(err, ErrPostCommitLeaseLost) {
		t.Fatalf("renewal of stale claim: %v", err)
	}
	if err := first.RunProjectProgressJob(ctx, claim); !errors.Is(err, ErrPostCommitLeaseLost) {
		t.Fatalf("stale publication: %v", err)
	}
	if err := second.RunProjectProgressJob(ctx, other); err != nil {
		t.Fatal(err)
	}
}

func TestProjectProgressRefreshAfterBusyWriter(t *testing.T) {
	f, issue := scaleIssuePersistenceFixture(t, []domain.Project{{ID: "p21-project", Name: "Selected"}}, nil)
	ws := f.data.Workspace.URLKey
	scaleIssuePersistenceUpdate(t, scaleIssuePersistenceView(t, f, true, false), ws, issue, true)
	view := coldIncrementalReloadedView(t, f, ws)
	if view.WorkspaceNeedsRefresh(ws) {
		t.Fatal("fresh view already marked")
	}
	var wakes []string
	view.SetSaveCatchUpSink(func(key string) { wakes = append(wakes, key) }, nil)
	job := claimProjectProgressFixture(t, view, ws)
	view.writeMu.Lock()
	err := view.RunProjectProgressJob(t.Context(), job)
	view.writeMu.Unlock()
	if err != nil || !view.WorkspaceNeedsRefresh(ws) || len(wakes) != 1 || wakes[0] != ws {
		t.Fatalf("expected one wake and a pending reader refresh after progress publication: %v, %v", wakes, err)
	}
	if err := view.RefreshUnpublishedWorkspace(t.Context(), ws); err != nil || view.WorkspaceNeedsRefresh(ws) {
		t.Fatalf("reader refresh: %v", err)
	}
	history := installedProgressProject(t, view, ws, issue.Project.ID).ProgressHistory
	if len(history) == 0 || history[len(history)-1].CompletedEstimate != 7 {
		t.Fatal("reader did not see the completed estimate")
	}
}

func installedProgressProject(t *testing.T, view *SQLiteStore, ws, id string) domain.Project {
	t.Helper()
	source, err := view.retainMetadataLogicalSource(t.Context(), ws)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Release()
	installed, err := source.Select(t.Context(), MetadataRecordScope{Fields: []string{"projects"}}, 2<<20)
	if err != nil {
		t.Fatal(err)
	}
	idx := slices.IndexFunc(installed.Projects, func(item domain.Project) bool { return item.ID == id })
	if idx < 0 {
		t.Fatal("project missing")
	}
	return installed.Projects[idx]
}
