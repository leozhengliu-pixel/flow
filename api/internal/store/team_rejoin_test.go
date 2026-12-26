package store

import (
	"errors"
	"slices"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

func TestTeamRejoinUsesCurrentParents(t *testing.T) {
	config := journalScaleDatabaseConfig(t)
	f := openJournalScaleDatabase(t, config)
	ctx, ws, key := t.Context(), f.data.Workspace.ID, f.data.Workspace.URLKey
	const child, parent = "rejoin-child", "rejoin-parent"
	createScopedTeam(t, f.SQLiteStore, key, child)
	createScopedTeam(t, f.SQLiteStore, key, parent)
	manual := originTestMember(t, f.SQLiteStore, f.data, "Returning "+ws)
	unchecked := originTestMember(t, f.SQLiteStore, f.data, "Unchecked "+ws)
	invited := originTestMember(t, f.SQLiteStore, f.data, "Invited "+ws)
	// Guests join just the child. The invitation promotes one of them.
	for _, user := range []domain.User{manual, unchecked, invited} {
		if _, err := f.db.ExecContext(ctx, "UPDATE workspace_memberships SET role='guest' WHERE workspace_id=? AND user_id=?", ws, user.ID); err != nil {
			t.Fatal(err)
		}
		if err := f.SetTeamMembership(ctx, ws, child, user.ID, "member", true); err != nil {
			t.Fatal(err)
		}
	}
	invitation, err := f.Invite(ctx, ws, f.data.Viewer.ID, invited.Email, "member", []string{child})
	if err != nil {
		t.Fatal(err)
	}
	peer, err := OpenDatabaseContext(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	patchTeamParent(t, f.SQLiteStore, key, child, parent)
	if _, err := f.db.ExecContext(ctx, "UPDATE workspace_memberships SET role='member' WHERE workspace_id=? AND user_id IN (?,?)", ws, manual.ID, unchecked.ID); err != nil {
		t.Fatal(err)
	}
	if err := peer.SetTeamMembership(ctx, ws, child, unchecked.ID, "member", true); err != nil {
		t.Fatal(err)
	}
	checked := false
	result, err := peer.ChangeTeamMembership(ctx, TeamMembershipChangeRequest{WorkspaceID: ws, TeamID: child, UserID: manual.ID, Member: true, ActorID: f.data.Viewer.ID, Allow: func(gain TeamMembershipGain) error {
		checked = gain.TeamID == parent
		return nil
	}})
	if err != nil || !checked || len(result.Changes) != 1 || !result.Changes[0].Inherited || result.Changes[0].TeamID != parent {
		t.Errorf("rejoin checked parent %v, changes %+v: %v", checked, result.Changes, err)
	}
	accepted, err := peer.AcceptInvitationWithChanges(ctx, invitation.Token, invited.ID)
	if err != nil || len(accepted.Changes) != 1 || !accepted.Changes[0].Inherited || accepted.Changes[0].TeamID != parent {
		t.Errorf("invitation changes %+v: %v", accepted.Changes, err)
	}
	for id, origin := range map[string]string{unchecked.ID: domain.TeamMemberOriginManual, manual.ID: domain.TeamMemberOriginManual, invited.ID: domain.TeamMemberOriginInvitation} {
		if member, ok := originOf(t, peer, ws, parent, id); !ok || member.Origin != origin || member.Role != "member" {
			t.Errorf("parent membership for %s: %+v", origin, member)
		}
	}
}

func TestApplicationTeamParents(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, ws, key := t.Context(), f.data.Workspace.ID, f.data.Workspace.URLKey
	const child, parent, other = "app-child", "app-parent", "app-other"
	for _, id := range []string{child, parent, other} {
		createScopedTeam(t, f.SQLiteStore, key, id)
	}
	app, err := f.InstallApplication(ctx, key, domain.ApplicationInstallation{
		ClientID: "agent-" + ws, Name: "Team agent", InstalledBy: f.data.Viewer.ID, Active: true,
		Scopes: []string{"read"}, TeamIDs: []string{child},
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	check := func(step string) {
		t.Helper()
		if _, ok := originOf(t, f.SQLiteStore, ws, child, app.UserID); !ok {
			t.Fatalf("%s: missing granted team", step)
		}
		if _, ok := originOf(t, f.SQLiteStore, ws, parent, app.UserID); ok {
			t.Errorf("%s: unexpected parent membership", step)
		}
	}
	patchTeamParent(t, f.SQLiteStore, key, child, parent)
	check("move")
	if err := f.SetTeamMembership(ctx, ws, child, app.UserID, "member", true); err != nil {
		t.Fatal(err)
	}
	check("rejoin")
	if err := f.SetTeamMembership(ctx, ws, other, app.UserID, "member", true); !errors.Is(err, ErrAuthForbidden) {
		t.Errorf("unlisted team: %v", err)
	}
	group, err := f.CreateSCIMGroup(ctx, ws, "", "Linked child", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(ctx, "INSERT INTO scim_group_memberships(workspace_id,group_id,user_id,updated_at) VALUES(?,?,?,?)", ws, group.ID, app.UserID, formatStoredTime(app.CreatedAt)); err != nil {
		t.Fatal(err)
	}
	if err := f.SyncSCIMGroupTeam(ctx, ws, group.ID, child); err != nil {
		t.Fatal(err)
	}
	check("directory sync")
	viewer := app.User()
	policy := domain.Bootstrap{
		Teams:        []domain.Team{{ID: child}, {ID: parent, Private: true}},
		TeamSettings: map[string]domain.TeamSettings{child: {ParentTeamID: parent}},
		Viewer:       viewer, Members: []domain.WorkspaceMember{{User: viewer, Role: "app"}},
		TeamMembers: []domain.TeamMember{{TeamID: child, UserID: app.UserID, Role: "member"}},
	}
	domain.SyncTeamAncestorMembers(&policy)
	if len(policy.TeamMembers) != 1 {
		t.Errorf("in-memory membership count %d", len(policy.TeamMembers))
	}
	// A previously stored membership is independent of the installation grants.
	policy.TeamMembers = append(policy.TeamMembers, domain.TeamMember{TeamID: parent, UserID: app.UserID, Role: "member"})
	for _, index := range []*teamVisibilityIndex{nil, newTeamVisibilityIndex(&policy)} {
		if !teamVisible(&policy, index, child, app.UserID, "app") || teamVisible(&policy, index, parent, app.UserID, "app") {
			t.Error("expected only the granted team to be visible")
		}
	}
}

func TestTeamMembershipAfterPeerRename(t *testing.T) {
	config := journalScaleDatabaseConfig(t)
	f := openJournalScaleDatabase(t, config)
	ctx := WithColdWork(ContextWithActor(t.Context(), f.data.Viewer), "rename workspace")
	old := idgen.New("before-")
	data, err := f.CreateWorkspace(ctx, "Membership", old, "us")
	if err != nil {
		t.Fatal(err)
	}
	ws := data.Workspace.ID
	const child, parent = "member-child", "member-parent"
	createScopedTeam(t, f.SQLiteStore, old, child)
	createScopedTeam(t, f.SQLiteStore, old, parent)
	user := parentFixtureMember(t, scaleFixture{f.SQLiteStore, data}, "member")
	app, err := f.InstallApplication(ctx, old, domain.ApplicationInstallation{
		ClientID: "agent-" + ws, Name: "Team agent", InstalledBy: f.data.Viewer.ID, Active: true,
		Scopes: []string{"read"}, TeamIDs: []string{child},
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.SetTeamMembership(ctx, ws, child, app.UserID, "member", false); err != nil {
		t.Fatal(err)
	}
	peer, err := OpenDatabaseContext(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	directory, err := OpenDatabaseContext(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	defer directory.Close()
	next := data.Workspace
	next.URLKey = idgen.New("after-")
	if _, err := f.UpdateWorkspace(ctx, old, next); err != nil {
		t.Fatal(err)
	}
	defer f.DeleteWorkspace(ctx, next.URLKey)
	patchTeamParent(t, f.SQLiteStore, next.URLKey, child, parent)
	if err := peer.SetTeamMembership(ctx, ws, child, app.UserID, "member", true); err != nil {
		t.Errorf("granted team: %v", err)
	}
	if err := peer.SetTeamMembership(ctx, ws, child, user, "member", true); err != nil {
		t.Fatal(err)
	}
	if _, ok := originOf(t, peer, ws, parent, user); !ok {
		t.Error("missing parent membership")
	}
	if err := peer.SetTeamMembership(ctx, ws, child, user, "member", false); err != nil {
		t.Fatal(err)
	}
	var events int
	if err := f.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND event_type='team_member.cleaned_up' AND aggregate_id=?", ws, eventAggregateKey(child)).Scan(&events); err != nil || events != 2 {
		t.Fatalf("cleanup events: %d, want 2: %v", events, err)
	}
	joined := parentFixtureMember(t, scaleFixture{directory, data}, "joined")
	source, ok := directory.memberDirectorySource(ctx, next.URLKey)
	if !ok || !slices.ContainsFunc(source.Users, func(u domain.User) bool { return u.ID == joined }) {
		t.Error("missing member in renamed workspace directory")
	}
	var published string
	peer.SetRealtimeSink(func(key string, event domain.RealtimeEvent) {
		if event.Type == "workspace_member.suspended" {
			published = key
		}
	})
	if err := peer.SuspendMember(ctx, ws, user); err != nil || published != next.URLKey {
		t.Fatalf("suspension published to %q: %v", published, err)
	}
}

func TestTeamRemovalAfterWorkspaceDeletion(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx := ContextWithActor(t.Context(), f.data.Viewer)
	key := idgen.New("removed-")
	data, err := f.CreateWorkspace(ctx, "Membership", key, "us")
	if err != nil {
		t.Fatal(err)
	}
	deleted := false
	defer func() {
		if !deleted {
			_ = f.DeleteWorkspace(ctx, key)
		}
	}()
	ws, team := data.Workspace.ID, data.Teams[0].ID
	user := parentFixtureMember(t, scaleFixture{f.SQLiteStore, data}, "member")
	if err := f.SetTeamMembership(ctx, ws, team, user, "member", true); err != nil {
		t.Fatal(err)
	}
	removing := false
	observe := WithSQLStatementObserver(ctx, func(q string) {
		if q == "DELETE FROM team_memberships WHERE workspace_id=? AND team_id=? AND user_id=?" {
			removing = true
		}
		if removing && !deleted && q == "SELECT workspace_key FROM workspace_states WHERE workspace_id=?" {
			if _, found := originOf(t, f.SQLiteStore, ws, team, user); found {
				t.Fatal("removal has not committed")
			}
			if err := f.DeleteWorkspace(ctx, key); err != nil {
				t.Fatal(err)
			}
			deleted = true
		}
	})
	result, err := f.ChangeTeamMembership(observe, TeamMembershipChangeRequest{WorkspaceID: ws, TeamID: team, UserID: user})
	if !deleted || err != nil || len(result.Changes) != 1 || result.Changes[0].Action != domain.TeamMemberRemoved {
		t.Fatalf("deleted=%t changes=%d err=%v", deleted, len(result.Changes), err)
	}
}
