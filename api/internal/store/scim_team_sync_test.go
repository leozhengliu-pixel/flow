package store

import (
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// A replacement committed after planning needs a fresh, sorted lock pass.
func TestSCIMTeamSelectionChanged(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, ws, key := t.Context(), f.data.Workspace.ID, f.data.Workspace.URLKey
	const team = "selection"
	createScopedTeam(t, f.SQLiteStore, key, team)
	a, b := parentFixtureMember(t, f, "first"), parentFixtureMember(t, f, "second")
	g := parentFixtureGroup(t, f, team)
	if _, err := f.ReplaceSCIMGroupMembers(ctx, ws, g, []string{a}); err != nil {
		t.Fatal(err)
	}
	changed := false
	passes := 0
	observed := WithSQLStatementObserver(ctx, func(q string) {
		accountLock := strings.Contains(q, "FROM auth_users") && strings.Contains(q, "FOR SHARE")
		if accountLock {
			passes++
		}
		if !changed && (accountLock || f.dialect == "sqlite" && strings.Contains(q, "FROM scim_team_memberships WHERE")) {
			changed = true
			if _, err := f.ReplaceSCIMGroupMembers(ctx, ws, g, []string{b}); err != nil {
				t.Fatal(err)
			}
		}
	})
	changes, err := f.SyncSCIMGroupTeamChanges(observed, ws, g, team)
	if !changed || err != nil || len(changes) != 1 || changes[0].UserID != b {
		t.Fatalf("changed %v, changes %+v: %v", changed, changes, err)
	}
	if f.dialect != "sqlite" && passes != 2 {
		t.Fatalf("account selections: got %d, want 2", passes)
	}
	if _, found := originOf(t, f.SQLiteStore, ws, team, a); found {
		t.Error("expected only the current group member")
	}
}

func TestSCIMTeamSyncPages(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, ws, key := t.Context(), f.data.Workspace.ID, f.data.Workspace.URLKey
	const size = 5000
	teams := []string{"sync-base", "sync-first", "sync-second", "sync-leaf"}
	for i, id := range teams {
		createScopedTeam(t, f.SQLiteStore, key, id)
		if i > 0 {
			patchTeamParent(t, f.SQLiteStore, key, id, teams[i-1])
		}
	}
	leaf := teams[len(teams)-1]
	group := parentFixtureGroup(t, f, leaf)
	f.SeedAgentBudgetMembersForTesting(t, key, ws, size)
	if _, err := f.db.ExecContext(ctx, "INSERT INTO scim_group_memberships(workspace_id,group_id,user_id,updated_at) SELECT workspace_id,?,user_id,? FROM workspace_memberships WHERE workspace_id=? AND user_id<>?", group, formatStoredTime(time.Now()), ws, f.data.Viewer.ID); err != nil {
		t.Fatal(err)
	}
	check := func(name string, want, accounts, mappingAdds, mappingDrops, adds, drops, counts int) {
		t.Helper()
		if f.dialect == "sqlite" {
			accounts = 0
		}
		total, accountLocks, insertMapping, deleteMapping, insertTeam, deleteTeam, other := 0, 0, 0, 0, 0, 0, 0
		writing, cleanup := false, false
		observed := WithSQLStatementObserver(WithColdWork(ctx, "directory sync fixture"), func(q string) {
			total++
			if strings.Contains(q, "FROM issue_records WHERE workspace_key=") {
				cleanup = true
			}
			if cleanup {
				return
			}
			switch {
			case strings.Contains(q, "FROM auth_users") && strings.Contains(q, "FOR SHARE"):
				accountLocks++
			case strings.HasPrefix(q, "INSERT INTO scim_team_memberships"):
				insertMapping++
			case strings.HasPrefix(q, "DELETE FROM scim_team_memberships"):
				deleteMapping++
			case strings.HasPrefix(q, "INSERT INTO team_memberships"):
				writing = true
				insertTeam++
			case strings.HasPrefix(q, "DELETE FROM team_memberships"):
				writing = true
				deleteTeam++
			case strings.Contains(q, "FROM scim_team_memberships") && (strings.Contains(q, "COUNT(") || strings.Contains(q, "GROUP BY user_id")):
				other++
			}
			if writing && strings.Contains(q, "scim_team_memberships") {
				t.Fatalf("mapping statement after team changes: %s", q)
			}
		})
		changes, err := f.SyncSCIMGroupTeamChanges(observed, ws, group, leaf)
		t.Logf("%s: observed %d including cleanup, accounts %d, mappings +%d -%d, teams +%d -%d, other groups %d", name, total, accountLocks, insertMapping, deleteMapping, insertTeam, deleteTeam, other)
		if err != nil || len(changes) != want {
			t.Fatalf("%s: %d changes, %v", name, len(changes), err)
		}
		if accountLocks != accounts || insertMapping != mappingAdds || deleteMapping != mappingDrops || insertTeam != adds || deleteTeam != drops || other != counts {
			t.Fatalf("%s: expected %d account, %d/%d mapping, %d/%d team and %d other group statements", name, accounts, mappingAdds, mappingDrops, adds, drops, counts)
		}
		for _, change := range changes {
			if drops > 0 && (change.TeamID != leaf || change.Action != domain.TeamMemberRemoved) {
				t.Fatalf("removal %+v", change)
			}
		}
	}
	check("first", size*len(teams), 10, 10, 0, 40, 0, 0)
	check("unchanged", 0, 10, 0, 0, 0, 0, 0)
	if _, err := f.ReplaceSCIMGroupMembers(ctx, ws, group, nil); err != nil {
		t.Fatal(err)
	}
	check("remove", size, 0, 0, 10, 0, 10, 10)
	for _, team := range teams {
		var count int
		if err := f.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM team_memberships WHERE workspace_id=? AND team_id=? AND user_id<>?", ws, team, f.data.Viewer.ID).Scan(&count); err != nil || team == leaf && count != 0 || team != leaf && count != size {
			t.Fatalf("%s: %d members, %v", team, count, err)
		}
	}
}
