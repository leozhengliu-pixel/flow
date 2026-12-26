package store

import (
	"context"
	"path/filepath"
	"slices"
	"sort"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// TestSearchCandidateVisibilityMatchesPerHitFilter compares the new candidate
// selection (visibility pushed into the full-text selection) with
// SearchIssueIDs, which still applies the per-hit visibility predicate.
func TestSearchCandidateVisibilityMatchesPerHitFilter(t *testing.T) {
	ctx := context.Background()
	repository, workspace := searchVisibilityWorkspace(t)
	key := workspace.Workspace.URLKey
	visibility := &IssueRecordAccess{
		UserID:          workspace.Viewer.ID,
		WorkspaceID:     workspace.Workspace.ID,
		VisibleTeamIDs:  []string{"team_search_public"},
		ArchivedTeamIDs: []string{"team_search_archived"},
	}
	for _, test := range []struct {
		name   string
		access *IssueRecordAccess
		want   []string
	}{
		{"member", visibility, []string{"search_public", "search_shared", "search_shared_child"}},
		{"admin", &IssueRecordAccess{Admin: true, ArchivedTeamIDs: []string{"team_search_archived"}}, []string{"search_private", "search_private_hidden", "search_public", "search_shared", "search_shared_child"}},
	} {
		query := IssueRecordQuery{Workspace: key, Access: test.access, Archived: "false"}
		got := []string{}
		err := repository.SearchIssueCandidateTerms(ctx, query, []string{"Needle"}, nil, 100, func(issue domain.Issue) error {
			got = append(got, issue.ID)
			return nil
		})
		if err != nil {
			t.Fatalf("%s: candidates: %v", test.name, err)
		}
		want, _, err := repository.SearchIssueIDs(ctx, query, "Needle", 5000)
		if err != nil {
			t.Fatalf("%s: search ids: %v", test.name, err)
		}
		sort.Strings(got)
		sort.Strings(want)
		if len(got) != len(want) {
			t.Fatalf("%s: candidates %v != per-hit filter %v", test.name, got, want)
		}
		for i := range got {
			if got[i] != want[i] {
				t.Fatalf("%s: candidates %v != per-hit filter %v", test.name, got, want)
			}
		}
		for _, id := range test.want {
			if !containsString(got, id) {
				t.Fatalf("%s: missing %s in %v", test.name, id, got)
			}
		}
	}
}

func TestMetadataSearchBatchesReferenceVisibility(t *testing.T) {
	repo, policy := searchVisibilityWorkspace(t)
	ctx := t.Context()
	workspace := policy.Workspace.URLKey
	public, private := policy.Teams[0].ID, policy.Teams[1].ID
	policy.ViewerRole = "member"
	const term = "batchscope"
	put := func(field, id string, item any) {
		t.Helper()
		insertSearchMetadata(t, repo, workspace, field, id, item)
	}
	for _, item := range []struct{ id, team string }{{"public", public}, {"private", private}} {
		put("projects", item.id, domain.Project{ID: item.id, TeamIDs: []string{item.team}})
		put("releasePipelines", item.id, domain.ReleasePipeline{ID: item.id, TeamIDs: []string{item.team}})
		put("savedViews", item.id, domain.SavedView{ID: item.id, Name: term, ProjectID: item.id})
	}
	put("savedViews", "personal", domain.SavedView{ID: "personal", Name: term, ProjectID: "public", Scope: "personal", OwnerID: "someone-else"})
	put("initiatives", "mixed", domain.Initiative{ID: "mixed", Name: term, ProjectIDs: []string{"private", "public"}})
	put("initiatives", "private", domain.Initiative{ID: "private", Name: term, LeadTeamID: private, ProjectIDs: []string{"public"}})
	for _, item := range []domain.Release{
		{ID: "direct", PipelineID: "public", ProjectIDs: []string{"public"}, IssueIDs: []string{"search_public"}},
		{ID: "shared", PipelineID: "public", ProjectIDs: []string{"public"}, IssueIDs: []string{"search_shared_child"}},
		{ID: "hidden-issue", PipelineID: "public", IssueIDs: []string{"search_private_hidden"}},
		{ID: "hidden-pipeline", PipelineID: "private", IssueIDs: []string{"search_public"}},
		{ID: "missing-pipeline", PipelineID: "missing"},
		{ID: "hidden-project", PipelineID: "public", ProjectIDs: []string{"public", "private"}},
		{ID: "duplicate-project", PipelineID: "public", ProjectIDs: []string{"public", "public"}},
		{ID: "duplicate-issue", PipelineID: "public", IssueIDs: []string{"search_public", "search_public"}},
	} {
		item.Name = term
		put("releases", item.ID, item)
	}
	q := SearchMetadataQuery{Scope: IssueRecordQuery{Workspace: workspace, Access: &IssueRecordAccess{
		UserID: policy.Viewer.ID, WorkspaceID: policy.Workspace.ID, VisibleTeamIDs: []string{public},
	}}, Types: map[string]bool{"initiative": true, "release": true, "view": true}, Terms: []string{term}}
	for _, tc := range []struct {
		teams, want []string
	}{{nil, []string{"direct", "shared"}}, {[]string{public}, []string{"direct"}}} {
		q.Scope.AllowedTeamIDs = tc.teams
		got, err := repo.SearchMetadata(ctx, policy, q)
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, item := range got.Releases {
			ids = append(ids, item.ID)
		}
		if !slices.Equal(ids, tc.want) || len(got.Initiatives) != 1 || got.Initiatives[0].ID != "mixed" || len(got.SavedViews) != 1 || got.SavedViews[0].ID != "public" {
			t.Fatalf("batched reference scope returned releases %v, %d initiatives and %d views", ids, len(got.Initiatives), len(got.SavedViews))
		}
	}
	// A guest sees themselves and people in their visible team, without
	// letting the hidden matches consume the page limit.
	put("users", policy.Viewer.ID, domain.User{ID: policy.Viewer.ID, Name: term})
	put("users", "0-hidden-user", domain.User{ID: "0-hidden-user", Name: term})
	put("users", "search-guest", domain.User{ID: "search-guest", Name: term})
	if _, err := repo.db.ExecContext(ctx, `INSERT INTO team_memberships(workspace_id,team_id,user_id,joined_at) VALUES(?,?,?,'') ON CONFLICT DO NOTHING`, policy.Workspace.ID, public, policy.Viewer.ID); err != nil {
		t.Fatal(err)
	}
	wantMember := policy.Viewer.ID
	policy.Viewer, policy.ViewerRole = domain.User{ID: "search-guest"}, "guest"
	q.Types, q.Scope.Access.UserID = map[string]bool{"member": true}, policy.Viewer.ID
	q.Limit = 2
	got, err := repo.SearchMetadata(ctx, policy, q)
	if err != nil || len(got.Users) != 2 || !slices.ContainsFunc(got.Users, func(item domain.User) bool { return item.ID == wantMember }) ||
		!slices.ContainsFunc(got.Users, func(item domain.User) bool { return item.ID == policy.Viewer.ID }) {
		t.Fatalf("batched guest member scope returned %d users, err=%v", len(got.Users), err)
	}
}

func TestMetadataSearchReleaseAfterProjectDeletion(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, workspace := t.Context(), f.data.Workspace.URLKey
	public := f.data.Teams[0].ID
	const term = "KestrelRelease"
	for _, item := range []struct{ id, team string }{{"kept", public}, {"removed", public}, {"private", "other"}} {
		putSearchFixture(t, f, "projects", item.id, domain.Project{ID: item.id, TeamIDs: []string{item.team}})
	}
	putSearchFixture(t, f, "releasePipelines", "pipeline", domain.ReleasePipeline{ID: "pipeline", TeamIDs: []string{public}})
	for _, item := range []domain.Release{
		{ID: "linked", PipelineID: "pipeline", ProjectIDs: []string{"removed", "kept"}},
		{ID: "sole", ProjectIDs: []string{"removed"}},
		{ID: "hidden", PipelineID: "pipeline", ProjectIDs: []string{"removed", "private"}},
		{ID: "duplicate", ProjectIDs: []string{"removed", "kept", "kept"}},
		{ID: "missing-pipeline", PipelineID: "missing", ProjectIDs: []string{"removed"}},
		{ID: "missing-issue", IssueIDs: []string{"missing"}, ProjectIDs: []string{"removed"}},
	} {
		item.Name = term
		putSearchFixture(t, f, "releases", item.ID, item)
	}
	q := SearchMetadataQuery{Scope: IssueRecordQuery{Workspace: workspace, Access: &IssueRecordAccess{
		UserID: f.data.Viewer.ID, WorkspaceID: f.data.Workspace.ID, VisibleTeamIDs: []string{public},
	}}, Types: map[string]bool{"release": true}, Terms: []string{term}}
	check := func(want map[string][]string) {
		t.Helper()
		got, err := f.SearchMetadata(ctx, f.data, q)
		if err != nil {
			t.Fatal(err)
		}
		if len(got.Releases) != len(want) {
			t.Fatalf("got %d releases, want %d", len(got.Releases), len(want))
		}
		for _, item := range got.Releases {
			if ids, ok := want[item.ID]; !ok || !slices.Equal(item.ProjectIDs, ids) {
				t.Fatalf("unexpected release %q with projects %v", item.ID, item.ProjectIDs)
			}
		}
	}
	linked := map[string][]string{"linked": {"removed", "kept"}, "sole": {"removed"}}
	check(linked)
	tx, err := f.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := deleteMetadataRecordRow(ctx, tx, workspace, metadataRecordKey{"projects", "removed"}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	check(map[string][]string{"linked": {"kept"}, "sole": {}})
	putSearchFixture(t, f, "projects", "removed", domain.Project{ID: "removed", TeamIDs: []string{"other"}})
	check(nil)
	q.Scope.Access.VisibleTeamIDs = []string{public, "other"}
	q.Scope.AllowedTeamIDs = []string{public}
	check(nil)
	putSearchFixture(t, f, "projects", "removed", domain.Project{ID: "removed", TeamIDs: []string{public}})
	check(linked)
}

func TestSearchReferenceIDsUseColumnCollation(t *testing.T) {
	repo, _ := searchVisibilityWorkspace(t)
	ctx := t.Context()
	// Exercise the SQL used for MySQL's collation-sensitive ID lookup with
	// a case-insensitive SQLite column.
	if _, err := repo.db.ExecContext(ctx, "CREATE TABLE test_search_refs (id TEXT COLLATE NOCASE PRIMARY KEY, visible INTEGER)"); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.db.ExecContext(ctx, "INSERT INTO test_search_refs VALUES ('visible',1),('hidden',0)"); err != nil {
		t.Fatal(err)
	}
	matches, err := repo.matchMySQLSearchIDs(ctx, "", "SELECT DISTINCT id FROM test_search_refs WHERE visible=?", []any{1}, []string{"VISIBLE", "visible", "HIDDEN"})
	if err != nil || len(matches) != 2 || !searchAllReferencesVisible([]string{"VISIBLE"}, matches) || searchAllReferencesVisible([]string{"VISIBLE", "visible"}, matches) {
		t.Fatalf("collated reference matching lost visibility or distinctness: %v", err)
	}
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func searchVisibilityWorkspace(t *testing.T) (*SQLiteStore, domain.Bootstrap) {
	t.Helper()
	repository, err := OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { repository.Close() })
	now := time.Now().UTC()
	created, err := repository.CreateWorkspaceWith(context.Background(), "Search visibility", "search-visibility", "us", func(data *domain.Bootstrap) error {
		data.Teams = []domain.Team{
			{ID: "team_search_public", Name: "Public", Key: "SPU", Color: "#5E6AD2", CreatedAt: &now},
			{ID: "team_search_private", Name: "Private", Key: "SPR", Color: "#5E6AD2", Private: true, CreatedAt: &now},
			{ID: "team_search_archived", Name: "Archived", Key: "SAR", Color: "#5E6AD2", ArchivedAt: &now, CreatedAt: &now},
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	key := created.Workspace.URLKey
	viewer := created.Viewer
	issues := []domain.Issue{
		{ID: "search_public", Identifier: "SPU-1", Title: "Needle public", Team: created.Teams[0], State: created.States[0], Creator: viewer, CreatedAt: now, UpdatedAt: now},
		{ID: "search_private", Identifier: "SPR-1", Title: "Needle private", Team: created.Teams[1], State: created.States[0], Creator: viewer, CreatedAt: now, UpdatedAt: now},
		{ID: "search_private_hidden", Identifier: "SPR-2", Title: "Needle hidden", Team: created.Teams[1], State: created.States[0], Creator: viewer, CreatedAt: now, UpdatedAt: now},
		{ID: "search_shared", Identifier: "SPR-3", Title: "Needle shared", Team: created.Teams[1], State: created.States[0], Creator: viewer, CreatedAt: now, UpdatedAt: now,
			Permissions: []domain.IssuePermission{{ID: "perm_search_shared", IssueID: "search_shared", SubjectType: "user", SubjectID: viewer.ID, Role: "viewer"}}},
		{ID: "search_archived_team", Identifier: "SAR-1", Title: "Needle archived team", Team: created.Teams[2], State: created.States[0], Creator: viewer, CreatedAt: now, UpdatedAt: now},
	}
	child := domain.Issue{ID: "search_shared_child", Identifier: "SPR-4", Title: "Needle shared child", Team: created.Teams[1], State: created.States[0], Creator: viewer, CreatedAt: now, UpdatedAt: now}
	parent := "search_shared"
	child.ParentID = &parent
	issues = append(issues, child)
	if err := repository.ImportIssues(context.Background(), key, issues); err != nil {
		t.Fatal(err)
	}
	return repository, repository.Bootstrap()
}
