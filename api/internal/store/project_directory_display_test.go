package store

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// A peer changes only the directory. A single connection must supply the
// authorized page, its current users and issue counts, including on page two.
func TestProjectDirectoryDisplayPage(t *testing.T) {
	f := journalScaleDatabase(t)
	ws, owner, team := f.data.Workspace.URLKey, f.data.Viewer, f.data.Teams[0].ID
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	other := domain.User{ID: "d3-other", DisplayName: "old other"}
	off := domain.User{ID: "d3-off-page", DisplayName: "other page"}
	if err := f.MutateWorkspace(WithColdWork(ctx, "project directory display fixture"), ws, "test.project_directory_display", "", nil, func(data *domain.Bootstrap) error {
		data.Users = append(data.Users, other, off)
		for _, id := range []string{"d3-a", "d3-b", "d3-c"} {
			p := domain.Project{ID: id, Name: id, Lead: &owner, Creator: &other, CreatorID: other.ID, TeamIDs: []string{team}, Status: data.ProjectStatuses[0]}
			if id == "d3-c" {
				p.Lead, p.Creator, p.CreatorID = &off, nil, ""
			}
			data.Projects = append(data.Projects, p)
		}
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
	owner.DisplayName = "renamed owner"
	other.DisplayName = "renamed other"
	other.AppTeamIDs = []string{team}
	off.DisplayName = "renamed third"
	for _, u := range []domain.User{owner, other, off} {
		journalScalePut(t, tx, ws, "users", u.ID, u)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	access, err := view.ResolveProjectDirectoryAccess(ctx, ws, owner.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	scope, _, err := view.ProjectDirectoryScope(access)
	if err != nil {
		t.Fatal(err)
	}
	query := ProjectRecordQuery{Workspace: ws, Limit: 2, IncludeTotal: true, AllowedTeamIDs: scope.VisibleTeamIDs, Admin: scope.Admin}
	for page := range 2 {
		statements := 0
		observed := WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
			if !strings.Contains(q, "field='users'") {
				return
			}
			statements++
			for _, arg := range args {
				if id, ok := arg.(string); ok && (page == 0 && id == off.ID || page == 1 && (id == owner.ID || id == other.ID)) {
					t.Error("requested off-page identity")
				}
			}
		})
		result, err := view.BeginProjectDirectoryQueryWithAccess(observed, access, query)
		if err != nil {
			t.Fatal(err)
		}
		func() {
			defer result.Close()
			if err := view.ValidateAccess(ctx, access); err != nil {
				t.Fatal(err)
			}
			p := result.Page
			if p.Total != 3 || p.HasMore != (page == 0) || (p.NextCursor != "") != (page == 0) || len(p.Items) != 2-page {
				t.Fatal("unexpected pagination")
			}
			if statements > 2 {
				t.Errorf("user resolution took %d statements", statements)
			}
			t.Logf("page=%d items=%d directorySQL=%d", page, len(p.Items), statements)
			if page == 0 {
				for i, want := range []string{"d3-a", "d3-b"} {
					item := p.Items[i]
					if item.ID != want || item.Lead == nil || item.Lead.ID != owner.ID || item.Lead.DisplayName != owner.DisplayName || item.Creator == nil || item.Creator.ID != other.ID || item.Creator.DisplayName != other.DisplayName || !slices.Equal(item.Creator.AppTeamIDs, other.AppTeamIDs) {
						t.Errorf("stale or incorrect display on %s", want)
					}
				}
				if p.Items[0].Creator != nil && len(p.Items[0].Creator.AppTeamIDs) > 0 {
					p.Items[0].Creator.AppTeamIDs[0] = "mutated"
					if p.Items[1].Creator == nil || !slices.Equal(p.Items[1].Creator.AppTeamIDs, other.AppTeamIDs) {
						t.Error("rows share mutable user data")
					}
				}
			} else if item := p.Items[0]; item.ID != "d3-c" || item.Lead == nil || item.Lead.ID != off.ID || item.Lead.DisplayName != off.DisplayName || item.Creator != nil {
				t.Error("second page has stale or unexpected reference")
			}
			query.Cursor = p.NextCursor
		}()
		if used := view.MetadataWorkUsedForTesting(); used != 0 {
			t.Fatalf("page retained %d bytes", used)
		}
	}
}

// Repeated references should decode the selected directory row once. A cold
// directory is served by the same SQL transaction, never indexed by the page.
func TestProjectDirectoryDisplayIndex(t *testing.T) {
	f := journalScaleDatabase(t)
	view := documentPointView(t, f)
	ws := f.data.Workspace.URLKey
	ctx := t.Context()
	actor := f.data.Viewer
	actor.DisplayName = "last directory entry"
	actor.AppScopes = []string{"read"}
	users := []domain.User{f.data.Viewer, actor}
	for _, indexed := range []bool{false, true} {
		src, err := captureMetadataLogicalSource(ctx, domain.Bootstrap{Users: users}, copyStamp{workspaceID: f.data.Workspace.ID, revision: 1})
		if err != nil {
			t.Fatal(err)
		}
		field, _, _ := metadataLogicalField("users")
		frame := src.fields[field]
		if indexed {
			if _, ok, err := metadataAggregateUserIndexOf(ctx, frame); !ok || err != nil {
				src.Release()
				t.Fatalf("index setup %v", err)
			}
		}
		func() {
			page := &ProjectDirectoryQueryRead{owner: &ResourceRead{store: view, source: src}}
			defer page.Close()
			old := domain.User{ID: actor.ID, DisplayName: "stale"}
			for range 20 {
				page.Page.Items = append(page.Page.Items, domain.Project{Lead: &old, Creator: &old})
			}
			tx, err := f.db.BeginTx(ctx, metadataReadOptions(f.dialect))
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			statements := 0
			read := WithSQLStatementObserver(ctx, func(string) { statements++ })
			oldCounting := metadataLogicalSpoolCounting.Swap(true)
			defer metadataLogicalSpoolCounting.Store(oldCounting)
			before := metadataLogicalDecodedBytes.Load()
			if err := page.overlayProjectDirectory(read, tx, ws); err != nil {
				t.Fatal(err)
			}
			decoded := metadataLogicalDecodedBytes.Load() - before
			index, ok := frame.source.userIndex(frame)
			if ok != indexed {
				t.Fatal("page built a user index")
			}
			want := f.data.Viewer.DisplayName
			if indexed {
				want = actor.DisplayName
				if statements != 0 || decoded != index.users[actor.ID][1].node.size {
					t.Fatalf("indexed repeated identity statements=%d decoded=%d", statements, decoded)
				}
			} else if statements != 2 || decoded != 0 {
				t.Fatalf("cold repeated identity statements=%d decoded=%d", statements, decoded)
			}
			for _, item := range page.Page.Items {
				if item.Lead.DisplayName != want || item.Creator.DisplayName != want || item.Lead == item.Creator {
					t.Error("incorrect or aliased user")
				}
			}
			if old.DisplayName != "stale" {
				t.Error("modified shared source")
			}
			if indexed {
				page.Page.Items[0].Lead.AppScopes[0] = "changed"
				if page.Page.Items[0].Creator.AppScopes[0] != "read" || page.Page.Items[1].Lead.AppScopes[0] != "read" {
					t.Error("shared scope backing array")
				}
			}
		}()
		if used := view.MetadataWorkUsedForTesting(); used != 0 {
			t.Fatalf("retained work=%d", used)
		}
	}
}
