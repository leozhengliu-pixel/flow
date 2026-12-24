package store

import (
	"testing"

	"flow/api/internal/domain"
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
