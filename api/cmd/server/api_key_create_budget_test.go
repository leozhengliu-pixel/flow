package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestScaleAPIKeyCreateTeamBudget(t *testing.T) {
	repo, err := store.OpenDatabase(platformDatabaseFixtureScaleDatabaseConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	f := resourceAccessScaleFixture(t, repo)
	workspace, teamID := f.data.Workspace.URLKey, f.data.Teams[0].ID
	const archivedID, privateID, childID = "budget-archived", "budget-private", "budget-private-child"
	var teamIDs []string
	if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "fixture.teams", "", nil, func(data *domain.Bootstrap) error {
		for i := range store.MetadataRecordBatchMaxKeys + 1 {
			id := fmt.Sprintf("budget-team-%02d", i)
			data.Teams = append(data.Teams, domain.Team{ID: id, Key: id, Name: id})
			teamIDs = append(teamIDs, id)
		}
		for _, id := range []string{"large-one", "large-two"} {
			data.Teams = append(data.Teams, domain.Team{ID: id, Key: id, Name: strings.Repeat("x", store.MetadataRecordPageMaxBytes/2)})
		}
		now := time.Now().UTC()
		data.Teams = append(data.Teams,
			domain.Team{ID: archivedID, Key: archivedID, Name: "Archived team", ArchivedAt: &now},
			domain.Team{ID: privateID, Key: privateID, Name: "Private team", Private: true},
			domain.Team{ID: childID, Key: childID, Name: "Child team"},
		)
		data.TeamSettings[privateID] = domain.TeamSettings{TeamID: privateID, Access: "private"}
		data.TeamSettings[childID] = domain.TeamSettings{TeamID: childID, Access: "public", ParentTeamID: privateID}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	member, user := resourceAccessScaleJoin(t, f, "Budget member", "budget-member-"+f.data.Workspace.ID+"@example.test", "member", teamID)

	post := func(t *testing.T, input apiKeyCreateInput, receipt string) *httptest.ResponseRecorder {
		t.Helper()
		raw, err := json.Marshal(input)
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest(http.MethodPost, f.host.URL+"/api/api-keys", bytes.NewReader(raw))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Workspace-Key", workspace)
		if receipt != "" {
			r.Header.Set("Idempotency-Key", receipt)
		}
		for _, cookie := range member.Jar.Cookies(r.URL) {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		f.host.Config.Handler.ServeHTTP(w, r)
		return w
	}
	input := apiKeyCreateInput{Name: "Selected team key", Scopes: []string{"read", "write"}, TeamIDs: []string{teamID}}
	w := post(t, input, "")
	if w.Code != http.StatusCreated {
		var body struct{ Error string }
		_ = json.Unmarshal(w.Body.Bytes(), &body)
		t.Fatalf("selected team create: status=%d, Retry-After=%q, error=%q", w.Code, w.Header().Get("Retry-After"), body.Error)
	}
	var response struct {
		Key    domain.APIKey `json:"key"`
		Secret string        `json:"secret"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if response.Key.ID == "" || response.Secret == "" || response.Key.TeamRestriction != "selected" ||
		!slices.Equal(response.Key.TeamIDs, input.TeamIDs) || !slices.Equal(response.Key.Scopes, input.Scopes) {
		t.Fatal("created key has the wrong team restriction or scopes")
	}

	wide := apiKeyCreateInput{Name: "Directory key", Scopes: input.Scopes, TeamIDs: teamIDs[:store.MetadataRecordBatchMaxKeys-2]}
	var created string
	for range 2 {
		w := post(t, wide, "selected teams")
		var result struct{ Key domain.APIKey }
		if w.Code != http.StatusCreated || json.Unmarshal(w.Body.Bytes(), &result) != nil || result.Key.ID == "" ||
			!slices.Equal(result.Key.TeamIDs, wide.TeamIDs) || created != "" && created != result.Key.ID {
			t.Fatalf("selected teams create or replay: status=%d", w.Code)
		}
		created = result.Key.ID
	}
	keys := pointRecordFingerprint(t, repo, workspace, "apiKeys")
	events := loadErrorsEventCount(t, repo, "api_key.created")
	for _, test := range []struct {
		name  string
		teams []string
		code  int
		retry string
	}{
		{"unknown", []string{"budget-missing"}, http.StatusBadRequest, ""},
		{"invalid ID", []string{strings.Repeat("x", 192)}, http.StatusBadRequest, ""},
		{"archived", []string{archivedID}, http.StatusBadRequest, ""},
		{"private", []string{privateID}, http.StatusBadRequest, ""},
		{"private ancestor", []string{childID}, http.StatusBadRequest, ""},
		{"wide private ancestor", append(slices.Clone(wide.TeamIDs), childID), http.StatusBadRequest, ""},
		{"oversized selection", []string{"large-one", "large-two"}, http.StatusServiceUnavailable, "2"},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := apiKeyCreateInput{Name: "Refused key", Scopes: input.Scopes, TeamIDs: test.teams}
			for attempt := range 2 {
				w := post(t, request, test.name)
				if w.Code != test.code || w.Header().Get("Retry-After") != test.retry {
					t.Errorf("attempt %d: status=%d, Retry-After=%q, want %d and %q", attempt+1, w.Code, w.Header().Get("Retry-After"), test.code, test.retry)
				}
			}
			if keys != pointRecordFingerprint(t, repo, workspace, "apiKeys") || events != loadErrorsEventCount(t, repo, "api_key.created") {
				t.Fatal("refused request persisted a key or creation event")
			}
		})
	}
	if err := repo.SetTeamMembership(t.Context(), f.data.Workspace.ID, privateID, user.ID, "member", true); err != nil {
		t.Fatal(err)
	}
	w = post(t, apiKeyCreateInput{Name: "Inherited team key", Scopes: input.Scopes, TeamIDs: []string{childID}}, "")
	if w.Code != http.StatusCreated {
		t.Fatalf("selected team create after joining the private ancestor: status=%d", w.Code)
	}
}
