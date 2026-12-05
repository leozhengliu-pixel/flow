package store

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

// Project summaries and their versions come from the same snapshot even if
// a content edit publishes a newer installed generation during selection.
func TestSnapshotRetriesChangedAccessMetadata(t *testing.T) {
	t.Setenv("FLOW_BOUNDED_METADATA", "off")
	t.Setenv("FLOW_RECORD_HYDRATION", "on")
	t.Setenv("FLOW_RECORD_JOURNAL", "on")
	f := journalScaleDatabase(t)
	workspace, prefix := f.data.Workspace.URLKey, idgen.New("sw576-")
	snapshotReadSeed(t, f, prefix, "Excluded P19 body.")
	view, err := f.BoundedMetadataViewForWorkspacesForTesting(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer view.releaseMetadataLogicalSources()
	project := prefix + "project"
	rename := func(name string) {
		if err := f.MutateWorkspace(context.Background(), workspace, "scale_p21.sw576_rename", "", nil, func(data *domain.Bootstrap) error {
			index := slices.IndexFunc(data.Projects, func(item domain.Project) bool { return item.ID == project })
			if index < 0 {
				return fmt.Errorf("project %s missing", project)
			}
			data.Projects[index].Name = name
			return nil
		}); err != nil {
			t.Error(err)
		}
	}
	readers := []struct {
		name string
		// change commits a write the reader's installed source has seen
		// but its SQL snapshot has not.
		change func(string)
		read   func(context.Context) (ScaleSnapshot, error)
	}{
		{"literal", rename, func(ctx context.Context) (ScaleSnapshot, error) {
			return f.ReadScaleSnapshot(ctx, workspace, f.data.Viewer.ID, false)
		}},
		{"bounded", func(name string) {
			// The view installs another request's reload of the write.
			rename(name)
			if err := view.ReloadWorkspace(context.Background(), workspace); err != nil {
				t.Error(err)
			}
		}, func(ctx context.Context) (ScaleSnapshot, error) {
			read, err := view.BeginSnapshotRead(ctx, workspace, f.data.Viewer.ID, false)
			if err != nil {
				return ScaleSnapshot{}, err
			}
			defer read.Close()
			return read.Snapshot, nil
		}},
	}
	for _, reader := range readers {
		t.Run(reader.name, func(t *testing.T) {
			started := time.Now()
			want, err := reader.read(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			stamp, epoch, err := f.accessStampAndEpoch(t.Context(), workspace)
			if err != nil || epoch == "" {
				t.Fatal("missing journal policy epoch", err)
			}
			calls := 0
			ctx := WithAccessChangedReadHookForTesting(t.Context(), func(attempt int) {
				calls++
				reader.change(fmt.Sprintf("%s-%d", reader.name, attempt))
			})
			got, err := reader.read(ctx)
			if err != nil || calls != 1 {
				t.Fatalf("content write interrupted snapshot: err=%v attempts=%d", err, calls)
			}
			if !reflect.DeepEqual(snapshotReadComparable(t, got, started), snapshotReadComparable(t, want, started)) {
				t.Fatalf("recovered snapshot differs from the original (revision %s/%s, project version %s/%s)",
					got.Revision, want.Revision, got.Versions["projects"][project], want.Versions["projects"][project])
			}
			current, currentEpoch, err := f.accessStampAndEpoch(t.Context(), workspace)
			if err != nil || current == stamp || currentEpoch != epoch {
				t.Fatal("fixture did not advance only the metadata revision", current, err)
			}
		})
	}
}

func TestInternalProjectPageRecoversSQLSnapshot(t *testing.T) {
	t.Setenv("FLOW_BOUNDED_METADATA", "off")
	t.Setenv("FLOW_RECORD_HYDRATION", "on")
	t.Setenv("FLOW_RECORD_JOURNAL", "on")
	f := journalScaleDatabase(t)
	ctx, workspace, viewer := t.Context(), f.data.Workspace.URLKey, f.data.Viewer.ID
	prefix := idgen.New("mcp-project-snapshot-")
	snapshotReadSeed(t, f, prefix, "Original description")
	view, err := f.BoundedMetadataViewForWorkspacesForTesting(ctx, workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer view.releaseMetadataLogicalSources()
	for _, reader := range []struct {
		name string
		repo *SQLiteStore
	}{{"literal", f.SQLiteStore}, {"bounded", view}} {
		t.Run(reader.name, func(t *testing.T) {
			access, err := reader.repo.ResolveAccess(ctx, workspace, viewer, nil)
			if err != nil {
				t.Fatal(err)
			}
			name, description := reader.name+" project", reader.name+" description"
			teamName, teamID := reader.name+" renamed team", f.data.Teams[0].ID
			if err := f.MutateWorkspace(ctx, workspace, "test.project_page_edit", prefix+"project", nil, func(data *domain.Bootstrap) error {
				data.Teams[0].Name = teamName
				data.Projects[0].Name, data.Projects[0].Description = name, description
				data.Projects[0].Resources = []domain.ProjectResource{{ID: prefix + "document", Type: "document"}}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			ctx := scaleResourceOutputContext(t)
			items, next, err := reader.repo.InternalProjectPage(ctx, access, 0, 1, nil)
			if err != nil || len(items) != 1 || items[0].Name != name || items[0].Description != description || next != "1" {
				t.Fatalf("retained access did not read the current SQL page: rows=%d next=%q err=%v", len(items), next, err)
			}
			filter := func(data domain.Bootstrap) func(domain.Project) bool {
				found := slices.ContainsFunc(data.Teams, func(team domain.Team) bool { return team.ID == teamID && team.Name == teamName })
				return func(project domain.Project) bool {
					return found && slices.Contains(project.TeamIDs, teamID) && project.Name == name
				}
			}
			items, next, err = reader.repo.InternalProjectPage(ctx, access, 0, 1, filter)
			if err != nil || len(items) != 1 || items[0].Name != name || next != "" {
				t.Fatalf("project filter used a different generation: rows=%d next=%q err=%v", len(items), next, err)
			}
			revoked := false
			t.Cleanup(func() {
				if revoked {
					if _, err := f.db.ExecContext(context.Background(), `UPDATE workspace_memberships SET status='active' WHERE workspace_id=? AND user_id=?`, f.data.Workspace.ID, viewer); err != nil {
						t.Error(err)
					}
				}
			})
			ctx = WithSQLStatementObserver(ctx, func(query string) {
				if !revoked && strings.Contains(query, "field='documents'") && strings.Contains(query, "inheritedTeamIds") {
					revoked = true
					write, cancel := context.WithTimeout(t.Context(), 5*time.Second)
					defer cancel()
					if _, err := f.db.ExecContext(write, `UPDATE workspace_memberships SET status='suspended' WHERE workspace_id=? AND user_id=?`, f.data.Workspace.ID, viewer); err != nil {
						t.Fatal(err)
					}
				}
			})
			if items, _, err := reader.repo.InternalProjectPage(ctx, access, 0, 1, filter); !revoked || !errors.Is(err, ErrAuthForbidden) || len(items) != 0 {
				t.Fatalf("policy changed during reference loading: revoked=%v rows=%d err=%v", revoked, len(items), err)
			}
		})
	}
}
