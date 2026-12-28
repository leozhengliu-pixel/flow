package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

// teamRulesFixture adds teams, people and an issue to read to the shared one.
type teamRulesFixture struct {
	initiativeLinkFixture
	service *server
	count   *int
}

func newTeamRulesFixture(t *testing.T) teamRulesFixture {
	t.Helper()
	f := newInitiativeLinkFixture(t)
	return teamRulesFixture{f, f.peers.servers[0], new(int)}
}

// withTeamRules runs test on a server that holds the workspace whole and on one
// that reads it by parts.
func withTeamRules(t *testing.T, test func(t *testing.T, f teamRulesFixture)) {
	t.Run("whole", func(t *testing.T) { test(t, newTeamRulesFixture(t)) })
	t.Run("bounded", func(t *testing.T) {
		f := newTeamRulesFixture(t)
		view, err := f.peers.stores[0].BoundedMetadataViewForWorkspacesForTesting(t.Context(), f.key)
		if err != nil {
			t.Fatal(err)
		}
		f.service = &server{store: view, uploadPath: t.TempDir()}
		f.host = httptest.NewServer(newTestHandler(t, f.service))
		t.Cleanup(f.host.Close)
		test(t, f)
	})
}

func (f teamRulesFixture) teams() string { return f.host.URL + "/api/workspaces/" + f.key + "/teams" }

// team creates a team as client and stores the settings as the administrator.
func (f teamRulesFixture) team(t *testing.T, client *http.Client, parent string, settings map[string]any) string {
	t.Helper()
	*f.count++
	input := map[string]any{"name": fmt.Sprintf("Rules %d", *f.count), "key": fmt.Sprintf("RU%c%c", 'A'+*f.count/26, 'A'+*f.count%26)}
	if parent != "" {
		input["parentTeamId"] = parent
	}
	id := authRequest[domain.Team](t, client, http.MethodPost, f.teams(), input, "", http.StatusCreated).ID
	if len(settings) > 0 {
		f.patch(t, "/api/teams/"+id+"/settings", settings)
	}
	return id
}

// below creates a team of the client and moves it below another one.
func (f teamRulesFixture) below(t *testing.T, client *http.Client, parent string) string {
	t.Helper()
	id := f.team(t, client, "", nil)
	authRequest[any](t, client, http.MethodPatch, f.host.URL+"/api/teams/"+id+"/settings", map[string]any{"parentTeamId": parent}, f.key, http.StatusOK)
	return id
}

func (f teamRulesFixture) person(t *testing.T, teams ...string) (*http.Client, domain.User) {
	t.Helper()
	if len(teams) == 0 {
		teams = []string{f.public}
	}
	*f.count++
	return resourceAccessScaleJoin(t, f.scalePlatformFixture, fmt.Sprintf("Person %d", *f.count), idgen.New("rules-")+"@example.test", "member", teams...)
}

func (f teamRulesFixture) issue(t *testing.T, team string) string {
	t.Helper()
	return authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issues", map[string]any{"title": "Readable by the team", "teamId": team}, f.key, http.StatusCreated).ID
}

func (f teamRulesFixture) reads(t *testing.T, client *http.Client, issue string) bool {
	t.Helper()
	status, _ := f.request(t, client, "", http.MethodGet, f.host.URL+"/api/issue-records/"+issue, "")
	return status == http.StatusOK
}

func (f teamRulesFixture) role(t *testing.T, team, user string) string {
	t.Helper()
	members, err := f.peers.stores[0].ListTeamMembers(t.Context(), f.data.Workspace.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, member := range members {
		if member.TeamID == team && member.UserID == user {
			return member.Role
		}
	}
	return ""
}

// Seed an existing child membership without adding anyone to its parents.
// Joining as a member or promoting a guest would also add the parents.
func (f teamRulesFixture) seedChildMembership(t *testing.T, child, user, role string) {
	t.Helper()
	db := replayLimitDB(t, &scaleDatabase{config: platformDatabaseFixtureScaleDatabaseConfig(t)})
	defer db.Close()
	if _, err := db.Exec(`INSERT INTO team_memberships(workspace_id,team_id,user_id,role,joined_at) VALUES(?,?,?,?,?)`,
		f.data.Workspace.ID, child, user, role, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	// Number the row written outside the server, or its next write is refused.
	if remaining, err := f.peers.stores[0].RepairRecordJournal(t.Context(), f.data.Workspace.ID); err != nil || remaining {
		t.Fatalf("repair the journal: remaining=%t err=%v", remaining, err)
	}
}

// leave takes the person out of the teams again, sub-teams first.
func (f teamRulesFixture) leave(t *testing.T, user string, teams ...string) {
	t.Helper()
	for _, team := range teams {
		// A removal that meets another write answers 409 and is sent again.
		status, answer := http.StatusConflict, ""
		for try := 0; try < 5 && status == http.StatusConflict; try++ {
			status, answer = f.request(t, f.admin, "", http.MethodPut, f.teams()+"/"+team+"/members/"+user, `{"member":false}`)
		}
		if status != http.StatusNoContent {
			t.Fatalf("leaving a team: status %d: %.200s", status, answer)
		}
	}
}

func (f teamRulesFixture) token(t *testing.T, client *http.Client, teams ...string) string {
	t.Helper()
	input := map[string]any{"name": idgen.New("rules-key-"), "scopes": []string{"read", "write"}}
	if len(teams) > 0 {
		input["teamRestriction"], input["teamIds"] = "selected", teams
	}
	return authRequest[struct{ Secret string }](t, client, http.MethodPost, f.host.URL+"/api/api-keys", input, f.key, http.StatusCreated).Secret
}

// tool calls save_team and reports whether it succeeded, with its answer.
func (f teamRulesFixture) tool(t *testing.T, token string, args map[string]any) (bool, string) {
	t.Helper()
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": "save_team", "arguments": args}})
	if err != nil {
		t.Fatal(err)
	}
	status, answer := f.request(t, http.DefaultClient, token, http.MethodPost, f.host.URL+"/mcp", string(body))
	return status == http.StatusOK && !strings.Contains(answer, `"isError":true`) && !strings.Contains(answer, `"error":{`), answer
}

// A team goes below another only by someone who could create a team there.
func TestTeamParentNeedsOwnerOfParent(t *testing.T) {
	withTeamRules(t, teamParentNeedsOwnerOfParent)
}

func teamParentNeedsOwnerOfParent(t *testing.T, f teamRulesFixture) {
	secret := f.issue(t, f.private)
	owner, user := f.person(t)
	_, colleague := f.person(t)
	ownerToken := f.token(t, owner)
	move := func(t *testing.T, client *http.Client, token, team, parent string) (int, string) {
		return f.request(t, client, token, http.MethodPatch, f.host.URL+"/api/teams/"+team+"/settings", fmt.Sprintf(`{"parentTeamId":%q}`, parent))
	}
	refused := func(t *testing.T, status int, answer, team, parent string, people ...string) {
		t.Helper()
		if status != http.StatusForbidden {
			t.Errorf("status %d, want 403: %.200s", status, answer)
		}
		for _, person := range people {
			if role := f.role(t, parent, person); role != "" {
				t.Errorf("a person of the moved team is %s of the parent team", role)
			}
		}
		if parent == f.private && f.reads(t, owner, secret) {
			t.Error("the parent team's issue is readable")
		}
		if got := f.bootstrap(t).TeamSettings[team].ParentTeamID; got != "" {
			t.Errorf("parent team %q stored", got)
		}
	}
	t.Run("owner of the moved team", func(t *testing.T) {
		own := f.team(t, owner, "", nil)
		authRequest[any](t, owner, http.MethodPut, f.teams()+"/"+own+"/members/"+colleague.ID, map[string]any{"member": true, "role": "member"}, "", http.StatusNoContent)
		if f.reads(t, owner, secret) {
			t.Fatal("the issue is readable before")
		}
		status, answer := move(t, owner, "", own, f.private)
		refused(t, status, answer, own, f.private, user.ID, colleague.ID)
		// A team the person is not shown answers like one that does not exist.
		if missing, text := move(t, owner, "", own, "tm-missing"); missing != status || refusalText(text) != refusalText(answer) {
			t.Errorf("a missing parent answers %d %.200s, a private one %d %.200s", missing, text, status, answer)
		}
	})
	t.Run("key limited to the moved team", func(t *testing.T) {
		own := f.team(t, owner, "", nil)
		status, answer := move(t, http.DefaultClient, f.token(t, owner, own), own, f.private)
		refused(t, status, answer, own, f.private, user.ID)
	})
	t.Run("key limited to the moved team of a person who owns both", func(t *testing.T) {
		own, parent := f.team(t, owner, "", nil), f.team(t, owner, "", nil)
		status, answer := move(t, http.DefaultClient, f.token(t, owner, own), own, parent)
		refused(t, status, answer, own, parent)
		if status, answer = move(t, http.DefaultClient, f.token(t, owner, own, parent), own, parent); status != http.StatusOK {
			t.Errorf("key for both teams: status %d: %.200s", status, answer)
		}
	})
	t.Run("member of the parent", func(t *testing.T) {
		own := f.team(t, owner, "", nil)
		status, answer := move(t, owner, "", own, f.public)
		refused(t, status, answer, own, f.public)
		status, _ = f.request(t, owner, "", http.MethodPost, f.teams(), fmt.Sprintf(`{"name":"Below","key":"BLW","parentTeamId":%q}`, f.public))
		if status != http.StatusForbidden {
			t.Errorf("creating a team there: status %d, want 403", status)
		}
	})
	t.Run("team tool", func(t *testing.T) {
		own := f.team(t, owner, "", nil)
		if done, answer := f.tool(t, ownerToken, map[string]any{"name": "Tool", "key": "TLP", "parentTeam": f.private}); done {
			t.Errorf("created below the private team: %.300s", answer)
		}
		_, _ = f.tool(t, ownerToken, map[string]any{"id": own, "parentTeam": f.private, "description": "Changed"})
		refused(t, http.StatusForbidden, "", own, f.private, user.ID)
	})
	t.Run("owner above a parent the person is a member of", func(t *testing.T) {
		upper := f.team(t, f.admin, "", nil)
		parent := f.team(t, f.admin, upper, nil)
		for team, role := range map[string]string{parent: "member", upper: "owner"} {
			authRequest[any](t, f.admin, http.MethodPut, f.teams()+"/"+team+"/members/"+user.ID, map[string]any{"member": true, "role": role}, "", http.StatusNoContent)
		}
		if role := f.role(t, parent, user.ID); role != "member" {
			t.Fatalf("role in the parent team %q", role)
		}
		// The parent's own settings accept them as its owner.
		if status, answer := f.request(t, owner, "", http.MethodPatch, f.host.URL+"/api/teams/"+parent+"/settings", `{"memberPermission":"owners"}`); status != http.StatusOK {
			t.Fatalf("settings of the parent: status %d: %.200s", status, answer)
		}
		if status, answer := move(t, owner, "", f.team(t, owner, "", nil), parent); status != http.StatusOK {
			t.Errorf("moving a team there: status %d: %.200s", status, answer)
		}
	})
	t.Run("the same parent again", func(t *testing.T) {
		// Naming the same parent must leave an existing child-only owner alone.
		child, parent := f.team(t, f.admin, f.private, nil), f.private
		client, user := f.person(t)
		f.seedChildMembership(t, child, user.ID, "owner")
		if role := f.role(t, parent, user.ID); role != "" || f.role(t, child, user.ID) != "owner" {
			t.Fatalf("the child owner is %q of the parent team", role)
		}
		for _, body := range []string{`{"parentTeamId":%q}`, `{"parentTeamId":%q,"memberPermission":"owners"}`} {
			status, answer := f.request(t, client, "", http.MethodPatch, f.host.URL+"/api/teams/"+child+"/settings", fmt.Sprintf(body, parent))
			if role := f.role(t, parent, user.ID); status != http.StatusOK || role != "" || f.reads(t, client, secret) {
				t.Errorf("%s: status %d, the person is %q of the parent team: %.200s", body, status, role, answer)
			}
		}
		if settings := f.bootstrap(t).TeamSettings[child]; settings.ParentTeamID != parent || settings.MemberPermission != "owners" {
			t.Errorf("stored parent %q and member permission %q", settings.ParentTeamID, settings.MemberPermission)
		}
	})
	t.Run("a team above the parent gains a member", func(t *testing.T) {
		// The person owns the parent and is a member of the team above it, to
		// which only its owners add people.
		upper := f.team(t, f.admin, "", map[string]any{"access": "private", "memberPermission": "owners"})
		parent, own := f.team(t, f.admin, upper, nil), f.team(t, owner, "", nil)
		authRequest[any](t, f.admin, http.MethodPut, f.teams()+"/"+parent+"/members/"+user.ID, map[string]any{"member": true, "role": "owner"}, "", http.StatusNoContent)
		authRequest[any](t, owner, http.MethodPut, f.teams()+"/"+own+"/members/"+colleague.ID, map[string]any{"member": true, "role": "member"}, "", http.StatusNoContent)
		if role := f.role(t, upper, user.ID); role != "member" {
			t.Fatalf("the mover is %q of the upper team", role)
		}
		status, answer := f.request(t, owner, "", http.MethodPut, f.teams()+"/"+parent+"/members/"+colleague.ID, `{"member":true,"role":"member"}`)
		refused(t, status, answer, own, parent, colleague.ID)
		added := refusalText(answer)
		status, answer = move(t, owner, "", own, parent)
		refused(t, status, answer, own, parent, colleague.ID)
		if role := f.role(t, upper, colleague.ID); role != "" || refusalText(answer) != added {
			t.Errorf("the colleague is %q of the upper team; moving answers %.200s, adding %s", role, answer, added)
		}
		// Moving a team in which everybody is in the upper team already.
		authRequest[any](t, f.admin, http.MethodPut, f.teams()+"/"+upper+"/members/"+colleague.ID, map[string]any{"member": true, "role": "member"}, "", http.StatusNoContent)
		if status, answer = move(t, owner, "", own, parent); status != http.StatusOK || f.role(t, parent, colleague.ID) != "member" {
			t.Errorf("nobody new in the upper team: status %d, the colleague is %q of the parent team: %.200s", status, f.role(t, parent, colleague.ID), answer)
		}
		if status, answer = move(t, owner, "", own, ""); status != http.StatusOK {
			t.Fatalf("taking the parent away: status %d: %.200s", status, answer)
		}
		f.leave(t, colleague.ID, parent, upper)
		if status, answer = move(t, f.admin, "", own, parent); status != http.StatusOK || f.role(t, upper, colleague.ID) != "member" {
			t.Errorf("administrator: status %d, the colleague is %q of the upper team: %.200s", status, f.role(t, upper, colleague.ID), answer)
		}
	})
	t.Run("key without a team above the parent", func(t *testing.T) {
		upper := f.team(t, owner, "", nil)
		parent, own := f.below(t, owner, upper), f.team(t, owner, "", nil)
		key := f.token(t, owner, own, parent)
		if status, answer := move(t, http.DefaultClient, key, own, parent); status != http.StatusOK {
			t.Errorf("nobody new in the upper team: status %d: %.200s", status, answer)
		}
		if status, answer := move(t, owner, "", own, ""); status != http.StatusOK {
			t.Fatalf("taking the parent away: status %d: %.200s", status, answer)
		}
		authRequest[any](t, owner, http.MethodPut, f.teams()+"/"+own+"/members/"+colleague.ID, map[string]any{"member": true, "role": "member"}, "", http.StatusNoContent)
		status, answer := move(t, http.DefaultClient, key, own, parent)
		refused(t, status, answer, own, upper, colleague.ID)
		if status, answer = move(t, http.DefaultClient, f.token(t, owner, own, parent, upper), own, parent); status != http.StatusOK || f.role(t, upper, colleague.ID) != "member" {
			t.Errorf("key for all three: status %d, the colleague is %q of the upper team: %.200s", status, f.role(t, upper, colleague.ID), answer)
		}
	})
	t.Run("creating with a key without a team above the parent", func(t *testing.T) {
		upper := f.team(t, owner, "", nil)
		parent, admin := f.below(t, owner, upper), f.data.Viewer.ID
		for _, test := range []struct {
			name    string
			teams   []string
			allowed bool
		}{{"parent only", []string{parent}, false}, {"both", []string{parent, upper}, true}, {"parent only, in both teams already", []string{parent}, true}} {
			before := f.role(t, parent, admin)
			*f.count++
			key := fmt.Sprintf("KC%c", 'A'+*f.count%26)
			status, answer := f.request(t, http.DefaultClient, f.token(t, f.admin, test.teams...), http.MethodPost, f.teams(), fmt.Sprintf(`{"name":"Key %d","key":%q,"parentTeamId":%q}`, *f.count, key, parent))
			created := slices.ContainsFunc(f.bootstrap(t).Teams, func(team domain.Team) bool { return team.Key == key })
			if (status == http.StatusCreated) != test.allowed || created != test.allowed || !test.allowed && status != http.StatusForbidden {
				t.Errorf("%s: status %d, created=%t: %.200s", test.name, status, created, answer)
			}
			if role := f.role(t, parent, admin); !test.allowed && (role != before || f.role(t, upper, admin) != "") {
				t.Errorf("%s: the creator is %q of the parent team and %q of the upper one", test.name, role, f.role(t, upper, admin))
			}
		}
	})
	t.Run("allowed", func(t *testing.T) {
		own, parent := f.team(t, owner, "", nil), f.team(t, owner, "", nil)
		if status, answer := move(t, owner, "", own, parent); status != http.StatusOK {
			t.Errorf("owner of both teams: status %d: %.200s", status, answer)
		}
		if status, answer := move(t, owner, "", own, ""); status != http.StatusOK {
			t.Errorf("taking the parent away: status %d: %.200s", status, answer)
		}
		if status, answer := move(t, f.admin, "", own, f.private); status != http.StatusOK {
			t.Errorf("administrator: status %d: %.200s", status, answer)
		}
		if f.role(t, f.private, user.ID) != "member" {
			t.Error("the moved team's member is not in the parent team")
		}
		if status, answer := move(t, owner, "", own, ""); status != http.StatusOK {
			t.Errorf("taking the parent away without owning it: status %d: %.200s", status, answer)
		}
		f.leave(t, user.ID, f.private)
	})
}

// The owner of a team, or of a team above it, creates teams below it.
func TestCreatingTeamBelowOwnTeam(t *testing.T) {
	withTeamRules(t, func(t *testing.T, f teamRulesFixture) {
		owner, user := f.person(t)
		upper := f.team(t, owner, "", nil)
		parent := f.team(t, f.admin, upper, nil)
		for name, below := range map[string]string{"KOA": upper, "KOB": parent} {
			status, answer := f.request(t, owner, "", http.MethodPost, f.teams(), fmt.Sprintf(`{"name":%q,"key":%q,"parentTeamId":%q}`, "Below "+name, name, below))
			var team domain.Team
			if err := json.Unmarshal([]byte(answer), &team); err != nil || status != http.StatusCreated || f.role(t, team.ID, user.ID) != "owner" {
				t.Errorf("%s: status %d: %.200s", name, status, answer)
			}
		}
		other, _ := f.person(t, upper)
		if status, answer := f.request(t, other, "", http.MethodPost, f.teams(), fmt.Sprintf(`{"name":"Refused","key":"KOC","parentTeamId":%q}`, upper)); status != http.StatusForbidden {
			t.Errorf("a member of the parent team: status %d: %.200s", status, answer)
		}
	})
}

// An administrator who is not in a private team moves a team below it as they
// create one there.
func TestTeamParentAdministratorOutsideParent(t *testing.T) {
	withTeamRules(t, teamParentAdministratorOutsideParent)
}

func teamParentAdministratorOutsideParent(t *testing.T, f teamRulesFixture) {
	owner, _ := f.person(t)
	parent := f.team(t, owner, "", nil)
	authRequest[any](t, owner, http.MethodPatch, f.host.URL+"/api/teams/"+parent+"/settings", map[string]any{"access": "private"}, f.key, http.StatusOK)
	if role := f.role(t, parent, f.data.Viewer.ID); role != "" {
		t.Fatalf("the administrator is %q of the parent team", role)
	}
	own := f.team(t, f.admin, "", nil)
	created, createAnswer := f.request(t, f.admin, "", http.MethodPost, f.teams(), fmt.Sprintf(`{"name":"Below private","key":"BPR","parentTeamId":%q}`, parent))
	if created == http.StatusCreated {
		var team domain.Team
		if err := json.Unmarshal([]byte(createAnswer), &team); err != nil {
			t.Fatal(err)
		}
		t.Logf("creating: the administrator is %q of the parent team", f.role(t, parent, f.data.Viewer.ID))
		f.leave(t, f.data.Viewer.ID, team.ID, parent)
	}
	moved, moveAnswer := f.request(t, f.admin, "", http.MethodPatch, f.host.URL+"/api/teams/"+own+"/settings", fmt.Sprintf(`{"parentTeamId":%q}`, parent))
	t.Logf("administrator outside a private team: create %d %.120s, move %d %.120s, then %q of the parent team", created, createAnswer, moved, moveAnswer, f.role(t, parent, f.data.Viewer.ID))
	if (created == http.StatusCreated) != (moved == http.StatusOK) {
		t.Errorf("creating answers %d, moving %d", created, moved)
	}
}

// Joining a team makes a person a member of its parent teams, so it needs
// that each of them can be joined too.
func TestJoiningTeamNeedsOpenParents(t *testing.T) {
	withTeamRules(t, joiningTeamNeedsOpenParents)
}

func joiningTeamNeedsOpenParents(t *testing.T, f teamRulesFixture) {
	client, user := f.person(t)
	token := f.token(t, client)
	for _, test := range []struct {
		name string
		// chain are the settings of the parent teams, the uppermost first.
		chain []map[string]any
		// closed is the parent whose issue must stay closed, -1 for none.
		closed int
	}{
		{"open parent", []map[string]any{nil}, -1},
		{"owners add people to the parent", []map[string]any{{"membershipRestriction": "owners"}}, 0},
		{"members add people to the parent", []map[string]any{{"membershipRestriction": "members"}}, 0},
		{"restricted parent below another", []map[string]any{nil, {"access": "restricted"}}, 1},
		{"private parent", []map[string]any{{"access": "private"}}, 0},
		{"closed parent of an open one", []map[string]any{{"membershipRestriction": "owners"}, nil}, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			parents, parent := []string{}, ""
			for _, settings := range test.chain {
				parent = f.team(t, f.admin, parent, settings)
				parents = append(parents, parent)
			}
			child := f.team(t, f.admin, parent, map[string]any{"access": "public", "membershipRestriction": "open"})
			issue := f.issue(t, parents[max(test.closed, 0)])
			if test.closed >= 0 {
				// The web app offers joining from what the person is sent: the
				// closed parent is missing there, or its settings close it.
				sent := authRequest[domain.Bootstrap](t, client, http.MethodGet, f.host.URL+"/api/bootstrap", nil, f.key, http.StatusOK)
				shown := func(id string) bool {
					return slices.ContainsFunc(sent.Teams, func(team domain.Team) bool { return team.ID == id })
				}
				closed := parents[test.closed]
				if shown(child) && (sent.TeamSettings[child].ParentTeamID != parent || shown(closed) && !teamNeedsInvitation(sent.TeamSettings[closed], "member")) {
					t.Errorf("the person is sent the closed parent as %+v, the child as %+v", sent.TeamSettings[closed], sent.TeamSettings[child])
				}
			}
			routes := []struct {
				name string
				join func(client *http.Client, user string) (bool, string)
			}{
				{"PUT workspace team member", func(client *http.Client, user string) (bool, string) {
					status, answer := f.request(t, client, "", http.MethodPut, f.teams()+"/"+child+"/members/"+user, `{"member":true,"role":"member"}`)
					return status == http.StatusNoContent, fmt.Sprintf("%d %s", status, answer)
				}},
				{"PUT team member", func(client *http.Client, user string) (bool, string) {
					status, answer := f.request(t, client, "", http.MethodPut, f.host.URL+"/api/teams/"+child+"/members/"+user, `{"role":"member"}`)
					return status == http.StatusOK, fmt.Sprintf("%d %s", status, answer)
				}},
				{"POST member list", func(client *http.Client, user string) (bool, string) {
					status, answer := f.request(t, client, "", http.MethodPost, f.host.URL+"/api/teams/"+child+"/members/sync", fmt.Sprintf(`{"members":[%q]}`, user))
					return status == http.StatusOK, fmt.Sprintf("%d %s", status, answer)
				}},
				{"team tool", func(client *http.Client, user string) (bool, string) {
					return f.tool(t, token, map[string]any{"id": child, "members": []string{user}})
				}},
			}
			for _, route := range routes {
				done, answer := route.join(client, user.ID)
				roles := []string{f.role(t, child, user.ID)}
				for _, id := range parents {
					roles = append(roles, f.role(t, id, user.ID))
				}
				reads := f.reads(t, client, issue)
				slices.Reverse(parents)
				f.leave(t, user.ID, append([]string{child}, parents...)...)
				slices.Reverse(parents)
				if test.closed < 0 {
					// Outsiders do not reach the two routes that edit a list of members.
					if through := route.name == "PUT workspace team member" || route.name == "team tool"; done != through || slices.Contains(roles, "") == through {
						t.Errorf("%s: joined=%t, child and parents %q: %.200s", route.name, done, roles, answer)
					}
					continue
				}
				if done || slices.ContainsFunc(roles, func(role string) bool { return role != "" }) || reads {
					t.Errorf("%s: joined=%t, child and parents %q, the closed parent's issue readable=%t: %.200s", route.name, done, roles, reads, answer)
				}
			}
		})
	}
}

// addingRoutes are the ways to put a person into a team.
func (f teamRulesFixture) addingRoutes(client *http.Client, token, team string) []struct {
	name string
	add  func(t *testing.T, user string) (bool, string)
} {
	send := func(method, address, body string) func(t *testing.T, user string) (bool, string) {
		return func(t *testing.T, user string) (bool, string) {
			status, answer := f.request(t, client, "", method, address, fmt.Sprintf(body, user))
			return status < 300 && !strings.Contains(answer, `"reason":"not_allowed"`), fmt.Sprintf("%d %s", status, answer)
		}
	}
	return []struct {
		name string
		add  func(t *testing.T, user string) (bool, string)
	}{
		{"PUT workspace team member", func(t *testing.T, user string) (bool, string) {
			return send(http.MethodPut, f.teams()+"/"+team+"/members/"+user, `{"member":true,"role":"member","for":%q}`)(t, user)
		}},
		{"PUT team member", func(t *testing.T, user string) (bool, string) {
			return send(http.MethodPut, f.host.URL+"/api/teams/"+team+"/members/"+user, `{"role":"member","for":%q}`)(t, user)
		}},
		{"POST member list", send(http.MethodPost, f.host.URL+"/api/teams/"+team+"/members/sync", `{"members":[%q]}`)},
		{"team tool", func(t *testing.T, user string) (bool, string) {
			return f.tool(t, token, map[string]any{"id": team, "members": []string{user}})
		}},
	}
}

// Whoever adds a person to a team must be able to add them to each parent team
// that person is not in yet.
func TestAddingToTeamNeedsItsParents(t *testing.T) {
	withTeamRules(t, addingToTeamNeedsItsParents)
}

func addingToTeamNeedsItsParents(t *testing.T, f teamRulesFixture) {
	client, user := f.person(t)
	other, target := f.person(t)
	_, third := f.person(t)
	token := f.token(t, client)
	f.patch(t, "/api/workspace/preferences", map[string]any{"invitePermission": "members"})
	put := func(t *testing.T, team, person, role string) {
		t.Helper()
		authRequest[any](t, f.admin, http.MethodPut, f.teams()+"/"+team+"/members/"+person, map[string]any{"member": true, "role": role}, "", http.StatusNoContent)
	}
	invite := func(t *testing.T, role, team string) (int, string) {
		return f.request(t, client, "", http.MethodPost, f.host.URL+"/api/workspaces/"+f.key+"/invitations", fmt.Sprintf(`{"emails":[%q],"role":%q,"teamIds":[%q]}`, idgen.New("new-")+"@example.test", role, team))
	}
	for _, test := range []struct {
		name     string
		settings map[string]any
		role     string
		allowed  bool
		words    string
	}{
		{"owners add people to a private parent", map[string]any{"access": "private", "memberPermission": "owners"}, "owner", false, "Team owner access required"},
		{"owners add people to an open parent", map[string]any{"memberPermission": "owners"}, "member", false, "Team owner access required"},
		{"members add people to a private parent", map[string]any{"access": "private", "memberPermission": "allMembers"}, "member", true, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			parent := f.team(t, f.admin, "", test.settings)
			issue := f.issue(t, parent)
			child := f.team(t, f.admin, parent, map[string]any{"access": "public", "membershipRestriction": "open", "memberPermission": "allMembers"})
			put(t, child, user.ID, test.role)
			for _, route := range f.addingRoutes(client, token, child) {
				done, answer := route.add(t, target.ID)
				roles := []string{f.role(t, child, target.ID), f.role(t, parent, target.ID)}
				if reads := test.settings["access"] == "private" && f.reads(t, other, issue); done != test.allowed || reads && !test.allowed || slices.Contains(roles, "") == test.allowed || !test.allowed && slices.Contains(roles, "member") {
					t.Errorf("%s: added=%t, child and parent %q, the parent's issue readable=%t: %.300s", route.name, done, roles, reads, answer)
				}
				if !test.allowed && route.name != "POST member list" && !strings.Contains(answer, test.words) {
					t.Errorf("%s: refused with %.300s", route.name, answer)
				}
				f.leave(t, target.ID, child, parent)
			}
			status, answer := invite(t, "member", child)
			if (status == http.StatusCreated) != test.allowed || !test.allowed && status != http.StatusForbidden {
				t.Errorf("invitation: status %d: %.200s", status, answer)
			}
			// A guest joins the named team only.
			if status, answer = invite(t, "guest", child); status != http.StatusCreated {
				t.Errorf("invitation of a guest: status %d: %.200s", status, answer)
			}
			if test.allowed {
				return
			}
			// Someone who is in the parent team already is added as before, and
			// one refused person does not keep the others out of a list.
			put(t, parent, target.ID, "member")
			status, answer = f.request(t, client, "", http.MethodPost, f.host.URL+"/api/teams/"+child+"/members/sync", fmt.Sprintf(`{"members":[%q,%q]}`, target.ID, third.ID))
			if status != http.StatusOK || f.role(t, child, target.ID) != "member" || f.role(t, child, third.ID) != "" || f.role(t, parent, third.ID) != "" || !strings.Contains(answer, `"reason":"not_allowed"`) {
				t.Errorf("list of two: status %d, roles %q and %q: %.300s", status, f.role(t, child, target.ID), f.role(t, child, third.ID), answer)
			}
			f.leave(t, target.ID, child)
			done, answer := f.tool(t, token, map[string]any{"id": child, "members": []string{target.ID, third.ID}})
			if !done || f.role(t, child, target.ID) != "member" || f.role(t, child, third.ID) != "" || !strings.Contains(answer, "refused") {
				t.Errorf("tool with two people: added=%t, roles %q and %q: %.400s", done, f.role(t, child, target.ID), f.role(t, child, third.ID), answer)
			}
			if test.role == "owner" {
				f.refusalBesideOtherChanges(t, token, child, user.ID, third.ID, test.words)
			}
			// Administrators add everyone.
			put(t, child, third.ID, "member")
			if f.role(t, parent, third.ID) != "member" {
				t.Error("a person added by an administrator is not in the parent team")
			}
			f.leave(t, third.ID, child, parent)
			f.leave(t, target.ID, child, parent)
		})
	}
}

// refusalBesideOtherChanges: save_team reports a refused person in its receipt
// when the call asked for more, does the rest, and leaves the owners alone
// whose successor was refused.
func (f teamRulesFixture) refusalBesideOtherChanges(t *testing.T, token, team, owner, refused, words string) {
	t.Helper()
	if done, answer := f.tool(t, token, map[string]any{"id": team, "members": []string{refused}}); done || !strings.Contains(answer, words) {
		t.Errorf("only a refused person: succeeded=%t: %.300s", done, answer)
	}
	if done, answer := f.tool(t, token, map[string]any{"id": team, "owners": []string{refused}, "removeOwners": []string{owner}}); done || !strings.Contains(answer, words) || f.role(t, team, owner) != "owner" {
		t.Errorf("hand-over to a refused person: succeeded=%t, the owner is %q: %.300s", done, f.role(t, team, owner), answer)
	}
	label := idgen.New("beside-")
	done, answer := f.tool(t, token, map[string]any{
		"id": team, "description": "Stored beside a refusal", "owners": []string{refused}, "removeOwners": []string{owner},
		"labels": []map[string]any{{"name": label}},
	})
	for _, part := range []string{"unresolved", words, "because a new owner was refused", label} {
		if !strings.Contains(answer, part) {
			t.Errorf("the receipt does not name %q: %.600s", part, answer)
		}
	}
	if stored := f.bootstrap(t).TeamSettings[team].Description; !done || stored != "Stored beside a refusal" || f.role(t, team, refused) != "" || f.role(t, team, owner) != "owner" {
		t.Errorf("a refusal beside other changes: succeeded=%t, description %q, roles %q and %q: %.300s", done, stored, f.role(t, team, refused), f.role(t, team, owner), answer)
	}
}

// A role change adds nobody to the team, so the parent teams cannot refuse it.
// The person comes into a parent team only where the caller may add people.
func TestChangingTeamRoleBelowClosedParent(t *testing.T) {
	withTeamRules(t, changingTeamRoleBelowClosedParent)
}

func changingTeamRoleBelowClosedParent(t *testing.T, f teamRulesFixture) {
	client, user := f.person(t)
	token := f.token(t, client)
	put := func(t *testing.T, team, person, role string) {
		t.Helper()
		authRequest[any](t, f.admin, http.MethodPut, f.teams()+"/"+team+"/members/"+person, map[string]any{"member": true, "role": role}, "", http.StatusNoContent)
	}
	_, subject := f.person(t)
	for _, open := range []bool{false, true} {
		t.Run(fmt.Sprintf("caller may add people to the parent: %t", open), func(t *testing.T) {
			upper := f.team(t, f.admin, "", map[string]any{"access": "private", "memberPermission": "owners"})
			settings := map[string]any{"memberPermission": "owners"}
			if open {
				settings["memberPermission"] = "allMembers"
			}
			parent := f.team(t, f.admin, upper, settings)
			child := f.team(t, f.admin, parent, map[string]any{"memberPermission": "allMembers"})
			put(t, child, user.ID, "owner")
			f.seedChildMembership(t, child, subject.ID, "member")
			if f.role(t, child, subject.ID) != "member" || f.role(t, parent, subject.ID) != "" {
				t.Fatalf("roles before: %q and %q", f.role(t, child, subject.ID), f.role(t, parent, subject.ID))
			}
			inParent := map[bool]string{true: "member"}[open]
			check := func(way, role string, ok bool, answer string) {
				t.Helper()
				if !ok || f.role(t, child, subject.ID) != role || f.role(t, parent, subject.ID) != inParent || f.role(t, upper, subject.ID) != "" {
					t.Errorf("%s: ok=%t, child %q, parent %q, upper %q: %.300s", way, ok, f.role(t, child, subject.ID), f.role(t, parent, subject.ID), f.role(t, upper, subject.ID), answer)
				}
			}
			status, answer := f.request(t, client, "", http.MethodPut, f.teams()+"/"+child+"/members/"+subject.ID, `{"member":true,"role":"owner"}`)
			check("PUT workspace team member", "owner", status == http.StatusNoContent, fmt.Sprint(status, answer))
			status, answer = f.request(t, client, "", http.MethodPut, f.host.URL+"/api/teams/"+child+"/members/"+subject.ID, `{"role":"member"}`)
			check("PUT team member", "member", status == http.StatusOK, fmt.Sprint(status, answer))
			done, answer := f.tool(t, token, map[string]any{"id": child, "owners": []string{subject.ID}})
			check("team tool", "owner", done && !strings.Contains(answer, "refused"), answer)
			done, answer = f.tool(t, token, map[string]any{"id": child, "removeOwners": []string{subject.ID}})
			check("team tool takes the owner role away", "member", done, answer)
			status, answer = f.request(t, client, "", http.MethodPost, f.host.URL+"/api/teams/"+child+"/members/sync", fmt.Sprintf(`{"members":[%q,%q]}`, user.ID, subject.ID))
			check("POST member list", "member", status == http.StatusOK && !strings.Contains(answer, "not_allowed"), fmt.Sprint(status, answer))
		})
	}
}

// A key limited to teams adds and joins only where it covers every team that
// gains the member.
func TestTeamMembershipKeyCoversParents(t *testing.T) {
	withTeamRules(t, teamMembershipKeyCoversParents)
}

func teamMembershipKeyCoversParents(t *testing.T, f teamRulesFixture) {
	owner, user := f.person(t)
	joiner, joining := f.person(t)
	parent := f.team(t, owner, "", nil)
	child := f.below(t, owner, parent)
	for _, test := range []struct {
		name    string
		client  *http.Client
		teams   []string
		allowed bool
	}{
		{"team only", owner, []string{child}, false},
		{"team and parent", owner, []string{child, parent}, true},
		{"joining, team only", joiner, []string{child}, false},
		{"joining, team and parent", joiner, []string{child, parent}, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			status, answer := f.request(t, http.DefaultClient, f.token(t, test.client, test.teams...), http.MethodPut, f.teams()+"/"+child+"/members/"+joining.ID, `{"member":true,"role":"member"}`)
			roles := []string{f.role(t, child, joining.ID), f.role(t, parent, joining.ID)}
			if (status == http.StatusNoContent) != test.allowed || slices.Contains(roles, "") == test.allowed || !test.allowed && status != http.StatusForbidden {
				t.Errorf("status %d, child and parent %q: %.200s", status, roles, answer)
			}
			f.leave(t, joining.ID, child, parent)
		})
	}
	// Nothing changes above the team for someone who is there already.
	if status, answer := f.request(t, http.DefaultClient, f.token(t, owner, child), http.MethodPut, f.teams()+"/"+child+"/members/"+user.ID, `{"member":true,"role":"owner"}`); status != http.StatusNoContent {
		t.Errorf("a member again: status %d: %.200s", status, answer)
	}
}

// An application adds people for a person where that person may add them, and
// only to teams that it works in itself.
func TestApplicationAddsToTeamForPerson(t *testing.T) {
	withTeamRules(t, applicationAddsToTeamForPerson)
}

func applicationAddsToTeamForPerson(t *testing.T, f teamRulesFixture) {
	owner, ownerUser := f.person(t)
	_, member := f.person(t)
	_, target := f.person(t)
	parent := f.team(t, owner, "", map[string]any{"memberPermission": "owners"})
	child := f.below(t, owner, parent)
	f.patch(t, "/api/teams/"+child+"/settings", map[string]any{"memberPermission": "allMembers"})
	authRequest[any](t, f.admin, http.MethodPut, f.teams()+"/"+child+"/members/"+member.ID, map[string]any{"member": true, "role": "member"}, "", http.StatusNoContent)
	_, joiner := f.person(t)
	application := func(allPublic bool, teams ...string) domain.User {
		t.Helper()
		ctx := workspaceFixtureContext(t.Context())
		installed, err := f.repository.InstallApplication(ctx, f.key, domain.ApplicationInstallation{ClientID: idgen.New("rules-app-"), Name: "Rules app", Active: true, InstalledBy: f.data.Viewer.ID, TeamIDs: teams, AllPublicTeams: allPublic, Scopes: []string{"read", "write"}}, "")
		if err != nil {
			t.Fatal(err)
		}
		f.resources.appUsers = append(f.resources.appUsers, struct{ workspace, id string }{f.key, installed.UserID})
		readCtx, finish := beginMetadataOutputReads(t.Context())
		defer finish()
		user, err := f.repository.UserByID(readCtx, installed.UserID)
		if err != nil {
			t.Fatal(err)
		}
		return user
	}
	add := func(t *testing.T, application domain.User, person, team, added string) (any, error) {
		actor := mcpActor{WorkspaceKey: f.key, User: application, APIKey: domain.APIKey{Scopes: []string{"read", "write"}}, AuthorizationUserID: person}
		ctx := context.WithValue(t.Context(), authUserContextKey{}, actor.User)
		ctx = context.WithValue(ctx, workspaceKeyContextKey{}, actor.WorkspaceKey)
		return f.service.callFlowTool(store.ContextWithActor(ctx, actor.User), actor, "save_team", map[string]any{"id": team, "members": []any{added}})
	}
	both, childOnly := application(false, child, parent), application(false, child)
	for _, test := range []struct {
		name        string
		application domain.User
		person      string
		added       string
		allowed     bool
	}{
		{"for an administrator", both, f.data.Viewer.ID, target.ID, true},
		{"for the owner of the parent", both, ownerUser.ID, target.ID, true},
		{"joining its person", both, joiner.ID, joiner.ID, true},
		{"for a member who may not add people to the parent", both, member.ID, target.ID, false},
		{"outside the parent, for an administrator", childOnly, f.data.Viewer.ID, target.ID, false},
		{"outside the parent, joining its person", childOnly, joiner.ID, joiner.ID, false},
		{"for nobody", both, "", target.ID, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := add(t, test.application, test.person, child, test.added)
			want := map[bool]string{true: "member"}[test.allowed]
			if roles := []string{f.role(t, child, test.added), f.role(t, parent, test.added)}; roles[0] != want || roles[1] != want {
				t.Errorf("child and parent %q, want %q: %v", roles, want, err)
			}
			f.leave(t, test.added, child, parent)
		})
	}
	// The application was loaded before the parent team exists, and works in all
	// public teams.
	t.Run("a parent team changes after the installation", func(t *testing.T) {
		own := f.team(t, f.admin, "", map[string]any{"memberPermission": "allMembers"})
		public := application(true, own)
		const name = "Created after the installation"
		later := authRequest[domain.Team](t, f.admin, http.MethodPost, f.teams(), map[string]any{"name": name, "key": "LTR"}, "", http.StatusCreated).ID
		f.patch(t, "/api/teams/"+own+"/settings", map[string]any{"parentTeamId": later})
		_, err := add(t, public, f.data.Viewer.ID, own, target.ID)
		if roles := []string{f.role(t, own, target.ID), f.role(t, later, target.ID)}; !slices.Equal(roles, []string{"member", "member"}) {
			t.Errorf("below a new public team: team and parent %q: %v", roles, err)
		}
		f.leave(t, target.ID, own, later)
		f.patch(t, "/api/teams/"+later+"/settings", map[string]any{"access": "private"})
		result, err := add(t, public, f.data.Viewer.ID, own, target.ID)
		if roles := []string{f.role(t, own, target.ID), f.role(t, later, target.ID)}; !slices.Equal(roles, []string{"", ""}) {
			t.Errorf("below a team that became private: team and parent %q", roles)
		}
		answer, _ := json.Marshal(result)
		if text := fmt.Sprint(string(answer), err); !strings.Contains(text, teamOutsideCredential.Error()) || strings.Contains(text, name) {
			t.Errorf("below a team that became private: %.500s", text)
		}
	})
}

// An invitation that names a team the inviter is not shown, or that is outside
// their key, answers as for a team that does not exist.
func TestInvitationToTeamNotShown(t *testing.T) {
	withTeamRules(t, func(t *testing.T, f teamRulesFixture) {
		client, _ := f.person(t)
		f.patch(t, "/api/workspace/preferences", map[string]any{"invitePermission": "members"})
		closed := f.team(t, f.admin, "", map[string]any{"memberPermission": "owners"})
		invite := func(client *http.Client, token, role string, teams ...string) string {
			raw, err := json.Marshal(map[string]any{"emails": []string{idgen.New("new-") + "@example.test"}, "role": role, "teamIds": teams})
			if err != nil {
				t.Fatal(err)
			}
			status, answer := f.request(t, client, token, http.MethodPost, f.host.URL+"/api/workspaces/"+f.key+"/invitations", string(raw))
			if status < 300 {
				answer = ""
			}
			return fmt.Sprintf("%d %s", status, refusalText(answer))
		}
		limited := f.token(t, f.admin, f.public)
		for _, role := range []string{"member", "guest"} {
			missing := invite(client, "", role, "tm-missing")
			if got := invite(client, "", role, f.private); got != missing || strings.HasPrefix(got, "2") {
				t.Errorf("%s, private team: %s, missing team: %s", role, got, missing)
			}
			if got := invite(client, "", role, f.public, f.private); got != missing {
				t.Errorf("%s, a private team among others: %s, missing team: %s", role, got, missing)
			}
			if got := invite(client, "", role, closed); !strings.HasPrefix(got, "403 You can't add people to Rules ") {
				t.Errorf("%s, a team that is shown: %s", role, got)
			}
			missing = invite(http.DefaultClient, limited, role, "tm-missing")
			if got := invite(http.DefaultClient, limited, role, f.private); got != missing || strings.HasPrefix(got, "2") {
				t.Errorf("%s, team outside the key: %s, missing team: %s", role, got, missing)
			}
			if got := invite(http.DefaultClient, limited, role, f.public); !strings.HasPrefix(got, "201 ") {
				t.Errorf("%s, team of the key: %s", role, got)
			}
		}
	})
}

// Joining, adding, moving and closing teams at once ends each request with its
// normal answer, and nobody in a team that they could not come into. A request
// whose own access is read while memberships change can answer 503; an addition
// may do so only before its transaction began.
func TestTeamMembershipsWhileTeamsChange(t *testing.T) {
	f := newTeamRulesFixture(t)
	var began sync.Map
	var hosts [2]string
	for i, service := range f.peers.servers {
		handler := newTestHandler(t, service)
		host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			handler.ServeHTTP(w, r.WithContext(store.WithTeamMembershipWriteHookForTesting(r.Context(), func() {
				began.Store(r.URL.RawQuery, true)
			})))
		}))
		t.Cleanup(host.Close)
		hosts[i] = host.URL
	}
	joiner, joining := f.person(t)
	owner, ownerUser := f.person(t)
	_, subject := f.person(t)
	_, settled := f.person(t)
	put := func(team, person, role string) {
		t.Helper()
		authRequest[any](t, f.admin, http.MethodPut, f.teams()+"/"+team+"/members/"+person, map[string]any{"member": true, "role": role}, "", http.StatusNoContent)
	}
	// Only its owners bring people into the upper team; the mover owns the team
	// below it.
	upper := f.team(t, f.admin, "", map[string]any{"membershipRestriction": "owners", "memberPermission": "owners"})
	parent, moved := f.team(t, f.admin, upper, nil), f.team(t, owner, "", nil)
	put(parent, ownerUser.ID, "owner")
	put(parent, settled.ID, "member")
	closing := f.team(t, f.admin, "", nil)
	child := f.team(t, f.admin, closing, nil)
	member := func(team, person string) string {
		return "/api/workspaces/" + f.key + "/teams/" + team + "/members/" + person
	}
	settings := func(team string) string { return "/api/teams/" + team + "/settings" }
	answers := map[string]map[int]int{}
	for round := range 20 {
		// Start each round without the parent so the role change can add it.
		f.seedChildMembership(t, child, subject.ID, "member")
		requests := []struct {
			name, method, path, body string
			client                   *http.Client
		}{
			{"join moved", http.MethodPut, member(moved, joining.ID), `{"member":true,"role":"member"}`, joiner},
			{"move", http.MethodPatch, settings(moved), fmt.Sprintf(`{"parentTeamId":%q}`, parent), owner},
			{"add", http.MethodPut, member(moved, settled.ID), `{"member":true,"role":"member"}`, owner},
			{"join child", http.MethodPut, member(child, joining.ID), `{"member":true,"role":"member"}`, joiner},
			{"change role", http.MethodPut, member(child, subject.ID), `{"member":true,"role":"owner"}`, f.admin},
			{"close", http.MethodPatch, settings(closing), `{"membershipRestriction":"owners"}`, f.admin},
		}
		statuses, texts := make([]int, len(requests)), make([]string, len(requests))
		start := make(chan struct{})
		var wait sync.WaitGroup
		for i, request := range requests {
			base := hosts[(i+round)%2]
			wait.Go(func() {
				<-start
				statuses[i], texts[i] = f.request(t, request.client, "", request.method, fmt.Sprintf("%s%s?race=%d-%d", base, request.path, round, i), request.body)
			})
		}
		close(start)
		wait.Wait()
		for i, request := range requests {
			if answers[request.name] == nil {
				answers[request.name] = map[int]int{}
			}
			answers[request.name][statuses[i]]++
			status := statuses[i]
			if _, ran := began.Load(fmt.Sprintf("race=%d-%d", round, i)); status == http.StatusServiceUnavailable && request.method == http.MethodPut && !ran {
				continue
			}
			if status >= 300 && status != http.StatusForbidden && status != http.StatusConflict {
				t.Errorf("round %d, %s: status %d: %.300s", round, request.name, status, texts[i])
			}
		}
		if role := f.role(t, upper, joining.ID); role != "" {
			t.Errorf("round %d: the person is %q of the upper team; join %d, move %d", round, role, statuses[0], statuses[1])
		}
		if role := f.role(t, moved, settled.ID); (role == "member") != (statuses[2] < 300) {
			t.Errorf("round %d: adding answers %d, the person is %q of the team", round, statuses[2], role)
		}
		want := map[bool]string{true: "member"}[statuses[3] < 300]
		if roles := []string{f.role(t, child, joining.ID), f.role(t, closing, joining.ID)}; roles[0] != want || roles[1] != want {
			t.Errorf("round %d: joining answers %d, child and closing team %q", round, statuses[3], roles)
		}
		for _, change := range []struct {
			client *http.Client
			team   string
			body   map[string]any
		}{{owner, moved, map[string]any{"parentTeamId": ""}}, {f.admin, closing, map[string]any{"membershipRestriction": "open"}}} {
			authRequest[any](t, change.client, http.MethodPatch, f.host.URL+settings(change.team), change.body, f.key, http.StatusOK)
		}
		f.leave(t, joining.ID, moved, parent, child, closing)
		f.leave(t, settled.ID, moved)
		f.leave(t, subject.ID, child, closing)
	}
	t.Logf("answers: %v", answers)
}

// A parent team that closes, or that comes to stand below a closed one, while
// a person joins decides about that person as well.
func TestJoiningTeamWhileItsParentsChange(t *testing.T) {
	f := newTeamRulesFixture(t)
	client, user := f.person(t)
	token := f.token(t, client)
	var hook func()
	handler := newTestHandler(t, f.peers.servers[0])
	host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler.ServeHTTP(w, r.WithContext(store.WithTeamMembershipWriteHookForTesting(r.Context(), func() { hook() })))
	}))
	defer host.Close()
	settings := func(team, body string) (int, string) {
		return f.request(t, f.admin, "", http.MethodPatch, f.peers.second.URL+"/api/teams/"+team+"/settings", body)
	}
	for _, test := range []struct {
		name   string
		change func(child, parent, closed string) (int, string)
	}{
		{"the parent closes", func(_, parent, _ string) (int, string) {
			return settings(parent, `{"membershipRestriction":"owners"}`)
		}},
		{"the parent moves below a closed team", func(_, parent, closed string) (int, string) {
			return settings(parent, fmt.Sprintf(`{"parentTeamId":%q}`, closed))
		}},
		{"the team moves below a closed team", func(child, _, closed string) (int, string) {
			return settings(child, fmt.Sprintf(`{"parentTeamId":%q}`, closed))
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			closed := f.team(t, f.admin, "", map[string]any{"membershipRestriction": "owners"})
			parent := f.team(t, f.admin, "", nil)
			child := f.team(t, f.admin, parent, nil)
			var once sync.Once
			changed, first := make(chan string, 1), false
			hook = func() {
				once.Do(func() {
					done := make(chan struct{})
					go func() {
						defer close(done)
						status, answer := test.change(child, parent, closed)
						if status != http.StatusOK {
							changed <- fmt.Sprintf("%d %.200s", status, answer)
							return
						}
						changed <- ""
					}()
					// The change may have to wait for the rows this transaction
					// holds; then the join goes on and one of both runs again.
					select {
					case <-done:
						first = true
					case <-time.After(2 * time.Second):
					}
				})
			}
			status, answer := f.request(t, http.DefaultClient, token, http.MethodPut, host.URL+"/api/workspaces/"+f.key+"/teams/"+child+"/members/"+user.ID, `{"member":true,"role":"member"}`)
			if failed := <-changed; failed != "" {
				t.Fatalf("the change of the parent teams failed: %s", failed)
			}
			roles := []string{f.role(t, child, user.ID), f.role(t, parent, user.ID), f.role(t, closed, user.ID)}
			t.Logf("changed first=%t, join %d, child, parent and closed team %q", first, status, roles)
			switch {
			case status == http.StatusForbidden && !slices.ContainsFunc(roles, func(role string) bool { return role != "" }):
			case status == http.StatusNoContent && !first && roles[0] == "member":
				// The join came first: the change then moved its members as always.
			default:
				t.Errorf("changed first=%t, join %d %.200s, child, parent and closed team %q", first, status, answer, roles)
			}
		})
	}
}

// A parent team that moves below another one while a team is created there
// takes the creator along only where the credential may add them.
func TestCreatingTeamWhileItsParentMoves(t *testing.T) {
	f := newTeamRulesFixture(t)
	owner, _ := f.person(t)
	upper, parent, admin := f.team(t, owner, "", nil), f.team(t, owner, "", nil), f.data.Viewer.ID
	token := f.token(t, f.admin, parent)
	var once sync.Once
	var host *httptest.Server
	moved := make(chan string, 1)
	hook := func() {
		once.Do(func() {
			done := make(chan struct{})
			go func() {
				defer close(done)
				status, answer := f.request(t, owner, "", http.MethodPatch, host.URL+"/api/teams/"+parent+"/settings", fmt.Sprintf(`{"parentTeamId":%q}`, upper))
				moved <- fmt.Sprintf("%d %.200s", status, answer)
			}()
			select {
			case <-done:
			case <-time.After(2 * time.Second):
			}
		})
	}
	handler := newTestHandler(t, f.peers.servers[0])
	host = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler.ServeHTTP(w, r.WithContext(store.WithTeamMembershipWriteHookForTesting(r.Context(), hook)))
	}))
	defer host.Close()
	status, answer := f.request(t, http.DefaultClient, token, http.MethodPost, host.URL+"/api/workspaces/"+f.key+"/teams", fmt.Sprintf(`{"name":"While it moves","key":"WMV","parentTeamId":%q}`, parent))
	var team domain.Team
	if err := json.Unmarshal([]byte(answer), &team); err != nil || status != http.StatusCreated {
		t.Fatalf("creating: status %d: %.200s", status, answer)
	}
	if answer := <-moved; !strings.HasPrefix(answer, "200 ") {
		t.Fatalf("moving the parent team: %s", answer)
	}
	if roles := []string{f.role(t, team.ID, admin), f.role(t, parent, admin), f.role(t, upper, admin)}; !slices.Equal(roles, []string{"owner", "member", ""}) {
		t.Errorf("the creator is %q of the new team, its parent and the team above", roles)
	}
}

// An addition waits for the workspace membership of whoever asks before it takes
// the rows of the team, as a team settings write of the same person does.
func TestAddingLocksWhoeverAsksFirst(t *testing.T) {
	f := newTeamRulesFixture(t)
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	if config.Driver == "sqlite" {
		t.Skip("SQLite has no row locks")
	}
	db := rtSQL(t, config)
	defer db.Close()
	owner, asking := f.person(t)
	_, added := f.person(t)
	team := f.team(t, owner, "", nil)
	var runs atomic.Int32
	handler := newTestHandler(t, f.peers.servers[0])
	host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler.ServeHTTP(w, r.WithContext(store.WithTeamMembershipWriteHookForTesting(r.Context(), func() { runs.Add(1) })))
	}))
	defer host.Close()

	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	workspace := f.data.Workspace.ID
	if _, err := tx.ExecContext(t.Context(), fmt.Sprintf(`SELECT role FROM workspace_memberships WHERE workspace_id='%s' AND user_id='%s' FOR UPDATE`, workspace, asking.ID)); err != nil {
		t.Fatal(err)
	}
	answered := make(chan string, 1)
	go func() {
		status, answer := f.request(t, owner, "", http.MethodPut, host.URL+"/api/workspaces/"+f.key+"/teams/"+team+"/members/"+added.ID, `{"member":true,"role":"member"}`)
		answered <- fmt.Sprintf("%d %.200s", status, answer)
	}()
	select {
	case answer := <-answered:
		t.Fatalf("the addition did not wait for the asking person: %s", answer)
	case <-time.After(time.Second):
	}
	if _, err := tx.ExecContext(t.Context(), fmt.Sprintf(`SELECT role FROM team_memberships WHERE workspace_id='%s' AND team_id='%s' FOR UPDATE NOWAIT`, workspace, team)); err != nil {
		t.Errorf("the addition holds the rows of the team while it waits: %v", err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if answer := <-answered; !strings.HasPrefix(answer, "204 ") || runs.Load() != 1 {
		t.Errorf("adding answers %s after %d runs", answer, runs.Load())
	}
}

// The end of a person's membership takes all its rows, the workspace first,
// before it changes one: a change moves the workspace's access epoch, for which
// the holder of a missing row may be waiting.
func TestEndingMembershipLocksItsRowsFirst(t *testing.T) {
	f := newTeamRulesFixture(t)
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	if config.Driver == "sqlite" {
		t.Skip("SQLite has no row locks")
	}
	db := rtSQL(t, config)
	defer db.Close()
	repo, workspace := f.peers.stores[0], f.data.Workspace.ID
	second := f.team(t, f.admin, "", nil)
	last := max(f.public, second)
	member := func(t *testing.T) string {
		_, user := f.person(t, f.public, second)
		return user.ID
	}
	workspaceRow := func(user string) string {
		return fmt.Sprintf(`SELECT role FROM workspace_memberships WHERE workspace_id='%s' AND user_id='%s' FOR UPDATE`, workspace, user)
	}
	teamRows := func(user string) string {
		return fmt.Sprintf(`SELECT role FROM team_memberships WHERE workspace_id='%s' AND team_id='%s' AND user_id='%s' FOR UPDATE`, workspace, last, user)
	}
	remove := func(user string) error {
		_, err := repo.RemoveMemberWithChanges(context.Background(), workspace, user)
		return err
	}
	erase := func(user string) error {
		return repo.ErasePersonFromWorkspace(context.Background(), f.key, user)
	}
	for _, test := range []struct {
		name   string
		member func(t *testing.T) string
		held   func(user string) string
		free   func(user string) string
		end    func(user string) error
	}{
		{"removal waits for the workspace membership", member, workspaceRow, teamRows, remove},
		{"removal waits for a team membership", member, teamRows, nil, remove},
		{"erasure waits for the workspace membership", member, workspaceRow, teamRows, erase},
		{"erasure waits for a team membership", member, teamRows, nil, erase},
		{"directory deletion waits for the workspace membership", func(t *testing.T) string {
			name := idgen.New("directory-")
			user, err := repo.CreateSCIMUser(t.Context(), workspace, store.SCIMUserInput{ExternalID: name, UserName: name + "@example.test", Role: "member", Active: true})
			if err != nil {
				t.Fatal(err)
			}
			return user.User.ID
		}, workspaceRow, nil, func(user string) error {
			_, err := repo.DeprovisionSCIMUser(context.Background(), workspace, user)
			return err
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			user := test.member(t)
			tx, err := db.BeginTx(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			var role string
			if err := tx.QueryRowContext(t.Context(), test.held(user)).Scan(&role); err != nil {
				t.Fatal(err)
			}
			ended := make(chan error, 1)
			go func() { ended <- test.end(user) }()
			select {
			case err := <-ended:
				t.Fatalf("it did not wait: %v", err)
			case <-time.After(time.Second):
			}
			if test.free != nil {
				if err := tx.QueryRowContext(t.Context(), test.free(user)+" NOWAIT").Scan(&role); err != nil {
					t.Errorf("it holds a team membership while it waits: %v", err)
				}
			}
			var epoch int64
			if err := tx.QueryRowContext(t.Context(), fmt.Sprintf(`SELECT epoch FROM workspace_authz_epochs WHERE workspace_id='%s' FOR UPDATE NOWAIT`, workspace)).Scan(&epoch); err != nil {
				t.Errorf("it holds the access epoch while it waits: %v", err)
			}
			if err := tx.Rollback(); err != nil {
				t.Fatal(err)
			}
			if err := <-ended; err != nil {
				t.Errorf("ending the membership: %v", err)
			}
		})
	}
}

func refusalText(body string) string {
	var answer struct{ Error any }
	if json.Unmarshal([]byte(body), &answer) != nil || answer.Error == nil {
		return body
	}
	return fmt.Sprint(answer.Error)
}

func TestTeamMembershipConcurrentAddAudit(t *testing.T) {
	for _, role := range []string{"member", "owner"} {
		t.Run(role, func(t *testing.T) { concurrentTeamAdd(t, role) })
	}
}

func concurrentTeamAdd(t *testing.T, role string) {
	f := newTeamRulesFixture(t)
	other, _ := resourceAccessScaleJoin(t, f.scalePlatformFixture, "Other administrator", idgen.New("rules-")+"@example.test", "admin")
	_, person := f.person(t)
	team := f.team(t, f.admin, "", nil)
	if err := f.peers.stores[0].DeleteTeamMemberships(t.Context(), f.data.Workspace.ID, team); err != nil {
		t.Fatal(err)
	}
	path := "/api/workspaces/" + f.key + "/teams/" + team + "/members/" + person.ID
	peerAdded := false
	add := func() {
		peerAdded = true
		if status, message := teamMembershipRequest(t, other, f.peers.second.URL+path, true, "member"); status != http.StatusNoContent {
			t.Fatalf("peer add: %d %s", status, message)
		}
	}
	var once sync.Once
	if platformDatabaseFixtureScaleDatabaseConfig(t).Driver == "sqlite" {
		once.Do(add)
	}
	// On row-locking databases let the peer commit after the first request
	// has read the empty team. The second writer must honor its requested role.
	ctx := store.WithTeamMembershipWriteHookForTesting(t.Context(), func() { once.Do(add) })
	req := httptest.NewRequestWithContext(ctx, http.MethodPut, f.host.URL+path, strings.NewReader(fmt.Sprintf(`{"member":true,"role":%q}`, role)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Workspace-Key", f.key)
	for _, cookie := range f.admin.Jar.Cookies(req.URL) {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	f.host.Config.Handler.ServeHTTP(rec, req)
	if !peerAdded || rec.Code != http.StatusNoContent || f.role(t, team, person.ID) != role {
		t.Fatalf("add: %d %.200s", rec.Code, rec.Body.String())
	}
	entries := authRequest[[]domain.AuditLogEntry](t, f.admin, http.MethodGet, f.peers.second.URL+"/api/workspace/audit-log?resourceType=team_member&resourceId="+person.ID, nil, f.key, http.StatusOK)
	added, changed := 0, 0
	for _, entry := range entries {
		if entry.Metadata["teamId"] != team {
			continue
		}
		if entry.Action == "role_changed" {
			requireAudit(t, entry, "role_changed", map[string]any{"roleBefore": "member", "roleAfter": "owner"})
			changed++
		} else {
			requireAudit(t, entry, "added", map[string]any{"roleAfter": "member"})
			added++
		}
	}
	wantChanges := 0
	if role == "owner" {
		wantChanges = 1
	}
	if added != 1 || changed != wantChanges {
		t.Fatalf("got %d additions and %d role changes, want one addition and %d role changes", added, changed, wantChanges)
	}
}

func TestInvitationResendChecks(t *testing.T) {
	f := newTeamRulesFixture(t)
	client, _ := f.person(t)
	f.patch(t, "/api/workspace/preferences", map[string]any{"invitePermission": "members", "guestsAllowed": true})
	url := f.host.URL + "/api/workspaces/" + f.key + "/invitations"
	create := func(role, team string) string {
		item := authRequest[[]domain.Invitation](t, f.admin, http.MethodPost, url, map[string]any{"role": role, "emails": []string{idgen.New("new-") + "@example.test"}, "teamIds": []string{team}}, "", http.StatusCreated)[0]
		return url + "/" + item.ID + "/resend"
	}
	private := create("member", f.private)
	limited := f.token(t, f.admin, f.public)
	refuse := func(client *http.Client, key, path, role, team string) {
		t.Helper()
		raw, _ := json.Marshal(map[string]any{"role": role, "emails": []string{"another@example.test"}, "teamIds": []string{team}})
		want, text := f.request(t, client, key, http.MethodPost, url, string(raw))
		got, answer := f.request(t, client, key, http.MethodPost, path, "")
		if want < 400 || want >= 500 || got != want || refusalText(text) != refusalText(answer) {
			t.Errorf("create %d %q, resend %d %q", want, refusalText(text), got, refusalText(answer))
		}
	}
	refuse(client, "", private, "member", f.private)
	refuse(http.DefaultClient, limited, private, "member", f.private)
	authRequest[domain.Invitation](t, f.admin, http.MethodPost, private, nil, "", http.StatusOK)
	guest, member := create("guest", f.public), create("member", f.public)
	f.patch(t, "/api/workspace/preferences", map[string]any{"guestsAllowed": false, "allowedDomains": []string{"other.test"}})
	refuse(f.admin, "", guest, "guest", f.public)
	refuse(f.admin, "", member, "member", f.public)
	f.patch(t, "/api/workspace/preferences", map[string]any{"guestsAllowed": true, "allowedDomains": []string{}})
	for _, path := range []string{guest, member} {
		authRequest[domain.Invitation](t, f.admin, http.MethodPost, path, nil, "", http.StatusOK)
	}
}

func TestInvitationPersonalKeyScope(t *testing.T) {
	f := newTeamRulesFixture(t)
	f.patch(t, "/api/workspace/preferences", map[string]any{"guestsAllowed": true})
	url := f.host.URL + "/api/workspaces/" + f.key + "/invitations"
	key := f.token(t, f.admin)
	send := func(method, path, body string) (int, string) {
		return f.request(t, http.DefaultClient, key, method, path, body)
	}
	want, message := send(http.MethodDelete, url+"/missing", "")
	if want != http.StatusUnauthorized {
		t.Fatalf("delete status %d", want)
	}
	for _, role := range []string{"admin", "owner", "member", "guest"} {
		input := map[string]any{"emails": []string{idgen.New("invite-") + "@example.test"}, "role": role, "teamIds": []string{f.public}}
		body, _ := json.Marshal(input)
		status, answer := send(http.MethodPost, url, string(body))
		var pending []domain.Invitation
		elevated := role == "admin" || role == "owner"
		if elevated {
			if status != want || refusalText(answer) != refusalText(message) {
				t.Errorf("create %s status %d", role, status)
			}
			pending = authRequest[[]domain.Invitation](t, f.admin, http.MethodPost, url, input, "", http.StatusCreated)
		} else if status != http.StatusCreated || json.Unmarshal([]byte(answer), &pending) != nil || len(pending) != 1 {
			t.Fatalf("create %s status %d", role, status)
		}
		path := url + "/" + pending[0].ID + "/resend"
		status, answer = send(http.MethodPost, path, "")
		if elevated {
			if status != want || refusalText(answer) != refusalText(message) {
				t.Errorf("resend %s status %d", role, status)
			}
			authRequest[domain.Invitation](t, f.admin, http.MethodPost, path, nil, "", http.StatusOK)
		} else if status != http.StatusOK {
			t.Errorf("resend %s status %d", role, status)
		}
	}
}

func TestTeamMemberAuditLargeDirectory(t *testing.T) {
	f := newTeamRulesFixture(t)
	parent := f.team(t, f.admin, "", nil)
	child := f.team(t, f.admin, parent, nil)
	_, browser := f.person(t)
	_, api := f.person(t)
	repo, workspaceID := f.repository, f.data.Workspace.ID
	repo.SeedAgentBudgetMembersForTesting(t, f.key, workspaceID, 4997)
	members, err := repo.ListMembers(t.Context(), workspaceID)
	if err != nil || len(members) != 5000 {
		t.Fatalf("members=%d err=%v", len(members), err)
	}
	if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), f.key, "test.directory", "", nil, func(data *domain.Bootstrap) error {
		data.Users = nil
		for _, member := range members {
			user := member.User
			user.DisplayName = "Stored name"
			data.Users = append(data.Users, user)
		}
		for len(data.Teams) < 500 {
			key := fmt.Sprintf("T%d", len(data.Teams))
			data.Teams = append(data.Teams, domain.Team{ID: "team_" + key, Name: key, Key: key})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for {
		more, err := repo.RepairRecordJournal(t.Context(), workspaceID)
		if err != nil {
			t.Fatal(err)
		}
		if !more {
			break
		}
	}
	view, err := repo.BoundedMetadataViewForWorkspacesForTesting(t.Context(), f.key)
	if err != nil {
		t.Fatal(err)
	}
	f.host = httptest.NewServer(newTestHandler(t, &server{store: view, uploadPath: t.TempDir()}))
	t.Cleanup(f.host.Close)
	check := func(t *testing.T, user, name, action string, teams ...string) {
		t.Helper()
		entries := authRequest[[]domain.AuditLogEntry](t, f.admin, http.MethodGet, f.host.URL+"/api/workspace/audit-log?resourceType=team_member&resourceId="+user, nil, f.key, http.StatusOK)
		for _, team := range teams {
			count := 0
			for _, entry := range entries {
				if entry.Action == action && entry.Metadata["teamId"] == team {
					count++
					requireAudit(t, entry, action, map[string]any{"userId": user, "userName": name})
					if entry.Metadata["teamName"] == nil || team == parent && entry.Metadata["inherited"] != true {
						t.Errorf("team metadata: %v", entry.Metadata)
					}
				}
			}
			if count != 1 {
				t.Errorf("%s %s %s: got %d audits", action, user, team, count)
			}
		}
	}
	authRequest[any](t, f.admin, http.MethodPut, f.teams()+"/"+f.public+"/members/"+browser.ID, map[string]any{"member": false, "role": "member"}, f.key, http.StatusNoContent)
	check(t, browser.ID, browser.DisplayName, "removed", f.public)
	base := f.host.URL + "/api/teams/"
	t.Run("delete", func(t *testing.T) {
		removal := authRequest[domain.TeamMemberRemoval](t, f.admin, http.MethodDelete, base+f.public+"/members/"+api.ID, nil, f.key, http.StatusOK)
		if len(removal.Removed) != 1 || removal.Removed[0].UserName != api.DisplayName || removal.Removed[0].TeamKey == "" {
			t.Errorf("removal: %+v", removal)
		}
		check(t, api.ID, api.DisplayName, "removed", f.public)
	})
	t.Run("sync", func(t *testing.T) {
		target := f.key + "-member4996"
		result := authRequest[domain.TeamMemberSyncResult](t, f.admin, http.MethodPost, base+child+"/members/sync", domain.TeamMemberSyncInput{Members: []string{target}}, f.key, http.StatusOK)
		if len(result.Added) != 2 || result.Added[0].UserName != "member4996" || result.Added[1].UserName != "member4996" {
			t.Errorf("sync: %+v", result)
		}
		check(t, target, "member4996", "added", parent, child)
	})
}

func TestTeamMemberAuditNameTimeout(t *testing.T) {
	f := newTeamRulesFixture(t)
	view, err := f.repository.BoundedMetadataViewForWorkspacesForTesting(t.Context(), f.key)
	if err != nil {
		t.Fatal(err)
	}
	service := &server{store: view}
	f.host = httptest.NewServer(newTestHandler(t, service))
	t.Cleanup(f.host.Close)
	id := idgen.New("usr_")
	changes := []domain.TeamMemberChange{{TeamID: f.public, UserID: id, Action: "removed"}}
	ctx := store.ContextWithActor(workspaceFixtureContext(t.Context()), f.data.Viewer)
	var delayed atomic.Bool
	ctx = store.WithSQLStatementObserver(ctx, func(query string) {
		if strings.Contains(query, "FROM workspace_memberships") && calledFrom(".memberDirectoryOverlay") && !delayed.Swap(true) {
			// Let the five-second directory deadline expire inside the lookup.
			time.Sleep(5100 * time.Millisecond)
		}
	})
	actor := teamMemberAuditActor{actor: f.data.Viewer, committedWorkspaceID: f.data.Workspace.ID}
	service.recordTeamMemberAudit(ctx, f.key, actor, "", changes, nil)
	entries := authRequest[[]domain.AuditLogEntry](t, f.admin, http.MethodGet, f.host.URL+"/api/workspace/audit-log?resourceType=team_member&resourceId="+id, nil, f.key, http.StatusOK)
	if !delayed.Load() || len(entries) != 1 || entries[0].Metadata["teamName"] != nil {
		t.Fatalf("delayed=%v, expected one ID-only audit, got %d entries", delayed.Load(), len(entries))
	}
	requireAudit(t, entries[0], "removed", map[string]any{"teamId": f.public, "userId": id})
}

func TestTeamMemberAuditWithoutNames(t *testing.T) {
	f := newTeamRulesFixture(t)
	view, err := f.repository.BoundedMetadataViewForWorkspacesForTesting(t.Context(), f.key)
	if err != nil {
		t.Fatal(err)
	}
	const id = "usr_large"
	if err := view.EditInstalledMetadataFixtureForTesting(t.Context(), f.key, []string{"users"}, func(data *domain.Bootstrap) {
		data.Users = append(data.Users, domain.User{ID: id, DisplayName: strings.Repeat("x", 3<<20)})
	}); err != nil {
		t.Fatal(err)
	}
	service := &server{store: view}
	f.host = httptest.NewServer(newTestHandler(t, service))
	t.Cleanup(f.host.Close)
	changes := []domain.TeamMemberChange{{TeamID: f.public, UserID: id, Action: "removed"}}
	ctx := store.ContextWithActor(workspaceFixtureContext(t.Context()), f.data.Viewer)
	service.recordTeamMemberAudit(ctx, f.key, teamMemberAuditActor{actor: f.data.Viewer}, "", changes, nil)
	entries := authRequest[[]domain.AuditLogEntry](t, f.admin, http.MethodGet, f.host.URL+"/api/workspace/audit-log?resourceType=team_member&resourceId="+id, nil, f.key, http.StatusOK)
	if len(entries) != 1 || entries[0].Metadata["userName"] != nil {
		t.Fatalf("expected one ID-only audit, got %d entries", len(entries))
	}
	requireAudit(t, entries[0], "removed", map[string]any{"teamId": f.public, "userId": id})
}

func TestTeamMemberAuditCancellation(t *testing.T) {
	for _, mode := range []string{"rollback", "put", "delete", "sync"} {
		t.Run(mode, func(t *testing.T) {
			withTeamRules(t, func(t *testing.T, f teamRulesFixture) {
				_, person := f.person(t)
				users := []string{person.ID}
				base := f.host.URL + "/api/teams/" + f.public + "/members/"
				method, path, body := http.MethodPut, f.teams()+"/"+f.public+"/members/"+person.ID, `{"member":false,"role":"member"}`
				switch mode {
				case "delete":
					method, path, body = http.MethodDelete, base+person.ID, ""
				case "sync":
					_, second := f.person(t)
					users = append(users, second.ID)
					method, path, body = http.MethodPost, base+"sync", `{"members":[],"removeOrigins":["invitation"]}`
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				var deletes atomic.Int32
				ctx = store.WithSQLStatementObserver(ctx, func(query string) {
					if strings.HasPrefix(query, "DELETE FROM team_memberships WHERE workspace_id=") {
						deletes.Add(1)
						if mode == "rollback" {
							cancel()
						}
					}
					// Workspace resolution starts cleanup after the removal commits.
					if int(deletes.Load()) == len(users) && query == "SELECT workspace_key FROM workspace_states WHERE workspace_id=?" {
						cancel()
					}
				})
				req := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("X-Workspace-Key", f.key)
				for _, cookie := range f.admin.Jar.Cookies(req.URL) {
					req.AddCookie(cookie)
				}
				rec := httptest.NewRecorder()
				logs := captureServerLogs(t)
				f.host.Config.Handler.ServeHTTP(rec, req)
				want := 1
				status := http.StatusInternalServerError
				if mode == "rollback" {
					want = 0
					status = http.StatusRequestTimeout
				}
				if ctx.Err() != context.Canceled || rec.Code != status {
					t.Fatalf("deletes=%d canceled=%v status=%d, want %d", deletes.Load(), ctx.Err(), rec.Code, status)
				}
				if mode == "rollback" {
					body := decodeErrorBody(t, rec)
					if body["error"] != "Request canceled" || body["type"] != "INVALID_INPUT" || body["code"] != "INVALID_INPUT" {
						t.Errorf("unexpected cancellation response: %s", rec.Body.String())
					}
				}
				if logged := strings.Contains(logs.String(), "internal error response"); logged != (status == http.StatusInternalServerError) {
					t.Errorf("status=%d logged internal error=%t", rec.Code, logged)
				}
				for _, id := range users {
					if removed := f.role(t, f.public, id) == ""; removed != (want == 1) {
						t.Fatalf("removed=%t for %s", removed, id)
					}
					entries := authRequest[[]domain.AuditLogEntry](t, f.admin, http.MethodGet, f.host.URL+"/api/workspace/audit-log?resourceType=team_member&resourceId="+id, nil, f.key, http.StatusOK)
					count := 0
					for _, entry := range entries {
						if entry.Action == "removed" && entry.Metadata["teamId"] == f.public {
							requireAudit(t, entry, "removed", map[string]any{"userId": id})
							count++
						}
					}
					if count != want {
						t.Errorf("removal audits for %s=%d want %d", id, count, want)
					}
				}
			})
		})
	}
}
