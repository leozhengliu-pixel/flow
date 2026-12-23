package main

import (
	"database/sql"
	"encoding/json"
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
