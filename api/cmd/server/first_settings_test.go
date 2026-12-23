package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"flow/api/internal/domain"
)

func TestFirstStoredSettings(t *testing.T) {
	db := newScaleDatabase(t)
	const team = "team_first"
	if err := db.repo.MutateWorkspace(workspaceFixtureContext(t.Context()), db.key, "test.defaults", "", nil, func(data *domain.Bootstrap) error {
		data.Teams = append(data.Teams, domain.Team{ID: team, Name: "First", Key: "FST"})
		data.ProjectStatuses = []domain.ProjectStatus{}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	member := db.register(t, "New member")
	if err := db.repo.EnsureWorkspaceMembership(t.Context(), db.workspaceID, member.ID); err != nil {
		t.Fatal(err)
	}
	db.reopen(t)
	reader := scaleDB{db.sqlDB(t), db.config.Driver}
	var teams, statuses int
	if err := reader.QueryRow(`SELECT COUNT(*) FROM workspace_metadata_records WHERE workspace_key=? AND field='teams' AND record_key=?`, db.key, team).Scan(&teams); err != nil || teams != 1 {
		t.Fatalf("stored team count = %d, %v", teams, err)
	}
	if err := reader.QueryRow(`SELECT COUNT(*) FROM workspace_metadata_records WHERE workspace_key=? AND field='projectStatuses'`, db.key).Scan(&statuses); err != nil || statuses != 0 {
		t.Fatalf("expected empty status collection, got %d, %v", statuses, err)
	}
	server := httptest.NewServer(db.handler(t, false))
	defer server.Close()
	owner, user := db.login(t, server.URL, db.users[0]), db.login(t, server.URL, member)
	for _, tc := range []struct {
		field, key, path string
		client           *http.Client
		body             map[string]any
		property         string
	}{
		{"teamSettings", team, "/api/teams/" + team + "/settings", owner, map[string]any{"issueSharingEnabled": true}, "issueSharingEnabled"},
		{"userSettings", member.ID, "/api/account/profile", user, map[string]any{"displayName": "New member", "username": "newmember", "jobTitle": "Editor"}, "jobTitle"},
		{"notificationPreferences", member.ID, "/api/notification-preferences", user, map[string]any{"emailFormat": "immediate"}, "emailFormat"},
		{"projectStatuses", "ps_backlog", "/api/project-statuses/ps_backlog", owner, map[string]any{"name": "Ideas"}, "name"},
	} {
		t.Run(tc.field, func(t *testing.T) {
			const query = "SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND record_key=?"
			var raw []byte
			if err := reader.QueryRow(query, db.key, tc.field, tc.key).Scan(&raw); err != sql.ErrNoRows {
				t.Fatalf("expected no stored row before PATCH, got %v", err)
			}
			authRequest[any](t, tc.client, http.MethodPatch, server.URL+tc.path, tc.body, db.key, http.StatusOK)
			var stored map[string]any
			if err := reader.QueryRow(query, db.key, tc.field, tc.key).Scan(&raw); err != nil {
				t.Errorf("stored row after PATCH: %v", err)
			} else if err := json.Unmarshal(raw, &stored); err != nil || stored[tc.property] != tc.body[tc.property] {
				t.Errorf("stored %s = %v, want %v (decode: %v)", tc.property, stored[tc.property], tc.body[tc.property], err)
			}
		})
	}
	server.Close()
	db.reopen(t)
	data, ok := db.repo.WorkspaceMetadataFields(db.key, "teamSettings", "userSettings", "notificationPreferences", "projectStatuses")
	if !ok || !data.TeamSettings[team].IssueSharingEnabled {
		t.Error("reopened team settings did not retain issue sharing")
	}
	if data.UserSettings[member.ID].JobTitle != "Editor" {
		t.Error("reopened account did not retain job title")
	}
	if data.NotificationPreferences[member.ID].EmailFormat != "immediate" {
		t.Error("reopened preferences did not retain email format")
	}
	if len(data.ProjectStatuses) != 5 || data.ProjectStatuses[0].Name != "Ideas" {
		t.Errorf("reopened project statuses = %+v", data.ProjectStatuses)
	}
}

func TestUneditedUserSettingsStayUnstored(t *testing.T) {
	db := newScaleDatabase(t)
	member := db.register(t, "New member")
	if err := db.repo.EnsureWorkspaceMembership(t.Context(), db.workspaceID, member.ID); err != nil {
		t.Fatal(err)
	}
	db.reopen(t)
	image, ok := db.repo.WorkspaceMetadataFields(db.key, "userSettings")
	prior, found := image.UserSettings[member.ID]
	if !ok || !found {
		t.Fatal("missing default settings")
	}
	db.reopen(t)
	// Restore the same preferences from an earlier load and edit only the owner.
	if err := db.repo.MutateWorkspace(workspaceFixtureContext(t.Context()), db.key, "test.settings", "", nil, func(data *domain.Bootstrap) error {
		if prior.UpdatedAt.Equal(data.UserSettings[member.ID].UpdatedAt) {
			return errors.New("expected a new load timestamp")
		}
		data.UserSettings[member.ID] = prior
		owner := data.UserSettings[db.users[0].ID]
		owner.JobTitle = "Editor"
		data.UserSettings[owner.UserID] = owner
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	reader := scaleDB{db.sqlDB(t), db.config.Driver}
	var count int
	if err := reader.QueryRow(`SELECT COUNT(*) FROM workspace_metadata_records WHERE workspace_key=? AND field='userSettings' AND record_key=?`, db.key, member.ID).Scan(&count); err != nil || count != 0 {
		t.Fatalf("unedited member settings rows = %d, %v", count, err)
	}

	for _, tc := range []struct {
		name    string
		enabled bool
		title   string
		stored  bool
	}{
		{"default enabled", true, "", false},
		{"disabled", false, "", true},
		{"enabled with profile edit", true, "Editor", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			user := db.register(t, "New member")
			if err := db.repo.EnsureWorkspaceMembership(t.Context(), db.workspaceID, user.ID); err != nil {
				t.Fatal(err)
			}
			db.reopen(t)
			if err := db.repo.MutateWorkspace(workspaceFixtureContext(t.Context()), db.key, "test.settings", "", nil, func(data *domain.Bootstrap) error {
				settings, ok := data.UserSettings[user.ID]
				if !ok || settings.SuggestedActionsOnComments != nil || settings.JobTitle != "" {
					return errors.New("expected default settings without a comment action preference")
				}
				settings.SuggestedActionsOnComments = &tc.enabled
				settings.JobTitle = tc.title
				data.UserSettings[user.ID] = settings
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			var raw []byte
			err := reader.QueryRow(`SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='userSettings' AND record_key=?`, db.key, user.ID).Scan(&raw)
			if !tc.stored {
				if err != sql.ErrNoRows {
					t.Fatalf("expected no settings row, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			var got domain.UserSettings
			if err := json.Unmarshal(raw, &got); err != nil {
				t.Fatal(err)
			}
			if got.SuggestedActionsOnComments == nil || *got.SuggestedActionsOnComments != tc.enabled || got.JobTitle != tc.title {
				t.Fatalf("expected stored comment actions %t and job title %q", tc.enabled, tc.title)
			}
		})
	}
}
