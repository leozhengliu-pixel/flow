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

	// Keep the retry and rollback checks on a real byte refusal for both
	// point reads and complete team directory reads.
	if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "fixture.teams", "", nil, func(data *domain.Bootstrap) error {
		for i := range data.Teams {
			if slices.Contains(teamIDs, data.Teams[i].ID) {
				data.Teams[i].ExternalSource = strings.Repeat("x", 24<<10)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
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
		{"oversized point selection", teamIDs[:store.MetadataRecordBatchMaxKeys-3], http.StatusServiceUnavailable, "2"},
		{"oversized selection", teamIDs[:store.MetadataRecordBatchMaxKeys-2], http.StatusServiceUnavailable, "2"},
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

func TestAPIKeyCreateAcrossTeamBatches(t *testing.T) {
	db := newScaleDatabase(t)
	teams := make([]string, 60)
	for i := range teams {
		teams[i] = fmt.Sprintf("selected-%02d", i)
	}
	if err := db.repo.MutateWorkspace(workspaceFixtureContext(t.Context()), db.key, "fixture.teams", "", nil, func(data *domain.Bootstrap) error {
		for _, id := range teams {
			data.Teams = append(data.Teams, domain.Team{ID: id, Key: id, Name: id})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	handler := db.handler(t, true)
	for _, n := range []int{47, 48, 49, 60} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			input := apiKeyCreateInput{Name: fmt.Sprintf("Selected %d", n), Scopes: []string{"read"}, TeamIDs: teams[:n]}
			status, body := rawRequest(t, handler, "POST", "/api/api-keys", input)
			if status != http.StatusCreated {
				t.Fatalf("create with %d teams returned %d", n, status)
			}
			var result struct{ Key domain.APIKey }
			if err := json.Unmarshal([]byte(body), &result); err != nil || result.Key.ID == "" ||
				result.Key.TeamRestriction != "selected" || !slices.Equal(result.Key.TeamIDs, input.TeamIDs) {
				t.Fatalf("expected exactly %d selected teams", n)
			}
		})
	}
	before := pointRecordFingerprint(t, db.repo, db.key, "apiKeys")
	input := apiKeyCreateInput{Name: "Unknown team", TeamIDs: append(slices.Clone(teams), "missing"), Scopes: []string{"read"}}
	status, _ := rawRequest(t, handler, "POST", "/api/api-keys", input)
	if status != http.StatusBadRequest || before != pointRecordFingerprint(t, db.repo, db.key, "apiKeys") {
		t.Fatalf("expected rejection without creating a key, status = %d", status)
	}
}
