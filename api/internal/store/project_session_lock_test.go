package store

import (
	"errors"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestProjectSessionLock(t *testing.T) {
	t.Run("project_session_clock_and_local_update", func(t *testing.T) {

		f, view, ws := coldIncrementalFixture(t)
		member, token := rotationMember(t, f, true)
		expires := time.Now().Add(400 * time.Millisecond)
		if _, err := f.db.ExecContext(t.Context(), "UPDATE auth_sessions SET expires_at=? WHERE token_hash=?", formatStoredTime(expires), tokenHash(token)); err != nil {
			t.Fatal(err)
		}
		const id = "ci-project-05"
		edited, locks, slept, summary := false, 0, false, "ExpiredLate"
		ctx := WithSQLStatementObserver(t.Context(), func(query string) {
			if !edited {
				return
			}
			if strings.HasPrefix(query, "SELECT expires_at FROM auth_sessions WHERE token_hash=? AND user_id=?") {
				locks++
			}
			// Wait past expiry after lockActor+lockPolicy (when domain_events inserts),
			// right before the end-of-commit in-memory clock check.
			if !slept && strings.Contains(query, "INSERT INTO domain_events") {
				slept = true
				time.Sleep(time.Until(expires) + 80*time.Millisecond)
			}
		})
		write := WithProjectResourceSession(summaryEditContext(ctx, member), token, allowProjectFixtureMethod)
		_, err := view.TryProjectSummary(write, ws, f.data.Workspace.ID, id, domain.ProjectMutationInput{Summary: &summary}, MetadataRecordScope{Write: []RecordKey{{"projects", id}}}, func(data *domain.Bootstrap) error {
			edited = true
			data.Projects[0].Summary = summary
			return nil
		})
		if !errors.Is(err, ErrAuthForbidden) || locks != 1 || !slept {
			t.Fatalf("err=%v locks=%d slept=%t (want ErrAuthForbidden, locks=1, slept=true)", err, locks, slept)
		}
		if got := documentPointStoredProject(t, f, id).Summary; got == summary {
			t.Fatalf("expired session committed summary %q", got)
		}

		// Local update to auth_sessions invalidates session reuse.
		tx, err := f.db.BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		tx.projectSession = &lockedProjectSession{tokenHash(token), member.ID, time.Now().Add(time.Hour)}
		if _, ok := tx.projectSessionExpiry(token, "another"); ok {
			t.Fatal("other actor matched")
		}
		if _, ok := tx.projectSessionExpiry("another", member.ID); ok {
			t.Fatal("other session matched")
		}
		if _, ok := tx.projectSessionExpiry(token, member.ID); !ok {
			t.Fatal("expected session reuse=true before local update")
		}
		if _, err := tx.ExecContext(t.Context(), "UPDATE auth_sessions SET expires_at=? WHERE token_hash=?", formatStoredTime(time.Now().Add(2*time.Hour)), tokenHash(token)); err != nil {
			t.Fatal(err)
		}
		if _, ok := tx.projectSessionExpiry(token, member.ID); ok {
			t.Fatal("expected session reuse=false after local auth_sessions update")
		}
		tx.projectSession = &lockedProjectSession{tokenHash(token), member.ID, time.Now().Add(time.Hour)}
		if err := tx.Rollback(); err != nil {
			t.Fatal(err)
		}
		if _, ok := tx.projectSessionExpiry(token, member.ID); ok {
			t.Fatal("rolled back session lock reused")
		}
	})
}
