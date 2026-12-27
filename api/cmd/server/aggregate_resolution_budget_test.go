package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

// aggregateBudgetFixture is a bounded workspace whose collections are large
// enough that a resolution walking one of them, or the whole image, shows in
// the aggregate counters: 400 projects, 200 documents, 200 integration
// connections and 200 API keys.
type aggregateBudgetFixture struct {
	repo      *store.SQLiteStore
	owner     domain.User
	workspace string
	teamID    string
	handler   http.Handler
	token     string
}

const (
	aggregateBudgetProjects  = 400
	aggregateBudgetDocuments = 200
	aggregateBudgetRecords   = 200
)

func newAggregateBudgetFixture(t *testing.T) *aggregateBudgetFixture {
	t.Helper()
	t.Setenv("FLOW_METADATA_WORK_BYTES", "2147483648")
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	if config.Driver == "mysql" {
		setFixtureCapture(t, &config, store.RecordJournalCaptureApplication)
	}
	legacy, err := store.OpenDatabase(config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = legacy.Close() })
	resources := platformDatabaseFixtureScaleTrackResources(t, legacy)
	accounts := &scaleDatabase{repo: legacy}
	owner := accounts.register(t, "Aggregate budget owner")
	resources.users = append(resources.users, owner)
	_, token, err := legacy.Login(t.Context(), owner.Email, scalePassword)
	if err != nil {
		t.Fatal(err)
	}
	workspace := idgen.New("aggregate-budget-")
	created, err := legacy.CreateWorkspace(store.ContextWithActor(t.Context(), owner), "Aggregate budget", workspace, "us")
	if err != nil {
		t.Fatal(err)
	}
	resources.workspaces = append(resources.workspaces, workspace)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	body := strings.Repeat("Unrelated record body.\n", 64)
	if err := legacy.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "test.aggregate_budget_seed", "", nil, func(data *domain.Bootstrap) error {
		for i := range aggregateBudgetDocuments {
			data.Documents = append(data.Documents, domain.Document{ID: fmt.Sprintf("document_budget_%04d", i), SlugID: fmt.Sprintf("budget-%04d", i),
				Title: "Budget document", Content: body, Creator: owner, TeamIDs: []string{created.Teams[0].ID}, CreatedAt: now, UpdatedAt: now})
		}
		for i := range aggregateBudgetRecords {
			data.IntegrationConnections = append(data.IntegrationConnections, domain.IntegrationConnection{ID: fmt.Sprintf("integration_budget_%04d", i),
				Provider: "github", Name: "Budget connection", Status: "connected", Config: map[string]string{"note": body}, CreatedAt: now, UpdatedAt: now})
			data.APIKeys = append(data.APIKeys, domain.APIKey{ID: fmt.Sprintf("api_key_budget_%04d", i), Name: "Budget key", Prefix: fmt.Sprintf("flow_budget_%04d", i),
				SecretHash: fmt.Sprintf("hash-%04d", i), CreatorID: owner.ID, TeamIDs: []string{}, CreatedAt: now})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	bounded, err := legacy.BoundedMetadataViewForWorkspacesForTesting(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	if err := bounded.ReloadWorkspace(t.Context(), workspace); err != nil {
		t.Fatal(err)
	}
	history := []domain.ProjectProgressHistoryPoint{{Date: now}}
	rows := make([]domain.Project, aggregateBudgetProjects)
	for i := range rows {
		rows[i] = domain.Project{ID: fmt.Sprintf("project_budget_%04d", i), Name: "Budget project", Description: body,
			TeamIDs: []string{created.Teams[0].ID}, Status: created.ProjectStatuses[0], Lead: &owner, ProgressHistory: history, ScopeHistory: history}
	}
	if err := bounded.SeedDocumentBudgetProjectsForTesting(t.Context(), workspace, rows); err != nil {
		t.Fatal(err)
	}
	return &aggregateBudgetFixture{repo: bounded, owner: owner, workspace: workspace, teamID: created.Teams[0].ID, token: token,
		handler: newHandler(&server{store: bounded, uploadPath: t.TempDir(), realtime: newRealtimeHub()})}
}

func (f *aggregateBudgetFixture) do(t *testing.T, method, path, body string) map[string]any {
	t.Helper()
	request := httptest.NewRequestWithContext(t.Context(), method, path, strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Workspace-Key", f.workspace)
	request.AddCookie(&http.Cookie{Name: sessionCookieName, Value: f.token})
	response := httptest.NewRecorder()
	f.handler.ServeHTTP(response, request)
	if response.Code >= 300 {
		t.Fatalf("%s %s: %d %s", method, path, response.Code, response.Body.String())
	}
	var decoded map[string]any
	_ = json.Unmarshal(response.Body.Bytes(), &decoded)
	return decoded
}

type aggregateBudgetStep struct {
	name         string
	method, path string
	body         string
	// records bounds the IDs one write compares: the declared points in
	// both images, or the event's own collection for the full native
	// writers that own a decoded copy of it.
	records int64
	run     func(t *testing.T)
}

// steps is the fixed write scenario: an edit, comment and delete per hot
// class, an API key, a connection edit and an audit entry.
func (f *aggregateBudgetFixture) steps(t *testing.T) []aggregateBudgetStep {
	t.Helper()
	issue := f.do(t, "POST", "/api/issues", fmt.Sprintf(`{"title":"Budget issue","teamId":%q}`, f.teamID))
	issueID, _ := issue["id"].(string)
	document := f.do(t, "POST", "/api/documents", `{"title":"Budget created document"}`)
	documentID, _ := document["id"].(string)
	if issueID == "" || documentID == "" {
		t.Fatalf("fixture writes returned %v and %v", issue, document)
	}
	target := fmt.Sprintf("project_budget_%04d", aggregateBudgetProjects/2)
	return []aggregateBudgetStep{
		{name: "project.updated", method: "PATCH", path: "/api/projects/" + target, body: `{"name":"Renamed budget project"}`, records: 8},
		{name: "project.commented", method: "POST", path: "/api/projects/" + target + "/comments", body: `{"body":"Budget comment"}`, records: 8},
		{name: "document.updated", method: "PATCH", path: "/api/documents/" + documentID, body: `{"title":"Renamed budget document"}`, records: 8},
		{name: "comment.created", method: "POST", path: "/api/issues/" + issueID + "/comments", body: `{"body":"Budget issue comment"}`, records: 8},
		{name: "integration.updated", method: "PATCH", path: "/api/integrations/github/integration_budget_0100", body: `{"name":"Renamed budget connection"}`, records: 8},
		{name: "api_key.created", method: "POST", path: "/api/api-keys", body: `{"name":"Budget created key"}`, records: 8},
		{name: "audit.coding_mcp", records: 8, run: func(t *testing.T) {
			ctx := store.WithMetadataFields(store.ContextWithActor(t.Context(), f.owner), "auditLog")
			if err := f.repo.MutateWorkspaceScoped(ctx, f.workspace, "audit.coding_mcp", "coding_session_budget", map[string]any{"action": "coding_session.mcp_tool_call"}, store.MetadataRecordScope{}, func(data *domain.Bootstrap) error {
				appendAudit(data, "coding_session.mcp_tool_call", "coding_session", "coding_session_budget", nil)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "document.deleted", method: "DELETE", path: "/api/documents/" + documentID, records: aggregateBudgetDocuments + 8},
		{name: "issue.deleted", method: "DELETE", path: "/api/issues/" + issueID, records: 8},
		{name: "project.deleted", method: "DELETE", path: "/api/projects/" + target, records: aggregateBudgetProjects + 8},
	}
}

func (f *aggregateBudgetFixture) run(t *testing.T, step aggregateBudgetStep) {
	t.Helper()
	if step.run != nil {
		step.run(t)
		return
	}
	f.do(t, step.method, step.path, step.body)
}

// TestScaleTypedAggregateResolution: every hot write resolves its event's
// aggregate by key in its own collection. None searches the whole image, and
// none reads more records than a few points, whatever the collections hold
// (400 projects, 200 documents, 200 connections, 200 keys). Before typed
// references, deletes, batch writes and audits searched the whole image and
// point edits scanned their collection. The bounds hold with the decoded
// image cache at its default size and with the cache off (every lookup a
// cache miss, as after an eviction).
func TestScaleTypedAggregateResolution(t *testing.T) {
	for _, cache := range []string{"default", "off"} {
		t.Run("cache-"+cache, func(t *testing.T) {
			if cache == "off" {
				t.Setenv("FLOW_COLD_DECODE_CACHE_BYTES", "0")
			}
			f := newAggregateBudgetFixture(t)
			for _, step := range f.steps(t) {
				counts := store.CountAggregateResolutionForTesting()
				f.run(t, step)
				got := counts()
				t.Logf("%s: %d records compared, %d whole-image searches", step.name, got.RecordReads, got.ImageSearches)
				if got.ImageSearches != 0 {
					t.Errorf("%s searched the whole image %d times", step.name, got.ImageSearches)
				}
				if got.RecordReads > step.records {
					t.Errorf("%s compared %d records, want at most %d", step.name, got.RecordReads, step.records)
				}
			}
		})
	}
}

// Restore both the mode and whether triggers were installed, after peers close.
func setFixtureCapture(t *testing.T, fixture *store.DatabaseConfig, capture string) {
	t.Helper()
	config := *fixture
	fixture.RecordJournalCapture = capture
	open := func(ctx context.Context) *store.DatabaseMaintenance {
		repo, err := store.OpenDatabaseForMaintenance(ctx, config)
		if err != nil {
			t.Fatal(err)
		}
		return repo
	}
	repo := open(t.Context())
	before, err := repo.RecordJournalCaptureStatus(t.Context())
	if err := errors.Join(err, repo.Close()); err != nil {
		t.Fatal(err)
	}
	if before.Capture == capture {
		return
	}
	config.RecordJournalCapture = before.Capture
	t.Cleanup(func() {
		ctx := context.WithoutCancel(t.Context())
		restored := open(ctx)
		after, err := restored.RecordJournalCaptureStatus(ctx)
		if err == nil && !before.TriggersRecorded && after.TriggersRecorded {
			err = restored.DropRecordJournalTriggers(ctx)
		}
		if err := errors.Join(err, restored.Close()); err != nil {
			t.Error(err)
		}
	})
}
