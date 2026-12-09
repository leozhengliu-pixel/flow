package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

// These ordinary-producer witnesses distinguish installed native values from
// canonical reloads and verify that bounded test views preserve that source.
func TestApplicationConsentSourceDifferential(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		f := resourceAccessScaleFixture(t, repo)
		workspace, teamID := f.data.Workspace.URLKey, idgen.New("sw24-consent-source-")
		if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "scale_p21_sw24.consent_source", "", nil, func(data *domain.Bootstrap) error {
			data.Teams = append(data.Teams, domain.Team{ID: teamID, Name: "Consent before\x00after", Key: "SW24"})
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		probe, err := repo.BoundedMetadataViewForTesting(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		observe := func(source *store.SQLiteStore) string {
			r := httptest.NewRequest(http.MethodGet, "/api/oauth/application-teams?workspace="+workspace, nil)
			ctx := context.WithValue(r.Context(), authUserContextKey{}, f.data.Viewer)
			ctx = context.WithValue(ctx, oauthWorkspaceAccessKey{}, oauthWorkspaceAccess{
				workspace: workspace, userID: f.data.Viewer.ID,
				data: domain.Bootstrap{Workspace: f.data.Workspace, Viewer: f.data.Viewer, ViewerRole: "admin"},
			})
			w := httptest.NewRecorder()
			(&server{store: source}).applicationConsentTeams(w, r.WithContext(ctx))
			if w.Code != http.StatusOK {
				t.Fatalf("consent directory status=%d body=%s", w.Code, w.Body.String())
			}
			var teams []domain.Team
			if err := json.Unmarshal(w.Body.Bytes(), &teams); err != nil {
				t.Fatal(err)
			}
			for _, team := range teams {
				if team.ID == teamID {
					return team.Name
				}
			}
			t.Fatal("consent team missing")
			return ""
		}
		for _, source := range []*store.SQLiteStore{repo, probe} {
			if got := observe(source); got != "Consent beforeafter" {
				t.Fatalf("installed consent directory name=%q", got)
			}
		}
		if err := repo.ForgetInstalledMetadataRevisionForTesting(workspace); err != nil {
			t.Fatal(err)
		}
		if err := repo.ReloadWorkspace(t.Context(), workspace); err != nil {
			t.Fatal(err)
		}
		if got := observe(repo); got != "Consent beforeafter" {
			t.Fatalf("canonical reload control=%q", got)
		}
		reloaded, err := repo.BoundedMetadataViewForTesting(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if got := observe(reloaded); got != observe(repo) {
			t.Fatalf("reloaded consent source differs: bounded=%q", got)
		}
	}
}

func TestApplicationDefaultTaskOutcomes(t *testing.T) {
	for driver, repo := range scaleServerTestStores(t) {
		if driver == "postgres" || driver == "postgresql" {
			t.Skip("PostgreSQL text columns cannot contain physical NUL workspace keys")
		}
		f := resourceAccessScaleFixture(t, repo)
		physical := idgen.New("sw24-default-source-") + "\x00tail"
		if _, err := repo.CreateWorkspace(store.ContextWithActor(t.Context(), f.data.Viewer), "Default source", physical, "us"); err != nil {
			t.Fatal(err)
		}
		f.resources.workspaces = append(f.resources.workspaces, physical)
		projected := strings.ReplaceAll(physical, "\x00", "")
		canonical, err := repo.HydrateWorkspaceMetadata(t.Context(), physical, store.MetadataRecordScope{})
		if err != nil || canonical.Data.Workspace.URLKey != projected {
			t.Fatal("canonical physical-key transformation changed", err)
		}
		task := domain.AgentTask{
			ID: idgen.New("mention_"), WorkspaceKey: physical, AppUserID: f.data.Viewer.ID,
			ResourceType: codingAnchorAgentChat, CreatorID: f.data.Viewer.ID, CodingSessionID: "sw24-source",
		}
		if err := repo.CreateMentionTask(t.Context(), task); err != nil {
			t.Fatal(err)
		}
		if saved, err := repo.AgentTask(t.Context(), physical, task.ID); err != nil || saved.WorkspaceKey != physical || saved.Version != 1 {
			t.Fatalf("task row missing its physical key or version: %q %d %v", saved.WorkspaceKey, saved.Version, err)
		}
		actor := f.data.Viewer
		actor.App = true
		// The installed URL key omits the NUL. The MySQL lookup matches the
		// physical key under its collation, and SQLite compares exact bytes.
		wantListed := 0
		if driver == "mysql" {
			wantListed = 1
		}
		for _, reload := range []bool{false, true} {
			if reload {
				if err := repo.ForgetInstalledMetadataRevisionForTesting(physical); err != nil {
					t.Fatal(err)
				}
				if err := repo.ReloadWorkspace(t.Context(), physical); err != nil {
					t.Fatal(err)
				}
			}
			read, found, err := repo.BeginInstalledWorkspaceIdentityRead(t.Context(), "")
			if err != nil || !found {
				t.Fatalf("default identity reload=%t found=%t err=%v", reload, found, err)
			}
			if read.Identity.RegistryKey != physical || read.Identity.URLKey != projected {
				t.Errorf("default identity reload=%t registry=%q URL=%q", reload, read.Identity.RegistryKey, read.Identity.URLKey)
			}
			read.Close()
			service := &server{store: repo}
			r := installedIdentityRequest(actor, nil, "", "/api/application-agent-tasks")
			got, _, err := service.authorizedAgentTask(r, task.ID, false)
			if wantListed == 0 {
				if !errors.Is(err, errNotFound) || got.ID != "" {
					t.Fatalf("default task reload=%t disclosed %q: %v", reload, got.ID, err)
				}
			} else if err != nil || got.ID != task.ID || got.WorkspaceKey != physical || got.Version != 1 {
				t.Fatalf("default task reload=%t id=%q key=%q version=%d err=%v", reload, got.ID, got.WorkspaceKey, got.Version, err)
			}
			w := httptest.NewRecorder()
			service.listApplicationAgentTasks(w, r)
			var tasks []domain.AgentTask
			if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &tasks) != nil ||
				len(tasks) != wantListed || wantListed == 1 && (tasks[0].ID != task.ID || tasks[0].AppUserID != actor.ID) {
				t.Fatalf("default list reload=%t status=%d body=%s", reload, w.Code, w.Body.String())
			}
		}
	}
}

func TestWorkerDefinitionSourceHold(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		f := resourceAccessScaleFixture(t, repo)
		service := &server{store: repo, authDisabled: true}
		created := authRequest[domain.Loop](t, f.admin, http.MethodPost, f.host.URL+"/api/loops", map[string]any{
			"name": "Worker source", "instructions": "Inspect before\x00after", "status": "draft",
		}, f.data.Workspace.URLKey, http.StatusCreated)
		if created.ID == "" || created.Instructions != "Inspect beforeafter" {
			t.Fatal("HTTP NUL stripping control", created.Instructions)
		}
		if err := repo.MutateWorkspace(store.WithMetadataFields(workspaceFixtureContext(t.Context()), "loops"), f.data.Workspace.URLKey, "scale_p21_sw24.worker_source", created.ID, nil, func(data *domain.Bootstrap) error {
			for index := range data.Loops {
				if data.Loops[index].ID == created.ID {
					data.Loops[index].Instructions = "Inspect before\x00after"
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		probe, err := repo.BoundedMetadataViewForTesting(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		canonical, err := probe.HydrateWorkspaceMetadata(t.Context(), f.data.Workspace.URLKey, store.MetadataRecordScope{
			Read: []store.RecordKey{{Kind: "loops", ID: created.ID}},
		})
		if err != nil || len(canonical.Data.Loops) != 1 || canonical.Data.Loops[0].Instructions != "Inspect beforeafter" {
			t.Fatal("canonical loop transformation changed", err)
		}
		for range 2 {
			left, ok, err := service.workerLoopDefinition(t.Context(), f.data.Workspace.URLKey, created.ID)
			if err != nil || !ok || left == nil {
				t.Fatal("installed worker input", err)
			}
			right, ok, err := (&server{store: probe}).workerLoopDefinition(t.Context(), f.data.Workspace.URLKey, created.ID)
			if err != nil || !ok || right == nil {
				t.Fatal("bounded worker input", err)
			}
			if left.Instructions != "Inspect beforeafter" || !reflect.DeepEqual(left, right) ||
				loopModelInstructions(*left) != loopModelInstructions(*right) || loopContractHashOf(*left) != loopContractHashOf(*right) {
				t.Fatal("installed worker definition differs")
			}
		}
		if err := repo.RefreshMetadataRecord(t.Context(), f.data.Workspace.URLKey, "loops", created.ID); err != nil {
			t.Fatal(err)
		}
		if err := repo.ForgetInstalledMetadataRevisionForTesting(f.data.Workspace.URLKey); err != nil {
			t.Fatal(err)
		}
		if err := repo.ReloadWorkspace(t.Context(), f.data.Workspace.URLKey); err != nil {
			t.Fatal(err)
		}
		reloaded, ok, err := service.workerLoopDefinition(t.Context(), f.data.Workspace.URLKey, created.ID)
		if err != nil || !ok || reloaded == nil || reloaded.Instructions != "Inspect beforeafter" {
			t.Fatal("canonical reload control", err)
		}
	}
}

func TestExportNamespaceSourceDifferential(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		f := resourceAccessScaleFixture(t, repo)
		if driver := platformDatabaseFixtureScaleDatabaseConfig(t).Driver; driver == "postgres" || driver == "postgresql" {
			t.Skip("PostgreSQL text columns cannot contain physical NUL workspace keys")
		}
		physical, jobID := idgen.New("sw24-export-source-")+"\x00tail", idgen.New("sw24-export-")
		if _, err := repo.CreateWorkspace(store.ContextWithActor(t.Context(), f.data.Viewer), "Export source", physical, "us"); err != nil {
			t.Fatal(err)
		}
		f.resources.workspaces = append(f.resources.workspaces, physical)
		if err := repo.MutateWorkspace(store.WithMetadataFields(workspaceFixtureContext(t.Context()), "exportJobs"), physical, "scale_p21_sw24.export_source", "", nil, func(data *domain.Bootstrap) error {
			data.ExportJobs = append(data.ExportJobs, domain.ExportJob{ID: jobID, UserID: f.data.Viewer.ID, Status: "failed", Format: "json"})
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		probe, err := repo.BoundedMetadataViewForTesting(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		for range 2 {
			var codes, sizes []int
			var totals []string
			for _, source := range []*store.SQLiteStore{repo, probe} {
				service := &server{store: source, authDisabled: true}
				r := httptest.NewRequest(http.MethodGet, "/api/exports", nil)
				r.Header.Set("X-Workspace-Key", physical)
				r.SetPathValue("id", jobID)
				w := httptest.NewRecorder()
				service.getExport(w, r)
				codes = append(codes, w.Code)
				w = httptest.NewRecorder()
				service.listExports(w, r)
				var jobs []domain.ExportJob
				if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &jobs) != nil {
					t.Fatalf("export list status=%d body=%s", w.Code, w.Body.String())
				}
				sizes, totals = append(sizes, len(jobs)), append(totals, w.Header().Get("X-Total-Count"))
			}
			if !reflect.DeepEqual(codes, []int{http.StatusOK, http.StatusOK}) ||
				!reflect.DeepEqual(sizes, []int{1, 1}) || !reflect.DeepEqual(totals, []string{"1", "1"}) {
				t.Fatalf("physical export namespace differs: get=%v sizes=%v totals=%v", codes, sizes, totals)
			}
		}
	}
}
