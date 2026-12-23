package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

// listIn returns a list of a record that a request answered with, sorted.
func listIn(t *testing.T, status int, body, field string) []string {
	t.Helper()
	var record map[string]json.RawMessage
	list := []string{}
	if err := json.Unmarshal([]byte(body), &record); err != nil || status != http.StatusOK || json.Unmarshal(record[field], &list) != nil {
		t.Fatalf("%s: %d %s", field, status, body)
	}
	return sortedStrings(list)
}

// The answer to an edit names a parent that somebody else added between the
// edit's decision and its write, so that sending the answer back takes nothing
// away. It does not name one that the caller cannot see.
func TestInitiativeEditAnswersWithParentAddedMeanwhile(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	project := f.project(t, "Project", f.public)
	parent, second := f.initiative(t, map[string]any{"name": "Parent"}), f.initiative(t, map[string]any{"name": "Second parent"})
	hidden := f.initiative(t, map[string]any{"name": "Private initiative", "leadTeamId": f.private})
	client, _ := resourceAccessScaleJoin(t, f.scalePlatformFixture, "Member", idgen.New("meanwhile-")+"@example.test", "member", f.public)
	member := linkEditor{f, client, ""}
	hook := &changesBeforeWrite{Redis: f.peers.servers[0].coordinator}
	f.peers.stores[0].SetWorkspaceCoordinator(hook)
	for _, field := range []string{"contributingTeamIds", "parentInitiativeIds", "projectIds"} {
		for _, added := range []string{second, hidden} {
			for _, relation := range []bool{false, true} {
				path := "/api/initiatives/" + f.initiative(t, map[string]any{"name": "Edited", "projectIds": []string{project}, "parentInitiativeIds": []string{parent}})
				when := fmt.Sprintf("an edit of %s, %s added as a relation %v", field, added, relation)
				epoch := f.epoch(t)
				hook.err, hook.writes, hook.change = nil, 1, func() error {
					method, address, body, want := http.MethodPatch, path, fmt.Sprintf(`{"parentInitiativeIds":[%q,%q]}`, parent, added), http.StatusOK
					if relation {
						method, address, body, want = http.MethodPost, path+"/relations", fmt.Sprintf(`{"type":"parent","relatedInitiativeId":%q}`, added), http.StatusCreated
					}
					if status, answer := f.request(t, f.admin, "", method, f.peers.second.URL+address, body); status != want {
						return fmt.Errorf("the other edit: %d %s", status, answer)
					}
					if after := f.epoch(t); after != epoch {
						return fmt.Errorf("the other edit moved the policy epoch from %s to %s", epoch, after)
					}
					return nil
				}
				// The projects are shortened, so that this write needs the access too.
				value := map[string][]string{"contributingTeamIds": {f.public}, "parentInitiativeIds": {parent}, "projectIds": {}}[field]
				status, body := member.send(t, http.MethodPatch, path, map[string]any{field: value, "name": "Renamed"})
				if hook.err != nil || hook.writes != 0 {
					t.Fatalf("%s: %v", when, hook.err)
				}
				read, shown := member.send(t, http.MethodGet, path, nil)
				want := []string{parent}
				if added == second {
					want = sortedStrings([]string{parent, second})
				}
				if got := listIn(t, status, body, "parentInitiativeIds"); !slices.Equal(got, want) {
					t.Errorf("%s: answered the parents %v, want %v", when, got, want)
				}
				if got := listIn(t, read, shown, "parentInitiativeIds"); !slices.Equal(got, want) {
					t.Errorf("%s: reading shows the parents %v, want %v", when, got, want)
				}
			}
		}
	}
}

// An edit records for undo the fields that its call names. A team that its
// caller loses, or a field that somebody else edits, during the edit is not a
// change of the edit, and undo leaves it alone.
func TestEditAnswerOfToolRecordsNamedFields(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	service, peer := f.peers.servers[0], f.peers.stores[1]
	hook := &changesBeforeWrite{Redis: service.coordinator}
	f.peers.stores[0].SetWorkspaceCoordinator(hook)
	for _, record := range []struct {
		tool, path, id string
		arguments      map[string]any
		recorded       []string
	}{
		{"save_project", "/api/projects/", f.project(t, "Project", f.public), map[string]any{}, []string{"name"}},
		{"save_project", "/api/projects/", f.project(t, "Project", f.public), map[string]any{"description": "Agent text"}, []string{"description", "name"}},
		{"save_initiative", "/api/initiatives/", f.initiative(t, map[string]any{"name": "Initiative"}), map[string]any{"icon": "Rocket"}, []string{"icon", "name"}},
	} {
		if record.tool == "save_project" {
			f.patch(t, record.path+record.id, map[string]any{"teamIds": []string{f.public, f.private}})
		}
		_, user := resourceAccessScaleJoin(t, f.scalePlatformFixture, "Member", idgen.New("named-")+"@example.test", "member", f.public, f.private)
		record.arguments["id"], record.arguments["name"] = record.id, idgen.New("Agent ")
		raw, _ := json.Marshal(record.arguments)
		call := domain.AgentToolCall{Name: record.tool, Arguments: raw}
		r := httptest.NewRequest(http.MethodPost, "/", nil)
		r = r.WithContext(context.WithValue(t.Context(), workspaceKeyContextKey{}, f.key))
		capture := service.captureAgentToolChange(r, domain.Bootstrap{Viewer: user}, call)
		if capture == nil || capture.before == nil {
			t.Fatal("the record was not read before the edit")
		}
		hook.err, hook.writes, hook.change = nil, 1, func() error {
			if status, body := f.request(t, f.admin, "", http.MethodPatch, f.peers.second.URL+record.path+record.id, `{"summary":"Human summary"}`); status != http.StatusOK {
				return fmt.Errorf("the other edit: %d %s", status, body)
			}
			return nil
		}
		hook.after = func() error {
			return peer.SetTeamMembership(t.Context(), f.data.Workspace.ID, f.private, user.ID, "member", false)
		}
		ctx, actor := service.agentChangeActor(r, user)
		result, err := service.callFlowTool(context.WithValue(ctx, agentChangeCaptureKey{}, capture), actor, record.tool, record.arguments)
		if err != nil || hook.err != nil || hook.writes != 0 || hook.after != nil {
			t.Fatalf("%s: %v, change: %v", record.tool, err, hook.err)
		}
		raw, _ = json.Marshal(result)
		call.Change = finishAgentChange(f.key, capture, raw)
		if !call.Change.Undoable || !slices.Equal(call.Change.Fields, record.recorded) {
			t.Errorf("%s %v recorded %v, before %s, after %s", record.tool, record.arguments, call.Change.Fields, call.Change.Before, call.Change.After)
		}
		if undone, err := service.applyAgentChange(ctx, actor, call, true); err != nil || undone.State != "undone" || len(undone.Skipped) != 0 {
			t.Errorf("undo of %s %v: %+v (%v)", record.tool, record.arguments, undone, err)
		}
		status, body := linkEditor{f, f.admin, ""}.send(t, http.MethodGet, record.path+record.id, nil)
		var now struct{ Name, Summary string }
		if err := json.Unmarshal([]byte(body), &now); err != nil || status != http.StatusOK || now.Name == record.arguments["name"] || now.Summary != "Human summary" {
			t.Errorf("after the undo of %s %v: %d %s (%v)", record.tool, record.arguments, status, body, err)
		}
		if record.tool == "save_project" {
			if teams := listIn(t, status, body, "teamIds"); !slices.Equal(teams, sortedStrings([]string{f.public, f.private})) {
				t.Errorf("after the undo the project has the teams %v", teams)
			}
		}
	}
}

// A key that is limited to teams is shown neither by the answer nor by reading
// the initiative a parent without a project of these teams, and its empty list
// keeps that parent.
func TestInitiativeEditByKeyKeepsUnreadParent(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	project := f.project(t, "Shown project", f.public)
	unread := f.initiative(t, map[string]any{"name": "Without a project", "leadTeamId": f.public})
	parent := f.initiative(t, map[string]any{"name": "With a project", "projectIds": []string{project}})
	id := f.initiative(t, map[string]any{"name": "Edited", "projectIds": []string{project}, "parentInitiativeIds": []string{unread, parent}})
	key := linkEditor{f, http.DefaultClient, scaleKey(t, f.scalePlatformFixture, []string{"read", "write"}, []string{f.public})}
	if parents := key.readInitiative(t, id).ParentInitiativeIDs; !slices.Equal(parents, []string{parent}) {
		t.Errorf("reading shows the parents %v, want %v", parents, []string{parent})
	}
	if parents := key.editInitiative(t, id, map[string]any{"parentInitiativeIds": []string{}}).ParentInitiativeIDs; len(parents) != 0 {
		t.Errorf("answered the parents %v", parents)
	}
	if parents := key.readInitiative(t, id).ParentInitiativeIDs; len(parents) != 0 {
		t.Errorf("reading then shows the parents %v", parents)
	}
	if parents := f.storedInitiative(t, id).ParentInitiativeIDs; !slices.Equal(parents, []string{unread}) {
		t.Errorf("stored the parents %v, want %v", parents, []string{unread})
	}
}
