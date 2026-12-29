package main

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"

	"flow/api/internal/store"
)

func TestDirectoryMembersStatements(t *testing.T) {
	f := seedDirectory(t, 12, 2, 800)
	for _, n := range []int{1, 5, 800} {
		g, before, after := f.group(t, n)
		for range 2 {
			got := f.replace(t, g, before, after)
			if got.statements["add"] != (len(after)+499)/500 || got.statements["remove"] != (len(before)+499)/500 {
				t.Errorf("%d people: %v", n, got.statements)
			}
			before, after = after, before
		}
	}
}

func TestTeamJoinStatements(t *testing.T) {
	f := seedDirectory(t, 12, 2, 8)
	for _, n := range []int{1, 100} {
		invite := f.join(t, false, n)
		app := f.join(t, true, n)
		if invite.statements["parent"] != 1 || invite.rows["parent"] != 0 || app.statements["team"] != 1 {
			t.Errorf("%d teams: invitation %v installation %v", n, invite.statements, app.statements)
		}
	}
}

// Compare issue versions, history and counts in place. Keep only new events
// and audits, excluding their generated IDs, request IDs and timestamps.
func (f directoryFixture) effects(t *testing.T, run func()) []any {
	t.Helper()
	ws := f.data.Workspace
	before := f.syncState(t)
	known := map[string]bool{}
	for _, entry := range auditLogOf(t, f.repository, ws.URLKey) {
		known[entry.ID] = true
	}
	run()
	after := f.syncState(t)
	old, events := before.Events, after.Events
	before.Events, after.Events = nil, nil
	if !reflect.DeepEqual(before, after) {
		t.Fatal("issue rows, versions, history or counts changed")
	}
	if len(events) < len(old) || !reflect.DeepEqual(old, events[:len(old)]) && len(old) > 0 {
		t.Fatal("prior events changed")
	}
	var result []any
	for _, row := range events[len(old):] {
		result = append(result, row[1:])
	}
	for _, entry := range auditLogOf(t, f.repository, ws.URLKey) {
		if !known[entry.ID] {
			result = append(result, []any{entry.Action, entry.ResourceType, entry.ResourceID, entry.Metadata})
		}
	}
	return result
}

func TestDirectoryMembersDifferential(t *testing.T) {
	f := seedDirectory(t, 12, 2, 8)
	ws := f.data.Workspace.ID
	people := slices.DeleteFunc(slices.Clone(f.people), func(id string) bool { return id == f.data.Viewer.ID })[:4]
	before, after := []string{people[0], people[2]}, []string{people[1], people[3]}
	ctx := t.Context()
	if _, err := f.db.Exec("INSERT INTO scim_user_roles(workspace_id,user_id,role,updated_at) SELECT workspace_id,user_id,'guest',joined_at FROM workspace_memberships WHERE workspace_id=? AND user_id<>?", ws, f.data.Viewer.ID); err != nil {
		t.Fatal(err)
	}
	g, _, err := f.repository.CreateSCIMGroupWithMembers(ctx, ws, "", "flow-admins", "admin", before)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.repository.UpdateMemberRole(ctx, ws, f.data.Viewer.ID, "member"); err != nil {
		t.Fatal(err)
	}
	for _, id := range after {
		f.versionSQL(t, "UPDATE workspace_memberships SET role='guest' WHERE workspace_id=? AND user_id=?", ws, id)
	}
	repairFixtureJournal(t, f.repository)
	edit := store.SCIMGroupMemberEdit{Replace: true, Add: after}
	// A failure after membership writes must leave the original version and list.
	cancelled, cancel := context.WithCancel(ctx)
	defer cancel()
	hit := false
	stopped := store.WithSQLStatementObserver(cancelled, func(q string) {
		if strings.HasPrefix(q, "UPDATE workspace_memberships SET role=") {
			hit = true
			cancel()
		}
	})
	_, _, err = f.repository.EditSCIMGroup(stopped, ws, g.ID, edit)
	saved, readErr := f.repository.SCIMGroup(ctx, ws, g.ID)
	if err == nil || !hit || readErr != nil || !reflect.DeepEqual(saved, g) {
		t.Fatal("interrupted group replacement did not roll back")
	}

	run := func(ctx context.Context) []any {
		t.Helper()
		var result []any
		put := func(ids []string, status int) {
			t.Helper()
			current, err := f.repository.SCIMGroup(ctx, ws, g.ID)
			if err != nil {
				t.Fatal(err)
			}
			var order []string
			observed := store.WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
				if strings.HasPrefix(q, "UPDATE workspace_memberships SET role=? WHERE workspace_id=? AND user_id=?") {
					order = append(order, args[0].(string))
				}
			})
			r := f.put(t, g, ids).WithContext(observed)
			r.Header.Set("If-Match", scimGroupVersion(current))
			w := httptest.NewRecorder()
			f.host.Config.Handler.ServeHTTP(w, r)
			saved, err := f.repository.SCIMGroup(ctx, ws, g.ID)
			if err != nil || w.Code != status {
				t.Fatalf("HTTP %d, group read: %v", w.Code, err)
			}
			if status != 200 {
				if !reflect.DeepEqual(current, saved) {
					t.Fatal("refused edit changed group")
				}
				result = append(result, w.Body.String())
				return
			}
			wantOrder := []string{"admin", "admin", "guest", "guest"}
			if len(ids) == 0 {
				wantOrder = []string{"guest"}
			}
			if !slices.Equal(order, wantOrder) {
				t.Fatalf("role write order %v", order)
			}
			var body scimGroupPayload
			if json.Unmarshal(w.Body.Bytes(), &body) != nil || !slices.Equal(body.memberValues(), ids) || body.DisplayName != g.DisplayName || w.Header().Get("ETag") != scimGroupVersion(saved) || scimGroupVersion(saved) == scimGroupVersion(current) {
				t.Fatal("group answer or version")
			}
			roles, err := f.repository.SCIMMemberStates(ctx, ws, people)
			if err != nil {
				t.Fatal(err)
			}
			admins := 0
			for _, id := range people {
				switch roles[id].Role {
				case "admin":
					admins++
				case "guest":
				default:
					t.Fatal("unexpected role")
				}
				if len(ids) > 0 && (roles[id].Role == "admin") != slices.Contains(ids, id) {
					t.Fatal("administrator handover")
				}
			}
			if admins != max(1, len(ids)) {
				t.Fatal("last administrator")
			}
			result = append(result, body, roles)
		}
		effects := f.effects(t, func() {
			put([]string{people[0], "missing"}, 400)
			put(after, 200)
			put(nil, 200)
		})
		if len(effects) == 0 {
			t.Fatal("missing group effects")
		}
		return append(result, effects...)
	}
	old := run(store.WithIndividualMembershipSQLForTesting(ctx))
	if _, err := f.repository.ReplaceSCIMGroupMembers(ctx, ws, g.ID, before); err != nil {
		t.Fatal(err)
	}
	if got := run(ctx); !reflect.DeepEqual(got, old) {
		t.Fatal("group answers, roles, events or audit history differ")
	}
}
