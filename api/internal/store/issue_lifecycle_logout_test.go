package store

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// Start logout at the first record lock, after the session lock. The
// scoped summary writer may have prepared its callback before opening
// the transaction, so the callback alone cannot establish this ordering.
func raceScopedLogout(t *testing.T, s *SQLiteStore, ctx context.Context, token string, write func(context.Context, func(*domain.Bootstrap) error) error) {
	t.Helper()
	if s.dialect == "sqlite" {
		t.Skip("requires independent row locks")
	}
	var account, session, records atomic.Bool
	deleting := make(chan struct{})
	done := make(chan error, 1)
	logout := WithSQLStatementObserver(t.Context(), func(query string) {
		if strings.HasPrefix(query, "DELETE FROM auth_sessions ") {
			close(deleting)
		}
	})
	ctx = WithSQLStatementObserver(ctx, func(query string) {
		switch {
		case strings.Contains(query, "FROM auth_users WHERE id=? FOR SHARE"):
			account.Store(true)
		case strings.Contains(query, "FROM auth_sessions WHERE token_hash=? AND user_id=? FOR SHARE"):
			if !account.Load() {
				t.Error("session lock preceded account lock")
			}
			session.Store(true)
		case strings.Contains(query, "FOR UPDATE") && (strings.Contains(query, "FROM issue_records") ||
			strings.Contains(query, "FROM workspace_states") || strings.Contains(query, "FROM issue_number_sequences")):
			if !session.Load() {
				t.Errorf("record lock preceded session: %s", query)
			}
			if records.CompareAndSwap(false, true) {
				go func() { done <- s.Logout(logout, token) }()
				select {
				case <-deleting:
				case err := <-done:
					done <- err
					t.Error("logout completed before the record lock")
				}
			}
		}
	})
	calls := 0
	err := write(ctx, func(*domain.Bootstrap) error {
		calls++
		return nil
	})
	if err != nil || calls != 1 || !session.Load() || !records.Load() {
		t.Fatalf("write calls=%d session=%v records=%v: %v", calls, session.Load(), records.Load(), err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestIssueLifecycleSQLSummaryLogout(t *testing.T) {
	f, view, ws := coldIncrementalFixture(t)
	actor := f.data.Viewer
	_, token, err := f.createSession(t.Context(), actor)
	if err != nil {
		t.Fatal(err)
	}
	ctx := WithProjectResourceSession(summaryEditContext(t.Context(), actor), token, allowProjectFixtureMethod)
	// Enter the scoped fallback directly, bypassing the point writer.
	ctx = context.WithValue(ctx, summaryFallbackKey{}, summaryFallback{project: summaryProjectID})
	raceScopedLogout(t, view, ctx, token, func(ctx context.Context, hook func(*domain.Bootstrap) error) error {
		summary := "Before logout"
		scope := MetadataRecordScope{Write: []RecordKey{{"projects", summaryProjectID}}}
		return view.MutateWorkspaceScopedWithAggregate(ctx, ws, "project.updated", domain.ProjectMutationInput{Summary: &summary}, scope, func(data *domain.Bootstrap) (string, error) {
			if err := hook(data); err != nil {
				return "", err
			}
			data.Projects[0].Summary = summary
			data.Projects[0].UpdatedAt = time.Now().UTC()
			return summaryProjectID, nil
		})
	})
}
