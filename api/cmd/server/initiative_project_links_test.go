package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"flow/api/internal/coordination"
	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func TestLinkProjectInitiatives(t *testing.T) {
	for _, test := range []struct {
		name                    string
		stored, sent, removable []string
		// alreadyLinked are the initiatives that name the project before.
		alreadyLinked           []string
		wantProject, wantLinked []string
	}{
		{name: "added", sent: []string{"a"}, wantProject: []string{"a"}, wantLinked: []string{"a"}},
		{name: "removed", stored: []string{"a", "b"}, alreadyLinked: []string{"a", "b"}, sent: []string{"b"}, removable: []string{"a"},
			wantProject: []string{"b"}, wantLinked: []string{"b"}},
		{name: "unseen link stays", stored: []string{"a", "b"}, alreadyLinked: []string{"a", "b"}, sent: []string{"c"}, removable: []string{"b"},
			wantProject: []string{"a", "c"}, wantLinked: []string{"a", "c"}},
		{name: "unseen link keeps its place", stored: []string{"a", "b", "c"}, alreadyLinked: []string{"a", "b", "c"}, sent: []string{"a", "c"},
			wantProject: []string{"a", "b", "c"}, wantLinked: []string{"a", "b", "c"}},
		{name: "new order around an unseen link", stored: []string{"a", "b", "c"}, alreadyLinked: []string{"a", "b", "c"}, sent: []string{"c", "a"},
			removable: []string{"a", "c"}, wantProject: []string{"c", "b", "a"}, wantLinked: []string{"a", "b", "c"}},
		{name: "deleted initiative goes", stored: []string{"gone", "a"}, alreadyLinked: []string{"a"}, sent: []string{"a"},
			wantProject: []string{"a"}, wantLinked: []string{"a"}},
		{name: "unchanged", stored: []string{"a"}, sent: []string{"a"}, wantProject: []string{"a"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			data := domain.Bootstrap{Projects: []domain.Project{{ID: "other"}}}
			for _, id := range []string{"a", "b", "c"} {
				initiative := domain.Initiative{ID: id, ProjectIDs: []string{"other"}}
				if slices.Contains(test.alreadyLinked, id) {
					initiative.ProjectIDs = append(initiative.ProjectIDs, "project")
				}
				data.Initiatives = append(data.Initiatives, initiative)
			}
			project := domain.Project{ID: "project", Initiatives: slices.Clone(test.sent)}
			linkProjectInitiatives(&data, &project, test.stored, func(id string) bool { return slices.Contains(test.removable, id) })
			if !slices.Equal(project.Initiatives, test.wantProject) {
				t.Errorf("the project names %v, want %v", project.Initiatives, test.wantProject)
			}
			for _, initiative := range data.Initiatives {
				want := []string{"other"}
				if slices.Contains(test.wantLinked, initiative.ID) {
					want = append(want, "project")
				}
				if !slices.Equal(initiative.ProjectIDs, want) {
					t.Errorf("initiative %s names %v, want %v", initiative.ID, initiative.ProjectIDs, want)
				}
			}
		})
	}
}

// checkInitiativeLink fails unless both records, or neither, hold the link.
func checkInitiativeLink(t *testing.T, when string, data domain.Bootstrap, projectID, initiativeID string, want bool) {
	t.Helper()
	project, err := fullProjectByID(&data, projectID)
	if err != nil {
		t.Fatalf("%s: project: %v", when, err)
	}
	initiative, err := initiativeByID(&data, initiativeID)
	if err != nil {
		t.Fatalf("%s: initiative: %v", when, err)
	}
	onProject, onInitiative := slices.Contains(project.Initiatives, initiativeID), slices.Contains(initiative.ProjectIDs, projectID)
	if onProject != want || onInitiative != want {
		t.Errorf("%s: linked on the project=%t, on the initiative=%t, want %t", when, onProject, onInitiative, want)
	}
}

type initiativeLinkFixture struct {
	scalePlatformFixture
	peers peerServers
	key   string
	// public is a team of every person of the test, private one of the
	// administrator alone.
	public, private string
}

func newInitiativeLinkFixture(t *testing.T) initiativeLinkFixture {
	t.Helper()
	if os.Getenv("FLOW_TEST_DATABASE_DRIVER") == "" {
		// Two servers need one database file.
		t.Setenv("FLOW_TEST_DATABASE_DRIVER", "sqlite")
		t.Setenv("FLOW_TEST_DATABASE_URL", filepath.Join(t.TempDir(), "links.db"))
	}
	peers := newScalePeerServers(t)
	f := scaleCreateFixture(t, peers.stores[0], peers.servers[0], peers.first)
	key := f.data.Workspace.URLKey
	private := authRequest[domain.Team](t, f.admin, http.MethodPost, f.host.URL+"/api/workspaces/"+key+"/teams", map[string]any{"name": "Private", "key": "PRV", "private": true}, "", http.StatusCreated)
	return initiativeLinkFixture{f, peers, key, f.data.Teams[0].ID, private.ID}
}

func (f initiativeLinkFixture) project(t *testing.T, name, team string) string {
	t.Helper()
	return authRequest[domain.Project](t, f.admin, http.MethodPost, f.host.URL+"/api/projects", map[string]any{"name": name, "teamIds": []string{team}}, f.key, http.StatusCreated).ID
}

func (f initiativeLinkFixture) initiative(t *testing.T, input map[string]any) string {
	t.Helper()
	return authRequest[domain.Initiative](t, f.admin, http.MethodPost, f.host.URL+"/api/initiatives", input, f.key, http.StatusCreated).ID
}

func (f initiativeLinkFixture) patch(t *testing.T, path string, input map[string]any) {
	t.Helper()
	authRequest[any](t, f.admin, http.MethodPatch, f.host.URL+path, input, f.key, http.StatusOK)
}

func (f initiativeLinkFixture) bootstrap(t *testing.T) domain.Bootstrap {
	t.Helper()
	return authRequest[domain.Bootstrap](t, f.admin, http.MethodGet, f.host.URL+"/api/bootstrap", nil, f.key, http.StatusOK)
}

func (f initiativeLinkFixture) epoch(t *testing.T) string {
	t.Helper()
	value, err := f.peers.stores[0].AuthzEpoch(t.Context(), f.data.Workspace.ID)
	if err != nil {
		t.Fatal(err)
	}
	return value
}

// request sends one request without judging its status.
func (f initiativeLinkFixture) request(t *testing.T, client *http.Client, token, method, address, body string) (int, string) {
	t.Helper()
	r, err := http.NewRequestWithContext(t.Context(), method, address, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("X-Workspace-Key", f.key)
	if body != "" {
		r.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	response, err := client.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	return response.StatusCode, string(raw)
}

// An initiative without teams or projects belongs to the whole workspace. A
// link to a private team's project gives it that team's readers, whichever of
// the two records is edited, on every server and without another edit.
func TestInitiativeLinkReaders(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	member, _ := resourceAccessScaleJoin(t, f.scalePlatformFixture, "Member", idgen.New("link-member-")+"@example.test", "member", f.public)
	projects := []string{f.project(t, "First project", f.private), f.project(t, "Second project", f.private)}
	var initiatives []string
	for i := range 3 {
		id := f.initiative(t, map[string]any{"name": fmt.Sprintf("Needle %d", i)})
		authRequest[any](t, f.admin, http.MethodPost, f.host.URL+"/api/initiatives/"+id+"/updates", map[string]any{"body": "Update of " + id, "health": "onTrack"}, f.key, http.StatusCreated)
		initiatives = append(initiatives, id)
	}
	byProject, byInitiative, unlinked := initiatives[0], initiatives[1], initiatives[2]

	readers := []struct{ name, path, want string }{
		{"list", "/api/initiatives?first=100", "{id}"},
		{"detail", "/api/initiatives/{id}", "{id}"},
		{"updates", "/api/initiatives/{id}/updates", "Update of {id}"},
		{"search", "/api/search?q=Needle&types=initiative", "{id}"},
		{"bootstrap", "/api/bootstrap", "{id}"},
	}
	// visible reports whether the member gets the initiative. A server that
	// cannot answer yet is asked again.
	visible := func(address, path, want string) bool {
		t.Helper()
		var status int
		for range 50 {
			var body string
			status, body = f.request(t, member, "", http.MethodGet, address+path, "")
			switch {
			case status == http.StatusOK:
				return strings.Contains(body, want)
			case status == http.StatusForbidden, status == http.StatusNotFound:
				return false
			}
			time.Sleep(100 * time.Millisecond)
		}
		t.Fatalf("GET %s: no answer, status %d", path, status)
		return false
	}
	check := func(when string, want map[string]bool) {
		t.Helper()
		for i, host := range []struct{ name, url string }{{"writing server", f.peers.first.URL}, {"other server", f.peers.second.URL}} {
			limit := time.Now().Add(10 * time.Second)
			for _, reader := range readers {
				for id, expected := range want {
					// The server that wrote hides an initiative at once.
					deadline := limit
					if i == 0 && !expected {
						deadline = time.Now()
					}
					path, text := strings.ReplaceAll(reader.path, "{id}", id), strings.ReplaceAll(reader.want, "{id}", id)
					got := visible(host.url, path, text)
					for got != expected && time.Now().Before(deadline) {
						time.Sleep(100 * time.Millisecond)
						got = visible(host.url, path, text)
					}
					if got != expected {
						t.Errorf("%s, %s, %s: initiative %d visible=%t, want %t", when, host.name, reader.name, slices.Index(initiatives, id), got, expected)
					}
				}
			}
		}
	}
	moves := func(what string, want bool, edit func()) {
		t.Helper()
		before := f.epoch(t)
		edit()
		if moved := f.epoch(t) != before; moved != want {
			t.Errorf("%s: policy epoch moved=%t, want %t", what, moved, want)
		}
	}
	link := func(when string, want bool) {
		t.Helper()
		data := f.bootstrap(t)
		checkInitiativeLink(t, when+", project edit", data, projects[0], byProject, want)
		checkInitiativeLink(t, when+", initiative edit", data, projects[1], byInitiative, want)
	}
	open := map[string]bool{byProject: true, byInitiative: true, unlinked: true}
	closed := map[string]bool{byProject: false, byInitiative: false, unlinked: true}

	check("before the links", open)
	moves("a project edit that adds a link", true, func() {
		f.patch(t, "/api/projects/"+projects[0], map[string]any{"initiatives": []string{byProject}})
	})
	moves("an initiative edit that adds a link", true, func() {
		f.patch(t, "/api/initiatives/"+byInitiative, map[string]any{"projectIds": []string{projects[1]}})
	})
	// No edit of the first initiative has run since its link was stored.
	link("after the links", true)
	check("after the links", closed)

	for i, id := range initiatives {
		f.patch(t, "/api/initiatives/"+id, map[string]any{"name": fmt.Sprintf("Needle renamed %d", i)})
	}
	link("after a later edit of the initiatives", true)
	check("after a later edit of the initiatives", closed)

	moves("a project edit without links", false, func() {
		f.patch(t, "/api/projects/"+projects[0], map[string]any{"summary": "Another summary"})
	})
	moves("a project edit that sends the same links", false, func() {
		f.patch(t, "/api/projects/"+projects[0], map[string]any{"initiatives": []string{byProject}, "summary": "A third summary"})
	})
	link("after other project edits", true)

	moves("a project edit that removes a link", true, func() {
		f.patch(t, "/api/projects/"+projects[0], map[string]any{"initiatives": []string{}})
	})
	moves("an initiative edit that removes a link", true, func() {
		f.patch(t, "/api/initiatives/"+byInitiative, map[string]any{"projectIds": []string{}})
	})
	link("after the removal", false)
	check("after the removal", open)
}

// A caller who is not shown a link of the project cannot send it back, so an
// edit of the project's list leaves that link on both records.
func TestInitiativeLinkKeepsUnseenLinks(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	project := f.project(t, "Shared project", f.public)
	seen := f.initiative(t, map[string]any{"name": "Seen"})
	unseen := f.initiative(t, map[string]any{"name": "Unseen", "leadTeamId": f.private})
	f.patch(t, "/api/projects/"+project, map[string]any{"initiatives": []string{unseen, seen}})
	data := f.bootstrap(t)
	checkInitiativeLink(t, "seen, linked", data, project, seen, true)
	checkInitiativeLink(t, "unseen, linked", data, project, unseen, true)

	token := scaleKey(t, f.scalePlatformFixture, []string{"read", "write"}, []string{f.public})
	if status, _ := f.request(t, http.DefaultClient, token, http.MethodGet, f.host.URL+"/api/initiatives/"+unseen, ""); status == http.StatusOK {
		t.Fatal("the limited key can open the initiative it must not see")
	}
	for range 2 {
		if status, body := f.request(t, http.DefaultClient, token, http.MethodPatch, f.host.URL+"/api/projects/"+project, `{"initiatives":[]}`); status != http.StatusOK {
			t.Fatalf("project edit with a limited key: %d %s", status, body)
		}
		data = f.bootstrap(t)
		checkInitiativeLink(t, "seen, after the limited edit", data, project, seen, false)
		checkInitiativeLink(t, "unseen, after the limited edit", data, project, unseen, true)
	}

	f.patch(t, "/api/projects/"+project, map[string]any{"initiatives": []string{}})
	checkInitiativeLink(t, "unseen, after the administrator's edit", f.bootstrap(t), project, unseen, false)
}

// The same holds for the project list of an initiative: a project the caller is
// not shown stays on both records, whatever list is sent back.
func TestInitiativeLinkKeepsUnseenProjects(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	seen, unseen := f.project(t, "Seen project", f.public), f.project(t, "Unseen project", f.private)
	shared := f.initiative(t, map[string]any{"name": "Shared", "leadTeamId": f.public})
	path := "/api/initiatives/" + shared
	f.patch(t, path, map[string]any{"projectIds": []string{unseen, seen}})
	token := scaleKey(t, f.scalePlatformFixture, []string{"read", "write"}, []string{f.public})
	if status, _ := f.request(t, http.DefaultClient, token, http.MethodGet, f.host.URL+"/api/projects/"+unseen, ""); status == http.StatusOK {
		t.Fatal("the limited key can open the project it must not see")
	}
	for _, edit := range []struct {
		body      string
		seenStays bool
	}{
		{`{"projectIds":["` + seen + `"]}`, true},
		{`{"name":"Shared, renamed"}`, true},
		{`{"projectIds":[]}`, false},
		{`{"projectIds":[]}`, false},
	} {
		if status, body := f.request(t, http.DefaultClient, token, http.MethodPatch, f.host.URL+path, edit.body); status != http.StatusOK {
			t.Fatalf("initiative edit with a limited key, %s: %d %s", edit.body, status, body)
		}
		data := f.bootstrap(t)
		checkInitiativeLink(t, "seen, after "+edit.body, data, seen, shared, edit.seenStays)
		checkInitiativeLink(t, "unseen, after "+edit.body, data, unseen, shared, true)
	}

	// A caller who sees every project can remove any of them.
	for _, kept := range [][]string{{seen}, {unseen}, {}} {
		f.patch(t, path, map[string]any{"projectIds": []string{unseen, seen}})
		data := f.bootstrap(t)
		checkInitiativeLink(t, "seen, linked again", data, seen, shared, true)
		checkInitiativeLink(t, "unseen, linked again", data, unseen, shared, true)
		f.patch(t, path, map[string]any{"projectIds": kept})
		data = f.bootstrap(t)
		when := fmt.Sprintf("after the administrator keeps %d projects", len(kept))
		checkInitiativeLink(t, "seen, "+when, data, seen, shared, slices.Contains(kept, seen))
		checkInitiativeLink(t, "unseen, "+when, data, unseen, shared, slices.Contains(kept, unseen))
	}
}

// changesBeforeWrite runs change before each of the next workspace writes of a
// store: after the request's access was decided and before the write starts.
type changesBeforeWrite struct {
	*coordination.Redis
	writes int
	change func() error
	// after runs once, when a write has committed and before its request goes on.
	after func() error
	err   error
}

func (c *changesBeforeWrite) WithWorkspaceLock(ctx context.Context, workspace string, write func() error) error {
	if c.writes > 0 {
		c.writes--
		c.err = errors.Join(c.err, c.change())
	}
	err := c.Redis.WithWorkspaceLock(ctx, workspace, write)
	if after := c.after; after != nil && err == nil {
		c.after = nil
		c.err = errors.Join(c.err, after())
	}
	return err
}

// Access that changes between the decision about a removal and its write
// counts, on both sides of the link. The link stays when the caller loses the
// record at its other end, and a change that does not concern the caller does
// not refuse the edit.
func TestInitiativeLinkRemovalAccessChange(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	member, user := resourceAccessScaleJoin(t, f.scalePlatformFixture, "Editor", idgen.New("link-editor-")+"@example.test", "member", f.public, f.private)
	_, colleague := resourceAccessScaleJoin(t, f.scalePlatformFixture, "Other", idgen.New("link-other-")+"@example.test", "member", f.public)
	peer, workspaceID := f.peers.stores[1], f.data.Workspace.ID
	setMember := func(team, userID string, joins bool) error {
		before, err := peer.AuthzEpoch(t.Context(), workspaceID)
		if err != nil {
			return err
		}
		if err := peer.SetTeamMembership(t.Context(), workspaceID, team, userID, "member", joins); err != nil {
			return err
		}
		if after, err := peer.AuthzEpoch(t.Context(), workspaceID); err != nil || after == before {
			return fmt.Errorf("the membership change left the policy epoch at %q: %w", after, err)
		}
		return nil
	}
	hook := &changesBeforeWrite{Redis: f.peers.servers[0].coordinator}
	f.peers.stores[0].SetWorkspaceCoordinator(hook)
	// Shared by the subtests: each change has to move the epoch, also when an
	// earlier subtest stopped halfway.
	joins := false
	for _, side := range []struct {
		name, path, list, hidden string
		project, initiative      string
	}{
		{name: "project edit", path: "/api/projects/", list: "initiatives", hidden: "/api/initiatives/",
			project:    f.project(t, "Shared project", f.public),
			initiative: f.initiative(t, map[string]any{"name": "Private", "leadTeamId": f.private})},
		{name: "initiative edit", path: "/api/initiatives/", list: "projectIds", hidden: "/api/projects/",
			project:    f.project(t, "Private project", f.private),
			initiative: f.initiative(t, map[string]any{"name": "Shared", "leadTeamId": f.public})},
	} {
		t.Run(side.name, func(t *testing.T) {
			edited, other := side.project, side.initiative
			if side.list == "projectIds" {
				edited, other = other, edited
			}
			remove := func(when string, writes int, change func() error, linkStays bool) {
				t.Helper()
				f.patch(t, side.path+edited, map[string]any{side.list: []string{other}})
				checkInitiativeLink(t, when+", before", f.bootstrap(t), side.project, side.initiative, true)
				hook.writes, hook.change, hook.err = writes, change, nil
				status, body := f.request(t, member, "", http.MethodPatch, f.host.URL+side.path+edited, `{"`+side.list+`":[]}`)
				if hook.err != nil {
					t.Fatalf("%s: %v", when, hook.err)
				}
				if hook.writes != 0 {
					t.Errorf("%s: the edit was not decided again, %d changes left", when, hook.writes)
				}
				hook.writes = 0
				if status != http.StatusOK {
					t.Errorf("%s: answered %d %s", when, status, body)
				}
				checkInitiativeLink(t, when, f.bootstrap(t), side.project, side.initiative, linkStays)
			}

			remove("unrelated changes", 2, func() error {
				err := setMember(f.public, colleague.ID, joins)
				joins = !joins
				return err
			}, false)
			remove("access lost", 1, func() error { return setMember(f.private, user.ID, false) }, true)
			if status, _ := f.request(t, member, "", http.MethodGet, f.host.URL+side.hidden+other, ""); status == http.StatusOK {
				t.Error("the caller still opens the other record")
			}
			if err := setMember(f.private, user.ID, true); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// Other servers change access without the workspace lock. A change that commits
// after the write first compared the policy epoch counts too: the write
// compares it again when it holds the row, and decides anew.
func TestInitiativeLinkAccessChangeInsideWrite(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	if os.Getenv("FLOW_TEST_DATABASE_DRIVER") == "sqlite" {
		t.Skip("a SQLite write excludes every other one from its start")
	}
	member, user := resourceAccessScaleJoin(t, f.scalePlatformFixture, "Editor", idgen.New("link-editor-")+"@example.test", "member", f.public, f.private)
	peer, workspaceID := f.peers.stores[1], f.data.Workspace.ID
	address, err := url.Parse(f.host.URL)
	if err != nil {
		t.Fatal(err)
	}
	// send runs a request whose write loses the member's private team at its
	// first statement that contains every part of at.
	send := func(t *testing.T, method, path string, input map[string]any, at ...string) (int, string) {
		t.Helper()
		raw, err := json.Marshal(input)
		if err != nil {
			t.Fatal(err)
		}
		var once sync.Once
		left := make(chan error, 1)
		reached := false
		ctx := store.WithSQLStatementObserver(t.Context(), func(query string) {
			if slices.ContainsFunc(at, func(part string) bool { return !strings.Contains(query, part) }) {
				return
			}
			once.Do(func() {
				reached = true
				before, err := peer.AuthzEpoch(context.WithoutCancel(t.Context()), workspaceID)
				if err != nil {
					t.Error(err)
				}
				// Its cleanup waits for the workspace lock of this write.
				go func() { left <- peer.SetTeamMembership(t.Context(), workspaceID, f.private, user.ID, "member", false) }()
				waitForCondition(t, func() bool {
					after, err := peer.AuthzEpoch(t.Context(), workspaceID)
					return err == nil && after != before
				})
			})
		})
		r := httptest.NewRequest(method, f.host.URL+path, bytes.NewReader(raw)).WithContext(ctx)
		r.RemoteAddr = "127.0.0.1:40000"
		r.Header.Set("X-Workspace-Key", f.key)
		r.Header.Set("Content-Type", "application/json")
		for _, cookie := range member.Jar.Cookies(address) {
			r.AddCookie(cookie)
		}
		answer := httptest.NewRecorder()
		f.host.Config.Handler.ServeHTTP(answer, r)
		if !reached {
			t.Fatalf("no statement of the write contains %q: %d %s", at, answer.Code, answer.Body)
		}
		if err := <-left; err != nil {
			t.Fatal(err)
		}
		if err := peer.SetTeamMembership(t.Context(), workspaceID, f.private, user.ID, "member", true); err != nil {
			t.Fatal(err)
		}
		return answer.Code, answer.Body.String()
	}
	t.Run("project edit", func(t *testing.T) {
		project := f.project(t, "Shared project", f.public)
		initiative := f.initiative(t, map[string]any{"name": "Private", "leadTeamId": f.private})
		f.patch(t, "/api/projects/"+project, map[string]any{"initiatives": []string{initiative}})
		if status, body := send(t, http.MethodPatch, "/api/projects/"+project, map[string]any{"initiatives": []string{}}, "FROM workspace_metadata_records", "FOR UPDATE"); status != http.StatusOK {
			t.Errorf("answered %d %s", status, body)
		}
		checkInitiativeLink(t, "access lost", f.bootstrap(t), project, initiative, true)
	})
	t.Run("initiative edit", func(t *testing.T) {
		project := f.project(t, "Private project", f.private)
		initiative := f.initiative(t, map[string]any{"name": "Shared", "leadTeamId": f.public})
		f.patch(t, "/api/initiatives/"+initiative, map[string]any{"projectIds": []string{project}})
		if status, body := send(t, http.MethodPatch, "/api/initiatives/"+initiative, map[string]any{"projectIds": []string{}}, "FROM workspace_metadata_records", "FOR UPDATE"); status != http.StatusOK {
			t.Errorf("answered %d %s", status, body)
		}
		checkInitiativeLink(t, "access lost", f.bootstrap(t), project, initiative, true)
	})
	// The issues of the template are stored before the links.
	t.Run("creation from a template with issues", func(t *testing.T) {
		initiative := f.initiative(t, map[string]any{"name": "Private", "leadTeamId": f.private})
		template := authRequest[domain.ProjectTemplate](t, f.admin, http.MethodPost, f.host.URL+"/api/project-templates", map[string]any{"name": "Issues", "teamIds": []string{f.public},
			"initiativeIds": []string{initiative}, "issues": []map[string]any{{"id": "template-issue", "title": "From the template", "teamId": f.public}}}, f.key, http.StatusCreated)
		name := idgen.New("Created ")
		if status, body := send(t, http.MethodPost, "/api/projects", map[string]any{"name": name, "teamIds": []string{f.public}, "templateId": template.ID}, "SELECT id,data FROM issue_records"); status != http.StatusCreated {
			t.Fatalf("answered %d %s", status, body)
		}
		data := f.bootstrap(t)
		index := slices.IndexFunc(data.Projects, func(project domain.Project) bool { return project.Name == name })
		if index < 0 {
			t.Fatal("the project was not created")
		}
		checkInitiativeLink(t, "access lost", data, data.Projects[index].ID, initiative, false)
	})
}

// Every other way to store a project's links stores them on both records.
// A write that expects the policy epoch of its decision also moves that epoch.
// It has to hold the row before it does, or it would refuse itself each time.
func TestInitiativeLinkWriteMovesItsOwnEpoch(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	project := f.project(t, "Project", f.public)
	authRequest[domain.Document](t, f.admin, http.MethodPost, f.host.URL+"/api/documents", map[string]any{"title": "In the project", "projectIds": []string{project}}, f.key, http.StatusCreated)
	initiative := f.initiative(t, map[string]any{"name": "Initiative"})
	template := authRequest[domain.ProjectTemplate](t, f.admin, http.MethodPost, f.host.URL+"/api/project-templates", map[string]any{"name": "Issues", "teamIds": []string{f.public},
		"initiativeIds": []string{initiative}, "issues": []map[string]any{{"id": "template-issue", "title": "From the template", "teamId": f.public}}}, f.key, http.StatusCreated).ID
	both := []string{f.public, f.private}
	for _, write := range []struct {
		name, method, path string
		input              map[string]any
		linked             bool
	}{
		{"project edit adds a link, teams and dates", http.MethodPatch, "/api/projects/" + project,
			map[string]any{"initiatives": []string{initiative}, "teamIds": both, "startDate": "2027-01-04", "targetDate": "2027-02-01"}, true},
		{"project edit removes the link and a team", http.MethodPatch, "/api/projects/" + project,
			map[string]any{"initiatives": []string{}, "teamIds": []string{f.public}}, false},
		{"initiative edit adds the link and teams", http.MethodPatch, "/api/initiatives/" + initiative,
			map[string]any{"projectIds": []string{project}, "leadTeamId": f.public, "contributingTeamIds": both}, true},
		{"initiative edit removes the link and teams", http.MethodPatch, "/api/initiatives/" + initiative,
			map[string]any{"projectIds": []string{}, "contributingTeamIds": []string{}}, false},
		{"creation with a link", http.MethodPost, "/api/projects",
			map[string]any{"name": "Linked", "teamIds": both, "initiatives": []string{initiative}}, true},
		{"creation from a template with issues", http.MethodPost, "/api/projects",
			map[string]any{"name": "From the template", "teamIds": both, "templateId": template}, true},
	} {
		t.Run(write.name, func(t *testing.T) {
			before, status := f.epoch(t), http.StatusOK
			if write.method == http.MethodPost {
				status = http.StatusCreated
			}
			id := authRequest[struct{ ID string }](t, f.admin, write.method, f.host.URL+write.path, write.input, f.key, status).ID
			if id == initiative {
				id = project
			}
			if f.epoch(t) == before {
				t.Error("the write left the policy epoch alone")
			}
			checkInitiativeLink(t, "after the write", f.bootstrap(t), id, initiative, write.linked)
		})
	}
}

func TestInitiativeLinkWriters(t *testing.T) {
	repository, actor, ctx := newMCPToolTestContext(t)
	service := &server{store: repository, uploadPath: t.TempDir(), authDisabled: true}
	handler := newHandler(service)
	boot := func() domain.Bootstrap {
		t.Helper()
		return requestJSON[domain.Bootstrap](t, handler, http.MethodGet, "/api/bootstrap", nil, http.StatusOK)
	}
	team := boot().Teams[0].ID
	initiative := func(name string) string {
		t.Helper()
		return requestJSON[domain.Initiative](t, handler, http.MethodPost, "/api/initiatives", map[string]any{"name": name}, http.StatusCreated).ID
	}
	create := func(input map[string]any) string {
		t.Helper()
		return requestJSON[domain.Project](t, handler, http.MethodPost, "/api/projects", input, http.StatusCreated).ID
	}
	restore := func(kind, id string) {
		t.Helper()
		for _, entry := range boot().Trash {
			if entry.ResourceType == kind && entry.ResourceID == id {
				requestJSON[any](t, handler, http.MethodPost, "/api/trash/"+entry.ID+"/restore", nil, http.StatusOK)
				return
			}
		}
		t.Fatalf("%s %s is not in the trash", kind, id)
	}

	t.Run("create", func(t *testing.T) {
		linked := initiative("Create")
		project := create(map[string]any{"name": "Created", "teamIds": []string{team}, "initiatives": []string{linked}})
		checkInitiativeLink(t, "create", boot(), project, linked, true)
	})
	t.Run("template", func(t *testing.T) {
		linked := initiative("Template")
		template := requestJSON[domain.ProjectTemplate](t, handler, http.MethodPost, "/api/project-templates", map[string]any{"name": "Links", "teamIds": []string{team}, "initiativeIds": []string{linked}}, http.StatusCreated)
		project := create(map[string]any{"name": "From template", "teamIds": []string{team}, "templateId": template.ID})
		checkInitiativeLink(t, "template", boot(), project, linked, true)
	})
	t.Run("tool", func(t *testing.T) {
		linked := initiative("Tool")
		save := func(args map[string]any) string {
			t.Helper()
			result, err := service.callFlowTool(ctx, actor, "save_project", args)
			if err != nil {
				t.Fatal(err)
			}
			var project domain.Project
			if err := jsonClone(result, &project); err != nil {
				t.Fatal(err)
			}
			return project.ID
		}
		project := save(map[string]any{"name": "Tool project", "setTeams": []any{team}, "setInitiatives": []any{linked}})
		checkInitiativeLink(t, "tool create", boot(), project, linked, true)
		save(map[string]any{"id": project, "removeInitiatives": []any{linked}})
		checkInitiativeLink(t, "tool removal", boot(), project, linked, false)
		save(map[string]any{"id": project, "addInitiatives": []any{linked}})
		checkInitiativeLink(t, "tool edit", boot(), project, linked, true)
	})
	t.Run("removed before the repair", func(t *testing.T) {
		linked := initiative("Removed")
		project := create(map[string]any{"name": "Unlinked project", "teamIds": []string{team}})
		requestJSON[any](t, handler, http.MethodPatch, "/api/initiatives/"+linked, map[string]any{"projectIds": []string{project}}, http.StatusOK)
		checkInitiativeLink(t, "linked from the initiative", boot(), project, linked, true)
		requestJSON[any](t, handler, http.MethodPatch, "/api/projects/"+project, map[string]any{"initiatives": []string{}}, http.StatusOK)
		if err := repository.RepairInitiativeLinks(t.Context()); err != nil {
			t.Fatal(err)
		}
		checkInitiativeLink(t, "repaired", boot(), project, linked, false)
	})
	t.Run("restored project", func(t *testing.T) {
		linked := initiative("Project trash")
		project := create(map[string]any{"name": "Deleted project", "teamIds": []string{team}, "initiatives": []string{linked}})
		requestJSON[any](t, handler, http.MethodDelete, "/api/projects/"+project, nil, http.StatusNoContent)
		requestJSON[any](t, handler, http.MethodPatch, "/api/initiatives/"+linked, map[string]any{"projectIds": []string{}}, http.StatusOK)
		data, ok, readErr := repository.WorkspaceMetadataFieldsContext(workspaceFixtureContext(t.Context()), boot().Workspace.URLKey, "initiatives")
		if item, err := initiativeByID(&data, linked); readErr != nil || !ok || err != nil || len(item.ProjectIDs) != 0 {
			t.Error("expected no stored links after clearing the last project")
		}
		restore("project", project)
		checkInitiativeLink(t, "restored project", boot(), project, linked, true)
	})
	t.Run("restored project without a link the initiative names", func(t *testing.T) {
		linked := initiative("Removed before the trash")
		live := create(map[string]any{"name": "Live", "teamIds": []string{team}, "initiatives": []string{linked}})
		project := create(map[string]any{"name": "Deleted without a link", "teamIds": []string{team}, "initiatives": []string{linked}})
		// Earlier versions stored the removal on the project alone.
		if err := repository.MutateWorkspace(workspaceFixtureContext(t.Context()), boot().Workspace.URLKey, "test.initiative_link", "", nil, func(data *domain.Bootstrap) error {
			stored, err := fullProjectByID(data, project)
			if err == nil {
				stored.Initiatives = []string{}
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		requestJSON[any](t, handler, http.MethodDelete, "/api/projects/"+project, nil, http.StatusNoContent)
		requestJSON[any](t, handler, http.MethodPatch, "/api/initiatives/"+linked, map[string]any{"projectIds": []string{live}}, http.StatusOK)
		restore("project", project)
		requestJSON[any](t, handler, http.MethodPatch, "/api/initiatives/"+linked, map[string]any{"name": "Renamed"}, http.StatusOK)
		data := boot()
		checkInitiativeLink(t, "removed before delete", data, project, linked, false)
		checkInitiativeLink(t, "kept", data, live, linked, true)
		restored, err := fullProjectByID(&data, project)
		if err != nil {
			t.Fatal(err)
		}
		if len(restored.Initiatives) != 0 {
			t.Errorf("the restored project names %v", restored.Initiatives)
		}
	})
	t.Run("restored initiative", func(t *testing.T) {
		linked := initiative("Initiative trash")
		project := create(map[string]any{"name": "Kept project", "teamIds": []string{team}, "initiatives": []string{linked}})
		requestJSON[any](t, handler, http.MethodDelete, "/api/initiatives/"+linked, nil, http.StatusNoContent)
		restore("initiative", linked)
		checkInitiativeLink(t, "restored initiative", boot(), project, linked, true)
	})
	t.Run("restored initiative named by the project alone", func(t *testing.T) {
		data := domain.Bootstrap{Projects: []domain.Project{{ID: "project"}}, Initiatives: []domain.Initiative{{ID: "initiative"}}}
		restoreInitiativeLinks(&data, "initiative", &domain.TrashLinks{ProjectIDs: []string{"project", "deleted"}})
		checkInitiativeLink(t, "one-sided trash entry", data, "project", "initiative", true)
		if got := data.Initiatives[0].ProjectIDs; len(got) != 1 {
			t.Errorf("the restored initiative names %v", got)
		}
	})
}

func TestInitiativeLinkImport(t *testing.T) {
	data := domain.Bootstrap{
		Teams:             []domain.Team{{ID: "team"}},
		Projects:          []domain.Project{{ID: "existing", TeamIDs: []string{"team"}, Initiatives: []string{"kept"}}},
		Initiatives:       []domain.Initiative{{ID: "kept", ProjectIDs: []string{"existing"}}},
		ProjectUpdates:    map[string][]domain.ProjectUpdate{},
		InitiativeUpdates: map[string][]domain.InitiativeUpdate{},
	}
	// Each source link is stored on one record only.
	bundle := domain.MigrationBundle{
		Projects: []domain.Project{{ID: "source-mapped", Name: "Mapped", Initiatives: []string{"source-initiative"}}, {ID: "source-new", Name: "New"}},
		Initiatives: []domain.Initiative{
			{ID: "source-initiative", Name: "Named by the project"},
			{ID: "source-second", Name: "Names the project", ProjectIDs: []string{"source-new"}},
		},
	}
	job := domain.MigrationJob{Mappings: []domain.MigrationEntityMapping{{EntityType: "project", SourceID: "source-mapped", TargetID: "existing", Action: "map"}}}
	if err := applyFlowMigration(&data, &job, bundle, "team"); err != nil {
		t.Fatal(err)
	}
	target := func(kind, source string) string {
		t.Helper()
		for _, mapping := range job.Mappings {
			if mapping.EntityType == kind && mapping.SourceID == source {
				return mapping.TargetID
			}
		}
		t.Fatalf("%s %s was not imported", kind, source)
		return ""
	}
	checkInitiativeLink(t, "existing link", data, "existing", "kept", true)
	checkInitiativeLink(t, "link of a mapped project", data, "existing", target("initiative", "source-initiative"), true)
	checkInitiativeLink(t, "link of a new project", data, target("project", "source-new"), target("initiative", "source-second"), true)
}

// The maintenance worker completes the links that only a project holds as it
// starts, and leaves a removal stored on the project alone as it is.
func TestInitiativeLinksCompletedAtStart(t *testing.T) {
	repository, err := store.OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repository.Close()
	service := &server{store: repository, uploadPath: t.TempDir(), authDisabled: true}
	key := repository.Bootstrap().Workspace.URLKey
	if err := repository.MutateWorkspace(workspaceFixtureContext(t.Context()), key, "test.initiative_link", "", nil, func(data *domain.Bootstrap) error {
		data.Projects = append(data.Projects, domain.Project{ID: "start-project", Name: "Project", Initiatives: []string{"start-initiative"}})
		data.Initiatives = append(data.Initiatives, domain.Initiative{ID: "start-initiative", Name: "Initiative", ProjectIDs: []string{}},
			domain.Initiative{ID: "start-removed", Name: "Removed", ProjectIDs: []string{"start-project"}})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		service.runStorageMaintenance(store.WithColdWork(ctx, "storage-maintenance"), time.Hour)
	}()
	defer func() { cancel(); <-done }()
	waitForCondition(t, func() bool {
		data := repository.Bootstrap()
		initiative, err := initiativeByID(&data, "start-initiative")
		return err == nil && slices.Contains(initiative.ProjectIDs, "start-project")
	})
	data := repository.Bootstrap()
	checkInitiativeLink(t, "after the start", data, "start-project", "start-initiative", true)
	project, err := fullProjectByID(&data, "start-project")
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(project.Initiatives, "start-removed") {
		t.Error("the start put a removed link back on the project")
	}
}
