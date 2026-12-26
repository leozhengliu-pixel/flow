package store

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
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

func TestInvitationExistingRoles(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, ws, key := t.Context(), f.data.Workspace.ID, f.data.Workspace.URLKey
	const team = "invitation-existing"
	createScopedTeam(t, f.SQLiteStore, key, team)
	check := func(user domain.User, invited, want string) {
		t.Helper()
		invitation, err := f.Invite(ctx, ws, f.data.Viewer.ID, user.Email, invited, []string{team})
		if err != nil {
			t.Fatal(err)
		}
		before, _, err := f.WorkspaceRole(ctx, ws, user.ID)
		if err != nil {
			t.Fatal(err)
		}
		observed := WithSQLStatementObserver(ctx, func(q string) {
			if before == want && (strings.HasPrefix(q, "INSERT INTO workspace_memberships") || strings.HasPrefix(q, "UPDATE workspace_memberships SET role")) {
				t.Error("unchanged role rewritten")
			}
		})
		result, err := f.AcceptInvitationWithChanges(observed, invitation.Token, user.ID)
		if err != nil || result.Membership.Role != titleRole(want) || len(result.Changes) != 1 || result.Changes[0].TeamID != team {
			t.Fatalf("invited as %s, got role %s and %d changes, %v", invited, result.Membership.Role, len(result.Changes), err)
		}
		if role, status, err := f.WorkspaceRole(ctx, ws, user.ID); err != nil || role != want || status != "active" {
			t.Fatalf("stored %s %s, %v", role, status, err)
		}
		if member, ok := originOf(t, f.SQLiteStore, ws, team, user.ID); !ok || member.Role != "member" {
			t.Error("expected ordinary team membership")
		}
	}
	t.Run("sole owner", func(t *testing.T) {
		invitation, err := f.Invite(ctx, ws, f.data.Viewer.ID, f.data.Viewer.Email, "guest", []string{team})
		if err != nil {
			t.Fatal(err)
		}
		if accepted, err := f.AcceptInvitation(ctx, invitation.Token, f.data.Viewer.ID); err != nil || accepted.Role != "Owner" {
			t.Errorf("owner role %s, %v", accepted.Role, err)
		}
		if role, status, err := f.WorkspaceRole(ctx, ws, f.data.Viewer.ID); err != nil || role != "owner" || status != "active" {
			t.Fatalf("stored owner %s %s, %v", role, status, err)
		}
	})
	for _, tc := range []struct{ current, invited, want string }{
		{"member", "admin", "member"}, {"member", "member", "member"}, {"member", "guest", "member"}, {"guest", "member", "member"}, {"admin", "member", "admin"},
	} {
		user := originTestMember(t, f.SQLiteStore, f.data, ws+" "+tc.current+" "+tc.invited)
		if err := f.UpdateMemberRole(ctx, ws, user.ID, tc.current); err != nil {
			t.Fatal(err)
		}
		check(user, tc.invited, tc.want)
	}
	if err := f.MutateWorkspace(WithColdWork(ctx, "directory fixture"), key, "scim.test", "workspace", nil, func(data *domain.Bootstrap) error {
		data.WorkspaceSettings.SCIMEnabled = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.CreateSCIMToken(ctx, ws, "directory"); err != nil {
		t.Fatal(err)
	}
	person, err := f.CreateSCIMUser(ctx, ws, SCIMUserInput{UserName: ws + "-managed@example.test", Role: "guest", RoleExplicit: true, Active: true})
	if err != nil {
		t.Fatal(err)
	}
	if managed, err := f.IsSCIMManagedMember(ctx, ws, person.User.ID); err != nil || !managed {
		t.Fatalf("managed %v, %v", managed, err)
	}
	check(person.User, "member", "guest")
}

func TestInvitationSuspensionDate(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, ws := t.Context(), f.data.Workspace.ID
	const team = "invitation-suspension"
	createScopedTeam(t, f.SQLiteStore, f.data.Workspace.URLKey, team)
	person := originTestMember(t, f.SQLiteStore, f.data, "Suspended "+ws)
	invite := func(user domain.User, role string) domain.Invitation {
		t.Helper()
		invitation, err := f.Invite(ctx, ws, f.data.Viewer.ID, user.Email, role, []string{team})
		if err != nil {
			t.Fatal(err)
		}
		return invitation
	}
	old := invite(person, "member")
	if _, err := f.db.ExecContext(ctx, `UPDATE workspace_invitations SET created_at=? WHERE id=?`, formatStoredTime(time.Now().Add(-time.Hour)), old.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.SuspendMember(ctx, ws, person.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.AcceptInvitation(ctx, old.Token, person.ID); !errors.Is(err, ErrAuthExpired) {
		t.Errorf("older invitation: %v", err)
	}
	if _, status, err := f.WorkspaceRole(ctx, ws, person.ID); err != nil || status != "suspended" {
		t.Fatalf("status %s, %v", status, err)
	}
	if _, found := originOf(t, f.SQLiteStore, ws, team, person.ID); found {
		t.Error("unexpected team membership")
	}
	if item, _, err := f.InvitationPreview(ctx, old.Token); !errors.Is(err, ErrAuthExpired) || item.Status != "revoked" {
		t.Fatal("old invitation was not revoked")
	}
	// Also check an invitation stored before revocation was introduced.
	if _, err := f.db.ExecContext(ctx, "UPDATE workspace_invitations SET status='pending' WHERE id=?", old.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.AcceptInvitation(ctx, old.Token, person.ID); !errors.Is(err, ErrAuthExpired) {
		t.Errorf("legacy suspension: %v", err)
	}
	newer := invite(person, "admin")
	if result, err := f.AcceptInvitation(ctx, newer.Token, person.ID); err != nil || result.Role != "Admin" {
		t.Fatalf("later invitation: %q, %v", result.Role, err)
	}
	if err := f.SuspendMember(ctx, ws, person.ID); err != nil {
		t.Fatal(err)
	}
	if result, err := f.AcceptInvitation(ctx, invite(person, "member").Token, person.ID); err != nil || result.Role != "Member" {
		t.Fatalf("returning administrator: %q, %v", result.Role, err)
	}
	unknown := originTestMember(t, f.SQLiteStore, f.data, "Undated "+ws)
	pending := invite(unknown, "member")
	if _, err := f.db.ExecContext(ctx, `UPDATE workspace_memberships SET status='suspended' WHERE workspace_id=? AND user_id=?`, ws, unknown.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.AcceptInvitation(ctx, pending.Token, unknown.ID); err != nil {
		t.Fatalf("undated suspension: %v", err)
	}
	if _, status, err := f.WorkspaceRole(ctx, ws, unknown.ID); err != nil || status != "active" {
		t.Fatalf("status %s, %v", status, err)
	}
}

func TestInvitationIssuerRole(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, ws := t.Context(), f.data.Workspace.ID
	member := originTestMember(t, f.SQLiteStore, f.data, "Inviter "+ws)
	for _, role := range []string{"owner", "admin"} {
		if _, err := f.Invite(ctx, ws, member.ID, "new@example.test", role, nil); !errors.Is(err, ErrAuthForbidden) {
			t.Errorf("member inviting %s: %v", role, err)
		}
	}
}

func TestInvitationCurrentTeams(t *testing.T) {
	config := journalScaleDatabaseConfig(t)
	f := openJournalScaleDatabase(t, config)
	ctx, ws, key := t.Context(), f.data.Workspace.ID, f.data.Workspace.URLKey
	actor := originTestMember(t, f.SQLiteStore, f.data, "Sender "+ws)
	ids := []string{"still-open", "archived", "removed", "hidden", "private", "restricted"}
	for _, id := range ids {
		createScopedTeam(t, f.SQLiteStore, key, id)
		if err := f.SetTeamMembership(ctx, ws, id, actor.ID, "member", true); err != nil {
			t.Fatal(err)
		}
	}
	user, _, err := f.Register(ctx, "New member", ws+"-teams@example.test", "test-password")
	if err != nil {
		t.Fatal(err)
	}
	invite, err := f.Invite(ctx, ws, actor.ID, user.Email, "member", ids)
	if err != nil {
		t.Fatal(err)
	}
	peer, err := OpenDatabaseContext(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	if err := f.SetTeamMembership(ctx, ws, "private", actor.ID, "member", false); err != nil {
		t.Fatal(err)
	}
	err = f.MutateWorkspace(WithColdWork(ctx, "invitation teams"), key, "teams.changed", "", nil, func(data *domain.Bootstrap) error {
		now := time.Now().UTC()
		for i := range data.Teams {
			team := &data.Teams[i]
			switch team.ID {
			case "archived":
				team.ArchivedAt = &now
			case "hidden":
				team.RetiredAt = &now
			case "private":
				team.Private = true
			}
		}
		data.Teams = slices.DeleteFunc(data.Teams, func(team domain.Team) bool { return team.ID == "removed" })
		delete(data.TeamSettings, "removed")
		for _, id := range []string{"private", "restricted"} {
			settings := data.TeamSettings[id]
			settings.Access = "private"
			if id == "restricted" {
				settings.MemberPermission = "owners"
			}
			data.TeamSettings[id] = settings
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	result, err := peer.AcceptInvitationWithChanges(ctx, invite.Token, user.ID)
	if err != nil || result.Membership.Role != "Member" || len(result.Changes) != 1 || result.Changes[0].TeamID != "still-open" {
		t.Fatalf("role %q changes %+v: %v", result.Membership.Role, result.Changes, err)
	}
	for _, id := range ids {
		if _, ok := originOf(t, peer, ws, id, user.ID); ok != (id == "still-open") {
			t.Errorf("membership in %s: %v", id, ok)
		}
	}
}

func TestInvitationReturnRules(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, ws := t.Context(), f.data.Workspace.ID
	invite := func(user domain.User, role string) domain.Invitation {
		t.Helper()
		invitation, err := f.Invite(ctx, ws, f.data.Viewer.ID, user.Email, role, nil)
		if err != nil {
			t.Fatal(err)
		}
		return invitation
	}
	for _, role := range []string{"owner", "admin"} {
		user := originTestMember(t, f.SQLiteStore, f.data, ws+" guest "+role)
		if err := f.UpdateMemberRole(ctx, ws, user.ID, "guest"); err != nil {
			t.Fatal(err)
		}
		if got, err := f.AcceptInvitation(ctx, invite(user, role).Token, user.ID); err != nil || got.Role != titleRole(role) {
			t.Errorf("guest invited as %s got %q: %v", role, got.Role, err)
		}
	}
	user := originTestMember(t, f.SQLiteStore, f.data, ws+" removed")
	old := invite(user, "member")
	if err := f.RemoveMember(ctx, ws, user.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.AcceptInvitation(ctx, old.Token, user.ID); !errors.Is(err, ErrAuthExpired) {
		t.Errorf("older invitation: %v", err)
	}
	if item, _, err := f.InvitationPreview(ctx, old.Token); !errors.Is(err, ErrAuthExpired) || item.Status != "revoked" {
		t.Fatal("removed member invitation was not revoked")
	}
	if _, err := f.db.ExecContext(ctx, "UPDATE workspace_invitations SET status='pending' WHERE id=?", old.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.AcceptInvitation(ctx, old.Token, user.ID); !errors.Is(err, ErrAuthExpired) {
		t.Errorf("legacy removal: %v", err)
	}
	if _, err := f.AcceptInvitation(ctx, invite(user, "member").Token, user.ID); err != nil {
		t.Fatal(err)
	}
	enable := func(on bool) {
		t.Helper()
		if err := f.MutateWorkspace(WithColdWork(ctx, "directory fixture"), f.data.Workspace.URLKey, "scim.test", "workspace", nil, func(data *domain.Bootstrap) error { data.WorkspaceSettings.SCIMEnabled = on; return nil }); err != nil {
			t.Fatal(err)
		}
	}
	enable(true)
	token, err := f.CreateSCIMToken(ctx, ws, "directory")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.CreateSCIMUser(ctx, ws, SCIMUserInput{UserName: user.Email, Email: user.Email, Active: false}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.AcceptInvitation(ctx, invite(user, "member").Token, user.ID); !errors.Is(err, ErrAuthExpired) {
		t.Errorf("directory suspension: %v", err)
	}
	if _, status, err := f.WorkspaceRole(ctx, ws, user.ID); err != nil || status != "suspended" {
		t.Errorf("status %q: %v", status, err)
	}
	enable(false)
	if _, err := f.AcceptInvitation(ctx, invite(user, "member").Token, user.ID); err != nil {
		t.Fatalf("disabled directory: %v", err)
	}
	if err := f.SuspendMember(ctx, ws, user.ID); err != nil {
		t.Fatal(err)
	}
	enable(true)
	if err := f.RevokeSCIMToken(ctx, ws, token.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.AcceptInvitation(ctx, invite(user, "member").Token, user.ID); err != nil {
		t.Fatalf("revoked token: %v", err)
	}
}

func TestInvitationSenderAtAcceptance(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, ws := t.Context(), f.data.Workspace.ID
	const team = "sender-check"
	createScopedTeam(t, f.SQLiteStore, f.data.Workspace.URLKey, team)
	sender := originTestMember(t, f.SQLiteStore, f.data, ws+" sender")
	for _, role := range []string{"owner", "admin"} {
		if err := f.UpdateMemberRole(ctx, ws, sender.ID, "admin"); err != nil {
			t.Fatal(err)
		}
		guest := originTestMember(t, f.SQLiteStore, f.data, ws+" guest "+role)
		if err := f.UpdateMemberRole(ctx, ws, guest.ID, "guest"); err != nil {
			t.Fatal(err)
		}
		user, _, err := f.Register(ctx, "Joining", ws+"-"+role+"@example.test", "test-password")
		if err != nil {
			t.Fatal(err)
		}
		first, err := f.Invite(ctx, ws, sender.ID, guest.Email, role, nil)
		if err != nil {
			t.Fatal(err)
		}
		second, err := f.Invite(ctx, ws, sender.ID, user.Email, role, []string{team})
		if err != nil {
			t.Fatal(err)
		}
		if err := f.UpdateMemberRole(ctx, ws, sender.ID, "member"); err != nil {
			t.Fatal(err)
		}
		// Even without teams, an elevated invitation depends on both people.
		var accounts, memberships bool
		observed := WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
			if !slices.Contains(args, any(sender.ID)) || !slices.Contains(args, any(guest.ID)) {
				return
			}
			if strings.Contains(q, "FROM auth_users") && strings.Contains(q, "ORDER BY "+rowLockOrder(f.dialect, "id")+" FOR SHARE") {
				accounts = true
			}
			if strings.Contains(q, "FROM workspace_memberships") && strings.Contains(q, "ORDER BY "+rowLockOrder(f.dialect, "user_id")+" FOR UPDATE") {
				memberships = accounts
			}
		})
		if got, err := f.AcceptInvitation(observed, first.Token, guest.ID); err != nil || got.Role != "Guest" {
			t.Errorf("guest got %q: %v", got.Role, err)
		}
		if f.dialect != "sqlite" && !memberships {
			t.Error("expected both accounts before both memberships")
		}
		if got, err := f.AcceptInvitationWithChanges(ctx, second.Token, user.ID); err != nil || got.Membership.Role != "Member" || len(got.Changes) != 0 {
			t.Errorf("new member got %q, %d teams: %v", got.Membership.Role, len(got.Changes), err)
		}
	}
}

func TestInvitationGuestNeedsTeam(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, ws := t.Context(), f.data.Workspace.ID
	const team = "guest-invite"
	createScopedTeam(t, f.SQLiteStore, f.data.Workspace.URLKey, team)
	sender := originTestMember(t, f.SQLiteStore, f.data, "Guest sender "+ws)
	if err := f.SetTeamMembership(ctx, ws, team, sender.ID, "member", true); err != nil {
		t.Fatal(err)
	}
	u, _, err := f.Register(ctx, "Guest", ws+"-guest@example.test", "test-password")
	if err != nil {
		t.Fatal(err)
	}
	inv, err := f.Invite(ctx, ws, sender.ID, u.Email, "guest", []string{team})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.SuspendMember(ctx, ws, sender.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.AcceptInvitation(ctx, inv.Token, u.ID); !errors.Is(err, ErrInvalidValue) || !strings.Contains(err.Error(), "team") {
		t.Fatalf("guest refusal: %v", err)
	}
	if _, _, err := f.InvitationPreview(ctx, inv.Token); err != nil {
		t.Fatalf("preview: %v", err)
	}
	if err := f.ResumeMember(ctx, ws, sender.ID); err != nil {
		t.Fatal(err)
	}
	if result, err := f.AcceptInvitationWithChanges(ctx, inv.Token, u.ID); err != nil || result.Membership.Role != "Guest" || len(result.Changes) != 1 {
		t.Fatalf("guest retry: %v", err)
	}
}

func TestInvitationRevocationOrder(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, ws := t.Context(), f.data.Workspace.ID
	u := originTestMember(t, f.SQLiteStore, f.data, "Departing "+ws)
	other, err := f.Invite(ctx, ws, f.data.Viewer.ID, "other@example.test", "member", nil)
	if err != nil {
		t.Fatal(err)
	}
	var want, got []string
	for range 3 {
		inv, err := f.Invite(ctx, ws, f.data.Viewer.ID, u.Email, "member", nil)
		if err != nil {
			t.Fatal(err)
		}
		want = append(want, inv.ID)
	}
	slices.Sort(want)
	read := false
	observed := WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
		if strings.HasPrefix(q, "SELECT id FROM workspace_invitations") {
			read = true
			if strings.Contains(q, "FOR UPDATE") || strings.Contains(q, "FOR SHARE") {
				t.Error("expected a plain invitation read")
			}
		}
		if strings.HasPrefix(q, "UPDATE workspace_invitations SET status='revoked'") {
			if !read || !strings.Contains(q, "WHERE id=?") || !strings.Contains(q, "status='pending'") {
				t.Error("expected a pending invitation by id")
				return
			}
			got = append(got, args[0].(string))
		}
		if strings.HasPrefix(q, "DELETE FROM team_memberships") && !slices.Equal(got, want) {
			t.Error("expected invitation updates before team removal")
		}
	})
	if err := f.RemoveMember(observed, ws, u.ID); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("expected %d ordered updates, got %d", len(want), len(got))
	}
	if _, _, err := f.InvitationPreview(ctx, other.Token); err != nil {
		t.Fatal(err)
	}
}

func TestInvitationExistingTeamParents(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, ws, key := t.Context(), f.data.Workspace.ID, f.data.Workspace.URLKey
	const parent, root = "return-parent", "return-root"
	createScopedTeam(t, f.SQLiteStore, key, root)
	createScopedTeam(t, f.SQLiteStore, key, parent)
	patchTeamParent(t, f.SQLiteStore, key, parent, root)
	for _, kind := range []string{"invite", "return", "promote", "resume", "guest", "app", "directory"} {
		t.Run(kind, func(t *testing.T) {
			child := "child-" + kind
			if kind == "directory" {
				child = "hr:org:node:child"
			}
			createScopedTeam(t, f.SQLiteStore, key, child)
			u := originTestMember(t, f.SQLiteStore, f.data, kind+" "+ws)
			if err := f.SetTeamMembership(ctx, ws, child, u.ID, "member", true); err != nil {
				t.Fatal(err)
			}
			if kind != "return" && kind != "resume" && kind != "directory" {
				role := "guest"
				if kind == "app" {
					role = "app"
				}
				if _, err := f.db.ExecContext(ctx, "UPDATE workspace_memberships SET role=? WHERE workspace_id=? AND user_id=?", role, ws, u.ID); err != nil {
					t.Fatal(err)
				}
			}
			if kind != "invite" && kind != "promote" {
				if err := f.SuspendMember(ctx, ws, u.ID); err != nil {
					t.Fatal(err)
				}
			}
			patchTeamParent(t, f.SQLiteStore, key, child, parent)
			if _, found := originOf(t, f.SQLiteStore, ws, parent, u.ID); found {
				t.Fatal("parent before return")
			}
			switch kind {
			case "invite", "return":
				offer, err := f.Invite(ctx, ws, f.data.Viewer.ID, u.Email, "member", nil)
				if err != nil {
					t.Fatal(err)
				}
				got, err := f.AcceptInvitationWithChanges(ctx, offer.Token, u.ID)
				if err != nil || len(got.Changes) != 2 {
					t.Fatalf("inherited changes %v, %v", got.Changes, err)
				}
				for _, change := range got.Changes {
					if !change.Inherited || change.Origin != domain.TeamMemberOriginManual {
						t.Fatal("expected inherited manual membership")
					}
				}
			case "promote":
				if err := f.UpdateMemberRole(ctx, ws, u.ID, "admin"); err != nil {
					t.Fatal(err)
				}
			default:
				if err := f.ResumeMember(ctx, ws, u.ID); err != nil {
					t.Fatal(err)
				}
			}
			for _, id := range []string{parent, root} {
				m, found := originOf(t, f.SQLiteStore, ws, id, u.ID)
				if found != (kind != "guest" && kind != "app" && kind != "directory") || found && m.Role != "member" {
					t.Fatalf("parent %s: %v, %v", id, found, m.Role)
				}
			}
		})
	}
}

func TestInvitationPolicyAfterPeerRename(t *testing.T) {
	config := journalScaleDatabaseConfig(t)
	f := openJournalScaleDatabase(t, config)
	ctx := WithColdWork(ContextWithActor(t.Context(), f.data.Viewer), "rename workspace")
	old := idgen.New("before-")
	data, err := f.CreateWorkspace(ctx, "Invitations", old, "us")
	if err != nil {
		t.Fatal(err)
	}
	ws := data.Workspace.ID
	const team = "invited-team"
	createScopedTeam(t, f.SQLiteStore, old, team)
	joining, _, err := f.Register(t.Context(), "Joining", ws+"-joining@example.test", "test-password")
	if err != nil {
		t.Fatal(err)
	}
	invite, err := f.Invite(ctx, ws, f.data.Viewer.ID, joining.Email, "owner", []string{team})
	if err != nil {
		t.Fatal(err)
	}
	peer, err := OpenDatabaseContext(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	next := data.Workspace
	next.URLKey = idgen.New("after-")
	if _, err := f.UpdateWorkspace(ctx, old, next); err != nil {
		t.Fatal(err)
	}
	defer f.DeleteWorkspace(ctx, next.URLKey)
	if err := f.MutateWorkspace(ctx, next.URLKey, "scim.test", "workspace", nil, func(data *domain.Bootstrap) error {
		data.WorkspaceSettings.SCIMEnabled = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.CreateSCIMToken(ctx, ws, "directory"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.CreateSCIMUser(ctx, ws, SCIMUserInput{UserName: joining.Email, Role: "member", RoleExplicit: true, Active: true}); err != nil {
		t.Fatal(err)
	}
	suspended := parentFixtureMember(t, scaleFixture{f.SQLiteStore, data}, "suspended")
	if err := f.SuspendMember(ctx, ws, suspended); err != nil {
		t.Fatal(err)
	}
	another, err := f.Invite(ctx, ws, f.data.Viewer.ID, ws+"-suspended@example.test", "member", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := peer.AcceptInvitationWithChanges(t.Context(), another.Token, suspended); !errors.Is(err, ErrAuthExpired) {
		t.Errorf("directory suspension: %v", err)
	}
	accepted, err := peer.AcceptInvitationWithChanges(t.Context(), invite.Token, joining.ID)
	if err != nil || accepted.Membership.Workspace.URLKey != next.URLKey || accepted.Membership.Role != "Member" {
		t.Fatalf("key %q, role %q: %v", accepted.Membership.Workspace.URLKey, accepted.Membership.Role, err)
	}
	if member, ok := originOf(t, peer, ws, team, joining.ID); !ok || member.Role != "member" || member.Origin != domain.TeamMemberOriginInvitation {
		t.Errorf("invited membership: %+v", member)
	}
	source, ok := peer.memberDirectorySource(t.Context(), next.URLKey)
	if !ok || !slices.ContainsFunc(source.Users, func(u domain.User) bool { return u.ID == joining.ID }) {
		t.Error("missing member in renamed workspace directory")
	}
}
