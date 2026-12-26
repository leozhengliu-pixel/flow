package store

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// Three writers read their actor's role while they hold the store lock. Checking
// the stored viewer must not take that lock again.
func TestActorRoleReadUnderTheStoreLock(t *testing.T) {
	for _, write := range []struct {
		name, event string
		payload     any
		project     bool
		edit        func(next *domain.Bootstrap, member string) string
	}{
		{"team", "team.created", nil, false, func(next *domain.Bootstrap, _ string) string {
			next.Teams = append(next.Teams, domain.Team{ID: "team-lock", Name: "Lock", Key: "LCK"})
			return "team-lock"
		}},
		{"user settings", "user_settings.updated", map[string]any{"firstDay": "monday"}, false, func(next *domain.Bootstrap, member string) string {
			next.UserSettings[member] = domain.UserSettings{UserID: member, FirstDay: "monday"}
			return member
		}},
		{"project record", "project.updated", map[string]any{"name": "Renamed"}, true, func(next *domain.Bootstrap, _ string) string {
			next.Projects[0].Name = "Renamed"
			return next.Projects[0].ID
		}},
	} {
		t.Run(write.name, func(t *testing.T) {
			repo, data := originTestStore(t)
			member := originTestMember(t, repo, data, "Lock Reader")
			member.Active = true
			ctx := WithColdWork(ContextWithActor(t.Context(), member), "store lock fixture")
			if write.project {
				project := data.Projects[0].ID
				ctx = WithProjectRecordSelection(ctx, func(domain.Bootstrap) (MetadataRecordScope, bool) {
					return MetadataRecordScope{Write: []RecordKey{{Kind: "projects", ID: project}}}, true
				})
			}
			role, done := "", make(chan error, 1)
			go func() {
				done <- repo.coldLegacyMutation(ctx, data.Workspace.URLKey, write.event, write.payload, func(next *domain.Bootstrap) (string, error) {
					role = next.ViewerRole
					return write.edit(next, member.ID), nil
				})
			}()
			select {
			case err := <-done:
				if err != nil || role != "member" {
					t.Fatalf("role %q, %v", role, err)
				}
			case <-time.After(30 * time.Second):
				t.Fatal("the write waits for a lock it holds")
			}
		})
	}
}

// An image writer may already have read metadata in its transaction
// when a role change commits. Eligibility must use the current role.
func TestStoredViewerCurrentRead(t *testing.T) {
	f := journalScaleDatabase(t)
	ws, key := f.data.Workspace.ID, f.data.Workspace.URLKey
	editor := originTestMember(t, f.SQLiteStore, f.data, "Image "+ws)
	ctx := ContextWithServerViewer(t.Context(), editor)
	demote := func() {
		if err := f.UpdateMemberRole(t.Context(), ws, editor.ID, "guest"); err != nil {
			t.Fatal(err)
		}
	}
	if f.dialect == "sqlite" {
		demote()
	}
	tx, err := f.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if f.dialect != "sqlite" {
		if _, take, err := f.viewerStamp(ctx, tx, key); err != nil || !take {
			t.Fatalf("initial editor eligibility %v: %v", take, err)
		}
		demote()
	}
	written := editor
	if err := f.recheckViewer(ctx, tx, key, f.data.Viewer, &written, false); err != nil {
		t.Fatal(err)
	}
	if written.ID != f.data.Viewer.ID {
		t.Error("viewer changed after the editor became a guest")
	}
	// A peer has already filled the slot that the writer read as vacant.
	written = editor
	if err := f.recheckViewer(ctx, tx, key, domain.User{}, &written, false); err != nil {
		t.Fatal(err)
	}
	if written.ID != f.data.Viewer.ID || written.DisplayName != f.data.Viewer.DisplayName {
		t.Error("expected the current viewer from the workspace row")
	}
}

func TestSoleOwnerBecomesAdmin(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, ws, id := t.Context(), f.data.Workspace.ID, f.data.Viewer.ID
	if err := f.UpdateMemberRole(ctx, ws, id, "admin"); err != nil {
		t.Fatal(err)
	}
	if err := f.UpdateMemberRole(ctx, ws, id, "member"); !errors.Is(err, ErrLastAdmin) {
		t.Fatalf("last administrator: %v", err)
	}
	if role, status, err := f.WorkspaceRole(ctx, ws, id); err != nil || role != "admin" || status != "active" {
		t.Fatalf("role %q, status %q, %v", role, status, err)
	}
}

func TestStoredViewerLastOwner(t *testing.T) {
	for name, open := range loopAppendStoreOpeners(t) {
		t.Run(name, func(t *testing.T) {
			f := seedJournalScaleDatabase(t, open())
			ctx, ws := t.Context(), f.data.Workspace.ID
			first := f.data.Viewer.ID
			second, token, err := f.Register(ctx, "Other owner", ws+"@example.test", "other-owner-fixture")
			if err != nil {
				t.Fatal(err)
			}
			if err := f.VerifyEmail(ctx, token); err != nil {
				t.Fatal(err)
			}
			if err := f.EnsureWorkspaceMembership(ctx, ws, second.ID); err != nil {
				t.Fatal(err)
			}
			if err := f.UpdateMemberRole(ctx, ws, second.ID, "owner"); err != nil {
				t.Fatal(err)
			}
			// Both requests have finished admission. The first commits before the
			// second takes the workspace row.
			if err := f.ensureAdminRemains(ctx, ws, second.ID); err != nil {
				t.Fatal(err)
			}
			if err := f.SuspendMember(ctx, ws, first); err != nil {
				t.Fatal(err)
			}
			if err := f.changeMemberStatus(ctx, ws, second.ID, "suspended"); !errors.Is(err, ErrLastAdmin) {
				t.Errorf("second departure: %v", err)
			}
			if _, status, err := f.WorkspaceRole(ctx, ws, second.ID); err != nil || status != "active" {
				t.Errorf("successor status %q: %v", status, err)
			}
			if err := f.ReloadWorkspace(ctx, f.data.Workspace.URLKey); err != nil {
				t.Fatal(err)
			}
			if data, ok := f.WorkspaceMetadata(f.data.Workspace.URLKey); !ok || data.Viewer.ID != second.ID {
				t.Error("successor was not retained")
			}
			if err := f.ErasePersonFromWorkspace(ctx, f.data.Workspace.URLKey, second.ID); !errors.Is(err, ErrLastAdmin) {
				t.Fatalf("last administrator erasure: %v", err)
			}
			if role, status, err := f.WorkspaceRole(ctx, ws, second.ID); err != nil || role != "owner" || status != "active" {
				t.Fatalf("remaining owner %q %q, %v", role, status, err)
			}
			// Also cover erasing a stored viewer whose membership is already suspended.
			if _, err := f.db.ExecContext(ctx, `UPDATE workspace_memberships SET status='suspended' WHERE workspace_id=? AND user_id=?`, ws, second.ID); err != nil {
				t.Fatal(err)
			}
			if err := f.ErasePersonFromWorkspace(ctx, f.data.Workspace.URLKey, second.ID); err != nil {
				t.Fatal(err)
			}
			if data, ok := f.WorkspaceMetadata(f.data.Workspace.URLKey); !ok || data.Viewer.ID != "" {
				t.Error("expected no viewer after erasure with no successor")
			}
		})
	}
}

func TestStoredViewerJoinOrder(t *testing.T) {
	for name, open := range loopAppendStoreOpeners(t) {
		t.Run(name, func(t *testing.T) {
			f := seedJournalScaleDatabase(t, open())
			createScopedTeam(t, f.SQLiteStore, f.data.Workspace.URLKey, "moving-team")
			var account, team, joined bool
			ctx := WithSQLStatementObserver(t.Context(), func(q string) {
				if strings.Contains(q, "FROM auth_users") && strings.Contains(q, "FOR SHARE") {
					account = true
				}
				if strings.HasPrefix(q, "INSERT INTO team_memberships") {
					joined = true
				}
				if strings.Contains(q, "FROM team_memberships") && strings.Contains(q, "FOR UPDATE") {
					team = true
					if !account {
						t.Error("team lock before account")
					}
				}
			})
			if err := f.SetTeamMembership(ctx, f.data.Workspace.ID, "moving-team", f.data.Viewer.ID, "owner", true); err != nil {
				t.Fatal(err)
			}
			if !joined || f.dialect != "sqlite" && (!team || !account) {
				t.Error("missing membership locks")
			}
			createScopedTeam(t, f.SQLiteStore, f.data.Workspace.URLKey, "new-parent")
			account = false
			inserted, subtree := false, false
			move := WithSQLStatementArgsObserverForTesting(t.Context(), func(q string, args []any) {
				if strings.Contains(q, "FROM team_memberships") && strings.Contains(q, "SELECT DISTINCT user_id") {
					subtree = slices.Contains(args, any("moving-team")) && !slices.Contains(args, any(f.data.Teams[0].ID))
				}
				if strings.Contains(q, "FROM auth_users") && strings.Contains(q, "FOR SHARE") {
					account = subtree && len(args) == 1 && args[0] == f.data.Viewer.ID && strings.Contains(q, "ORDER BY id") && !strings.Contains(q, "team_memberships")
					if f.dialect == "mysql" && !strings.Contains(q, "FORCE INDEX (PRIMARY)") {
						t.Error("expected primary key account lookups")
					}
				}
				if strings.HasPrefix(q, "INSERT INTO team_memberships") {
					inserted = true
					if f.dialect != "sqlite" && !account {
						t.Error("parent membership before its account")
					}
				}
			})
			child := "moving-team"
			err := f.MutateWorkspace(WithColdWork(move, "team fixture"), f.data.Workspace.URLKey, "team.settings_updated", child, map[string]string{"parentTeamId": "new-parent"}, func(data *domain.Bootstrap) error {
				settings := data.TeamSettings[child]
				settings.ParentTeamID = "new-parent"
				data.TeamSettings[child] = settings
				return nil
			})
			if err != nil || !inserted {
				t.Fatalf("parent membership inserted %v: %v", inserted, err)
			}
		})
	}
}

func TestSCIMRetainsLastAdmin(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, ws := t.Context(), f.data.Workspace.ID
	input := SCIMUserInput{UserName: ws + "@example.test", Active: true, RoleExplicit: true, Role: "admin"}
	person, err := f.CreateSCIMUser(ctx, ws, input)
	if err != nil {
		t.Fatal(err)
	}
	id := person.User.ID
	// The directory has selected a new role. The other administrator's
	// suspension commits before the directory writes the membership.
	if err := f.setSCIMUserRole(ctx, ws, id, "member", time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := f.SuspendMember(ctx, ws, f.data.Viewer.ID); err != nil {
		t.Fatal(err)
	}
	group, err := f.CreateSCIMGroup(ctx, ws, "", "Members", "member")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.ReplaceSCIMGroupMembers(ctx, ws, group.ID, []string{id}); err != nil {
		t.Fatalf("group sync: %v", err)
	}
	if err := f.DeleteSCIMGroup(ctx, ws, group.ID); err != nil {
		t.Fatal(err)
	}
	for _, role := range []string{"member", "guest"} {
		input.Role = role
		if _, err := f.UpdateSCIMUser(ctx, ws, id, input); err != nil {
			t.Errorf("directory role %s: %v", role, err)
		}
		if got, status, err := f.WorkspaceRole(ctx, ws, id); err != nil || got != "admin" || status != "active" {
			t.Fatalf("remaining admin: %s, %s, %v", got, status, err)
		}
	}
	var direct string
	if err := f.db.QueryRowContext(ctx, `SELECT role FROM scim_user_roles WHERE workspace_id=? AND user_id=?`, ws, id).Scan(&direct); err != nil || direct != "guest" {
		t.Fatalf("direct role %q, %v", direct, err)
	}
	if err := f.ResumeMember(ctx, ws, f.data.Viewer.ID); err != nil {
		t.Fatal(err)
	}
	input.RoleExplicit = false
	if _, err := f.UpdateSCIMUser(ctx, ws, id, input); err != nil {
		t.Fatal(err)
	}
	if role, _, err := f.WorkspaceRole(ctx, ws, id); err != nil || role != "guest" {
		t.Fatalf("resync %q, %v", role, err)
	}
}

func TestSCIMAdministratorHandover(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, ws := t.Context(), f.data.Workspace.ID
	input := SCIMUserInput{UserName: ws + "a@example.test", Active: true, Role: "member", RoleExplicit: true}
	a, err := f.CreateSCIMUser(ctx, ws, input)
	if err != nil {
		t.Fatal(err)
	}
	b, err := f.CreateSCIMUser(ctx, ws, SCIMUserInput{UserName: ws + "b@example.test", Active: true})
	if err != nil {
		t.Fatal(err)
	}
	g, err := f.CreateSCIMGroup(ctx, ws, "", "Administrators", "admin")
	if err != nil {
		t.Fatal(err)
	}
	replace := func(ids ...string) {
		t.Helper()
		group, err := f.ReplaceSCIMGroupMembers(ctx, ws, g.ID, ids)
		if err != nil || len(group.Members) != len(ids) {
			t.Fatalf("members %d, %v", len(group.Members), err)
		}
	}
	check := func(id, want string) {
		t.Helper()
		if role, status, err := f.WorkspaceRole(ctx, ws, id); err != nil || role != want || status != "active" {
			t.Fatalf("want %s, got %s %s, %v", want, role, status, err)
		}
	}
	replace(a.User.ID)
	if err := f.SuspendMember(ctx, ws, f.data.Viewer.ID); err != nil {
		t.Fatal(err)
	}
	input.DisplayName = "New name"
	input.RoleExplicit = false
	writes := 0
	observed := WithSQLStatementObserver(ctx, func(q string) {
		if strings.Contains(q, "INSERT INTO workspace_memberships") || strings.Contains(q, "UPDATE workspace_memberships SET role") {
			writes++
		}
	})
	if _, err := f.UpdateSCIMUser(observed, ws, a.User.ID, input); err != nil || writes != 1 {
		t.Errorf("profile edit: %d role writes, %v", writes, err)
	}
	check(a.User.ID, "admin")
	replace(b.User.ID)
	check(a.User.ID, "member")
	check(b.User.ID, "admin")
	replace()
	check(b.User.ID, "admin")
	if err := f.ResumeMember(ctx, ws, f.data.Viewer.ID); err != nil {
		t.Fatal(err)
	}
	replace()
	check(b.User.ID, "member")
}

func TestTeamJoinReadsMembershipInWrite(t *testing.T) {
	f := journalScaleDatabase(t)
	ws, user := f.data.Workspace.ID, f.data.Viewer.ID
	createScopedTeam(t, f.SQLiteStore, f.data.Workspace.URLKey, "join-team")
	var checked bool
	ctx := WithSQLStatementObserver(t.Context(), func(q string) {
		if strings.Contains(q, "FROM workspace_memberships") && strings.Contains(q, "role,status") {
			if f.teamMembershipMu.TryLock() {
				f.teamMembershipMu.Unlock()
				t.Error("role read before entering the membership write")
			}
			checked = f.dialect == "sqlite" || strings.Contains(q, "FOR SHARE") || strings.Contains(q, "FOR UPDATE")
		}
		if strings.HasPrefix(q, "INSERT INTO team_memberships") && !checked {
			t.Error("team insert before checking the workspace membership")
		}
	})
	if err := f.SetTeamMembership(ctx, ws, "join-team", user, "member", true); err != nil || !checked {
		t.Fatalf("membership checked %v: %v", checked, err)
	}
}

func TestTeamMoveAfterRecordLocks(t *testing.T) {
	f := journalScaleDatabase(t)
	ws, key := f.data.Workspace.ID, f.data.Workspace.URLKey
	const child, parent = "ordered-child", "ordered-parent"
	createScopedTeam(t, f.SQLiteStore, key, child)
	createScopedTeam(t, f.SQLiteStore, key, parent)
	if err := f.SetTeamMembership(t.Context(), ws, child, f.data.Viewer.ID, "member", true); err != nil {
		t.Fatal(err)
	}
	work := WithColdWork(t.Context(), "full workspace move fixture")
	view, release, _, err := f.coldAccessorViewKept(work, "full workspace move fixture", key, nil, false, false)
	if err != nil || view == nil {
		t.Fatalf("workspace view: %v", err)
	}
	defer release()
	before, ok := view.storedWorkspace(key)
	if !ok {
		t.Fatal("workspace missing")
	}
	next := cloneBootstrap(before)
	settings := next.TeamSettings[child]
	settings.ParentTeamID = parent
	next.TeamSettings[child] = settings
	base := newRecordBase()
	next.Issues, err = view.readIssueRecordsWithBase(work, key, base)
	if err != nil {
		t.Fatal(err)
	}
	if err := base.fingerprintLoaded(next); err != nil {
		t.Fatal(err)
	}
	event := domain.DomainEvent{ID: "move-" + ws, Type: "team.settings_updated", AggregateID: child, Payload: []byte(`{"parentTeamId":"ordered-parent"}`), CreatedAt: time.Now().UTC()}
	issueTable, issueOrder := issueLockOrder(f.dialect)
	recordLock := "SELECT id FROM " + issueTable + " WHERE workspace_key=? ORDER BY " + issueOrder + " FOR UPDATE"
	records, settingsWritten := false, false
	ctx := WithSQLStatementObserver(work, func(q string) {
		if q == recordLock {
			records = true
		}
		if strings.Contains(q, "UPDATE workspace_metadata_records") || strings.Contains(q, "INSERT INTO workspace_metadata_records") {
			settingsWritten = true
		}
		if strings.HasPrefix(q, "INSERT INTO team_memberships") && (!settingsWritten || f.dialect != "sqlite" && !records) {
			t.Error("ancestor insert before settings and records")
		}
	})
	if err := view.persistWorkspaceOnto(ctx, key, &before, &next, &event, base); err != nil {
		t.Fatal(err)
	}
	if _, found := originOf(t, f.SQLiteStore, ws, parent, f.data.Viewer.ID); !found {
		t.Error("missing ancestor membership")
	}
}

func TestTeamMoveLocksLateMember(t *testing.T) {
	f := journalScaleDatabase(t)
	ws, key := f.data.Workspace.ID, f.data.Workspace.URLKey
	const child, parent = "late-child", "late-parent"
	createScopedTeam(t, f.SQLiteStore, key, child)
	createScopedTeam(t, f.SQLiteStore, key, parent)
	person := originTestMember(t, f.SQLiteStore, f.data, "Late "+ws)
	joined, locked := false, false
	join := func() error {
		joined = true
		_, err := f.db.ExecContext(t.Context(), `INSERT INTO team_memberships(workspace_id,team_id,user_id,role,joined_at) VALUES(?,?,?,'member',?)`, ws, child, person.ID, formatStoredTime(time.Now()))
		return err
	}
	if f.dialect == "sqlite" {
		if err := join(); err != nil {
			t.Fatal(err)
		}
	}
	ctx := WithSQLStatementArgsObserverForTesting(t.Context(), func(q string, args []any) {
		if strings.Contains(q, "FROM workspace_memberships") && slices.Contains(args, any(person.ID)) &&
			(strings.Contains(q, "FOR SHARE") || strings.Contains(q, "FOR UPDATE")) {
			locked = true
		}
		if strings.HasPrefix(q, "INSERT INTO team_memberships") && f.dialect != "sqlite" && !locked {
			t.Error("parent insert before locking the late member")
		}
	})
	err := f.MutateWorkspace(WithColdWork(ctx, "team fixture"), key, "team.settings_updated", child, map[string]string{"parentTeamId": parent}, func(next *domain.Bootstrap) error {
		if !joined {
			if err := join(); err != nil {
				return err
			}
		}
		settings := next.TeamSettings[child]
		settings.ParentTeamID = parent
		next.TeamSettings[child] = settings
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, found := originOf(t, f.SQLiteStore, ws, parent, person.ID); !found {
		t.Error("late member did not move with the team")
	}
}

func TestSCIMTeamConcurrentAdd(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, ws := t.Context(), f.data.Workspace.ID
	const team = "sync-team"
	createScopedTeam(t, f.SQLiteStore, f.data.Workspace.URLKey, team)
	person, err := f.CreateSCIMUser(ctx, ws, SCIMUserInput{UserName: ws + "@example.test", Active: true})
	if err != nil {
		t.Fatal(err)
	}
	group, err := f.CreateSCIMGroup(ctx, ws, ws, "Team", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.ReplaceSCIMGroupMembers(ctx, ws, group.ID, []string{person.User.ID}); err != nil {
		t.Fatal(err)
	}
	// One sync has read its previous group mapping. A second completes
	// before the first starts locking its rows.
	ran := false
	outer := WithSQLStatementObserver(ctx, func(q string) {
		if !ran && strings.Contains(q, "FROM auth_users") && strings.Contains(q, "FOR SHARE") {
			ran = true
			changes, err := f.SyncSCIMGroupTeamChanges(ctx, ws, group.ID, team)
			if err != nil || len(changes) != 1 {
				t.Fatalf("first sync: %v, %v", changes, err)
			}
		}
	})
	changes, err := f.SyncSCIMGroupTeamChanges(outer, ws, group.ID, team)
	if f.dialect == "sqlite" && err == nil && len(changes) == 1 {
		ran = true
		changes, err = f.SyncSCIMGroupTeamChanges(ctx, ws, group.ID, team)
	}
	if !ran || err != nil || len(changes) != 0 {
		t.Fatalf("second sync: %v, %v", changes, err)
	}
	if m, found := originOf(t, f.SQLiteStore, ws, team, person.User.ID); !found || !m.Managed {
		t.Error("expected one directory-managed membership")
	}
}

func TestTeamParentLoadsMissingWorkspace(t *testing.T) {
	f := journalScaleDatabase(t)
	key := f.data.Workspace.URLKey
	child, parent := "move-child", "move-parent"
	createScopedTeam(t, f.SQLiteStore, key, child)
	createScopedTeam(t, f.SQLiteStore, key, parent)
	f.writeMu.Lock()
	f.dropResidentWorkspace(key)
	f.writeMu.Unlock()
	if f.HasWorkspace(key) {
		t.Fatal("workspace still installed")
	}
	checked := false
	ctx := WithColdWork(ContextWithActor(t.Context(), f.data.Viewer), "team settings fixture")
	ctx = WithTeamSettingsPatch(ctx, &TeamSettingsPatchAuthorization{
		WorkspaceID: f.data.Workspace.ID,
		CheckCredential: func(context.Context) error {
			checked = true
			return nil
		},
	}, nil)
	err := f.MutateWorkspace(ctx, key, "team.settings_updated", child, domain.TeamSettingsMutationInput{ParentTeamID: &parent}, func(next *domain.Bootstrap) error {
		settings := next.TeamSettings[child]
		settings.ParentTeamID = parent
		next.TeamSettings[child] = settings
		return nil
	})
	if err != nil || !checked {
		t.Fatalf("move with credential check %v: %v", checked, err)
	}
	if err := f.ReloadWorkspace(t.Context(), key); err != nil {
		t.Fatal(err)
	}
	if data, ok := f.WorkspaceMetadata(key); !ok || data.TeamSettings[child].ParentTeamID != parent {
		t.Error("parent change was not stored")
	}
}

func TestTeamJoinUsesCurrentParents(t *testing.T) {
	config := journalScaleDatabaseConfig(t)
	f := openJournalScaleDatabase(t, config)
	ws, key := f.data.Workspace.ID, f.data.Workspace.URLKey
	const child, old, parent, other = "join-child", "join-old", "join-parent", "join-other"
	for _, id := range []string{child, old, parent, other} {
		createScopedTeam(t, f.SQLiteStore, key, id)
	}
	patchTeamParent(t, f.SQLiteStore, key, child, old)
	manual := originTestMember(t, f.SQLiteStore, f.data, "Join "+ws)
	creator := originTestMember(t, f.SQLiteStore, f.data, "Creator "+ws)
	invitee, _, err := f.Register(t.Context(), "Invited", ws+"@example.test", "test-password")
	if err != nil {
		t.Fatal(err)
	}
	invite, err := f.Invite(t.Context(), ws, f.data.Viewer.ID, invitee.Email, "member", []string{child, other})
	if err != nil {
		t.Fatal(err)
	}
	peer, err := OpenDatabaseContext(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	// The peer's plan still names old. The creator's team had no parent.
	patchTeamParent(t, f.SQLiteStore, key, child, parent)
	patchTeamParent(t, f.SQLiteStore, key, other, parent)
	if err := peer.SetTeamMembership(t.Context(), ws, child, manual.ID, "member", true); err != nil {
		t.Fatal(err)
	}
	result, err := peer.ChangeTeamMembership(t.Context(), TeamMembershipChangeRequest{
		WorkspaceID: ws, TeamID: other, UserID: creator.ID, Role: "owner", Member: true, Creator: true,
	})
	if err != nil || len(result.Changes) != 2 {
		t.Fatalf("creator changes %v: %v", result.Changes, err)
	}
	accepted, err := peer.AcceptInvitationWithChanges(t.Context(), invite.Token, invitee.ID)
	if err != nil || len(accepted.Changes) != 3 {
		t.Fatalf("invitation changes %v: %v", accepted.Changes, err)
	}
	for _, person := range []domain.User{manual, creator, invitee} {
		if _, found := originOf(t, peer, ws, old, person.ID); found {
			t.Errorf("%s joined the previous parent", person.Name)
		}
		if m, found := originOf(t, peer, ws, parent, person.ID); !found || m.Role != "member" {
			t.Errorf("%s missing from the new parent", person.Name)
		}
	}
}

func TestInvitationDuringTeamMove(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, ws := t.Context(), f.data.Workspace.ID
	key := f.data.Workspace.URLKey
	const team = "moving-invitation"
	createScopedTeam(t, f.SQLiteStore, key, team)
	user := originTestMember(t, f.SQLiteStore, f.data, "Invitation "+ws)
	invite, err := f.Invite(ctx, ws, f.data.Viewer.ID, user.Email, "member", []string{team})
	if err != nil {
		t.Fatal(err)
	}
	if f.dialect != "sqlite" {
		tx, err := f.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		var id string
		if err := tx.QueryRowContext(ctx, `SELECT record_key FROM workspace_metadata_records WHERE workspace_key=? AND field='teamSettings' AND record_key=? FOR UPDATE`, key, team).Scan(&id); err != nil {
			t.Fatal(err)
		}
		if _, err := f.AcceptInvitationWithChanges(ctx, invite.Token, user.ID); !errors.Is(err, ErrDatabaseWriteBusy) {
			t.Fatalf("busy team move: %v", err)
		}
		if err := tx.Rollback(); err != nil {
			t.Fatal(err)
		}
		if _, ok := originOf(t, f.SQLiteStore, ws, team, user.ID); ok {
			t.Fatal("membership committed while busy")
		}
	}
	accepted, err := f.AcceptInvitationWithChanges(ctx, invite.Token, user.ID)
	if err != nil || len(accepted.Changes) != 1 {
		t.Fatalf("accept after move: %d changes, %v", len(accepted.Changes), err)
	}
}

func TestTeamJoinParentReadCount(t *testing.T) {
	f := journalScaleDatabase(t)
	ws, key := f.data.Workspace.ID, f.data.Workspace.URLKey
	const team = "join-count"
	createScopedTeam(t, f.SQLiteStore, key, team)
	person := originTestMember(t, f.SQLiteStore, f.data, "Count "+ws)
	reads := 0
	ctx := WithSQLStatementObserver(t.Context(), func(q string) {
		if strings.Contains(q, "FROM workspace_metadata_records") && strings.Contains(q, "field='teamSettings'") {
			reads++
			if lock := f.documentBodyReadLock(); lock != "" && !strings.Contains(q, lock) {
				t.Error("unlocked parent read")
			}
		}
	})
	request := TeamMembershipChangeRequest{WorkspaceID: ws, TeamID: team, UserID: person.ID, Member: true, DryRun: true}
	check := func(wantReads, wantChanges int) {
		t.Helper()
		reads = 0
		result, err := f.ChangeTeamMembership(ctx, request)
		if err != nil || reads != wantReads || len(result.Changes) != wantChanges {
			t.Fatalf("got %d reads and %v, want %d reads and %d changes: %v", reads, result.Changes, wantReads, wantChanges, err)
		}
	}
	check(0, 1)
	request.DryRun = false
	check(1, 1)
	check(0, 0)
	request.Role = "owner"
	check(0, 1)
}

func TestTeamParentWorkspaceDroppedAfterPin(t *testing.T) {
	f := journalScaleDatabase(t)
	key := f.data.Workspace.URLKey
	child, parent := "pin-child", "pin-parent"
	createScopedTeam(t, f.SQLiteStore, key, child)
	createScopedTeam(t, f.SQLiteStore, key, parent)
	ctx := WithColdWork(ContextWithActor(t.Context(), f.data.Viewer), "parent change fixture")
	ctx = WithTeamSettingsPatch(ctx, &TeamSettingsPatchAuthorization{WorkspaceID: f.data.Workspace.ID}, nil)
	input := domain.TeamSettingsMutationInput{ParentTeamID: &parent}
	err := f.coldLegacyWrite(ctx, key, func(ctx context.Context, facade *SQLiteStore) error {
		if !facade.HasWorkspace(key) {
			t.Fatal("expected a pinned workspace")
		}
		// The parent loses its copy while the pinned request waits to write.
		f.writeMu.Lock()
		f.dropResidentWorkspace(key)
		f.writeMu.Unlock()
		return facade.MutateWorkspace(ctx, key, "team.settings_updated", child, input, func(*domain.Bootstrap) error {
			t.Fatal("called the mutation on a withdrawn workspace")
			return nil
		})
	})
	// TestMutationConflictResponses checks this result through respondMutation.
	if !errors.Is(err, ErrResourceAccessChanged) || errors.Is(err, ErrAuthForbidden) {
		t.Fatalf("expected a retryable workspace change, got %v", err)
	}
	if err := f.ReloadWorkspace(t.Context(), key); err != nil {
		t.Fatal(err)
	}
	if data, ok := f.WorkspaceMetadata(key); !ok || data.TeamSettings[child].ParentTeamID != "" {
		t.Fatal("workspace changed during the refused attempt")
	}
}

func TestTeamMoveUnchangedParent(t *testing.T) {
	for name, payload := range map[string]string{"same": `{"parentTeamId":"same-parent"}`, "null": `{"parentTeamId":null}`} {
		t.Run(name, func(t *testing.T) {
			f := journalScaleDatabase(t)
			ws, key := f.data.Workspace.ID, f.data.Workspace.URLKey
			const child, parent = "same-child", "same-parent"
			createScopedTeam(t, f.SQLiteStore, key, parent)
			createScopedTeam(t, f.SQLiteStore, key, child)
			patchTeamParent(t, f.SQLiteStore, key, child, parent)
			user := originTestMember(t, f.SQLiteStore, f.data, "Child only "+ws)
			if _, err := f.db.ExecContext(t.Context(), "INSERT INTO team_memberships(workspace_id,team_id,user_id,role,joined_at) VALUES(?,?,?,'member',?)", ws, child, user.ID, formatStoredTime(time.Now())); err != nil {
				t.Fatal(err)
			}
			work := WithColdWork(t.Context(), "unchanged parent fixture")
			view, release, _, err := f.coldAccessorViewKept(work, "unchanged parent fixture", key, nil, false, false)
			if err != nil || view == nil {
				t.Fatalf("workspace view: %v", err)
			}
			defer release()
			before, ok := view.storedWorkspace(key)
			if !ok || before.TeamSettings[child].ParentTeamID != parent {
				t.Fatal("missing parent")
			}
			next := cloneBootstrap(before)
			settings := next.TeamSettings[child]
			settings.MemberPermission = "owners"
			next.TeamSettings[child] = settings
			event := domain.DomainEvent{ID: "same-" + ws, Type: "team.settings_updated", AggregateID: child, Payload: []byte(payload), CreatedAt: time.Now().UTC()}
			ctx := WithSQLStatementObserver(work, func(q string) {
				if strings.Contains(q, "SELECT DISTINCT user_id FROM team_memberships") || strings.HasPrefix(q, "INSERT INTO team_memberships") || strings.Contains(q, "FROM team_memberships") && strings.Contains(q, "FOR UPDATE") {
					t.Error("unexpected subtree operation")
				}
			})
			if err := view.persistWorkspaceOnto(ctx, key, &before, &next, &event, nil); err != nil {
				t.Fatal(err)
			}
			if _, found := originOf(t, f.SQLiteStore, ws, parent, user.ID); found {
				t.Error("parent membership changed")
			}
		})
	}
}
