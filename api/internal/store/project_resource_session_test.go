package store

import (
	"errors"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestPointProjectResourceSessionPolicy(t *testing.T) {
	for _, mode := range []string{"requireTwoFactor", "sessionDurationDays"} {
		t.Run(mode, func(t *testing.T) {
			f, view, workspace := coldIncrementalFixture(t)
			const id = "ci-project-05"
			_, token, err := f.createSession(t.Context(), f.data.Viewer)
			if err != nil {
				t.Fatal(err)
			}
			if err := f.BackdateSessionForTesting(t.Context(), token, 48*time.Hour); err != nil {
				t.Fatal(err)
			}
			ctx := WithProjectResourceSession(ContextWithActor(t.Context(), f.data.Viewer), token, allowProjectFixtureMethod)
			var callbacks, events int
			view.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) { events++ })
			err = pointProjectAdd(ctx, view, workspace, id, "blocked", func() error {
				callbacks++
				if callbacks > 1 {
					return nil
				}
				tx := beginFenceTx(t, f.SQLiteStore)
				var value any = true
				if mode == "sessionDurationDays" {
					value = 1
				}
				journalScalePut(t, tx, workspace, "workspaceSettings", mode, value)
				return tx.Commit()
			})
			if callbacks != 1 || events != 0 || !errors.Is(err, ErrAuthForbidden) {
				t.Fatalf("callbacks=%d events=%d denied=%t", callbacks, events, errors.Is(err, ErrAuthForbidden))
			}
			requirePointResources(t, documentPointStoredProject(t, f, id))
		})
	}
}

func allowProjectFixtureMethod(_ domain.Bootstrap, _ string, _ SessionAuthentication, enforced, matched bool) bool {
	return !enforced || matched
}
