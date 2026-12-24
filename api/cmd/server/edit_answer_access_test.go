package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

// A server that shares Redis stores a summary on the grant of a snapshot. Its
// answer leaves out the same teams and dependencies as reading the project.
func TestSummaryAnswerFollowsAccess(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	hidden, shown := f.project(t, "Private project", f.private), f.project(t, "Shown project", f.public)
	project := f.project(t, "Shared project", f.public)
	f.patch(t, "/api/projects/"+project, map[string]any{"teamIds": []string{f.private, f.public}, "dependencyIds": []string{hidden, shown}})
	client, _ := resourceAccessScaleJoin(t, f.scalePlatformFixture, "Member", idgen.New("summary-answer-")+"@example.test", "member", f.public)
	status, body := linkEditor{f, client, ""}.send(t, http.MethodPatch, "/api/projects/"+project, map[string]any{"summary": "New summary"})
	var answer domain.Project
	if err := json.Unmarshal([]byte(body), &answer); err != nil || status != http.StatusOK {
		t.Fatalf("answer %d: %v %s", status, err, body)
	}
	if answer.Summary != "New summary" || !slices.Equal(answer.TeamIDs, []string{f.public}) || !slices.Equal(answer.DependencyIDs, []string{shown}) {
		t.Errorf("summary %q, teams %v, dependencies %v; want the public team and %s", answer.Summary, answer.TeamIDs, answer.DependencyIDs, shown)
	}
}

// The answer to an edit follows the access of the moment after the write. A
// change since the request was authorized counts, whether it came before the
// commit or after it, and one of another person takes nothing away.
func TestEditAnswerFollowsAccessChange(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	hiddenProject, shownProject := f.project(t, "Private project", f.private), f.project(t, "Shown project", f.public)
	hidden := f.initiative(t, map[string]any{"name": "Private initiative", "leadTeamId": f.private})
	shown := f.initiative(t, map[string]any{"name": "Shown initiative"})
	project := f.project(t, "Shared project", f.public)
	f.patch(t, "/api/projects/"+project, map[string]any{"teamIds": []string{f.private, f.public}, "dependencyIds": []string{hiddenProject, shownProject}})
	initiative := f.initiative(t, map[string]any{"name": "Shared initiative", "contributingTeamIds": []string{f.private, f.public}, "projectIds": []string{hiddenProject, shownProject}, "parentInitiativeIds": []string{hidden, shown}})
	client, user := resourceAccessScaleJoin(t, f.scalePlatformFixture, "Member", idgen.New("kept-member-")+"@example.test", "member", f.public, f.private)
	_, colleague := resourceAccessScaleJoin(t, f.scalePlatformFixture, "Other", idgen.New("kept-other-")+"@example.test", "member", f.public)

	peer, workspaceID := f.peers.stores[1], f.data.Workspace.ID
	setMember := func(team, user string, joins bool) error {
		return peer.SetTeamMembership(t.Context(), workspaceID, team, user, "member", joins)
	}
	hook := &changesBeforeWrite{Redis: f.peers.servers[0].coordinator}
	f.peers.stores[0].SetWorkspaceCoordinator(hook)
	joins := false
	lists := map[string]map[string][2][]string{
		"/api/projects/" + project: {
			"teamIds":       {{f.private, f.public}, {f.public}},
			"dependencyIds": {{hiddenProject, shownProject}, {shownProject}},
		},
		"/api/initiatives/" + initiative: {
			"contributingTeamIds": {{f.private, f.public}, {f.public}},
			"projectIds":          {{hiddenProject, shownProject}, {shownProject}},
			"parentInitiativeIds": {{hidden, shown}, {shown}},
		},
	}
	for path, fields := range lists {
		// The second edit sends a list too, so that its write needs the access.
		for _, input := range []map[string]any{{}, {"dependencyIds": []string{shownProject, hiddenProject}}} {
			if len(input) != 0 && fields["dependencyIds"][0] == nil {
				input = map[string]any{"projectIds": []string{hiddenProject, shownProject}}
			}
			for _, after := range []bool{false, true} {
				for _, lost := range []bool{false, true} {
					if err := setMember(f.private, user.ID, true); err != nil {
						t.Fatal(err)
					}
					change := func() error { return setMember(f.private, user.ID, false) }
					if !lost {
						change = func() error {
							joins = !joins
							return setMember(f.public, colleague.ID, !joins)
						}
					}
					hook.err, hook.writes, hook.change, hook.after = nil, 1, change, nil
					if after {
						hook.writes, hook.after = 0, change
					}
					sent := map[string]any{"name": idgen.New("Name ")}
					for field, value := range input {
						sent[field] = value
					}
					status, body := linkEditor{f, client, ""}.send(t, http.MethodPatch, path, sent)
					if hook.err != nil || hook.writes != 0 || hook.after != nil {
						t.Fatalf("%s: the change did not run: %v", path, hook.err)
					}
					if status == http.StatusForbidden && lost && !after && len(input) != 0 {
						continue // The list names a record that is out of reach at the write.
					}
					var answer map[string]json.RawMessage
					if err := json.Unmarshal([]byte(body), &answer); status != http.StatusOK || err != nil {
						t.Fatalf("%s sends %v, after the commit %v, lost %v: %d %s (%v)", path, sent, after, lost, status, body, err)
					}
					for field, want := range fields {
						expected := want[0]
						if lost {
							expected = want[1]
						}
						// The caller has just sent these.
						if list, ok := sent[field].([]string); ok && field == "projectIds" {
							expected = list
						}
						var got []string
						if err := json.Unmarshal(answer[field], &got); err != nil {
							t.Errorf("%s: %s is %s", path, field, answer[field])
						}
						if slices.Sort(got); !slices.Equal(got, sortedStrings(expected)) {
							t.Errorf("%s sends %v, after the commit %v, lost %v: answered %s %v, want %v", path, sent, after, lost, field, got, expected)
						}
					}
				}
			}
		}
	}
}

// An edit that could not read the lists again answers without them.
func TestEditAnswerWithoutUnreadLists(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	project := f.project(t, "Shared project", f.public)
	initiative := f.initiative(t, map[string]any{"name": "Shared initiative", "projectIds": []string{project}, "contributingTeamIds": []string{f.public}})
	hook := &changesBeforeWrite{Redis: f.peers.servers[0].coordinator}
	f.peers.stores[0].SetWorkspaceCoordinator(hook)
	for path, fields := range map[string][]string{
		"/api/projects/" + project:       {"teamIds", "initiatives", "dependencyIds"},
		"/api/initiatives/" + initiative: {"contributingTeamIds", "projectIds", "parentInitiativeIds"},
	} {
		client, user := resourceAccessScaleJoin(t, f.scalePlatformFixture, "Member", idgen.New("unread-")+"@example.test", "member", f.public)
		hook.err, hook.after = nil, func() error {
			return f.peers.stores[1].SuspendMember(t.Context(), f.data.Workspace.ID, user.ID)
		}
		name := idgen.New("Name ")
		status, body := linkEditor{f, client, ""}.send(t, http.MethodPatch, path, map[string]any{"name": name})
		var answer map[string]json.RawMessage
		if err := json.Unmarshal([]byte(body), &answer); status != http.StatusOK || hook.err != nil || err != nil || !strings.Contains(string(answer["name"]), name) {
			t.Fatalf("%s: %d %s (%v, %v)", path, status, body, hook.err, err)
		}
		for _, field := range fields {
			if value, ok := answer[field]; ok {
				t.Errorf("%s: answered %s %s", path, field, value)
			}
		}
	}
}

// A tool passes on that lists are missing. The change it records for undo and
// restore names no team or initiative as removed, except by the edit itself.
func TestEditAnswerOfToolWithoutUnreadLists(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	project := f.project(t, "Shared project", f.public)
	f.patch(t, "/api/projects/"+project, map[string]any{"dependencyIds": []string{f.project(t, "Other project", f.public)}})
	initiative := f.initiative(t, map[string]any{"name": "Shared initiative", "projectIds": []string{project}})
	service, peer := f.peers.servers[0], f.peers.stores[1]
	hook := &changesBeforeWrite{Redis: service.coordinator}
	f.peers.stores[0].SetWorkspaceCoordinator(hook)

	for _, edit := range []struct {
		arguments map[string]any
		unread    []string
		recorded  []string
	}{
		{map[string]any{}, []string{"teamIds", "initiatives", "dependencyIds"}, []string{"name"}},
		{map[string]any{"removeInitiatives": []any{initiative}}, []string{"initiatives", "dependencyIds"}, []string{"name", "setInitiatives"}},
	} {
		_, user := resourceAccessScaleJoin(t, f.scalePlatformFixture, "Member", idgen.New("unread-tool-")+"@example.test", "member", f.public)
		name := idgen.New("Name ")
		edit.arguments["id"], edit.arguments["name"] = project, name
		raw, _ := json.Marshal(edit.arguments)
		call := domain.AgentToolCall{Name: "save_project", Arguments: raw}
		r := httptest.NewRequest(http.MethodPost, "/", nil)
		r = r.WithContext(context.WithValue(t.Context(), workspaceKeyContextKey{}, f.key))
		capture := service.captureAgentToolChange(r, domain.Bootstrap{Viewer: user}, call)
		if capture == nil || capture.before == nil {
			t.Fatal("the project was not read before the edit")
		}
		for _, field := range []string{"setTeams", "setInitiatives"} {
			if list, _ := capture.before.Fields[field].([]any); len(list) != 1 {
				t.Fatalf("%s before the edit: %v", field, capture.before.Fields[field])
			}
		}
		hook.after = func() error { return peer.SuspendMember(t.Context(), f.data.Workspace.ID, user.ID) }
		ctx, actor := service.agentChangeActor(r, user)
		result, err := service.callFlowTool(context.WithValue(ctx, agentChangeCaptureKey{}, capture), actor, "save_project", edit.arguments)
		if err != nil || hook.err != nil || hook.after != nil {
			t.Fatalf("edit: %v, change: %v", err, hook.err)
		}
		raw, _ = json.Marshal(result)
		var answer map[string]json.RawMessage
		if err := json.Unmarshal(raw, &answer); err != nil || !strings.Contains(string(answer["name"]), name) {
			t.Fatalf("answered %s (%v)", raw, err)
		}
		for _, field := range edit.unread {
			if value, ok := answer[field]; ok {
				t.Errorf("answered %s %s", field, value)
			}
		}
		call.Change = finishAgentChange(f.key, capture, raw)
		if !call.Change.Undoable || !slices.Equal(call.Change.Fields, edit.recorded) {
			t.Fatalf("recorded %v, before %s, after %s", call.Change.Fields, call.Change.Before, call.Change.After)
		}

		// Undo puts back all that the edit changed.
		if err := peer.ResumeMember(t.Context(), f.data.Workspace.ID, user.ID); err != nil {
			t.Fatal(err)
		}
		undone, err := service.applyAgentChange(ctx, actor, call, true)
		if err != nil || undone.State != "undone" || len(undone.Skipped) != 0 {
			t.Fatalf("undo: %+v (%v)", undone, err)
		}
		now := service.captureAgentToolChange(r, domain.Bootstrap{Viewer: user}, call)
		if now == nil || now.before == nil {
			t.Fatal("the project was not read after the undo")
		}
		for field, before := range capture.before.Fields {
			if !agentValuesEqual(now.before.Fields[field], before) {
				t.Errorf("%s after the undo: %v, want %v", field, now.before.Fields[field], before)
			}
		}
	}
}

// Naming what the caller is shown costs an edit few statements more than the
// edit alone. The limits are the ones of the edit before the answer was
// narrowed, plus three, four for an initiative, or ten for an application that
// acts for a person.
func TestEditAnswerStatements(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	if driver := os.Getenv("FLOW_TEST_DATABASE_DRIVER"); driver != "sqlite" {
		t.Skip("the limits are counted on SQLite")
	}
	member, person := resourceAccessScaleJoin(t, f.scalePlatformFixture, "Member", idgen.New("count-")+"@example.test", "member", f.public)
	origin, err := url.Parse(f.host.URL)
	if err != nil {
		t.Fatal(err)
	}
	five := []string{}
	for range 5 {
		five = append(five, f.project(t, "Linked", f.public))
	}
	bare, dependent, linked := f.project(t, "Bare", f.public), f.project(t, "Dependent", f.public), f.project(t, "In two", f.public)
	f.patch(t, "/api/projects/"+dependent, map[string]any{"dependencyIds": five})
	initiative := f.initiative(t, map[string]any{"name": "Five", "projectIds": five})
	for _, name := range []string{"One", "Two"} {
		f.initiative(t, map[string]any{"name": name, "projectIds": []string{linked}})
	}
	open, limited := scaleKey(t, f.scalePlatformFixture, []string{"read", "write"}, nil), scaleKey(t, f.scalePlatformFixture, []string{"read", "write"}, []string{f.public})
	rename := func(client *http.Client, key, path string) func() (int64, string) {
		return func() (int64, string) {
			raw, _ := json.Marshal(map[string]string{"name": idgen.New("Name ")})
			var n requestStatementCounts
			r := httptest.NewRequestWithContext(store.WithSQLStatementObserver(t.Context(), n.observe), http.MethodPatch, path, bytes.NewReader(raw))
			r.Header.Set("X-Workspace-Key", f.key)
			r.Header.Set("Content-Type", "application/json")
			if key != "" {
				r.Header.Set("Authorization", "Bearer "+key)
			} else {
				for _, cookie := range client.Jar.Cookies(origin) {
					r.AddCookie(cookie)
				}
			}
			w := httptest.NewRecorder()
			f.host.Config.Handler.ServeHTTP(w, r)
			if w.Code != http.StatusOK {
				t.Errorf("%s: %d %s", path, w.Code, w.Body)
			}
			return n.snapshot()
		}
	}
	_, key := f.application(t, "read", "write")
	service := f.peers.servers[0]
	ctx, finish := beginMetadataOutputReads(t.Context())
	application, err := f.repository.UserByID(ctx, key.SubjectUserID)
	finish()
	if err != nil {
		t.Fatal(err)
	}
	actor := mcpActor{WorkspaceKey: f.key, User: application, APIKey: key, AuthorizationUserID: person.ID}
	agent := func() (int64, string) {
		var n requestStatementCounts
		ctx := store.WithSQLStatementObserver(t.Context(), n.observe)
		if _, err := service.callFlowTool(mcpRouteContext(ctx, actor), actor, "save_project", map[string]any{"id": dependent, "name": idgen.New("Name ")}); err != nil {
			t.Error(err)
		}
		return n.snapshot()
	}
	for _, edit := range []struct {
		who          string
		before, more int64
		send         func() (int64, string)
	}{
		{"a member, a project", 73, 3, rename(member, "", "/api/projects/"+bare)},
		{"a member, a project with five dependencies", 73, 3, rename(member, "", "/api/projects/"+dependent)},
		// The fourth statement is the check of the access before the write.
		{"a member, an initiative with five projects", 52, 4, rename(member, "", "/api/initiatives/"+initiative)},
		{"a key, a project in two initiatives", 70, 3, rename(nil, open, "/api/projects/"+linked)},
		{"a key of the team, a project in two initiatives", 70, 3, rename(nil, limited, "/api/projects/"+linked)},
		{"an application for a member, a project with five dependencies", 103, 10, agent},
	} {
		edit.send() // The first edit of a caller also records its activity.
		edit.send()
		count, sites := edit.send()
		t.Logf("%s SQL sites %s", edit.who, sites)
		t.Logf("%s: %d statements, before %d", edit.who, count, edit.before)
		if count > edit.before+edit.more {
			t.Errorf("%s: %d statements, at most %d", edit.who, count, edit.before+edit.more)
		}
	}
}
