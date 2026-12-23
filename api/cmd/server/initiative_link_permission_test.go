package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

const workspaceRoleRefusal = "Your workspace role cannot perform this action"

func (f initiativeLinkFixture) initiativePermission(t *testing.T, value string) {
	t.Helper()
	f.patch(t, "/api/workspace/preferences", map[string]any{"initiativePermission": value})
}

func (f initiativeLinkFixture) template(t *testing.T, initiatives ...string) string {
	t.Helper()
	return authRequest[domain.ProjectTemplate](t, f.admin, http.MethodPost, f.host.URL+"/api/project-templates", map[string]any{"name": "Links", "teamIds": []string{f.public}, "initiativeIds": initiatives}, f.key, http.StatusCreated).ID
}

// linkEditor sends project writes of one caller and compares what is stored.
type linkEditor struct {
	initiativeLinkFixture
	client *http.Client
	token  string
}

func (e linkEditor) send(t *testing.T, method, path string, input map[string]any) (int, string) {
	t.Helper()
	raw, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	return e.request(t, e.client, e.token, method, e.host.URL+path, string(raw))
}

// edit sends the list with another field, and checks the answer and that the
// field and the list were stored together or not at all.
func (e linkEditor) edit(t *testing.T, when, project string, sent, want []string, status int, message string) {
	t.Helper()
	stored := func() domain.Project {
		t.Helper()
		data := e.bootstrap(t)
		project, err := fullProjectByID(&data, project)
		if err != nil {
			t.Fatal(err)
		}
		for _, initiative := range data.Initiatives {
			if slices.Contains(project.Initiatives, initiative.ID) != slices.Contains(initiative.ProjectIDs, project.ID) {
				t.Errorf("%s: the project names %v and initiative %s names %v", when, project.Initiatives, initiative.ID, initiative.ProjectIDs)
			}
		}
		return *project
	}
	before, summary := stored(), idgen.New("Summary ")
	got, body := e.send(t, http.MethodPatch, "/api/projects/"+project, map[string]any{"initiatives": sent, "summary": summary})
	if got != status || !strings.Contains(body, message) {
		t.Errorf("%s: answered %d %s, want %d %s", when, got, body, status, message)
	}
	after := stored()
	if status != http.StatusOK {
		want, summary = before.Initiatives, before.Summary
	}
	if !slices.Equal(after.Initiatives, want) || after.Summary != summary {
		t.Errorf("%s: stored %v %q, want %v %q", when, after.Initiatives, after.Summary, want, summary)
	}
}

// create sends a new project and checks the answer and its links.
func (e linkEditor) create(t *testing.T, when string, input map[string]any, want []string, status int, message string) {
	t.Helper()
	name := idgen.New("Created ")
	input["name"], input["teamIds"] = name, []string{e.public}
	got, body := e.send(t, http.MethodPost, "/api/projects", input)
	if got != status || !strings.Contains(body, message) {
		t.Errorf("%s: answered %d %s, want %d %s", when, got, body, status, message)
	}
	data := e.bootstrap(t)
	index := slices.IndexFunc(data.Projects, func(project domain.Project) bool { return project.Name == name })
	if (index >= 0) != (status == http.StatusCreated) {
		t.Errorf("%s: stored=%t", when, index >= 0)
	}
	if index < 0 {
		return
	}
	project := data.Projects[index]
	if !slices.Equal(project.Initiatives, want) {
		t.Errorf("%s: the project names %v, want %v", when, project.Initiatives, want)
	}
	for _, initiative := range data.Initiatives {
		if slices.Contains(initiative.ProjectIDs, project.ID) != slices.Contains(want, initiative.ID) {
			t.Errorf("%s: initiative %s names %v", when, initiative.ID, initiative.ProjectIDs)
		}
	}
}

// A project edit that adds or removes an initiative link needs the workspace
// permission of an initiative edit. Other project edits do not.
func TestInitiativeLinkPermission(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	client, _ := resourceAccessScaleJoin(t, f.scalePlatformFixture, "Member", idgen.New("link-member-")+"@example.test", "member", f.public)
	member, admin := linkEditor{f, client, ""}, linkEditor{f, f.admin, ""}
	project := f.project(t, "Shared project", f.public)
	first, second := f.initiative(t, map[string]any{"name": "First"}), f.initiative(t, map[string]any{"name": "Second"})
	hidden := f.initiative(t, map[string]any{"name": "Hidden", "leadTeamId": f.private})
	template := f.template(t, first, hidden)
	const ok, created, refused = http.StatusOK, http.StatusCreated, http.StatusForbidden

	member.edit(t, "member adds by default", project, []string{first}, []string{first}, ok, "")
	member.edit(t, "member removes by default", project, []string{}, []string{}, ok, "")
	member.create(t, "member creates by default", map[string]any{"initiatives": []string{first}}, []string{first}, created, "")
	member.create(t, "member uses a template by default", map[string]any{"templateId": template}, []string{first}, created, "")

	admin.edit(t, "admin links", project, []string{hidden, first}, []string{hidden, first}, ok, "")
	f.initiativePermission(t, "admins")
	member.edit(t, "member adds", project, []string{first, second}, nil, refused, workspaceRoleRefusal)
	member.edit(t, "member removes", project, []string{}, nil, refused, workspaceRoleRefusal)
	member.edit(t, "member replaces", project, []string{second}, nil, refused, workspaceRoleRefusal)
	member.edit(t, "member sends the shown links back", project, []string{first}, []string{hidden, first}, ok, "")
	member.create(t, "member creates with a link", map[string]any{"initiatives": []string{second}}, nil, refused, workspaceRoleRefusal)
	member.create(t, "member creates without a link", map[string]any{"initiatives": []string{}}, []string{}, created, "")
	member.create(t, "member uses a template", map[string]any{"templateId": template}, []string{}, created, "")
	if status, body := member.send(t, http.MethodPatch, "/api/projects/"+project, map[string]any{"summary": "Without the list"}); status != ok {
		t.Errorf("member edits another field: %d %s", status, body)
	}
	if status, body := member.send(t, http.MethodPatch, "/api/initiatives/"+first, map[string]any{"projectIds": []string{}}); status != refused || !strings.Contains(body, workspaceRoleRefusal) {
		t.Errorf("member edits the initiative: %d %s", status, body)
	}
	admin.edit(t, "admin adds and removes", project, []string{hidden, second}, []string{hidden, second}, ok, "")
	admin.create(t, "admin uses a template", map[string]any{"templateId": template}, []string{first, hidden}, created, "")
	f.initiativePermission(t, "members")
	member.edit(t, "member removes again, the hidden link stays", project, []string{}, []string{hidden}, ok, "")

	f.patch(t, "/api/workspace/preferences", map[string]any{"featureFlags": map[string]bool{"initiatives": false}})
	member.edit(t, "initiatives are off", project, []string{first}, nil, http.StatusBadRequest, "initiatives are disabled")
}

// application installs an application in the public team and returns its key.
func (f initiativeLinkFixture) application(t *testing.T, scopes ...string) (string, domain.APIKey) {
	t.Helper()
	return f.applicationIn(t, []string{f.public}, scopes...)
}

// applicationIn installs an application in the teams and returns its key.
func (f initiativeLinkFixture) applicationIn(t *testing.T, teams []string, scopes ...string) (string, domain.APIKey) {
	t.Helper()
	ctx, secret := workspaceFixtureContext(t.Context()), idgen.New("link-token-")
	app, err := f.repository.InstallApplication(ctx, f.key, domain.ApplicationInstallation{ClientID: idgen.New("link-app-"), Name: "Link app", Active: true, InstalledBy: f.data.Viewer.ID, TeamIDs: teams, Scopes: scopes}, "")
	if err != nil {
		t.Fatal(err)
	}
	f.resources.appUsers = append(f.resources.appUsers, struct{ workspace, id string }{f.key, app.UserID})
	key := domain.APIKey{ID: idgen.New("link-key-"), Name: "Link key", CreatorID: f.data.Viewer.ID, SubjectUserID: app.UserID, OAuthClientID: app.ClientID, Actor: "app", SecretHash: secretHash(secret), TeamRestriction: "selected", TeamIDs: teams, Scopes: scopes}
	if err := f.repository.MutateWorkspace(ctx, f.key, "test.scope_key", key.ID, nil, func(data *domain.Bootstrap) error {
		data.APIKeys = append(data.APIKeys, key)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return secret, key
}

// An application's key needs the scope of an initiative edit, and the person an
// application acts for needs the permission too.
func TestInitiativeLinkPermissionOfApplications(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	project := f.project(t, "Shared project", f.public)
	first, second := f.initiative(t, map[string]any{"name": "First"}), f.initiative(t, map[string]any{"name": "Second"})
	f.patch(t, "/api/projects/"+project, map[string]any{"initiatives": []string{first}})
	readToken, _ := f.application(t, "read", "write", "initiative:read")
	writeToken, writeKey := f.application(t, "read", "write", "initiative:write")
	const message = "You don't have permission to perform this action"

	reader, writer := linkEditor{f, http.DefaultClient, readToken}, linkEditor{f, http.DefaultClient, writeToken}
	reader.edit(t, "read scope adds", project, []string{first, second}, nil, http.StatusForbidden, message)
	reader.edit(t, "read scope removes", project, []string{}, nil, http.StatusForbidden, message)
	reader.edit(t, "read scope sends the same links", project, []string{first}, []string{first}, http.StatusOK, "")
	reader.create(t, "read scope creates", map[string]any{"initiatives": []string{first}}, nil, http.StatusForbidden, message)
	writer.edit(t, "write scope adds and removes", project, []string{second}, []string{second}, http.StatusOK, "")

	service := f.peers.servers[0]
	readCtx, finish := beginMetadataOutputReads(t.Context())
	defer finish()
	application, err := f.repository.UserByID(readCtx, writeKey.SubjectUserID)
	if err != nil {
		t.Fatal(err)
	}
	_, guest := resourceAccessScaleJoin(t, f.scalePlatformFixture, "Guest", idgen.New("link-guest-")+"@example.test", "guest", f.public)
	_, member := resourceAccessScaleJoin(t, f.scalePlatformFixture, "Member", idgen.New("link-member-")+"@example.test", "member", f.public)
	remove := func(requester string) error {
		actor := mcpActor{WorkspaceKey: f.key, User: application, APIKey: writeKey, AuthorizationUserID: requester}
		ctx := context.WithValue(t.Context(), authUserContextKey{}, actor.User)
		ctx = context.WithValue(ctx, apiKeyContextKey{}, actor.APIKey)
		ctx = context.WithValue(ctx, workspaceKeyContextKey{}, actor.WorkspaceKey)
		_, err := service.callFlowTool(store.ContextWithActor(ctx, actor.User), actor, "save_project", map[string]any{"id": project, "removeInitiatives": []any{second}})
		return err
	}
	refuse := func(when, requester, message string) {
		t.Helper()
		if err := remove(requester); err == nil || !strings.Contains(err.Error(), message) {
			t.Errorf("a removal for %s: %v", when, err)
		}
		checkInitiativeLink(t, "after the removal for "+when, f.bootstrap(t), project, second, true)
	}
	// A guest is not shown initiatives, so the tool does not find the one named.
	refuse("a guest", guest.ID, "not found")
	f.initiativePermission(t, "admins")
	refuse("a member", member.ID, workspaceRoleRefusal)
	writer.edit(t, "an application alone", project, []string{first}, nil, http.StatusForbidden, workspaceRoleRefusal)
	if err := remove(f.data.Viewer.ID); err != nil {
		t.Errorf("a removal for an administrator: %v", err)
	}
	checkInitiativeLink(t, "after the administrator's removal", f.bootstrap(t), project, second, false)
}

// A permission or a link that changes between the decision and the write
// counts, and a change that does not concern the caller refuses nothing.
func TestInitiativeLinkPermissionChange(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	client, _ := resourceAccessScaleJoin(t, f.scalePlatformFixture, "Member", idgen.New("link-member-")+"@example.test", "member", f.public)
	_, colleague := resourceAccessScaleJoin(t, f.scalePlatformFixture, "Other", idgen.New("link-other-")+"@example.test", "member", f.public)
	member := linkEditor{f, client, ""}
	project := f.project(t, "Shared project", f.public)
	first, second := f.initiative(t, map[string]any{"name": "First"}), f.initiative(t, map[string]any{"name": "Second"})
	template := f.template(t, first)
	hook := &changesBeforeWrite{Redis: f.peers.servers[0].coordinator}
	f.peers.stores[0].SetWorkspaceCoordinator(hook)
	// The change is made by the other server, before the write takes the lock.
	other := func(path, body string) func() error {
		return func() error {
			before := f.epoch(t)
			if status, answer := f.request(t, f.admin, "", http.MethodPatch, f.peers.second.URL+path, body); status != http.StatusOK {
				return fmt.Errorf("%s: %d %s", path, status, answer)
			}
			if f.epoch(t) == before {
				return fmt.Errorf("%s left the policy epoch at %s", path, before)
			}
			return nil
		}
	}
	during := func(writes int, change func() error, write func()) {
		t.Helper()
		hook.writes, hook.change, hook.err = writes, change, nil
		write()
		if hook.err != nil || hook.writes != 0 {
			t.Errorf("%d changes left: %v", hook.writes, hook.err)
		}
		hook.writes = 0
	}
	limited := other("/api/workspace/preferences", `{"initiativePermission":"admins"}`)
	joins := false
	unrelated := func() error {
		err := f.peers.stores[1].SetTeamMembership(t.Context(), f.data.Workspace.ID, f.public, colleague.ID, "member", joins)
		joins = !joins
		return err
	}
	const refused = http.StatusForbidden

	during(2, unrelated, func() {
		member.edit(t, "unrelated changes during an addition", project, []string{first}, []string{first}, http.StatusOK, "")
	})
	during(2, unrelated, func() {
		member.create(t, "unrelated changes during a creation", map[string]any{"initiatives": []string{first}}, []string{first}, http.StatusCreated, "")
	})
	during(2, unrelated, func() {
		member.create(t, "unrelated changes during a creation from a template", map[string]any{"templateId": template}, []string{first}, http.StatusCreated, "")
	})
	for _, write := range []struct {
		name string
		run  func(when string)
	}{
		{"addition", func(when string) {
			member.edit(t, when, project, []string{first, second}, nil, refused, workspaceRoleRefusal)
		}},
		{"removal", func(when string) {
			member.edit(t, when, project, []string{}, nil, refused, workspaceRoleRefusal)
		}},
		{"creation", func(when string) {
			member.create(t, when, map[string]any{"initiatives": []string{first}}, nil, refused, workspaceRoleRefusal)
		}},
		{"creation from a template", func(when string) {
			member.create(t, when, map[string]any{"templateId": template}, []string{}, http.StatusCreated, "")
		}},
	} {
		f.initiativePermission(t, "members")
		during(1, limited, func() { write.run("permission lost during the " + write.name) })
	}

	// The caller sends back a link that another edit has just removed.
	f.initiativePermission(t, "admins")
	during(1, other("/api/projects/"+project, `{"initiatives":[]}`), func() {
		if status, body := member.send(t, http.MethodPatch, "/api/projects/"+project, map[string]any{"initiatives": []string{first}}); status != refused {
			t.Errorf("the removed link sent back: %d %s", status, body)
		}
	})
	checkInitiativeLink(t, "the removed link sent back", f.bootstrap(t), project, first, false)

	// The same for a link that only the project names, as a server of an
	// earlier version stores it. Its removal leaves the policy epoch alone.
	projectOnly := func(initiatives ...string) error {
		before := f.epoch(t)
		err := f.peers.stores[1].MutateWorkspace(workspaceFixtureContext(t.Context()), f.key, "test.project_links", project, nil, func(data *domain.Bootstrap) error {
			stored, err := fullProjectByID(data, project)
			if err == nil {
				stored.Initiatives = initiatives
			}
			return err
		})
		if err == nil && f.epoch(t) != before {
			err = fmt.Errorf("a project's own list moved the policy epoch")
		}
		return err
	}
	if err := projectOnly(first); err != nil {
		t.Fatal(err)
	}
	during(1, func() error { return projectOnly() }, func() {
		if status, body := member.send(t, http.MethodPatch, "/api/projects/"+project, map[string]any{"initiatives": []string{first}}); status != refused {
			t.Errorf("the link removed on the project alone sent back: %d %s", status, body)
		}
	})
	checkInitiativeLink(t, "the link removed on the project alone sent back", f.bootstrap(t), project, first, false)

	// With the permission the edit is decided again and adds the link.
	f.initiativePermission(t, "members")
	if err := projectOnly(first); err != nil {
		t.Fatal(err)
	}
	during(1, func() error { return projectOnly() }, func() {
		if status, body := member.send(t, http.MethodPatch, "/api/projects/"+project, map[string]any{"initiatives": []string{first}}); status != http.StatusOK {
			t.Errorf("the removed link sent back with the permission: %d %s", status, body)
		}
	})
	checkInitiativeLink(t, "the removed link sent back with the permission", f.bootstrap(t), project, first, true)

	// A third refused write asks the client to try again, whatever moved. One
	// write can take the lock more than once, so every lock meets a change.
	f.patch(t, "/api/projects/"+project, map[string]any{"initiatives": []string{}})
	if err := projectOnly(first); err != nil {
		t.Fatal(err)
	}
	change := func() error { return projectOnly() }
	const locks = 20
	during(locks, func() error {
		err := change()
		change = unrelated
		return err
	}, func() {
		r, err := http.NewRequestWithContext(t.Context(), http.MethodPatch, f.host.URL+"/api/projects/"+project, strings.NewReader(`{"initiatives":["`+first+`"]}`))
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("X-Workspace-Key", f.key)
		r.Header.Set("Content-Type", "application/json")
		answer, err := client.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		answer.Body.Close()
		if answer.StatusCode != http.StatusServiceUnavailable || answer.Header.Get("Retry-After") == "" {
			t.Errorf("a change before each write: %d, Retry-After %q", answer.StatusCode, answer.Header.Get("Retry-After"))
		}
		if hook.writes == 0 || hook.writes > locks-3 {
			t.Errorf("the edit took the lock %d times", locks-hook.writes)
		}
		hook.writes = 0
	})
	checkInitiativeLink(t, "a change before each write", f.bootstrap(t), project, first, false)
}
