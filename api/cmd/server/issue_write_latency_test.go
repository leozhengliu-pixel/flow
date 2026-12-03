package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func TestIssueWriteLatencyMySQL(t *testing.T) {
	if os.Getenv("FLOW_TEST_DATABASE_DRIVER") != "mysql" {
		t.Skip("requires a disposable MySQL test database")
	}
	t.Setenv("FLOW_BOUNDED_METADATA", "on")
	repository, err := store.OpenDatabase(metadataPrepareDatabase(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { repository.Close() })
	if !repository.BoundedMetadataEnabled() {
		t.Fatal("measurement requires bounded metadata")
	}
	service := &server{store: repository, uploadPath: t.TempDir()}
	host := httptest.NewServer(newHandler(service))
	t.Cleanup(host.Close)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := service.Shutdown(ctx); err != nil {
			t.Error(err)
		}
	})
	if err := service.stopDeliveryScheduler(t.Context()); err != nil {
		t.Fatal(err)
	}
	client, owner := databaseScaleRegisteredClient(t, &scaleOwnedResources{repo: repository}, host.URL, "Issue write owner")
	fixture, err := repository.CreateWorkspace(store.ContextWithActor(t.Context(), owner), "Issue write timings", idgen.New("issue-write-"), "us")
	if err != nil {
		t.Fatal(err)
	}
	workspace, team := fixture.Workspace.URLKey, fixture.Teams[0].ID
	if err := repository.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "test.issue_write_latency", team, nil, func(data *domain.Bootstrap) error {
		settings := teamSettings(data, team)
		settings.TriageEnabled = true
		data.TeamSettings[team] = settings
		data.WorkspaceSettings.FeatureFlags["triage-intelligence"] = true
		data.WorkspaceSettings.FeatureSettings.TriageIntelligence.RelatedAction = "suggest"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	service.goWorker(func(ctx context.Context) {
		service.runPostCommitWork(ctx, service.runPostCommitJob)
	})
	const pairs = 13
	var creates, patches []time.Duration
	for i := range pairs {
		start := time.Now()
		created := authRequest[domain.Issue](t, client, http.MethodPost, host.URL+"/api/issue-records", map[string]string{
			"title": fmt.Sprintf("Document preview formatting example %d", i), "description": "The preview loses its heading when saving edited rich text.", "teamId": team,
		}, workspace, http.StatusCreated)
		createElapsed := time.Since(start)
		start = time.Now()
		authRequest[domain.Issue](t, client, http.MethodPatch, host.URL+"/api/issue-records/"+created.ID, map[string]any{
			"title": fmt.Sprintf("Document preview formatting after save %d", i), "expectedVersion": created.Version,
		}, workspace, http.StatusOK)
		patchElapsed := time.Since(start)
		if i >= 2 {
			creates = append(creates, createElapsed)
			patches = append(patches, patchElapsed)
		}
	}
	slices.Sort(creates)
	slices.Sort(patches)
	t.Logf("bounded MySQL, %d measured requests per route: create median=%s max=%s; patch median=%s max=%s", len(creates), creates[len(creates)/2], creates[len(creates)-1], patches[len(patches)/2], patches[len(patches)-1])
	deadline := time.Now().Add(15 * time.Second)
	for {
		page, err := repository.WorkspaceChanges(t.Context(), fixture.Workspace.ID, 0, 500)
		if err != nil {
			t.Fatal(err)
		}
		var count int
		for _, change := range page.Records {
			if change.Event.Type == "issue.suggestions_generated" {
				count++
			}
		}
		if count == 2*pairs {
			t.Logf("verified %d triage writes", count)
			return
		}
		if count > 2*pairs || time.Now().After(deadline) {
			t.Fatalf("got %d triage writes, want %d", count, 2*pairs)
		}
		time.Sleep(25 * time.Millisecond)
	}
}
