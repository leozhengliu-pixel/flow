package store

import (
	"context"
	"fmt"
	"testing"
	"time"
)

// SeedAgentBudgetMembersForTesting fills the directory with active accounts
// that never sign in, so fixture setup does not hash hundreds of passwords.
func (s *SQLiteStore) SeedAgentBudgetMembersForTesting(t *testing.T, workspace, workspaceID string, count int) {
	t.Helper()
	if !testing.Testing() {
		panic("agent budget fixture used outside a test")
	}
	if count == 0 {
		return
	}
	ctx := t.Context()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	now := formatStoredTime(time.Now())
	ids := make([]string, 0, count)
	for i := range count {
		name := fmt.Sprintf("member%d", i)
		id := workspace + "-" + name
		if _, err := tx.ExecContext(ctx, `INSERT INTO auth_users(id,email,name,display_name,avatar_url,password_hash,email_verified_at,active,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?,?,?)`,
			id, id+"@example.test", name, name, "", "", now, 1, now, now); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO workspace_memberships(workspace_id,user_id,role,status,joined_at,last_seen_at) VALUES(?,?,?,?,?,?)`,
			workspaceID, id, "member", "active", now, now); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		clause, args := bindList("user_id", ids)
		if _, err := s.db.ExecContext(ctx, `DELETE FROM team_memberships WHERE workspace_id=? AND `+clause, append([]any{workspaceID}, args...)...); err != nil {
			t.Error(err)
		}
		if _, err := s.db.ExecContext(ctx, `DELETE FROM workspace_memberships WHERE workspace_id=? AND `+clause, append([]any{workspaceID}, args...)...); err != nil {
			t.Error(err)
		}
		clause, args = bindList("id", ids)
		if _, err := s.db.ExecContext(ctx, `DELETE FROM auth_users WHERE `+clause, args...); err != nil {
			t.Error(err)
		}
	})
}
