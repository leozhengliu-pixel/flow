package store

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

func TestAccountIdentityReceiptsSkipReadback(t *testing.T) {
	repo, err := OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "account-receipt.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { repo.Close() })
	id := repo.Bootstrap().Viewer.ID
	for _, action := range []string{"profile", "identity"} {
		t.Run(action, func(t *testing.T) {
			writes := 0
			update := func(ctx context.Context) (string, error) {
				if action == "profile" {
					user, err := repo.UpdateProfile(ctx, id, "Updated profile", "receipt.profile", "")
					return user.DisplayName, err
				}
				user, err := repo.UpdateMemberIdentity(ctx, id, "Updated identity", "receipt.identity", "receipt@example.test")
				return user.DisplayName, err
			}
			for range 2 {
				ctx, cancel := context.WithCancel(t.Context())
				wrote := false
				ctx = WithSQLStatementObserver(ctx, func(query string) {
					if strings.HasPrefix(query, "UPDATE auth_users SET") {
						writes++
						wrote = true
					}
					if wrote && strings.HasPrefix(query, "SELECT") {
						cancel()
					}
				})
				name, err := update(ctx)
				cancel()
				if err != nil || name != "Updated "+action {
					t.Fatalf("%s receipt = %q, %v", action, name, err)
				}
				if writes != 1 {
					t.Fatalf("%s wrote %d times", action, writes)
				}
			}
		})
	}
}

// Select ^TestName$ to enforce latency in addition to the work checks.
func measureStoreLatency(t *testing.T) bool {
	name, _, _ := strings.Cut(t.Name(), "/")
	return flag.Lookup("test.run").Value.String() == "^"+name+"$"
}

func TestAccountForUserDoesNotCloneWorkspaceCatalog(t *testing.T) {
	repository, err := OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "auth-account.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repository.Close()
	ctx := t.Context()
	catalogSize := 1500
	if raceDetector {
		catalogSize = 80
	}
	key := seedBulkTeams(t, repository, catalogSize)
	data := repository.Bootstrap()
	// Check that the membership read supplies workspace details directly.
	joined := false
	ctx = WithSQLStatementObserver(ctx, func(query string) {
		if strings.Contains(query, "FROM workspace_memberships") && strings.Contains(query, "JOIN workspace_states") {
			joined = true
		}
	})
	clones, decodes := WorkspaceMetadataClonesForTesting(), repository.WorkspaceMetadataDecodes()
	start := time.Now()
	account, err := repository.AccountForUser(ctx, data.Viewer.ID)
	elapsed := time.Since(start)
	if err != nil || len(account.Workspaces) == 0 || account.Workspaces[0].Workspace.URLKey != key {
		t.Fatalf("account=%#v err=%v", account, err)
	}
	if !joined {
		t.Fatal("account lookup did not read workspace details with memberships")
	}
	if WorkspaceMetadataClonesForTesting() != clones || repository.WorkspaceMetadataDecodes() != decodes {
		t.Fatal("account lookup cloned or decoded the workspace catalog")
	}
	if !raceDetector && measureStoreLatency(t) && elapsed > 500*time.Millisecond {
		t.Fatalf("account lookup took %s", elapsed)
	}
}

func TestUpdateMemberRoleNoopSkipsWrite(t *testing.T) {
	repository, err := OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "auth-role.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repository.Close()
	data := repository.Bootstrap()
	if err := repository.UpdateMemberRole(t.Context(), data.Workspace.ID, data.Viewer.ID, "owner"); err != nil {
		t.Fatal(err)
	}
}

func TestAccountAuthenticationAndSessionLifecycle(t *testing.T) {
	repository, err := OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "auth.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repository.Close()
	ctx := t.Context()
	user, verificationToken, err := repository.Register(ctx, "New Member", "member2@example.test", "initial-password")
	if err != nil || user.ID == "" || verificationToken == "" {
		t.Fatalf("register user=%#v token=%q err=%v", user, verificationToken, err)
	}
	if _, _, err := repository.Login(ctx, user.Email, "initial-password"); err == nil {
		t.Fatalf("unverified login error=%v", err)
	}
	if err := repository.VerifyEmail(ctx, verificationToken); err != nil {
		t.Fatal(err)
	}
	session, token, err := repository.Login(ctx, user.Email, "initial-password")
	if err != nil || token == "" || session.User.ID != user.ID {
		t.Fatalf("login session=%#v token=%q err=%v", session, token, err)
	}
	authenticated, err := repository.AuthenticateSession(ctx, token)
	if err != nil || authenticated.ID != user.ID {
		t.Fatalf("authenticated=%#v err=%v", authenticated, err)
	}
	loadedSession, err := repository.Session(ctx, token)
	if err != nil || loadedSession.User.ID != user.ID {
		t.Fatalf("session=%#v err=%v", loadedSession, err)
	}
	if repository.EnforceSessionDuration(ctx, token, 30) != nil {
		t.Fatal("valid session duration was rejected")
	}
	updated, err := repository.UpdateProfile(ctx, user.ID, "Updated Member", "updated.member", "https://example.test/avatar.png")
	if err != nil || updated.DisplayName != "Updated Member" || updated.Name != "updated.member" {
		t.Fatalf("profile=%#v err=%v", updated, err)
	}
	updated, err = repository.UpdateMemberIdentity(ctx, user.ID, "Workspace Member", "workspace.member", "workspace.member@example.test")
	if err != nil || updated.Email != "workspace.member@example.test" {
		t.Fatalf("identity=%#v err=%v", updated, err)
	}
	_, otherToken, err := repository.Login(ctx, updated.Email, "initial-password")
	if err != nil {
		t.Fatal(err)
	}
	if err := repository.ChangePassword(ctx, user.ID, token, "wrong-password", "next-password"); !errors.Is(err, ErrAuthInvalid) {
		t.Fatalf("wrong password error=%v", err)
	}
	for name, kept := range map[string]string{"current": token, "other": otherToken} {
		if _, err := repository.AuthenticateSession(ctx, kept); err != nil {
			t.Fatalf("a wrong password ended the %s session: %v", name, err)
		}
	}
	if err := repository.ChangePassword(ctx, user.ID, token, "initial-password", "next-password"); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.AuthenticateSession(ctx, token); err != nil {
		t.Fatalf("the current session ended with the password change: %v", err)
	}
	if _, err := repository.AuthenticateSession(ctx, otherToken); !errors.Is(err, ErrAuthInvalid) {
		t.Fatalf("another session after the password change: %v", err)
	}
	secondSession, secondToken, err := repository.Login(ctx, updated.Email, "next-password")
	if err != nil || secondSession.User.ID != user.ID {
		t.Fatalf("second login session=%#v err=%v", secondSession, err)
	}
	sessions, err := repository.ListSessions(ctx, user.ID, secondToken)
	if err != nil || len(sessions) < 2 {
		t.Fatalf("sessions=%#v err=%v", sessions, err)
	}
	for _, accountSession := range sessions {
		if !accountSession.Current {
			if err := repository.RevokeSession(ctx, user.ID, accountSession.ID, secondToken); err != nil {
				t.Fatal(err)
			}
			break
		}
	}
	if err := repository.RevokeOtherSessions(ctx, user.ID, secondToken); err != nil {
		t.Fatal(err)
	}
	sessions, err = repository.ListSessions(ctx, user.ID, secondToken)
	if err != nil || len(sessions) != 1 || !sessions[0].Current {
		t.Fatalf("sessions after revoke=%#v err=%v", sessions, err)
	}
	if err := repository.Logout(ctx, secondToken); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.AuthenticateSession(ctx, secondToken); !errors.Is(err, ErrAuthInvalid) {
		t.Fatalf("logged-out session error=%v", err)
	}
}

func TestAccountWorkspaceMembershipAndRecoveryLifecycle(t *testing.T) {
	repository, err := OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "membership.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repository.Close()
	ctx := t.Context()
	data := repository.Bootstrap()
	user, _, err := repository.Register(ctx, "Invited Member", "invited@example.test", "initial-password")
	if err != nil {
		t.Fatal(err)
	}
	verificationToken, err := repository.RequestEmailVerification(ctx, user.Email)
	if err != nil || verificationToken == "" {
		t.Fatalf("verification token=%q err=%v", verificationToken, err)
	}
	if err := repository.VerifyEmail(ctx, verificationToken); err != nil {
		t.Fatal(err)
	}
	if err := repository.EnsureWorkspaceMembership(ctx, data.Workspace.ID, user.ID); err != nil {
		t.Fatal(err)
	}
	role, status, err := repository.WorkspaceRole(ctx, data.Workspace.ID, user.ID)
	if err != nil || role != "member" || status != "active" {
		t.Fatalf("workspace role=%q status=%q err=%v", role, status, err)
	}
	if err := repository.SetTeamMembership(ctx, data.Workspace.ID, data.Teams[0].ID, user.ID, "member", true); err != nil {
		t.Fatal(err)
	}
	if role, err := repository.TeamRole(ctx, data.Workspace.ID, data.Teams[0].ID, user.ID); err != nil || role != "member" {
		t.Fatalf("team role=%q err=%v", role, err)
	}
	account, err := repository.AccountForUser(ctx, user.ID)
	if err != nil || len(account.Workspaces) != 1 {
		t.Fatalf("account=%#v err=%v", account, err)
	}
	if err := repository.SetLastWorkspace(ctx, user.ID, data.Workspace.URLKey); err != nil {
		t.Fatal(err)
	}
	projected, ok, err := repository.BootstrapForUser(ctx, data.Workspace.URLKey, user.ID)
	if err != nil || !ok || projected.Viewer.ID != user.ID {
		t.Fatalf("projected=%#v ok=%v err=%v", projected.Viewer, ok, err)
	}
	resetToken, err := repository.RequestPasswordReset(ctx, user.Email)
	if err != nil || resetToken == "" {
		t.Fatalf("reset token=%q err=%v", resetToken, err)
	}
	if err := repository.ResetPassword(ctx, resetToken, "recovered-password"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := repository.Login(ctx, user.Email, "recovered-password"); err != nil {
		t.Fatal(err)
	}
	if err := repository.SetTeamMembership(ctx, data.Workspace.ID, data.Teams[0].ID, user.ID, "member", false); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.TeamRole(ctx, data.Workspace.ID, data.Teams[0].ID, user.ID); !errors.Is(err, ErrAuthForbidden) {
		t.Fatalf("removed team membership error=%v", err)
	}
}

func TestWorkspaceInvitationAndMemberAdministrationLifecycle(t *testing.T) {
	repository, err := OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "member-admin.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repository.Close()
	ctx := t.Context()
	data := repository.Bootstrap()
	workspaceID := data.Workspace.ID
	teamID := data.Teams[0].ID
	adminID := data.Viewer.ID

	if _, err := repository.Invite(ctx, workspaceID, adminID, "guest@example.test", "guest", nil); err == nil {
		t.Fatal("guest invitation without a team was accepted")
	}
	member, _, err := repository.Register(ctx, "Invited user", "invitee@example.test", "initial-password")
	if err != nil {
		t.Fatal(err)
	}
	invitation, err := repository.Invite(ctx, workspaceID, adminID, member.Email, "member", []string{teamID})
	if err != nil || invitation.Token == "" {
		t.Fatalf("invitation=%#v err=%v", invitation, err)
	}
	preview, workspace, err := repository.InvitationPreview(ctx, invitation.Token)
	if err != nil || preview.ID != invitation.ID || workspace.ID != workspaceID {
		t.Fatalf("preview=%#v workspace=%#v err=%v", preview, workspace, err)
	}
	invitations, err := repository.ListInvitations(ctx, workspaceID)
	if err != nil || len(invitations) != 1 || invitations[0].Status != "pending" {
		t.Fatalf("invitations=%#v err=%v", invitations, err)
	}
	resent, err := repository.ResendInvitation(ctx, workspaceID, invitation.ID, adminID)
	if err != nil || resent.ID == invitation.ID || resent.Token == invitation.Token {
		t.Fatalf("resent=%#v err=%v", resent, err)
	}
	if _, _, err := repository.InvitationPreview(ctx, invitation.Token); !errors.Is(err, ErrAuthExpired) {
		t.Fatalf("revoked invitation preview error=%v", err)
	}
	membership, err := repository.AcceptInvitation(ctx, resent.Token, member.ID)
	if err != nil || membership.Workspace.ID != workspaceID || membership.Role != "Member" {
		t.Fatalf("membership=%#v err=%v", membership, err)
	}
	members, err := repository.ListMembers(ctx, workspaceID)
	if err != nil || len(members) != 3 {
		t.Fatalf("members=%#v err=%v", members, err)
	}
	teamMembers, err := repository.ListTeamMembers(ctx, workspaceID)
	if err != nil || len(teamMembers) < 2 {
		t.Fatalf("team members=%#v err=%v", teamMembers, err)
	}
	for _, fixtureUser := range data.Users {
		if fixtureUser.ID != adminID {
			if err := repository.UpdateMemberRole(ctx, workspaceID, fixtureUser.ID, "member"); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := repository.SuspendMember(ctx, workspaceID, adminID); !errors.Is(err, ErrLastAdmin) {
		t.Fatalf("last administrator suspension error=%v", err)
	}
	if err := repository.UpdateMemberRole(ctx, workspaceID, member.ID, "admin"); err != nil {
		t.Fatal(err)
	}
	if err := repository.SuspendMember(ctx, workspaceID, member.ID); err != nil {
		t.Fatal(err)
	}
	if _, status, err := repository.WorkspaceRole(ctx, workspaceID, member.ID); err != nil || status != "suspended" {
		t.Fatalf("suspended status=%q err=%v", status, err)
	}
	if err := repository.ResumeMember(ctx, workspaceID, member.ID); err != nil {
		t.Fatal(err)
	}
	if err := repository.UpdateMemberRole(ctx, workspaceID, member.ID, "member"); err != nil {
		t.Fatal(err)
	}
	if err := repository.RemoveMember(ctx, workspaceID, member.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := repository.WorkspaceRole(ctx, workspaceID, member.ID); !errors.Is(err, ErrAuthForbidden) {
		t.Fatalf("removed member role error=%v", err)
	}

	revoked, err := repository.Invite(ctx, workspaceID, adminID, "revoked@example.test", "member", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := repository.RevokeInvitation(ctx, workspaceID, revoked.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := repository.InvitationPreview(ctx, revoked.Token); !errors.Is(err, ErrAuthExpired) {
		t.Fatalf("revoked invitation error=%v", err)
	}
	if err := repository.DeleteTeamMemberships(ctx, workspaceID, teamID); err != nil {
		t.Fatal(err)
	}
}

func TestEmailVerificationCommitsWithToken(t *testing.T) {
	repo, _ := scaleStoreAt(t, scaleConfig(t))
	ctx := t.Context()
	user, link, err := repo.Register(ctx, "Verify", idgen.New("verify-")+"@example.test", "test-password")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := repo.EraseAccount(ctx, user.ID); err != nil {
			t.Error(err)
		}
	}()
	for _, statement := range []string{"UPDATE auth_users SET email_verified_at=", "UPDATE auth_tokens SET used_at="} {
		call, cancel := context.WithCancel(ctx)
		call = WithSQLStatementObserver(call, func(q string) {
			if strings.HasPrefix(q, statement) {
				cancel()
			}
		})
		err := repo.VerifyEmail(call, link)
		interrupted := call.Err() != nil
		cancel()
		if err == nil || !interrupted {
			t.Fatalf("expected interruption at %s, got %v", statement, err)
		}
		if account, err := repo.authUserByID(ctx, user.ID); err != nil || account.EmailVerified {
			t.Fatal("expected an unverified account", err)
		}
		if owner, err := repo.unusedAuthTokenOwner(ctx, tokenHash(link), "verify"); err != nil || owner != user.ID {
			t.Fatal("expected the same link to remain available", err)
		}
	}
	if err := repo.VerifyEmail(ctx, link); err != nil {
		t.Fatal(err)
	}
	if account, err := repo.authUserByID(ctx, user.ID); err != nil || !account.EmailVerified {
		t.Fatal("expected a verified account", err)
	}
	if err := repo.VerifyEmail(ctx, link); !errors.Is(err, ErrAuthExpired) {
		t.Fatal("expected a spent link", err)
	}
}

func TestPasswordResetCommitsWithToken(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx := t.Context()
	user := f.data.Viewer
	session := scaleSessionFor(t, f.SQLiteStore, user)
	token, err := f.RequestPasswordReset(ctx, user.Email)
	if err != nil || token == "" {
		t.Fatal("request reset", err)
	}
	// Cancel the transaction after the password write, before session removal.
	stopped, cancel := context.WithCancel(ctx)
	defer cancel()
	stopped = WithSQLStatementObserver(stopped, func(query string) {
		if strings.HasPrefix(query, "DELETE FROM auth_sessions WHERE user_id=") {
			cancel()
		}
	})
	if err := f.ResetPassword(stopped, token, "discarded-password"); err == nil || stopped.Err() == nil {
		t.Fatal("expected interrupted reset", err)
	}
	if valid, err := f.SessionValid(ctx, session, user.ID); err != nil || !valid {
		t.Fatal("interrupted reset changed the session", err)
	}
	if _, _, err := f.Login(ctx, user.Email, "discarded-password"); !errors.Is(err, ErrAuthInvalid) {
		t.Fatal("interrupted password was saved", err)
	}

	type result struct {
		password string
		err      error
	}
	results := make(chan result, 2)
	for _, password := range []string{"first-replacement", "second-replacement"} {
		go func() {
			results <- result{password, f.ResetPassword(ctx, token, password)}
		}()
	}
	winner, other := <-results, <-results
	if winner.err != nil {
		winner, other = other, winner
	}
	if winner.err != nil || !errors.Is(other.err, ErrAuthExpired) {
		t.Fatalf("expected one committed reset and one spent link, got %v and %v", winner.err, other.err)
	}
	if valid, err := f.SessionValid(ctx, session, user.ID); err != nil || valid {
		t.Fatal("committed reset left the session active", err)
	}
	if err := f.ResetPassword(ctx, token, "another-replacement"); !errors.Is(err, ErrAuthExpired) {
		t.Fatal("expected a spent link", err)
	}
	if _, _, err := f.Login(ctx, user.Email, winner.password); err != nil {
		t.Fatal("committed password did not work", err)
	}
}

func TestPasswordResetCommitsWithChatRevocation(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx := t.Context()
	user := f.data.Viewer
	session := scaleSessionFor(t, f.SQLiteStore, user)
	if _, err := f.db.ExecContext(ctx, `INSERT INTO chat_identities(workspace_key,connection_id,user_id,open_id,payload) VALUES(?,?,?,?,?)`, f.data.Workspace.URLKey, user.ID, user.ID, "linked", []byte("{}")); err != nil {
		t.Fatal(err)
	}
	checkLinks := func(want int) {
		t.Helper()
		var got int
		if err := f.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM chat_identities WHERE user_id=?`, user.ID).Scan(&got); err != nil || got != want {
			t.Fatal("chat identities", got, err)
		}
	}
	token, err := f.RequestPasswordReset(ctx, user.Email)
	if err != nil || token == "" {
		t.Fatal("request reset", err)
	}
	stopped, cancel := context.WithCancel(ctx)
	defer cancel()
	stopped = WithSQLStatementObserver(stopped, func(query string) {
		if strings.HasPrefix(query, "DELETE FROM chat_identities WHERE user_id=") {
			cancel()
		}
	})
	if err := f.ResetPassword(stopped, token, "discarded-password"); err == nil || stopped.Err() == nil {
		t.Fatal("expected interrupted revocation", err)
	}
	checkLinks(1)
	if valid, err := f.SessionValid(ctx, session, user.ID); err != nil || !valid {
		t.Fatal("interrupted reset changed session", err)
	}
	if err := f.ResetPassword(ctx, token, "replacement-password"); err != nil {
		t.Fatal(err)
	}
	checkLinks(0)
}

func TestSessionRequiresAccountRead(t *testing.T) {
	f := journalScaleDatabase(t)
	user := f.data.Viewer
	ctx := t.Context()
	previous := scaleSessionFor(t, f.SQLiteStore, user)
	link, err := f.RequestLoginToken(ctx, user.Email)
	if err != nil || link == "" {
		t.Fatal("request login link", err)
	}
	before, err := f.ListSessions(ctx, user.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	const accountRead = "m.role,m.joined_at FROM workspace_memberships"
	for _, step := range []string{"password", "link", "insert"} {
		t.Run(step, func(t *testing.T) {
			stopped, cancel := context.WithCancel(ctx)
			defer cancel()
			target := accountRead
			if step == "insert" {
				target = "INSERT INTO auth_session_security"
			}
			stopped = WithSQLStatementObserver(stopped, func(query string) {
				if strings.Contains(query, target) {
					cancel()
				}
			})
			login := func() (domain.AuthSession, string, error) {
				if step == "password" {
					return f.Login(stopped, user.Email, "p09-fixture-password")
				}
				return f.LoginWithAuthToken(stopped, user.Email, link, true)
			}
			session, token, err := login()
			if stopped.Err() == nil || err == nil || step != "insert" && !errors.Is(err, context.Canceled) || token != "" || session.User.ID != "" {
				t.Errorf("interrupted sign-in returned session=%t token=%t err=%v", session.User.ID != "", token != "", err)
			}
			if after, err := f.ListSessions(ctx, user.ID, ""); err != nil || len(after) != len(before) {
				t.Errorf("sessions after interrupted sign-in = %d, want %d, err=%v", len(after), len(before), err)
			}
			if valid, err := f.SessionValid(ctx, previous, user.ID); err != nil || !valid {
				t.Error("interrupted sign-in ended the previous session", err)
			}
			if owner, err := f.unusedAuthTokenOwner(ctx, tokenHash(link), "login"); err != nil || owner != user.ID {
				t.Error("interrupted sign-in used the link", err)
			}
		})
	}
	session, _, err := f.LoginWithAuthToken(ctx, user.Email, link, true)
	if err != nil || len(session.Memberships) != 1 || session.Memberships[0].Workspace.ID != f.data.Workspace.ID {
		t.Fatalf("fresh sign-in did not restore memberships: %v", err)
	}
	if valid, err := f.SessionValid(ctx, previous, user.ID); err != nil || valid {
		t.Error("successful reauthentication kept the previous session", err)
	}
}

func TestProviderFirstMembershipRead(t *testing.T) {
	checkFirstMembershipRead(t, true)
}

func TestLoginExternalFirstMembershipRead(t *testing.T) {
	checkFirstMembershipRead(t, false)
}

func checkFirstMembershipRead(t *testing.T, withIdentity bool) {
	t.Helper()
	repo, _ := sessionTouchScaleStore(t)
	f := seedJournalScaleDatabase(t, repo)
	ctx := t.Context()
	ws := f.data.Workspace
	email := idgen.New("first-") + "@example.test"
	login := func(ctx context.Context) (domain.AuthSession, string, error) {
		if !withIdentity {
			return repo.LoginExternal(ctx, email, "Member", "", true)
		}
		return repo.LoginExternalIdentity(ctx, "oidc", "issuer", email, "", email, "Member", "", "{}", true)
	}
	failed := context.WithValue(ctx, failScaleQueryKey{}, "m.role,m.joined_at FROM workspace_memberships")
	session, token, err := login(failed)
	if !errors.Is(err, sql.ErrConnDone) || !IsDatabaseConnectionError(err) || errors.Is(err, ErrAuthForbidden) ||
		errors.Is(err, ErrAuthInvalid) || MayHaveCommitted(err) || token != "" || session.User.ID != "" {
		t.Errorf("expected a temporary membership read failure without a session, got %v", err)
	}
	user, _, err := repo.authUserByEmail(ctx, email)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := repo.ErasePersonFromWorkspace(ctx, ws.URLKey, user.ID); err != nil {
			t.Error(err)
		}
		if err := repo.EraseAccount(ctx, user.ID); err != nil {
			t.Error(err)
		}
	}()
	if sessions, err := repo.ListSessions(ctx, user.ID, ""); err != nil || len(sessions) != 0 {
		t.Errorf("sessions after interrupted sign-in = %d, err=%v", len(sessions), err)
	}
	if role, status, err := repo.WorkspaceRole(ctx, ws.ID, user.ID); err != nil || status != "active" || role != "member" {
		t.Fatalf("initial membership: %s %s, %v", role, status, err)
	}
	session, token, err = login(ctx)
	if err != nil || token == "" || session.User.ID != user.ID || len(session.Memberships) != 1 || session.Memberships[0].Workspace.ID != ws.ID {
		t.Fatal("retry did not return the provisioned membership", err)
	}
	if sessions, err := repo.ListSessions(ctx, user.ID, token); err != nil || len(sessions) != 1 || !sessions[0].Current {
		t.Fatalf("expected one current session after retry, got %d, err=%v", len(sessions), err)
	}
	if changed, err := repo.UpdateProviderRole(ctx, session.Memberships[0].Workspace.ID, user.ID, "admin"); err != nil || !changed {
		t.Fatal("retry did not apply provider role", err)
	}
}

func TestProvisionedSessionAccountRead(t *testing.T) {
	repo, stats := sessionTouchScaleStore(t)
	email := idgen.New("new-member-") + "@example.test"
	login := func() (domain.AuthSession, string, error) {
		defer stats.failUserRead.Store(false)
		var read, checked bool
		ctx := WithSQLStatementObserver(t.Context(), func(query string) {
			// Fail only the account read. The live account check in the
			// session transaction must still succeed before insertion.
			stats.failUserRead.Store(strings.Contains(query, "active,deleted_at FROM auth_users WHERE id=?"))
			switch {
			case stats.failUserRead.Load():
				read, checked = true, false
			case strings.HasPrefix(query, "SELECT 1 FROM auth_users WHERE id=? AND active=1 AND deleted_at IS NULL"):
				checked = read
			case strings.HasPrefix(query, "INSERT INTO auth_sessions(") && !checked:
				t.Error("expected account read then live check before session insert")
			}
		})
		return repo.LoginExternalIdentityWithPolicy(ctx, "enterprise", "https://identity.example.test", email, "", email, "Member", "", "{}", true, ExternalLinkPolicy{MembershipWorkspaceID: "workspace"})
	}
	session, token, err := login()
	user, _, lookup := repo.authUserByEmail(t.Context(), email)
	if lookup != nil {
		t.Fatal("new provider account", lookup)
	}
	defer func() {
		if err := repo.EraseAccount(t.Context(), user.ID); err != nil {
			t.Error(err)
		}
	}()
	if err != nil || session.User.ID != user.ID || token == "" {
		t.Fatal("newly provisioned account did not finish sign-in", err)
	}
	// The same identity is now an existing account and requires the read.
	if _, next, err := login(); !errors.Is(err, errScaleAuthRead) || next != "" {
		t.Error("existing identity did not require the account read", err)
	}
	if sessions, err := repo.ListSessions(t.Context(), user.ID, ""); err != nil || len(sessions) != 1 {
		t.Error("expected only the first session", err)
	}
}

func TestProviderAccountAndIdentityCommitTogether(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx := t.Context()
	for _, stage := range []string{"workspace_memberships", "auth_identities", "commit", "auth_sessions"} {
		t.Run(stage, func(t *testing.T) {
			name := idgen.New("provider-")
			login := func(ctx context.Context) (domain.AuthSession, string, error) {
				return f.LoginExternalIdentity(ctx, "oidc", "issuer", name, "", "", name, "", "{}", true)
			}
			call, cancel := context.WithCancel(ctx)
			defer cancel()
			call = WithSQLStatementObserver(call, func(q string) {
				if strings.HasPrefix(q, "INSERT INTO "+stage+"(") {
					cancel()
				}
			})
			if stage == "commit" {
				defer f.SetObservedCommitAnswerForTesting(func() error { return sql.ErrConnDone })()
			}
			_, token, err := login(call)
			saved := stage == "commit" || stage == "auth_sessions"
			if err == nil || token != "" || MayHaveCommitted(err) != saved {
				t.Fatal("unexpected interrupted sign-in outcome", err)
			}
			if stage == "commit" {
				if !errors.Is(err, ErrCommitOutcomeUnknown) {
					t.Fatal("expected an unconfirmed commit", err)
				}
			} else if call.Err() == nil {
				t.Fatal("expected the selected insert to be interrupted")
			}
			account := func(want int) string {
				t.Helper()
				var count int
				var id string
				err := f.db.QueryRowContext(ctx, "SELECT COUNT(*),COALESCE(MIN(id),'') FROM auth_users WHERE name=?", name).Scan(&count, &id)
				if err != nil || count != want {
					t.Fatalf("accounts=%d want=%d err=%v", count, want, err)
				}
				return id
			}
			first := account(boolInt(saved))
			session, token, err := login(ctx)
			if err != nil || token == "" || len(session.Memberships) == 0 || session.User.ID != account(1) || first != "" && first != session.User.ID {
				t.Fatal("expected one linked account with membership on retry", err)
			}
			if stage == "commit" {
				directory := storedState(t, f.SQLiteStore, f.data.Workspace.URLKey).Users
				if !slices.ContainsFunc(directory, func(user domain.User) bool { return user.ID == first }) {
					t.Error("retry did not restore the provisioned member in the directory")
				}
			}
			for _, member := range session.Memberships {
				if err := f.ErasePersonFromWorkspace(ctx, member.Workspace.URLKey, session.User.ID); err != nil {
					t.Fatal(err)
				}
			}
			if err := f.EraseAccount(ctx, session.User.ID); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestProviderConcurrentEmailResolution(t *testing.T) {
	config := scaleConfig(t)
	repo, _ := scaleStoreAt(t, config)
	peer, _ := scaleStoreAt(t, config)
	f := seedJournalScaleDatabase(t, repo)
	local := ExternalLinkPolicy{TrustedEmail: true, MembershipWorkspaceID: f.data.Workspace.ID}
	for _, tc := range []struct {
		name    string
		policy  ExternalLinkPolicy
		allowed bool
	}{
		{"trusted", ExternalLinkPolicy{TrustedEmail: true}, true},
		{"untrusted", ExternalLinkPolicy{}, false},
		{"membership required", local, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			email := idgen.New("provider-") + "@example.test"
			var first domain.AuthSession
			// The other provider commits between the email lookup and the insert.
			paused := context.WithValue(ctx, beforeSessionBeginKey{}, sync.OnceValue(func() error {
				var err error
				first, _, err = peer.LoginExternalIdentityWithPolicy(ctx, "first", "issuer", email, "", email, "First", "", "{}", true, local)
				return err
			}))
			reads := 0
			paused = WithSQLStatementObserver(paused, func(q string) {
				if strings.Contains(q, "FROM auth_identities i JOIN auth_users") {
					reads++
				}
			})
			session, token, err := repo.LoginExternalIdentityWithPolicy(paused, "second", "issuer", email, "", email, "Second", "", "{}", true, tc.policy)
			if first.User.ID == "" {
				t.Fatal("first sign-in did not finish", err)
			}
			defer func() {
				account := first
				if token != "" {
					account = session
				}
				for _, member := range account.Memberships {
					if err := repo.ErasePersonFromWorkspace(ctx, member.Workspace.URLKey, first.User.ID); err != nil {
						t.Error(err)
					}
				}
				if err := repo.EraseAccount(ctx, first.User.ID); err != nil {
					t.Error(err)
				}
			}()
			if reads != 2 {
				t.Errorf("identity resolutions = %d, want 2", reads)
			}
			if tc.allowed {
				if err != nil || token == "" || session.User.ID != first.User.ID {
					t.Error("trusted providers did not share the account", err)
				}
			} else if !errors.Is(err, ErrIdentityConflict) || token != "" {
				t.Error("expected the original link policy to decline the account", err)
			}
		})
	}
}
