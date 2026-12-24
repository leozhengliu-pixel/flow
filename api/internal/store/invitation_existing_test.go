package store

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestInvitationFinalCheck(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, ws := t.Context(), f.data.Workspace.ID
	const team = "invitation-final"
	createScopedTeam(t, f.SQLiteStore, f.data.Workspace.URLKey, team)
	for _, action := range []string{"accept", "revoke", "expire"} {
		t.Run(action, func(t *testing.T) {
			user := originTestMember(t, f.SQLiteStore, f.data, action+" "+ws)
			if err := f.UpdateMemberRole(ctx, ws, user.ID, "guest"); err != nil {
				t.Fatal(err)
			}
			invite, err := f.Invite(ctx, ws, f.data.Viewer.ID, user.Email, "member", []string{team})
			if err != nil {
				t.Fatal(err)
			}
			// Both requests read pending. Finish the second before the first writes.
			ran := false
			observed := WithSQLStatementObserver(ctx, func(q string) {
				if ran || !strings.Contains(q, "FROM auth_users WHERE id=") {
					return
				}
				ran = true
				switch action {
				case "accept":
					winner, err := f.AcceptInvitationWithChanges(ctx, invite.Token, user.ID)
					if err != nil || len(winner.Changes) != 1 {
						t.Fatalf("winner: %d changes, %v", len(winner.Changes), err)
					}
				case "revoke":
					if err := f.RevokeInvitation(ctx, ws, invite.ID); err != nil {
						t.Fatal(err)
					}
				case "expire":
					if _, err := f.db.ExecContext(ctx, `UPDATE workspace_invitations SET expires_at=? WHERE id=?`, formatStoredTime(time.Now().Add(-time.Hour)), invite.ID); err != nil {
						t.Fatal(err)
					}
				}
			})
			result, err := f.AcceptInvitationWithChanges(observed, invite.Token, user.ID)
			if !ran || !errors.Is(err, ErrAuthExpired) || len(result.Changes) != 0 {
				t.Fatalf("second read: ran=%v changes=%d err=%v", ran, len(result.Changes), err)
			}
			if _, found := originOf(t, f.SQLiteStore, ws, team, user.ID); found != (action == "accept") {
				t.Error("unexpected team membership")
			}
			want := "guest"
			if action == "accept" {
				want = "member"
			}
			if role, _, err := f.WorkspaceRole(ctx, ws, user.ID); err != nil || role != want {
				t.Fatalf("role %q, %v", role, err)
			}
		})
	}
}
