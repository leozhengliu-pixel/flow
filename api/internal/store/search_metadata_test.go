package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func insertSearchMetadata(t testing.TB, repo *SQLiteStore, workspace, field, id string, value any) {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = repo.db.ExecContext(context.Background(), `INSERT INTO workspace_metadata_records(workspace_key,field,record_key,collection_order,data) VALUES(?,?,?,0,?) ON CONFLICT(workspace_key,field,record_key) DO UPDATE SET data=excluded.data`, workspace, field, id, raw); err != nil {
		t.Fatal(err)
	}
	if field == "apiKeys" {
		if err = upsertAPIKeyLookup(context.Background(), repo.db, workspace, id, apiKeyLookupHashFromRecord(raw)); err != nil {
			t.Fatal(err)
		}
	}
}

func TestMetadataSearchUsesBoundedIndexedShellsAndTracksDirectWrites(t *testing.T) {
	repo, err := OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "search.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	data := repo.Bootstrap()
	ctx := context.Background()
	policy, access, err := repo.IssueQueryAccess(ctx, data.Workspace.URLKey, data.Viewer.ID)
	if err != nil {
		t.Fatal(err)
	}
	project := domain.Project{ID: "indexed-project", Name: "Unique landing plan", Description: strings.Repeat("padding ", 10000) + " NeedleAtEnd", TeamIDs: []string{data.Teams[0].ID}, DescriptionRevisions: []domain.ProjectDescriptionRevision{{Description: strings.Repeat("revision", 10000)}}}
	insertSearchMetadata(t, repo, data.Workspace.URLKey, "projects", project.ID, project)
	q := SearchMetadataQuery{Scope: IssueRecordQuery{Workspace: data.Workspace.URLKey, Access: &access}, Types: map[string]bool{"project": true}, Terms: []string{"NeedleAtEnd"}, Limit: 10}
	got, err := repo.SearchMetadata(ctx, policy, q)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Projects) != 1 || got.Projects[0].ID != project.ID || len(got.Projects[0].Description) > 2048 || len(got.Projects[0].DescriptionRevisions) > 0 {
		t.Fatalf("not a bounded indexed shell: %+v", got.Projects)
	}
	project.Description = "Replacement searchabletext"
	insertSearchMetadata(t, repo, data.Workspace.URLKey, "projects", project.ID, project)
	got, err = repo.SearchMetadata(ctx, policy, q)
	if err != nil || len(got.Projects) != 0 {
		t.Fatal("old terms survived update", err)
	}
	q.Terms = []string{"searchabletext"}
	got, err = repo.SearchMetadata(ctx, policy, q)
	if err != nil || len(got.Projects) != 1 {
		t.Fatal("new terms missing", err)
	}
	if _, err := repo.db.ExecContext(ctx, `DELETE FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND record_key=?`, q.Scope.Workspace, project.ID); err != nil {
		t.Fatal(err)
	}
	got, err = repo.SearchMetadata(ctx, policy, q)
	if err != nil || len(got.Projects) != 0 {
		t.Fatal("deleted result retained", err)
	}
	var count int
	if err := repo.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM metadata_search_documents WHERE workspace_key=? AND field='projects' AND record_key=?`, q.Scope.Workspace, project.ID).Scan(&count); err != nil || count != 0 {
		t.Fatal("deleted index retained", err)
	}
}

func TestMetadataSearchUpdatesWithoutDatabaseTriggers(t *testing.T) {
	repo, err := OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "search-no-triggers.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	ctx := WithColdWork(context.Background(), "search fixture")
	data := repo.Bootstrap()
	for _, name := range []string{"metadata_records_search_insert", "metadata_records_search_update", "metadata_records_search_delete"} {
		if _, err := repo.db.ExecContext(ctx, `DROP TRIGGER IF EXISTS `+name); err != nil {
			t.Fatal(err)
		}
	}
	created := false
	if err := repo.MutateWorkspace(ctx, data.Workspace.URLKey, "search.test", "project-no-trigger", nil, func(next *domain.Bootstrap) error {
		next.Projects = append(next.Projects, domain.Project{ID: "project-no-trigger", Name: "No trigger searchable name", Summary: "Incremental metadata", TeamIDs: []string{next.Teams[0].ID}})
		created = true
		return nil
	}); err != nil || !created {
		t.Fatalf("mutate=%v created=%v", err, created)
	}
	policy, access, err := repo.IssueQueryAccess(ctx, data.Workspace.URLKey, data.Viewer.ID)
	if err != nil {
		t.Fatal(err)
	}
	result, err := repo.SearchMetadata(ctx, policy, SearchMetadataQuery{Scope: IssueRecordQuery{Workspace: data.Workspace.URLKey, Access: &access}, Types: map[string]bool{"project": true}, Terms: []string{"searchable"}, Limit: 10})
	if err != nil || len(result.Projects) != 1 || result.Projects[0].ID != "project-no-trigger" {
		t.Fatalf("insert was not indexed without trigger: %+v %v", result.Projects, err)
	}
	if err := repo.MutateWorkspace(ctx, data.Workspace.URLKey, "search.test", "project-no-trigger", nil, func(next *domain.Bootstrap) error {
		for i := range next.Projects {
			if next.Projects[i].ID == "project-no-trigger" {
				next.Projects[i].Name = "Renamed searchable record"
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	result, err = repo.SearchMetadata(ctx, policy, SearchMetadataQuery{Scope: IssueRecordQuery{Workspace: data.Workspace.URLKey, Access: &access}, Types: map[string]bool{"project": true}, Terms: []string{"no trigger"}, Limit: 10})
	if err != nil || len(result.Projects) != 0 {
		t.Fatalf("stale search content survived update: %+v %v", result.Projects, err)
	}
	result, err = repo.SearchMetadata(ctx, policy, SearchMetadataQuery{Scope: IssueRecordQuery{Workspace: data.Workspace.URLKey, Access: &access}, Types: map[string]bool{"project": true}, Terms: []string{"renamed"}, Limit: 10})
	if err != nil || len(result.Projects) != 1 {
		t.Fatalf("updated search content missing: %+v %v", result.Projects, err)
	}
	if err := repo.MutateWorkspace(ctx, data.Workspace.URLKey, "search.test", "project-no-trigger", nil, func(next *domain.Bootstrap) error {
		next.Projects = slices.DeleteFunc(next.Projects, func(project domain.Project) bool { return project.ID == "project-no-trigger" })
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	result, err = repo.SearchMetadata(ctx, policy, SearchMetadataQuery{Scope: IssueRecordQuery{Workspace: data.Workspace.URLKey, Access: &access}, Types: map[string]bool{"project": true}, Terms: []string{"renamed"}, Limit: 10})
	if err != nil || len(result.Projects) != 0 {
		t.Fatalf("deleted search content survived: %+v %v", result.Projects, err)
	}
}

func TestMetadataSearchFiltersBeforeLimitAndChecksPrivateScopes(t *testing.T) {
	repo, err := OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "search.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	data := repo.Bootstrap()
	ctx := context.Background()
	policy, _ := repo.IssueAccessMetadata(ctx, data.Workspace.URLKey)
	policy.Viewer = data.Viewer
	policy.ViewerRole = "member"
	access := IssueRecordAccess{UserID: data.Viewer.ID, WorkspaceID: data.Workspace.ID, VisibleTeamIDs: []string{data.Teams[0].ID}}
	for i := 0; i < 80; i++ {
		project := domain.Project{ID: fmt.Sprintf("candidate-%03d", i), Name: "Search candidate", Status: domain.ProjectStatus{Type: "started"}, TeamIDs: []string{"hidden"}, UpdatedAt: time.Now().UTC()}
		if i == 79 {
			project.TeamIDs = []string{data.Teams[0].ID}
			project.Lead = &data.Viewer
		}
		insertSearchMetadata(t, repo, data.Workspace.URLKey, "projects", project.ID, project)
	}
	q := SearchMetadataQuery{Scope: IssueRecordQuery{Workspace: data.Workspace.URLKey, Access: &access, Filter: IssueFilter{And: []IssueFilter{{Field: "statusType", Values: []string{"started"}}, {Field: "assigneeId", Values: []string{data.Viewer.ID}}}}}, Types: map[string]bool{"project": true}, Terms: []string{"candidate"}, Limit: 1}
	got, err := repo.SearchMetadata(ctx, policy, q)
	if err != nil || len(got.Projects) != 1 || got.Projects[0].ID != "candidate-079" {
		t.Fatalf("filters applied after candidate cap: %+v %v", got.Projects, err)
	}
	q.Scope.Filter = IssueFilter{}
	got, err = repo.SearchMetadata(ctx, policy, q)
	if err != nil || len(got.Projects) != 1 || got.Projects[0].ID != "candidate-079" {
		t.Fatal("hidden projects consumed result limit or leaked", err)
	}
	q.Terms = nil
	q.Recent = nil
	got, err = repo.SearchMetadata(ctx, policy, q)
	if err != nil || len(got.Projects) != 0 {
		t.Fatal("empty search scanned candidate catalog", err)
	}
	q.Terms = []string{" ", ""}
	got, err = repo.SearchMetadata(ctx, policy, q)
	if err != nil || len(got.Projects) != 0 {
		t.Fatal("whitespace search scanned candidate catalog", err)
	}
	q.Recent = []domain.RecentResource{{ResourceType: "project", ResourceID: "candidate-000"}, {ResourceType: "project", ResourceID: "candidate-079"}}
	got, err = repo.SearchMetadata(ctx, policy, q)
	if err != nil || len(got.Projects) != 1 {
		t.Fatal("recents bypassed permission", err)
	}
}

func TestCappedSearchHitINNestsLimitOffINOperand(t *testing.T) {
	got := cappedSearchHitIN("i.id", "issue_id", "SELECT issue_id FROM search_hits LIMIT ?")
	want := "i.id IN (SELECT issue_id FROM (SELECT issue_id FROM search_hits LIMIT ?) capped_hits)"
	if got != want {
		t.Fatalf("cappedSearchHitIN=%q want %q", got, want)
	}
}

func TestEmptyIssueSearchDoesNotScanOrFailOnCorruptRows(t *testing.T) {
	repo, err := OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "search.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	data := repo.Bootstrap()
	ctx := context.Background()
	hit := data.Issues[0]
	hit.ID = "flow-valid"
	hit.Identifier = "FLOW-1"
	hit.Title = "Flow valid"
	poison := hit
	poison.ID = "flow-poison"
	poison.Identifier = "FLOW-2"
	poison.Title = "Flow poison"
	if err := repo.ImportIssues(ctx, data.Workspace.URLKey, []domain.Issue{hit, poison}); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.db.ExecContext(ctx, `UPDATE issue_records SET data='invalid-json',list_data='invalid-json' WHERE workspace_key=? AND id=?`, data.Workspace.URLKey, poison.ID); err != nil {
		t.Fatal(err)
	}
	q := IssueRecordQuery{Workspace: data.Workspace.URLKey, Archived: "all"}
	if err := repo.SearchIssueCandidateTerms(ctx, q, nil, nil, 100, func(domain.Issue) error {
		t.Fatal("blank terms scanned issue catalog")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := repo.SearchIssueCandidates(ctx, q, "   ", nil, 100, func(domain.Issue) error {
		t.Fatal("whitespace terms scanned issue catalog")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	seen := []string{}
	if err := repo.SearchIssueCandidates(ctx, q, "Flow", nil, 100, func(issue domain.Issue) error {
		seen = append(seen, issue.ID)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(seen) != 1 || seen[0] != hit.ID {
		t.Fatalf("Flow search re-read or included corrupt rows: %v", seen)
	}
}

func TestIssueSearchUnionDeduplicatesAndKeepsIndexedFilters(t *testing.T) {
	repo, err := OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "search.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	data := repo.Bootstrap()
	ctx := context.Background()
	one := data.Issues[0]
	one.ID = "candidate-one"
	one.Identifier = "CAND-1"
	one.Title = "Union alpha beta"
	one.Description = strings.Repeat("description", 10000)
	one.Priority = 1
	two := one
	two.ID = "candidate-two"
	two.Identifier = "CAND-2"
	two.Priority = 2
	if err := repo.ImportIssues(ctx, data.Workspace.URLKey, []domain.Issue{one, two}); err != nil {
		t.Fatal(err)
	}
	q := IssueRecordQuery{Workspace: data.Workspace.URLKey, Filter: IssueFilter{Field: "priority", Values: []string{"1"}}, Archived: "all"}
	seen := []domain.Issue{}
	err = repo.SearchIssueCandidateTerms(ctx, q, []string{"alpha", "beta"}, nil, 1, func(issue domain.Issue) error { seen = append(seen, issue); return nil })
	if err != nil || len(seen) != 1 || seen[0].ID != one.ID || seen[0].Description != "" || !seen[0].IsSummary {
		t.Fatalf("bad bounded union: %+v %v", seen, err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if err := repo.SearchIssueCandidateTerms(cancelled, q, []string{"alpha"}, nil, 1, func(domain.Issue) error { t.Fatal("canceled query produced result"); return nil }); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation not propagated: %v", err)
	}
}

func TestMetadataSearchHonorsDocumentACLBeforeReturningTitles(t *testing.T) {
	repo, err := OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "search.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	ctx := context.Background()
	data := repo.Bootstrap()
	policy, _ := repo.IssueAccessMetadata(ctx, data.Workspace.URLKey)
	policy.Viewer = data.Viewer
	policy.ViewerRole = "member"
	access := IssueRecordAccess{UserID: data.Viewer.ID, WorkspaceID: data.Workspace.ID, VisibleTeamIDs: []string{data.Teams[0].ID}}
	for _, document := range []domain.Document{
		{ID: "denied-unscoped", Title: "ACLneedle denied", Permissions: []domain.DocumentPermission{{SubjectType: "user", SubjectID: "other", Role: "owner"}}},
		{ID: "denied-team", Title: "ACLneedle team denied", TeamIDs: []string{data.Teams[0].ID}, Permissions: []domain.DocumentPermission{{SubjectType: "user", SubjectID: "other", Role: "viewer"}}},
		{ID: "shared-private", Title: "ACLneedle shared", TeamIDs: []string{"private"}, Permissions: []domain.DocumentPermission{{SubjectType: "user", SubjectID: data.Viewer.ID, Role: "viewer"}}},
		{ID: "unscoped", Title: "ACLneedle public"},
	} {
		insertSearchMetadata(t, repo, data.Workspace.URLKey, "documents", document.ID, document)
	}
	q := SearchMetadataQuery{Scope: IssueRecordQuery{Workspace: data.Workspace.URLKey, Access: &access}, Types: map[string]bool{"document": true}, Terms: []string{"ACLneedle"}, Limit: 100}
	result, err := repo.SearchMetadata(ctx, policy, q)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Documents) != 2 {
		t.Fatalf("document ACL bypass: %+v", result.Documents)
	}
	for _, document := range result.Documents {
		if strings.HasPrefix(document.ID, "denied") {
			t.Fatal("private title leaked")
		}
	}
	q.Scope.AllowedTeamIDs = []string{data.Teams[0].ID}
	result, err = repo.SearchMetadata(ctx, policy, q)
	if err != nil || len(result.Documents) != 1 || result.Documents[0].ID != "unscoped" {
		t.Fatalf("API key narrowed team scope not enforced: %+v %v", result.Documents, err)
	}
}

func TestMetadataSearchProjectionDifferential(t *testing.T) {
	legacy := openPreparationDatabase(t, preparationDatabase(t))
	defer legacy.Close()
	ctx := t.Context()
	const workspace, private = "search-differential", "search-private"
	data, err := legacy.CreateWorkspace(ctx, "Search projection", workspace, "us")
	if err != nil {
		t.Fatal(err)
	}
	public := data.Teams[0].ID
	data.Teams = append(data.Teams, domain.Team{ID: private, Private: true})
	stamp := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	for i := range 206 {
		id := fmt.Sprintf("project-%03d", i)
		team := public
		if i < 70 {
			team = private
		}
		item := domain.Project{ID: id, SlugID: id + "-slug", Name: []string{"A zephyr", "a zephyr", "É zephyr"}[i%3],
			TeamIDs: []string{team}, Status: domain.ProjectStatus{Type: "started"}, Lead: &data.Viewer, UpdatedAt: stamp, CreatedAt: stamp.Add(time.Duration(i%5) * time.Second)}
		if i%5 == 0 {
			item.TeamIDs = nil
		}
		if i%7 == 0 {
			item.ArchivedAt = &stamp
		}
		insertSearchMetadata(t, legacy, workspace, "projects", id, item)
	}
	// Explicit and inherited grants are checked independently of direct teams.
	large := strings.Repeat("界", 16384)
	for _, item := range []domain.Document{
		{ID: "public", TeamIDs: []string{public}, Content: large},
		{ID: "private", TeamIDs: []string{private}},
		{ID: "inherited", InheritedTeamIDs: []string{private}},
		{ID: "teamless"},
		{ID: "shared", TeamIDs: []string{private}, Permissions: []domain.DocumentPermission{{SubjectType: "user", SubjectID: "reader", Role: "viewer"}}},
		{ID: "restricted", TeamIDs: []string{public}, Permissions: []domain.DocumentPermission{{SubjectType: "user", SubjectID: "other", Role: "viewer"}}},
		{ID: "archived", TeamIDs: []string{public}, ArchivedAt: &stamp},
		{ID: "deleted", TeamIDs: []string{public}},
	} {
		item.Title, item.CreatedAt, item.UpdatedAt = "zephyr "+item.ID, stamp, stamp
		insertSearchMetadata(t, legacy, workspace, "documents", item.ID, item)
	}
	if _, err := legacy.db.ExecContext(ctx, `DELETE FROM workspace_metadata_records WHERE workspace_key=? AND field='documents' AND record_key='deleted'`, workspace); err != nil {
		t.Fatal(err)
	}
	insertSearchMetadata(t, legacy, workspace, "initiatives", "strategy", domain.Initiative{
		ID: "strategy", Name: "Zephyr strategy", LeadTeamID: public, ContributingTeamIDs: []string{public}, Owner: &data.Viewer, Creator: data.Viewer,
	})
	insertSearchMetadata(t, legacy, workspace, "users", "guest", domain.User{ID: "guest", Name: "Zephyr guest", Active: true})
	insertSearchMetadata(t, legacy, workspace, "customers", "customer", domain.Customer{
		ID: "customer", Name: "Zephyr customer", Domains: []string{"example.test"}, OwnerID: data.Viewer.ID,
	})
	insertSearchMetadata(t, legacy, workspace, "releases", "release", domain.Release{
		ID: "release", Name: "Zephyr release", Version: "1.2.3", Creator: data.Viewer, ProjectIDs: []string{}, IssueIDs: []string{},
	})
	insertSearchMetadata(t, legacy, workspace, "savedViews", "personal", domain.SavedView{
		ID: "personal", Name: "Zephyr personal view", Scope: "personal", OwnerID: data.Viewer.ID,
	})
	insertSearchMetadata(t, legacy, workspace, "savedViews", "team", domain.SavedView{
		ID: "team", Name: "Zephyr team view", Scope: "team", TeamID: public,
	})
	report, err := legacy.metadataCatalogPass(ctx, catalogRevisit)
	if err != nil || len(report.Skipped) != 0 {
		t.Fatalf("catalog preparation: %v, skipped: %v", err, report.Skipped)
	}
	bounded, err := legacy.BoundedMetadataViewForTesting(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if legacy.dialect != "mysql" {
		fields := []string{"projects", "documents"}
		hits, err := bounded.metadataSearchHits(ctx, workspace, "zephyr", fields, 4096)
		if err != nil || len(hits["projects"]) != 206 || len(hits["documents"]) != 7 {
			t.Fatalf("batched trigram hits: %d projects, %d documents: %v", len(hits["projects"]), len(hits["documents"]), err)
		}
		if hits, err := bounded.metadataSearchHits(ctx, workspace, "zephyr", fields, 64); err != nil || hits != nil {
			t.Fatalf("over-limit trigram lookup retained a partial hit set: %v", err)
		}
	}
	// Keep membership and key restrictions separate, including a selected
	// empty key scope and a case variant of the stored team ID.
	for _, principal := range []struct {
		name, role, id string
		admin          bool
		keyTeams       []string
		wantDocuments  []string
	}{
		{"owner", "owner", data.Viewer.ID, true, nil, []string{"inherited", "private", "public", "restricted", "shared", "teamless"}},
		{"member", "member", "reader", false, nil, []string{"public", "shared", "teamless"}},
		{"guest", "guest", "guest", false, nil, []string{"public", "teamless"}},
		{"restricted-key", "member", "reader", false, []string{public}, []string{"public", "teamless"}},
		{"empty-key", "member", "reader", false, []string{}, []string{"teamless"}},
		{"case-variant-key", "member", "reader", false, []string{strings.ToUpper(public)}, []string{"teamless"}},
	} {
		t.Run(principal.name, func(t *testing.T) {
			policy := data
			policy.Viewer, policy.ViewerRole = domain.User{ID: principal.id}, principal.role
			policy.TeamMembers = []domain.TeamMember{{TeamID: public, UserID: principal.id}}
			q := SearchMetadataQuery{
				Scope: IssueRecordQuery{Workspace: workspace, AllowedTeamIDs: principal.keyTeams, Access: &IssueRecordAccess{Admin: principal.admin, WorkspaceAdmin: principal.admin, VisibleTeamIDs: []string{public}}},
				Types: map[string]bool{"project": true, "document": true, "initiative": true, "member": true, "customer": true, "release": true, "view": true},
				Terms: []string{"zephyr"}, Limit: 120, SkipSharedCache: true,
			}
			for _, sort := range []string{"updatedAt", "createdAt", "title"} {
				q.Scope.Sort = sort
				want, err := legacy.SearchMetadata(ctx, policy, q)
				if err != nil {
					t.Fatal(err)
				}
				var ids []string
				for _, item := range want.Documents {
					ids = append(ids, item.ID)
					if item.ID == "public" && item.Content != strings.Repeat("界", 2048) {
						t.Fatal("document shell content changed")
					}
				}
				slices.Sort(ids)
				if !slices.Equal(ids, principal.wantDocuments) {
					t.Fatalf("document scope = %v, want %v", ids, principal.wantDocuments)
				}
				if (principal.name == "member" || principal.name == "restricted-key") && len(want.Projects) <= 64 {
					t.Fatalf("fixture did not cross the page boundary: %d projects", len(want.Projects))
				}
				if principal.admin && (len(want.Initiatives) != 1 || len(want.Users) != 1 || len(want.Customers) != 1 || len(want.Releases) != 1 || len(want.SavedViews) != 2) {
					t.Fatal("fixture did not exercise all metadata search kinds")
				}
				got, err := bounded.SearchMetadata(ctx, policy, q)
				assertSearchMetadataEqual(t, sort, got, want, err)
			}
			q.Scope.Archived = "all"
			q.Scope.Direction = "asc"
			q.Scope.Sort = "createdAt"
			q.Scope.Filter = IssueFilter{And: []IssueFilter{{Field: "team", Values: []string{public}}, {Field: "createdAt", Operator: "gte", Values: []string{stamp.Format(time.RFC3339)}}}}
			want, err := legacy.SearchMetadata(ctx, policy, q)
			if err != nil {
				t.Fatal(err)
			}
			got, err := bounded.SearchMetadata(ctx, policy, q)
			assertSearchMetadataEqual(t, "archived/filtered", got, want, err)
			q.Terms = []string{"nonexistent", "zephyr"}
			got, err = bounded.SearchMetadata(ctx, policy, q)
			assertSearchMetadataEqual(t, "multi-term", got, want, err)
			if principal.admin {
				q.Scope.Filter = IssueFilter{}
				q.Terms = []string{"zephyr"}
				q.Limit = 300
				want, err := legacy.SearchMetadata(ctx, policy, q)
				if err != nil || len(want.Projects) != 206 {
					t.Fatalf("large page fixture: got %d projects, want 206: %v", len(want.Projects), err)
				}
				var catalogPages int
				observed := WithSQLStatementObserver(ctx, func(statement string) {
					if strings.Contains(statement, "FROM metadata_catalog) matching_records") {
						catalogPages++
					}
				})
				got, err := bounded.SearchMetadata(observed, policy, q)
				assertSearchMetadataEqual(t, "large paginated", got, want, err)
				if catalogPages < 3 {
					t.Fatalf("catalog path read %d pages, want at least two project pages and one document page", catalogPages)
				}
				if _, err := legacy.db.ExecContext(ctx, `UPDATE metadata_catalog_collections SET phase=1 WHERE workspace_key=? AND field='projects'`, workspace); err != nil {
					t.Fatal(err)
				}
				catalogPages = 0
				got, err = bounded.SearchMetadata(observed, policy, q)
				assertSearchMetadataEqual(t, "incomplete catalog", got, want, err)
				if catalogPages != 1 {
					t.Fatalf("catalog path read %d pages, want only the document page", catalogPages)
				}
				if _, err := legacy.db.ExecContext(ctx, `UPDATE metadata_catalog_collections SET phase=2 WHERE workspace_key=? AND field='projects'`, workspace); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func assertSearchMetadataEqual(t *testing.T, name string, got, want domain.Bootstrap, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s search: %v", name, err)
	}
	if reflect.DeepEqual(got, want) {
		return
	}
	actual, expected := reflect.ValueOf(got), reflect.ValueOf(want)
	for i := range actual.NumField() {
		a, b := actual.Field(i), expected.Field(i)
		if reflect.DeepEqual(a.Interface(), b.Interface()) {
			continue
		}
		field := actual.Type().Field(i).Name
		if a.Kind() == reflect.Slice && a.Type().Elem().Kind() == reflect.Struct {
			for j := range min(a.Len(), b.Len()) {
				left, right := a.Index(j), b.Index(j)
				for k := range left.NumField() {
					if !reflect.DeepEqual(left.Field(k).Interface(), right.Field(k).Interface()) {
						t.Fatalf("%s search %s[%d].%s differs: got %.120v (ID %v), want %.120v (ID %v); lengths %d/%d", name, field, j, left.Type().Field(k).Name, left.Field(k), left.FieldByName("ID"), right.Field(k), right.FieldByName("ID"), a.Len(), b.Len())
					}
				}
			}
			t.Fatalf("%s search %s differs: lengths %d/%d", name, field, a.Len(), b.Len())
		}
		t.Fatalf("%s search %s differs", name, field)
	}
}

func TestMetadataSearchNegativeFiltersDoNotMatchUnrelatedTypesOrMissingDates(t *testing.T) {
	repo, err := OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "search.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	ctx := context.Background()
	data := repo.Bootstrap()
	policy, access, err := repo.IssueQueryAccess(ctx, data.Workspace.URLKey, data.Viewer.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, project := range []domain.Project{
		{ID: "negative-unassigned", Name: "Negativeneedle unassigned", TeamIDs: []string{data.Teams[0].ID}},
		{ID: "negative-assigned", Name: "Negativeneedle assigned", TeamIDs: []string{data.Teams[0].ID}, Lead: &data.Viewer, CreatedAt: time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)},
	} {
		insertSearchMetadata(t, repo, data.Workspace.URLKey, "projects", project.ID, project)
	}
	insertSearchMetadata(t, repo, data.Workspace.URLKey, "documents", "negative-document", domain.Document{ID: "negative-document", Title: "Negativeneedle document"})
	insertSearchMetadata(t, repo, data.Workspace.URLKey, "users", "negative-person", domain.User{ID: "negative-person", DisplayName: "Negativeneedle person", Active: true})
	q := SearchMetadataQuery{Scope: IssueRecordQuery{Workspace: data.Workspace.URLKey, Access: &access}, Types: map[string]bool{"project": true, "document": true, "member": true}, Terms: []string{"Negativeneedle"}, Limit: 100}
	for _, filter := range []IssueFilter{{Field: "assigneeId", Operator: "isNot", Values: []string{"none"}}, {Field: "createdAt", Operator: "before", Values: []string{"2026-01-01"}}} {
		q.Scope.Filter = filter
		result, err := repo.SearchMetadata(ctx, policy, q)
		if err != nil || len(result.Projects) != 1 || result.Projects[0].ID != "negative-assigned" || len(result.Documents) != 0 || len(result.Users) != 0 {
			t.Fatalf("unknown field/missing date consumed negative filter: projects=%+v documents=%+v users=%+v err=%v", result.Projects, result.Documents, result.Users, err)
		}
	}
	q.Scope.Filter = IssueFilter{Field: "assigneeId", Operator: "isNot", Values: []string{data.Viewer.ID}}
	result, err := repo.SearchMetadata(ctx, policy, q)
	if err != nil || len(result.Projects) != 1 || result.Projects[0].ID != "negative-unassigned" {
		t.Fatal("negative assignee should include an unassigned project", err)
	}
	q.Scope.Filter = IssueFilter{Field: "title", Operator: "isNot", Values: []string{"Negativeneedle document"}}
	result, err = repo.SearchMetadata(ctx, policy, q)
	if err != nil || len(result.Documents) != 0 {
		t.Fatal("negative document title checked the project name column", err)
	}
}

func BenchmarkIndexedMetadataSearchLargeCatalog(b *testing.B) {
	repo, err := OpenSQLiteTestFixture(filepath.Join(b.TempDir(), "search.db"))
	if err != nil {
		b.Fatal(err)
	}
	defer repo.Close()
	data := repo.Bootstrap()
	ctx := context.Background()
	for i := 0; i < 10000; i++ {
		name := fmt.Sprintf("Routine project %d", i)
		if i == 9999 {
			name = "Distinctive needle project"
		}
		insertSearchMetadata(b, repo, data.Workspace.URLKey, "projects", fmt.Sprintf("benchmark-%d", i), domain.Project{Name: name, ID: fmt.Sprintf("benchmark-%d", i), Description: strings.Repeat("body ", 100), TeamIDs: []string{data.Teams[0].ID}})
	}
	policy, access, err := repo.IssueQueryAccess(ctx, data.Workspace.URLKey, data.Viewer.ID)
	if err != nil {
		b.Fatal(err)
	}
	for _, term := range []string{"", "Distinctive needle"} {
		b.Run(fmt.Sprintf("query-%q", term), func(b *testing.B) {
			q := SearchMetadataQuery{Scope: IssueRecordQuery{Workspace: data.Workspace.URLKey, Access: &access}, Types: map[string]bool{"project": true}, Limit: 40}
			if term != "" {
				q.Terms = []string{term}
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				_, err := repo.SearchMetadata(ctx, policy, q)
				if err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkMetadataSearchSingleMutation(b *testing.B) {
	repo, err := OpenSQLiteTestFixture(filepath.Join(b.TempDir(), "mutation.db"))
	if err != nil {
		b.Fatal(err)
	}
	defer repo.Close()
	ctx := context.Background()
	data := repo.Bootstrap()
	for _, name := range []string{"metadata_records_search_insert", "metadata_records_search_update"} {
		if _, err := repo.db.ExecContext(ctx, `DROP TRIGGER IF EXISTS `+name); err != nil {
			b.Fatal(err)
		}
	}
	insertSearchMetadata(b, repo, data.Workspace.URLKey, "projects", "mutation-project", domain.Project{ID: "mutation-project", Name: "Initial searchable"})
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		tx, err := repo.db.BeginTx(ctx, nil)
		if err != nil {
			b.Fatal(err)
		}
		raw, _ := json.Marshal(domain.Project{ID: "mutation-project", Name: fmt.Sprintf("Mutation searchable %d", i)})
		if _, err = tx.ExecContext(ctx, `UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field='projects' AND record_key=?`, raw, data.Workspace.URLKey, "mutation-project"); err == nil {
			err = syncMetadataSearchDocument(ctx, tx, data.Workspace.URLKey, "projects", "mutation-project", raw)
		}
		if err != nil {
			_ = tx.Rollback()
			b.Fatal(err)
		}
		if err = tx.Commit(); err != nil {
			b.Fatal(err)
		}
	}
}

func TestMetadataSearchRepairReconcilesCompletedAndResumesCheckpoint(t *testing.T) {
	repo, err := OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "repair.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	ctx := context.Background()
	data := repo.Bootstrap()
	insertSearchMetadata(t, repo, data.Workspace.URLKey, "projects", "repair-project", domain.Project{ID: "repair-project", Name: "Repairable content"})
	// Simulate a stale row left by a prior completed migration.
	if _, err := repo.db.ExecContext(ctx, `UPDATE metadata_search_documents SET content='old content' WHERE workspace_key=? AND field='projects' AND record_key=?`, data.Workspace.URLKey, "repair-project"); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.db.ExecContext(ctx, `UPDATE metadata_search_migration_checkpoints SET completed=1,last_record_key='repair-project' WHERE workspace_key=? AND field='projects'`, data.Workspace.URLKey); err != nil {
		t.Fatal(err)
	}
	// The completed migration ran under other rules, so it is reconciled again.
	if _, err := repo.db.ExecContext(ctx, `UPDATE metadata_search_index_rules SET rules='previous-rules' WHERE workspace_key=? AND field='projects'`, data.Workspace.URLKey); err != nil {
		t.Fatal(err)
	}
	if err := repo.migrateMetadataSearchIndex(ctx); err != nil {
		t.Fatal(err)
	}
	var content string
	if err := repo.db.QueryRowContext(ctx, `SELECT content FROM metadata_search_documents WHERE workspace_key=? AND field='projects' AND record_key=?`, data.Workspace.URLKey, "repair-project").Scan(&content); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(content, "Repairable content") {
		t.Fatalf("stale index was not repaired: %q", content)
	}
	// A non-zero checkpoint must resume from its key and still reconcile the tail.
	insertSearchMetadata(t, repo, data.Workspace.URLKey, "projects", "repair-tail", domain.Project{ID: "repair-tail", Name: "Tail content"})
	if _, err := repo.db.ExecContext(ctx, `DELETE FROM metadata_search_documents WHERE workspace_key=? AND field='projects' AND record_key=?`, data.Workspace.URLKey, "repair-tail"); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.db.ExecContext(ctx, `UPDATE metadata_search_migration_checkpoints SET completed=0,last_record_key='repair-project' WHERE workspace_key=? AND field='projects'`, data.Workspace.URLKey); err != nil {
		t.Fatal(err)
	}
	if err := repo.migrateMetadataSearchIndex(ctx); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := repo.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM metadata_search_documents WHERE workspace_key=? AND field='projects' AND record_key=?`, data.Workspace.URLKey, "repair-tail").Scan(&count); err != nil || count != 1 {
		t.Fatalf("checkpoint retry did not restore row: %d %v", count, err)
	}
}

// A restart after a completed reconciliation under the same rules must not
// walk the field again (issue #238); records written in between are indexed
// by their own transactions. Changed rules and interrupted runs still repair.
func TestMetadataSearchRestartSkipsCompletedReconciliation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "restart.db")
	repo, err := OpenSQLiteTestFixture(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	workspace := repo.Bootstrap().Workspace.URLKey
	insertSearchMetadata(t, repo, workspace, "projects", "restart-project", domain.Project{ID: "restart-project", Name: "Restart content"})
	checkpoint := func(repo *SQLiteStore) (string, int) {
		t.Helper()
		var last string
		var complete int
		if err := repo.db.QueryRowContext(ctx, `SELECT last_record_key,completed FROM metadata_search_migration_checkpoints WHERE workspace_key=? AND field='projects'`, workspace).Scan(&last, &complete); err != nil {
			t.Fatal(err)
		}
		return last, complete
	}
	content := func(repo *SQLiteStore) string {
		t.Helper()
		var value string
		if err := repo.db.QueryRowContext(ctx, `SELECT content FROM metadata_search_documents WHERE workspace_key=? AND field='projects' AND record_key='restart-project'`, workspace).Scan(&value); err != nil {
			t.Fatal(err)
		}
		return value
	}
	if _, complete := checkpoint(repo); complete != 1 {
		t.Fatal("the first open did not complete the reconciliation")
	}
	completedAt, _ := checkpoint(repo)
	// A marker the reconciliation would overwrite, and an orphan its prune
	// would delete, prove whether either ran.
	if _, err := repo.db.ExecContext(ctx, `UPDATE metadata_search_documents SET content='untouched marker' WHERE workspace_key=? AND field='projects' AND record_key='restart-project'`, workspace); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.db.ExecContext(ctx, `INSERT INTO metadata_search_documents(workspace_key,field,record_key,content) VALUES(?,'projects','restart-orphan','orphan marker')`, workspace); err != nil {
		t.Fatal(err)
	}
	orphans := func(repo *SQLiteStore) int {
		t.Helper()
		var count int
		if err := repo.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM metadata_search_documents WHERE workspace_key=? AND field='projects' AND record_key='restart-orphan'`, workspace).Scan(&count); err != nil {
			t.Fatal(err)
		}
		return count
	}
	repo.Close()

	repo, err = OpenSQLiteTestFixture(path)
	if err != nil {
		t.Fatal(err)
	}
	if last, complete := checkpoint(repo); complete != 1 || last != completedAt {
		t.Fatalf("a restart reset the completed checkpoint: last=%q completed=%d", last, complete)
	}
	if got := content(repo); got != "untouched marker" {
		t.Fatal("a restart walked a field that had completed under the same rules")
	}
	if orphans(repo) != 1 {
		t.Fatal("a restart ran the orphan prune on a field that had completed under the same rules")
	}

	// Changed rules: the next start reconciles the field once more.
	if _, err := repo.db.ExecContext(ctx, `UPDATE metadata_search_index_rules SET rules='previous-rules' WHERE workspace_key=? AND field='projects'`, workspace); err != nil {
		t.Fatal(err)
	}
	repo.Close()
	repo, err = OpenSQLiteTestFixture(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := content(repo); !strings.Contains(got, "Restart content") {
		t.Fatalf("changed rules did not reconcile the field: %q", got)
	}
	if orphans(repo) != 0 {
		t.Fatal("the reconciliation under new rules kept an orphaned index row")
	}
	if _, complete := checkpoint(repo); complete != 1 {
		t.Fatal("the reconciliation under new rules did not complete")
	}

	// An interrupted run resumes from its key and completes.
	if _, err := repo.db.ExecContext(ctx, `UPDATE metadata_search_documents SET content='untouched marker' WHERE workspace_key=? AND field='projects' AND record_key='restart-project'`, workspace); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.db.ExecContext(ctx, `UPDATE metadata_search_migration_checkpoints SET completed=0,last_record_key='' WHERE workspace_key=? AND field='projects'`, workspace); err != nil {
		t.Fatal(err)
	}
	repo.Close()
	repo, err = OpenSQLiteTestFixture(path)
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	if got := content(repo); !strings.Contains(got, "Restart content") {
		t.Fatalf("an interrupted reconciliation did not resume: %q", got)
	}
	if _, complete := checkpoint(repo); complete != 1 {
		t.Fatal("the resumed reconciliation did not complete")
	}
}

func TestMetadataSearchRollbackAndSameContentAvoidIndexWrites(t *testing.T) {
	repo, err := OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "atomic.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	ctx := context.Background()
	data := repo.Bootstrap()
	insertSearchMetadata(t, repo, data.Workspace.URLKey, "projects", "atomic-project", domain.Project{ID: "atomic-project", Name: "Stable searchable"})
	tx, err := repo.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(domain.Project{ID: "rolled-back", Name: "Should not be searchable"})
	if _, err := tx.ExecContext(ctx, `INSERT INTO workspace_metadata_records(workspace_key,field,record_key,collection_order,data) VALUES(?,?,?,0,?)`, data.Workspace.URLKey, "projects", "rolled-back", raw); err != nil {
		t.Fatal(err)
	}
	if err := syncMetadataSearchDocument(ctx, tx, data.Workspace.URLKey, "projects", "rolled-back", raw); err != nil {
		t.Fatal(err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := repo.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM metadata_search_documents WHERE workspace_key=? AND field='projects' AND record_key=?`, data.Workspace.URLKey, "atomic-project").Scan(&count); err != nil || count != 1 {
		t.Fatalf("rollback removed search row: %d %v", count, err)
	}
	if err := repo.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM metadata_search_documents WHERE workspace_key=? AND field='projects' AND record_key=?`, data.Workspace.URLKey, "rolled-back").Scan(&count); err != nil || count != 0 {
		t.Fatalf("rolled-back transaction left search row: %d %v", count, err)
	}
	if _, err := repo.db.ExecContext(ctx, `UPDATE workspace_metadata_records SET data=data WHERE workspace_key=? AND field='projects' AND record_key=?`, data.Workspace.URLKey, "atomic-project"); err != nil {
		t.Fatal(err)
	}
	var content string
	if err := repo.db.QueryRowContext(ctx, `SELECT content FROM metadata_search_documents WHERE workspace_key=? AND field='projects' AND record_key=?`, data.Workspace.URLKey, "atomic-project").Scan(&content); err != nil || !strings.Contains(content, "Stable searchable") {
		t.Fatalf("same-content update changed index: %q %v", content, err)
	}
}

func TestMetadataSearchPagesKeepSortAndTieOrder(t *testing.T) {
	// An external database can retain anonymized accounts from earlier
	// tests. Give this test its own workspace and active membership.
	f := journalScaleDatabase(t)
	repo, data := f.SQLiteStore, f.data
	ctx := t.Context()
	policy, access, err := repo.IssueQueryAccess(ctx, data.Workspace.URLKey, data.Viewer.ID)
	if err != nil {
		t.Fatal(err)
	}
	if policy.Viewer.ID != data.Viewer.ID || policy.ViewerRole != "owner" || access.UserID != data.Viewer.ID ||
		access.WorkspaceID != data.Workspace.ID || !slices.Contains(access.VisibleTeamIDs, data.Teams[0].ID) {
		t.Fatal("expected the isolated workspace owner with access to the document team")
	}
	type doc struct{ id, title, updated string }
	docs := []doc{}
	for i := 0; i < 150; i++ {
		// Few distinct titles and timestamps force ties across the 64-row batches.
		title := []string{"alpha", "Alpha", "beta", "gamma", ""}[i%5]
		updated := fmt.Sprintf("2026-01-0%dT00:00:00Z", i%3+1)
		d := doc{fmt.Sprintf("tie-doc-%03d", (i*37)%150), title, updated}
		docs = append(docs, d)
		putSearchFixture(t, f, "documents", d.id, map[string]any{"id": d.id, "title": d.title, "content": "tiebreakneedle", "updatedAt": d.updated, "createdAt": d.updated, "teamIds": []string{data.Teams[0].ID}})
	}
	for _, tc := range []struct{ sort, dir string }{{"title", ""}, {"title", "asc"}, {"", ""}, {"", "asc"}, {"createdAt", ""}} {
		want := slices.Clone(docs)
		desc := tc.dir != "asc" && tc.sort != "title"
		key := func(d doc) string {
			switch tc.sort {
			case "title":
				return strings.ToLower(d.title)
			case "createdAt":
				return d.updated
			}
			return d.updated
		}
		slices.SortFunc(want, func(a, b doc) int {
			if c := strings.Compare(key(a), key(b)); c != 0 {
				if desc {
					return -c
				}
				return c
			}
			return strings.Compare(a.id, b.id)
		})
		q := SearchMetadataQuery{Scope: IssueRecordQuery{Workspace: data.Workspace.URLKey, Access: &access, Sort: tc.sort, Direction: tc.dir}, Types: map[string]bool{"document": true}, Terms: []string{"tiebreakneedle"}, Limit: 150}
		got, err := repo.SearchMetadata(ctx, policy, q)
		if err != nil {
			t.Fatal(err)
		}
		ids := []string{}
		for _, item := range got.Documents {
			ids = append(ids, item.ID)
		}
		wantIDs := []string{}
		for _, d := range want {
			wantIDs = append(wantIDs, d.id)
		}
		if !slices.Equal(ids, wantIDs) {
			t.Fatalf("sort=%q dir=%q order differs\n got %v\nwant %v", tc.sort, tc.dir, ids, wantIDs)
		}
	}
}

func TestMetadataSearchDocumentLinkTeams(t *testing.T) {
	repo := openPreparationDatabase(t, preparationDatabase(t))
	defer repo.Close()
	const workspace = "search-document-teams"
	data, err := repo.CreateWorkspace(t.Context(), "Document teams", workspace, "us")
	if err != nil {
		t.Fatal(err)
	}
	data.Viewer, data.ViewerRole = domain.User{ID: "reader"}, "guest"
	doc := domain.Document{ID: "linked", Title: "Linkedtext", InheritedTeamIDs: []string{data.Teams[0].ID},
		Permissions: []domain.DocumentPermission{{SubjectType: "workspace", Role: "editor"}}}
	insertSearchMetadata(t, repo, workspace, "documents", doc.ID, doc)
	doc.ID = "shared"
	doc.Permissions = append(doc.Permissions, domain.DocumentPermission{SubjectType: "user", SubjectID: "reader", Role: "viewer"})
	insertSearchMetadata(t, repo, workspace, "documents", doc.ID, doc)
	q := SearchMetadataQuery{Scope: IssueRecordQuery{Workspace: workspace, Access: &IssueRecordAccess{UserID: "reader"}},
		Types: map[string]bool{"document": true}, Terms: []string{"Linkedtext"}, SkipSharedCache: true}
	got, err := repo.SearchMetadata(t.Context(), data, q)
	if err != nil || len(got.Documents) != 1 || got.Documents[0].ID != "shared" {
		t.Fatalf("expected the document shared with the guest, got %d rows, error %v", len(got.Documents), err)
	}
}

func putSearchFixture(t *testing.T, f scaleFixture, field, id string, value any) {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := f.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := writeMetadataRecordRow(t.Context(), tx, f.data.Workspace.URLKey, metadataRecordKey{field, id}, metadataRecord{data: raw}, nil); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func TestSearchStaleDocumentCap(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, workspace := t.Context(), f.data.Workspace.URLKey
	const term = "Kestrel01"
	if _, err := f.db.ExecContext(ctx, "INSERT INTO metadata_search_documents(workspace_key,field,record_key,content) VALUES(?,'documents',?,?)", workspace, "d4-gone", term); err != nil {
		t.Fatal(err)
	}
	if ids, err := f.SearchDocumentIDs(ctx, workspace, []string{term}, true, 1); err != nil || len(ids) != 0 {
		t.Errorf("tombstone consumed a result slot, count=%d err=%v", len(ids), err)
	}
	for _, name := range []string{"d4-before", "d4-live"} {
		putSearchFixture(t, f, "documents", name, domain.Document{ID: name, Title: term + " 中文"})
	}

	tx, err := f.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := deleteMetadataRecordRow(ctx, tx, workspace, metadataRecordKey{"documents", "d4-before"}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	putSearchFixture(t, f, "documents", "d4-before", domain.Document{ID: "d4-before", Title: "Replacement"})
	for _, all := range []bool{true, false} {
		for _, terms := range [][]string{{term}, {"中文"}, {term, "中文"}} {
			ids, err := f.SearchDocumentIDs(ctx, workspace, terms, all, 1)
			if err != nil || !slices.Equal(ids, []string{"d4-live"}) {
				t.Errorf("document limit, all=%v terms=%d count=%d err=%v", all, len(terms), len(ids), err)
			}
		}
	}
}
