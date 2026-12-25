package store

import (
	"errors"
	"strings"
	"testing"
)

func TestProviderMembershipKeepsSuspension(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, ws := t.Context(), f.data.Workspace.ID
	id := scaleUser(t, f.SQLiteStore).ID
	if _, _, err := f.WorkspaceRole(ctx, ws, id); !errors.Is(err, ErrAuthForbidden) {
		t.Fatalf("before first join: %v", err)
	}
	check := func(role, status string) {
		t.Helper()
		gotRole, gotStatus, err := f.WorkspaceRole(ctx, ws, id)
		if err != nil || gotRole != role || gotStatus != status {
			t.Fatalf("membership = %s/%s, %v, want %s/%s", gotRole, gotStatus, err, role, status)
		}
	}
	if err := f.EnsureWorkspaceMembership(ctx, ws, id); err != nil {
		t.Fatal(err)
	}
	check("member", "active")
	if err := f.UpdateMemberRole(ctx, ws, id, "admin"); err != nil {
		t.Fatal(err)
	}
	if err := f.EnsureWorkspaceMembership(ctx, ws, id); err != nil {
		t.Fatal(err)
	}
	check("admin", "active")
	if err := f.SuspendMember(ctx, ws, id); err != nil {
		t.Fatal(err)
	}
	lastSeen := func() string {
		t.Helper()
		var stamp string
		if err := f.db.QueryRowContext(ctx, `SELECT last_seen_at FROM workspace_memberships WHERE workspace_id=? AND user_id=?`, ws, id).Scan(&stamp); err != nil {
			t.Fatal(err)
		}
		return stamp
	}
	before := lastSeen()
	if err := f.EnsureWorkspaceMembership(ctx, ws, id); !errors.Is(err, ErrAuthForbidden) || before != lastSeen() {
		t.Fatalf("suspended sign-in: %v, last seen %q -> %q", err, before, lastSeen())
	}
	check("admin", "suspended")
	if err := f.ErasePersonFromWorkspace(ctx, f.data.Workspace.URLKey, id); err != nil {
		t.Fatal(err)
	}
	if err := f.EnsureWorkspaceMembership(ctx, ws, id); !errors.Is(err, ErrErasedFromWorkspace) {
		t.Fatalf("erased member: %v", err)
	}
	if member, err := f.HasWorkspaceMembership(ctx, ws, id); err != nil || member {
		t.Fatalf("erased membership = %t, %v", member, err)
	}
}

func TestProviderMembershipRequiresLiveAccount(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, ws := t.Context(), f.data.Workspace.ID
	for _, state := range []string{"inactive", "deleted", "erased"} {
		t.Run(state, func(t *testing.T) {
			user, _, err := f.Register(ctx, "Provider", state+"-"+f.data.Workspace.URLKey+"@example.test", "test-password")
			if err != nil {
				t.Fatal(err)
			}
			switch state {
			case "inactive":
				_, err = f.db.ExecContext(ctx, "UPDATE auth_users SET active=0 WHERE id=?", user.ID)
			case "deleted":
				_, err = f.db.ExecContext(ctx, "UPDATE auth_users SET deleted_at=created_at WHERE id=?", user.ID)
			case "erased":
				err = f.EraseAccount(ctx, user.ID)
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := f.EnsureWorkspaceMembership(ctx, ws, user.ID); !errors.Is(err, ErrAuthInvalid) {
				t.Errorf("join: %v, want invalid account", err)
			}
			if member, err := f.HasWorkspaceMembership(ctx, ws, user.ID); err != nil || member {
				t.Fatalf("membership = %t, %v", member, err)
			}
			if state != "erased" {
				if err := f.EraseAccount(ctx, user.ID); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

// Start a first join while erasure holds the account but has no membership to lock.
func TestProviderMembershipDuringErasure(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, ws := t.Context(), f.data.Workspace.ID
	id := scaleUser(t, f.SQLiteStore).ID
	done := make(chan error, 1)
	started := false
	erase := WithSQLStatementObserver(ctx, func(query string) {
		if started || !strings.HasPrefix(query, "DELETE FROM scim_group_memberships ") {
			return
		}
		started = true
		first := make(chan string, 1)
		go func() {
			observed := false
			join := WithSQLStatementObserver(ctx, func(q string) {
				if !observed && (strings.Contains(q, "FROM auth_users ") || strings.HasPrefix(q, "INSERT INTO workspace_memberships")) {
					observed = true
					first <- q
				}
			})
			done <- f.EnsureWorkspaceMembership(join, ws, id)
			close(first)
		}()
		// SQLite serializes writers before the first account read.
		if f.dialect != "sqlite" {
			if q := <-first; !strings.Contains(q, "FROM auth_users ") || !strings.Contains(q, " FOR ") {
				t.Error("expected an account lock before the membership write")
			}
		}
	})
	if err := f.ErasePersonFromWorkspace(erase, f.data.Workspace.URLKey, id); err != nil || !started {
		t.Fatalf("erasure started join = %t, %v", started, err)
	}
	if err := <-done; !errors.Is(err, ErrErasedFromWorkspace) {
		t.Fatalf("concurrent join: %v", err)
	}
	if member, err := f.HasWorkspaceMembership(ctx, ws, id); err != nil || member {
		t.Fatalf("membership after erasure = %t, %v", member, err)
	}
}
