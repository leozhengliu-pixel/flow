package store

import (
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// Three writers read their actor's role while they hold the store lock. Checking
// the stored viewer must not take that lock again.
func TestActorRoleReadUnderTheStoreLock(t *testing.T) {
	for _, write := range []struct {
		name, event string
		payload     any
		project     bool
		edit        func(next *domain.Bootstrap, member string) string
	}{
		{"team", "team.created", nil, false, func(next *domain.Bootstrap, _ string) string {
			next.Teams = append(next.Teams, domain.Team{ID: "team-lock", Name: "Lock", Key: "LCK"})
			return "team-lock"
		}},
		{"user settings", "user_settings.updated", map[string]any{"firstDay": "monday"}, false, func(next *domain.Bootstrap, member string) string {
			next.UserSettings[member] = domain.UserSettings{UserID: member, FirstDay: "monday"}
			return member
		}},
		{"project record", "project.updated", map[string]any{"name": "Renamed"}, true, func(next *domain.Bootstrap, _ string) string {
			next.Projects[0].Name = "Renamed"
			return next.Projects[0].ID
		}},
	} {
		t.Run(write.name, func(t *testing.T) {
			repo, data := originTestStore(t)
			member := originTestMember(t, repo, data, "Lock Reader")
			member.Active = true
			ctx := WithColdWork(ContextWithActor(t.Context(), member), "store lock fixture")
			if write.project {
				project := data.Projects[0].ID
				ctx = WithProjectRecordSelection(ctx, func(domain.Bootstrap) (MetadataRecordScope, bool) {
					return MetadataRecordScope{Write: []RecordKey{{Kind: "projects", ID: project}}}, true
				})
			}
			role, done := "", make(chan error, 1)
			go func() {
				done <- repo.coldLegacyMutation(ctx, data.Workspace.URLKey, write.event, write.payload, func(next *domain.Bootstrap) (string, error) {
					role = next.ViewerRole
					return write.edit(next, member.ID), nil
				})
			}()
			select {
			case err := <-done:
				if err != nil || role != "member" {
					t.Fatalf("role %q, %v", role, err)
				}
			case <-time.After(30 * time.Second):
				t.Fatal("the write waits for a lock it holds")
			}
		})
	}
}

func TestStoredViewerJoinOrder(t *testing.T) {
	for name, open := range loopAppendStoreOpeners(t) {
		t.Run(name, func(t *testing.T) {
			f := seedJournalScaleDatabase(t, open())
			var account, team bool
			ctx := WithSQLStatementObserver(t.Context(), func(q string) {
				if strings.Contains(q, "FROM auth_users") && strings.Contains(q, "FOR SHARE") {
					account = true
				}
				if strings.Contains(q, "FROM team_memberships") && strings.Contains(q, "FOR UPDATE") {
					team = true
					if !account {
						t.Error("team lock before account")
					}
				}
			})
			if err := f.SetTeamMembership(ctx, f.data.Workspace.ID, f.data.Teams[0].ID, f.data.Viewer.ID, "owner", true); err != nil {
				t.Fatal(err)
			}
			if f.dialect != "sqlite" && (!team || !account) {
				t.Error("missing membership locks")
			}
			createScopedTeam(t, f.SQLiteStore, f.data.Workspace.URLKey, "new-parent")
			account = false
			inserted := false
			move := WithSQLStatementObserver(t.Context(), func(q string) {
				if strings.Contains(q, "FROM auth_users") && strings.Contains(q, "FOR SHARE") {
					account = true
				}
				if strings.HasPrefix(q, "INSERT INTO team_memberships") {
					inserted = true
					if f.dialect != "sqlite" && !account {
						t.Error("parent membership before its account")
					}
				}
			})
			child := f.data.Teams[0].ID
			err := f.MutateWorkspace(WithColdWork(move, "team fixture"), f.data.Workspace.URLKey, "team.settings_updated", child, map[string]string{"parentTeamId": "new-parent"}, func(data *domain.Bootstrap) error {
				settings := data.TeamSettings[child]
				settings.ParentTeamID = "new-parent"
				data.TeamSettings[child] = settings
				return nil
			})
			if err != nil || !inserted {
				t.Fatalf("parent membership inserted %v: %v", inserted, err)
			}
		})
	}
}
