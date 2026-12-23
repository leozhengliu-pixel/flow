package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

// An application that acts for a person shows the person's view of a record. What
// only the application is shown stays, and no answer names it.
func TestRecordEditForPersonKeepsUnseen(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	public, private := f.public, f.private
	other := authRequest[domain.Team](t, f.admin, http.MethodPost, f.host.URL+"/api/workspaces/"+f.key+"/teams", map[string]any{"name": "Second", "key": "SEC"}, "", http.StatusCreated).ID
	_, member := resourceAccessScaleJoin(t, f.scalePlatformFixture, "Member", idgen.New("view-member-")+"@example.test", "member", public, other)
	_, key := f.applicationIn(t, []string{public, private, other}, "read", "write", "initiative:write")
	service := f.peers.servers[0]
	readCtx, finish := beginMetadataOutputReads(t.Context())
	defer finish()
	application, err := f.repository.UserByID(readCtx, key.SubjectUserID)
	if err != nil {
		t.Fatal(err)
	}
	hiddenProject, shownProject, secondProject := f.project(t, "Private project", private), f.project(t, "Shown project", public), f.project(t, "Second project", public)
	initiative := func(name, project string, input map[string]any) string {
		t.Helper()
		fields := map[string]any{"name": name, "projectIds": []string{project}}
		for field, value := range input {
			fields[field] = value
		}
		return f.initiative(t, fields)
	}
	hidden := initiative("Private initiative", hiddenProject, map[string]any{"leadTeamId": private})
	shown, second := initiative("Shown initiative", shownProject, nil), initiative("Second initiative", shownProject, nil)

	contextFor := func(requester string) (context.Context, mcpActor) {
		actor := mcpActor{WorkspaceKey: f.key, User: application, APIKey: key, AuthorizationUserID: requester}
		return mcpRouteContext(t.Context(), actor), actor
	}
	check := func(when string, result any, err error) {
		t.Helper()
		raw, _ := json.Marshal(result)
		if err != nil {
			t.Fatalf("%s: %v", when, err)
		}
		for _, id := range []string{hidden, hiddenProject, private} {
			if strings.Contains(string(raw), id) {
				t.Errorf("%s: the answer names %s: %s", when, id, raw)
			}
		}
	}
	tool := func(when, name string, args map[string]any) {
		t.Helper()
		ctx, actor := contextFor(member.ID)
		result, err := service.callFlowTool(ctx, actor, name, args)
		check(when, result, err)
	}
	stored := func(when string, got []string, want ...string) {
		t.Helper()
		if !slices.Equal(got, want) {
			t.Errorf("%s: stored %v, want %v", when, got, want)
		}
	}
	projectLinks := func(id string) []string {
		t.Helper()
		data := f.bootstrap(t)
		project, err := fullProjectByID(&data, id)
		if err != nil {
			t.Fatal(err)
		}
		return project.Initiatives
	}

	project := f.project(t, "Shared project", public)
	f.patch(t, "/api/projects/"+project, map[string]any{"teamIds": []string{private, public}, "initiatives": []string{hidden, shown}})
	tool("project: a new summary", "save_project", map[string]any{"id": project, "summary": "Changed"})
	tool("project: sets the initiatives", "save_project", map[string]any{"id": project, "setInitiatives": []any{second}})
	stored("project: sets the initiatives", projectLinks(project), hidden, second)
	tool("project: removes an initiative", "save_project", map[string]any{"id": project, "removeInitiatives": []any{second}})
	stored("project: removes an initiative", projectLinks(project), hidden)
	tool("project: adds an initiative", "save_project", map[string]any{"id": project, "addInitiatives": []any{shown}})
	stored("project: adds an initiative", projectLinks(project), hidden, shown)
	tool("project: sets the teams", "save_project", map[string]any{"id": project, "setTeams": []any{other}})
	stored("project: sets the teams", f.projectTeams(t, project), private, other)

	child := initiative("Child", shownProject, nil)
	f.patch(t, "/api/initiatives/"+child, map[string]any{"projectIds": []string{hiddenProject, shownProject}, "contributingTeamIds": []string{private, public}, "parentInitiativeIds": []string{hidden, shown}})
	tool("initiative: a new summary", "save_initiative", map[string]any{"id": child, "summary": "Changed"})
	tool("initiative: sets the parents", "save_initiative", map[string]any{"id": child, "parentInitiatives": []any{second}})
	stored("initiative: sets the parents", f.storedInitiative(t, child).ParentInitiativeIDs, hidden, second)
	tool("initiative: removes the parents", "save_initiative", map[string]any{"id": child, "parentInitiatives": []any{}})
	stored("initiative: removes the parents", f.storedInitiative(t, child).ParentInitiativeIDs, hidden)

	// The tools do not send an initiative's teams and projects; the route that
	// they call takes them.
	route := func(requester string, input map[string]any) (any, error) {
		t.Helper()
		ctx, actor := contextFor(requester)
		ctx, finish := beginMetadataOutputReads(ctx)
		defer finish()
		actor, err := service.internalToolActor(ctx, actor)
		if err != nil {
			t.Fatal(err)
		}
		ctx = context.WithValue(mcpRouteContext(ctx, actor), internalRequesterAuthorizationKey{}, internalRequesterAuthorization{service: service, actor: actor})
		return service.invokeMCPRouteFor(store.WithColdWork(ctx, "flow tool"), actor, http.MethodPatch, "/api/initiatives/"+child, map[string]string{"id": child}, input, service.updateInitiative)
	}
	result, err := route(member.ID, map[string]any{"projectIds": []string{secondProject}})
	check("initiative: sets the projects", result, err)
	stored("initiative: sets the projects", f.storedInitiative(t, child).ProjectIDs, hiddenProject, secondProject)
	result, err = route(member.ID, map[string]any{"contributingTeamIds": []string{other}})
	check("initiative: sets the teams", result, err)
	stored("initiative: sets the teams", f.contributingTeams(t, child), private, other)

	// For a person who is shown everything the application takes it away.
	for _, input := range []map[string]any{{"projectIds": []string{secondProject}}, {"contributingTeamIds": []string{other}}, {"parentInitiativeIds": []string{second}}} {
		if _, err := route(f.data.Viewer.ID, input); err != nil {
			t.Fatalf("for the administrator %v: %v", input, err)
		}
	}
	after := f.storedInitiative(t, child)
	stored("for the administrator: projects", after.ProjectIDs, secondProject)
	stored("for the administrator: teams", after.ContributingTeamIDs, other)
	stored("for the administrator: parents", after.ParentInitiativeIDs, second)
	ctx, actor := contextFor(f.data.Viewer.ID)
	if _, err := service.callFlowTool(ctx, actor, "save_project", map[string]any{"id": project, "setInitiatives": []any{shown}}); err != nil {
		t.Fatal(err)
	}
	stored("for the administrator: initiatives", projectLinks(project), shown)
}

// A person who loses the membership after the request was authorized does not
// edit the record any more, whatever the edit changes.
func TestRecordEditAfterMembershipEnds(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	project, initiative := f.project(t, "Shared project", f.public), f.initiative(t, map[string]any{"name": "Shared initiative"})
	service := f.peers.servers[0]
	for _, end := range []struct {
		when   string
		change func(user domain.User) error
	}{
		{"suspended", func(user domain.User) error {
			return f.repository.SuspendMember(t.Context(), f.data.Workspace.ID, user.ID)
		}},
		{"removed", func(user domain.User) error {
			return f.repository.RemoveMember(t.Context(), f.data.Workspace.ID, user.ID)
		}},
	} {
		_, user := resourceAccessScaleJoin(t, f.scalePlatformFixture, "Member", idgen.New("ended-")+"@example.test", "member", f.public)
		edit := func(path, id, summary string, handler http.HandlerFunc) int {
			t.Helper()
			raw, _ := json.Marshal(map[string]any{"summary": summary})
			ctx := context.WithValue(store.ContextWithActor(t.Context(), user), authUserContextKey{}, user)
			ctx = context.WithValue(ctx, workspaceKeyContextKey{}, f.key)
			r := httptest.NewRequest(http.MethodPatch, path+id, bytes.NewReader(raw)).WithContext(store.WithColdWork(ctx, "flow tool"))
			r.SetPathValue("id", id)
			w := httptest.NewRecorder()
			handler(w, r)
			return w.Code
		}
		for _, record := range []struct {
			path, id string
			handler  http.HandlerFunc
		}{{"/api/projects/", project, service.updateProject}, {"/api/initiatives/", initiative, service.updateInitiative}} {
			if status := edit(record.path, record.id, "By a member", record.handler); status != http.StatusOK {
				t.Fatalf("%s before: %d", record.path, status)
			}
		}
		if err := end.change(user); err != nil {
			t.Fatal(err)
		}
		for _, record := range []struct {
			path, id string
			handler  http.HandlerFunc
		}{{"/api/projects/", project, service.updateProject}, {"/api/initiatives/", initiative, service.updateInitiative}} {
			if status := edit(record.path, record.id, "Afterwards", record.handler); status != http.StatusForbidden {
				t.Errorf("%s %s: %d", record.path, end.when, status)
			}
		}
	}
	data := f.bootstrap(t)
	stored, err := fullProjectByID(&data, project)
	if err != nil || stored.Summary != "By a member" || f.storedInitiative(t, initiative).Summary != "By a member" {
		t.Errorf("stored %q and %q (%v)", stored.Summary, f.storedInitiative(t, initiative).Summary, err)
	}
}

// The answer to a project edit names the initiatives and the dependencies that
// reading the project names.
func TestProjectEditAnswersWithShownLinks(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	hiddenProject, shownProject := f.project(t, "Private project", f.private), f.project(t, "Shown project", f.public)
	hidden := f.initiative(t, map[string]any{"name": "Private initiative", "leadTeamId": f.private})
	shown := f.initiative(t, map[string]any{"name": "Shown initiative"})
	other := authRequest[domain.Team](t, f.admin, http.MethodPost, f.host.URL+"/api/workspaces/"+f.key+"/teams", map[string]any{"name": "Second", "key": "SEC"}, "", http.StatusCreated).ID
	member, _ := resourceAccessScaleJoin(t, f.scalePlatformFixture, "Member", idgen.New("shown-member-")+"@example.test", "member", f.public, other)
	limited := scaleKey(t, f.scalePlatformFixture, []string{"read", "write"}, []string{f.public, other})
	application, _ := f.application(t, "read", "write")
	for _, caller := range []struct {
		who string
		linkEditor
		initiatives, dependencies []string
	}{
		{"a member", linkEditor{f, member, ""}, nil, []string{shownProject}},
		{"a limited key", linkEditor{f, http.DefaultClient, limited}, []string{shown}, []string{shownProject}},
		{"an application without the initiative scope", linkEditor{f, http.DefaultClient, application}, []string{}, []string{shownProject}},
		{"the administrator", linkEditor{f, f.admin, ""}, []string{hidden, shown}, []string{hiddenProject, shownProject}},
	} {
		project := f.project(t, "Shared project", f.public)
		f.patch(t, "/api/projects/"+project, map[string]any{"teamIds": []string{f.private, f.public}, "initiatives": []string{hidden, shown}, "dependencyIds": []string{hiddenProject, shownProject}})
		edits := []map[string]any{{"summary": "Changed"}, {"summary": "Changed"}}
		if caller.who != "an application without the initiative scope" {
			edits = append(edits, map[string]any{"teamIds": []string{f.public, other}}) // Moves the policy epoch.
		}
		for _, input := range edits {
			var answer, read domain.Project
			status, body := caller.send(t, http.MethodPatch, "/api/projects/"+project, input)
			if err := json.Unmarshal([]byte(body), &answer); status != http.StatusOK || err != nil {
				t.Fatalf("%s sends %v: %d %s (%v)", caller.who, input, status, body, err)
			}
			status, body = caller.send(t, http.MethodGet, "/api/projects/"+project, nil)
			if err := json.Unmarshal([]byte(body), &read); status != http.StatusOK || err != nil {
				t.Fatalf("%s reads: %d %s (%v)", caller.who, status, body, err)
			}
			if !slices.Equal(answer.Initiatives, read.Initiatives) || caller.initiatives != nil && !slices.Equal(answer.Initiatives, caller.initiatives) {
				t.Errorf("%s sends %v: answered the initiatives %v, reads %v, want %v", caller.who, input, answer.Initiatives, read.Initiatives, caller.initiatives)
			}
			if !slices.Equal(answer.DependencyIDs, read.DependencyIDs) || !slices.Equal(answer.DependencyIDs, caller.dependencies) {
				t.Errorf("%s sends %v: answered the dependencies %v, reads %v, want %v", caller.who, input, answer.DependencyIDs, read.DependencyIDs, caller.dependencies)
			}
		}
	}
}

// An edit may end the caller's own access to the project. The answer then leaves
// the lists out instead of calling them empty.
func TestProjectEditAnswersWithoutUnreadLinks(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	dependency, shown := f.project(t, "Shown project", f.public), f.initiative(t, map[string]any{"name": "Shown initiative"})
	project := f.project(t, "Shared project", f.public)
	f.patch(t, "/api/projects/"+project, map[string]any{"teamIds": []string{f.private, f.public}, "initiatives": []string{shown}, "dependencyIds": []string{dependency}})
	member, _ := resourceAccessScaleJoin(t, f.scalePlatformFixture, "Member", idgen.New("leaving-member-")+"@example.test", "member", f.public)
	caller := linkEditor{f, member, ""}
	status, body := caller.send(t, http.MethodPatch, "/api/projects/"+project, map[string]any{"teamIds": []string{}})
	var answer map[string]json.RawMessage
	if err := json.Unmarshal([]byte(body), &answer); status != http.StatusOK || err != nil {
		t.Fatalf("take the visible team away: %d %s (%v)", status, body, err)
	}
	if status, body := caller.send(t, http.MethodGet, "/api/projects/"+project, nil); status != http.StatusForbidden {
		t.Fatalf("the project is still shown: %d %s", status, body)
	}
	for _, field := range []string{"initiatives", "dependencyIds"} {
		if value, ok := answer[field]; ok {
			t.Errorf("answered %s %s", field, value)
		}
	}
}
