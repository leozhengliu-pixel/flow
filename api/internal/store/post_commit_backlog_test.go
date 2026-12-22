//go:build loadtest

package store

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestPostCommitBacklogSample(t *testing.T) {
	config := preparationDatabase(t)
	repo := openPreparationDatabase(t, config)
	defer func() { repo.Close() }()
	now := time.Unix(1700000000, 0)
	const workspace = "alpha"
	check := func(at time.Time, want PostCommitBacklog) {
		t.Helper()
		got, err := repo.SamplePostCommitBacklog(t.Context(), workspace, at)
		if err != nil || got == nil || *got != want || got.Drained() != (want.Total == 0) {
			t.Fatalf("backlog=%+v err=%v want=%+v", got, err, want)
		}
	}
	claim := func(at time.Time, attempts int) PostCommitJob {
		t.Helper()
		job, err := repo.ClaimPostCommitJob(t.Context(), at, 10*time.Second)
		if err != nil || job.Workspace != workspace || job.Token == "" || job.Attempts != attempts {
			t.Fatalf("claim attempt %d: %v", attempts, err)
		}
		return job
	}
	check(now, PostCommitBacklog{})
	enqueueBacklog(t, repo, "ALPHA", "other", now.Add(time.Hour))
	check(now, PostCommitBacklog{})
	enqueueBacklog(t, repo, workspace, "one", now.Add(-time.Second), now.Add(time.Minute))
	check(now, PostCommitBacklog{Total: 2, Due: 1, OldestOverdueMs: 1000})
	first := claim(now, 1)
	check(now, PostCommitBacklog{Total: 2, Leased: 1})

	// Simulate the first worker stopping after its claim. Reopen the same
	// database, then advance the clock to the exact lease boundary.
	if err := repo.Close(); err != nil {
		t.Fatal(err)
	}
	repo = openPreparationDatabase(t, config)
	expiry := now.Add(10 * time.Second)
	check(expiry, PostCommitBacklog{Total: 2, Due: 1, ExpiredLeases: 1})
	check(expiry.Add(250*time.Millisecond), PostCommitBacklog{Total: 2, Due: 1, ExpiredLeases: 1, OldestOverdueMs: 250})
	second := claim(expiry.Add(time.Second), 2)
	if second.ID != first.ID || first.Token == second.Token {
		t.Fatal("expected the same job with a different lease")
	}
	if err := repo.RetryPostCommitJob(t.Context(), first, now); !errors.Is(err, ErrPostCommitLeaseLost) {
		t.Fatalf("stale retry: %v", err)
	}
	if err := repo.FinishPostCommitJob(t.Context(), first); !errors.Is(err, ErrPostCommitLeaseLost) {
		t.Fatalf("stale completion: %v", err)
	}
	check(expiry.Add(time.Second), PostCommitBacklog{Total: 2, Leased: 1})
	retry := now.Add(20 * time.Second)
	if err := repo.RetryPostCommitJob(t.Context(), second, retry); err != nil {
		t.Fatal(err)
	}
	check(retry.Add(-time.Millisecond), PostCommitBacklog{Total: 2, RetryPending: 1})
	check(retry, PostCommitBacklog{Total: 2, Due: 1, RetryPending: 1})
	third := claim(retry, 3)
	if third.ID != first.ID {
		t.Fatal("retried the wrong job")
	}
	if err := repo.FinishPostCommitJob(t.Context(), third); err != nil {
		t.Fatal(err)
	}
	check(retry, PostCommitBacklog{Total: 1})
	if err := repo.FinishPostCommitJob(t.Context(), claim(now.Add(time.Minute), 1)); err != nil {
		t.Fatal(err)
	}
	check(now.Add(time.Minute), PostCommitBacklog{})
	if got, err := repo.SamplePostCommitBacklog(t.Context(), "ALPHA", now); err != nil || got == nil || got.Total != 1 {
		t.Fatalf("other workspace changed: %+v err=%v", got, err)
	}
}

func TestPostCommitBacklogBound(t *testing.T) {
	repo := openPreparationDatabase(t, preparationDatabase(t))
	defer repo.Close()
	now := time.Unix(1700000000, 0)
	statements := 0
	var statement string
	var args []any
	ctx := WithSQLStatementArgsObserverForTesting(t.Context(), func(q string, values []any) {
		statements++
		statement, args = q, values
		if !strings.HasPrefix(q, "SELECT") || !strings.Contains(q, "LIMIT ?") || strings.Contains(q, "ORDER BY") ||
			strings.Contains(q, "FOR UPDATE") || strings.Contains(q, "data") {
			t.Fatal("expected a bounded, read-only sample without payloads or sorting")
		}
	})
	due := make([]time.Time, postCommitBacklogLimit)
	for i := range due {
		due[i] = now
	}
	enqueueBacklog(t, repo, "alpha", "full", due...)
	got, err := repo.SamplePostCommitBacklog(ctx, "alpha", now)
	if err != nil || statements != 1 || got == nil || got.Total != postCommitBacklogLimit || got.Due != got.Total || got.Truncated {
		t.Fatalf("complete sample=%+v err=%v", got, err)
	}
	enqueueBacklog(t, repo, "alpha", "overflow", now, now)
	got, err = repo.SamplePostCommitBacklog(ctx, "alpha", now)
	if err != nil || statements != 2 || got == nil || got.Total != postCommitBacklogLimit+1 || !got.Truncated || got.Drained() {
		t.Fatalf("truncated sample=%+v err=%v", got, err)
	}

	// Probe a sparse workspace beside a saturated one. No ordering or
	// payload fetch should be needed to visit just the sparse workspace.
	enqueueBacklog(t, repo, "beta", "sparse", now)
	if repo.dialect == "postgres" {
		if _, err := repo.db.ExecContext(t.Context(), "ANALYZE post_commit_jobs"); err != nil {
			t.Fatal(err)
		}
	}
	got, err = repo.SamplePostCommitBacklog(ctx, "beta", now)
	if err != nil || statements != 3 || got == nil || got.Total != 1 || got.Truncated {
		t.Fatalf("sparse sample=%+v err=%v", got, err)
	}
	scaleAssertPlan(t, repo, statement, args, "post_commit_workspace_idx")

	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	got, err = repo.SamplePostCommitBacklog(cancelled, "alpha", now)
	if !errors.Is(err, context.Canceled) || got != nil || got.Drained() {
		t.Fatalf("cancelled sample=%+v err=%v", got, err)
	}
	if got, err = repo.SamplePostCommitBacklog(t.Context(), "", now); err == nil || got != nil {
		t.Fatal("missing workspace returned a sample")
	}
	if err := repo.Close(); err != nil {
		t.Fatal(err)
	}
	if got, err = repo.SamplePostCommitBacklog(t.Context(), "alpha", now); err == nil || got != nil || got.Drained() {
		t.Fatal("closed database reported a successful sample")
	}
}

func enqueueBacklog(t *testing.T, repo *SQLiteStore, workspace, event string, times ...time.Time) {
	t.Helper()
	ctx, plan := WithPostCommitPlan(t.Context(), "issue.updated")
	for _, due := range times {
		plan.Add(PostCommitJob{Kind: PostCommitDiscard, AvailableAt: due})
	}
	tx, err := repo.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := persistPostCommitWork(ctx, tx, domainEventRow{WorkspaceKey: workspace, ID: event, Type: "issue.updated"}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}
