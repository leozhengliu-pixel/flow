package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestStandaloneProjectSummary(t *testing.T) {
	checkStandaloneWrite(t, 1, 1, func(t *testing.T, f standaloneFixture) func(context.Context) error {
		return func(ctx context.Context) error {
			write := WithProjectResourceSession(summaryEditContext(ctx, f.data.Viewer), f.token, allowProjectFixtureMethod)
			return editSummary(write, f.view, f.ws, "new summary", nil)
		}
	})
}

func TestStandaloneSummaryInterleaving(t *testing.T) {
	for _, change := range []string{"logout", "membership", "second edit"} {
		t.Run(change, func(t *testing.T) {
			f := newStandaloneFixture(t)
			actor, token := rotationMember(t, f.scaleFixture, true)
			view := coldIncrementalReloadedView(t, f.scaleFixture, f.ws)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			write := WithProjectResourceSession(summaryEditContext(ctx, actor), token, allowProjectFixtureMethod)
			calls := 0
			err := editSummary(write, view, f.ws, "outer", func(data *domain.Bootstrap) error {
				calls++
				if calls > 1 {
					if change != "second edit" || data.Projects[0].Summary != "inner" {
						t.Fatal("unexpected callback retry")
					}
					return nil
				}
				switch change {
				case "logout":
					return f.Logout(ctx, token)
				case "membership":
					_, err := f.db.ExecContext(ctx, "UPDATE workspace_memberships SET status='suspended' WHERE workspace_id=? AND user_id=?", f.data.Workspace.ID, actor.ID)
					return err
				default:
					return editSummary(summaryEditContext(ctx, f.data.Viewer), view, f.ws, "inner", nil)
				}
			})
			stored := documentPointStoredProject(t, f.scaleFixture, summaryProjectID)
			if change == "second edit" {
				if err != nil || calls != 2 || stored.Summary != "outer" {
					t.Fatalf("calls=%d summary=%q err=%v", calls, stored.Summary, err)
				}
			} else if calls != 1 || stored.Summary == "outer" || !(errors.Is(err, ErrAuthForbidden) || errors.Is(err, ErrResourceAccessChanged)) {
				t.Fatalf("calls=%d summary=%q err=%v", calls, stored.Summary, err)
			}
		})
	}
}
