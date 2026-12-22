package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

type teamLockFixture struct {
	scaleFixture
	workspace, issueID string
	users              [2]string
	move, remove       func(context.Context) error
}

func (f teamLockFixture) join(t *testing.T, team, user string) {
	t.Helper()
	if _, err := f.db.ExecContext(t.Context(), `INSERT INTO team_memberships(workspace_id,team_id,user_id,role,joined_at,origin) VALUES(?,?,?,'member',?,'manual')`, f.data.Workspace.ID, team, user, formatStoredTime(time.Now())); err != nil {
		t.Fatal(err)
	}
}

func (f teamLockFixture) addUsers(t *testing.T, count int) []string {
	t.Helper()
	now := formatStoredTime(time.Now())
	ids := make([]string, count)
	for i := range ids {
		ids[i] = idgen.New("team-lock-")
		if _, err := f.db.ExecContext(t.Context(), `INSERT INTO auth_users(id,email,name,display_name,avatar_url,password_hash,email_verified_at,active,created_at,updated_at)
			SELECT ?,?,?,?,avatar_url,password_hash,email_verified_at,active,created_at,updated_at FROM auth_users WHERE id=?`, ids[i], ids[i]+"@example.test", ids[i], ids[i], f.data.Viewer.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := f.db.ExecContext(t.Context(), `INSERT INTO workspace_memberships(workspace_id,user_id,role,status,joined_at,last_seen_at) VALUES(?,?,'member','active',?,?)`, f.data.Workspace.ID, ids[i], now, now); err != nil {
			t.Fatal(err)
		}
	}
	return ids
}

// A team's move below another one and its deletion also write memberships.
// They lock them before the workspace's records, as every membership writer.
func TestTeamWritesLockMembersFirst(t *testing.T) {
	const childID, parentID = "team-lock-child", "team-lock-parent"
	setup := func(t *testing.T) teamLockFixture {
		t.Helper()
		f, _, workspace := lockOrderFixture(t)
		if f.dialect == "sqlite" {
			t.Skip("SQLite has one writer")
		}
		out := teamLockFixture{scaleFixture: f, workspace: workspace}
		copy(out.users[:], out.addUsers(t, len(out.users)))
		createScopedTeam(t, f.SQLiteStore, workspace, childID)
		createScopedTeam(t, f.SQLiteStore, workspace, parentID)
		for _, team := range []string{childID, parentID} {
			out.join(t, team, out.users[0])
		}
		// The move may rewrite the issues of this team.
		issueTeam := f.data.Teams[0]
		out.issueID = idgen.New("team-lock-issue-")
		tx := beginFenceTx(t, f.SQLiteStore)
		if err := f.writeIssueRecord(t.Context(), tx, workspace, domain.Issue{ID: out.issueID, Identifier: issueTeam.Key + "-9001", Number: 9001, Title: "Locked", Version: 1, Team: issueTeam,
			Creator: f.data.Viewer, State: f.data.States[0], CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC()}); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		out.move = func(ctx context.Context) error {
			ctx = WithTeamIssueCascade(WithColdWork(ctx, "team move"), func(*domain.Bootstrap) []string { return []string{issueTeam.ID} })
			return f.MutateWorkspace(ctx, workspace, "team.settings_updated", childID, map[string]string{"parentTeamId": parentID}, func(next *domain.Bootstrap) error {
				settings := next.TeamSettings[childID]
				settings.ParentTeamID = parentID
				next.TeamSettings[childID] = settings
				return nil
			})
		}
		out.remove = func(ctx context.Context) error {
			return f.MutateWorkspace(WithColdWork(ctx, "team deletion"), workspace, "team.deleted", childID, nil, func(next *domain.Bootstrap) error {
				return ApplyTeamDeletion(next, childID)
			})
		}
		return out
	}
	members := func(t *testing.T, f teamLockFixture, team string) (count int) {
		t.Helper()
		if err := f.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM team_memberships WHERE workspace_id=? AND team_id=?", f.data.Workspace.ID, team).Scan(&count); err != nil {
			t.Fatal(err)
		}
		return count
	}
	membership := func(f teamLockFixture, team string) rowLock {
		return rowLock{"SELECT user_id FROM team_memberships WHERE workspace_id=? AND team_id=? AND user_id=?", []any{f.data.Workspace.ID, team, f.users[0]}}
	}
	// late runs join between the write's membership locks and its next statement.
	late := func(ctx context.Context, join func()) context.Context {
		locked, joined := false, false
		return WithSQLStatementObserver(ctx, func(query string) {
			if locked && !joined {
				joined = true
				join()
			}
			locked = locked || strings.Contains(query, "FROM team_memberships") && strings.Contains(query, "FOR UPDATE")
		})
	}

	t.Run("move", func(t *testing.T) {
		f := setup(t)
		issue := rowLock{"SELECT id FROM issue_records WHERE workspace_key=? AND id=?", []any{f.workspace, f.issueID}}
		requireLockOrder(t, f.scaleFixture, membership(f, parentID), issue, func() error { return f.move(t.Context()) })
	})
	t.Run("deletion", func(t *testing.T) {
		f := setup(t)
		record := rowLock{"SELECT record_key FROM workspace_metadata_records WHERE workspace_key=? AND field='teams' AND record_key=?", []any{f.workspace, childID}}
		requireLockOrder(t, f.scaleFixture, membership(f, childID), record, func() error { return f.remove(t.Context()) })
		if count := members(t, f, childID); count != 0 {
			t.Fatalf("the deleted team keeps %d members", count)
		}
	})
	t.Run("move after a late join", func(t *testing.T) {
		f := setup(t)
		if err := f.move(late(t.Context(), func() { f.join(t, childID, f.users[1]) })); err != nil {
			t.Fatal(err)
		}
		if child, parent := members(t, f, childID), members(t, f, parentID); child != 2 || parent != 2 {
			t.Fatalf("members: team %d, parent %d", child, parent)
		}
	})
	t.Run("deletion after a late join", func(t *testing.T) {
		f := setup(t)
		if err := f.remove(late(t.Context(), func() { f.join(t, childID, f.users[1]) })); err != nil {
			t.Fatal(err)
		}
		if count := members(t, f, childID); count != 0 {
			t.Fatalf("the deleted team keeps %d members", count)
		}
	})
	t.Run("move while members are held", func(t *testing.T) {
		f := setup(t)
		users := f.addUsers(t, fullMutationAttempts+1)
		// Every attempt meets a new member whom another transaction holds.
		attempts, refused := 0, false
		var peer *sqlTx
		release := func() {
			if peer != nil {
				_ = peer.Rollback()
				peer = nil
			}
		}
		defer func() { release() }()
		err := f.move(WithSQLStatementObserver(t.Context(), func(query string) {
			if peer != nil {
				nowait := strings.Contains(query, "NOWAIT")
				if refused && !nowait {
					release()
				}
				refused = nowait
				return
			}
			if attempts < len(users) && strings.Contains(query, "FROM team_memberships") && strings.Contains(query, "ORDER BY team_id,user_id FOR UPDATE") && !strings.Contains(query, "NOWAIT") {
				user := users[attempts]
				attempts++
				f.join(t, childID, user)
				peer = beginFenceTx(t, f.SQLiteStore)
				if err := lockRows(t.Context(), peer, "SELECT user_id FROM workspace_memberships WHERE workspace_id=? AND user_id=? FOR UPDATE", f.data.Workspace.ID, user); err != nil {
					t.Error(err)
				}
			}
		}))
		if !errors.Is(err, ErrDatabaseWriteBusy) || attempts != fullMutationAttempts {
			t.Fatalf("%d attempts ended with %v", attempts, err)
		}
		if parent := members(t, f, parentID); parent != 1 {
			t.Fatalf("a refused move left the parent with %d members", parent)
		}
		var events int
		if err := f.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND aggregate_id=? AND event_type='team.settings_updated'", f.data.Workspace.ID, childID).Scan(&events); err != nil || events != 0 {
			t.Fatalf("a refused move left %d events: %v", events, err)
		}
	})
	directorySync := func(t *testing.T) {
		f := setup(t)
		users := f.addUsers(t, 48)
		groups := make([]string, len(users))
		for i, user := range users {
			group, err := f.CreateSCIMGroup(t.Context(), f.data.Workspace.ID, "", "Sync "+user, "")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.db.ExecContext(t.Context(), "INSERT INTO scim_group_memberships(workspace_id,group_id,user_id,updated_at) VALUES(?,?,?,?)", f.data.Workspace.ID, group.ID, user, formatStoredTime(time.Now())); err != nil {
				t.Fatal(err)
			}
			groups[i] = group.ID
		}
		const workers = 4
		var joined atomic.Int64
		var group sync.WaitGroup
		started := make(chan struct{}, len(groups))
		for worker := range workers {
			group.Add(1)
			go func() {
				defer group.Done()
				for i := worker; i < len(groups); i += workers {
					if err := f.SyncSCIMGroupTeam(t.Context(), f.data.Workspace.ID, groups[i], childID); err != nil {
						t.Errorf("join %d: %v", i, err)
						return
					}
					joined.Add(1)
					started <- struct{}{}
				}
			}()
		}
		for range workers {
			select {
			case <-started:
			case <-time.After(30 * time.Second):
				t.Fatal("nobody joined")
			}
		}
		before := members(t, f, childID)
		ctx, trace := startMutationTrace(t.Context())
		err := f.move(ctx)
		during := joined.Load()
		attempts := 1
		for _, stage := range trace.stages {
			if strings.HasSuffix(stage.name, "retry") {
				attempts++
			}
		}
		group.Wait()
		if err != nil {
			t.Fatal(err)
		}
		if during == int64(len(groups)) {
			t.Error("the joins were over before the move")
		}
		if child, parent := members(t, f, childID), members(t, f, parentID); child != len(users)+1 || parent < before {
			t.Fatalf("members: team %d, parent %d, %d before the move", child, parent, before)
		}
		t.Errorf("the move completed in %d attempts after %d of %d joins", attempts, during, len(groups))
	}
	for round := range 5 {
		t.Run(fmt.Sprintf("move during a directory sync %d", round+1), directorySync)
	}
}
