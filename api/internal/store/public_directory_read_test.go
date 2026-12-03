package store

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestScalePublicDirectoryPageBudget(t *testing.T) {
	t.Setenv("FLOW_BOUNDED_METADATA", "off")
	t.Setenv("FLOW_RECORD_JOURNAL", "on")
	f := journalScaleDatabase(t)
	ctx := t.Context()
	workspace, workspaceID := f.data.Workspace.URLKey, f.data.Workspace.ID
	viewer, team := f.data.Viewer.ID, f.data.Teams[0].ID
	view, err := f.BoundedMetadataViewForTesting(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var seekSQL string
	readPage := func() (int, int) {
		t.Helper()
		var statements int
		measured := WithSQLStatementObserver(ctx, func(query string) {
			statements++
			if strings.HasPrefix(query, "SELECT m.user_id,m.joined_at,u.active") {
				seekSQL = query
			}
		})
		view.MetadataWorkPeakForTesting()
		installed, found, err := view.BeginInstalledMetadataRead(measured, workspace)
		if err != nil || !found {
			t.Fatal("installed directory absent", err)
		}
		defer installed.Close()
		read, err := installed.ProjectedDirectory(measured, viewer, "users")
		if err != nil {
			t.Fatal(err)
		}
		defer read.Close()
		page, err := read.PageUserKeys(nil, nil, 1, false, false)
		if err != nil || len(page.Keys) != 1 || page.Keys[0].ID != viewer {
			t.Fatalf("directory page = %+v, %v", page, err)
		}
		users, err := read.Users([]string{viewer})
		if err != nil || users[viewer].ID != viewer {
			t.Fatalf("user page body = %+v, %v", users, err)
		}
		read.FinishSQL()
		if err := read.Validate(measured); err != nil {
			t.Fatal(err)
		}
		return statements, view.MetadataWorkPeakForTesting()
	}
	before, beforeBytes := readPage()
	tx, err := f.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	old := formatStoredTime(time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC))
	for i := range 256 {
		id := fmt.Sprintf("directory-%s-%d", workspace, i)
		if _, err := tx.ExecContext(ctx, `INSERT INTO auth_users(id,name,display_name,avatar_url,password_hash,created_at,updated_at) VALUES(?,'Directory member','Directory member','','',?,?)`, id, old, old); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO workspace_memberships(workspace_id,user_id,role,status,joined_at) VALUES(?,?,'member','active',?)`, workspaceID, id, old); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO team_memberships(workspace_id,team_id,user_id,role,joined_at) VALUES(?,?,?,'member',?)`, workspaceID, team, id, old); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := view.RefreshInstalledMetadataViewForTesting(ctx, f.SQLiteStore, workspace); err != nil {
		t.Fatal(err)
	}
	after, afterBytes := readPage()
	if before != after || beforeBytes != afterBytes || after > 6 {
		t.Fatalf("one user page grew from %d statements and %d bytes to %d statements and %d bytes", before, beforeBytes, after, afterBytes)
	}
	if f.dialect != "sqlite" {
		return
	}
	if seekSQL == "" {
		t.Fatal("directory page did not select its keys in SQL")
	}
	rows, err := f.db.QueryContext(ctx, "EXPLAIN QUERY PLAN "+seekSQL, workspaceID, 2)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	indexed := false
	for rows.Next() {
		var id, parent, unused int
		var details string
		if err := rows.Scan(&id, &parent, &unused, &details); err != nil {
			t.Fatal(err)
		}
		indexed = indexed || strings.Contains(details, "workspace_memberships_directory_idx")
		if strings.Contains(details, "TEMP B-TREE") {
			t.Fatalf("membership page uses a separate sort: %s", details)
		}
	}
	if err := rows.Err(); err != nil || !indexed {
		t.Fatal("membership page did not seek by the directory index", err)
	}
}

func TestScalePublicDirectoryUserOrder(t *testing.T) {
	t.Setenv("FLOW_BOUNDED_METADATA", "off")
	t.Setenv("FLOW_RECORD_JOURNAL", "on")
	f := journalScaleDatabase(t)
	ctx := t.Context()
	workspace, workspaceID := f.data.Workspace.URLKey, f.data.Workspace.ID
	viewer := f.data.Viewer.ID
	for _, member := range []struct{ id, joined string }{
		{"a", "2099-01-01T00:00:00.1Z"},
		{"a2", "2099-01-01T00:00:00.12Z"},
		{"z", "2099-01-01T00:00:00.12Z"},
		{"B", "2099-01-01T00:00:00.120Z"},
		{"q", "2099-01-01T00:00:00Z"},
	} {
		id := workspace + "-directory-time-" + member.id
		if _, err := f.db.ExecContext(ctx, `INSERT INTO auth_users(id,name,display_name,avatar_url,password_hash,created_at,updated_at) VALUES(?,'Directory member','Directory member','','',?,?)`, id, member.joined, member.joined); err != nil {
			t.Fatal(err)
		}
		if _, err := f.db.ExecContext(ctx, `INSERT INTO workspace_memberships(workspace_id,user_id,role,status,joined_at) VALUES(?,?,'member','active',?)`, workspaceID, id, member.joined); err != nil {
			t.Fatal(err)
		}
	}
	table := storedTimeTable{name: "workspace_memberships", key: []string{"workspace_id", "user_id"}, times: []string{"joined_at"}}
	for after := []string(nil); ; {
		next, err := f.migrateStoredTimeBatch(ctx, table, after, 128)
		if err != nil {
			t.Fatal(err)
		}
		if next == nil {
			break
		}
		after = next
	}
	view, err := f.BoundedMetadataViewForTesting(ctx)
	if err != nil {
		t.Fatal(err)
	}
	installed, found, err := view.BeginInstalledMetadataRead(ctx, workspace)
	if err != nil || !found {
		t.Fatal("installed directory absent", err)
	}
	defer installed.Close()
	read, err := installed.ProjectedDirectory(ctx, viewer, "users")
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	check := func(page DirectoryUserPage, err error, ids ...string) {
		t.Helper()
		if err != nil || len(page.Keys) != len(ids) {
			t.Fatalf("user page = %+v, %v", page, err)
		}
		for i, id := range ids {
			if page.Keys[i].ID != workspace+"-directory-time-"+id {
				t.Fatalf("user page = %+v, want %v", page, ids)
			}
		}
	}
	first, err := read.PageUserKeys(nil, nil, 2, false, false)
	check(first, err, "z", "a2")
	if !first.HasNextPage || first.HasPreviousPage || first.Keys[0].JoinedAt != first.Keys[1].JoinedAt {
		t.Fatalf("bad first page: %+v", first)
	}
	next, err := read.PageUserKeys(&first.Keys[1], nil, 3, false, false)
	check(next, err, "B", "a", "q")
	last, err := read.PageUserKeys(nil, &next.Keys[0], 2, true, false)
	check(last, err, "z", "a2")
}

func TestScalePublicDirectoryLiveAuthority(t *testing.T) {
	t.Setenv("FLOW_BOUNDED_METADATA", "off")
	t.Setenv("FLOW_RECORD_JOURNAL", "on")
	f := journalScaleDatabase(t)
	ctx := t.Context()
	workspace, viewer := f.data.Workspace.URLKey, f.data.Viewer.ID
	view, err := f.BoundedMetadataViewForTesting(ctx)
	if err != nil {
		t.Fatal(err)
	}
	installed, found, err := view.BeginInstalledMetadataRead(ctx, workspace)
	if err != nil || !found {
		t.Fatal("installed directory absent", err)
	}
	defer installed.Close()
	read, err := installed.ProjectedDirectory(ctx, viewer, "teams")
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	if err := f.MutateWorkspace(ctx, workspace, "directory.team_visibility", "", nil, func(data *domain.Bootstrap) error {
		data.Teams[0].Private = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := read.Validate(ctx); !errors.Is(err, ErrResourceAccessChanged) {
		t.Fatalf("stale directory passed live validation: %v", err)
	}
}

func TestScaleIssueLabelPageCountIndex(t *testing.T) {
	t.Setenv("FLOW_BOUNDED_METADATA", "off")
	t.Setenv("FLOW_RECORD_JOURNAL", "on")
	f := journalScaleDatabase(t)
	ctx := t.Context()
	workspace, viewer := f.data.Workspace.URLKey, f.data.Viewer.ID
	const labelID = "directory-count-label"
	if err := f.MutateWorkspace(ctx, workspace, "directory.labels", "", nil, func(data *domain.Bootstrap) error {
		data.Labels = append(data.Labels, domain.IssueLabel{ID: labelID, Name: "Project label", Scope: "workspace"})
		data.Projects = append(data.Projects, domain.Project{ID: "directory-count-project", LabelIDs: []string{labelID, labelID}})
		for i := range 128 {
			data.Projects = append(data.Projects, domain.Project{ID: fmt.Sprintf("directory-count-unrelated-%d", i), LabelIDs: []string{"unrelated"}})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	view, err := f.BoundedMetadataViewForTesting(ctx)
	if err != nil {
		t.Fatal(err)
	}
	readCount := func() {
		t.Helper()
		read, err := view.BeginIssueLabelDirectoryRead(ctx, workspace, viewer, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer read.Close()
		if !read.labelPage || len(read.Data.Projects)+len(read.Data.Initiatives)+len(read.Data.Users) != 0 {
			t.Fatal("label projection materialized unrelated collections")
		}
		var tokens []ResourceDirectoryToken
		if err := read.Visit(ctx, func(item *ResourceDirectoryValue) error {
			if item.Label.ID == labelID {
				tokens = append(tokens, item.Token)
			}
			return nil
		}); err != nil || len(tokens) != 1 {
			t.Fatalf("label page selection = %v, %v", tokens, err)
		}
		if err := read.CountLabelPage(ctx, tokens, true); err != nil {
			t.Fatal(err)
		}
		label, err := read.Load(ctx, tokens[0])
		if err != nil {
			t.Fatal(err)
		}
		defer label.Close()
		if label.Label.IssueCount != 1 {
			t.Fatalf("duplicate link counted %d times", label.Label.IssueCount)
		}
	}
	used := directoryIndexBytes.Load()
	if fill := directoryIndexLimit - used; fill > 0 && reserveMetadataLogicalBytes(&directoryIndexBytes, fill, directoryIndexLimit) {
		func() {
			defer directoryIndexBytes.Add(-fill)
			readCount()
			if directoryIndexBytes.Load() != directoryIndexLimit {
				t.Fatal("full cache retained additional index work")
			}
		}()
	} else {
		t.Fatal("could not reserve the directory index budget for the pressure case")
	}
	readCount()
	built := directoryIndexBytes.Load()
	if built <= used {
		t.Fatal("cold read did not build a directory index")
	}
	readCount()
	if directoryIndexBytes.Load() != built || view.MetadataWorkUsedForTesting() != 0 {
		t.Fatal("warm read retained additional index or request work")
	}
}
