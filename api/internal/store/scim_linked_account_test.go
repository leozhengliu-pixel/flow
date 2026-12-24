package store

import (
	"context"
	"errors"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

// SCIM must not enrol an account it does not control: an existing account
// matched by email gets an invitation, not a membership, and the enterprise
// sign-in rule that links by trusted email keeps refusing it until the
// account's owner accepts.
func TestSCIMExistingAccountJoinsOnlyByAcceptingAnInvitation(t *testing.T) {
	f := newIdentityLinkFixture(t)
	ctx := t.Context()
	if _, err := f.repository.db.ExecContext(ctx, `DELETE FROM workspace_memberships WHERE workspace_id=? AND user_id=?`, f.workspaceID, f.victimID); err != nil {
		t.Fatal(err)
	}
	policy := ExternalLinkPolicy{TrustedEmail: true, MembershipWorkspaceID: f.workspaceID}
	var nameBefore string
	if err := f.repository.db.QueryRowContext(ctx, `SELECT name FROM auth_users WHERE id=?`, f.victimID).Scan(&nameBefore); err != nil {
		t.Fatal(err)
	}

	item, err := f.repository.CreateSCIMUser(ctx, f.workspaceID, SCIMUserInput{UserName: "victim@example.com", ExternalID: "emp-9", DisplayName: "Renamed By Directory", Role: "admin", RoleExplicit: true, Active: true})
	if err != nil {
		t.Fatal(err)
	}
	if !item.Linked || !item.LinkedExisting || item.MemberStatus != "" || item.Active() || item.Invitation == nil || item.Invitation.Token == "" || item.Invitation.Email != "victim@example.com" {
		t.Fatalf("created = %+v", item)
	}
	if item.User.DisplayName == nameBefore && nameBefore != "Renamed By Directory" {
		// the resource shows the directory's own name for an account that has not joined
		t.Fatalf("resource leaked the account's name: %q", item.User.DisplayName)
	}
	if n := f.count(t, `SELECT COUNT(*) FROM workspace_memberships WHERE workspace_id=? AND user_id=?`, f.workspaceID, f.victimID); n != 0 {
		t.Fatalf("SCIM created %d memberships", n)
	}
	var name string
	var active int
	if err := f.repository.db.QueryRowContext(ctx, `SELECT name,active FROM auth_users WHERE id=?`, f.victimID).Scan(&name, &active); err != nil || name != nameBefore || active != 1 {
		t.Fatalf("SCIM rewrote the account: name=%q active=%d err=%v", name, active, err)
	}
	// Later writes from the directory keep the account untouched and not enrolled.
	if _, err := f.repository.UpdateSCIMUser(ctx, f.workspaceID, f.victimID, SCIMUserInput{UserName: "victim@example.com", ExternalID: "emp-9", DisplayName: "Renamed Again", Active: false}); err != nil {
		t.Fatal(err)
	}
	if err := f.repository.db.QueryRowContext(ctx, `SELECT name,active FROM auth_users WHERE id=?`, f.victimID).Scan(&name, &active); err != nil || name != nameBefore || active != 1 {
		t.Fatalf("SCIM update rewrote the account: name=%q active=%d err=%v", name, active, err)
	}
	if n := f.count(t, `SELECT COUNT(*) FROM workspace_memberships WHERE workspace_id=? AND user_id=?`, f.workspaceID, f.victimID); n != 0 {
		t.Fatalf("a SCIM update created %d memberships", n)
	}
	// The pending state is not "an active member": the trusted-email link is refused.
	if _, _, err := f.repository.LoginExternalIdentityWithPolicy(ctx, "enterprise:corp", "https://idp.corp.example", "corp-sub", "victim", "victim@example.com", "Victim", "", `{}`, false, policy); !errors.Is(err, ErrIdentityConflict) {
		t.Fatalf("pending account was linked by the enterprise sign-in: %v", err)
	}
	if _, err := f.repository.AcceptInvitation(ctx, item.Invitation.Token, f.victimID); !errors.Is(err, ErrAuthExpired) {
		t.Fatalf("inactive invitation: %v", err)
	}
	item, err = f.repository.UpdateSCIMUser(ctx, f.workspaceID, f.victimID, SCIMUserInput{UserName: "victim@example.com", ExternalID: "emp-9", Active: true})
	if err != nil || item.Invitation == nil || item.Invitation.Role != "admin" {
		t.Fatalf("activation invitation: %v", err)
	}
	// Accepting while signed in as the account is what makes it a member.
	if _, err := f.repository.AcceptInvitation(ctx, item.Invitation.Token, f.victimID); err != nil {
		t.Fatal(err)
	}
	read, err := f.repository.SCIMUser(ctx, f.workspaceID, f.victimID)
	if err != nil || read.MemberStatus != "active" || !read.Active() || read.Role != "admin" {
		t.Fatalf("after acceptance: %+v err=%v", read, err)
	}
	if _, _, err := f.repository.LoginExternalIdentityWithPolicy(ctx, "enterprise:corp", "https://idp.corp.example", "corp-sub", "victim", "victim@example.com", "Victim", "", `{}`, false, policy); err != nil {
		t.Fatalf("accepted member was refused: %v", err)
	}
}

// New accounts are provisioned as before, and an existing account that is
// already a member of the workspace is linked without an invitation.
func TestSCIMNewAndAlreadyMemberAccountsUnchanged(t *testing.T) {
	f := newIdentityLinkFixture(t)
	ctx := t.Context()
	created, err := f.repository.CreateSCIMUser(ctx, f.workspaceID, SCIMUserInput{UserName: "fresh@example.com", ExternalID: "emp-1", Active: true})
	if err != nil || created.Linked || created.Invitation != nil || created.MemberStatus != "active" || !created.Active() {
		t.Fatalf("new user = %+v err=%v", created, err)
	}
	member, err := f.repository.CreateSCIMUser(ctx, f.workspaceID, SCIMUserInput{UserName: "victim@example.com", ExternalID: "emp-2", Active: true})
	if err != nil || !member.Linked || member.Invitation != nil || member.MemberStatus != "active" || member.User.ID != f.victimID {
		t.Fatalf("existing member = %+v err=%v", member, err)
	}
}

func TestSCIMInvitationLifecycle(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, ws := t.Context(), f.data.Workspace.ID
	u, _, err := f.Register(ctx, "Linked", ws+"-linked@example.test", "test-password")
	if err != nil {
		t.Fatal(err)
	}
	old, err := f.Invite(ctx, ws, f.data.Viewer.ID, u.Email, "member", nil)
	if err != nil {
		t.Fatal(err)
	}
	input := SCIMUserInput{UserName: u.Email, Role: "admin", RoleExplicit: true}
	item, err := f.CreateSCIMUser(ctx, ws, input)
	if err != nil || item.Invitation != nil {
		t.Fatalf("inactive creation: %v", err)
	}
	revoked := func(token string) {
		t.Helper()
		if item, _, err := f.InvitationPreview(ctx, token); !errors.Is(err, ErrAuthExpired) || item.Status != "revoked" {
			t.Fatalf("status %q: %v", item.Status, err)
		}
	}
	revoked(old.Token)
	input.Active = true
	item, err = f.UpdateSCIMUser(ctx, ws, u.ID, input)
	if err != nil || item.Invitation == nil {
		t.Fatalf("activation: %v", err)
	}
	if _, err := f.DeprovisionSCIMUser(ctx, ws, u.ID); err != nil {
		t.Fatal(err)
	}
	revoked(item.Invitation.Token)
	restored, err := f.CreateSCIMUser(ctx, ws, input)
	if err != nil || restored.Invitation == nil || restored.Invitation.ID == item.Invitation.ID {
		t.Fatalf("restoration: %v", err)
	}
	if _, err := f.AcceptInvitation(ctx, restored.Invitation.Token, u.ID); err != nil {
		t.Fatal(err)
	}
}

func TestSCIMUserProvisionRollback(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, ws := t.Context(), f.data.Workspace.ID
	for _, tc := range []struct {
		address, statement string
		linked             bool
	}{
		{"new", "INSERT INTO auth_identities", false},
		{"existing", "INSERT INTO workspace_invitations", true},
	} {
		input := SCIMUserInput{UserName: ws + "-" + tc.address + "@example.test", Active: true}
		if tc.linked {
			if _, _, err := f.Register(ctx, "Existing", input.UserName, "test-password"); err != nil {
				t.Fatal(err)
			}
		}
		interrupted, cancel := context.WithCancel(ctx)
		hit := false
		observed := WithSQLStatementObserver(interrupted, func(q string) {
			if strings.Contains(q, tc.statement) {
				hit = true
				cancel()
			}
		})
		_, err := f.CreateSCIMUser(observed, ws, input)
		cancel()
		if !hit || err == nil {
			t.Fatalf("interrupt %s: %v", tc.statement, err)
		}
		if _, err := f.SCIMUser(ctx, ws, input.UserName); !errors.Is(err, ErrSCIMNotFound) {
			t.Fatalf("identity after rollback: %v", err)
		}
		var count int
		if err := f.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM auth_users WHERE email=?", input.UserName).Scan(&count); err != nil || count != boolInt(tc.linked) {
			t.Fatalf("accounts %d: %v", count, err)
		}
		item, err := f.CreateSCIMUser(ctx, ws, input)
		if err != nil || item.LinkedExisting != tc.linked || item.Active() == tc.linked || (item.Invitation != nil) != tc.linked {
			t.Fatalf("retry %s: linked %v active %v: %v", tc.address, item.LinkedExisting, item.Active(), err)
		}
	}
}

func TestSCIMInvitationWithoutAdministrator(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, ws := t.Context(), f.data.Workspace.ID
	u, _, err := f.Register(ctx, "Existing", ws+"-external@example.test", "test-password")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(ctx, "UPDATE workspace_memberships SET status='suspended' WHERE workspace_id=? AND role IN ('admin','owner')", ws); err != nil {
		t.Fatal(err)
	}
	item, err := f.CreateSCIMUser(ctx, ws, SCIMUserInput{UserName: u.Email, Role: "admin", RoleExplicit: true, Active: true})
	if err != nil || item.Invitation == nil || item.Invitation.Role != "admin" || item.MemberStatus != "" {
		t.Fatalf("directory invitation: %v", err)
	}
	if _, _, err := f.InvitationPreview(ctx, item.Invitation.Token); err != nil {
		t.Fatal(err)
	}
}

func TestSCIMInvitationEffectiveRole(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, ws := t.Context(), f.data.Workspace.ID
	if err := f.MutateWorkspace(WithColdWork(ctx, "directory fixture"), f.data.Workspace.URLKey, "scim.test", "workspace", nil, func(data *domain.Bootstrap) error { data.WorkspaceSettings.SCIMEnabled = true; return nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := f.CreateSCIMToken(ctx, ws, "directory"); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"manual", "demotion", "group"} {
		u, _, err := f.Register(ctx, "Joining", ws+"-"+kind+"@example.test", "test-password")
		if err != nil {
			t.Fatal(err)
		}
		var token string
		input := SCIMUserInput{UserName: u.Email, Role: "member", RoleExplicit: true, Active: kind != "group"}
		if kind == "manual" {
			inv, err := f.Invite(ctx, ws, f.data.Viewer.ID, u.Email, "owner", nil)
			if err != nil {
				t.Fatal(err)
			}
			token = inv.Token
		}
		if kind == "demotion" {
			input.Role = "admin"
		}
		person, err := f.CreateSCIMUser(ctx, ws, input)
		if err != nil {
			t.Fatal(err)
		}
		want := "Member"
		switch kind {
		case "demotion":
			if person.Invitation == nil {
				t.Fatal("missing invitation")
			}
			token = person.Invitation.Token
			input.Role = "member"
			if _, err := f.UpdateSCIMUser(ctx, ws, u.ID, input); err != nil {
				t.Fatal(err)
			}
		case "group":
			g, err := f.CreateSCIMGroup(ctx, ws, "", "Operators", "admin")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.ReplaceSCIMGroupMembers(ctx, ws, g.ID, []string{u.ID}); err != nil {
				t.Fatal(err)
			}
			input.Active = true
			person, err = f.UpdateSCIMUser(ctx, ws, u.ID, input)
			if err != nil || person.Invitation == nil || person.Invitation.Role != "admin" {
				t.Fatalf("activation role: %v", err)
			}
			token = person.Invitation.Token
			want = "Admin"
		}
		if got, err := f.AcceptInvitation(ctx, token, u.ID); err != nil || got.Role != want {
			t.Errorf("%s role %s, want %s: %v", kind, got.Role, want, err)
		}
	}
}

func TestSCIMGuestInvitationWithoutTeam(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, ws := t.Context(), f.data.Workspace.ID
	user, _, err := f.Register(ctx, "Guest", ws+"-guest@example.test", "test-password")
	if err != nil {
		t.Fatal(err)
	}
	item, err := f.CreateSCIMUser(ctx, ws, SCIMUserInput{UserName: user.Email, Role: "guest", RoleExplicit: true, Active: true})
	if err != nil || item.Invitation == nil {
		t.Fatalf("linked guest: %v", err)
	}
	if _, err := f.Invite(ctx, ws, f.data.Viewer.ID, user.Email, "guest", nil); err == nil {
		t.Fatal("expected a team for a personal invitation")
	}
	got, err := f.AcceptInvitationWithChanges(ctx, item.Invitation.Token, user.ID)
	if err != nil || got.Membership.Role != "Guest" || len(got.Changes) != 0 {
		t.Fatalf("role %s, changes %d: %v", got.Membership.Role, len(got.Changes), err)
	}
}

func TestSCIMEmailVerificationOnActivation(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, ws := t.Context(), f.data.Workspace.ID
	for _, kind := range []string{"activation", "restore", "linked", "linked-restore", "no-address"} {
		t.Run(kind, func(t *testing.T) {
			linked := strings.HasPrefix(kind, "linked")
			in := SCIMUserInput{UserName: ws + "-" + kind + "@example.test", ExternalID: kind}
			if kind == "no-address" {
				in.UserName = kind
			}
			if linked {
				if _, _, err := f.Register(ctx, "Existing", in.UserName, "test-password"); err != nil {
					t.Fatal(err)
				}
			}
			item, err := f.CreateSCIMUser(ctx, ws, in)
			if err != nil || item.LinkedExisting != linked || item.User.EmailVerified {
				t.Fatalf("inactive: %v", err)
			}
			id := item.User.ID
			in.Active = true
			if strings.HasSuffix(kind, "restore") {
				if _, err := f.DeprovisionSCIMUser(ctx, ws, id); err != nil {
					t.Fatal(err)
				}
				item, err = f.CreateSCIMUser(ctx, ws, in)
			} else {
				item, err = f.UpdateSCIMUser(ctx, ws, id, in)
			}
			if err != nil || item.User.ID != id || item.LinkedExisting != linked {
				t.Fatalf("activation: %v", err)
			}
			verified := func() string {
				var stamp string
				if err := f.db.QueryRowContext(ctx, `SELECT COALESCE(email_verified_at,'') FROM auth_users WHERE id=?`, id).Scan(&stamp); err != nil {
					t.Fatal(err)
				}
				return stamp
			}
			stamp := verified()
			if (stamp != "") != (!linked && kind != "no-address") {
				t.Fatal("unexpected verification state")
			}
			if _, err := f.UpdateSCIMUser(ctx, ws, id, in); err != nil || verified() != stamp {
				t.Fatalf("repeat changed verification: %v", err)
			}
		})
	}
}

func TestSCIMAdministratorAfterWorkspaceChange(t *testing.T) {
	for _, action := range []string{"accept", "appoint", "resume"} {
		t.Run(action, func(t *testing.T) {
			f := journalScaleDatabase(t)
			ctx, ws := t.Context(), f.data.Workspace.ID
			if err := f.MutateWorkspace(WithColdWork(ctx, "directory fixture"), f.data.Workspace.URLKey, "scim.test", "workspace", nil, func(data *domain.Bootstrap) error { data.WorkspaceSettings.SCIMEnabled = true; return nil }); err != nil {
				t.Fatal(err)
			}
			if _, err := f.CreateSCIMToken(ctx, ws, "directory"); err != nil {
				t.Fatal(err)
			}
			in := SCIMUserInput{UserName: ws + "-first@example.test", Role: "admin", RoleExplicit: true, Active: true}
			first, err := f.CreateSCIMUser(ctx, ws, in)
			if err != nil {
				t.Fatal(err)
			}
			if err := f.SuspendMember(ctx, ws, f.data.Viewer.ID); err != nil {
				t.Fatal(err)
			}
			in.Role = "member"
			if _, err := f.UpdateSCIMUser(ctx, ws, first.User.ID, in); err != nil {
				t.Fatal(err)
			}
			check := func(id, want string) {
				t.Helper()
				if role, status, err := f.WorkspaceRole(ctx, ws, id); err != nil || role != want || status != "active" {
					t.Fatalf("want %s, got %s %s: %v", want, role, status, err)
				}
			}
			check(first.User.ID, "admin")
			switch action {
			case "accept":
				u, _, err := f.Register(ctx, "Joining", ws+"-next@example.test", "test-password")
				if err != nil {
					t.Fatal(err)
				}
				next, err := f.CreateSCIMUser(ctx, ws, SCIMUserInput{UserName: u.Email, Active: true, RoleExplicit: true, Role: "admin"})
				if err != nil || next.Invitation == nil {
					t.Fatalf("invitation: %v", err)
				}
				check(first.User.ID, "admin")
				if _, err := f.AcceptInvitation(ctx, next.Invitation.Token, u.ID); err != nil {
					t.Fatal(err)
				}
				check(u.ID, "admin")
			case "appoint":
				u := originTestMember(t, f.SQLiteStore, f.data, "Next "+ws)
				if err := f.UpdateMemberRole(ctx, ws, u.ID, "admin"); err != nil {
					t.Fatal(err)
				}
				check(u.ID, "admin")
			case "resume":
				if err := f.ResumeMember(ctx, ws, f.data.Viewer.ID); err != nil {
					t.Fatal(err)
				}
				check(f.data.Viewer.ID, "owner")
			}
			check(first.User.ID, "member")
		})
	}
}

func TestSCIMAdministratorAfterProvisioningEnds(t *testing.T) {
	for _, mode := range []string{"disabled", "revoked"} {
		for _, action := range []string{"appoint", "resume", "join"} {
			t.Run(mode+"/"+action, func(t *testing.T) {
				ctx := t.Context()
				config := journalScaleDatabaseConfig(t)
				f := openJournalScaleDatabase(t, config)
				ws, key := f.data.Workspace.ID, f.data.Workspace.URLKey
				enable := func(repo *SQLiteStore, on bool) {
					t.Helper()
					if err := repo.MutateWorkspace(WithColdWork(ctx, "directory fixture"), key, "scim.test", "workspace", nil, func(data *domain.Bootstrap) error {
						data.WorkspaceSettings.SCIMEnabled = on
						return nil
					}); err != nil {
						t.Fatal(err)
					}
				}
				enable(f.SQLiteStore, true)
				token, err := f.CreateSCIMToken(ctx, ws, "directory")
				if err != nil {
					t.Fatal(err)
				}
				first, err := f.CreateSCIMUser(ctx, ws, SCIMUserInput{UserName: ws + "-first@example.test", Role: "member", RoleExplicit: true, Active: true})
				if err != nil {
					t.Fatal(err)
				}
				switch {
				case mode == "revoked":
					if err := f.RevokeSCIMToken(ctx, ws, token.ID); err != nil {
						t.Fatal(err)
					}
				case action == "appoint":
					peer, err := OpenDatabaseContext(ctx, config)
					if err != nil {
						t.Fatal(err)
					}
					defer peer.Close()
					if err := peer.ReloadWorkspace(ctx, key); err != nil {
						t.Fatal(err)
					}
					enable(peer, false)
				default:
					enable(f.SQLiteStore, false)
				}
				if err := f.UpdateMemberRole(ctx, ws, first.User.ID, "admin"); err != nil {
					t.Fatal(err)
				}
				check := func(id string) {
					t.Helper()
					if role, status, err := f.WorkspaceRole(ctx, ws, id); err != nil || role != "admin" || status != "active" {
						t.Fatalf("want active admin, got %s %s: %v", role, status, err)
					}
				}
				check(first.User.ID)
				switch action {
				case "appoint":
					next := originTestMember(t, f.SQLiteStore, f.data, "Next "+ws)
					if mode == "disabled" {
						if data, _, ok := f.workspaceByID(ws); !ok || !data.WorkspaceSettings.SCIMEnabled {
							t.Fatal("expected the first store to still show provisioning enabled")
						}
					}
					if err := f.UpdateMemberRole(ctx, ws, next.ID, "admin"); err != nil {
						t.Fatal(err)
					}
					check(next.ID)
				case "resume":
					if err := f.SuspendMember(ctx, ws, f.data.Viewer.ID); err != nil {
						t.Fatal(err)
					}
					if err := f.ResumeMember(ctx, ws, f.data.Viewer.ID); err != nil {
						t.Fatal(err)
					}
				case "join":
					next, _, err := f.Register(ctx, "Joining", ws+"-next@example.test", "test-password")
					if err != nil {
						t.Fatal(err)
					}
					invite, err := f.Invite(ctx, ws, first.User.ID, next.Email, "admin", nil)
					if err != nil {
						t.Fatal(err)
					}
					if _, err := f.AcceptInvitation(ctx, invite.Token, next.ID); err != nil {
						t.Fatal(err)
					}
					check(next.ID)
				}
				check(first.User.ID)
			})
		}
	}
}
