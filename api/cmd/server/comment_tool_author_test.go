package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

// commentToolFixture holds one resource of each kind in a team, and the people
// who write comments on them.
type commentToolFixture struct {
	scalePlatformFixture
	key, issue, document, project, initiative, milestone, projectUpdate, initiativeUpdate string
	// secrets has a personal key of each person, by name.
	secrets map[string]string
	people  map[string]domain.User
	app     domain.User
	appKey  domain.APIKey
}

func newCommentToolFixture(t *testing.T) commentToolFixture {
	t.Helper()
	return commentToolFixtureWithStore(t, scaleServerStore(t))
}

func commentToolFixtureWithStore(t *testing.T, repo *store.SQLiteStore) commentToolFixture {
	t.Helper()
	f := commentToolFixture{scalePlatformFixture: resourceAccessScaleFixture(t, repo), secrets: map[string]string{}, people: map[string]domain.User{}}
	f.key = f.data.Workspace.URLKey
	team := f.data.Teams[0].ID
	f.people["admin"] = f.data.Viewer
	for name, role := range map[string]string{"author": "member", "colleague": "member", "outsider": "member", "guest": "guest"} {
		teams := []string{team}
		if name == "outsider" {
			other := authRequest[domain.Team](t, f.admin, http.MethodPost, f.host.URL+"/api/workspaces/"+f.key+"/teams", map[string]any{"name": "Other", "key": "OTH"}, "", http.StatusCreated)
			teams = []string{other.ID}
		}
		_, f.people[name] = resourceAccessScaleJoin(t, f.scalePlatformFixture, name, idgen.New("comment-"+name+"-")+"@example.test", role, teams...)
	}
	add := func(path string, input map[string]any) string {
		t.Helper()
		return authRequest[struct{ ID string }](t, f.admin, http.MethodPost, f.host.URL+path, input, f.key, http.StatusCreated).ID
	}
	f.issue = add("/api/issue-records", map[string]any{"title": "Issue", "teamId": team})
	f.document = add("/api/documents", map[string]any{"title": "Document", "teamIds": []string{team}})
	f.project = add("/api/projects", map[string]any{"name": "Project", "teamIds": []string{team}})
	f.initiative = add("/api/initiatives", map[string]any{"name": "Initiative"})
	f.milestone = add("/api/projects/"+f.project+"/milestones", map[string]any{"name": "Milestone"})
	f.projectUpdate = add("/api/projects/"+f.project+"/updates", map[string]any{"body": "Update", "health": "onTrack"})
	f.initiativeUpdate = add("/api/initiatives/"+f.initiative+"/updates", map[string]any{"body": "Update", "health": "onTrack"})

	ctx, scopes := workspaceFixtureContext(t.Context()), []string{"read", "write", "initiative:write"}
	app, err := f.repository.InstallApplication(ctx, f.key, domain.ApplicationInstallation{ClientID: idgen.New("comment-app-"), Name: "Comment app", Active: true, InstalledBy: f.data.Viewer.ID, TeamIDs: []string{team}, Scopes: scopes}, "")
	if err != nil {
		t.Fatal(err)
	}
	f.resources.appUsers = append(f.resources.appUsers, struct{ workspace, id string }{f.key, app.UserID})
	readCtx, finish := beginMetadataOutputReads(t.Context())
	defer finish()
	if f.app, err = f.repository.UserByID(readCtx, app.UserID); err != nil {
		t.Fatal(err)
	}
	keys := []domain.APIKey{}
	for name, user := range f.people {
		f.secrets[name] = idgen.New("comment-token-")
		keys = append(keys, domain.APIKey{ID: idgen.New("comment-key-"), Name: name, CreatorID: user.ID, Actor: "user", SecretHash: secretHash(f.secrets[name]), Scopes: []string{"read", "write"}})
	}
	f.secrets["app"] = idgen.New("comment-token-")
	f.appKey = domain.APIKey{ID: idgen.New("comment-key-"), Name: "app", CreatorID: f.data.Viewer.ID, SubjectUserID: app.UserID, OAuthClientID: app.ClientID, Actor: "app", SecretHash: secretHash(f.secrets["app"]), TeamRestriction: "selected", TeamIDs: []string{team}, Scopes: scopes}
	if err := f.repository.MutateWorkspace(ctx, f.key, "test.comment_keys", "", nil, func(data *domain.Bootstrap) error {
		data.APIKeys = append(data.APIKeys, append(keys, f.appKey)...)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return f
}

// privateIssue adds a private team of the administrator with an issue that the
// colleague may edit and that the outsider and the guest may only read.
func (f commentToolFixture) privateIssue(t *testing.T) (team, issue string) {
	t.Helper()
	team = authRequest[domain.Team](t, f.admin, http.MethodPost, f.host.URL+"/api/workspaces/"+f.key+"/teams", map[string]any{"name": "Private", "key": "PRV", "private": true}, "", http.StatusCreated).ID
	issue = authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records", map[string]any{"title": "Private issue", "teamId": team}, f.key, http.StatusCreated).ID
	f.share(t, issue, map[string]string{"colleague": "editor", "outsider": "viewer", "guest": "viewer"})
	return team, issue
}

// addApplication puts the application in one more team, so that only the
// person's access decides what it does there for the person (toolFor).
func (f *commentToolFixture) addApplication(t *testing.T, team string) {
	t.Helper()
	// The stored key keeps its teams. An agent of the server has no stored key.
	f.appKey.ID, f.appKey.SecretHash, f.appKey.TeamIDs = "", "", append(slices.Clone(f.appKey.TeamIDs), team)
	if _, err := f.repository.InstallApplication(workspaceFixtureContext(t.Context()), f.key, domain.ApplicationInstallation{ClientID: f.appKey.OAuthClientID, Name: "Comment app", Active: true, InstalledBy: f.data.Viewer.ID, TeamIDs: f.appKey.TeamIDs, Scopes: f.appKey.Scopes}, ""); err != nil {
		t.Fatal(err)
	}
	// A run reads its application's user and key together.
	ctx, finish := beginMetadataOutputReads(t.Context())
	defer finish()
	app, err := f.repository.UserByID(ctx, f.app.ID)
	if err != nil {
		t.Fatal(err)
	}
	f.app = app
}

// share sets the people an issue is shared with, and their roles.
func (f commentToolFixture) share(t *testing.T, issue string, roles map[string]string) {
	t.Helper()
	permissions := []map[string]string{}
	for name, role := range roles {
		permissions = append(permissions, map[string]string{"subjectType": "user", "subjectId": f.people[name].ID, "role": role})
	}
	authRequest[any](t, f.admin, http.MethodPut, f.host.URL+"/api/issue-records/"+issue+"/permissions", map[string]any{"permissions": permissions}, f.key, http.StatusOK)
}

// lists calls visit with each comment list of the fixture's resources.
func (f commentToolFixture) lists(data *domain.Bootstrap, visit func(kind string, comments *[]domain.Comment)) {
	for kind, id := range map[string]string{"issue": f.issue, "document": f.document, "milestone": f.milestone} {
		comments := data.Comments[id]
		visit(kind, &comments)
		data.Comments[id] = comments
	}
	for i := range data.Projects {
		if data.Projects[i].ID == f.project {
			visit("project", &data.Projects[i].Comments)
		}
	}
	for i := range data.Initiatives {
		if data.Initiatives[i].ID == f.initiative {
			visit("initiative", &data.Initiatives[i].Comments)
		}
	}
	for i := range data.ProjectUpdates[f.project] {
		visit("project update", &data.ProjectUpdates[f.project][i].Comments)
	}
	for i := range data.InitiativeUpdates[f.initiative] {
		visit("initiative update", &data.InitiativeUpdates[f.initiative][i].Comments)
	}
}

var commentToolKinds = []string{"issue", "document", "project", "initiative", "project update", "initiative update", "milestone"}

const commentToolText = "As written"

// write stores one comment of the author, with a reply of the administrator,
// for each kind and name, and returns the ID for both.
func (f commentToolFixture) write(t *testing.T, author domain.User, names []string) func(kind, name string) string {
	t.Helper()
	run := idgen.New("comment_")
	id := func(kind, name string) string { return run + "_" + strings.ReplaceAll(kind+"-"+name, " ", "_") }
	now := time.Now().UTC()
	if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), f.key, "test.comments", "", nil, func(data *domain.Bootstrap) error {
		if data.Comments == nil {
			data.Comments = map[string][]domain.Comment{}
		}
		f.lists(data, func(kind string, comments *[]domain.Comment) {
			for _, name := range names {
				root := id(kind, name)
				*comments = append(*comments,
					domain.Comment{ID: root, Version: 1, Body: commentToolText, Reactions: map[string][]string{}, CreatedAt: now, User: author},
					domain.Comment{ID: root + "_reply", ParentID: &root, Version: 1, Body: commentToolText, Reactions: map[string][]string{}, CreatedAt: now, User: f.data.Viewer})
			}
		})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return id
}

// stored returns the text of every comment of the fixture's resources.
func (f commentToolFixture) stored(t *testing.T) map[string]string {
	t.Helper()
	text := map[string]string{}
	err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), f.key, "test.read", "", nil, func(data *domain.Bootstrap) error {
		f.lists(data, func(_ string, comments *[]domain.Comment) {
			for _, comment := range *comments {
				text[comment.ID] = comment.Body
			}
		})
		return store.ErrNoMutation
	})
	if err != nil && !errors.Is(err, store.ErrNoMutation) {
		t.Fatal(err)
	}
	return text
}

// check compares a comment with what the operation leaves when it is allowed or
// refused. A refused deletion keeps the reply too.
func checkCommentTool(t *testing.T, when, operation string, text map[string]string, id string, allowed bool) {
	t.Helper()
	body, found := text[id]
	_, reply := text[id+"_reply"]
	switch {
	case operation == "delete" && allowed && (found || reply):
		t.Errorf("%s: the comment (%t) or its reply (%t) is left", when, found, reply)
	case operation == "delete" && !allowed && !(found && reply), operation == "edit" && !(found && reply):
		t.Errorf("%s: the comment (%t) or its reply (%t) is gone", when, found, reply)
	case operation == "edit" && (body != commentToolText) != allowed:
		t.Errorf("%s: the text is %q", when, body)
	}
}

func (f commentToolFixture) send(t *testing.T, name, method, path string, input any) (int, string) {
	t.Helper()
	raw, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	r, err := http.NewRequestWithContext(t.Context(), method, f.host.URL+path, strings.NewReader(string(raw)))
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("X-Workspace-Key", f.key)
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Authorization", "Bearer "+f.secrets[name])
	response, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	return response.StatusCode, string(body)
}

// overAPI edits or deletes a comment and returns the refusal, empty when done.
func (f commentToolFixture) overAPI(t *testing.T, name, kind, operation, id string) string {
	t.Helper()
	path := map[string]string{"issue": "/api/issue-records/" + f.issue, "document": "/api/documents/" + f.document, "project": "/api/projects/" + f.project, "initiative": "/api/initiatives/" + f.initiative}[kind] + "/comments/" + id
	status, body := http.StatusOK, ""
	if operation == "edit" {
		status, body = f.send(t, name, http.MethodPatch, path, map[string]any{"body": "Changed"})
	} else {
		status, body = f.send(t, name, http.MethodDelete, path, nil)
	}
	if status < http.StatusBadRequest {
		return ""
	}
	var refused struct{ Error string }
	if err := json.Unmarshal([]byte(body), &refused); err != nil || refused.Error == "" || status != http.StatusForbidden {
		t.Errorf("%s %ss a comment on the %s over the API: %d %s", name, operation, kind, status, body)
	}
	return refused.Error
}

func commentToolCall(operation, id string) (string, map[string]any) {
	if operation == "edit" {
		return "save_comment", map[string]any{"id": id, "body": "Changed"}
	}
	return "delete_comment", map[string]any{"id": id}
}

// withTool does the same through the tool endpoint.
func (f commentToolFixture) withTool(t *testing.T, name, operation, id string) string {
	t.Helper()
	tool, args := commentToolCall(operation, id)
	_, refused := f.tool(t, name, tool, args)
	return refused
}

// tool calls a tool with the person's key and returns the answer or the
// refusal.
func (f commentToolFixture) tool(t *testing.T, name, tool string, args map[string]any) (answered, refused string) {
	t.Helper()
	status, body := f.send(t, name, http.MethodPost, "/mcp", map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": tool, "arguments": args}})
	var answer struct {
		Error  *struct{ Message string }
		Result struct {
			IsError bool
			Content []struct{ Text string }
		}
	}
	if err := json.Unmarshal([]byte(body), &answer); err != nil || status != http.StatusOK || answer.Error == nil && len(answer.Result.Content) == 0 {
		t.Fatalf("%s %s: %d %s", name, tool, status, body)
	}
	switch {
	case answer.Error != nil:
		return "", answer.Error.Message
	case answer.Result.IsError:
		return "", answer.Result.Content[0].Text
	}
	return answer.Result.Content[0].Text, ""
}

// toolFor calls a tool as the application that acts for the person.
func (f commentToolFixture) toolFor(t *testing.T, person, tool string, args map[string]any) error {
	t.Helper()
	var sent map[string]any
	if err := jsonClone(args, &sent); err != nil {
		t.Fatal(err)
	}
	actor := mcpActor{WorkspaceKey: f.key, User: f.app, APIKey: f.appKey, AuthorizationUserID: f.people[person].ID}
	ctx := context.WithValue(t.Context(), authUserContextKey{}, actor.User)
	ctx = context.WithValue(ctx, apiKeyContextKey{}, actor.APIKey)
	ctx = context.WithValue(ctx, workspaceKeyContextKey{}, actor.WorkspaceKey)
	_, err := f.service.callFlowTool(store.ContextWithActor(ctx, actor.User), actor, tool, sent)
	return err
}

// Milestone threads have no matching browser route.
func commentNotPossible(kind string) bool {
	return kind == "milestone"
}

// The tools change a comment for whom the API does, and refuse the others with
// the same words.
func TestCommentToolsFollowTheAPI(t *testing.T) {
	f := newCommentToolFixture(t)
	f.secrets["limited"] = scaleKey(t, f.scalePlatformFixture, []string{"read", "write"}, []string{f.data.Teams[0].ID})
	callers := []string{"author", "colleague", "admin", "guest", "outsider", "app", "limited"}
	operations := []string{"edit", "delete"}
	// Who may, besides the author. An administrator deletes every comment.
	others := map[string][]string{"document edit": {"admin", "limited"}}
	names := []string{}
	for _, caller := range callers {
		for _, operation := range operations {
			names = append(names, caller+" "+operation+" api", caller+" "+operation+" tool")
		}
	}
	id := f.write(t, f.people["author"], names)
	type outcome struct {
		when, operation, api, tool string
		allowed, route             bool
	}
	outcomes := []outcome{}
	for _, kind := range commentToolKinds {
		for _, caller := range callers {
			for _, operation := range operations {
				if commentNotPossible(kind) {
					continue
				}
				may, listed := others[kind+" "+operation]
				if !listed && operation == "delete" {
					may = []string{"admin", "limited"}
				}
				o := outcome{when: caller + " " + operation + "s a comment on the " + kind, operation: operation, api: id(kind, caller+" "+operation+" api"), tool: id(kind, caller+" "+operation+" tool"),
					allowed: caller == "author" || slices.Contains(may, caller), route: slices.Contains([]string{"issue", "document", "project", "initiative"}, kind)}
				said := f.withTool(t, caller, operation, o.tool)
				if (said == "") != o.allowed {
					t.Errorf("%s with the tool: %q", o.when, said)
				}
				if o.route {
					refused := f.overAPI(t, caller, kind, operation, o.api)
					if (refused == "") != o.allowed {
						t.Errorf("%s over the API: %q", o.when, refused)
					}
					// The tool does not find what the caller cannot see.
					if said != refused && said != "comment not found" {
						t.Errorf("%s: the tool says %q and the API %q", o.when, said, refused)
					}
				}
				outcomes = append(outcomes, o)
			}
		}
	}
	text := f.stored(t)
	for _, o := range outcomes {
		checkCommentTool(t, o.when+" with the tool", o.operation, text, o.tool, o.allowed)
		if o.route {
			checkCommentTool(t, o.when+" over the API", o.operation, text, o.api, o.allowed)
		}
	}

	for _, target := range []struct{ kind, field, ref, path string }{
		{"document", "documentId", f.document, "/api/documents/" + f.document},
		{"initiative", "initiativeId", f.initiative, "/api/initiatives/" + f.initiative},
		{"project update", "statusUpdateId", f.projectUpdate, "/api/projects/" + f.project + "/updates/" + f.projectUpdate},
		{"initiative update", "statusUpdateId", f.initiativeUpdate, "/api/initiatives/" + f.initiative + "/updates/" + f.initiativeUpdate},
	} {
		for _, caller := range callers {
			for _, reply := range []bool{false, true} {
				when := target.kind + " " + caller + " reply=" + strconv.FormatBool(reply)
				parent := ""
				input := map[string]any{"body": when}
				if reply {
					parent = id(target.kind, caller+" edit api")
					input["parentId"] = parent
				}
				code, response := f.send(t, caller, http.MethodPost, target.path+"/comments", input)
				if !reply {
					input[target.field] = target.ref
				}
				answer, refused := f.tool(t, caller, "save_comment", input)
				if code == http.StatusForbidden || code == http.StatusNotFound {
					var denial struct{ Error string }
					missing := "comment parent not found"
					if reply {
						missing = "comment not found"
					}
					if json.Unmarshal([]byte(response), &denial) != nil || refused == "" || refused != denial.Error && refused != missing {
						t.Errorf("%s: API %d %s, tool %q", when, code, response, refused)
					}
					continue
				}
				var saved domain.Comment
				if code != http.StatusCreated || refused != "" || json.Unmarshal([]byte(answer), &saved) != nil || saved.ID == "" ||
					saved.Body != when || optionalID(saved.ParentID) != parent {
					t.Errorf("%s: API %d, tool %q, comment %q parent %q", when, code, refused, saved.ID, optionalID(saved.ParentID))
				}
			}
		}
	}

	shared := authRequest[domain.Document](t, f.admin, http.MethodPost, f.host.URL+"/api/documents", map[string]string{"title": "Shared"}, f.key, http.StatusCreated)
	authRequest[[]domain.DocumentPermission](t, f.admin, http.MethodPut, f.host.URL+"/api/documents/"+shared.ID+"/permissions", map[string]any{"permissions": []map[string]string{
		{"subjectType": "user", "subjectId": f.people["author"].ID, "role": "commenter"},
		{"subjectType": "user", "subjectId": f.people["colleague"].ID, "role": "viewer"},
	}}, f.key, http.StatusOK)
	post := map[string]any{"documentId": shared.SlugID, "body": "Shared thread"}
	answer, denial := f.tool(t, "author", "save_comment", post)
	var root domain.Comment
	if denial != "" || json.Unmarshal([]byte(answer), &root) != nil || root.ID == "" {
		t.Fatalf("commenter by slug: %q", denial)
	}
	for _, args := range []map[string]any{post, {"parentId": root.ID, "body": "Reply"}, {"id": root.ID, "body": "Edit"}} {
		if _, said := f.tool(t, "colleague", "save_comment", args); said == "" {
			t.Error("viewer changed a shared thread")
		}
		if _, said := f.tool(t, "author", "save_comment", args); said != "" {
			t.Errorf("commenter: %q", said)
		}
	}

	authRequest[any](t, f.admin, http.MethodDelete, f.host.URL+"/api/documents/"+shared.ID, nil, f.key, http.StatusNoContent)
	for field, ref := range map[string]string{"documentId": shared.ID, "parentId": root.ID, "id": root.ID} {
		want := "comment not found"
		if field == "documentId" {
			want = "comment parent not found"
		}
		if _, said := f.tool(t, "admin", "save_comment", map[string]any{field: ref, "body": "Deleted"}); said != want {
			t.Errorf("deleted document %s: got %q, want %q", field, said, want)
		}
	}
	for kind, update := range map[string]string{"project": f.initiativeUpdate, "initiative": f.projectUpdate} {
		if _, said := f.tool(t, "author", "save_comment", map[string]any{"statusUpdateId": update, "statusUpdateType": kind, "body": "Wrong type"}); said != "comment parent not found" {
			t.Errorf("wrong update type %s: %q", kind, said)
		}
	}

	// Comments on an initiative need its permission as well.
	id = f.write(t, f.people["author"], []string{"api", "tool"})
	authRequest[any](t, f.admin, http.MethodPatch, f.host.URL+"/api/workspace/preferences", map[string]any{"initiativePermission": "admins"}, f.key, http.StatusOK)
	refused, said := f.overAPI(t, "author", "initiative", "delete", id("initiative", "api")), f.withTool(t, "author", "delete", id("initiative", "tool"))
	if refused == "" || said != refused {
		t.Errorf("author deletes without the initiative permission: the tool says %q and the API %q", said, refused)
	}
	checkCommentTool(t, "author without the initiative permission", "delete", f.stored(t), id("initiative", "tool"), false)
}

func TestCommentToolProjectReferences(t *testing.T) {
	f := newCommentToolFixture(t)
	projects := f.host.URL + "/api/projects"
	project := authRequest[domain.Project](t, f.admin, http.MethodGet, projects+"/"+f.project, nil, f.key, http.StatusOK)
	team, _ := f.privateIssue(t)
	hidden := authRequest[domain.Project](t, f.admin, http.MethodPost, projects, map[string]any{"name": "Private plan", "teamIds": []string{team}}, f.key, http.StatusCreated)
	if project.SlugID == "" || project.SlugID == project.ID || hidden.SlugID == "" || hidden.SlugID == hidden.ID {
		t.Fatal("expected project slugs distinct from IDs")
	}
	save := func(ref string) (string, string) {
		return f.tool(t, "author", "save_comment", map[string]any{"projectId": ref, "body": "Comment for " + ref})
	}
	for _, ref := range []string{project.SlugID, project.ID} {
		answer, refused := save(ref)
		var saved domain.Comment
		if refused != "" || json.Unmarshal([]byte(answer), &saved) != nil || saved.ID == "" || f.stored(t)[saved.ID] != "Comment for "+ref {
			t.Errorf("project %q: refusal %q, comment %q", ref, refused, saved.ID)
		}
	}
	for _, ref := range []string{hidden.SlugID, "missing-project"} {
		if _, refused := save(ref); refused != "comment parent not found" {
			t.Errorf("project %q: got %q", ref, refused)
		}
	}
	f.project = hidden.ID
	if len(f.stored(t)) != 0 {
		t.Error("unexpected comment on the private project")
	}
}

// An administrator who is on a private team deletes a comment on its document
// through an application, and one who has left the team does not.
func TestCommentToolAsksForThePersonsTeam(t *testing.T) {
	f := newCommentToolFixture(t)
	team, _ := f.privateIssue(t)
	f.addApplication(t, team)
	f.document = authRequest[domain.Document](t, f.admin, http.MethodPost, f.host.URL+"/api/documents", map[string]any{"title": "Private document", "teamIds": []string{team}}, f.key, http.StatusCreated).ID
	_, f.people["second admin"] = resourceAccessScaleJoin(t, f.scalePlatformFixture, "Second admin", idgen.New("comment-second-")+"@example.test", "admin", team)
	id := f.write(t, f.people["author"], []string{"on", "off"})
	for _, caller := range []string{"app", "outsider"} {
		for field, ref := range map[string]string{"documentId": f.document, "parentId": id("document", "off"), "id": id("document", "off")} {
			want := "comment not found"
			if field == "documentId" {
				want = "comment parent not found"
			}
			if _, said := f.tool(t, caller, "save_comment", map[string]any{field: ref, "body": "Private"}); said != want {
				t.Errorf("%s %s: got %q, want %q", caller, field, said, want)
			}
		}
	}
	comment := func(name string) error {
		return f.toolFor(t, "second admin", "delete_comment", map[string]any{"id": id("document", name)})
	}
	if err := comment("on"); err != nil {
		t.Errorf("on the team: %v", err)
	}
	if err := f.repository.SetTeamMembership(t.Context(), f.data.Workspace.ID, team, f.people["second admin"].ID, "member", false); err != nil {
		t.Fatal(err)
	}
	if err := comment("off"); err == nil {
		t.Error("deletes a comment after leaving the team")
	}
	text := f.stored(t)
	checkCommentTool(t, "on the team", "delete", text, id("document", "on"), true)
	checkCommentTool(t, "off the team", "delete", text, id("document", "off"), false)
}

// An application that acts for a person has the person's rights, and may change
// what it wrote itself.
func TestCommentToolsOfAnApplicationActingForAPerson(t *testing.T) {
	f := newCommentToolFixture(t)
	people := []string{"author", "colleague", "admin"}
	names := []string{}
	for _, person := range people {
		names = append(names, person+" edit", person+" delete")
	}
	for _, writer := range []string{"author", "app"} {
		user := f.app
		if writer == "author" {
			user = f.people["author"]
		}
		id := f.write(t, user, names)
		allowed := map[string]bool{}
		for _, kind := range commentToolKinds {
			for _, person := range people {
				for _, operation := range []string{"edit", "delete"} {
					if commentNotPossible(kind) {
						continue
					}
					name := person + " " + operation
					may := writer == "app" || person == "author" || person == "admin" && (operation == "delete" || kind == "document")
					tool, args := commentToolCall(operation, id(kind, name))
					if err := f.toolFor(t, person, tool, args); (err == nil) != may {
						t.Errorf("for the %s, %s a comment of the %s on the %s: %v", person, operation, writer, kind, err)
					}
					allowed[kind+" "+name] = may
				}
			}
		}
		text := f.stored(t)
		for _, kind := range commentToolKinds {
			for _, person := range people {
				for _, operation := range []string{"edit", "delete"} {
					if commentNotPossible(kind) {
						continue
					}
					name := person + " " + operation
					checkCommentTool(t, "for the "+person+", "+operation+" a comment of the "+writer+" on the "+kind, operation, text, id(kind, name), allowed[kind+" "+name])
				}
			}
		}
	}
}

// Whoever may edit an issue resolves its threads, but only the author changes
// the text. An application changes what it wrote itself.
func TestResolvingAThreadLeavesItsText(t *testing.T) {
	f := newCommentToolFixture(t)
	callers := []string{"author", "colleague", "admin", "guest", "app", "outsider"}
	id := f.write(t, f.people["author"], callers)
	path := "/api/issue-records/" + f.issue + "/comments/"
	want := map[string]domain.Comment{}
	for _, caller := range callers {
		thread := id("issue", caller)
		expected := domain.Comment{Body: commentToolText}
		send := func(what string, input map[string]any, allowed bool) {
			t.Helper()
			code := http.StatusForbidden
			if allowed {
				code = http.StatusOK
			}
			if status, body := f.send(t, caller, http.MethodPatch, path+thread, input); status != code {
				t.Errorf("%s %s: %d %s", caller, what, status, body)
			}
		}
		// The outsider reads the public team's issue without editing it.
		resolves := caller != "outsider"
		send("resolves", map[string]any{"resolved": true}, resolves)
		send("reopens", map[string]any{"resolved": false}, resolves)
		send("changes the text and resolves", map[string]any{"body": "Changed", "resolved": true}, caller == "author")
		if caller == "author" {
			expected = domain.Comment{Body: "Changed", Resolved: true}
		}
		want[thread] = expected
	}
	err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), f.key, "test.read", "", nil, func(data *domain.Bootstrap) error {
		for _, comment := range data.Comments[f.issue] {
			if expected, ok := want[comment.ID]; ok && (comment.Body != expected.Body || comment.Resolved != expected.Resolved) {
				t.Errorf("%s: text %q, resolved %t", comment.ID, comment.Body, comment.Resolved)
			}
		}
		return store.ErrNoMutation
	})
	if err != nil && !errors.Is(err, store.ErrNoMutation) {
		t.Fatal(err)
	}

	own := f.write(t, f.app, []string{"edit", "delete"})
	for _, operation := range []string{"edit", "delete"} {
		if refused := f.overAPI(t, "app", "issue", operation, own("issue", operation)); refused != "" {
			t.Errorf("the application may not %s its own comment: %s", operation, refused)
		}
	}
	text := f.stored(t)
	checkCommentTool(t, "the application's own comment", "edit", text, own("issue", "edit"), true)
	checkCommentTool(t, "the application's own comment", "delete", text, own("issue", "delete"), true)
}

// Who may only read an issue does not comment on it, neither with a key nor
// through an application.
func TestNewCommentsNeedCommentAccess(t *testing.T) {
	f := newCommentToolFixture(t)
	team, private := f.privateIssue(t)
	f.addApplication(t, team)
	comment := func(path string, input map[string]any) string {
		t.Helper()
		return authRequest[domain.Comment](t, f.admin, http.MethodPost, f.host.URL+path+"/comments", input, f.key, http.StatusCreated).ID
	}
	issuePath, privatePath, projectPath := "/api/issue-records/"+f.issue, "/api/issue-records/"+private, "/api/projects/"+f.project
	type outcome struct {
		when, resource, mark string
		allowed              bool
	}
	outcomes := []outcome{}
	try := func(when, resource, path, field, id string, role map[string]string, may []string) {
		t.Helper()
		if role != nil {
			f.share(t, private, role)
		}
		parent := comment(path, map[string]any{"body": commentToolText})
		for _, reply := range []bool{false, true} {
			input := func(mark string) (map[string]any, map[string]any) {
				if reply {
					return map[string]any{"body": mark, "parentId": parent}, map[string]any{"body": mark, "parentId": parent}
				}
				return map[string]any{"body": mark}, map[string]any{"body": mark, field: id}
			}
			for _, caller := range []string{"colleague", "admin", "guest", "outsider", "app"} {
				o := outcome{when: when + ", " + caller + ", reply=" + strconv.FormatBool(reply), resource: resource, allowed: slices.Contains(may, caller)}
				o.mark = idgen.New("mark_")
				body, _ := input(o.mark)
				status, answer := f.send(t, caller, http.MethodPost, path+"/comments", body)
				var refused struct{ Error string }
				if status >= http.StatusBadRequest {
					if err := json.Unmarshal([]byte(answer), &refused); err != nil || refused.Error == "" {
						t.Fatalf("%s over the API: %d %s", o.when, status, answer)
					}
				}
				if (refused.Error == "") != o.allowed {
					t.Errorf("%s over the API: %d %q", o.when, status, refused.Error)
				}
				outcomes = append(outcomes, o)
				o.mark = idgen.New("mark_")
				_, args := input(o.mark)
				_, said := f.tool(t, caller, "save_comment", args)
				// The tool does not find what the caller cannot see.
				if said != refused.Error && (refused.Error == "" || !strings.Contains(said, "not found")) {
					t.Errorf("%s: the tool says %q and the API %q", o.when, said, refused.Error)
				}
				outcomes = append(outcomes, o)
				if caller == "app" {
					continue
				}
				o.when += ", through the application"
				o.mark = idgen.New("mark_")
				_, args = input(o.mark)
				err := f.toolFor(t, caller, "save_comment", args)
				// The application follows the person's POST result for new threads and replies.
				if (err == nil) != o.allowed {
					t.Errorf("%s: %v", o.when, err)
				}
				outcomes = append(outcomes, o)
			}
		}
	}
	everybody := []string{"colleague", "admin", "guest", "outsider", "app"}
	try("public issue", f.issue, issuePath, "issueId", f.issue, nil, everybody)
	try("project", f.project, projectPath, "projectId", f.project, nil, everybody)
	try("private issue", private, privatePath, "issueId", private, map[string]string{"colleague": "commenter", "outsider": "viewer", "guest": "viewer"}, []string{"colleague", "admin"})
	try("private issue of editors", private, privatePath, "issueId", private, map[string]string{"colleague": "viewer", "outsider": "editor", "guest": "commenter"}, []string{"outsider", "guest", "admin"})

	stored := map[string]int{}
	err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), f.key, "test.read", "", nil, func(data *domain.Bootstrap) error {
		comments := append(slices.Clone(data.Comments[f.issue]), data.Comments[private]...)
		for _, project := range data.Projects {
			comments = append(comments, project.Comments...)
		}
		for _, item := range comments {
			stored[item.Body]++
		}
		return store.ErrNoMutation
	})
	if err != nil && !errors.Is(err, store.ErrNoMutation) {
		t.Fatal(err)
	}
	for _, o := range outcomes {
		if (stored[o.mark] == 1) != o.allowed {
			t.Errorf("%s: stored %d times", o.when, stored[o.mark])
		}
	}
}

// An application that acts for a person keeps its own limits: the teams it is
// installed in, the teams of its key and the key's scopes.
func TestCommentToolsKeepTheLimitsOfAnApplication(t *testing.T) {
	f := newCommentToolFixture(t)
	first := f.data.Teams[0].ID
	second := authRequest[domain.Team](t, f.admin, http.MethodPost, f.host.URL+"/api/workspaces/"+f.key+"/teams", map[string]any{"name": "Second", "key": "SEC"}, "", http.StatusCreated).ID
	add := func(path string, input map[string]any) string {
		t.Helper()
		return authRequest[struct{ ID string }](t, f.admin, http.MethodPost, f.host.URL+path, input, f.key, http.StatusCreated).ID
	}
	// The administrator is in both teams.
	other := f
	other.issue = add("/api/issue-records", map[string]any{"title": "Second issue", "teamId": second})
	other.project = add("/api/projects", map[string]any{"name": "Second project", "teamIds": []string{second}})
	other.document = add("/api/documents", map[string]any{"title": "Second document", "teamIds": []string{second}})

	all, both := f.appKey.Scopes, []string{first, second}
	cases := []struct {
		name  string
		in    commentToolFixture
		teams []string
		// joins puts the application in the second team, for this case and
		// the following.
		joins  bool
		scopes []string
		// may lists what the application does, everything when nil.
		may []string
	}{
		{name: "first team", in: f, teams: []string{first}, scopes: all},
		{name: "not in the team", in: other, teams: []string{first}, scopes: all, may: []string{}},
		{name: "team of the key only", in: other, teams: both, scopes: all, may: []string{}},
		{name: "team of the installation only", in: other, joins: true, teams: []string{first}, scopes: all, may: []string{}},
		{name: "both teams", in: other, teams: both, scopes: all},
		{name: "read", in: f, teams: both, scopes: []string{"read"}, may: []string{}},
		{name: "read and comment", in: f, teams: both, scopes: []string{"read", "create_comments"}, may: []string{"issue create"}},
		{name: "no initiatives", in: f, teams: both, scopes: []string{"read", "write"}, may: []string{"issue create", "issue edit", "issue delete", "project create", "project edit", "project delete", "document create", "document edit", "document delete"}},
	}
	for _, c := range cases {
		if c.joins {
			f.addApplication(t, second)
		}
		c.in.app = f.app
		// The key of an agent of the server is not stored.
		c.in.appKey.ID, c.in.appKey.SecretHash = "", ""
		c.in.appKey.TeamIDs, c.in.appKey.Scopes = c.teams, c.scopes
		for _, writer := range []domain.User{f.people["admin"], f.app} {
			id := c.in.write(t, writer, []string{"edit", "delete"})
			mark := idgen.New("mark_")
			may := func(kind, operation string) bool { return c.may == nil || slices.Contains(c.may, kind+" "+operation) }
			kinds := []string{"issue", "project", "document", "initiative"}
			if c.in.issue == other.issue {
				// The initiative belongs to no team.
				kinds = kinds[:3]
			}
			for _, kind := range kinds {
				for _, operation := range []string{"create", "edit", "delete"} {
					tool, args := "save_comment", map[string]any{"body": mark + kind}
					switch {
					case operation != "create" && !commentNotPossible(kind):
						tool, args = commentToolCall(operation, id(kind, operation))
					case operation == "create":
						args[kind+"Id"] = map[string]string{"issue": c.in.issue, "project": c.in.project, "document": c.in.document, "initiative": c.in.initiative}[kind]
					default:
						continue
					}
					if err := c.in.toolFor(t, "admin", tool, args); (err == nil) != may(kind, operation) {
						t.Errorf("%s: %s a comment of %s on the %s: %v", c.name, operation, writer.Name, kind, err)
					}
				}
			}
			text := c.in.stored(t)
			for _, kind := range kinds {
				when := c.name + ": a comment of " + writer.Name + " on the " + kind
				for _, operation := range []string{"edit", "delete"} {
					if !commentNotPossible(kind) {
						checkCommentTool(t, when, operation, text, id(kind, operation), may(kind, operation))
					}
				}
				added := 0
				for _, body := range text {
					if body == mark+kind {
						added++
					}
				}
				if (added == 1) != may(kind, "create") || added > 1 {
					t.Errorf("%s: %d new comments", when, added)
				}
			}
		}
	}
}

func TestLoopCommentTargets(t *testing.T) {
	f := newCommentToolFixture(t)
	f.service.agent.ToolsEnabled, f.service.agent.WriteTools = true, true
	trigger := authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records", map[string]any{"title": "Trigger", "teamId": f.data.Teams[0].ID}, f.key, http.StatusCreated)
	home := f
	home.issue = trigger.ID
	root := home.write(t, f.data.Viewer, []string{"home"})("issue", "home")
	other := f.write(t, f.data.Viewer, []string{"other"})
	data, ok := f.repository.BootstrapForContext(workspaceFixtureContext(t.Context()), f.key)
	if !ok {
		t.Fatal("missing loop data")
	}
	loop := domain.Loop{TeamID: f.data.Teams[0].ID, TeamAccess: "selected"}
	entity := loopTrigger{Kind: "event", EntityType: "issue", EntityID: trigger.ID}
	scope := f.service.newLoopScope(data, loop, entity)
	actor := mcpActor{WorkspaceKey: f.key, User: f.data.Viewer, APIKey: scope.toolKey()}
	ctx := withCodingLoopRun(mcpRouteContext(t.Context(), actor), loop, "comment-run", entity, scope.codeAccess)
	check := func(args map[string]any) error {
		raw, err := json.Marshal(args)
		if err != nil {
			t.Fatal(err)
		}
		return scope.check(ctx, domain.AgentToolCall{Name: "save_comment", Arguments: raw})
	}
	before := f.stored(t)
	for _, field := range []string{"id", "parentId"} {
		for _, kind := range []string{"issue", "document", "project", "initiative", "project update", "initiative update"} {
			args := map[string]any{field: other(kind, "other"), "body": "Different " + kind, "issueId": trigger.ID}
			if err := check(args); err == nil || !strings.Contains(err.Error(), "only change the issue") {
				t.Errorf("%s %s loop decision: %v", kind, field, err)
			}
			if _, refused := f.tool(t, "admin", "save_comment", args); refused == "" {
				t.Errorf("%s %s accepted different parents", kind, field)
			}
			delete(args, "issueId")
			if _, err := f.service.callFlowTool(ctx, actor, "save_comment", args); err == nil || !strings.Contains(err.Error(), "only change the issue") {
				t.Errorf("%s %s resolved loop target: %v", kind, field, err)
			}
			if err := check(args); err == nil {
				t.Errorf("%s %s allowed outside the trigger", kind, field)
			}
		}
		for _, issue := range []string{trigger.ID, trigger.Identifier, ""} {
			args := map[string]any{field: root, "body": "Same " + field + issue, "statusUpdateType": "project"}
			if issue != "" {
				args["issueId"] = issue
			}
			if err := check(args); err != nil {
				t.Fatalf("same issue %s: %v", field, err)
			}
			got, err := f.service.callFlowTool(ctx, actor, "save_comment", args)
			if err != nil {
				t.Fatal(err)
			}
			saved := got.(domain.Comment)
			if field == "id" && saved.ID != root || field == "parentId" && optionalID(saved.ParentID) != root || home.stored(t)[saved.ID] != args["body"] {
				t.Errorf("same issue %s did not save on the expected thread", field)
			}
		}
	}
	after := f.stored(t)
	if len(before) != len(after) {
		t.Errorf("other threads have %d comments, want %d", len(after), len(before))
	}
	for id, text := range before {
		if after[id] != text {
			t.Errorf("other thread %s changed", id)
		}
	}
}
