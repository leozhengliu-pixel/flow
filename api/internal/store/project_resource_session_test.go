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

func TestPointProjectAndIssueSessionDefaults(t *testing.T) {
	f, view, workspace := coldIncrementalFixture(t)
	ctx := ContextWithActor(t.Context(), f.data.Viewer)
	_, token, err := f.createSession(ctx, f.data.Viewer)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(ctx, "UPDATE workspace_memberships SET role='member' WHERE workspace_id=? AND user_id=?", f.data.Workspace.ID, f.data.Viewer.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(ctx, "DELETE FROM workspace_metadata_records WHERE workspace_key=? AND field='workspaceSettings' AND record_key IN ('sessionDurationDays','emailAuthEnabled','googleAuthEnabled')", workspace); err != nil {
		t.Fatal(err)
	}
	want, err := view.AuthenticationPolicySettings(ctx, workspace)
	if err != nil || !want.EmailAuthEnabled || !want.GoogleAuthEnabled || want.SessionDurationDays != 30 {
		t.Fatalf("ordinary sign-in defaults: %v", err)
	}
	checks := 0
	allowed := func(data domain.Bootstrap, role string, auth SessionAuthentication, enforced, matched bool) bool {
		checks++
		got := data.WorkspaceSettings
		return role == "member" && auth.Provider == "password" && got.EmailAuthEnabled == want.EmailAuthEnabled &&
			got.GoogleAuthEnabled == want.GoogleAuthEnabled && got.SessionDurationDays == want.SessionDurationDays && (!enforced || matched)
	}
	if err := pointProjectAdd(WithProjectResourceSession(ctx, token, allowed), view, workspace, "ci-project-05", "allowed", nil); err != nil {
		t.Errorf("project: %v", err)
	}
	if checks == 0 {
		t.Fatal("project did not check the session")
	}
	checks = 0
	view = coldIncrementalReloadedView(t, f, workspace)
	p := issueCreateFixture{store: view, data: f.data, token: token, input: domain.IssueCreateInput{TeamID: f.data.Teams[0].ID, Title: "Session defaults"}}
	ctx, err = view.WithIssueCreateSession(ctx, workspace, f.data.Workspace.ID, token, p.input, allowed)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.create(ctx, nil); err != nil || checks == 0 {
		t.Fatalf("issue: checks=%d err=%v", checks, err)
	}
}
