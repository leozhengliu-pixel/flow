package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	appconfig "flow/api/internal/config"
	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestDeliverySweepRecoversTriage(t *testing.T) {
	for _, reload := range []bool{false, true} {
		t.Run(fmt.Sprintf("reload=%t", reload), func(t *testing.T) {
			now := time.Now().UTC().Truncate(time.Minute)
			old := now.Add(-time.Hour)
			var workspace string
			repo := deliveryMaintenanceStore(t, reload, func(seed *store.SQLiteStore) {
				workspace = seed.Bootstrap().Workspace.URLKey
				if err := seed.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "test.triage_recovery", "", nil, func(data *domain.Bootstrap) error {
					team := data.Teams[0]
					settings := teamSettings(data, team.ID)
					settings.TriageEnabled = true
					data.TeamSettings[team.ID] = settings
					data.WorkspaceSettings.FeatureFlags["triage-intelligence"] = true
					backlog := *stateForTeamByType(data, team.ID, "backlog")
					for i, id := range []string{"lost-triage", "heuristic-triage", "recent-triage", "archived-triage"} {
						issue := domain.Issue{ID: id, Identifier: fmt.Sprintf("REC-%d", i+1000), Number: i + 1000, Team: team,
							State: backlog, Creator: data.Viewer, Title: "Uploading a large CSV hangs the importer", CreatedAt: old, UpdatedAt: old, Version: 1}
						switch id {
						case "heuristic-triage":
							issue.SuggestionsGeneratedAt, issue.SuggestionsSource = &old, triageSourceHeuristic
						case "recent-triage":
							issue.UpdatedAt = now
						case "archived-triage":
							issue.ArchivedAt = &old
						}
						data.Issues = append(data.Issues, issue)
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			})
			provider := &triageAIProvider{reply: func() string { return `{"thinking":"Nothing fits."}` }}
			upstream := httptest.NewServer(provider)
			defer upstream.Close()
			svc := &server{store: repo, uploadPath: t.TempDir(), authDisabled: true, agentClient: upstream.Client(),
				agent: appconfig.AgentConfig{Enabled: true, BaseURL: upstream.URL, Model: "model", Timeout: 5 * time.Second}}
			handler := newHandler(svc)
			for _, path := range []string{"/api/issues/heuristic-triage/suggestions", "/api/issue-records/heuristic-triage/suggestions?workspace=" + workspace} {
				got := requestJSON[struct {
					Pending bool   `json:"pending"`
					Source  string `json:"source"`
				}](t, handler, http.MethodGet, path, nil, http.StatusOK)
				if got.Pending || got.Source != triageSourceHeuristic {
					t.Fatalf("GET %s scheduled a model run: %+v", path, got)
				}
			}
			ctx := store.WithColdWork(t.Context(), "delivery-scheduler")
			// Sweep twice before claiming any work to verify durable deduplication.
			for i := range 2 {
				if err := svc.processDueDeliveries(ctx, now.Add(time.Duration(i)*time.Minute)); err != nil {
					t.Fatal(err)
				}
			}
			for range 2 {
				job, err := repo.ClaimPostCommitJob(ctx, now, postCommitLease)
				if err != nil || job.Kind != store.PostCommitTriage {
					t.Fatalf("claim triage recovery: %+v, %v", job, err)
				}
				provider.fail.Store(job.Subject == "lost-triage")
				if err := svc.runPostCommitJob(ctx, job); err != nil {
					t.Fatal(err)
				}
			}
			for id, source := range map[string]string{"lost-triage": triageSourceHeuristic, "heuristic-triage": triageSourceAI} {
				issue, err := repo.IssueRecord(ctx, workspace, id)
				if err != nil || issue.SuggestionsSource != source || issue.SuggestionsGeneratedAt == nil {
					t.Fatalf("issue %s recovered with source %q, want %q: %v", id, issue.SuggestionsSource, source, err)
				}
			}
			if got := provider.calls.Load(); got != 2 {
				t.Fatalf("model calls = %d, want 2", got)
			}
			job, err := repo.ClaimPostCommitJob(ctx, now.Add(time.Second), postCommitLease)
			if err != nil || job.ID != "" {
				t.Fatalf("unexpected extra recovery: %+v, %v", job, err)
			}
		})
	}
}
