package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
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
