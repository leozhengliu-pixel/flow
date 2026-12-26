package store

import (
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestIdentityWritersLockEpochLast(t *testing.T) {
	member := func(f scaleFixture, user string) rowLock {
		return rowLock{"SELECT user_id FROM workspace_memberships WHERE workspace_id=? AND user_id=?", []any{f.data.Workspace.ID, user}}
	}
	account := func(user string) rowLock { return rowLock{"SELECT id FROM auth_users WHERE id=?", []any{user}} }
	team := func(f scaleFixture, team, user string) rowLock {
		return rowLock{"SELECT user_id FROM team_memberships WHERE workspace_id=? AND team_id=? AND user_id=?", []any{f.data.Workspace.ID, team, user}}
	}
	join := func(t *testing.T, f scaleFixture, email string) domain.User {
		t.Helper()
		user, _, err := f.Register(t.Context(), "Lock order", email, "test-password")
		if err != nil {
			t.Fatal(err)
		}
		now := formatStoredTime(time.Now())
		if _, err := f.db.ExecContext(t.Context(), `INSERT INTO workspace_memberships(workspace_id,user_id,role,status,joined_at,last_seen_at) VALUES(?,?,'member','active',?,?)`, f.data.Workspace.ID, user.ID, now, now); err != nil {
			t.Fatal(err)
		}
		if _, err := f.db.ExecContext(t.Context(), `INSERT INTO team_memberships(workspace_id,team_id,user_id,role,joined_at,origin) VALUES(?,?,?,'member',?,'manual')`, f.data.Workspace.ID, f.data.Teams[0].ID, user.ID, now); err != nil {
			t.Fatal(err)
		}
		return user
	}
	t.Run("removal", func(t *testing.T) {
		f, _, _ := lockOrderFixture(t)
		user := join(t, f, "removal@example.test")
		requireLockOrder(t, f, member(f, user.ID), epochRow(f), func() error {
			return f.RemoveMember(t.Context(), f.data.Workspace.ID, user.ID)
		})
	})
	t.Run("invitation", func(t *testing.T) {
		f, _, _ := lockOrderFixture(t)
		user := join(t, f, "invitation@example.test")
		id := f.data.Teams[0].ID
		invitation, err := f.Invite(t.Context(), f.data.Workspace.ID, f.data.Viewer.ID, user.Email, "admin", []string{id})
		if err != nil {
			t.Fatal(err)
		}
		// An existing manual grant still participates in the invitation.
		// Check the keys as well as the database-wide wait counter.
		locked := false
		ctx := WithSQLStatementArgsObserverForTesting(t.Context(), func(q string, args []any) {
			if strings.Contains(q, "FROM team_memberships") && strings.HasSuffix(q, " FOR UPDATE") {
				locked = strings.Contains(q, "ORDER BY "+rowLockOrder(f.dialect, "team_id,user_id")) &&
					slices.Contains(args, any(f.data.Viewer.ID)) && slices.Contains(args, any(user.ID)) && slices.Contains(args, any(id))
			}
			if strings.HasPrefix(q, "INSERT INTO team_memberships") && !locked {
				t.Error("invitation wrote before locking the existing team grant")
			}
		})
		requireLockOrder(t, f, team(f, id, user.ID), epochRow(f), func() error {
			_, err := f.AcceptInvitation(ctx, invitation.Token, user.ID)
			return err
		})
		if grant, found := originOf(t, f.SQLiteStore, f.data.Workspace.ID, id, user.ID); !locked || !found || grant.Role != "member" || grant.Origin != domain.TeamMemberOriginManual {
			t.Errorf("existing grant: locked=%v found=%v role=%q origin=%q", locked, found, grant.Role, grant.Origin)
		}
	})
	t.Run("team change", func(t *testing.T) {
		f, _, _ := lockOrderFixture(t)
		user := join(t, f, "team-change@example.test")
		id := f.data.Teams[0].ID
		requireLockOrder(t, f, member(f, user.ID), team(f, id, user.ID), func() error {
			_, err := f.ChangeTeamMembership(t.Context(), TeamMembershipChangeRequest{WorkspaceID: f.data.Workspace.ID, TeamID: id, UserID: user.ID})
			return err
		})
	})
	t.Run("deprovisioning", func(t *testing.T) {
		f, _, _ := lockOrderFixture(t)
		user, err := f.ProvisionSCIMUser(t.Context(), f.data.Workspace.ID, "lock-order", "lock-order", "Lock order", "lock-order@example.test", "", "member", true)
		if err != nil {
			t.Fatal(err)
		}
		requireLockOrder(t, f, member(f, user.User.ID), epochRow(f), func() error {
			_, err := f.DeprovisionSCIMUser(t.Context(), f.data.Workspace.ID, user.User.ID)
			return err
		})
	})
	t.Run("group sync", func(t *testing.T) {
		f, _, _ := lockOrderFixture(t)
		ctx, workspaceID, id := t.Context(), f.data.Workspace.ID, f.data.Teams[0].ID
		var users [2]string
		for i, name := range []string{"group-leaver", "group-joiner"} {
			user, err := f.ProvisionSCIMUser(ctx, workspaceID, name, name, name, name+"@example.test", "", "member", true)
			if err != nil {
				t.Fatal(err)
			}
			users[i] = user.User.ID
		}
		group, err := f.CreateSCIMGroup(ctx, workspaceID, "lock-order", "Lock order", "")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.ReplaceSCIMGroupMembers(ctx, workspaceID, group.ID, users[:1]); err != nil {
			t.Fatal(err)
		}
		if err := f.SyncSCIMGroupTeam(ctx, workspaceID, group.ID, id); err != nil {
			t.Fatal(err)
		}
		if _, err := f.ReplaceSCIMGroupMembers(ctx, workspaceID, group.ID, users[1:]); err != nil {
			t.Fatal(err)
		}
		requireLockOrder(t, f, team(f, id, users[0]), epochRow(f), func() error {
			return f.SyncSCIMGroupTeam(ctx, workspaceID, group.ID, id)
		})
	})
	t.Run("uninstall", func(t *testing.T) {
		f, _, workspace := lockOrderFixture(t)
		ctx := WithColdWork(ContextWithActor(t.Context(), f.data.Viewer), "lock order fixture")
		app, err := f.InstallApplication(ctx, workspace, domain.ApplicationInstallation{ClientID: "lock-order", Name: "Lock order", InstalledBy: f.data.Viewer.ID,
			Scopes: []string{"read", "write"}, TeamIDs: []string{f.data.Teams[0].ID}, Active: true}, "secret")
		if err != nil {
			t.Fatal(err)
		}
		requireLockOrder(t, f, account(app.UserID), team(f, f.data.Teams[0].ID, app.UserID), func() error {
			_, err := f.UninstallApplication(ctx, workspace, app.ID)
			return err
		})
	})
	t.Run("password change", func(t *testing.T) {
		f, _, _ := lockOrderFixture(t)
		user := join(t, f, "password-change@example.test")
		_, token, err := f.createSession(t.Context(), user)
		if err != nil {
			t.Fatal(err)
		}
		requireLockOrder(t, f, account(user.ID), rowLock{"SELECT token_hash FROM auth_sessions WHERE token_hash=?", []any{tokenHash(token)}}, func() error {
			return f.setPassword(t.Context(), user.ID, "", "new-test-password", "", "")
		})
	})
	t.Run("account erasure", func(t *testing.T) {
		f, _, _ := lockOrderFixture(t)
		user, _, err := f.Register(t.Context(), "Lock order", "erasure@example.test", "test-password")
		if err != nil {
			t.Fatal(err)
		}
		_, token, err := f.createSession(t.Context(), user)
		if err != nil {
			t.Fatal(err)
		}
		requireLockOrder(t, f, account(user.ID), rowLock{"SELECT token_hash FROM auth_sessions WHERE token_hash=?", []any{tokenHash(token)}}, func() error {
			return f.EraseAccount(t.Context(), user.ID)
		})
	})
}

// Locking an absent membership at MySQL's default isolation holds the gap it
// would go in. Two joining members would then block each other's inserts.
func TestIdentityWriterIsolation(t *testing.T) {
	f, view, workspace := coldIncrementalFixture(t)
	if f.dialect != "mysql" {
		t.Skip("MySQL gap locks")
	}
	var level string
	read := func(tx *sqlTx) error {
		return tx.QueryRowContext(t.Context(), "SELECT trx_isolation_level FROM information_schema.INNODB_TRX WHERE trx_mysql_thread_id=CONNECTION_ID()").Scan(&level)
	}
	for _, repo := range []*SQLiteStore{f.SQLiteStore, view} {
		if err := repo.oauthMetadataTransaction(t.Context(), workspace, func(tx *sqlTx, lock string, current domain.Bootstrap) (domain.Bootstrap, error) {
			if err := lockMemberRows(t.Context(), tx, current.Workspace.ID, true, "absent-member"); err != nil {
				return current, err
			}
			return current, read(tx)
		}); err != nil || level != "READ COMMITTED" {
			t.Fatalf("application write isolation %q: %v", level, err)
		}
	}
}

func TestSessionWritesWhileWorkspaceLocked(t *testing.T) {
	f := journalScaleDatabase(t)
	if f.dialect != "mysql" {
		t.Skip("locking reads in MySQL triggers")
	}
	ctx := t.Context()
	tx := beginFenceTx(t, f.SQLiteStore)
	defer tx.Rollback()
	if err := lockRows(ctx, tx, "SELECT workspace_key FROM workspace_states WHERE workspace_id=? FOR UPDATE", f.data.Workspace.ID); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	var err error
	go func() {
		defer close(done)
		var token string
		_, token, err = f.createSession(ctx, f.data.Viewer)
		if err == nil {
			err = f.SetSessionAuthentication(ctx, token, "password", "", true)
		}
		if err == nil {
			err = f.Logout(ctx, token)
		}
	}()
	waited := awaitRowLockWait(t, f.SQLiteStore, done)
	tx.Rollback()
	<-done
	if waited || err != nil {
		t.Fatalf("session writes waited for workspace = %v, error = %v", waited, err)
	}
}

func TestSessionRevocationLocksBeforeDelete(t *testing.T) {
	f := journalScaleDatabase(t)
	for _, password := range []bool{false, true} {
		for range 2 {
			if _, _, err := f.createSession(t.Context(), f.data.Viewer); err != nil {
				t.Fatal(err)
			}
		}
		locked, deleted := false, false
		ctx := WithSQLStatementObserver(t.Context(), func(q string) {
			if strings.Contains(q, "FROM auth_sessions WHERE user_id=") && strings.Contains(q, "ORDER BY "+rowLockOrder(f.dialect, "token_hash")+" FOR UPDATE") {
				locked = true
			}
			if strings.HasPrefix(q, "DELETE FROM auth_sessions") {
				deleted = true
				if f.dialect != "sqlite" && !locked {
					t.Error("session delete before ordered locks")
				}
			}
		})
		var err error
		if password {
			err = f.setPassword(ctx, f.data.Viewer.ID, "", "replacement-password", "", "")
		} else {
			err = f.RevokeOtherSessions(ctx, f.data.Viewer.ID, "")
		}
		if err != nil || !deleted {
			t.Fatalf("password=%t deleted=%t err=%v", password, deleted, err)
		}
	}
	if _, _, err := f.createSession(t.Context(), f.data.Viewer); err != nil {
		t.Fatal(err)
	}
	token, err := f.RequestPasswordReset(t.Context(), f.data.Viewer.Email)
	if err != nil || token == "" {
		t.Fatal("request reset", err)
	}
	var order []string
	ctx := WithSQLStatementObserver(t.Context(), func(q string) {
		switch {
		case strings.HasPrefix(q, "UPDATE auth_users SET password_hash="):
			order = append(order, "account")
		case strings.HasPrefix(q, "SELECT token_hash FROM auth_sessions WHERE user_id=") && strings.HasSuffix(q, "ORDER BY "+rowLockOrder(f.dialect, "token_hash")+f.lockClause()):
			order = append(order, "sessions")
		case strings.HasPrefix(q, "SELECT token_hash FROM auth_session_security WHERE ") && strings.HasSuffix(q, "ORDER BY "+rowLockOrder(f.dialect, "token_hash")+" FOR UPDATE"):
			order = append(order, "security")
		case strings.HasPrefix(q, "UPDATE auth_tokens SET used_at="):
			order = append(order, "claim")
		case strings.HasPrefix(q, "DELETE FROM chat_identities WHERE user_id="):
			order = append(order, "chat")
		case strings.HasPrefix(q, "DELETE FROM auth_sessions WHERE user_id="):
			order = append(order, "delete")
		}
	})
	if err := f.ResetPassword(ctx, token, "replacement-password"); err != nil {
		t.Fatal(err)
	}
	want := []string{"account", "sessions"}
	if f.dialect != "sqlite" {
		want = append(want, "security")
	}
	if !slices.Equal(order, append(want, "claim", "chat", "delete")) {
		t.Fatalf("password reset order %v", order)
	}
}

func TestTeamSettingsGrantLockOrder(t *testing.T) {
	f := journalScaleDatabase(t)
	tx := beginFenceTx(t, f.SQLiteStore)
	defer tx.Rollback()
	var query string
	ctx := WithSQLStatementObserver(t.Context(), func(q string) {
		if strings.Contains(q, "FROM team_memberships") {
			query = q
		}
	})
	if _, err := f.readTeamSettingsMemberships(ctx, tx, f.data.Workspace.ID, f.data.Viewer.ID, []string{f.data.Teams[0].ID, "other"}); err != nil {
		t.Fatal(err)
	}
	want := "ORDER BY team_id FOR UPDATE"
	if f.dialect == "postgres" {
		want = `ORDER BY team_id COLLATE "C" FOR UPDATE`
	}
	if f.dialect == "sqlite" && strings.Contains(query, "FOR UPDATE") || f.dialect != "sqlite" && !strings.Contains(query, want) {
		t.Fatalf("grant locks: %s", query)
	}
}
