package store

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// removalCleanupFixture has people in a team through a directory group. Each
// of them is assigned to and follows their own issues in it.
type removalCleanupFixture struct {
	repo   *SQLiteStore
	data   domain.Bootstrap
	team   string
	group  string
	people []string
	issues map[string][]string
}

func newRemovalCleanupFixture(t *testing.T, repo *SQLiteStore, people, issues int) removalCleanupFixture {
	t.Helper()
	return newRemovalCleanupFixtureIn(t, repo, repo.Bootstrap(), people, issues)
}

func newRemovalCleanupFixtureIn(t *testing.T, repo *SQLiteStore, data domain.Bootstrap, people, issues int) removalCleanupFixture {
	t.Helper()
	ctx, tag := t.Context(), fmt.Sprintf("removal-%d", time.Now().UnixNano())
	f := removalCleanupFixture{repo: repo, data: data, issues: map[string][]string{}}
	f.team = f.data.Teams[0].ID
	users := map[string]domain.User{}
	for index := range people {
		name := fmt.Sprintf("%s-%d", tag, index)
		created, err := repo.ProvisionSCIMUser(ctx, f.data.Workspace.ID, name, name, name, name+"@example.test", "", "member", true)
		if err != nil {
			t.Fatal(err)
		}
		users[created.User.ID] = created.User
		f.people = append(f.people, created.User.ID)
	}
	slices.Sort(f.people)
	group, err := repo.CreateSCIMGroup(ctx, f.data.Workspace.ID, tag, tag, "")
	if err != nil {
		t.Fatal(err)
	}
	f.group = group.ID
	if changes, err := f.sync(t, ctx, f.people...); err != nil || len(changes) != people {
		t.Fatalf("directory added %d of %d people: %v", len(changes), people, err)
	}
	if err := repo.MutateWorkspace(WithColdWork(ctx, "fixture"), f.data.Workspace.URLKey, "test.seed", "", nil, func(data *domain.Bootstrap) error {
		state := data.States[slices.IndexFunc(data.States, func(state domain.WorkflowState) bool { return state.TeamID == "" || state.TeamID == f.team })]
		for number, id := range f.people {
			for index := range issues {
				user, at := users[id], time.Now().UTC()
				issue := domain.Issue{ID: fmt.Sprintf("%s-%d-%d", tag, number, index), Identifier: fmt.Sprintf("%s-%d-%d", tag, number, index), Number: 900000 + number*issues + index,
					Version: 1, Title: "Held", Team: data.Teams[0], State: state, Creator: data.Viewer, Assignee: &user, SubscriberIDs: []string{id}, CreatedAt: at, UpdatedAt: at}
				data.Issues, f.issues[id] = append(data.Issues, issue), append(f.issues[id], issue.ID)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f removalCleanupFixture) sync(t *testing.T, ctx context.Context, members ...string) ([]domain.TeamMemberChange, error) {
	t.Helper()
	if _, err := f.repo.ReplaceSCIMGroupMembers(t.Context(), f.data.Workspace.ID, f.group, members); err != nil {
		t.Fatal(err)
	}
	return f.repo.SyncSCIMGroupTeamChanges(ctx, f.data.Workspace.ID, f.group, f.team)
}

// holds counts the issues a person is still assigned to or follows.
func (f removalCleanupFixture) holds(t *testing.T, id string) int {
	t.Helper()
	count := 0
	for _, issue := range f.issues[id] {
		var assigned, follows int
		if err := f.repo.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM issue_records WHERE workspace_key=? AND id=? AND assignee_id=?`, f.data.Workspace.URLKey, issue, id).Scan(&assigned); err != nil {
			t.Fatal(err)
		}
		if err := f.repo.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM issue_subscriber_records WHERE workspace_key=? AND issue_id=? AND user_id=?`, f.data.Workspace.URLKey, issue, id).Scan(&follows); err != nil {
			t.Fatal(err)
		}
		count += max(assigned, follows)
	}
	return count
}

// refuse makes every update of an issue fail until the returned func runs.
func (f removalCleanupFixture) refuse(t *testing.T, issue string) func() {
	t.Helper()
	create, drop := []string{}, []string{`DROP TRIGGER IF EXISTS removal_refused`}
	switch f.repo.dialect {
	case "sqlite":
		create = []string{`CREATE TRIGGER removal_refused BEFORE UPDATE ON issue_records WHEN NEW.id='` + issue + `' BEGIN SELECT RAISE(ABORT,'refused update'); END`}
	case "mysql":
		create = []string{`CREATE TRIGGER removal_refused BEFORE UPDATE ON issue_records FOR EACH ROW BEGIN IF NEW.id='` + issue + `' THEN SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='refused update'; END IF; END`}
	case "postgres":
		create = []string{
			`CREATE OR REPLACE FUNCTION removal_refused() RETURNS trigger AS $body$ BEGIN IF NEW.id='` + issue + `' THEN RAISE EXCEPTION 'refused update'; END IF; RETURN NEW; END $body$ LANGUAGE plpgsql`,
			`CREATE TRIGGER removal_refused BEFORE UPDATE ON issue_records FOR EACH ROW EXECUTE FUNCTION removal_refused()`,
		}
		drop = []string{`DROP TRIGGER IF EXISTS removal_refused ON issue_records`, `DROP FUNCTION IF EXISTS removal_refused()`}
	}
	run := func(statements []string) {
		for _, statement := range statements {
			if _, err := f.repo.db.ExecContext(context.Background(), statement); err != nil {
				t.Errorf("%s: %v", statement, err)
			}
		}
	}
	t.Cleanup(func() { run(drop) })
	run(create)
	return func() { run(drop) }
}

// A group can add one person and remove several in the same transaction.
// All their team roles must be taken in key order before the first change.
func TestDirectorySyncLocksTeamMembersBeforeChanges(t *testing.T) {
	for name, open := range loopAppendStoreOpeners(t) {
		t.Run(name, func(t *testing.T) {
			owned := seedJournalScaleDatabase(t, open())
			repo := owned.SQLiteStore
			f := newRemovalCleanupFixtureIn(t, repo, owned.data, 3, 1)
			if _, err := f.sync(t, t.Context(), f.people[1:]...); err != nil {
				t.Fatal(err)
			}
			accountOrder, teamOrder := "ORDER BY id FOR SHARE", "ORDER BY m.team_id,m.user_id"
			if repo.dialect == "postgres" {
				accountOrder = `ORDER BY id COLLATE "C" FOR SHARE`
				teamOrder = `ORDER BY m.team_id COLLATE "C",m.user_id COLLATE "C"`
			}
			var accounts, roles []string
			var changed bool
			ctx := WithSQLStatementArgsObserverForTesting(t.Context(), func(query string, args []any) {
				if changed {
					return
				}
				if strings.HasPrefix(query, "SELECT id FROM auth_users") && strings.HasSuffix(query, accountOrder) {
					if len(roles) > 0 {
						t.Error("account lock after team roles")
					}
					for _, id := range args {
						accounts = append(accounts, id.(string))
					}
				}
				if strings.HasPrefix(query, "SELECT m.team_id,m.user_id,m.role,") && strings.Contains(query, "FROM team_memberships m WHERE") {
					if !strings.Contains(query, teamOrder) || args[0] != f.data.Workspace.ID || args[1] != f.team {
						t.Errorf("unexpected team lock selection: %s", query)
					}
					if repo.dialect != "sqlite" && !strings.HasSuffix(query, " FOR UPDATE") {
						t.Errorf("unlocked team role: %s", query)
					}
					for _, id := range args[2:] {
						roles = append(roles, id.(string))
					}
				}
				if strings.HasPrefix(query, "INSERT INTO scim_team_memberships") || strings.HasPrefix(query, "DELETE FROM scim_team_memberships") ||
					strings.HasPrefix(query, "INSERT INTO team_memberships") ||
					strings.HasPrefix(query, "DELETE FROM team_memberships") {
					changed = true
				}
			})
			changes, err := f.sync(t, ctx, f.people[0])
			if err != nil || len(changes) != 3 {
				t.Fatalf("mixed sync: %+v, %v", changes, err)
			}
			if repo.dialect != "sqlite" && !slices.Equal(accounts, f.people[:1]) {
				t.Errorf("accounts before first change: %v, want %v", accounts, f.people[:1])
			}
			if !changed || !slices.Equal(roles, f.people) {
				t.Errorf("team roles before first change: %v, want %v", roles, f.people)
			}
		})
	}
}

// One person's failed cleanup leaves the others theirs. The removal itself
// stands, so repeating it finds nothing to remove and does not clean up
// later, neither for the directory nor for a removal by hand.
func TestTeamRemovalGoesOnAfterAFailedCleanup(t *testing.T) {
	for name, open := range loopAppendStoreOpeners(t) {
		for _, mode := range []string{"whole", "bounded"} {
			t.Run(name+"/"+mode, func(t *testing.T) {
				repo := open()
				t.Cleanup(func() { repo.Close() })
				f := newRemovalCleanupFixture(t, repo, 4, 1)
				if mode == "bounded" {
					view, err := repo.BoundedMetadataViewForWorkspacesForTesting(t.Context(), f.data.Workspace.URLKey)
					if err != nil {
						t.Fatal(err)
					}
					f.repo = view
				}
				removed, byHand := f.people[:3], f.people[3]
				check := func(step string, want ...string) {
					t.Helper()
					for _, id := range f.people {
						if held := f.holds(t, id) != 0; held != slices.Contains(want, id) {
							t.Errorf("%s: person %d holds their issue: %t", step, slices.Index(f.people, id), held)
						}
					}
				}
				check("before", f.people...)

				accept := f.refuse(t, f.issues[removed[0]][0])
				changes, err := f.sync(t, t.Context(), byHand)
				if err == nil || !strings.Contains(err.Error(), "refused update") {
					t.Errorf("sync with a failed cleanup: %v", err)
				}
				if len(changes) != 3 {
					t.Errorf("sync with a failed cleanup reports %+v, want the three committed removals", changes)
				}
				check("after a failed cleanup", removed[0], byHand)
				accept()
				if changes, err := f.sync(t, t.Context(), byHand); err != nil || len(changes) != 0 {
					t.Errorf("repeated sync: %+v, %v", changes, err)
				}
				check("after a repeated sync", removed[0], byHand)

				// The directory gives up its hold first: by hand nobody can
				// remove a person whom it manages.
				if _, err := f.repo.db.ExecContext(t.Context(), `DELETE FROM scim_team_memberships WHERE workspace_id=? AND team_id=? AND user_id=?`, f.data.Workspace.ID, f.team, byHand); err != nil {
					t.Fatal(err)
				}
				request := TeamMembershipChangeRequest{WorkspaceID: f.data.Workspace.ID, TeamID: f.team, UserID: byHand}
				accept = f.refuse(t, f.issues[byHand][0])
				if result, err := f.repo.ChangeTeamMembership(t.Context(), request); err == nil || len(result.Changes) != 1 {
					t.Errorf("removal by hand with a failed cleanup: %+v, %v", result, err)
				}
				accept()
				if result, err := f.repo.ChangeTeamMembership(t.Context(), request); err != nil || len(result.Changes) != 0 {
					t.Errorf("repeated removal by hand: %+v, %v", result, err)
				}
				check("after a repeated removal by hand", removed[0], byHand)
			})
		}
	}
}

// A server that does not know the workspace cannot clean up after a removal,
// so it refuses before it removes anybody.
func TestDirectorySyncNeedsItsWorkspace(t *testing.T) {
	for name, open := range loopAppendStoreOpeners(t) {
		t.Run(name, func(t *testing.T) {
			repo := open()
			t.Cleanup(func() { repo.Close() })
			f := newRemovalCleanupFixture(t, repo, 2, 1)
			key := f.data.Workspace.URLKey
			repo.mu.Lock()
			held := repo.workspaces[key]
			delete(repo.workspaces, key)
			repo.mu.Unlock()
			changes, err := f.sync(t, t.Context(), f.people[1])
			repo.mu.Lock()
			repo.workspaces[key] = held
			repo.mu.Unlock()
			if err == nil || len(changes) != 0 {
				t.Errorf("sync without the workspace: %+v, %v", changes, err)
			}
			var members int
			if err := repo.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM team_memberships WHERE workspace_id=? AND team_id=? AND user_id=?`, f.data.Workspace.ID, f.team, f.people[0]).Scan(&members); err != nil {
				t.Fatal(err)
			}
			if members != 1 || f.holds(t, f.people[0]) == 0 {
				t.Errorf("the person has %d memberships and holds %d issues, want both kept", members, f.holds(t, f.people[0]))
			}
		})
	}
}
