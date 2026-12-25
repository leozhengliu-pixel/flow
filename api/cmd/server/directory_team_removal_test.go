package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// A person the directory takes out of a team gives up its issues as after a
// removal by hand. Who stays in the team, by hand or through another group,
// keeps them, and issues of other teams are not touched.
func TestDirectoryRemovalClearsTheTeamsIssues(t *testing.T) {
	t.Setenv("FLOW_DEV_AUTH_TOKENS", "true")
	for name, repo := range favoriteTabTestStores(t) {
		t.Run(name, func(t *testing.T) {
			f := newIssueRecipientsFixture(t, repo)
			_, leaves := f.join(t, f.url, f.admin, "Leaves", "member", f.open.ID)
			_, byHand := f.join(t, f.url, f.admin, "By hand", "member", f.closed.ID)
			_, twice := f.join(t, f.url, f.admin, "In two groups", "member", f.open.ID)
			for _, user := range []domain.User{leaves, byHand, twice} {
				if _, err := repo.CreateSCIMUser(t.Context(), f.workspaceID, store.SCIMUserInput{UserName: user.Email, DisplayName: user.Name, Email: user.Email, Active: true}); err != nil {
					t.Fatal(err)
				}
			}
			groups := map[string]string{}
			sync := func(name string, members ...string) []domain.TeamMemberChange {
				t.Helper()
				if groups[name] == "" {
					group, err := repo.CreateSCIMGroup(t.Context(), f.workspaceID, name+f.key, name, "")
					if err != nil {
						t.Fatal(err)
					}
					groups[name] = group.ID
				}
				if _, err := repo.ReplaceSCIMGroupMembers(t.Context(), f.workspaceID, groups[name], members); err != nil {
					t.Fatal(err)
				}
				changes, err := repo.SyncSCIMGroupTeamChanges(t.Context(), f.workspaceID, groups[name], f.closed.ID)
				if err != nil {
					t.Fatal(err)
				}
				return changes
			}
			sync("first", leaves.ID, byHand.ID, twice.ID)
			sync("second", twice.ID)

			people := []string{leaves.ID, byHand.ID, twice.ID}
			create := func(team domain.Team, assignee string) string {
				t.Helper()
				issue := authRequest[domain.Issue](t, f.admin, http.MethodPost, f.url+"/api/issues", map[string]any{"title": "Held", "teamId": team.ID, "assigneeId": assignee}, "", http.StatusCreated)
				authRequest[domain.Issue](t, f.admin, http.MethodPatch, f.url+"/api/issue-records/"+issue.ID, map[string]any{"subscriberIds": people}, "", http.StatusOK)
				return issue.ID
			}
			held, kept, elsewhere := create(f.closed, leaves.ID), create(f.closed, byHand.ID), create(f.open, leaves.ID)

			changes := sync("first")
			if len(changes) != 1 || changes[0].UserID != leaves.ID || changes[0].Action != domain.TeamMemberRemoved {
				t.Fatalf("directory changes %+v, want only the person without another way into the team", changes)
			}
			for _, want := range []struct {
				name, issue, assignee string
				followers             []string
			}{
				{"their issue", held, "", people[1:]},
				{"another member's issue", kept, byHand.ID, people[1:]},
				{"their issue in another team", elsewhere, leaves.ID, people},
			} {
				issue := authRequest[domain.Issue](t, f.admin, http.MethodGet, f.url+"/api/issue-records/"+want.issue, nil, "", http.StatusOK)
				assignee := ""
				if issue.Assignee != nil {
					assignee = issue.Assignee.ID
				}
				if assignee != want.assignee {
					t.Errorf("%s: assignee %q, want %q", want.name, assignee, want.assignee)
				}
				for _, id := range people {
					if slices.Contains(issue.SubscriberIDs, id) != slices.Contains(want.followers, id) {
						t.Errorf("%s: followers %v, want %v among %v", want.name, issue.SubscriberIDs, want.followers, people)
						break
					}
				}
			}
		})
	}
}

// refuseIssueUpdates makes the database refuse every change of the issues.
func (f *issueRecipientsFixture) refuseIssueUpdates(t *testing.T, issues ...string) {
	t.Helper()
	listed := `NEW.id IN ('` + strings.Join(issues, `','`) + `')`
	create, drop := []string{}, []string{`DROP TRIGGER IF EXISTS updates_refused`}
	switch f.config.Driver {
	case "sqlite":
		create = []string{`CREATE TRIGGER updates_refused BEFORE UPDATE ON issue_records WHEN ` + listed + ` BEGIN SELECT RAISE(ABORT,'refused update'); END`}
	case "mysql":
		create = []string{`CREATE TRIGGER updates_refused BEFORE UPDATE ON issue_records FOR EACH ROW BEGIN IF ` + listed + ` THEN SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='refused update'; END IF; END`}
	default:
		create = []string{
			`CREATE OR REPLACE FUNCTION updates_refused() RETURNS trigger AS $body$ BEGIN IF ` + listed + ` THEN RAISE EXCEPTION 'refused update'; END IF; RETURN NEW; END $body$ LANGUAGE plpgsql`,
			`CREATE TRIGGER updates_refused BEFORE UPDATE ON issue_records FOR EACH ROW EXECUTE FUNCTION updates_refused()`,
		}
		drop = []string{`DROP TRIGGER IF EXISTS updates_refused ON issue_records`, `DROP FUNCTION IF EXISTS updates_refused()`}
	}
	run := func(statements []string) {
		for _, statement := range statements {
			if _, err := f.sqlDB(t).ExecContext(context.Background(), statement); err != nil {
				t.Errorf("%s: %v", statement, err)
			}
		}
	}
	t.Cleanup(func() { run(drop) })
	run(create)
}

// Once the directory has taken a person out, a repeated request finds nothing
// left to do. So neither a team whose issues cannot be cleaned up nor a request
// that ends on the way keeps the person in another team or in the workspace,
// and every step is in the audit log with the connection that made it.
func TestDirectoryRemovalGoesOnToTheEnd(t *testing.T) {
	t.Setenv("FLOW_DEV_AUTH_TOKENS", "true")
	stores, configs := configuredTestStores(t)
	for name, repo := range stores {
		for _, step := range []string{"suspend", "remove", "group"} {
			for _, failure := range []string{"cleanup refused", "request ended"} {
				t.Run(name+"/"+step+"/"+failure, func(t *testing.T) {
					f := newIssueRecipientsFixture(t, repo)
					f.config = configs[name]
					if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), f.key, "test.directory", "", nil, func(data *domain.Bootstrap) error {
						data.WorkspaceSettings.SCIMEnabled = true
						data.WorkspaceSettings.SCIMDeprovisionAction = step
						return nil
					}); err != nil {
						t.Fatal(err)
					}
					token, err := repo.CreateSCIMToken(t.Context(), f.workspaceID, "Directory")
					if err != nil {
						t.Fatal(err)
					}
					handler := f.handler(t, false)
					call := func(ctx context.Context, method, path string, body any) *httptest.ResponseRecorder {
						raw, err := json.Marshal(body)
						if err != nil {
							t.Fatal(err)
						}
						request := httptest.NewRequest(method, "/scim/v2/"+f.key+path, strings.NewReader(string(raw))).WithContext(ctx)
						request.Header.Set("Authorization", "Bearer "+token.Secret)
						request.Header.Set("Content-Type", "application/scim+json")
						response := httptest.NewRecorder()
						handler.ServeHTTP(response, request)
						return response
					}
					create := func(path string, body any) string {
						t.Helper()
						response, created := call(t.Context(), http.MethodPost, path, body), struct{ ID string }{}
						if response.Code != http.StatusCreated {
							t.Fatalf("POST %s: status %d %s", path, response.Code, response.Body)
						}
						if err := json.Unmarshal(response.Body.Bytes(), &created); err != nil {
							t.Fatal(err)
						}
						return created.ID
					}
					person := create("/Users", map[string]any{"userName": f.key + "-leaver@example.test", "externalId": f.key + "-leaver"})
					other := authRequest[domain.Team](t, f.admin, http.MethodPost, f.url+"/api/workspaces/test-workspace/teams", map[string]any{"name": "Other", "key": "OTH", "private": true}, "", http.StatusCreated)
					teams, groups, issues := []domain.Team{f.closed, other}, []string{}, []string{}
					for _, team := range teams {
						groups = append(groups, create("/Groups", map[string]any{"displayName": "Group " + team.Key + f.key, "externalId": team.ID, "members": []map[string]string{{"value": person}}}))
						issues = append(issues, authRequest[domain.Issue](t, f.admin, http.MethodPost, f.url+"/api/issues", map[string]any{"title": "Held", "teamId": team.ID, "assigneeId": person}, "", http.StatusCreated).ID)
					}

					ctx, reached := t.Context(), false
					if failure == "cleanup refused" {
						f.refuseIssueUpdates(t, issues...)
					} else {
						ended, end := context.WithCancel(ctx)
						defer end()
						ctx = store.WithSQLStatementObserver(ended, func(query string) {
							// The first statement after a team's removal is committed.
							if strings.HasPrefix(query, "SELECT id,assignee_id FROM issue_records WHERE workspace_key=") {
								reached = true
								end()
							}
						})
					}
					var response *httptest.ResponseRecorder
					if step == "group" {
						response = call(ctx, http.MethodPut, "/Groups/"+groups[0], map[string]any{"displayName": "Group " + teams[0].Key + f.key, "externalId": teams[0].ID, "members": []any{}})
						teams = teams[:1]
					} else {
						response = call(ctx, http.MethodDelete, "/Users/"+person, nil)
					}
					if failure == "cleanup refused" && response.Code != http.StatusInternalServerError {
						t.Errorf("status %d %s, want the failed cleanup reported", response.Code, response.Body)
					} else if failure == "request ended" && !reached {
						t.Fatal("the request did not reach the cleanup")
					}

					members, err := repo.ListTeamMembers(t.Context(), f.workspaceID)
					if err != nil {
						t.Fatal(err)
					}
					audit := auditLogOf(t, repo, f.key)
					recorded := func(what string, match func(domain.AuditLogEntry) bool) {
						t.Helper()
						index := slices.IndexFunc(audit, match)
						if index < 0 {
							t.Errorf("%s is not in the audit log", what)
						} else if audit[index].Metadata["scimTokenId"] != token.ID {
							t.Errorf("%s is recorded without the connection: %v", what, audit[index].Metadata)
						}
					}
					for _, team := range teams {
						if slices.ContainsFunc(members, func(member domain.TeamMember) bool { return member.TeamID == team.ID && member.UserID == person }) {
							t.Errorf("the person is still in team %s", team.Name)
						}
						recorded("the removal from team "+team.Name, func(entry domain.AuditLogEntry) bool {
							return entry.Action == domain.TeamMemberRemoved && entry.Metadata["teamId"] == team.ID && entry.Metadata["userId"] == person
						})
					}
					if step == "group" {
						recorded("the change of the group", func(entry domain.AuditLogEntry) bool {
							return entry.Action == "members_changed" && entry.ResourceID == groups[0] && entry.Metadata["removedCount"] == float64(1)
						})
						return
					}
					recorded("the deprovisioning", func(entry domain.AuditLogEntry) bool {
						return entry.Action == "deprovisioned" && entry.ResourceID == person
					})
					member, err := repo.WorkspaceMember(t.Context(), f.workspaceID, person)
					if step == "remove" && err == nil {
						t.Errorf("the person is still in the workspace: %s", member.Status)
					} else if step == "suspend" && (err != nil || member.Status != "suspended") {
						t.Errorf("the person's membership: %q, %v", member.Status, err)
					}
				})
			}
		}
	}
}
