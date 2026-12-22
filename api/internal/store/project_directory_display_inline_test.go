package store

import (
	"context"
	"slices"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// A peer writes an unsplittable directory without rewriting the projects.
// Both reads must use the last matching user in that transaction's root.
func TestProjectDirectoryDisplayInlineUsers(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	ws, owner, team := f.data.Workspace.URLKey, f.data.Viewer, f.data.Teams[0].ID
	const id = "d3-inline-project"
	old := domain.User{ID: "d3-inline-person", DisplayName: "old"}
	if err := f.MutateWorkspace(WithColdWork(ctx, "inline directory fixture"), ws, "test.inline_directory", id, nil, func(d *domain.Bootstrap) error {
		d.Users = append(d.Users, old)
		d.Projects = append(d.Projects, domain.Project{ID: id, Name: id, Lead: &old, Creator: &old, CreatorID: old.ID, TeamIDs: []string{team}, Status: d.ProjectStatuses[0]})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	view := documentPointView(t, f)
	f.db.SetMaxOpenConns(1)
	tx, err := f.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	current := domain.User{ID: old.ID, DisplayName: "last", AppTeamIDs: []string{team}}
	before := domain.Bootstrap{Workspace: f.data.Workspace, Users: append(slices.Clone(f.data.Users), old)}
	after := domain.Bootstrap{Workspace: f.data.Workspace, Users: append(slices.Clone(before.Users), current)}
	if _, err := f.writeWorkspaceMetadataDelta(ctx, tx, ws, before, &after); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if inline, err := metadataFieldStoredInline(ctx, f.db, f.dialect, ws, "users"); err != nil || !inline {
		t.Fatalf("fixture must keep users inline: %v", err)
	}
	if inline, err := metadataFieldStoredInline(ctx, f.db, f.dialect, ws, "projects"); err != nil || inline {
		t.Fatalf("fixture must keep projects in rows: %v", err)
	}
	var rows int
	if err := f.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM workspace_metadata_records WHERE workspace_key=? AND field='users'", ws).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("inline directory has %d split rows: %v", rows, err)
	}
	access, err := view.ResolveProjectDirectoryAccess(ctx, ws, owner.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	scope, _, err := view.ProjectDirectoryScope(access)
	if err != nil {
		t.Fatal(err)
	}
	check := func(route string, projects []domain.Project) {
		t.Helper()
		if len(projects) != 1 || projects[0].ID != id {
			t.Fatalf("%s: expected only the selected project", route)
		}
		item := projects[0]
		for _, u := range []*domain.User{item.Lead, item.Creator} {
			if u == nil || u.ID != current.ID || u.DisplayName != current.DisplayName || !slices.Equal(u.AppTeamIDs, current.AppTeamIDs) {
				t.Errorf("%s: stale inline directory reference", route)
				return
			}
		}
		item.Lead.AppTeamIDs[0] = "changed"
		if item.Creator.AppTeamIDs[0] != team {
			t.Errorf("%s: references share mutable data", route)
		}
	}
	func() {
		query := ProjectRecordQuery{Workspace: ws, Search: id, Limit: 2, AllowedTeamIDs: scope.VisibleTeamIDs, Admin: scope.Admin}
		read, err := view.BeginProjectDirectoryQueryWithAccess(ctx, access, query)
		if err != nil {
			t.Fatal(err)
		}
		defer read.Close()
		if read.owner.source != nil {
			t.Fatal("expected a lagging replica reading project rows")
		}
		if err := view.ValidateAccess(ctx, access); err != nil {
			t.Fatal(err)
		}
		check("list", read.Page.Items)
	}()
	func() {
		read, proof, err := view.PreparePointProjectRead(ctx, ws, owner.ID, nil, id)
		if err != nil {
			t.Fatal(err)
		}
		defer read.Close()
		if err := view.ValidateAccess(ctx, proof); err != nil {
			t.Fatal(err)
		}
		if !read.Allowed {
			t.Fatal("expected visible project")
		}
		check("detail", read.Data.Projects)
	}()
	if used := view.MetadataWorkUsedForTesting(); used != 0 {
		t.Errorf("retained work=%d", used)
	}
}
