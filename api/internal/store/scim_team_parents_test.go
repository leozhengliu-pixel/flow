package store

import (
	"testing"

	"flow/api/internal/domain"
)

func TestSCIMTeamSyncUsesCurrentParents(t *testing.T) {
	config := journalScaleDatabaseConfig(t)
	f := openJournalScaleDatabase(t, config)
	ctx, ws, key := t.Context(), f.data.Workspace.ID, f.data.Workspace.URLKey
	const child, parent, root = "sync-child", "sync-parent", "sync-ancestor"
	for _, id := range []string{child, parent, root} {
		createScopedTeam(t, f.SQLiteStore, key, id)
	}
	var users []string
	for _, name := range []string{"first", "second", "guest"} {
		id := name + ws
		account, err := f.ProvisionSCIMUser(ctx, ws, id, id, name, id+"@example.test", "", "member", true)
		if err != nil {
			t.Fatal(err)
		}
		users = append(users, account.User.ID)
	}
	if _, err := f.db.ExecContext(ctx, "UPDATE workspace_memberships SET role='guest' WHERE workspace_id=? AND user_id=?", ws, users[2]); err != nil {
		t.Fatal(err)
	}
	if err := f.SetTeamMembership(ctx, ws, root, users[1], "owner", true); err != nil {
		t.Fatal(err)
	}
	group, err := f.CreateSCIMGroup(ctx, ws, "group-"+ws, "Team sync", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.ReplaceSCIMGroupMembers(ctx, ws, group.ID, users); err != nil {
		t.Fatal(err)
	}
	peer, err := OpenDatabaseContext(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	patchTeamParent(t, f.SQLiteStore, key, parent, root)
	patchTeamParent(t, f.SQLiteStore, key, child, parent)
	syncGroup := func(want int) []domain.TeamMemberChange {
		t.Helper()
		changes, err := peer.SyncSCIMGroupTeamChanges(ctx, ws, group.ID, child)
		if err != nil || len(changes) != want {
			t.Fatalf("want %d changes, got %+v: %v", want, changes, err)
		}
		return changes
	}
	for _, change := range syncGroup(6) {
		if change.Inherited != (change.TeamID != child) || change.Action != domain.TeamMemberAdded || change.Origin != domain.TeamMemberOriginSCIM || change.TeamKey != change.TeamID {
			t.Errorf("addition %+v", change)
		}
	}
	syncGroup(0)
	if _, err = f.ReplaceSCIMGroupMembers(ctx, ws, group.ID, nil); err != nil {
		t.Fatal(err)
	}
	for _, change := range syncGroup(3) {
		if change.TeamID != child || change.Action != domain.TeamMemberRemoved {
			t.Errorf("removal %+v", change)
		}
	}
	for i, user := range users {
		for _, team := range []string{root, parent} {
			member, found := originOf(t, peer, ws, team, user)
			if i == 2 {
				if found {
					t.Errorf("guest joined %s", team)
				}
				continue
			}
			role, origin := "member", domain.TeamMemberOriginSCIM
			if i == 1 && team == root {
				role, origin = "owner", domain.TeamMemberOriginManual
			}
			if !found || member.Role != role || member.Origin != origin || member.Managed {
				t.Errorf("%s membership %+v", team, member)
			}
		}
	}
}
