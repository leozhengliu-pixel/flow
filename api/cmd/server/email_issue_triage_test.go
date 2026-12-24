package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	appconfig "flow/api/internal/config"
	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// Nobody signed in for an issue that arrives by email, so its suggestions are
// made from what the issue's own team holds. Neither the stored suggestions
// nor the model's prompt may name anything of another team, whoever edited
// the workspace last.
func TestEmailIssueTriageStaysInItsTeam(t *testing.T) {
	t.Setenv("FLOW_DEV_AUTH_TOKENS", "true")
	for name, repo := range favoriteTabTestStores(t) {
		for _, mode := range []string{"heuristic", "model", "model without the app", "model fails"} {
			t.Run(name+"/"+mode, func(t *testing.T) { testEmailIssueTriageStaysInItsTeam(t, repo, mode) })
		}
	}
}

func testEmailIssueTriageStaysInItsTeam(t *testing.T, repo *store.SQLiteStore, mode string) {
	const subject = "Kestrel payroll export crashes on large files"
	const body = "The kestrel payroll export crashes when the exported file is larger than one gigabyte."
	database := newScaleDatabaseForStore(t, repo, store.DatabaseConfig{}, false)
	provider := &triageAIProvider{reply: func() string { return `{"thinking":"Nothing fits."}` }}
	provider.fail.Store(mode == "model fails")
	upstream := httptest.NewServer(provider)
	t.Cleanup(upstream.Close)
	service := &server{store: repo, uploadPath: t.TempDir(), agentClient: upstream.Client()}
	if mode != "heuristic" {
		service.agent = appconfig.AgentConfig{Enabled: true, BaseURL: upstream.URL, Model: "model", MaxOutputTokens: 800, Timeout: 5 * time.Second}
	}
	routes := newHandler(service)
	if err := service.stopDeliveryScheduler(t.Context()); err != nil {
		t.Fatal(err)
	}
	host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Header.Set("X-Workspace-Key", database.key)
		routes.ServeHTTP(w, r)
	}))
	t.Cleanup(host.Close)
	admin := database.login(t, host.URL, database.users[0])
	service.ensureBuiltinApplication(store.WithColdWork(t.Context(), "startup"), database.key)
	if mode == "model without the app" {
		items := authRequest[[]domain.ApplicationInstallation](t, admin, http.MethodGet, host.URL+"/api/application-installations", nil, "", http.StatusOK)
		off := 0
		for _, item := range items {
			if item.Builtin {
				off++
				item.Active = false
				authRequest[any](t, admin, http.MethodPatch, host.URL+"/api/application-installations/"+item.ID, item, "", http.StatusOK)
			}
		}
		if off != 1 {
			t.Fatalf("built-in applications: %d", off)
		}
	}

	createTeam := func(name, key string, private bool) domain.Team {
		return authRequest[domain.Team](t, admin, http.MethodPost, host.URL+"/api/workspaces/"+database.key+"/teams", map[string]any{"name": name, "key": key, "private": private}, "", http.StatusCreated)
	}
	support, closed := createTeam("Support", "SUP", false), createTeam("Closed", "CLO", true)
	// The workspace's stored viewer belongs to both teams.
	editor, editorUser := database.join(t, host.URL, admin, "Both teams", "member", support.ID, closed.ID)
	reader, _ := database.join(t, host.URL, admin, "Support only", "member", support.ID)
	if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), database.key, "test.email_triage", support.ID, nil, func(data *domain.Bootstrap) error {
		settings := teamSettings(data, support.ID)
		settings.TriageEnabled = true
		data.TeamSettings[support.ID] = settings
		data.WorkspaceSettings.FeatureFlags["triage-intelligence"] = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	metadata, _ := repo.WorkspaceMetadata(database.key)
	createIssue := func(team domain.Team, input map[string]any) domain.Issue {
		input["teamId"], input["stateId"] = team.ID, stateForTeamByType(&metadata, team.ID, "unstarted").ID
		return authRequest[domain.Issue](t, editor, http.MethodPost, host.URL+"/api/issues", input, "", http.StatusCreated)
	}
	project := authRequest[domain.Project](t, editor, http.MethodPost, host.URL+"/api/projects", map[string]any{"name": subject + " hushproject", "teamIds": []string{closed.ID}}, "", http.StatusCreated)
	secret := createIssue(closed, map[string]any{"title": subject, "description": body + " hushissue", "projectId": project.ID, "assigneeId": editorUser.ID})
	twin := createIssue(support, map[string]any{"title": subject, "description": body})

	address := authRequest[struct {
		InboundToken string `json:"inboundToken"`
	}](t, admin, http.MethodPost, host.URL+"/api/teams/"+support.ID+"/email-intake-addresses", map[string]string{"type": "team"}, "", http.StatusCreated)
	if err := repo.MutateWorkspace(workspaceFixtureContext(store.ContextWithServerViewer(t.Context(), editorUser)), database.key, "test.viewer", "", nil, func(*domain.Bootstrap) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if data, _ := repo.WorkspaceMetadata(database.key); data.Viewer.ID != editorUser.ID {
		t.Fatalf("stored viewer is %s, want the member of both teams", data.Viewer.ID)
	}

	created := authRequest[domain.Issue](t, http.DefaultClient, http.MethodPost, host.URL+"/api/email-intake/"+address.InboundToken+"/receive",
		map[string]any{"messageId": "m-1", "from": "customer@example.test", "subject": subject, "text": body}, "", http.StatusCreated)
	ctx, stop := context.WithTimeout(store.WithColdWork(t.Context(), "post-commit"), time.Minute)
	defer stop()
	issue := created
	for issue.SuggestionsGeneratedAt == nil {
		job, err := repo.ClaimPostCommitJob(ctx, time.Now(), postCommitLease)
		if err != nil {
			t.Fatal(err)
		}
		if job.ID == "" {
			t.Fatal("no triage job made suggestions for the email issue")
		}
		if err := service.runPostCommitJob(ctx, job); err != nil {
			t.Fatalf("job %s: %v", job.Kind, err)
		}
		if issue, err = repo.IssueRecord(ctx, database.key, created.ID); err != nil {
			t.Fatal(err)
		}
	}

	if len(issue.SubscriberIDs) != 0 {
		t.Errorf("the email subscribed %v", issue.SubscriberIDs)
	}
	hidden := []string{secret.ID, secret.Identifier, "hushissue", project.ID, "hushproject", closed.ID, `"CLO"`, "Closed"}
	check := func(what, text string) {
		t.Helper()
		for _, value := range hidden {
			if strings.Contains(text, value) {
				t.Errorf("%s names %q of the other team", what, value)
			}
		}
	}
	data, _ := repo.WorkspaceMetadata(database.key)
	found := []domain.IssueSuggestion{}
	for _, item := range data.IssueSuggestions {
		if item.IssueID != created.ID {
			continue
		}
		found = append(found, item)
		if item.SuggestedTeamID != "" {
			t.Errorf("a suggestion moves the issue to team %s", item.SuggestedTeamID)
		}
	}
	raw, err := json.Marshal(found)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%s: source=%s calls=%d stored=%.900s", mode, issue.SuggestionsSource, provider.calls.Load(), raw)
	check("a stored suggestion", string(raw))
	check("a reader's list", fmt.Sprint(authRequest[any](t, reader, http.MethodGet, host.URL+"/api/issue-records/"+created.ID+"/suggestions", nil, "", http.StatusOK)))
	provider.mu.Lock()
	prompts := strings.Join(provider.prompts, "\n")
	provider.mu.Unlock()
	check("the model's prompt", prompts)

	// The team's own near duplicate is still found.
	calls, source := provider.calls.Load(), triageSourceHeuristic
	switch mode {
	case "model":
		source = triageSourceAI
		fallthrough
	case "model fails":
		if calls == 0 || !strings.Contains(prompts, twin.Identifier) {
			t.Errorf("the model was not asked about %s (calls=%d)", twin.Identifier, calls)
		}
	default:
		if calls != 0 {
			t.Errorf("the model was called %d times", calls)
		}
	}
	if issue.SuggestionsSource != source {
		t.Errorf("suggestions come from %q, want %q", issue.SuggestionsSource, source)
	}
	if mode != "model" && !strings.Contains(string(raw), twin.ID) {
		t.Errorf("the team's own issue %s is not suggested", twin.Identifier)
	}
}
