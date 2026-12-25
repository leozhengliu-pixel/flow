package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func projectConnectionPair(t *testing.T, seed func(*domain.Bootstrap)) (*store.SQLiteStore, *store.SQLiteStore, domain.Bootstrap) {
	t.Helper()
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	writer, err := store.OpenDatabase(config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = writer.Close() })
	f := resourceAccessScaleFixture(t, writer)
	if err := writer.MutateWorkspace(workspaceFixtureContext(t.Context()), f.data.Workspace.URLKey, "test.project_connection_seed", "", nil, func(data *domain.Bootstrap) error {
		seed(data)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	reader, err := store.OpenDatabase(config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reader.Close() })
	return writer, reader, f.data
}

func projectConnectionRequest(t *testing.T, ctx context.Context, reader *store.SQLiteStore, data domain.Bootstrap, query string) []byte {
	t.Helper()
	service := &server{store: reader}
	ctx = context.WithValue(ctx, authUserContextKey{}, data.Viewer)
	r := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/projects?"+query, nil)
	r.Header.Set("X-Workspace-Key", data.Workspace.URLKey)
	w := httptest.NewRecorder()
	connectionOr(service.listProjectRecords, service.listProjectsConnection)(w, r)
	if w.Code != http.StatusOK || reader.MetadataWorkUsedForTesting() != 0 {
		t.Fatalf("projects %s: status %d, retained work %d", query, w.Code, reader.MetadataWorkUsedForTesting())
	}
	return w.Body.Bytes()
}

func TestProjectConnectionRecoversChangedRows(t *testing.T) {
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	writer, reader, data := projectConnectionPair(t, func(data *domain.Bootstrap) {
		public := data.Teams[0].ID
		private := domain.Team{ID: "private", Key: "PRV", Name: "Private", Private: true}
		data.Teams = append(data.Teams, private)
		data.TeamSettings[private.ID] = domain.TeamSettings{TeamID: private.ID, Access: "private"}
		data.Users = append(data.Users, domain.User{ID: "lead", Name: "Current lead"})
		data.ProjectStatuses = []domain.ProjectStatus{{ID: "status", Name: "Current status"}}
		data.Projects = []domain.Project{
			{ID: "hidden", Name: "Hidden", TeamIDs: []string{private.ID}, CreatedAt: at.Add(5 * time.Hour)},
			{ID: "top", Name: "Top", Lead: &domain.User{ID: "lead", Name: "Stored lead"},
				Status: domain.ProjectStatus{ID: "status", Name: "Stored status"}, TeamIDs: []string{public, private.ID}, DependencyIDs: []string{"hidden", "middle"}, CreatedAt: at.Add(3 * time.Hour)},
			{ID: "middle", Name: "Middle", TeamIDs: []string{public}, CreatedAt: at.Add(2 * time.Hour)},
			{ID: "last", Name: "Last", TeamIDs: []string{public}, CreatedAt: at},
		}
		data.SavedViews = []domain.SavedView{{ID: "view", Name: "Before", Resource: "issues", Scope: "workspace"}}
	})
	ctx, workspace := t.Context(), data.Workspace.URLKey
	checkCatalog := func(t *testing.T, state string, p domain.Project) {
		t.Helper()
		if p.ID != "top" || p.Lead == nil {
			t.Fatalf("%s: missing top project or lead", state)
		}
		if p.Lead.Name != "Current lead" || p.Status.Name != "Current status" {
			t.Errorf("%s: lead %q, status %q, want current catalog names", state, p.Lead.Name, p.Status.Name)
		}
	}
	current := projectConnectionRequest(t, ctx, reader, data, "first=1")
	var initial connection[domain.Project]
	if err := json.Unmarshal(current, &initial); err != nil || len(initial.Nodes) != 1 {
		t.Fatalf("initial page: %v", err)
	}
	checkCatalog(t, "current", initial.Nodes[0])
	for _, change := range []struct {
		name string
		edit func(*domain.Bootstrap)
		want []string
	}{
		{"unrelated", func(d *domain.Bootstrap) { d.SavedViews[0].Name = "After" }, []string{"Top", "Middle", "Last"}},
		{"edit", func(d *domain.Bootstrap) { d.Projects[2].Name = "Edited" }, []string{"Top", "Edited", "Last"}},
		{"create", func(d *domain.Bootstrap) {
			d.Projects = append(d.Projects, domain.Project{ID: "new", Name: "New", TeamIDs: []string{d.Teams[0].ID}, CreatedAt: at.Add(4 * time.Hour)})
		}, []string{"New", "Top", "Edited", "Last"}},
		{"delete", func(d *domain.Bootstrap) { d.Projects = slices.Delete(d.Projects, 4, 5) }, []string{"Top", "Edited", "Last"}},
		{"archive", func(d *domain.Bootstrap) { d.Projects[1].ArchivedAt = &at }, []string{"Edited", "Last"}},
	} {
		t.Run(change.name, func(t *testing.T) {
			if err := writer.MutateWorkspace(workspaceFixtureContext(ctx), workspace, "test.project_connection_edit", "", nil, func(d *domain.Bootstrap) error {
				change.edit(d)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			var queries []string
			var bodies [][]byte
			var names []string
			query := "first=1"
			for {
				fullPages := 0
				observed := store.WithSQLStatementArgsObserverForTesting(ctx, func(sql string, args []any) {
					if strings.Contains(sql, "FROM workspace_metadata_records") && strings.Contains(sql, "THEN data END") && slices.Contains(args, any("projects")) {
						fullPages++
					}
				})
				before := store.SnapshotRecoveryStatsForTesting()
				body := projectConnectionRequest(t, observed, reader, data, query)
				after := store.SnapshotRecoveryStatsForTesting()
				if full, derived := after["fullReads"]-before["fullReads"], after["derived"]-before["derived"]; full != 0 || derived != 1 || fullPages != 0 {
					t.Errorf("%s: full reads=%d, derived=%d, project body pages=%d, want 0, 1, 0", query, full, derived, fullPages)
				}
				queries, bodies = append(queries, query), append(bodies, body)
				var page connection[domain.Project]
				if err := json.Unmarshal(body, &page); err != nil || len(page.Nodes) != 1 || len(names) >= len(change.want) {
					t.Fatalf("unexpected page %d: %v", len(names)+1, err)
				}
				project := page.Nodes[0]
				if project.ID == "top" {
					checkCatalog(t, "behind", project)
					if change.name == "unrelated" && !bytes.Equal(body, current) {
						t.Error("unrelated edit changed the current project page")
					}
				}
				if !slices.Equal(project.TeamIDs, []string{data.Teams[0].ID}) || slices.Contains(project.DependencyIDs, "hidden") {
					t.Fatal("expected only visible teams and dependencies")
				}
				names = append(names, project.Name)
				if !page.PageInfo.HasNextPage {
					break
				}
				if page.PageInfo.EndCursor == nil {
					t.Fatal("missing next page cursor")
				}
				query = "first=1&after=" + url.QueryEscape(*page.PageInfo.EndCursor)
			}
			if !slices.Equal(names, change.want) {
				t.Errorf("projects %v, want %v", names, change.want)
			}
			if err := reader.ReloadWorkspaceFromSQLForTesting(ctx, workspace); err != nil {
				t.Fatal(err)
			}
			for i, query := range queries {
				if !bytes.Equal(bodies[i], projectConnectionRequest(t, ctx, reader, data, query)) {
					t.Errorf("page %d differs after a full reload", i+1)
				}
			}
		})
	}
}
