package store

import (
	"errors"
	"testing"
)

// Signing in through the workspace's identity provider adds new people. It
// does not bring back someone an administrator suspended or erased.
func TestProviderMembershipKeepsSuspension(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, ws := t.Context(), f.data.Workspace.ID
	session, _, err := f.LoginExternal(ctx, "provider-"+f.data.Workspace.URLKey+"@example.test", "Provider", "", true)
	if err != nil {
		t.Fatal(err)
	}
	id := session.User.ID
	status := func() string {
		t.Helper()
		_, status, err := f.WorkspaceRole(ctx, ws, id)
		if err != nil {
			t.Fatal(err)
		}
		return status
	}
	for range 2 {
		if err := f.EnsureWorkspaceMembership(ctx, ws, id); err != nil || status() != "active" {
			t.Fatalf("join: status %q, %v", status(), err)
		}
	}
	if err := f.SuspendMember(ctx, ws, id); err != nil {
		t.Fatal(err)
	}
	if err := f.EnsureWorkspaceMembership(ctx, ws, id); !errors.Is(err, ErrAuthForbidden) || status() != "suspended" {
		t.Fatalf("suspended member: status %q, %v", status(), err)
	}
	if err := f.ErasePersonFromWorkspace(ctx, f.data.Workspace.URLKey, id); err != nil {
		t.Fatal(err)
	}
	if err := f.EnsureWorkspaceMembership(ctx, ws, id); !errors.Is(err, ErrErasedFromWorkspace) {
		t.Fatalf("erased member: %v", err)
	}
	var rows int
	if err := f.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM workspace_memberships WHERE workspace_id=? AND user_id=?`, ws, id).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("erased member has %d memberships: %v", rows, err)
	}
}
