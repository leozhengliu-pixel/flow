package main

import (
	"encoding/json"
	"errors"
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

// routeTool is a tool and the API request that does the same. mark is a text,
// or for a reminder a time, that is found in what the call stores.
type routeTool struct {
	when, tool, method, path string
	args, input              func(mark string) map[string]any
	reminder                 bool
	// limited reports that the settings of limit keep it for administrators.
	limited bool
}

func (f commentToolFixture) routeTools() []routeTool {
	team := f.data.Teams[0].ID
	named := func(input map[string]any, key string) func(string) map[string]any {
		return func(mark string) map[string]any {
			set := map[string]any{key: mark}
			for name, value := range input {
				set[name] = value
			}
			return set
		}
	}
	return []routeTool{
		{when: "post an initiative update", tool: "save_status_update", method: http.MethodPost, path: "/api/initiatives/" + f.initiative + "/updates", limited: true,
			args: named(map[string]any{"type": "initiative", "initiative": f.initiative, "health": "onTrack"}, "body"), input: named(map[string]any{"health": "onTrack"}, "body")},
		{when: "post a project update", tool: "save_status_update", method: http.MethodPost, path: "/api/projects/" + f.project + "/updates",
			args: named(map[string]any{"type": "project", "project": f.project, "health": "onTrack"}, "body"), input: named(map[string]any{"health": "onTrack"}, "body")},
		{when: "remind of an initiative", tool: "create_reminder", method: http.MethodPost, path: "/api/initiatives/" + f.initiative + "/reminders", reminder: true, limited: true,
			args: named(map[string]any{"initiative": f.initiative}, "remindAt"), input: named(nil, "remindAt")},
		{when: "remind of a project", tool: "create_reminder", method: http.MethodPost, path: "/api/projects/" + f.project + "/reminders", reminder: true,
			args: named(map[string]any{"project": f.project}, "remindAt"), input: named(nil, "remindAt")},
		{when: "remind of an issue", tool: "create_reminder", method: http.MethodPost, path: "/api/issue-records/" + f.issue + "/reminders", reminder: true,
			args: named(map[string]any{"issue": f.issue}, "remindAt"), input: named(nil, "remindAt")},
		{when: "create an issue label", tool: "create_issue_label", method: http.MethodPost, path: "/api/labels", limited: true,
			args: named(nil, "name"), input: named(nil, "name")},
		{when: "create an initiative label", tool: "create_initiative_label", method: http.MethodPost, path: "/api/labels", limited: true,
			args: named(nil, "name"), input: named(map[string]any{"resourceType": "initiative"}, "name")},
		{when: "create a label group", tool: "create_issue_label", method: http.MethodPost, path: "/api/label-groups", limited: true,
			args: named(map[string]any{"isGroup": true}, "name"), input: named(nil, "name")},
		{when: "create a team's label", tool: "create_issue_label", method: http.MethodPost, path: "/api/teams/" + team + "/labels", limited: true,
			args: named(map[string]any{"teamId": team}, "name"), input: named(nil, "name")},
		{when: "create a team's label group", tool: "create_issue_label", method: http.MethodPost, path: "/api/label-groups", limited: true,
			args: named(map[string]any{"teamId": team, "isGroup": true}, "name"), input: named(map[string]any{"scope": team}, "name")},
	}
}

var routeToolMarks int

func (r routeTool) mark() string {
	if !r.reminder {
		return idgen.New("mark_")
	}
	routeToolMarks++
	return time.Now().UTC().Truncate(time.Hour).Add(48*time.Hour + time.Duration(routeToolMarks)*time.Second).Format(time.RFC3339)
}

// limit sets who may edit initiatives and labels: every member, or the
// administrators and owners.
func (f commentToolFixture) limit(t *testing.T, limited bool) {
	t.Helper()
	workspace, team := "members", "allMembers"
	if limited {
		workspace, team = "admins", "owners"
	}
	authRequest[any](t, f.admin, http.MethodPatch, f.host.URL+"/api/workspace/preferences", map[string]any{"initiativePermission": workspace, "labelPermission": workspace}, f.key, http.StatusOK)
	authRequest[any](t, f.admin, http.MethodPatch, f.host.URL+"/api/teams/"+f.data.Teams[0].ID+"/settings", map[string]any{"labelPermission": team}, f.key, http.StatusOK)
}

// marked counts the records that hold each mark.
func (f commentToolFixture) marked(t *testing.T) func(mark string) int {
	t.Helper()
	records := []string{}
	add := func(texts ...string) { records = append(records, texts...) }
	err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), f.key, "test.read", "", nil, func(data *domain.Bootstrap) error {
		for _, label := range data.Labels {
			add(label.Name)
		}
		for _, group := range data.LabelGroups {
			add(group.Name)
		}
		for _, update := range data.ProjectUpdates[f.project] {
			add(update.Body)
		}
		for _, update := range data.InitiativeUpdates[f.initiative] {
			add(update.Body)
		}
		for _, notification := range data.Notifications {
			if notification.Category == "reminders" && notification.SnoozedUntil != nil {
				add(notification.SnoozedUntil.UTC().Format(time.RFC3339))
			}
		}
		return store.ErrNoMutation
	})
	if err != nil && !errors.Is(err, store.ErrNoMutation) {
		t.Fatal(err)
	}
	return func(mark string) int {
		return len(slices.DeleteFunc(slices.Clone(records), func(text string) bool { return text != mark }))
	}
}

// With a key, a tool does what the same request does over the API, and refuses
// the rest with the same words.
func TestToolsNeedWhatTheirRoutesNeed(t *testing.T) {
	f := newCommentToolFixture(t)
	callers := []string{"colleague", "admin", "guest", "outsider", "app"}
	type outcome struct {
		when, mark string
		stored     bool
	}
	outcomes := []outcome{}
	for _, limited := range []bool{false, true} {
		f.limit(t, limited)
		for _, r := range f.routeTools() {
			for _, caller := range callers {
				when := caller + ": " + r.when + ", limited=" + strconv.FormatBool(limited)
				overAPI, withTool := r.mark(), r.mark()
				status, body := f.send(t, caller, r.method, r.path, r.input(overAPI))
				var answer struct{ Error string }
				if err := json.Unmarshal([]byte(body), &answer); err != nil || (status < http.StatusBadRequest) != (answer.Error == "") {
					t.Fatalf("%s over the API: %d %s", when, status, body)
				}
				_, said := f.tool(t, caller, r.tool, r.args(withTool))
				// The tool does not find what the caller cannot see.
				if said != answer.Error && (answer.Error == "" || !strings.Contains(said, "not found")) {
					t.Errorf("%s: the tool says %q and the API %q", when, said, answer.Error)
				}
				if caller == "colleague" && (answer.Error == "") != !(limited && r.limited) || caller == "admin" && answer.Error != "" {
					t.Errorf("%s over the API: %q", when, answer.Error)
				}
				outcomes = append(outcomes, outcome{when + " over the API", overAPI, answer.Error == ""}, outcome{when + " with the tool", withTool, answer.Error == ""})
			}
		}
	}
	marked := f.marked(t)
	for _, o := range outcomes {
		if got := marked(o.mark) > 0; got != o.stored {
			t.Errorf("%s: stored=%t", o.when, got)
		}
	}

	// The author needs the permission to edit an initiative update as well.
	f.limit(t, false)
	first := idgen.New("mark_")
	answered, refused := f.tool(t, "colleague", "save_status_update", map[string]any{"type": "initiative", "initiative": f.initiative, "body": first})
	var update struct{ ID string }
	if err := json.Unmarshal([]byte(answered), &update); err != nil || refused != "" || update.ID == "" {
		t.Fatalf("post an update: %q %q", answered, refused)
	}
	f.limit(t, true)
	second := idgen.New("mark_")
	status, body := f.send(t, "colleague", http.MethodPatch, "/api/initiatives/"+f.initiative+"/updates/"+update.ID, map[string]any{"body": second})
	_, refused = f.tool(t, "colleague", "save_status_update", map[string]any{"type": "initiative", "initiative": f.initiative, "id": update.ID, "body": second})
	if status != http.StatusForbidden || refused == "" || !strings.Contains(body, refused) {
		t.Errorf("edit an update: the tool says %q and the API %d %s", refused, status, body)
	}
	if marked := f.marked(t); marked(first) != 1 || marked(second) != 0 {
		t.Errorf("a refused edit is stored: %d of the first text, %d of the second", marked(first), marked(second))
	}
}

// An application that acts for a person may do what the person may, also what
// the workspace keeps for administrators. It sets no reminders for a person.
func TestToolsOfAnApplicationNeedThePersonsPermission(t *testing.T) {
	f := newCommentToolFixture(t)
	type outcome struct {
		when, mark string
		stored     bool
	}
	outcomes := []outcome{}
	for _, limited := range []bool{false, true} {
		f.limit(t, limited)
		for _, r := range f.routeTools() {
			for _, person := range []string{"colleague", "admin", "guest"} {
				allowed := !r.reminder && (person == "admin" || person == "colleague" && !(limited && r.limited) || person == "guest" && !r.limited)
				when, mark := "for the "+person+": "+r.when+", limited="+strconv.FormatBool(limited), r.mark()
				if err := f.toolFor(t, person, r.tool, r.args(mark)); (err == nil) != allowed {
					t.Errorf("%s: %v", when, err)
				}
				outcomes = append(outcomes, outcome{when, mark, allowed})
			}
		}
	}
	marked := f.marked(t)
	for _, o := range outcomes {
		if got := marked(o.mark) > 0; got != o.stored {
			t.Errorf("%s: stored=%t", o.when, got)
		}
	}
}

// Who may edit initiatives is a setting of the workspace. It counts for the
// person when an application saves an initiative for one.
func TestSavingAnInitiativeForAPersonFollowsTheSetting(t *testing.T) {
	f := newCommentToolFixture(t)
	type outcome struct {
		when, name string
		stored     bool
	}
	outcomes := []outcome{}
	for _, limited := range []bool{false, true} {
		f.limit(t, limited)
		for _, person := range []string{"colleague", "admin"} {
			for _, edit := range []bool{false, true} {
				name, allowed := idgen.New("mark_"), person == "admin" || !limited
				when, args := person+" creates", map[string]any{"name": name}
				if edit {
					// Every edit has its own initiative, so that no later one hides it.
					id := authRequest[struct{ ID string }](t, f.admin, http.MethodPost, f.host.URL+"/api/initiatives", map[string]any{"name": "Initiative"}, f.key, http.StatusCreated).ID
					when, args["id"] = person+" edits", id
				}
				when += ", limited=" + strconv.FormatBool(limited)
				err := f.toolFor(t, person, "save_initiative", args)
				if allowed && err != nil || !allowed && (err == nil || !strings.Contains(err.Error(), workspaceRoleRefusal)) {
					t.Errorf("%s: %v", when, err)
				}
				outcomes = append(outcomes, outcome{when, name, allowed})
			}
		}
	}
	data := authRequest[domain.Bootstrap](t, f.admin, http.MethodGet, f.host.URL+"/api/bootstrap", nil, f.key, http.StatusOK)
	for _, o := range outcomes {
		if got := slices.ContainsFunc(data.Initiatives, func(item domain.Initiative) bool { return item.Name == o.name }); got != o.stored {
			t.Errorf("%s: stored=%t", o.when, got)
		}
	}
}

// The answers have a fixed form, and a call that is repeated with its key is
// answered again and stored once.
func TestToolAnswersAndRepeatedCalls(t *testing.T) {
	f := newCommentToolFixture(t)
	f.limit(t, false)
	team, person := f.data.Teams[0].ID, f.people["colleague"].ID
	marks := map[string]string{}
	for _, r := range f.routeTools() {
		mark := r.mark()
		marks[r.when] = mark
		want := map[string]any{"name": mark, "color": "#5e6ad2", "scope": "Workspace", "resourceType": "issue", "creatorId": person}
		switch r.when {
		case "post an initiative update":
			want = map[string]any{"type": "initiative", "parentId": f.initiative, "name": "Initiative", "health": "onTrack", "body": mark}
		case "post a project update":
			want = map[string]any{"type": "project", "parentId": f.project, "name": "Project", "health": "onTrack", "body": mark}
		case "remind of an initiative", "remind of a project", "remind of an issue":
			want = map[string]any{"remindAt": mark}
		case "create an initiative label":
			want["resourceType"] = "initiative"
		case "create a label group":
			delete(want, "creatorId")
		case "create a team's label":
			want["scope"] = team
		case "create a team's label group":
			delete(want, "creatorId")
			want["scope"] = team
		}
		args := r.args(mark)
		args["idempotencyKey"] = idgen.New("tool-call-")
		repeated := map[string]any{}
		for name, value := range args {
			repeated[name] = value
		}
		answered, refused := f.tool(t, "colleague", r.tool, args)
		again, refusedAgain := f.tool(t, "colleague", r.tool, repeated)
		if refused != "" || refusedAgain != "" || again != answered {
			t.Errorf("%s: %q %q, and again %q %q", r.when, answered, refused, again, refusedAgain)
			continue
		}
		var got map[string]any
		if err := json.Unmarshal([]byte(answered), &got); err != nil {
			t.Fatal(err)
		}
		if id, _ := got["id"].(string); id == "" {
			t.Errorf("%s: no ID in %s", r.when, answered)
		}
		for name, value := range want {
			if got[name] != value {
				t.Errorf("%s: %s is %v, want %v", r.when, name, got[name], value)
			}
		}
		if target, reminder := got["target"].(map[string]any); r.reminder && (!reminder || target["id"] == "" || target["type"] == "") {
			t.Errorf("%s: %s", r.when, answered)
		}
	}
	marked := f.marked(t)
	for when, mark := range marks {
		if got := marked(mark); got != 1 {
			t.Errorf("%s: stored %d times", when, got)
		}
	}
}
