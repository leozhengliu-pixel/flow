//go:build integration

package store

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

// Metadata-only writes persist as deltas; after a reopen the external
// database must hold the same state the full write would have produced.
func TestExternalMetadataDeltaRoundTrip(t *testing.T) {
	driver, databaseURL := os.Getenv("FLOW_TEST_DATABASE_DRIVER"), os.Getenv("FLOW_TEST_DATABASE_URL")
	if driver == "" || databaseURL == "" {
		t.Skip("external database configuration is not set")
	}
	ctx := context.Background()
	const workspaceKey = "delta-workspace"
	open := func() *SQLiteStore {
		repository, err := OpenDatabase(DatabaseConfig{Driver: driver, URL: databaseURL, MaxOpenConns: 4, MaxIdleConns: 2})
		if err != nil {
			t.Fatal(err)
		}
		return repository
	}
	repository := open()
	_ = repository.DeleteWorkspace(ctx, workspaceKey)
	created, err := repository.CreateWorkspace(ctx, "Delta Workspace", workspaceKey, "us")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	// Audit entries outlive a deleted workspace (workspacePurgeKept), so the
	// entry id is unique per run on a reused database.
	auditID := idgen.New("audit_delta_")
	for _, view := range []domain.SavedView{
		{ID: "view_a", Name: "A", Resource: "issues", Scope: "workspace", CreatedAt: now, UpdatedAt: now},
		{ID: "view_b", Name: "B", Resource: "issues", Scope: "workspace", CreatedAt: now, UpdatedAt: now},
	} {
		if err := repository.MutateSavedViewRecords(ctx, workspaceKey, "view.created", "", domain.SavedViewMutationInput{}, nil, func(data *domain.Bootstrap) (string, error) {
			data.SavedViews = append(data.SavedViews, view)
			return view.ID, nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	for _, event := range []string{"view.updated", "view.deleted"} {
		if err := repository.MutateSavedViewRecords(ctx, workspaceKey, event, "view_a", nil, nil, func(data *domain.Bootstrap) (string, error) {
			if len(data.SavedViews) != 1 || data.SavedViews[0].ID != "view_a" {
				return "", fmt.Errorf("%s selected %v", event, data.SavedViews)
			}
			if event == "view.updated" {
				data.SavedViews[0].Name = "A2"
			} else {
				if data.SavedViews[0].Name != "A2" {
					return "", fmt.Errorf("view update lost before delete: %q", data.SavedViews[0].Name)
				}
				data.SavedViews = data.SavedViews[1:]
			}
			return "view_a", nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	steps := []struct {
		event  string
		mutate func(*domain.Bootstrap)
	}{
		{"project_display_default.updated", func(data *domain.Bootstrap) { data.ProjectDisplayDefault = []byte(`{"layout":"board"}`) }},
		{"workspace.settings_updated", func(data *domain.Bootstrap) { data.Workspace.Name = "Delta Renamed" }},
		{"team.archived", func(data *domain.Bootstrap) {
			data.Teams[0].ArchivedAt = &now
			data.AuditLog = append([]domain.AuditLogEntry{{ID: auditID, Action: "deleted", ResourceType: "team", ResourceID: data.Teams[0].ID, CreatedAt: now}}, data.AuditLog...)
		}},
	}
	for _, step := range steps {
		if err := repository.MutateWorkspace(WithColdWork(ctx, "metadata delta fixture"), workspaceKey, step.event, "", nil, func(data *domain.Bootstrap) error {
			step.mutate(data)
			return nil
		}); err != nil {
			t.Fatalf("%s: %v", step.event, err)
		}
	}
	if err := repository.Close(); err != nil {
		t.Fatal(err)
	}
	reopened := open()
	defer reopened.Close()
	loaded, ok := reopened.WorkspaceMetadata(workspaceKey)
	if !ok {
		t.Fatal("workspace missing after reopen")
	}
	if loaded.Workspace.Name != "Delta Renamed" || len(loaded.SavedViews) != 1 || loaded.SavedViews[0].ID != "view_b" || string(loaded.ProjectDisplayDefault) != `{"layout":"board"}` {
		t.Fatalf("delta writes were not persisted: name=%q views=%v display=%s", loaded.Workspace.Name, loaded.SavedViews, loaded.ProjectDisplayDefault)
	}
	audit, err := reopened.ListAuditEntries(ctx, created.Workspace.ID, AuditQuery{})
	if err != nil || len(audit) == 0 || audit[0].ID != auditID || loaded.Teams[0].ArchivedAt == nil || loaded.Teams[0].ID != created.Teams[0].ID {
		t.Fatalf("team archive delta lost order or data: audit=%v team=%+v err=%v", audit, loaded.Teams[0], err)
	}
	_ = reopened.DeleteWorkspace(ctx, workspaceKey)
}
