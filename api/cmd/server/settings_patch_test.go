package main

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func TestSettingsPatchPreservesIndependentFields(t *testing.T) {
	repository, err := store.OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repository.Close()
	handler := newHandler(&server{store: repository, uploadPath: t.TempDir(), authDisabled: true})
	first := requestJSON[domain.UserSettings](t, handler, http.MethodPatch, "/api/account/settings", map[string]any{"pointerCursor": true, "autoAssign": true}, http.StatusOK)
	second := requestJSON[domain.UserSettings](t, handler, http.MethodPatch, "/api/account/settings", map[string]any{"firstDay": "Sunday"}, http.StatusOK)
	if !second.PointerCursor || !second.AutoAssign || second.FirstDay != "Sunday" || second.HomeView != first.HomeView {
		t.Fatalf("unrelated fields reset: %#v", second)
	}
	third := requestJSON[domain.UserSettings](t, handler, http.MethodPatch, "/api/account/settings", map[string]any{"autoAssign": false}, http.StatusOK)
	if third.AutoAssign || !third.PointerCursor {
		t.Fatal("false was not applied independently")
	}
	requestJSON[domain.WorkspaceSettings](t, handler, http.MethodPatch, "/api/workspace/preferences", map[string]any{"featureFlags": map[string]bool{"initiatives": false, "loops": true}, "featureSettings": map[string]string{"customerRevenueCurrency": "CNY"}}, http.StatusOK)
	ws := requestJSON[domain.WorkspaceSettings](t, handler, http.MethodPatch, "/api/workspace/preferences", map[string]any{"featureFlags": map[string]bool{"loops": false}, "welcomeMessage": "Welcome"}, http.StatusOK)
	if ws.FeatureFlags["initiatives"] || ws.FeatureFlags["loops"] || ws.FeatureSettings.CustomerRevenueCurrency != "CNY" || ws.WelcomeMessage != "Welcome" {
		t.Fatalf("nested patch reset unrelated values: %#v", ws)
	}
	schedule := requestJSON[domain.WorkspaceSettings](t, handler, http.MethodPatch, "/api/workspace/preferences", map[string]any{"featureSettings": map[string]any{
		"initiativeUpdateSchedule": "biweekly", "initiativeUpdateFrequencyWeeks": 2, "initiativeUpdateWeekday": 4, "initiativeUpdateHour": 14,
	}}, http.StatusOK)
	if schedule.FeatureSettings.InitiativeUpdateFrequencyWeeks != 2 || schedule.FeatureSettings.InitiativeUpdateWeekday != 4 || schedule.FeatureSettings.InitiativeUpdateHour != 14 {
		t.Fatalf("initiative schedule was not persisted: %#v", schedule.FeatureSettings)
	}
	requestJSON[domain.WorkspaceSettings](t, handler, http.MethodPatch, "/api/workspace/preferences", map[string]any{"featureSettings": map[string]any{"initiativeUpdateFrequencyWeeks": 9}}, http.StatusBadRequest)
	requestJSON[domain.WorkspaceSettings](t, handler, http.MethodPatch, "/api/workspace/preferences", map[string]any{"featureSettings": map[string]any{"initiativeUpdateWeekday": 7}}, http.StatusBadRequest)
	requestJSON[domain.WorkspaceSettings](t, handler, http.MethodPatch, "/api/workspace/preferences", map[string]any{"featureSettings": map[string]any{"initiativeUpdateHour": 24}}, http.StatusBadRequest)
}

func TestSettingsPatchProtectsIdentityAndRejectsInvalidShapes(t *testing.T) {
	current := domain.UserSettings{UserID: "original", AutoAssign: true, CommitSigningKey: &domain.CommitSigningKey{Name: "original"}}
	patch := map[string]json.RawMessage{"userId": json.RawMessage(`"other"`), "commitSigningKey": json.RawMessage(`{"name":"forged"}`), "autoAssign": json.RawMessage(`false`)}
	result, err := mergeSettingsPatch(current, patch, "userId", "commitSigningKey")
	if err != nil || result.UserID != "original" || result.CommitSigningKey.Name != "original" || result.AutoAssign {
		t.Fatalf("protected fields changed: %#v %v", result, err)
	}
	for _, value := range []string{`null`, `"true"`, `{}`} {
		if _, err := mergeSettingsPatch(current, map[string]json.RawMessage{"autoAssign": json.RawMessage(value)}); err == nil {
			t.Errorf("accepted invalid boolean %s", value)
		}
	}
}

func TestSettingsPatchKeyCase(t *testing.T) {
	f := resourceAccessScaleFixture(t, openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t)))
	ws := f.data.Workspace.URLKey
	account := f.host.URL + "/api/account/settings"
	for _, key := range []string{"username", "Username", "USERNAME", "uſername"} {
		status := authRequestStatus(t, f.admin, http.MethodPatch, account, map[string]string{key: "invalid name"}, ws)
		if status != http.StatusBadRequest {
			t.Errorf("%s returned %d, want 400", key, status)
		}
	}
	for _, key := range []string{"commitSigningKey", "CommitSigningKey", "commitsigningkey"} {
		settings := authRequest[domain.UserSettings](t, f.admin, http.MethodPatch, account, map[string]any{key: map[string]string{"name": "ignored"}}, ws, http.StatusOK)
		if settings.CommitSigningKey != nil {
			t.Errorf("%s changed the signing key", key)
		}
	}
	if status := authRequestStatus(t, f.admin, http.MethodPatch, account, map[string]string{"Username": "one", "username": "two"}, ws); status != http.StatusBadRequest {
		t.Errorf("ambiguous username returned %d, want 400", status)
	}
	saved := authRequest[domain.UserSettings](t, f.admin, http.MethodPatch, account, map[string]string{"USERNAME": " Chosen "}, ws, http.StatusOK)
	if saved.Username != "chosen" {
		t.Errorf("normalized username = %q", saved.Username)
	}
	member, _ := resourceAccessScaleJoin(t, f, "Second member", idgen.New("member-")+"@example.test", "member")
	if status := authRequestStatus(t, member, http.MethodPatch, account, map[string]string{"Username": "chosen"}, ws); status != http.StatusConflict {
		t.Errorf("taken username returned %d, want 409", status)
	}
	condition := map[string]string{"ExpectedInterfaceTheme": "Dark", "InterfaceTheme": "Light"}
	if normalizedInterfaceTheme(saved.InterfaceTheme) == "dark" {
		condition["ExpectedInterfaceTheme"] = "Light"
	}
	unchanged := authRequest[domain.UserSettings](t, f.admin, http.MethodPatch, account, condition, ws, http.StatusOK)
	if unchanged.InterfaceTheme != saved.InterfaceTheme {
		t.Error("theme changed despite a different expected theme")
	}
	prefs := f.host.URL + "/api/workspace/preferences"
	if status := authRequestStatus(t, f.admin, http.MethodPatch, prefs, map[string]bool{"MCPConnectors": true, "mcpconnectors": false}, ws); status != http.StatusBadRequest {
		t.Errorf("ambiguous workspace choice returned %d, want 400", status)
	}
	policy := authRequest[domain.WorkspaceSettings](t, f.admin, http.MethodPatch, prefs, map[string]bool{"AgentWebAccess": false, "MCPConnectors": false}, ws, http.StatusOK)
	if !policy.AgentWebSearchDisabled || policy.MCPConnectorsEnabled {
		t.Error("workspace choices and legacy flags disagree")
	}
	harness := func(fields map[string]string) map[string]any {
		return map[string]any{"codingAgentSettings": fields}
	}
	stored := authRequest[domain.WorkspaceSettings](t, f.admin, http.MethodPatch, prefs, harness(map[string]string{"harness": "auto"}), ws, http.StatusOK)
	if stored.CodingAgentSettings.Harness == "" || stored.CodingAgentSettings.Harness == "pi" {
		t.Fatal("expected a different stored harness")
	}
	nested := harness(map[string]string{"Harness": "pi"})
	nested["featureFlags"] = map[string]bool{"custom": true, "CUSTOM": false}
	updated := authRequest[domain.WorkspaceSettings](t, f.admin, http.MethodPatch, prefs, nested, ws, http.StatusOK)
	upper, found := updated.FeatureFlags["CUSTOM"]
	if updated.CodingAgentSettings.Harness != "pi" || !updated.FeatureFlags["custom"] || !found || upper {
		t.Error("nested field or distinct map keys were not preserved")
	}
	if status := authRequestStatus(t, f.admin, http.MethodPatch, prefs, harness(map[string]string{"Harness": "pi", "harness": "auto"}), ws); status != http.StatusBadRequest {
		t.Errorf("ambiguous nested field returned %d, want 400", status)
	}
	for _, key := range []string{"codingAgentSettings", "CodingAgentSettings", "codingagentsettings"} {
		input := map[string]any{key: map[string]string{"harness": "invalid"}}
		status := authRequestStatus(t, f.admin, http.MethodPatch, prefs, input, ws)
		if status != http.StatusBadRequest {
			t.Errorf("%s returned %d, want 400", key, status)
		}
	}
}

func TestSettingsPatchClearsOnlyNamedSCIMGroups(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		f := resourceAccessScaleFixture(t, repo)
		ws, url := f.data.Workspace.URLKey, f.host.URL+"/api/workspace/preferences"
		patch := func(fields map[string]any) domain.WorkspaceSettings {
			t.Helper()
			return authRequest[domain.WorkspaceSettings](t, f.admin, http.MethodPatch, url, fields, ws, http.StatusOK)
		}
		first := f.data.Teams[0].ID
		patch(map[string]any{
			"scimTeamGroupMapping": map[string]string{first: "First", "other": "Second"},
			"scimRoleGroups":       map[string]string{"admin": "Leads", "member": "Staff"},
		})
		patch(map[string]any{"scimRoleGroups": map[string]string{"admin": ""}})
		saved := patch(map[string]any{"scimTeamGroupMapping": map[string]string{first: "", "blank": "  "}})
		if err := repo.ReloadWorkspaceFromSQLForTesting(t.Context(), ws); err != nil {
			t.Fatal(err)
		}
		reloaded := authRequest[domain.WorkspaceSettings](t, f.admin, http.MethodGet, url, nil, ws, http.StatusOK)
		for _, settings := range []domain.WorkspaceSettings{saved, reloaded} {
			if len(settings.SCIMTeamGroupMapping) != 1 || settings.SCIMTeamGroupMapping["other"] != "Second" ||
				len(settings.SCIMRoleGroups) != 1 || settings.SCIMRoleGroups["member"] != "Staff" {
				t.Fatalf("group mappings after clear: teams %v, roles %v", settings.SCIMTeamGroupMapping, settings.SCIMRoleGroups)
			}
		}
	}
}
