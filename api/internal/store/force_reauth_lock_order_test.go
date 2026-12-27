package store

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestForceReauthLockOrder(t *testing.T) {
	for _, race := range []bool{false, true} {
		name := "account"
		if race {
			name = "sessions"
		}
		t.Run(name, func(t *testing.T) {
			f, _, ws := lockOrderFixture(t)
			if f.dialect == "sqlite" {
				t.Skip("one writer")
			}
			ctx, user := t.Context(), f.data.Viewer
			// Use two fixture sessions inserted in reverse token order.
			first, second := ws+"-first", ws+"-second"
			if tokenHash(first) < tokenHash(second) {
				first, second = second, first
			}
			now := time.Now().UTC()
			for _, token := range []string{first, second} {
				if _, err := f.db.ExecContext(ctx, "INSERT INTO auth_sessions(token_hash,user_id,expires_at,created_at,last_seen_at) VALUES(?,?,?,?,?)", tokenHash(token), user.ID, formatStoredTime(now.Add(time.Hour)), formatStoredTime(now), formatStoredTime(now)); err != nil {
					t.Fatal(err)
				}
				if valid, err := f.SessionValid(ctx, token, user.ID); err != nil || !valid {
					t.Fatalf("fixture session valid=%v err=%v", valid, err)
				}
			}
			code, err := f.createAuthToken(ctx, user.ID, "login", time.Hour)
			if err != nil {
				t.Fatal(err)
			}
			login := func() error { _, _, err := f.LoginWithAuthToken(ctx, user.Email, code, true); return err }
			session := func(token string) rowLock {
				return rowLock{"SELECT token_hash FROM auth_sessions WHERE token_hash=?", []any{tokenHash(token)}}
			}
			if !race {
				requireLockOrder(t, f, rowLock{"SELECT id FROM auth_users WHERE id=?", []any{user.ID}}, session(first), login)
			} else {
				if f.dialect == "mysql" {
					requireLockRace(t, f, session(first), epochRow(f), " FOR SHARE", login)
				} else {
					requireLockRace(t, f, session(second), session(first), " FOR UPDATE", login)
				}
			}
			for _, token := range []string{first, second} {
				if valid, err := f.SessionValid(ctx, token, user.ID); err != nil || valid {
					t.Fatalf("prior session valid=%v err=%v", valid, err)
				}
			}
		})
	}
}

func TestMySQLAccountTriggerLockOrder(t *testing.T) {
	if journalScaleDatabaseConfig(t).Driver != "mysql" {
		t.Skip("MySQL triggers")
	}
	f, _, ws := lockOrderFixture(t)
	ctx, user := t.Context(), f.data.Viewer
	other, err := f.CreateWorkspace(ContextWithActor(ctx, user), "Lock order", ws+"-other", "us")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := f.DeleteWorkspace(ctx, other.Workspace.URLKey); err != nil {
			t.Error(err)
		}
	}()
	low, high := min(f.data.Workspace.ID, other.Workspace.ID), max(f.data.Workspace.ID, other.Workspace.ID)
	if _, err := f.db.ExecContext(ctx, "UPDATE workspace_memberships SET status='suspended' WHERE user_id=? AND workspace_id=?", user.ID, low); err != nil {
		t.Fatal(err)
	}
	epoch := func(id string) rowLock {
		return rowLock{"SELECT epoch FROM workspace_authz_epochs WHERE workspace_id=?", []any{id}}
	}
	update := func(email string) error {
		_, err := f.UpdateMemberIdentity(ctx, user.ID, "Lock order", "order", email)
		return err
	}
	t.Run("ordered", func(t *testing.T) {
		requireLockOrder(t, f, epoch(low), epoch(high), func() error { return update("new-" + user.Email) })
	})
	t.Run("two writers", func(t *testing.T) {
		requireLockRace(t, f, epoch(low), epoch(high), " FOR UPDATE", func() error { return update("next-" + user.Email) })
	})
	for _, spec := range recordJournalTriggerSpecs("mysql") {
		if spec.table != "auth_users" && spec.table != "auth_sessions" && spec.table != "auth_session_security" {
			continue
		}
		if !strings.Contains(spec.body, "ORDER BY CAST(workspace_id AS BINARY)") {
			t.Errorf("missing workspace order in %s", spec.name)
		}
		if f.RecordJournalCapture() == RecordJournalCaptureTriggers {
			var body string
			if err := f.db.QueryRowContext(ctx, "SELECT action_statement FROM information_schema.triggers WHERE trigger_schema=DATABASE() AND trigger_name=?", spec.name).Scan(&body); err != nil || body != mysqlRecordJournalTriggerBody(spec) {
				t.Errorf("installed trigger %s: %v", spec.name, err)
			}
		}
	}
}

func TestForceReauthDeleteError(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, user := t.Context(), f.data.Viewer
	_, old, err := f.createSession(ctx, user)
	if err != nil {
		t.Fatal(err)
	}
	code, err := f.createAuthToken(ctx, user.ID, "login", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	failed := errors.New("session deletion refused")
	deleting := false
	ctx = WithSQLStatementObserver(ctx, func(q string) {
		if strings.HasPrefix(q, "DELETE FROM auth_sessions WHERE user_id=") {
			deleting = true
		}
	})
	f.db.commitHooks.Store(&commitHooks{beforeCommit: func(tx *sqlTx) {
		if deleting {
			tx.writeErr = failed
			deleting = false
		}
	}})
	defer f.db.commitHooks.Store(nil)
	_, _, err = f.LoginWithAuthToken(ctx, user.Email, code, true)
	if !errors.Is(err, failed) {
		t.Fatalf("expected delete error, got %v", err)
	}
	if valid, err := f.SessionValid(ctx, old, user.ID); err != nil || !valid {
		t.Fatalf("rollback: valid=%t err=%v", valid, err)
	}
}

func TestForceReauthChatOrder(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, user := t.Context(), f.data.Viewer
	if _, _, err := f.createSession(ctx, user); err != nil {
		t.Fatal(err)
	}
	code, err := f.createAuthToken(ctx, user.ID, "login", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	chat, sessions := false, false
	ctx = WithSQLStatementObserver(ctx, func(q string) {
		if strings.HasPrefix(q, "DELETE FROM chat_identities WHERE user_id=") {
			chat = true
		}
		if strings.HasPrefix(q, "DELETE FROM auth_sessions WHERE user_id=") {
			if !chat {
				t.Error("session deletion preceded chat revocation")
			}
			sessions = true
		}
	})
	if _, _, err := f.LoginWithAuthToken(ctx, user.Email, code, true); err != nil || !sessions {
		t.Fatalf("sessions deleted=%t: %v", sessions, err)
	}
}
