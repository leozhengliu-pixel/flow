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

func syncParentFixtureGroup(t *testing.T, f scaleFixture, group, team string, users ...string) []domain.TeamMemberChange {
	t.Helper()
	ctx, ws := t.Context(), f.data.Workspace.ID
	if _, err := f.ReplaceSCIMGroupMembers(ctx, ws, group, users); err != nil {
		t.Fatal(err)
	}
	changes, err := f.SyncSCIMGroupTeamChanges(ctx, ws, group, team)
	if err != nil {
		t.Fatal(err)
	}
	return changes
}

func parentFixtureGroup(t *testing.T, f scaleFixture, name string) string {
	t.Helper()
	g, err := f.CreateSCIMGroup(t.Context(), f.data.Workspace.ID, "", name, "")
	if err != nil {
		t.Fatal(err)
	}
	return g.ID
}

func parentFixtureMember(t *testing.T, f scaleFixture, name string) string {
	t.Helper()
	ws := f.data.Workspace.ID
	user, err := f.CreateSCIMUser(t.Context(), ws, SCIMUserInput{UserName: ws + "-" + name + "@example.test", Active: true})
	if err != nil {
		t.Fatal(err)
	}
	return user.User.ID
}

func TestSCIMParentGroupTakesOver(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, ws, key := t.Context(), f.data.Workspace.ID, f.data.Workspace.URLKey
	const child, parent = "linked-child", "linked-parent"
	createScopedTeam(t, f.SQLiteStore, key, parent)
	createScopedTeam(t, f.SQLiteStore, key, child)
	patchTeamParent(t, f.SQLiteStore, key, child, parent)
	person, manual := parentFixtureMember(t, f, "inherited"), parentFixtureMember(t, f, "manual")
	if err := f.SetTeamMembership(ctx, ws, parent, manual, "member", true); err != nil {
		t.Fatal(err)
	}
	a, b := parentFixtureGroup(t, f, child), parentFixtureGroup(t, f, parent)
	syncParentFixtureGroup(t, f, a, child, person, manual)
	check := func(managed, present bool) {
		t.Helper()
		if m, found := originOf(t, f.SQLiteStore, ws, parent, person); found != present || found && (m.Managed != managed || m.Origin != domain.TeamMemberOriginSCIM) {
			t.Errorf("inherited present=%v managed=%v origin=%s", found, m.Managed, m.Origin)
		}
		if m, found := originOf(t, f.SQLiteStore, ws, parent, manual); !found || m.Managed || m.Origin != domain.TeamMemberOriginManual {
			t.Errorf("manual present=%v managed=%v origin=%s", found, m.Managed, m.Origin)
		}
	}
	check(false, true)
	if changes := syncParentFixtureGroup(t, f, b, parent, person, manual); len(changes) != 0 {
		t.Errorf("existing members added again: %+v", changes)
	}
	check(true, true)
	syncParentFixtureGroup(t, f, a, child)
	check(true, true)
	other := parentFixtureGroup(t, f, "other parent group")
	syncParentFixtureGroup(t, f, other, parent, person, manual)
	if changes := syncParentFixtureGroup(t, f, b, parent); len(changes) != 0 {
		t.Fatalf("another group still holds the team: %+v", changes)
	}
	check(true, true)
	if changes := syncParentFixtureGroup(t, f, other, parent); len(changes) != 1 || changes[0].UserID != person || changes[0].Action != domain.TeamMemberRemoved {
		t.Errorf("parent removals: %+v", changes)
	}
	check(false, false)
}

func TestSCIMParentWaitsForDescendants(t *testing.T) {
	config := journalScaleDatabaseConfig(t)
	f := openJournalScaleDatabase(t, config)
	ctx, ws, key := t.Context(), f.data.Workspace.ID, f.data.Workspace.URLKey
	const leaf, middle, parent = "deep-leaf", "deep-middle", "deep-parent"
	for _, team := range []string{leaf, middle, parent} {
		createScopedTeam(t, f.SQLiteStore, key, team)
	}
	patchTeamParent(t, f.SQLiteStore, key, leaf, middle)
	person := parentFixtureMember(t, f, "below")
	group := parentFixtureGroup(t, f, parent)
	syncParentFixtureGroup(t, f, group, parent, person)
	if err := f.SetTeamMembership(ctx, ws, leaf, person, "member", true); err != nil {
		t.Fatal(err)
	}
	peer, err := OpenDatabaseContext(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	patchTeamParent(t, f.SQLiteStore, key, middle, parent)
	// Keep just the deep membership to exercise more than one edge.
	if _, err := f.db.ExecContext(ctx, "DELETE FROM team_memberships WHERE workspace_id=? AND team_id=? AND user_id=?", ws, middle, person); err != nil {
		t.Fatal(err)
	}
	if _, err := f.ReplaceSCIMGroupMembers(ctx, ws, group, nil); err != nil {
		t.Fatal(err)
	}
	check := func(want int) {
		t.Helper()
		changes, err := peer.SyncSCIMGroupTeamChanges(ctx, ws, group, parent)
		if err != nil || len(changes) != want || want == 1 && (changes[0].UserID != person || changes[0].TeamID != parent || changes[0].Action != domain.TeamMemberRemoved) {
			t.Fatalf("parent sync: %+v %v", changes, err)
		}
	}
	check(0)
	check(0)
	if m, found := originOf(t, peer, ws, parent, person); !found || m.Managed || m.Origin != domain.TeamMemberOriginSCIM {
		t.Fatal("expected an unmanaged directory parent while a descendant remains")
	}
	if err := f.SetTeamMembership(ctx, ws, leaf, person, "member", false); err != nil {
		t.Fatal(err)
	}
	check(1)
	if _, found := originOf(t, peer, ws, parent, person); found {
		t.Fatal("parent still present after last descendant left")
	}
	check(0)
}

func TestSCIMParentReleasedForManualEdit(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, ws, key := t.Context(), f.data.Workspace.ID, f.data.Workspace.URLKey
	const parent, child = "released-parent", "released-child"
	createScopedTeam(t, f.SQLiteStore, key, parent)
	createScopedTeam(t, f.SQLiteStore, key, child)
	patchTeamParent(t, f.SQLiteStore, key, child, parent)
	a, b := parentFixtureMember(t, f, "manual-return"), parentFixtureMember(t, f, "promoted")
	g := parentFixtureGroup(t, f, parent)
	syncParentFixtureGroup(t, f, g, parent, a, b)
	set := func(team, user, role string, join bool) {
		t.Helper()
		if err := f.SetTeamMembership(ctx, ws, team, user, role, join); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{a, b} {
		set(child, id, "member", true)
	}
	syncParentFixtureGroup(t, f, g, parent)
	set(parent, b, "owner", true)
	for _, id := range []string{a, b} {
		set(child, id, "member", false)
	}
	set(parent, a, "member", false)
	set(parent, a, "member", true)
	if changes := syncParentFixtureGroup(t, f, g, parent); len(changes) != 0 {
		t.Fatalf("unexpected removals: %+v", changes)
	}
	if m, ok := originOf(t, f.SQLiteStore, ws, parent, a); !ok || m.Managed || m.Origin != domain.TeamMemberOriginManual {
		t.Fatal("manual membership changed")
	}
	if m, ok := originOf(t, f.SQLiteStore, ws, parent, b); !ok || m.Managed || m.Role != "owner" {
		t.Fatal("owner changed")
	}
}
