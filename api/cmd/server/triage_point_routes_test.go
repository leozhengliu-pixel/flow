package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	appconfig "flow/api/internal/config"
	"flow/api/internal/domain"
)

func TestScaleQueuedTriageRefresh(t *testing.T) {
	documentReadAuthorityEnv(t)
	t.Setenv("FLOW_RECORD_ACCESS", "on")
	for _, repo := range scaleServerTestStores(t) {
		f := seedExtendedPointFixture(t, repo)
		workspace := f.data.Workspace.URLKey
		team := f.policyDifferentialFixture.public
		authRequest[domain.TeamSettings](t, f.admin, http.MethodPatch, f.host.URL+"/api/teams/"+team+"/settings", map[string]bool{"triageEnabled": true}, workspace, http.StatusOK)
		if err := repo.ReloadWorkspace(t.Context(), workspace); err != nil {
			t.Fatal(err)
		}
		if err := f.probe.RefreshInstalledMetadataViewForTesting(t.Context(), repo, workspace); err != nil {
			t.Fatal(err)
		}
		owner, admin := f.principals[0].user, f.principals[1].user
		point, err := f.probe.BeginPointAuthorization(t.Context(), workspace, admin.ID, nil)
		if err != nil {
			t.Fatal(err)
		}
		issue, metadata, err := point.TriageIssue(t.Context(), f.issue, true)
		point.Close()
		if err != nil || issue.Team.ID != team || !triageIntelligenceEnabled(metadata.WorkspaceSettings) || !isTriageIssue(&metadata, &issue) {
			settings, found := repo.TeamSettingsFor(workspace, team)
			t.Fatalf("triage fixture: team=%q (want %q), stored=%t/%t, projected=%t, state=%q, already triaged=%t, error=%v", issue.Team.ID, team, found, settings.TriageEnabled, metadata.TeamSettings[issue.Team.ID].TriageEnabled, issue.State.Type, issue.TriagedAt != nil, err)
		}
		modelStarted, modelRelease := make(chan struct{}, 1), make(chan struct{}, 1)
		provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			modelStarted <- struct{}{}
			select {
			case <-modelRelease:
				writeJSON(w, http.StatusOK, map[string]any{"choices": []any{map[string]any{"message": map[string]string{"role": "assistant", "content": `{"thinking":"Checked the issue."}`}, "finish_reason": "stop"}}})
			case <-r.Context().Done():
			}
		}))
		t.Cleanup(provider.Close)
		service := &server{store: f.probe, agent: appconfig.AgentConfig{Enabled: true, BaseURL: provider.URL, Model: "fixture", Timeout: 3 * time.Second}, agentClient: provider.Client()}
		handler := newTestHandler(t, service)
		path := "/api/issue-records/" + f.issue + "/suggestions"
		type status struct {
			Pending, Failed        bool
			SuggestionsGeneratedAt *time.Time
		}
		serve := func(method, path, userID string) *httptest.ResponseRecorder {
			r := httptest.NewRequest(method, path, nil)
			r.Header.Set("X-Workspace-Key", workspace)
			r.Header.Set("X-Flow-Issue-Collection", "paged")
			r.AddCookie(&http.Cookie{Name: sessionCookieName, Value: f.sessions[userID]})
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)
			return w
		}
		decode := func(w *httptest.ResponseRecorder, method, path string, want int) status {
			t.Helper()
			var got status
			if w.Code != want || json.Unmarshal(w.Body.Bytes(), &got) != nil {
				t.Fatalf("%s %s: %d (want %d): %s", method, path, w.Code, want, w.Body)
			}
			return got
		}
		request := func(method, path, userID string, want int) status {
			t.Helper()
			return decode(serve(method, path, userID), method, path, want)
		}
		awaitModel := func() {
			t.Helper()
			select {
			case <-modelStarted:
			case <-time.After(4 * time.Second):
				t.Fatal("worker did not call model")
			}
		}
		awaitResult := func() status {
			t.Helper()
			for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(15 * time.Millisecond) {
				w := serve(http.MethodGet, path, owner.ID)
				if w.Code == http.StatusServiceUnavailable && w.Header().Get("Retry-After") != "" {
					continue
				}
				if got := decode(w, http.MethodGet, path, http.StatusOK); !got.Pending {
					return got
				}
			}
			t.Fatal("refresh stayed pending")
			return status{}
		}
		if !request(http.MethodPost, path+"/refresh", admin.ID, http.StatusAccepted).Pending {
			t.Fatal("refresh was not queued")
		}
		awaitModel()
		pending := request(http.MethodGet, path, owner.ID, http.StatusOK)
		if !pending.Pending || pending.SuggestionsGeneratedAt == nil {
			t.Fatalf("pending response=%+v", pending)
		}
		if !request(http.MethodPost, path+"/refresh", owner.ID, http.StatusAccepted).Pending {
			t.Fatal("duplicate refresh did not join the job")
		}
		if err := repo.Logout(t.Context(), f.sessions[admin.ID]); err != nil {
			t.Fatal(err)
		}
		modelRelease <- struct{}{}
		failed := awaitResult()
		if !failed.Failed || failed.SuggestionsGeneratedAt == nil || !failed.SuggestionsGeneratedAt.Equal(*pending.SuggestionsGeneratedAt) {
			t.Fatalf("revoked run changed suggestions: %+v", failed)
		}
		if !request(http.MethodPost, path+"/refresh", owner.ID, http.StatusAccepted).Pending {
			t.Fatal("retry was not queued")
		}
		awaitModel()
		modelRelease <- struct{}{}
		done := awaitResult()
		if done.Failed || done.SuggestionsGeneratedAt == nil || !done.SuggestionsGeneratedAt.After(*pending.SuggestionsGeneratedAt) {
			t.Fatalf("retry did not publish new suggestions: %+v", done)
		}
	}
}
