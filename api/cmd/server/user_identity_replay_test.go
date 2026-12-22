package main

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

func TestUserIdentityReplay(t *testing.T) {
	old := domain.User{ID: "former", Name: "before", DisplayName: "Before", Active: true, Email: "before@example.test"}
	deleted := domain.DeletedUserIdentity(old.ID)
	next := old
	next.DisplayName = "After"
	workspace := func() domain.Bootstrap {
		return domain.Bootstrap{Users: []domain.User{old}, Viewer: old, Members: []domain.WorkspaceMember{{User: old, Status: "active"}}, Issues: []domain.Issue{{Creator: old, Assignee: &old}}, Projects: []domain.Project{{Lead: &old}}, Comments: map[string][]domain.Comment{"i": {{User: old}}}}
	}
	t.Run("erase_then_edit", func(t *testing.T) {
		data := workspace()
		if !cascadeUserIdentity(&data, deleted) {
			t.Fatal("missed erasure")
		}
		before := jsonSnapshot(data)
		if cascadeUserIdentity(&data, next) || !unchangedJSON(before, data) {
			t.Fatal("delayed update restored erased identity")
		}
		data.Projects[0].Lead = &old
		if !cascadeUserIdentity(&data, deleted) || !reflect.DeepEqual(*data.Projects[0].Lead, deleted) || cascadeUserIdentity(&data, deleted) {
			t.Fatal("repeated erasure did not repair just the stale copy")
		}
	})
	t.Run("partial_directory", func(t *testing.T) {
		data := workspace()
		data.Users = append(data.Users, deleted)
		before := jsonSnapshot(data)
		if cascadeUserIdentity(&data, next) || !unchangedJSON(before, data) {
			t.Fatal("edited before checking all directory entries")
		}
		hidden := domain.Bootstrap{Projects: []domain.Project{{Lead: &deleted}}, Issues: []domain.Issue{{Creator: deleted}}}
		if cascadeUserIdentity(&hidden, next) || !reflect.DeepEqual(*hidden.Projects[0].Lead, deleted) || !reflect.DeepEqual(hidden.Issues[0].Creator, deleted) {
			t.Fatal("restored anonymous copies without a directory entry")
		}
	})
	t.Run("edit_then_erase", func(t *testing.T) {
		data := workspace()
		data.Members[0].Status = "suspended"
		if !cascadeUserIdentity(&data, next) || data.Projects[0].Lead.DisplayName != next.DisplayName || data.Members[0].Status != "suspended" {
			t.Fatal("live identity edit changed membership or missed the lead")
		}
		if !cascadeUserIdentity(&data, deleted) || !reflect.DeepEqual(data.Users[0], deleted) || !reflect.DeepEqual(data.Comments["i"][0].User, deleted) {
			t.Fatal("late erasure lost")
		}
		fresh := old
		fresh.ID = "replacement"
		data.Users = append(data.Users, fresh)
		fresh.DisplayName = "New account"
		if !cascadeUserIdentity(&data, fresh) || data.Users[1].DisplayName != fresh.DisplayName || !reflect.DeepEqual(data.Users[0], deleted) {
			t.Fatal("compared by email or display instead of ID")
		}
		other := workspace()
		if !cascadeUserIdentity(&other, next) || other.Users[0].DisplayName != next.DisplayName {
			t.Fatal("workspace erasure affected another workspace")
		}
	})
}

func TestUserIdentityReplayProfile(t *testing.T) {
	db := newScaleDatabase(t)
	actor := db.users[1]
	_, token, err := db.repo.Login(t.Context(), actor.Email, scalePassword)
	if err != nil {
		t.Fatal(err)
	}
	handler := db.handler(t, false)
	update := func(display, username string) int {
		t.Helper()
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPatch, "/api/account/profile", strings.NewReader(`{"displayName":"`+display+`","username":"`+username+`","jobTitle":"Late job"}`))
		req.Header.Set("X-Workspace-Key", db.key)
		req.Header.Set("Content-Type", "application/json")
		req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: token})
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		return w.Code
	}
	if code := update("Live", "live-edit"); code != http.StatusOK {
		t.Fatalf("live profile returned %d", code)
	}
	// The directory update commits before ErasePersonFromWorkspace retires
	// the membership. A signed-in member can still pass route checks here.
	erased := domain.DeletedUserIdentity(actor.ID)
	err = db.repo.MutateWorkspace(workspaceFixtureContext(t.Context()), db.key, "workspace_member.erased", actor.ID, nil, func(d *domain.Bootstrap) error {
		if !cascadeUserIdentity(d, erased) {
			t.Fatal("missing erasure target")
		}
		delete(d.UserSettings, actor.ID)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if code := update("Late", "late-edit"); code != http.StatusForbidden {
		t.Errorf("delayed profile returned %d", code)
	}
	after, ok := db.repo.BootstrapFor(db.key)
	found := false
	for _, u := range after.Users {
		if u.ID == actor.ID {
			found = true
			if !u.Deleted || u.Email != "" || u.DisplayName != erased.DisplayName {
				t.Fatal("profile restored erased personal data")
			}
		}
	}
	if !ok || !found || after.UserSettings[actor.ID].Username == "late-edit" {
		t.Fatal("profile changed erased directory or settings")
	}
}

func TestUserIdentityReplayUsername(t *testing.T) {
	db := newScaleDatabase(t)
	handler := db.handler(t, false)
	login := func(user domain.User) string {
		t.Helper()
		_, token, err := db.repo.Login(t.Context(), user.Email, scalePassword)
		if err != nil {
			t.Fatal(err)
		}
		return token
	}
	admin, member := db.users[0], db.users[1]
	adminSession, memberSession := login(admin), login(member)
	change := func(token, path, name string, want int) {
		t.Helper()
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPatch, path, strings.NewReader(`{"username":"`+name+`"}`))
		req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: token})
		req.Header.Set("X-Workspace-Key", db.key)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != want {
			t.Fatalf("username edit returned %d, want %d", w.Code, want)
		}
	}
	memberPath := "/api/workspaces/" + db.key + "/members/" + member.ID
	adminPath := "/api/workspaces/" + db.key + "/members/" + admin.ID
	const settings = "/api/account/settings"
	change(memberSession, settings, "live-setting", http.StatusOK)
	change(adminSession, memberPath, "live-target", http.StatusOK)
	change(adminSession, adminPath, "live-self", http.StatusOK)
	erase := func(id string) {
		t.Helper()
		if err := db.repo.MutateWorkspace(workspaceFixtureContext(t.Context()), db.key, "workspace_member.erased", id, nil, func(data *domain.Bootstrap) error {
			if !cascadeUserIdentity(data, domain.DeletedUserIdentity(id)) {
				t.Fatal("missing live identity")
			}
			delete(data.UserSettings, id)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	check := func(id string) {
		t.Helper()
		data, ok := db.repo.BootstrapFor(db.key)
		if !ok || strings.HasPrefix(data.UserSettings[id].Username, "late-") {
			t.Fatal("erased settings changed")
		}
		for _, u := range data.Users {
			if u.ID == id && u.Deleted && u.Email == "" && u.DisplayName == domain.DeletedUserDisplayName {
				return
			}
		}
		t.Fatal("erased user was not preserved")
	}
	erase(member.ID)
	change(adminSession, memberPath, "late-target", http.StatusForbidden)
	change(memberSession, settings, "late-setting", http.StatusForbidden)
	check(member.ID)
	erase(admin.ID)
	change(adminSession, adminPath, "late-self", http.StatusForbidden)
	check(admin.ID)
}
