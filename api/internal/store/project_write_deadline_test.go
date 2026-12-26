package store

import (
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"flow/api/internal/domain"
)

// Only the clock changes between the two checks. Verify both sides of
// the stored deadline at the precise callback or SQL boundary.
func crossWriteDeadline(t *testing.T, deadline time.Time) {
	t.Helper()
	if !time.Now().Before(deadline) {
		t.Fatal("deadline passed before the write reached the checkpoint")
	}
	<-time.After(time.Until(deadline))
	if time.Now().Before(deadline) {
		t.Fatal("deadline has not passed")
	}
}

func TestPointProjectResourceKeyDeadline(t *testing.T) {
	synctest.Test(t, testPointProjectResourceKeyDeadline)
}

func testPointProjectResourceKeyDeadline(t *testing.T) {
	f, _, ws := coldIncrementalFixture(t)
	deadline := time.Now().UTC().Add(1500 * time.Millisecond)
	key := domain.APIKey{ID: "resource-key", CreatorID: f.data.Viewer.ID, Actor: "user", SecretHash: "test-hash", Scopes: []string{"write"}, ExpiresAt: &deadline}
	tx := beginFenceTx(t, f.SQLiteStore)
	journalScalePut(t, tx, ws, "apiKeys", key.ID, key)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	view := coldIncrementalReloadedView(t, f, ws)
	ctx := WithProjectResourceCredential(ContextWithActor(t.Context(), f.data.Viewer), key, func(*domain.Bootstrap, string, []string) bool { return true })
	if err := pointProjectAdd(ctx, view, ws, summaryProjectID, "first", nil); err != nil {
		t.Fatal(err)
	}
	calls := 0
	err := pointProjectAdd(ctx, view, ws, summaryProjectID, "second", func() error {
		calls++
		crossWriteDeadline(t, deadline)
		return nil
	})
	if calls != 1 || !errors.Is(err, ErrAuthForbidden) {
		t.Fatalf("callbacks=%d err=%v", calls, err)
	}
	requirePointResources(t, documentPointStoredProject(t, f, summaryProjectID), "first")
}

func TestProjectSummaryDurationDeadline(t *testing.T) {
	synctest.Test(t, testProjectSummaryDurationDeadline)
}

func testProjectSummaryDurationDeadline(t *testing.T) {
	f, _, ws := coldIncrementalFixture(t)
	member, token := rotationMember(t, f, true)
	view := coldIncrementalReloadedView(t, f, ws)
	write := WithProjectResourceSession(summaryEditContext(t.Context(), member), token, allowProjectFixtureMethod)
	if err := editSummary(write, view, ws, "first", nil); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(1500 * time.Millisecond)
	created := deadline.Add(-30 * 24 * time.Hour)
	if _, err := f.db.ExecContext(t.Context(), "UPDATE auth_sessions SET created_at=? WHERE token_hash=?", formatStoredTime(created), tokenHash(token)); err != nil {
		t.Fatal(err)
	}
	staged := false
	ctx := WithSQLStatementObserver(t.Context(), func(q string) {
		if strings.HasPrefix(q, "INSERT INTO domain_events") {
			crossWriteDeadline(t, deadline)
			staged = true
		}
	})
	write = WithProjectResourceSession(summaryEditContext(ctx, member), token, allowProjectFixtureMethod)
	err := editSummary(write, view, ws, "second", nil)
	if !staged || !errors.Is(err, ErrAuthForbidden) {
		t.Fatalf("event staged=%t err=%v", staged, err)
	}
	if got := documentPointStoredProject(t, f, summaryProjectID).Summary; got != "first" {
		t.Fatalf("stored summary %q", got)
	}
}
