package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"

	"flow/api/internal/idgen"
)

func TestSCIMGroupLockedLists(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, ws := t.Context(), f.data.Workspace.ID
	makeUser := func(name string) string {
		u, err := f.CreateSCIMUser(ctx, ws, SCIMUserInput{UserName: ws + name + "@example.test", Role: "member", Active: true})
		if err != nil {
			t.Fatal(err)
		}
		return u.User.ID
	}
	a, b := makeUser("first"), makeUser("second")
	group, err := f.CreateSCIMGroup(ctx, ws, "", "Admin list", "admin")
	if err != nil {
		t.Fatal(err)
	}
	// Both callers have read the same resource. Commit one before the other compares its list.
	stale := group
	group, err = f.ReplaceSCIMGroupMembers(ctx, ws, group.ID, []string{a})
	if err != nil {
		t.Fatal(err)
	}
	if _, noChange, err := f.applySCIMGroupMembers(ctx, ws, stale, SCIMGroupMemberEdit{Add: []string{a, a}}, nil); err != nil || len(noChange.Added) != 0 || len(noChange.RolesAfter) != 0 {
		t.Errorf("repeated addition: %+v %v", noChange, err)
	}
	result, changes, err := f.applySCIMGroupMembers(ctx, ws, stale, SCIMGroupMemberEdit{Replace: true, Add: []string{b}}, nil)
	if err != nil || len(result.Members) != 1 || result.Members[0].UserID != b {
		t.Fatalf("replacement: %+v %v", result.Members, err)
	}
	if len(changes.Added) != 1 || changes.Added[0] != b || len(changes.Removed) != 1 || changes.Removed[0] != a || changes.RolesBefore[a].Role != "admin" || changes.RolesAfter[a].Role != "member" || changes.RolesBefore[b].Role != "member" || changes.RolesAfter[b].Role != "admin" {
		t.Fatalf("committed changes: %+v", changes)
	}
	for id, want := range map[string]string{a: "member", b: "admin"} {
		if role, _, err := f.WorkspaceRole(ctx, ws, id); err != nil || role != want {
			t.Errorf("want %s got %s: %v", want, role, err)
		}
	}
}

func TestSCIMGroupRoleRollback(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, ws := t.Context(), f.data.Workspace.ID
	u, err := f.CreateSCIMUser(ctx, ws, SCIMUserInput{UserName: ws + "-sync@example.test", Role: "member", Active: true})
	if err != nil {
		t.Fatal(err)
	}
	id := u.User.ID
	g, err := f.CreateSCIMGroup(ctx, ws, "", "Guests", "guest")
	if err != nil {
		t.Fatal(err)
	}
	check := func(name string, write func(context.Context) error, want string) {
		t.Helper()
		before, err := f.SCIMGroup(ctx, ws, g.ID)
		if err != nil {
			t.Fatal(err)
		}
		stopped, cancel := context.WithCancel(ctx)
		defer cancel()
		interrupted := false
		stopped = WithSQLStatementObserver(stopped, func(q string) {
			if strings.Contains(q, "UPDATE workspace_memberships SET role") {
				interrupted = true
				cancel()
			}
		})
		if err := write(stopped); !interrupted || err == nil {
			t.Fatalf("%s interrupted=%v: %v", name, interrupted, err)
		}
		after, err := f.SCIMGroup(ctx, ws, g.ID)
		if err != nil || before.Role != after.Role || len(before.Members) != len(after.Members) {
			t.Fatalf("%s group after rollback: %+v %v", name, after, err)
		}
		if err := write(ctx); err != nil {
			t.Fatal(err)
		}
		if role, _, err := f.WorkspaceRole(ctx, ws, id); err != nil || role != want {
			t.Fatalf("%s role %q: %v", name, role, err)
		}
	}
	check("replace", func(ctx context.Context) error {
		_, err := f.ReplaceSCIMGroupMembers(ctx, ws, g.ID, []string{id})
		return err
	}, "guest")
	check("remove", func(ctx context.Context) error {
		_, err := f.PatchSCIMGroupMembers(ctx, ws, g.ID, nil, []string{id})
		return err
	}, "member")
	check("add", func(ctx context.Context) error {
		_, err := f.PatchSCIMGroupMembers(ctx, ws, g.ID, []string{id}, nil)
		return err
	}, "guest")
	check("rename", func(ctx context.Context) error {
		_, err := f.UpdateSCIMGroup(ctx, ws, g.ID, "", "Staff", "")
		return err
	}, "member")
	check("rename back", func(ctx context.Context) error {
		_, err := f.UpdateSCIMGroup(ctx, ws, g.ID, "", "Guests", "guest")
		return err
	}, "guest")
	check("delete", func(ctx context.Context) error { return f.DeleteSCIMGroup(ctx, ws, g.ID) }, "member")
	if _, err := f.SCIMGroup(ctx, ws, g.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("deleted group: %v", err)
	}
}

func TestSCIMGroupReadAfterCommit(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, ws := t.Context(), f.data.Workspace.ID
	person, err := f.CreateSCIMUser(ctx, ws, SCIMUserInput{UserName: ws + "-read@example.test", Active: true})
	if err != nil {
		t.Fatal(err)
	}
	g, err := f.CreateSCIMGroup(ctx, ws, "", "After commit", "admin")
	if err != nil {
		t.Fatal(err)
	}
	interrupted, cancel := context.WithCancel(ctx)
	defer cancel()
	written, hit := false, false
	observed := WithSQLStatementObserver(interrupted, func(q string) {
		if strings.Contains(q, "UPDATE workspace_memberships SET role") {
			written = true
		}
		if written && strings.Contains(q, "FROM scim_groups WHERE workspace_id=") {
			hit = true
			cancel()
		}
	})
	got, err := f.ReplaceSCIMGroupMembers(observed, ws, g.ID, []string{person.User.ID})
	if !hit || err != nil || len(got.Members) != 1 {
		t.Fatalf("post-commit read interrupted %v: %v", hit, err)
	}
}

func TestDirectoryWritesRequireCatalogWorkspace(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx := ContextWithActor(t.Context(), f.data.Viewer)
	key := idgen.New("directory-")
	data, err := f.CreateWorkspace(ctx, "Directory", key, "us")
	if err != nil {
		t.Fatal(err)
	}
	ws := data.Workspace.ID
	group, err := f.CreateSCIMGroup(ctx, ws, "", "Existing", "")
	if err != nil {
		t.Fatal(err)
	}
	target := WorkspacePurgeTarget{Key: key, ID: ws}
	if err := f.RemoveWorkspaceFromCatalog(ctx, target, nil); err != nil {
		t.Fatal(err)
	}
	defer f.PurgeWorkspaceRows(ctx, target, map[string]int64{})
	for _, name := range []string{"active", "suspended"} {
		email := ws + name + "@example.test"
		if _, err := f.CreateSCIMUser(ctx, ws, SCIMUserInput{UserName: email, Active: name == "active"}); !errors.Is(err, ErrAuthForbidden) {
			t.Errorf("%s user: %v", name, err)
		}
		var count int
		if err := f.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM auth_users WHERE email=?", email).Scan(&count); err != nil || count != 0 {
			t.Errorf("account creation committed: %d %v", count, err)
		}
	}
	if _, _, err := f.CreateSCIMGroupWithMembers(ctx, ws, "", "New", "admin", nil); !errors.Is(err, ErrAuthForbidden) {
		t.Errorf("create group: %v", err)
	}
	if _, err := f.UpdateSCIMGroup(ctx, ws, group.ID, "", "Renamed", ""); !errors.Is(err, ErrAuthForbidden) {
		t.Errorf("edit group: %v", err)
	}
	var n int
	if err := f.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM workspace_memberships WHERE workspace_id=?", ws).Scan(&n); err != nil || n != 0 {
		t.Errorf("memberships: %d %v", n, err)
	}
}

func TestSCIMGroupRechecksResolvedAdditions(t *testing.T) {
	f := journalScaleDatabase(t)
	ws := f.data.Workspace.ID
	for _, state := range []string{"deprovisioned", "started", "erasing", "erased"} {
		t.Run(state, func(t *testing.T) {
			ctx := WithSCIMMemberLookup(t.Context(), ws)
			u, err := f.CreateSCIMUser(ctx, ws, SCIMUserInput{UserName: ws + state + "@example.test", Active: true})
			if err != nil {
				t.Fatal(err)
			}
			id := u.User.ID
			add := []string{id}
			if _, err := f.ResolveSCIMMembers(ctx, ws, add, false); err != nil {
				t.Fatal(err)
			}
			group, err := f.CreateSCIMGroup(ctx, ws, "", "Members "+state, "")
			if err != nil {
				t.Fatal(err)
			}
			switch state {
			case "deprovisioned":
				_, err = f.DeprovisionSCIMUser(ctx, ws, id)
			case "started":
				_, err = f.db.ExecContext(ctx, "INSERT INTO domain_events(id,event_type,aggregate_id,payload,created_at,workspace_id) VALUES(?,'workspace_member.erased',?,?,?,?)", idgen.New("evt_"), eventAggregateKey(id), []byte("{}"), "2026-01-01T00:00:00Z", ws)
			default:
				_, err = f.db.ExecContext(ctx, "INSERT INTO workspace_departures(workspace_id,user_id,role,joined_at,left_at) VALUES(?,?,?,?,?)", ws, id, state, "2026-01-01T00:00:00Z", "2026-01-01T00:00:00Z")
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := f.EditSCIMGroup(ctx, ws, group.ID, SCIMGroupMemberEdit{Add: add}); !errors.Is(err, ErrSCIMMemberNotFound) {
				t.Errorf("group edit: %v", err)
			}
			if _, _, err := f.CreateSCIMGroupWithMembers(ctx, ws, "", "Admins "+state, "admin", add); !errors.Is(err, ErrSCIMMemberNotFound) {
				t.Errorf("group creation: %v", err)
			}
			if ids, err := f.SCIMUserGroupIDs(ctx, ws, id); err != nil || len(ids) != 0 {
				t.Fatalf("groups after refusal: %v %v", ids, err)
			}
		})
	}
}

func TestDirectoryTeamSyncAfterPeerCatalogRemoval(t *testing.T) {
	config := journalScaleDatabaseConfig(t)
	f := openJournalScaleDatabase(t, config)
	ctx := ContextWithActor(t.Context(), f.data.Viewer)
	key := idgen.New("directory-team-")
	data, err := f.CreateWorkspace(ctx, "Directory", key, "us")
	if err != nil {
		t.Fatal(err)
	}
	ws := data.Workspace.ID
	fixture := scaleFixture{f.SQLiteStore, data}
	group := parentFixtureGroup(t, fixture, "Members")
	user := parentFixtureMember(t, fixture, "member")
	if _, err := f.ReplaceSCIMGroupMembers(ctx, ws, group, []string{user}); err != nil {
		t.Fatal(err)
	}
	peer, err := OpenDatabaseContext(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	target := WorkspacePurgeTarget{Key: key, ID: ws}
	if err := f.RemoveWorkspaceFromCatalog(ctx, target, nil); err != nil {
		t.Fatal(err)
	}
	defer f.PurgeWorkspaceRows(ctx, target, map[string]int64{})
	if !peer.HasWorkspace(key) {
		t.Fatal("expected a stale workspace")
	}
	if _, err := peer.SyncSCIMGroupTeamChanges(ctx, ws, group, data.Teams[0].ID); !errors.Is(err, ErrAuthForbidden) {
		t.Fatalf("team sync: %v", err)
	}
}

func TestDirectoryTeamSyncAfterPeerRename(t *testing.T) {
	config := journalScaleDatabaseConfig(t)
	f := openJournalScaleDatabase(t, config)
	ctx := WithColdWork(ContextWithActor(t.Context(), f.data.Viewer), "rename workspace")
	old := idgen.New("before-")
	data, err := f.CreateWorkspace(ctx, "Directory", old, "us")
	if err != nil {
		t.Fatal(err)
	}
	fixture := scaleFixture{f.SQLiteStore, data}
	group := parentFixtureGroup(t, fixture, "Members")
	user := parentFixtureMember(t, fixture, "member")
	ws, team := data.Workspace.ID, "linked"
	createScopedTeam(t, f.SQLiteStore, old, team)
	if _, err := f.ReplaceSCIMGroupMembers(ctx, ws, group, []string{user}); err != nil {
		t.Fatal(err)
	}
	peer, err := OpenDatabaseContext(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	renamed := data.Workspace
	renamed.URLKey = idgen.New("after-")
	if _, err := f.UpdateWorkspace(ctx, old, renamed); err != nil {
		t.Fatal(err)
	}
	defer f.DeleteWorkspace(ctx, renamed.URLKey)
	// Both the first add and the first removal start with only the old copy.
	observed := WithSQLStatementArgsObserverForTesting(ctx, func(query string, args []any) {
		parent := strings.Contains(query, "field='teamSettings' AND record_key")
		tree := strings.Contains(query, "field IN ('teamSettings','teams')")
		if (parent || tree) && args[0] != renamed.URLKey {
			t.Error("team links read under the previous key")
		}
	})
	changes, err := peer.SyncSCIMGroupTeamChanges(observed, ws, group, team)
	if err != nil || len(changes) != 1 || changes[0].UserID != user {
		t.Fatalf("add after rename: %v, %v", changes, err)
	}
	if peer.HasWorkspace(renamed.URLKey) {
		t.Fatal("expected only the old key before cleanup")
	}
	remove := func(wantEvents int) {
		t.Helper()
		if _, err := f.ReplaceSCIMGroupMembers(ctx, ws, group, nil); err != nil {
			t.Fatal(err)
		}
		removed, err := peer.SyncSCIMGroupTeamChanges(observed, ws, group, team)
		if err != nil || len(removed) != 1 || removed[0].UserID != user {
			t.Fatalf("remove after rename: %v, %v", removed, err)
		}
		var events int
		if err := f.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND event_type='team_member.cleaned_up' AND aggregate_id=?", ws, eventAggregateKey(team)).Scan(&events); err != nil || events != wantEvents {
			t.Fatalf("cleanup events for renamed workspace: %d, want %d: %v", events, wantEvents, err)
		}
	}
	remove(1)
	if !peer.HasWorkspace(old) || !peer.HasWorkspace(renamed.URLKey) {
		t.Fatal("expected both keys on the peer")
	}

	// Only the renamed copy has the parent. Repeated lookups must agree
	// regardless of the order in which the two keys appear in the map.
	const parent = "renamed-parent"
	createScopedTeam(t, f.SQLiteStore, renamed.URLKey, parent)
	patchTeamParent(t, f.SQLiteStore, renamed.URLKey, team, parent)
	peer.SetWorkspaceCoordinator(deletionCoordinator{})
	for range 64 {
		current, key, ok, err := peer.currentWorkspaceByID(ctx, ws)
		if err != nil {
			t.Fatal(err)
		}
		if !ok || key != renamed.URLKey || current.TeamSettings[team].ParentTeamID != parent {
			t.Fatalf("current workspace %q, parent %q", key, current.TeamSettings[team].ParentTeamID)
		}
	}
	if _, err := f.ReplaceSCIMGroupMembers(ctx, ws, group, []string{user}); err != nil {
		t.Fatal(err)
	}
	changes, err = peer.SyncSCIMGroupTeamChanges(observed, ws, group, team)
	if err != nil || len(changes) != 2 {
		t.Fatalf("add with parent after rename: %+v, %v", changes, err)
	}
	want := map[string]bool{team: false, parent: true}
	for _, change := range changes {
		inherited, ok := want[change.TeamID]
		if !ok || change.UserID != user || change.TeamKey != change.TeamID || change.Inherited != inherited {
			t.Fatalf("unexpected team change after rename: %+v", change)
		}
		delete(want, change.TeamID)
	}
	peer.SetWorkspaceCoordinator(nil)
	remove(2)
}
