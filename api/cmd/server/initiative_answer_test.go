package main

import (
	"bytes"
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

// editInitiative sends an edit of an initiative that must succeed and returns the answer.
func (e linkEditor) editInitiative(t *testing.T, id string, input map[string]any) domain.Initiative {
	t.Helper()
	status, body := e.send(t, http.MethodPatch, "/api/initiatives/"+id, input)
	var answer domain.Initiative
	if err := json.Unmarshal([]byte(body), &answer); status != http.StatusOK || err != nil {
		t.Fatalf("edit %v: %d %s (%v)", input, status, body, err)
	}
	return answer
}

// readInitiative returns the initiative as reading it answers.
func (e linkEditor) readInitiative(t *testing.T, id string) domain.Initiative {
	t.Helper()
	status, body := e.send(t, http.MethodGet, "/api/initiatives/"+id, nil)
	var initiative domain.Initiative
	if err := json.Unmarshal([]byte(body), &initiative); status != http.StatusOK || err != nil {
		t.Fatalf("read: %d %s (%v)", status, body, err)
	}
	return initiative
}

// storedInitiative returns an initiative as the administrator, who is in every team,
// reads it.
func (f initiativeLinkFixture) storedInitiative(t *testing.T, id string) domain.Initiative {
	t.Helper()
	data := f.bootstrap(t)
	initiative, err := initiativeByID(&data, id)
	if err != nil {
		t.Fatal(err)
	}
	return *initiative
}

// The web app keeps the answer to an edit and builds the next one from it. The
// answer names the projects that reading the initiative names, and the others
// stay linked.
func TestInitiativeEditFromAnswerKeepsUnseenProjects(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	hidden, shown, second := f.project(t, "Hidden project", f.private), f.project(t, "Shown project", f.public), f.project(t, "Second project", f.public)
	member, _ := resourceAccessScaleJoin(t, f.scalePlatformFixture, "Member", idgen.New("answer-member-")+"@example.test", "member", f.public)
	key := scaleKey(t, f.scalePlatformFixture, []string{"read", "write"}, []string{f.public})
	for _, caller := range []struct {
		who string
		linkEditor
	}{{"a member", linkEditor{f, member, ""}}, {"a limited key", linkEditor{f, http.DefaultClient, key}}} {
		t.Run(caller.who, func(t *testing.T) {
			id := f.initiative(t, map[string]any{"name": "Shared initiative", "projectIds": []string{hidden, shown}})
			check := func(when string, answer domain.Initiative, want, stored []string) {
				t.Helper()
				if !slices.Equal(answer.ProjectIDs, want) {
					t.Errorf("%s: answered %v, want %v", when, answer.ProjectIDs, want)
				}
				if read := caller.readInitiative(t, id); !slices.Equal(read.ProjectIDs, want) {
					t.Errorf("%s: read %v, want %v", when, read.ProjectIDs, want)
				}
				if projects := f.storedInitiative(t, id).ProjectIDs; !slices.Equal(projects, stored) {
					t.Errorf("%s: stored %v, want %v", when, projects, stored)
				}
			}
			answer := caller.editInitiative(t, id, map[string]any{"summary": "Changed"})
			check("changes the summary", answer, []string{shown}, []string{hidden, shown})
			answer = caller.editInitiative(t, id, map[string]any{"summary": "Changed"})
			check("sends the same summary", answer, []string{shown}, []string{hidden, shown})
			answer = caller.editInitiative(t, id, map[string]any{"projectIds": append(slices.Clone(answer.ProjectIDs), second)})
			check("adds a project", answer, []string{shown, second}, []string{hidden, shown, second})
			answer = caller.editInitiative(t, id, map[string]any{"projectIds": slices.DeleteFunc(slices.Clone(answer.ProjectIDs), func(id string) bool { return id == second })})
			check("removes it", answer, []string{shown}, []string{hidden, shown})

			if status, body := caller.send(t, http.MethodPatch, "/api/initiatives/"+id, map[string]any{"projectIds": []string{hidden, shown}}); status != http.StatusForbidden && status != http.StatusNotFound {
				t.Errorf("names the hidden project: %d %s", status, body)
			}
		})
	}
}

// An edit of an initiative's parents changes the parents its caller is shown.
// The others stay with their relation, whichever way the edit is made, and
// neither an answer nor a refusal names them.
func TestInitiativeEditKeepsUnseenParents(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	project := f.project(t, "Shown project", f.public)
	initiative := func(name string, parents ...string) string {
		t.Helper()
		return f.initiative(t, map[string]any{"name": name, "projectIds": []string{project}, "parentInitiativeIds": parents})
	}
	// Below the hidden parent there is room for two levels, which the edited
	// initiative and its sub-initiative take.
	hidden, above := "", []string{}
	for range 3 {
		hidden = f.initiative(t, map[string]any{"name": "Hidden initiative", "leadTeamId": f.private, "parentInitiativeIds": above})
		above = []string{hidden}
	}
	shown, second := initiative("Shown parent"), initiative("Second parent")
	deep := initiative("Four", initiative("Three", initiative("Two", initiative("One"))))
	relations := func(id string) map[string]string {
		t.Helper()
		ids := map[string]string{}
		for _, relation := range f.bootstrap(t).InitiativeRelations {
			if relation.InitiativeID == id && relation.Type == "parent" {
				ids[relation.RelatedInitiativeID] = relation.ID
			}
		}
		return ids
	}
	member, _ := resourceAccessScaleJoin(t, f.scalePlatformFixture, "Member", idgen.New("parents-member-")+"@example.test", "member", f.public)
	key := scaleKey(t, f.scalePlatformFixture, []string{"read", "write"}, []string{f.public})
	for _, caller := range []struct {
		who string
		linkEditor
	}{{"a member", linkEditor{f, member, ""}}, {"a limited key", linkEditor{f, http.DefaultClient, key}}} {
		t.Run(caller.who, func(t *testing.T) {
			id := initiative("Child")
			f.patch(t, "/api/initiatives/"+id, map[string]any{"parentInitiativeIds": []string{hidden, shown}})
			relation := relations(id)[hidden]
			if relation == "" {
				t.Fatal("the hidden parent has no relation")
			}
			stored := func(when string, want ...string) {
				t.Helper()
				if parents := f.storedInitiative(t, id).ParentInitiativeIDs; !slices.Equal(parents, want) {
					t.Errorf("%s: stored %v, want %v", when, parents, want)
				}
				if kept := relations(id); kept[hidden] != relation || len(kept) != len(want) {
					t.Errorf("%s: stored the relations %v, want %v with %s", when, kept, want, relation)
				}
			}
			edit := func(when string, input map[string]any, want ...string) domain.Initiative {
				t.Helper()
				answer := caller.editInitiative(t, id, input)
				if !slices.Equal(answer.ParentInitiativeIDs, want) {
					t.Errorf("%s: answered %v, want %v", when, answer.ParentInitiativeIDs, want)
				}
				if read := caller.readInitiative(t, id); !slices.Equal(read.ParentInitiativeIDs, want) {
					t.Errorf("%s: read %v, want %v", when, read.ParentInitiativeIDs, want)
				}
				return answer
			}
			refused := func(when string, parents []string, statuses ...int) {
				t.Helper()
				status, body := caller.send(t, http.MethodPatch, "/api/initiatives/"+id, map[string]any{"parentInitiativeIds": parents})
				if !slices.Contains(statuses, status) || strings.Contains(body, hidden) || strings.Contains(body, "Hidden initiative") {
					t.Errorf("%s: %d %s", when, status, body)
				}
			}

			answer := edit("changes the summary", map[string]any{"summary": "Changed"}, shown)
			stored("changes the summary", hidden, shown)
			edit("sends the answer back", map[string]any{"parentInitiativeIds": answer.ParentInitiativeIDs, "summary": "Again"}, shown)
			stored("sends the answer back", hidden, shown)
			answer = edit("adds a parent", map[string]any{"parentInitiativeIds": append(slices.Clone(answer.ParentInitiativeIDs), second)}, shown, second)
			stored("adds a parent", hidden, shown, second)
			answer = edit("removes every parent it is shown", map[string]any{"parentInitiativeIds": []string{}})
			stored("removes every parent it is shown", hidden)
			edit("sends no parents back", map[string]any{"parentInitiativeIds": answer.ParentInitiativeIDs, "summary": "Without parents"})
			stored("sends no parents back", hidden)
			child := initiative("Sub-initiative", id)
			edit("sets a parent", map[string]any{"parentInitiativeIds": []string{shown}}, shown)
			stored("sets a parent", hidden, shown)

			// The rules for a hierarchy hold for the parents that the caller adds.
			refused("makes a cycle", []string{shown, child}, http.StatusBadRequest)
			refused("nests too deep", []string{shown, deep}, http.StatusBadRequest)
			refused("names the hidden parent", []string{hidden, shown}, http.StatusForbidden, http.StatusNotFound)
			stored("is refused", hidden, shown)
			f.patch(t, "/api/initiatives/"+child, map[string]any{"parentInitiativeIds": []string{}})

			// A single relation can be removed when its other end is shown.
			if status, body := caller.send(t, http.MethodDelete, "/api/initiatives/"+id+"/relations/"+relation, nil); status != http.StatusForbidden && status != http.StatusNotFound {
				t.Errorf("removes the hidden relation: %d %s", status, body)
			}
			if status, body := caller.send(t, http.MethodDelete, "/api/initiatives/"+id+"/relations/"+relations(id)[shown], nil); status != http.StatusNoContent {
				t.Errorf("removes the shown relation: %d %s", status, body)
			}
			stored("removes the shown relation", hidden)

			// A kept parent in a cycle that is stored already does not refuse
			// another parent.
			looped := f.initiative(t, map[string]any{"name": "Hidden initiative", "leadTeamId": f.private})
			inLoop := initiative("In a cycle", looped)
			if err := f.peers.stores[0].MutateWorkspace(workspaceFixtureContext(t.Context()), f.key, "test.initiative_cycle", looped, nil, func(data *domain.Bootstrap) error {
				above, err := initiativeByID(data, looped)
				if err == nil {
					above.ParentInitiativeIDs = []string{inLoop}
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if answer := caller.editInitiative(t, inLoop, map[string]any{"parentInitiativeIds": []string{shown}}); !slices.Equal(answer.ParentInitiativeIDs, []string{shown}) {
				t.Errorf("adds a parent beside a cycle: answered %v", answer.ParentInitiativeIDs)
			}
			if parents := f.storedInitiative(t, inLoop).ParentInitiativeIDs; !slices.Equal(parents, []string{looped, shown}) {
				t.Errorf("adds a parent beside a cycle: stored %v", parents)
			}

			if caller.token != "" {
				_, response := mcpWithToken(t, f.host.Config.Handler, caller.token, "tools/call", map[string]any{"name": "save_initiative", "arguments": map[string]any{"id": id, "parentInitiatives": []string{second}}}, nil)
				raw, err := json.Marshal(response)
				if result, _ := response["result"].(map[string]any); err != nil || result == nil || result["isError"] == true || strings.Contains(string(raw), hidden) {
					t.Errorf("save_initiative: %s (%v)", raw, err)
				}
				stored("save_initiative", hidden, second)
			}
		})
	}

	// Who is shown every parent can take each away.
	id := initiative("Child", hidden, shown)
	f.patch(t, "/api/initiatives/"+id, map[string]any{"parentInitiativeIds": []string{shown}})
	if parents := f.storedInitiative(t, id).ParentInitiativeIDs; !slices.Equal(parents, []string{shown}) {
		t.Errorf("the administrator removes the hidden parent: stored %v", parents)
	}
}

// A parent that is stored already is not checked again, so a hierarchy that is
// wrong in the store does not refuse the change of another parent.
func TestInitiativeEditChecksAddedParents(t *testing.T) {
	edit := func(parents ...string) error {
		data := domain.Bootstrap{Initiatives: []domain.Initiative{
			{ID: "edited", ParentInitiativeIDs: []string{"stored"}},
			{ID: "stored", ParentInitiativeIDs: []string{"edited"}},
			{ID: "below", ParentInitiativeIDs: []string{"edited"}},
			{ID: "other"},
		}}
		return applyInitiativeUpdate(&data, &data.Initiatives[0], domain.InitiativeMutationInput{ParentInitiativeIDs: &parents})
	}
	if err := edit("stored", "other"); err != nil {
		t.Errorf("adds a parent beside a stored one: %v", err)
	}
	if err := edit("stored", "below"); err == nil {
		t.Error("adds a sub-initiative as a parent")
	}
}

// An internal call may name no person. An edit that sends neither teams, nor
// projects, nor parents does not need one, and its answer names none of them.
func TestInitiativeEditWithoutAccess(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	project := f.project(t, "Linked", f.public)
	id := f.initiative(t, map[string]any{"name": "Shared", "projectIds": []string{project}, "contributingTeamIds": []string{f.public}})
	edit := func(input map[string]any) (int, domain.Initiative) {
		t.Helper()
		raw, err := json.Marshal(input)
		if err != nil {
			t.Fatal(err)
		}
		ctx := store.WithColdWork(store.ContextWithActor(t.Context(), f.data.Viewer), "flow tool")
		r := httptest.NewRequest(http.MethodPatch, "/api/initiatives/"+id, bytes.NewReader(raw)).WithContext(ctx)
		r.Header.Set("X-Workspace-Key", f.key)
		r.SetPathValue("id", id)
		w := httptest.NewRecorder()
		f.peers.servers[0].updateInitiative(w, r)
		var answer domain.Initiative
		if err := json.Unmarshal(w.Body.Bytes(), &answer); err != nil {
			t.Fatal(w.Code, err)
		}
		return w.Code, answer
	}
	for _, field := range []string{"projectIds", "contributingTeamIds", "parentInitiativeIds"} {
		if status, _ := edit(map[string]any{field: []string{}}); status != http.StatusForbidden {
			t.Errorf("nobody sends %s: %d", field, status)
		}
	}
	status, answer := edit(map[string]any{"summary": "Again"})
	if status != http.StatusOK || answer.Summary != "Again" || len(answer.ProjectIDs)+len(answer.ContributingTeamIDs) != 0 {
		t.Errorf("a new summary: %d, answered %q, the projects %v and the teams %v", status, answer.Summary, answer.ProjectIDs, answer.ContributingTeamIDs)
	}
	data := f.bootstrap(t)
	stored, err := initiativeByID(&data, id)
	if err != nil || !slices.Equal(stored.ProjectIDs, []string{project}) || !slices.Equal(stored.ContributingTeamIDs, []string{f.public}) {
		t.Errorf("stored %+v (%v)", stored, err)
	}
}
