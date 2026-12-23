package main

import (
	"encoding/json"
	"net/http"
	"slices"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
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
