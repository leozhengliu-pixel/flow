package store

import (
	"errors"
	"testing"

	"flow/api/internal/domain"
)

func TestScaleCredentialReadDetectsMetadataDrift(t *testing.T) {
	for name, repo := range resourceAccessScaleStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := scaleResourceOutputContext(t)
			workspace, principal := repo.data.Workspace.URLKey, repo.data.Viewer.ID
			if err := repo.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), workspace, "test.scope_fixture", "", nil, func(data *domain.Bootstrap) error {
				data.Projects = append(data.Projects, domain.Project{ID: "scope-drift-project"})
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			access, err := repo.ResolveAccess(t.Context(), workspace, principal, nil)
			if err != nil {
				t.Fatal(err)
			}
			if err := repo.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), workspace, "test.scope_changed", "", nil, func(data *domain.Bootstrap) error {
				for i := range data.Projects {
					if data.Projects[i].ID == "scope-drift-project" {
						data.Projects[i].Name = "Changed during read"
						data.Projects[i].TeamIDs = []string{data.Teams[0].ID}
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if _, _, err := repo.ResourceReadMetadata(ctx, access, "projects", "scope-drift-project"); !errors.Is(err, ErrAuthForbidden) || !errors.Is(err, ErrResourceAccessChanged) {
				t.Fatalf("stale read error = %v", err)
			}
			fresh, err := repo.ResolveAccess(t.Context(), workspace, principal, nil)
			if err != nil || fresh.AuthzEpoch == access.AuthzEpoch {
				t.Fatal("project policy change did not advance the access epoch", err)
			}
			if item, err := repo.AuthorizedProjectRecord(ctx, fresh, "scope-drift-project"); err != nil || item.Name != "Changed during read" {
				t.Fatalf("fresh read = %q, %v", item.Name, err)
			}
		})
	}
}
