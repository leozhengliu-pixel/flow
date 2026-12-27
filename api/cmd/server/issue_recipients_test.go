package main

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// everyoneReadsIssues stands in for the store in tests that call the
// notification rules without a write.
func everyoneReadsIssues(_ domain.Issue, people []domain.User) map[string]bool {
	readers := map[string]bool{}
	for _, person := range people {
		readers[person.ID] = true
	}
	return readers
}

type issueRecipientsFixture struct {
	*scaleDatabase
	url          string
	admin        *http.Client
	open, closed domain.Team
	observe      func(string)
	mu           sync.Mutex
}

// newIssueRecipientsFixture is a workspace of its own with one open and one
// private team. No request may take longer than a write that waits for a lock
// it holds itself.
func newIssueRecipientsFixture(t *testing.T, repo *store.SQLiteStore) *issueRecipientsFixture {
	t.Helper()
	host, admin, database := newOwnedAuthServerForStore(t, repo)
	admin.Timeout = 30 * time.Second
	f := &issueRecipientsFixture{scaleDatabase: database, url: host.URL, admin: admin}
	teams := host.URL + "/api/workspaces/test-workspace/teams"
	f.closed = authRequest[domain.Team](t, admin, http.MethodPost, teams, map[string]any{"name": "Closed", "key": "CLO", "private": true}, "", http.StatusCreated)
	f.open = authRequest[domain.Team](t, admin, http.MethodPost, teams, map[string]any{"name": "Open", "key": "OPE"}, "", http.StatusCreated)
	return f
}

// serve sends the following requests to a server over view, whose statements
// go to f.observe.
func (f *issueRecipientsFixture) serve(t *testing.T, view *store.SQLiteStore) {
	t.Helper()
	owner := f.repo
	f.repo = view
	handler := f.handler(t, false)
	f.repo = owner
	host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler.ServeHTTP(w, r.WithContext(store.WithSQLStatementObserver(r.Context(), func(query string) {
			f.mu.Lock()
			defer f.mu.Unlock()
			if f.observe != nil {
				f.observe(query)
			}
		})))
	}))
	t.Cleanup(host.Close)
	f.url = host.URL
}

// issueWriterModes runs a test with the workspace kept in memory and read
// from its records.
func issueWriterModes(t *testing.T, prepare func(*testing.T, *issueRecipientsFixture) func(*testing.T, *store.SQLiteStore)) {
	t.Setenv("FLOW_DEV_AUTH_TOKENS", "true")
	for name, repo := range favoriteTabTestStores(t) {
		for _, mode := range []string{"whole", "bounded"} {
			t.Run(name+"/"+mode, func(t *testing.T) {
				f := newIssueRecipientsFixture(t, repo)
				run, view := prepare(t, f), repo
				if mode == "bounded" {
					var err error
					if view, err = repo.BoundedMetadataViewForWorkspacesForTesting(t.Context(), f.key); err != nil {
						t.Fatal(err)
					}
				}
				f.serve(t, view)
				run(t, view)
			})
		}
	}
}

func issueNotices(t *testing.T, repo *store.SQLiteStore, workspace, issue, person string) int {
	t.Helper()
	page, err := repo.QueryNotifications(t.Context(), store.NotificationQuery{Workspace: workspace, UserID: person, IncludeArchived: true, Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, item := range page.Notifications {
		if item.IssueID == issue {
			count += max(item.OccurrenceCount, 1)
		}
	}
	return count
}

// Whatever happens to an issue, only people who can open it are told: members
// of its private team and holders of a share on it or an ancestor. Not its
// creator, followers or mentioned people outside the team, guests, or an
// admin who has not joined it.
func TestIssueNotificationsReachOnlyItsReaders(t *testing.T) {
	issueWriterModes(t, func(t *testing.T, f *issueRecipientsFixture) func(*testing.T, *store.SQLiteStore) {
		type person struct {
			name, role string
			reads      bool
			client     *http.Client
			user       domain.User
		}
		people := []*person{
			{name: "member", role: "member", reads: true},
			{name: "creator", role: "member"},
			{name: "follower", role: "member"},
			{name: "shared", role: "member", reads: true},
			{name: "shared above", role: "member", reads: true},
			{name: "admin outside", role: "admin"},
			{name: "guest", role: "guest"},
			{name: "shared with their team", role: "member", reads: true},
		}
		teams := f.url + "/api/workspaces/test-workspace/teams"
		other := authRequest[domain.Team](t, f.admin, http.MethodPost, teams, map[string]any{"name": "Other", "key": "OTH", "private": true}, "", http.StatusCreated)
		inner := authRequest[domain.Team](t, f.admin, http.MethodPost, teams, map[string]any{"name": "Inner", "key": "INN", "parentTeamId": f.closed.ID}, "", http.StatusCreated)
		ids := []string{}
		for index, p := range people {
			if index%4 == 0 { // A server accepts eight sign-ins at a time.
				host := httptest.NewServer(f.handler(t, false))
				t.Cleanup(host.Close)
				f.url = host.URL
			}
			teams := []string{f.open.ID}
			switch index {
			case 0:
				teams = append(teams, f.closed.ID)
			case 7:
				teams = append(teams, other.ID)
			}
			p.client, p.user = f.join(t, f.url, f.admin, p.name, p.role, teams...)
			ids = append(ids, p.user.ID)
		}
		share := func(issue string, user domain.User, more ...map[string]string) {
			t.Helper()
			grants := append(more, map[string]string{"subjectType": "user", "subjectId": user.ID, "role": "viewer"})
			authRequest[[]domain.IssuePermission](t, f.admin, http.MethodPut, f.url+"/api/issues/"+issue+"/permissions", map[string]any{"permissions": grants}, "", http.StatusOK)
		}
		parent := authRequest[domain.Issue](t, f.admin, http.MethodPost, f.url+"/api/issues", map[string]any{"title": "Above", "teamId": f.closed.ID}, "", http.StatusCreated)
		share(parent.ID, people[4].user)
		issue := authRequest[domain.Issue](t, people[1].client, http.MethodPost, f.url+"/api/issues", map[string]any{"title": "Goes private", "teamId": f.open.ID}, "", http.StatusCreated)
		share(issue.ID, people[3].user, map[string]string{"subjectType": "team", "subjectId": other.ID, "role": "viewer"})
		authRequest[domain.Issue](t, f.admin, http.MethodPatch, f.url+"/api/issue-records/"+issue.ID, map[string]any{"subscriberIds": ids, "parentId": parent.ID}, "", http.StatusOK)
		// A team under a private one is open to that team's members only.
		below := authRequest[domain.Issue](t, f.admin, http.MethodPost, f.url+"/api/issues", map[string]any{"title": "Below", "teamId": inner.ID}, "", http.StatusCreated)
		authRequest[domain.Issue](t, f.admin, http.MethodPatch, f.url+"/api/issue-records/"+below.ID, map[string]any{"subscriberIds": ids}, "", http.StatusOK)

		return func(t *testing.T, view *store.SQLiteStore) {
			record, comment := f.url+"/api/issue-records/"+issue.ID, domain.Comment{}
			for _, event := range []struct {
				name string
				// only names the people the event is meant for, all when empty.
				only  []string
				write func()
			}{
				{"moved", nil, func() {
					authRequest[domain.Issue](t, f.admin, http.MethodPatch, record, map[string]any{"teamId": f.closed.ID}, "", http.StatusOK)
				}},
				{"changed", nil, func() {
					authRequest[domain.Issue](t, f.admin, http.MethodPatch, record, map[string]any{"priority": 1}, "", http.StatusOK)
				}},
				{"changed on the other route", nil, func() {
					authRequest[domain.Issue](t, f.admin, http.MethodPatch, f.url+"/api/issues/"+issue.ID, map[string]any{"priority": 2}, "", http.StatusOK)
				}},
				{"changed in a batch", nil, func() {
					authRequest[any](t, f.admin, http.MethodPost, f.url+"/api/issues/batch", map[string]any{"issueIds": []string{issue.ID, parent.ID}, "update": map[string]any{"priority": 3}}, "", http.StatusOK)
				}},
				{"comment", nil, func() {
					comment = authRequest[domain.Comment](t, f.admin, http.MethodPost, record+"/comments", map[string]any{"body": "For everybody"}, "", http.StatusCreated)
				}},
				{"reply", nil, func() {
					authRequest[domain.Comment](t, f.admin, http.MethodPost, f.url+"/api/issues/"+issue.ID+"/comments", map[string]any{"body": "Again", "parentId": comment.ID}, "", http.StatusCreated)
				}},
				{"mentioned later", []string{"member", "follower"}, func() {
					authRequest[domain.Comment](t, f.admin, http.MethodPatch, record+"/comments/"+comment.ID, map[string]any{"body": "Look here", "bodyData": mentioningDocument("Look here ", people[0].user.ID, people[2].user.ID)}, "", http.StatusOK)
				}},
			} {
				before := map[string]int{}
				for _, p := range people {
					before[p.name] = issueNotices(t, view, f.key, issue.ID, p.user.ID)
				}
				start := time.Now()
				event.write()
				t.Logf("%s: written in %s", event.name, time.Since(start).Round(time.Millisecond))
				for _, p := range people {
					told := issueNotices(t, view, f.key, issue.ID, p.user.ID) - before[p.name]
					if want := p.reads && (event.only == nil || slices.Contains(event.only, p.name)); want != (told > 0) {
						t.Errorf("%s: %s got %d notifications, want any=%t", event.name, p.name, told, want)
					}
				}
			}
			for _, p := range people {
				if status := authRequestStatus(t, p.client, http.MethodGet, record, nil, ""); (status == http.StatusOK) != p.reads {
					t.Errorf("%s opens the issue with status %d, the test expects access=%t", p.name, status, p.reads)
				}
			}
			authRequest[domain.Comment](t, f.admin, http.MethodPost, f.url+"/api/issue-records/"+below.ID+"/comments", map[string]any{"body": "Below"}, "", http.StatusCreated)
			for _, p := range people {
				reads := authRequestStatus(t, p.client, http.MethodGet, f.url+"/api/issue-records/"+below.ID, nil, "") == http.StatusOK
				if told := issueNotices(t, view, f.key, below.ID, p.user.ID) > 0; told != reads || reads != (p.name == "member") {
					t.Errorf("issue of the team below: %s told=%t, opens it=%t", p.name, told, reads)
				}
			}
		}
	})
}

// An import into a workspace without teams stores issues without one: the
// people it is shared with can open such an issue and are told about it, and
// so are admins who can open every team. A share that grants nothing does not
// count.
func TestIssueWithoutTeamNotifiesThePeopleItIsSharedWith(t *testing.T) {
	issueWriterModes(t, func(t *testing.T, f *issueRecipientsFixture) func(*testing.T, *store.SQLiteStore) {
		writer, writerUser := f.join(t, f.url, f.admin, "Writer", "member", f.open.ID)
		readerClient, reader := f.join(t, f.url, f.admin, "Reader", "member", f.open.ID)
		followerClient, follower := f.join(t, f.url, f.admin, "Follower", "member", f.open.ID)
		insideClient, inside := f.join(t, f.url, f.admin, "Admin of every team", "admin", f.open.ID, f.closed.ID)
		outsideClient, outside := f.join(t, f.url, f.admin, "Admin outside a private team", "admin", f.open.ID)
		issue := authRequest[domain.Issue](t, f.admin, http.MethodPost, f.url+"/api/issues", map[string]any{"title": "Imported", "teamId": f.open.ID}, "", http.StatusCreated)
		authRequest[domain.Issue](t, f.admin, http.MethodPatch, f.url+"/api/issue-records/"+issue.ID, map[string]any{"subscriberIds": []string{reader.ID, follower.ID, inside.ID, outside.ID}}, "", http.StatusOK)
		authRequest[[]domain.IssuePermission](t, f.admin, http.MethodPut, f.url+"/api/issues/"+issue.ID+"/permissions", map[string]any{"permissions": []map[string]string{
			{"subjectType": "user", "subjectId": writerUser.ID, "role": "editor"}, {"subjectType": "user", "subjectId": reader.ID, "role": "viewer"}}}, "", http.StatusOK)
		if err := f.repo.MutateWorkspace(store.WithIssueRecordMutations(workspaceFixtureContext(t.Context()), issue.ID), f.key, "test.imported", issue.ID, nil, func(data *domain.Bootstrap) error {
			imported := &data.Issues[slices.IndexFunc(data.Issues, func(item domain.Issue) bool { return item.ID == issue.ID })]
			imported.Team = domain.Team{}
			imported.Permissions = append(imported.Permissions, domain.IssuePermission{ID: "nothing-" + issue.ID, SubjectType: "user", SubjectID: follower.ID, Role: "none"})
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return func(t *testing.T, view *store.SQLiteStore) {
			if stored, err := view.IssueRecord(t.Context(), f.key, issue.ID); err != nil || stored.Team.ID != "" {
				t.Fatalf("the issue is stored with team %q: %v", stored.Team.ID, err)
			}
			people := []struct {
				name   string
				client *http.Client
				user   domain.User
				want   bool
			}{
				{"reader", readerClient, reader, true}, {"follower without a share", followerClient, follower, false},
				{"admin of every team", insideClient, inside, true}, {"admin outside a private team", outsideClient, outside, false},
			}
			before := map[string]int{}
			for _, person := range people {
				before[person.name] = issueNotices(t, view, f.key, issue.ID, person.user.ID)
			}
			authRequest[domain.Comment](t, writer, http.MethodPost, f.url+"/api/issue-records/"+issue.ID+"/comments", map[string]any{"body": "For readers"}, "", http.StatusCreated)
			for _, person := range people {
				told := issueNotices(t, view, f.key, issue.ID, person.user.ID) > before[person.name]
				opens := authRequestStatus(t, person.client, http.MethodGet, f.url+"/api/issue-records/"+issue.ID, nil, "") == http.StatusOK
				if told != person.want || opens != person.want {
					t.Errorf("%s: told=%t, opens it=%t, want %t", person.name, told, opens, person.want)
				}
			}
		}
	})
}

// Triage gives and announces an issue only to people who can open it. A
// rotation takes the next person, as it does for a former member.
func TestTriagePassesOverPeopleWithoutAccess(t *testing.T) {
	issueWriterModes(t, func(t *testing.T, f *issueRecipientsFixture) func(*testing.T, *store.SQLiteStore) {
		_, outsider := f.join(t, f.url, f.admin, "Outsider", "member", f.open.ID)
		_, member := f.join(t, f.url, f.admin, "Member", "member", f.open.ID, f.closed.ID)
		if err := f.repo.MutateWorkspace(workspaceFixtureContext(t.Context()), f.key, "test.triage", f.closed.ID, nil, func(data *domain.Bootstrap) error {
			settings := teamSettings(data, f.closed.ID)
			settings.TriageEnabled, settings.TriageAction, settings.TriageActionUserIDs = true, "notify", []string{outsider.ID, member.ID}
			data.TeamSettings[f.closed.ID] = settings
			data.TriageResponsibilities = append(data.TriageResponsibilities, domain.TriageResponsibility{ID: "rota-" + f.key, TeamID: f.closed.ID, Name: "Rota", Enabled: true, Mode: "roundRobin", UserIDs: []string{outsider.ID, member.ID}})
			data.TriageRoutingRules = append(data.TriageRoutingRules, domain.TriageRoutingRule{ID: "rule-" + f.key, TeamID: f.closed.ID, Name: "Bugs", Enabled: true, ResponsibilityID: "rota-" + f.key, Conditions: map[string]string{"titleContains": "bug"}})
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return func(t *testing.T, view *store.SQLiteStore) {
			for _, title := range []string{"First bug", "Second bug"} {
				issue := authRequest[domain.Issue](t, f.admin, http.MethodPost, f.url+"/api/issues", map[string]any{"title": title, "teamId": f.closed.ID}, "", http.StatusCreated)
				if issue.Assignee == nil || issue.Assignee.ID != member.ID {
					t.Errorf("%s: assigned to %+v, want the member", title, issue.Assignee)
				}
				if got := issueNotices(t, view, f.key, issue.ID, outsider.ID); got != 0 {
					t.Errorf("%s: %d notifications for the person outside the team", title, got)
				}
				if issueNotices(t, view, f.key, issue.ID, member.ID) == 0 {
					t.Errorf("%s: the member was not told", title)
				}
			}
		}
	})
}

// Triage gives an issue to its creator, a team owner or the person on duty,
// and a workflow tells the person its action names, only while they can open it.
func TestAutomationsPassOverPeopleWithoutAccess(t *testing.T) {
	issueWriterModes(t, func(t *testing.T, f *issueRecipientsFixture) func(*testing.T, *store.SQLiteStore) {
		teams := map[string]domain.Team{}
		for name, key := range map[string]string{"creator": "TCR", "teamOwner": "TOW", "duty": "TDU"} {
			teams[name] = authRequest[domain.Team](t, f.admin, http.MethodPost, f.url+"/api/workspaces/test-workspace/teams", map[string]any{"name": "Triage " + name, "key": key, "private": true}, "", http.StatusCreated)
		}
		_, outsider := f.join(t, f.url, f.admin, "Outsider", "member", f.open.ID)
		_, member := f.join(t, f.url, f.admin, "Member", "member", f.open.ID, teams["creator"].ID, teams["duty"].ID)
		now := time.Now().UTC()
		if err := f.repo.MutateWorkspace(workspaceFixtureContext(t.Context()), f.key, "test.automations", "", nil, func(data *domain.Bootstrap) error {
			for name, team := range teams {
				settings := teamSettings(data, team.ID)
				settings.TriageEnabled, settings.TriageAction = true, name
				if name == "duty" {
					settings.TriageAction = "none"
				}
				data.TeamSettings[team.ID] = settings
			}
			for _, person := range []domain.User{outsider, member} {
				data.TriageResponsibilities = append(data.TriageResponsibilities, domain.TriageResponsibility{ID: "duty-" + person.ID, TeamID: teams["duty"].ID, Name: "Duty", Enabled: true, Mode: "individual", UserIDs: []string{person.ID}})
				data.TriageRoutingRules = append(data.TriageRoutingRules, domain.TriageRoutingRule{ID: "rule-" + person.ID, TeamID: teams["duty"].ID, Name: "Duty", Enabled: true, ResponsibilityID: "duty-" + person.ID, Conditions: map[string]string{"titleContains": person.Name}})
				data.WorkflowDefinitions = append(data.WorkflowDefinitions, domain.WorkflowDefinition{ID: "tell-" + person.ID, Name: "Tell " + person.Name, Trigger: "manual", Enabled: true, MaxAttempts: 1, CreatorID: member.ID, Actions: []domain.WorkflowAction{{Type: "notify", Config: map[string]string{"recipientId": person.ID}}}, CreatedAt: now, UpdatedAt: now})
			}
			// The record kept beside the memberships can still list somebody
			// who has left the team.
			for _, person := range []domain.User{outsider, f.users[0]} {
				data.TeamMembers = append(data.TeamMembers, domain.TeamMember{TeamID: teams["teamOwner"].ID, UserID: person.ID, Role: "owner", JoinedAt: now})
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		address := authRequest[struct {
			InboundToken string `json:"inboundToken"`
		}](t, f.admin, http.MethodPost, f.url+"/api/teams/"+teams["creator"].ID+"/email-intake-addresses", map[string]string{"type": "team"}, "", http.StatusCreated)

		return func(t *testing.T, view *store.SQLiteStore) {
			assigned := func(what string, issue domain.Issue, want string) {
				t.Helper()
				got := ""
				if issue.Assignee != nil {
					got = issue.Assignee.ID
				}
				if got != want {
					t.Errorf("%s: assigned to %q, want %q", what, got, want)
				}
			}
			// An issue that arrives by email names the workspace's stored viewer
			// as its creator. Edits by other people leave that person in place.
			for _, person := range []struct {
				user domain.User
				want string
			}{{outsider, ""}, {member, member.ID}} {
				if err := view.MutateWorkspace(workspaceFixtureContext(store.ContextWithServerViewer(t.Context(), person.user)), f.key, "test.viewer", "", nil, func(*domain.Bootstrap) error { return nil }); err != nil {
					t.Fatal(err)
				}
				issue := authRequest[domain.Issue](t, http.DefaultClient, http.MethodPost, f.url+"/api/email-intake/"+address.InboundToken+"/receive", map[string]any{"messageId": person.user.ID, "from": "customer@example.test", "subject": "Broken"}, "", http.StatusCreated)
				if issue.Creator.ID != person.user.ID {
					t.Fatalf("created by %s, the test expects %s", issue.Creator.ID, person.user.ID)
				}
				assigned("creator "+person.user.Name, issue, person.want)
			}
			create := func(team domain.Team, title string) domain.Issue {
				t.Helper()
				return authRequest[domain.Issue](t, f.admin, http.MethodPost, f.url+"/api/issues", map[string]any{"title": title, "teamId": team.ID}, "", http.StatusCreated)
			}
			assigned("team owner", create(teams["teamOwner"], "Broken"), f.users[0].ID)
			assigned("outsider on duty", create(teams["duty"], "Broken for Outsider"), "")
			issue := create(teams["duty"], "Broken for Member")
			assigned("member on duty", issue, member.ID)

			service := &server{store: view, uploadPath: t.TempDir()}
			for _, person := range []struct {
				user domain.User
				want int
			}{{outsider, 0}, {member, 1}} {
				before := issueNotices(t, view, f.key, issue.ID, person.user.ID)
				run, err := service.runWorkflow(store.ContextWithActor(t.Context(), f.users[0]), f.key, "tell-"+person.user.ID, "manual", "issue", issue.ID, false)
				if err != nil || run.Status != "succeeded" {
					t.Fatalf("workflow for %s: status %q, %v", person.user.Name, run.Status, err)
				}
				if told := issueNotices(t, view, f.key, issue.ID, person.user.ID) - before; told != person.want {
					t.Errorf("workflow: %s got %d notifications, want %d", person.user.Name, told, person.want)
				}
			}
		}
	})
}

// An application is told about an issue, and triage gives it one, while it has
// access to the team: by name, or as one of all public teams, also when that
// team came later.
func TestApplicationsWithAccessStayRecipients(t *testing.T) {
	issueWriterModes(t, func(t *testing.T, f *issueRecipientsFixture) func(*testing.T, *store.SQLiteStore) {
		install := func(name string, public bool, teams ...string) domain.ApplicationInstallation {
			t.Helper()
			app, err := f.repo.InstallApplication(store.WithColdWork(t.Context(), "fixture"), f.key, domain.ApplicationInstallation{ClientID: name + "-" + f.key, Name: name, InstalledBy: f.users[0].ID, Active: true, AllPublicTeams: public, TeamIDs: teams, Scopes: []string{"read", "write"}}, "")
			if err != nil {
				t.Fatal(err)
			}
			return app
		}
		named, public := install("named", false, f.closed.ID), install("public", true, f.closed.ID)
		// Not assigned by triage, so a comment's writer holds only its name.
		follower := install("follower", false, f.closed.ID)
		outside, publicOnly := install("outside", false, f.open.ID), install("public-only", true)
		teams := f.url + "/api/workspaces/test-workspace/teams"
		later := authRequest[domain.Team](t, f.admin, http.MethodPost, teams, map[string]any{"name": "Later", "key": "LAT"}, "", http.StatusCreated)
		// The stored user of an application names the teams it had when it was
		// installed: one of these was retired since, the other came back.
		retired := authRequest[domain.Team](t, f.admin, http.MethodPost, teams, map[string]any{"name": "Retired", "key": "RET"}, "", http.StatusCreated)
		restored := authRequest[domain.Team](t, f.admin, http.MethodPost, teams, map[string]any{"name": "Restored", "key": "RES"}, "", http.StatusCreated)
		both := install("both", false, retired.ID, restored.ID)
		followed := map[string]string{}
		for _, team := range []domain.Team{retired, restored} {
			followed[team.ID] = authRequest[domain.Issue](t, f.admin, http.MethodPost, f.url+"/api/issues", map[string]any{"title": "Stays", "teamId": team.ID}, "", http.StatusCreated).ID
		}
		retire := func(team domain.Team, retired bool) {
			t.Helper()
			authRequest[any](t, f.admin, http.MethodPatch, teams+"/"+team.ID, map[string]any{"retired": retired}, "", http.StatusOK)
		}
		builtin := func() string { // As when a server starts.
			t.Helper()
			if _, err := f.repo.EnsureBuiltinApplication(store.WithColdWork(t.Context(), "fixture"), f.key, true); err != nil {
				t.Fatal(err)
			}
			read, closeRead := applicationOutputContext(t.Context())
			defer closeRead()
			apps, err := f.repo.ListApplications(read, f.key)
			index := slices.IndexFunc(apps, func(app domain.ApplicationInstallation) bool { return app.Builtin })
			if err != nil || index < 0 {
				t.Fatalf("no built-in application: %v", err)
			}
			return apps[index].UserID
		}
		agent := builtin()
		for _, issue := range followed {
			authRequest[domain.Issue](t, f.admin, http.MethodPatch, f.url+"/api/issue-records/"+issue, map[string]any{"subscriberIds": []string{both.UserID, agent}}, "", http.StatusOK)
		}
		retire(restored, true)
		builtin()
		retire(restored, false)
		retire(retired, true)
		assigns := []struct {
			team domain.Team
			app  domain.ApplicationInstallation
			want bool
		}{{f.closed, named, true}, {later, public, true}, {f.open, named, false}}
		if err := f.repo.MutateWorkspace(workspaceFixtureContext(t.Context()), f.key, "test.triage", f.closed.ID, nil, func(data *domain.Bootstrap) error {
			for _, item := range assigns {
				settings := teamSettings(data, item.team.ID)
				settings.TriageEnabled, settings.TriageAction, settings.TriageActionUserIDs = true, "assign", []string{item.app.UserID}
				data.TeamSettings[item.team.ID] = settings
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return func(t *testing.T, view *store.SQLiteStore) {
			for _, item := range assigns {
				issue := authRequest[domain.Issue](t, f.admin, http.MethodPost, f.url+"/api/issues", map[string]any{"title": "Bug", "teamId": item.team.ID}, "", http.StatusCreated)
				if got := issue.Assignee != nil && issue.Assignee.ID == item.app.UserID; got != item.want {
					t.Errorf("%s in team %s: assigned=%t, want %t", item.app.Name, item.team.Name, got, item.want)
				}
			}
			issue := authRequest[domain.Issue](t, f.admin, http.MethodPost, f.url+"/api/issues", map[string]any{"title": "Followed", "teamId": f.closed.ID}, "", http.StatusCreated)
			authRequest[domain.Issue](t, f.admin, http.MethodPatch, f.url+"/api/issue-records/"+issue.ID, map[string]any{"subscriberIds": []string{named.UserID, public.UserID, follower.UserID, outside.UserID, publicOnly.UserID}}, "", http.StatusOK)
			authRequest[domain.Comment](t, f.admin, http.MethodPost, f.url+"/api/issue-records/"+issue.ID+"/comments", map[string]any{"body": "For everybody"}, "", http.StatusCreated)
			for _, app := range []struct {
				domain.ApplicationInstallation
				want bool
			}{{named, true}, {public, true}, {follower, true}, {outside, false}, {publicOnly, false}} {
				if told := issueNotices(t, view, f.key, issue.ID, app.UserID) > 0; told != app.want {
					t.Errorf("%s: told=%t, want %t", app.Name, told, app.want)
				}
			}
			told := func(name, issue, app string, want bool, write func()) {
				t.Helper()
				before := issueNotices(t, view, f.key, issue, app)
				write()
				if told := issueNotices(t, view, f.key, issue, app) > before; told != want {
					t.Errorf("%s: told=%t, want %t", name, told, want)
				}
			}
			comment := authRequest[domain.Comment](t, f.admin, http.MethodPost, f.url+"/api/issues/"+issue.ID+"/comments", map[string]any{"body": "First"}, "", http.StatusCreated)
			told("follower, comment on the other route", issue.ID, follower.UserID, true, func() {
				authRequest[domain.Comment](t, f.admin, http.MethodPost, f.url+"/api/issues/"+issue.ID+"/comments", map[string]any{"body": "Second"}, "", http.StatusCreated)
			})
			for _, route := range []string{"/api/issue-records/", "/api/issues/"} {
				told("mentioned in an edited comment, "+route, issue.ID, follower.UserID, true, func() {
					authRequest[domain.Comment](t, f.admin, http.MethodPatch, f.url+route+issue.ID+"/comments/"+comment.ID, map[string]any{"body": "Look here " + route, "bodyData": mentioningDocument("Look here "+route, follower.UserID)}, "", http.StatusOK)
				})
			}
			for _, app := range []struct{ name, id string }{{"named", both.UserID}, {"built in", agent}} {
				for _, team := range []domain.Team{retired, restored} {
					told(app.name+" in team "+team.Name, followed[team.ID], app.id, team.ID == restored.ID, func() {
						authRequest[domain.Comment](t, f.admin, http.MethodPost, f.url+"/api/issue-records/"+followed[team.ID]+"/comments", map[string]any{"body": "Still here"}, "", http.StatusCreated)
					})
				}
			}
		}
	})
}

// An agent's answer on an issue reaches the person who started it and those
// who take part, while they can open the issue.
func TestAgentRepliesReachOnlyTheIssuesReaders(t *testing.T) {
	issueWriterModes(t, func(t *testing.T, f *issueRecipientsFixture) func(*testing.T, *store.SQLiteStore) {
		_, member := f.join(t, f.url, f.admin, "Member", "member", f.open.ID, f.closed.ID)
		_, left := f.join(t, f.url, f.admin, "Left", "member", f.open.ID, f.closed.ID)
		app, err := f.repo.InstallApplication(store.WithColdWork(t.Context(), "fixture"), f.key, domain.ApplicationInstallation{ClientID: "replies-" + f.key, Name: "Replies", InstalledBy: f.users[0].ID, Active: true, TeamIDs: []string{f.closed.ID}, Scopes: []string{"read", "write"}}, "")
		if err != nil {
			t.Fatal(err)
		}
		issue := authRequest[domain.Issue](t, f.admin, http.MethodPost, f.url+"/api/issues", map[string]any{"title": "Asked", "teamId": f.closed.ID}, "", http.StatusCreated)
		tasks := map[string]domain.AgentTask{}
		for _, person := range []domain.User{member, left} {
			task := domain.AgentTask{ID: "mention_reply_" + person.ID, WorkspaceKey: f.key, AppUserID: app.UserID, CreatorID: person.ID, ResourceType: "issue", IssueID: issue.ID}
			if err := f.repo.CreateMentionTask(t.Context(), task); err != nil {
				t.Fatal(err)
			}
			if tasks[person.ID], err = f.repo.AgentTask(t.Context(), f.key, task.ID); err != nil {
				t.Fatal(err)
			}
		}
		authRequest[any](t, f.admin, http.MethodPut, f.url+"/api/workspaces/test-workspace/teams/"+f.closed.ID+"/members/"+left.ID, map[string]any{"member": false}, "", http.StatusNoContent)
		return func(t *testing.T, view *store.SQLiteStore) {
			service := &server{store: view, uploadPath: t.TempDir()}
			for _, person := range []domain.User{member, left} {
				service.notifyAgentReply(t.Context(), tasks[person.ID], domain.AgentActivity{ID: "answer-" + person.ID, ActorID: app.UserID, Type: "response", Body: "Done"})
				if told, want := issueNotices(t, view, f.key, issue.ID, person.ID) > 0, person.ID == member.ID; told != want {
					t.Errorf("%s: told=%t, want %t", person.Name, told, want)
				}
			}
		}
	})
}

// A write asks once who can open an issue, however many follow it, and is
// refused when that cannot be read: nothing is stored and nobody is left out
// silently.
func TestIssueRecipientsAreReadOncePerWrite(t *testing.T) {
	const batch = 50
	issueWriterModes(t, func(t *testing.T, f *issueRecipientsFixture) func(*testing.T, *store.SQLiteStore) {
		followers := []string{}
		for index := range 50 {
			user := f.register(t, fmt.Sprintf("Follower %d", index))
			if err := f.repo.EnsureWorkspaceMembership(t.Context(), f.workspaceID, user.ID); err != nil {
				t.Fatal(err)
			}
			if err := f.repo.SetTeamMembership(t.Context(), f.workspaceID, f.closed.ID, user.ID, "member", true); err != nil {
				t.Fatal(err)
			}
			followers = append(followers, user.ID)
		}
		issues := map[string]int{}
		create := func(count int) string {
			t.Helper()
			issue := authRequest[domain.Issue](t, f.admin, http.MethodPost, f.url+"/api/issues", map[string]any{"title": "Followed", "teamId": f.closed.ID}, "", http.StatusCreated)
			authRequest[domain.Issue](t, f.admin, http.MethodPatch, f.url+"/api/issue-records/"+issue.ID, map[string]any{"subscriberIds": followers[:count]}, "", http.StatusOK)
			issues[issue.ID] = count
			return issue.ID
		}
		few, many, selected := create(2), create(50), []string{}
		alone := authRequest[domain.Issue](t, f.admin, http.MethodPost, f.url+"/api/issues", map[string]any{"title": "Followed by its writer", "teamId": f.closed.ID}, "", http.StatusCreated).ID
		states, _ := f.repo.WorkspaceMetadataFields(f.key, "states")
		started := stateForTeamByType(&states, f.closed.ID, "started")
		if started == nil {
			t.Fatal("the team has no started state")
		}
		for range batch {
			selected = append(selected, create(1))
		}
		return func(t *testing.T, view *store.SQLiteStore) {
			count := func(write func()) (statements, lookups int) {
				t.Helper()
				f.mu.Lock()
				f.observe = func(query string) {
					statements++
					if strings.Contains(query, "'member' AS kind") {
						lookups++
					}
				}
				f.mu.Unlock()
				write()
				f.mu.Lock()
				defer f.mu.Unlock()
				f.observe = nil
				return statements, lookups
			}
			comment := func(issue string) {
				authRequest[domain.Comment](t, f.admin, http.MethodPost, f.url+"/api/issue-records/"+issue+"/comments", map[string]any{"body": "Counted"}, "", http.StatusCreated)
			}
			comment(few) // Warms what any first request reads.
			for _, issue := range []string{few, many} {
				statements, lookups := count(func() { comment(issue) })
				t.Logf("comment with %d followers: %d statements, %d for access", issues[issue], statements, lookups)
				if lookups != 1 {
					t.Errorf("comment with %d followers: %d access statements, want 1", issues[issue], lookups)
				}
				if got := issueNotices(t, view, f.key, issue, followers[0]); got == 0 {
					t.Errorf("comment with %d followers: a follower was not told", issues[issue])
				}
			}
			// Nobody but the writer follows: nothing to ask.
			for _, issue := range []string{alone, few} {
				want := min(issues[issue], 1)
				if issue == alone {
					statements, lookups := count(func() { comment(issue) })
					t.Logf("comment without other followers: %d statements, %d for access", statements, lookups)
					if lookups != want {
						t.Errorf("comment without other followers: %d access statements, want %d", lookups, want)
					}
				}
				statements, lookups := count(func() {
					authRequest[domain.Issue](t, f.admin, http.MethodPatch, f.url+"/api/issue-records/"+issue, map[string]any{"stateId": started.ID}, "", http.StatusOK)
				})
				t.Logf("state change with %d other followers: %d statements, %d for access", issues[issue], statements, lookups)
				if lookups != want {
					t.Errorf("state change with %d other followers: %d access statements, want %d", issues[issue], lookups, want)
				}
			}
			statements, lookups := count(func() {
				authRequest[any](t, f.admin, http.MethodPost, f.url+"/api/issues/batch", map[string]any{"issueIds": selected, "update": map[string]any{"priority": 1}}, "", http.StatusOK)
			})
			t.Logf("batch of %d issues: %d statements, %d for access", batch, statements, lookups)
			// Each issue here has a follower of its own, whom only it asks for.
			if lookups < 1 || lookups > batch+1 {
				t.Errorf("batch of %d issues: %d access statements", batch, lookups)
			}

			// The read runs into the request's deadline: nothing is stored, and the
			// client is told to try again.
			before := issueNotices(t, view, f.key, few, followers[0])
			if status, retryAfter := f.commentPastDeadline(t, view, few); status != http.StatusServiceUnavailable || retryAfter == "" {
				t.Errorf("comment whose access read fails: status %d, Retry-After %q", status, retryAfter)
			}
			if got := issueNotices(t, view, f.key, few, followers[0]); got != before {
				t.Errorf("a refused comment left %d notifications", got-before)
			}
		}
	})
}

// commentPastDeadline posts a comment whose deadline passes during the access
// read, and returns the answer with its Retry-After.
func (f *issueRecipientsFixture) commentPastDeadline(t *testing.T, view *store.SQLiteStore, issue string) (status int, retryAfter string) {
	t.Helper()
	owner := f.repo
	f.repo = view
	handler := f.handler(t, false)
	f.repo = owner
	reached := false
	host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		handler.ServeHTTP(w, r.WithContext(store.WithSQLStatementObserver(ctx, func(query string) {
			if strings.Contains(query, "'member' AS kind") {
				reached = true
				<-ctx.Done()
			}
		})))
		retryAfter = w.Header().Get("Retry-After")
	}))
	status = authRequestStatus(t, f.admin, http.MethodPost, host.URL+"/api/issue-records/"+issue+"/comments", map[string]any{"body": "Not stored"}, "")
	host.Close()
	if !reached {
		t.Error("the comment did not reach the access read")
	}
	for _, comment := range authRequest[personalDataIssueContext](t, f.admin, http.MethodGet, f.url+"/api/issue-records/"+issue+"/context", nil, "", http.StatusOK).Comments {
		if comment.Body == "Not stored" {
			t.Error("the refused comment was stored")
		}
	}
	return status, retryAfter
}

// A server without sign-in opens every issue for whoever reaches it, so nobody
// is left out of its notifications either.
func TestWithoutSignInEverybodyIsTold(t *testing.T) {
	t.Setenv("FLOW_DEV_AUTH_TOKENS", "true")
	for name, repo := range favoriteTabTestStores(t) {
		t.Run(name, func(t *testing.T) {
			f := newIssueRecipientsFixture(t, repo)
			outsiderClient, outsider := f.join(t, f.url, f.admin, "Outsider", "member", f.open.ID)
			issue := authRequest[domain.Issue](t, f.admin, http.MethodPost, f.url+"/api/issues", map[string]any{"title": "Followed", "teamId": f.closed.ID}, "", http.StatusCreated)
			record := "/api/issue-records/" + issue.ID
			authRequest[domain.Issue](t, f.admin, http.MethodPatch, f.url+record, map[string]any{"subscriberIds": []string{outsider.ID}}, "", http.StatusOK)

			service := &server{store: repo, uploadPath: t.TempDir(), authDisabled: true}
			for _, server := range []struct {
				name   string
				url    func() string
				client *http.Client
				reads  bool
			}{
				{"with sign-in", func() string { return f.url }, outsiderClient, false},
				{"without sign-in", func() string {
					host := httptest.NewServer(newHandler(service))
					t.Cleanup(host.Close)
					return host.URL
				}, http.DefaultClient, true},
			} {
				url, workspace := server.url(), ""
				if server.reads {
					workspace = f.key
				}
				if opens := authRequestStatus(t, server.client, http.MethodGet, url+record, nil, workspace) == http.StatusOK; opens != server.reads {
					t.Fatalf("%s: opens=%t, the test expects %t", server.name, opens, server.reads)
				}
				before := issueNotices(t, repo, f.key, issue.ID, outsider.ID)
				// Both servers write through this store.
				authRequest[domain.Comment](t, f.admin, http.MethodPost, f.url+record+"/comments", map[string]any{"body": server.name}, "", http.StatusCreated)
				if told := issueNotices(t, repo, f.key, issue.ID, outsider.ID) > before; told != server.reads {
					t.Errorf("%s: told=%t, want %t", server.name, told, server.reads)
				}
			}
		})
	}
}

func TestIssueCommentPushDeliveries(t *testing.T) {
	issueWriterModes(t, func(t *testing.T, f *issueRecipientsFixture) func(*testing.T, *store.SQLiteStore) {
		_, assignee := f.join(t, f.url, f.admin, "Assignee", "member", f.closed.ID)
		_, subscriber := f.join(t, f.url, f.admin, "Subscriber", "member", f.closed.ID)
		_, mentioned := f.join(t, f.url, f.admin, "Mentioned", "member", f.closed.ID)
		_, shared := f.join(t, f.url, f.admin, "Team reader", "member", f.open.ID)
		member, off := f.join(t, f.url, f.admin, "Desktop off", "member", f.closed.ID)
		actor := f.users[0]
		issue := authRequest[domain.Issue](t, f.admin, "POST", f.url+"/api/issues", map[string]any{
			"title": "Discussion", "teamId": f.closed.ID, "assigneeId": assignee.ID,
		}, "", http.StatusCreated)
		authRequest[[]domain.IssuePermission](t, f.admin, "PUT", f.url+"/api/issues/"+issue.ID+"/permissions", map[string]any{
			"permissions": []map[string]string{{"subjectType": "team", "subjectId": f.open.ID, "role": "viewer"}},
		}, "", http.StatusOK)
		path := "/api/issue-records/" + issue.ID
		authRequest[domain.Issue](t, f.admin, "PATCH", f.url+path, map[string]any{
			"subscriberIds": []string{actor.ID, assignee.ID, subscriber.ID, shared.ID, off.ID},
		}, "", http.StatusOK)
		if err := f.repo.MutateWorkspace(workspaceFixtureContext(t.Context()), f.key, "test.devices", "", nil, func(data *domain.Bootstrap) error {
			for _, person := range []domain.User{actor, assignee, subscriber, mentioned, shared, off} {
				data.PushSubscriptions = append(data.PushSubscriptions, domain.PushSubscription{ID: "push_" + person.ID, UserID: person.ID, Enabled: true})
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		// A new member's defaults have no stored row until the first settings edit.
		const settings = "/api/notification-preferences"
		pref := authRequest[domain.NotificationPreferences](t, member, http.MethodGet, f.url+settings, nil, f.key, http.StatusOK)
		pref.Desktop.Enabled = false
		authRequest[domain.NotificationPreferences](t, member, http.MethodPatch, f.url+settings, pref, f.key, http.StatusOK)
		return func(t *testing.T, view *store.SQLiteStore) {
			saved := authRequest[domain.NotificationPreferences](t, member, http.MethodGet, f.url+settings, nil, f.key, http.StatusOK)
			if saved.UserID != off.ID || saved.Desktop.Enabled {
				t.Fatal("expected desktop notifications off for the subscriber")
			}
			comment := authRequest[domain.Comment](t, f.admin, "POST", f.url+path+"/comments", map[string]any{
				"body": "Review", "bodyData": mentioningDocument("Review ", mentioned.ID, actor.ID),
			}, "", http.StatusCreated)
			notices, recipients := map[string]string{}, map[string]string{}
			if err := view.WalkContentRecords(t.Context(), f.key, "notification", func(_ string, raw json.RawMessage) error {
				var n domain.Notification
				if err := json.Unmarshal(raw, &n); err != nil {
					return err
				}
				if n.CommentID == comment.ID {
					notices[n.RecipientID], recipients[n.ID] = n.Category, n.RecipientID
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			want := map[string]string{assignee.ID: "comments", subscriber.ID: "comments", shared.ID: "comments", off.ID: "comments", mentioned.ID: "mentions"}
			if !maps.Equal(notices, want) {
				t.Fatalf("comment notices %v, want %v", notices, want)
			}
			push := map[string]string{}
			if err := view.WalkContentRecords(t.Context(), f.key, "delivery", func(_ string, raw json.RawMessage) error {
				var d domain.NotificationDelivery
				if err := json.Unmarshal(raw, &d); err != nil {
					return err
				}
				if id := recipients[d.NotificationID]; id != "" && d.Channel == "push" {
					push[d.RecipientID] = notices[id]
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			delete(want, off.ID)
			if !maps.Equal(push, want) {
				t.Fatalf("push deliveries %v, want %v", push, want)
			}
		}
	})
}
