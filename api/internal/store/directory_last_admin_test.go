package store

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestSCIMLastAdmin(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, ws := t.Context(), f.data.Workspace.ID
	input := SCIMUserInput{UserName: ws + "-admin@example.test", Role: "admin", RoleExplicit: true, Active: true}
	account, err := f.CreateSCIMUser(ctx, ws, input)
	if err != nil {
		t.Fatal(err)
	}
	id := account.User.ID
	check := func() {
		t.Helper()
		input.Active = false
		if _, err := f.UpdateSCIMUser(ctx, ws, id, input); !errors.Is(err, ErrLastAdmin) {
			t.Fatalf("suspend: %v", err)
		}
		if _, err := f.DeprovisionSCIMUser(ctx, ws, id); !errors.Is(err, ErrLastAdmin) {
			t.Fatalf("remove: %v", err)
		}
		if got, err := f.SCIMUser(ctx, ws, id); err != nil || !got.Active() || got.Role != "admin" {
			t.Fatalf("remaining admin: active %v role %q, %v", got.Active(), got.Role, err)
		}
	}
	if err := f.SuspendMember(ctx, ws, f.data.Viewer.ID); err != nil {
		t.Fatal(err)
	}
	check()
	if err := f.ResumeMember(ctx, ws, f.data.Viewer.ID); err != nil {
		t.Fatal(err)
	}
	other, err := f.CreateWorkspace(ContextWithActor(ctx, account.User), "Other", f.data.Workspace.URLKey+"-other", "us")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := f.DeleteWorkspace(context.WithoutCancel(ctx), other.Workspace.URLKey); err != nil {
			t.Error(err)
		}
	}()
	locks := 0
	observed := WithSQLStatementObserver(ctx, func(q string) {
		if strings.Contains(q, "FROM workspace_states WHERE workspace_id=") && strings.Contains(q, "workspace_key,") {
			locks++
		}
		if strings.Contains(q, "FROM workspace_states w WHERE w.workspace_id=? OR EXISTS") {
			t.Error("checked other workspaces")
		}
	})
	if _, err := f.UpdateSCIMUser(observed, ws, id, input); err != nil {
		t.Fatalf("suspend with personal workspace: %v", err)
	}
	if locks != 1 {
		t.Fatalf("workspace reads: %d", locks)
	}
	input.Active = true
	if _, err := f.UpdateSCIMUser(ctx, ws, id, input); err != nil {
		t.Fatal(err)
	}
	if _, err := f.DeprovisionSCIMUser(ctx, ws, id); err != nil {
		t.Fatalf("delete with personal workspace: %v", err)
	}
	if err := f.EnsureWorkspaceMembership(ctx, other.Workspace.ID, f.data.Viewer.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.UpdateMemberRole(ctx, other.Workspace.ID, f.data.Viewer.ID, "admin"); err != nil {
		t.Fatal(err)
	}
	if err := f.SuspendMember(ctx, other.Workspace.ID, f.data.Viewer.ID); !errors.Is(err, ErrLastAdmin) {
		t.Errorf("other workspace: %v", err)
	}
}

func TestSCIMLinkedDeparture(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, ws := t.Context(), f.data.Workspace.ID
	user := originTestMember(t, f.SQLiteStore, f.data, "Linked "+ws)
	if _, err := f.CreateSCIMUser(ctx, ws, SCIMUserInput{UserName: user.Email, Active: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.DeprovisionSCIMUser(ctx, ws, user.ID); err != nil {
		t.Fatal(err)
	}
	if got, err := f.UserByID(ctx, user.ID); err != nil || !got.Active {
		t.Errorf("linked account: active %v, %v", got.Active, err)
	}
}

func TestInvitationAccountErasure(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, ws := t.Context(), f.data.Workspace.ID
	user, _, err := f.Register(ctx, "Returning", ws+"-return@example.test", "test-password")
	if err != nil {
		t.Fatal(err)
	}
	invitation, err := f.Invite(ctx, ws, f.data.Viewer.ID, user.Email, "owner", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.createSession(ctx, user); err != nil {
		t.Fatal(err)
	}
	var accepted, locked, sessions, security bool
	observed := WithSQLStatementObserver(ctx, func(q string) {
		// Accept just before the account lock. SQLite takes its writer
		// after email ledger setup and before reading the account.
		beforeLock := strings.Contains(q, "FROM auth_users WHERE id=")
		if f.dialect == "sqlite" {
			beforeLock = strings.HasPrefix(q, "CREATE TABLE IF NOT EXISTS auth_email_events")
		}
		if !accepted && beforeLock {
			accepted = true
			if _, err := f.AcceptInvitation(ctx, invitation.Token, user.ID); err != nil {
				t.Fatal(err)
			}
			if err := f.SuspendMember(ctx, ws, f.data.Viewer.ID); err != nil {
				t.Fatal(err)
			}
		}
		if strings.Contains(q, "FROM auth_users") && strings.Contains(q, "FOR UPDATE") || strings.HasPrefix(q, "UPDATE record_journal_context") {
			locked = true
		}
		if strings.Contains(q, "FROM auth_sessions") && strings.Contains(q, "ORDER BY "+rowLockOrder(f.dialect, "token_hash")+" FOR UPDATE") {
			if !locked {
				t.Error("session locks before account lock")
			}
			sessions = true
		}
		if strings.Contains(q, "FROM auth_session_security") && strings.Contains(q, "ORDER BY "+rowLockOrder(f.dialect, "token_hash")+" FOR UPDATE") {
			security = sessions
		}
		if strings.Contains(q, "FROM workspace_memberships") && !security && f.dialect != "sqlite" {
			t.Error("membership read before session and security locks")
		}
		if strings.Contains(q, "FROM workspace_memberships") && !locked && f.dialect != "sqlite" {
			t.Error("membership read before account lock")
		}
	})
	if err := f.EraseAccount(observed, user.ID); !accepted || !errors.Is(err, ErrLastAdmin) {
		t.Fatalf("accepted %v, erase: %v", accepted, err)
	}
	if got, err := f.UserByID(ctx, user.ID); err != nil || !got.Active || got.Deleted {
		t.Fatal("accepted owner missing")
	}

	// A directory account may still have its address when it is disabled.
	other, _, err := f.Register(ctx, "Leaving", ws+"-leaving@example.test", "test-password")
	if err != nil {
		t.Fatal(err)
	}
	offer, err := f.Invite(ctx, ws, user.ID, other.Email, "admin", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(ctx, "UPDATE auth_users SET active=0 WHERE id=?", other.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.AcceptInvitation(ctx, offer.Token, other.ID); !errors.Is(err, ErrAuthExpired) {
		t.Fatalf("disabled account: %v", err)
	}
}

func TestSCIMViewerBeforeProfile(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, ws := t.Context(), f.data.Workspace.ID
	input := SCIMUserInput{UserName: ws + "-next@example.test", Active: true, Role: "admin", RoleExplicit: true}
	next, err := f.CreateSCIMUser(ctx, ws, input)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.SuspendMember(ctx, ws, f.data.Viewer.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.ResumeMember(ctx, ws, f.data.Viewer.ID); err != nil {
		t.Fatal(err)
	}
	viewer, profile := false, false
	observed := WithSQLStatementObserver(ctx, func(q string) {
		if strings.Contains(q, "SELECT u.id,u.email,u.name,u.display_name,u.avatar_url,u.email_verified_at") && strings.Contains(q, "m.user_id<>?") {
			viewer = true
		}
		if strings.HasPrefix(q, "UPDATE auth_users SET email=") {
			profile = true
			if !viewer {
				t.Error("expected viewer replacement before profile")
			}
		}
	})
	input.Active = false
	if _, err := f.UpdateSCIMUser(observed, ws, next.User.ID, input); err != nil {
		t.Fatal(err)
	}
	if !viewer || !profile {
		t.Fatalf("viewer %v, profile %v", viewer, profile)
	}
}
