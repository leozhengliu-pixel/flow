package store

import (
	"context"
	"encoding/json"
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

func TestProjectDirectoryAccessUsesCertifiedPolicyUnderWorkBudget(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, workspace, viewer := t.Context(), f.data.Workspace.URLKey, f.data.Viewer.ID
	private := domain.Team{ID: "project-directory-private", Key: "PRIVATE", Private: true}
	public := domain.Team{ID: "project-directory-public", Key: "PUBLIC"}
	if err := f.MutateWorkspace(WithColdWork(ctx, "workspace fixture"), workspace, "test.project_directory_policy", "", nil, func(data *domain.Bootstrap) error {
		data.Teams = append(data.Teams, private, public)
		data.TeamSettings[private.ID] = domain.TeamSettings{TeamID: private.ID, Access: "private"}
		for i := range 400 {
			id := fmt.Sprintf("directory-team-%03d", i)
			data.Teams = append(data.Teams, domain.Team{ID: id, Key: fmt.Sprintf("DT%d", i)})
			data.TeamSettings[id] = domain.TeamSettings{TeamID: id, Access: "public"}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	view, err := f.BoundedMetadataViewForWorkspacesForTesting(ctx, workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer view.releaseMetadataLogicalSources()
	assertScope := func(access AccessContext, canSeePublic bool) {
		t.Helper()
		scope, _, err := view.ProjectDirectoryScope(access)
		if err != nil || slices.Contains(scope.VisibleTeamIDs, private.ID) || slices.Contains(scope.VisibleTeamIDs, public.ID) != canSeePublic {
			t.Fatalf("unexpected directory scope for public=%t: %v", canSeePublic, err)
		}
	}
	var access AccessContext
	func() {
		restore := view.SetMetadataWorkLimitForTesting(16 << 20)
		defer restore()
		if _, err := view.ResolveAccess(ctx, workspace, viewer, nil); !errors.Is(err, ErrMetadataWorkBudget) {
			t.Fatalf("canonical policy control = %v, want work budget refusal", err)
		}
		queries := &installedPolicyMemoQueries{}
		access, err = view.ResolveProjectDirectoryAccess(WithSQLStatementObserver(ctx, queries.observe), workspace, viewer, nil)
		if err != nil || queries.policy != 0 || queries.principal != 1 {
			t.Fatalf("certified policy = %+v, %v, want one live principal query and no policy rows", queries, err)
		}
		assertScope(access, true)
	}()
	// A peer closes the public team's content while the installed source
	// remains unchanged. Both fresh authorization and delivery must see it.
	tx, err := f.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	public.Private = true
	journalScalePut(t, tx, workspace, "teams", public.ID, public)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := view.ValidateAccess(ctx, access); !errors.Is(err, ErrAuthForbidden) {
		t.Fatalf("previous directory authority survived the change: %v", err)
	}
	queries := &installedPolicyMemoQueries{}
	current, err := view.ResolveProjectDirectoryAccess(WithSQLStatementObserver(ctx, queries.observe), workspace, viewer, nil)
	if err != nil || queries.policy == 0 {
		t.Fatalf("stale source bypassed canonical recovery: %+v, %v", queries, err)
	}
	assertScope(current, false)
	if used := view.MetadataWorkUsedForTesting(); used != 0 {
		t.Fatalf("directory authorization retained %d bytes of work", used)
	}
}

func TestProjectDirectoryUsesCurrentSQLSnapshot(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, workspace, viewer := t.Context(), f.data.Workspace.URLKey, f.data.Viewer.ID
	prefix := idgen.New("project-directory-snapshot-")
	public := f.data.Teams[0]
	private := domain.Team{ID: prefix + "private", Key: "PRIVATE", Name: "Private", Private: true}
	project := domain.Project{ID: prefix + "project", Name: "Installed name", TeamIDs: []string{public.ID, private.ID}}
	if err := f.MutateWorkspace(WithColdWork(ctx, "workspace fixture"), workspace, "test.project_directory_seed", project.ID, nil, func(data *domain.Bootstrap) error {
		data.Teams = append(data.Teams, private)
		data.TeamSettings[private.ID] = domain.TeamSettings{TeamID: private.ID, Access: "private"}
		other := domain.Project{ID: prefix + "other", Name: "Off-page parent project", TeamIDs: []string{private.ID}}
		data.Projects = []domain.Project{project, other}
		archived := time.Now().UTC()
		parent := prefix + "shared-parent"
		grants := []domain.IssuePermission{{SubjectType: "user", SubjectID: viewer, Role: "viewer"}}
		data.Issues = []domain.Issue{
			{ID: prefix + "visible", Identifier: public.Key + "-1", Number: 1, Team: public, Project: &domain.ProjectSummary{ID: project.ID}},
			{ID: prefix + "hidden", Identifier: private.Key + "-2", Number: 2, Team: private, Project: &domain.ProjectSummary{ID: project.ID}},
			{ID: prefix + "archived", Identifier: public.Key + "-3", Number: 3, Team: public, Project: &domain.ProjectSummary{ID: project.ID}, ArchivedAt: &archived},
			{ID: parent, Identifier: private.Key + "-4", Number: 4, Team: private, Project: &domain.ProjectSummary{ID: other.ID}, Permissions: grants},
			{ID: prefix + "inherited", Identifier: private.Key + "-5", Number: 5, Team: private, Project: &domain.ProjectSummary{ID: project.ID}, ParentID: &parent},
			{ID: prefix + "shared", Identifier: private.Key + "-6", Number: 6, Team: private, Project: &domain.ProjectSummary{ID: project.ID}, Permissions: grants},
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	view, err := f.BoundedMetadataViewForWorkspacesForTesting(ctx, workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer view.releaseMetadataLogicalSources()
	accesses := make(map[*SQLiteStore]AccessContext)
	for _, repo := range []*SQLiteStore{f.SQLiteStore, view} {
		access, err := repo.ResolveAccess(ctx, workspace, viewer, nil)
		if err != nil {
			t.Fatal(err)
		}
		accesses[repo] = access
	}
	// A peer's canonical update advances the SQL revision without installing
	// a new copy in either reader.
	tx, err := f.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	project.Name = "Committed name"
	project.Description = strings.Repeat("Body outside the project directory. ", 20000)
	journalScalePut(t, tx, workspace, "projects", project.ID, project)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	for _, reader := range []struct {
		name string
		repo *SQLiteStore
	}{{"literal", f.SQLiteStore}, {"bounded", view}} {
		t.Run(reader.name, func(t *testing.T) {
			access := accesses[reader.repo]
			scope, _, err := reader.repo.ProjectDirectoryScope(access)
			if err != nil {
				t.Fatal(err)
			}
			if !scope.WorkspaceAdmin || scope.Admin || slices.Contains(scope.VisibleTeamIDs, private.ID) {
				t.Fatal("fixture must be an admin outside the private team")
			}
			query := ProjectRecordQuery{Workspace: workspace, AllowedTeamIDs: scope.VisibleTeamIDs, Search: "committed name", IncludeTotal: true}
			pages := 0
			observed := WithSQLStatementObserver(ctx, func(statement string) {
				if strings.Contains(statement, "SUBSTR(") && strings.Contains(statement, "field='projects' AND record_key=") {
					pages++
				}
			})
			read, err := reader.repo.BeginProjectDirectoryQueryWithAccess(observed, access, query)
			if err != nil {
				t.Fatal(err)
			}
			defer read.Close()
			if read.Page.Total != 1 || len(read.Page.Items) != 1 || read.Page.Items[0].ID != project.ID {
				t.Fatalf("directory did not filter the SQL snapshot: total=%d rows=%d", read.Page.Total, len(read.Page.Items))
			}
			if got := read.Page.Items[0].IssueCount; got != 3 {
				t.Fatalf("directory issue count = %d, want 3 visible active issues (team, direct grant, inherited grant)", got)
			}
			if pages < 2 || pages > 4 || read.Page.Items[0].Description != "" {
				t.Fatalf("wide SQL row read in %d pages with description length %d", pages, len(read.Page.Items[0].Description))
			}
		})
	}
}

func projectDirectoryQueryProjects(repetitions int) []domain.Project {
	body := strings.Repeat("Ignored project and milestone body. ", repetitions)
	at := time.Date(2026, 11, 14, 1, 2, 3, 4, time.UTC)
	past, future := "2000-01-01", "9999-12-31"
	user := domain.User{ID: "lead", Name: "Complete lead", App: true, AppScopes: []string{"read"}, AppTeamIDs: []string{"private", "public"}, OutOfOfficeUntil: &at}
	return []domain.Project{
		{ID: "first", Name: "Alpha", SlugID: "alpha-000000000001", PreviousSlugIDs: []string{"stale-000000000001", "old-alpha"}, Summary: "Summary-only needle", Description: body, TeamIDs: []string{"private"}, LabelIDs: []string{"label", "label"}, MemberIDs: []string{"member", "member"}, Lead: &user, Creator: &user, BotActor: &domain.ActorBot{ID: "bot", Type: "agent"}, Priority: 1, Health: "onTrack", Status: domain.ProjectStatus{ID: "started", Name: "In progress", Type: "started", Description: "Retained status description"}, TargetDate: &past, IssueCount: 731, Progress: 0.25, CreatedAt: at, UpdatedAt: at,
			Resources:            []domain.ProjectResource{{ID: "resource", Title: body, URL: body}},
			Comments:             []domain.Comment{{ID: "comment", Body: body, BodyData: map[string]any{"ignored": body}}},
			CommentAttachments:   []domain.Attachment{{ID: "attachment", URL: body}},
			DescriptionRevisions: []domain.ProjectDescriptionRevision{{Description: body, CreatedAt: at}},
			Milestones:           []domain.ProjectMilestone{{ID: "milestone", ProjectID: "first", Name: "Retained milestone", Description: body, TargetDate: &future, DescriptionRevisions: []domain.ProjectDescriptionRevision{{Description: body}}, CreatedAt: at, UpdatedAt: at}},
			UpdateSchedule:       &domain.ProjectUpdateSchedule{},
			IssueCountHistory:    []domain.ProjectProgressHistoryPoint{{Value: 99}}, ScopeHistory: []domain.ProjectProgressHistoryPoint{{Value: 100}},
			CompletedScopeHistory: []domain.ProjectProgressHistoryPoint{{Value: 101}}, InProgressScopeHistory: []domain.ProjectProgressHistoryPoint{{Value: 102}}, ProgressHistory: []domain.ProjectProgressHistoryPoint{{Value: 103}}},
		{ID: "duplicate", Name: "Beta", SlugID: "beta-000000000002", Description: body, TeamIDs: []string{}, MemberIDs: []string{}, LabelIDs: nil, Milestones: []domain.ProjectMilestone{}, Priority: 0, Health: "at_risk", Status: domain.ProjectStatus{ID: "backlog", Name: "Backlog", Type: "backlog"}, TargetDate: &future, CreatedAt: at, UpdatedAt: at},
		{ID: "duplicate", Name: "Gamma duplicate", SlugID: "gamma-000000000003", Summary: "Duplicate occurrence", Description: body, TeamIDs: []string{"public"}, Milestones: nil, Lead: &domain.User{ID: "other"}, LabelIDs: []string{"other-label"}, Priority: 4, Health: "noUpdate", Status: domain.ProjectStatus{ID: "done", Name: "Done", Type: "completed"}, ArchivedAt: &at, CreatedAt: at, UpdatedAt: at},
		{ID: "", Name: "Empty ID first", Description: body, TeamIDs: nil, Milestones: nil, CreatedAt: at, UpdatedAt: at},
		{ID: "", Name: "Empty ID later", Description: body, TeamIDs: []string{"private", "public"}, Milestones: []domain.ProjectMilestone{}, CreatedAt: at, UpdatedAt: at},
		{ID: "nul\x00project", Name: "Native\x00name", Description: body, TeamIDs: []string{"public"}, PreviousSlugIDs: []string{"nul\x00old"}, Summary: "Mixed CASE", CreatedAt: at, UpdatedAt: at},
	}
}

func projectDirectoryQueryQueries() []ProjectRecordQuery {
	queries := []ProjectRecordQuery{
		{Admin: true}, {Admin: true, Archived: "all"}, {Admin: true, Archived: "true"},
		{AllowedTeamIDs: nil}, {AllowedTeamIDs: []string{}}, {AllowedTeamIDs: []string{"public"}},
		{Admin: true, TeamIDs: []string{"private"}}, {Admin: true, Search: " needle "},
		{Admin: true, Archived: "all", Search: "MIXED case"},
		{Admin: true, Search: "not present"}, {Admin: true, Limit: -1}, {Admin: true, Limit: 101},
	}
	for _, filter := range []ProjectDirectoryFilter{
		{Field: "status", Values: []string{"started"}}, {Field: "status", Values: []string{"In progress"}},
		{Field: "priority", Values: []string{"urgent"}}, {Field: "lead", Values: []string{"lead"}},
		{Field: "lead", Values: []string{""}}, {Field: "members", Values: []string{"member"}},
		{Field: "health", Values: []string{"on-track"}}, {Field: "health", Values: []string{"at-risk"}},
		{Field: "dates", Values: []string{"overdue"}}, {Field: "dates", Values: []string{"has-target"}},
		{Field: "dates", Values: []string{"no-target"}}, {Field: "milestones", Values: []string{"milestone"}},
		{Field: "milestones", Values: []string{"Retained milestone"}}, {Field: "labels", Values: []string{"label"}},
		{Field: "labels", Values: []string{""}}, {Field: "teams", Values: []string{"public"}},
		{Field: "project", Values: []string{"old-alpha"}}, {Field: "project", Values: []string{"stale-000000000001"}},
		{Field: "project", Values: []string{"000000000001"}}, {Field: "project", Values: []string{""}},
		{Field: "customers", Values: []string{"customer:customer"}},
		{Field: "customers", Values: []string{"customer-owner:owner"}},
		{Field: "customers", Values: []string{"customer-status:active"}},
		{Field: "customers", Values: []string{"customer-tier:gold"}},
	} {
		for _, operator := range []string{"is", "isNot"} {
			filter.Operator = operator
			queries = append(queries, ProjectRecordQuery{Admin: true, Archived: "all", Filters: []ProjectDirectoryFilter{filter}})
		}
	}
	for _, operator := range []string{"gte", "lte", "eq", "neq"} {
		queries = append(queries, ProjectRecordQuery{Admin: true, Archived: "all", Filters: []ProjectDirectoryFilter{{Field: "customers", Operator: operator, Values: []string{"customer-revenue:100"}}}})
	}
	for index := range queries {
		queries[index].CustomerSummaries = map[string]*ProjectCustomerSummary{
			"first":     {Customers: []ProjectCustomer{{ID: "customer", OwnerID: "owner", Status: "active", Tier: "gold", Revenue: 100, Size: 10}}},
			"duplicate": {UnknownCustomer: true},
		}
	}
	return queries
}

func assert(t *testing.T, source *SQLiteStore, query ProjectRecordQuery, want ProjectRecordPage) int {
	t.Helper()
	queries := 0
	read, err := source.BeginProjectDirectoryQuery(WithSQLStatementObserver(t.Context(), func(string) { queries++ }), query)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(read.Close)
	scaleEqual(t, want, read.Page)
	held := source.MetadataWorkUsedForTesting()
	if held == 0 {
		t.Fatal("directory output has no work owner")
	}
	read.Close()
	read.Close()
	if !reflect.DeepEqual(read.Page, ProjectRecordPage{}) || source.MetadataWorkUsedForTesting() != 0 || source.WorkspaceMetadataDecodes() != 0 {
		t.Fatal("directory close retained page/work or decoded workspace metadata")
	}
	return queries
}

func TestProjectDirectoryLiteral(t *testing.T) {
	projects := projectDirectoryQueryProjects(2)
	values := map[string]domain.Bootstrap{"physical\x00": {Workspace: domain.Workspace{ID: "organization", URLKey: "logical"}, Projects: projects}}
	legacy := &SQLiteStore{workspaces: values, lastWorkspaceKey: "physical\x00"}
	view := scaleHotLogoStore(t, values)
	view.lastWorkspaceKey = "physical\x00"
	for index, query := range projectDirectoryQueryQueries() {
		query.Workspace = "physical\x00"
		if query.Limit == 0 {
			query.Limit = 2
		}
		for _, total := range []bool{false, true} {
			query.IncludeTotal = total
			for _, cursor := range []string{"", "invalid", encodeProjectCursor(1), encodeProjectCursor(1000)} {
				query.Cursor = cursor
				t.Run(fmt.Sprintf("%d/total-%t/cursor-%s", index, total, cursor), func(t *testing.T) {
					want, err := legacy.queryProjectDirectoryLegacy(t.Context(), query)
					if err != nil {
						t.Fatal(err)
					}
					if sql := assert(t, view, query, want); sql != 0 {
						t.Fatal("native directory used SQL", sql)
					}
				})
			}
		}
	}
	read, err := view.BeginProjectDirectoryQuery(t.Context(), ProjectRecordQuery{Workspace: "physical\x00", Admin: true, Archived: "all"})
	if err != nil {
		t.Fatal(err)
	}
	before := slices.Clone(projects[0].Milestones)
	read.Page.Items[0].Milestones[0].Name = "caller-owned"
	read.Page.Items[0].TeamIDs[0] = "caller-owned"
	if projects[0].TeamIDs[0] != "private" || !reflect.DeepEqual(projects[0].Milestones, before) {
		t.Fatal("directory output aliases installed fields")
	}
	read.Close()
	many := make([]domain.Project, 145)
	for index := range many {
		many[index] = domain.Project{ID: fmt.Sprint(index), Name: fmt.Sprint(index), Description: "stripped"}
	}
	manyView := scaleHotLogoStore(t, map[string]domain.Bootstrap{"many": {Projects: many}, "empty": {Projects: []domain.Project{}}})
	for _, limit := range []int{-1, 0, 101, 1000} {
		query := ProjectRecordQuery{Workspace: "many", Admin: true, Archived: "all", Limit: limit, IncludeTotal: true}
		assert(t, manyView, query, filterProjectDirectory(many, query))
	}
	emptyQuery := ProjectRecordQuery{Workspace: "empty", Admin: true, Archived: "all", IncludeTotal: true}
	assert(t, manyView, emptyQuery, filterProjectDirectory([]domain.Project{}, emptyQuery))
	for _, query := range []ProjectRecordQuery{{}, {Workspace: " \t "}} {
		if read, err := view.BeginProjectDirectoryQuery(t.Context(), query); read != nil || !errors.Is(err, ErrIssueQuery) || view.MetadataWorkUsedForTesting() != 0 {
			t.Fatal("blank workspace directory changed", err)
		}
	}
}

func TestProjectDirectoryCurrentAndProjected(t *testing.T) {
	before := domain.Bootstrap{Projects: projectDirectoryQueryProjects(2)}
	after := before
	after.Projects = slices.Clone(before.Projects)
	after.Projects[0].Name, after.Projects[0].Summary = "Current installed name", "Current installed summary"
	view := scaleHotLogoStore(t, map[string]domain.Bootstrap{"physical": before, "foreign": {Projects: []domain.Project{{ID: "foreign", Name: "Foreign"}}}})
	view.lastWorkspaceKey = "physical"
	parent, _, err := view.BeginInstalledMetadataRead(t.Context(), "foreign")
	if err != nil {
		t.Fatal(err)
	}
	ctx, err := parent.Context(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	next, err := captureMetadataLogicalSource(t.Context(), after, copyStamp{revision: -1})
	if err != nil {
		t.Fatal(err)
	}
	view.installMetadataLogicalSource("physical", next)
	view.mu.Lock()
	view.workspaces["physical"] = after
	view.mu.Unlock()
	query := ProjectRecordQuery{Workspace: "physical", Admin: true, Archived: "all", IncludeTotal: true}
	read, err := view.BeginProjectDirectoryQuery(ctx, query)
	if err != nil {
		t.Fatal(err)
	}
	parent.Close()
	scaleEqual(t, filterProjectDirectory(after.Projects, query), read.Page)
	read.Close()
	// A pre-projected handoff deliberately owns a different generation.
	f := journalScaleDatabase(t)
	workspace := f.data.Workspace.URLKey
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "project directory fixture"), workspace, "scale_p21.sw90_projected_seed", "", nil, func(data *domain.Bootstrap) error {
		data.Projects = []domain.Project{{ID: "selected", Name: "Installed", Summary: "Installed summary", TeamIDs: nil, Milestones: []domain.ProjectMilestone{{ID: "milestone", Name: "Retained", Description: "Ignored"}}}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	bounded, err := f.BoundedMetadataViewForWorkspacesForTesting(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer bounded.releaseMetadataLogicalSources()
	handed, _ := f.WorkspaceMetadata(workspace)
	handed.Projects = slices.Clone(handed.Projects)
	handed.Projects[0].Name, handed.Projects[0].Summary = "Earlier handed name", "Earlier handed summary"
	directory, err := bounded.BeginResourceDirectoryRead(t.Context(), workspace, "", nil, "projects", &handed)
	if err != nil {
		t.Fatal(err)
	}
	query = ProjectRecordQuery{Workspace: workspace, Admin: true, Archived: "all", Search: "handed", IncludeTotal: true}
	read, err = directory.QueryProjectDirectory(t.Context(), query)
	if err != nil {
		directory.Close()
		t.Fatal(err)
	}
	directory.Close()
	scaleEqual(t, QueryProjectedProjectDirectory(handed.Projects, query), read.Page)
	read.Close()
	if bounded.MetadataWorkUsedForTesting() != 0 {
		t.Fatal("projected page borrowed its directory lifetime")
	}
}

func TestProjectDirectoryCanonicalAndCatalog(t *testing.T) {
	s, workspace := catalogScaleDatabase(t)
	projects := projectDirectoryQueryProjects(2)
	projects[5].ID, projects[5].Name = "ordinary", "Ordinary"
	projects[5].PreviousSlugIDs = []string{"ordinary-old"}
	for index, project := range projects {
		catalogScalePut(t, s, workspace, "projects", fmt.Sprintf("physical-%02d", index), index/2, project)
	}
	scaleFinish(t, s, workspace, "projects")
	view := &SQLiteStore{db: s.db, dialect: s.dialect, metadataResidency: newMetadataResidency(), workspaces: map[string]domain.Bootstrap{}}
	defer view.releaseMetadataLogicalSources()
	for index, query := range projectDirectoryQueryQueries() {
		query.Workspace, query.Limit, query.IncludeTotal = workspace, 2, true
		want, err := s.queryProjectDirectoryLegacy(t.Context(), query)
		if err != nil {
			t.Fatal(err)
		}
		t.Run(fmt.Sprint(index), func(t *testing.T) {
			assert(t, view, query, want)
		})
	}
	tx, err := s.db.BeginTx(t.Context(), metadataReadOptions(s.dialect))
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	ctx := context.WithValue(t.Context(), workspaceReadKey{}, workspaceRead{database: s.db, workspace: workspace + "-other", reader: tx})
	query := ProjectRecordQuery{Workspace: workspace, Admin: true, Archived: "all", IncludeTotal: true}
	want, err := s.queryProjectDirectoryLegacy(ctx, query)
	if err != nil {
		t.Fatal(err)
	}
	read, err := view.BeginProjectDirectoryQuery(ctx, query)
	if err != nil {
		t.Fatal(err)
	}
	scaleEqual(t, want, read.Page)
	read.Close()
	var one int
	if err := tx.QueryRowContext(t.Context(), "SELECT 1").Scan(&one); err != nil || one != 1 {
		t.Fatal("directory reader consumed borrowed cross-namespace transaction", err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	nilSourceData := domain.Bootstrap{Workspace: domain.Workspace{ID: "canonical", URLKey: workspace}, Projects: nil}
	view.mu.Lock()
	view.workspaces[workspace] = nilSourceData
	view.mu.Unlock()
	// Policy-only recovery deliberately has no logical generation. Its
	// nil Projects matches the literal SQL-only projectSnapshot fallback.
	assert(t, view, query, want)
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	if source, usable, err := view.projectDirectoryInstalledSource(cancelled, workspace); source != nil || usable || !errors.Is(err, context.Canceled) {
		t.Fatal("policy-only fallback swallowed cancellation", usable, err)
	}
	populated := nilSourceData
	populated.Projects = []domain.Project{}
	view.mu.Lock()
	view.workspaces[workspace] = populated
	view.mu.Unlock()
	failed, failure := view.BeginProjectDirectoryQuery(t.Context(), query)
	if failed != nil {
		failed.Close()
	}
	if failed != nil || !errors.Is(failure, ErrBoundedMetadataCoverage) || view.MetadataWorkUsedForTesting() != 0 {
		t.Fatal("missing logical source for an authoritative empty snapshot silently fell back", failure)
	}
	view.mu.Lock()
	view.workspaces[workspace] = nilSourceData
	view.mu.Unlock()
	nilSource, err := captureMetadataLogicalSource(t.Context(), nilSourceData, copyStamp{workspaceID: "canonical", revision: -1})
	if err != nil {
		t.Fatal(err)
	}
	view.mu.Lock()
	view.workspaces[workspace] = nilSourceData
	view.mu.Unlock()
	view.installMetadataLogicalSource(workspace, nilSource)
	assert(t, view, query, want)
	if s.dialect == "sqlite" {
		// Identity-only storage-class changes bypass neither body validation
		// nor the canonical SQL ordering selected by the literal reader.
		if _, err := s.db.ExecContext(t.Context(), `UPDATE workspace_metadata_records SET record_key=CAST(record_key AS BLOB) WHERE workspace_key=? AND field='projects' AND record_key=?`, workspace, "physical-01"); err != nil {
			t.Fatal(err)
		}
		want, err = s.queryProjectDirectoryLegacy(t.Context(), query)
		if err != nil {
			t.Fatal(err)
		}
		assert(t, view, query, want)
	}
}

func TestProjectDirectoryWarmReloadAndRelease(t *testing.T) {
	f := journalScaleDatabase(t)
	workspace := f.data.Workspace.URLKey
	view, err := f.BoundedMetadataViewForWorkspacesForTesting(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer view.releaseMetadataLogicalSources()
	held := map[bool]int{}
	for _, size := range []int{2000, 20000} {
		err := f.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), workspace, "scale_p21.sw90_body_seed", "", nil, func(data *domain.Bootstrap) error {
			data.Projects = []domain.Project{projectDirectoryQueryProjects(size)[0]}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		for _, reload := range []bool{false, true} {
			t.Run(fmt.Sprintf("size-%d/reload-%t", size, reload), func(t *testing.T) {
				if reload {
					f.mu.Lock()
					f.forgetCopyRevisionLocked(workspace)
					f.mu.Unlock()
					if err := f.ReloadWorkspace(t.Context(), workspace); err != nil {
						t.Fatal(err)
					}
				}
				if err := view.RefreshInstalledMetadataViewForTesting(t.Context(), f.SQLiteStore, workspace); err != nil {
					t.Fatal(err)
				}
				query := ProjectRecordQuery{Workspace: workspace, Admin: true, Archived: "all", IncludeTotal: true}
				want, err := f.queryProjectDirectoryLegacy(t.Context(), query)
				if err != nil {
					t.Fatal(err)
				}
				read, err := view.BeginProjectDirectoryQuery(t.Context(), query)
				if err != nil {
					t.Fatal(err)
				}
				scaleEqual(t, want, read.Page)
				work := view.MetadataWorkUsedForTesting()
				if held[reload] == 0 {
					held[reload] = work
				}
				if work != held[reload] {
					t.Fatal("10x stripped bodies increased retained directory work", work, held[reload])
				}
				read.Close()
				t.Logf("body_size=%d reload=%t directory_held=%d", size, reload, work)
			})
		}
	}
	query := ProjectRecordQuery{Workspace: workspace, Admin: true, Archived: "all"}
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	if read, err := view.BeginProjectDirectoryQuery(cancelled, query); read != nil || !errors.Is(err, context.Canceled) || view.MetadataWorkUsedForTesting() != 0 {
		t.Fatal("cancelled directory retained output/work", err)
	}
	limit := view.metadataResidency.work.limit
	t.Cleanup(func() { view.metadataResidency.work.limit = limit })
	for _, budget := range []int{1, 128 << 10, 256 << 10} {
		view.metadataResidency.work.limit = budget
		read, err := view.BeginProjectDirectoryQuery(t.Context(), query)
		if read != nil {
			read.Close()
		}
		if read != nil || !errors.Is(err, ErrMetadataWorkBudget) || view.MetadataWorkUsedForTesting() != 0 {
			t.Fatal("directory partial admission leaked work", budget, err)
		}
	}
	view.metadataResidency.work.limit = 512 << 10
	read, err := view.BeginProjectDirectoryQuery(t.Context(), query)
	if err != nil || read == nil {
		if read != nil {
			read.Close()
		}
		t.Fatal("directory fixture no longer fits its admitted budget", err)
	}
	if view.MetadataWorkUsedForTesting() == 0 {
		read.Close()
		t.Fatal("successful directory read had no retained work")
	}
	read.Close()
	if view.MetadataWorkUsedForTesting() != 0 {
		t.Fatal("successful directory read retained work after close")
	}
	view.metadataResidency.work.limit = limit
	source, err := view.BeginProjectDirectoryQuery(t.Context(), query)
	if err != nil {
		t.Fatal(err)
	}
	want, err := json.Marshal(source.Page)
	if err != nil {
		t.Fatal(err)
	}
	view.releaseMetadataLogicalSources()
	got, err := json.Marshal(source.Page)
	if err != nil || string(got) != string(want) {
		t.Fatal("owned directory page borrowed installed source lifetime", err)
	}
	source.Close()
	if view.MetadataWorkUsedForTesting() != 0 {
		t.Fatal("directory output retained work after source release")
	}
}

func TestProjectDirectoryCanonicalBodyBound(t *testing.T) {
	s, workspace := catalogScaleDatabase(t)
	view := &SQLiteStore{db: s.db, dialect: s.dialect, metadataResidency: newMetadataResidency(), workspaces: map[string]domain.Bootstrap{}}
	defer view.releaseMetadataLogicalSources()
	var expectedHeld, expectedPeak int
	for _, size := range []int{2000, 20000} {
		project := projectDirectoryQueryProjects(size)[0]
		catalogScalePut(t, s, workspace, "projects", "one-physical-row", 0, project)
		query := ProjectRecordQuery{Workspace: workspace, Admin: true, Archived: "all", IncludeTotal: true}
		want, err := s.queryProjectDirectoryLegacy(t.Context(), query)
		if err != nil {
			t.Fatal(err)
		}
		peak, queries := 0, 0
		ctx := WithSQLStatementObserver(t.Context(), func(string) {
			queries++
			peak = max(peak, view.MetadataWorkUsedForTesting())
		})
		disk := metadataLogicalDiskUsed.Load()
		read, err := view.BeginProjectDirectoryQuery(ctx, query)
		if err != nil {
			t.Fatal(err)
		}
		scaleEqual(t, want, read.Page)
		held := view.MetadataWorkUsedForTesting()
		if expectedHeld == 0 {
			expectedHeld, expectedPeak = held, peak
		}
		if held != expectedHeld || peak != expectedPeak || metadataLogicalDiskUsed.Load() != disk {
			read.Close()
			t.Fatal("10x stripped canonical bodies increased heap admission or retained a row spool", held, expectedHeld, peak, expectedPeak)
		}
		read.Close()
		if view.MetadataWorkUsedForTesting() != 0 {
			t.Fatal("canonical body projection retained work")
		}
		t.Logf("body_size=%d canonical_directory_sql=%d sql_peak=%d output_held=%d", size, queries, peak, held)
	}
}

// An installed directory page reads each project's frame headers once per
// decode: the predicate and the listed fields each take one pass over the
// record, not one pass to admit the estimate, one to decode and one for
// status, lead and milestones. Every frame header is a read through the
// installed source's shared block cache.
func TestProjectDirectoryReadsFrameHeadersOnce(t *testing.T) {
	projects := make([]domain.Project, 0, 40)
	for i := range 40 {
		project := projectDirectoryQueryProjects(20)[0]
		project.ID, project.SlugID, project.PreviousSlugIDs = fmt.Sprintf("project_frames_%02d", i), fmt.Sprintf("frames-%012d", i), nil
		projects = append(projects, project)
	}
	view := scaleHotLogoStore(t, map[string]domain.Bootstrap{"physical": {Projects: projects}})
	query := ProjectRecordQuery{Workspace: "physical", Admin: true, IncludeTotal: true}
	metadataLogicalSpoolCounting.Store(true)
	defer metadataLogicalSpoolCounting.Store(false)
	calls := metadataLogicalSpoolReadCalls.Load()
	read, err := view.BeginProjectDirectoryQuery(t.Context(), query)
	if err != nil {
		t.Fatal(err)
	}
	reads := metadataLogicalSpoolReadCalls.Load() - calls
	defer read.Close()
	scaleEqual(t, filterProjectDirectory(projects, query), read.Page)
	t.Logf("%d spool reads for %d projects", reads, len(projects))
	// Three passes per decode took about 400 reads a project; one takes
	// about 200.
	if reads > int64(len(projects))*250 {
		t.Fatalf("an installed directory page took %d spool reads for %d projects", reads, len(projects))
	}
}

// A longer progress history adds bytes to a directory page read from the
// database, not work admissions: none of its numbers needs one of its own.
func TestProjectDirectoryAdmissionsIgnoreHistoryLength(t *testing.T) {
	admissions := map[int]int{}
	for _, points := range []int{120, 480} {
		s, workspace := catalogScaleDatabase(t)
		view := &SQLiteStore{db: s.db, dialect: s.dialect, metadataResidency: newMetadataResidency(), workspaces: map[string]domain.Bootstrap{}}
		defer view.releaseMetadataLogicalSources()
		projects := make([]domain.Project, 0, 30)
		for i := range 30 {
			project := projectDirectoryQueryProjects(1)[0]
			project.ID, project.SlugID, project.PreviousSlugIDs = fmt.Sprintf("project_history_%02d", i), fmt.Sprintf("history-%012d", i), nil
			project.ProgressHistory = make([]domain.ProjectProgressHistoryPoint, points)
			for at := range project.ProgressHistory {
				project.ProgressHistory[at] = domain.ProjectProgressHistoryPoint{Date: time.Date(2026, 1, 1, at, 0, 0, 0, time.UTC), Value: float64(at) / 8, ScopeCount: at}
			}
			if raw := catalogScalePut(t, s, workspace, "projects", project.ID, i, project); len(raw) <= 8<<10 || len(raw) > 64<<10 {
				t.Fatalf("record of %d bytes is not a batched wide record", len(raw))
			}
			projects = append(projects, project)
		}
		query := ProjectRecordQuery{Workspace: workspace, Admin: true, Archived: "all", IncludeTotal: true}
		ctx := &aggregateReadCounter{Context: t.Context()}
		read, err := view.BeginProjectDirectoryQuery(ctx, query)
		if err != nil {
			t.Fatal(err)
		}
		defer read.Close()
		scaleEqual(t, filterProjectDirectory(projects, query), read.Page)
		admissions[points] = int(ctx.leases.Load())
	}
	t.Logf("admissions by history length: %v", admissions)
	if extra := admissions[480] - admissions[120]; extra > 30 {
		t.Fatalf("360 more points in each of 30 projects took %d more admissions", extra)
	}
}

// A directory page read from the database fetches records over the inline
// size in batches, not with one query per record.
func TestProjectDirectoryBatchesWideRecords(t *testing.T) {
	s, workspace := catalogScaleDatabase(t)
	view := &SQLiteStore{db: s.db, dialect: s.dialect, metadataResidency: newMetadataResidency(), workspaces: map[string]domain.Bootstrap{}}
	defer view.releaseMetadataLogicalSources()
	projects := make([]domain.Project, 0, 30)
	for i := range 30 {
		project := projectDirectoryQueryProjects(40)[0]
		project.ID, project.SlugID, project.PreviousSlugIDs = fmt.Sprintf("project_wide_%02d", i), fmt.Sprintf("wide-%012d", i), nil
		if raw := catalogScalePut(t, s, workspace, "projects", project.ID, i, project); len(raw) <= 8<<10 || len(raw) > 64<<10 {
			t.Fatalf("record of %d bytes is not a batched wide record", len(raw))
		}
		projects = append(projects, project)
	}
	query := ProjectRecordQuery{Workspace: workspace, Admin: true, Archived: "all", IncludeTotal: true}
	queries := 0
	ctx := WithSQLStatementObserver(t.Context(), func(string) { queries++ })
	read, err := view.BeginProjectDirectoryQuery(ctx, query)
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	scaleEqual(t, filterProjectDirectory(projects, query), read.Page)
	t.Logf("%d statements for a page of %d wide records", queries, len(projects))
	if queries > 12 {
		t.Fatalf("a page of %d wide records took %d statements", len(projects), queries)
	}
}

func TestProjectDirectoryAccessPinnedAdmission(t *testing.T) {
	f, view, ws := coldIncrementalFixture(t)
	read, err := view.BeginIssueReadSnapshot(t.Context(), ws)
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	release, err := view.HoldMetadataWorkForTesting(view.MetadataWorkLimitForTesting() - view.MetadataWorkUsedForTesting())
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	ctx, cancel := context.WithCancel(read.Context())
	defer cancel()
	observed := &waitingContext{Context: ctx, waiting: make(chan struct{})}
	done := make(chan error, 1)
	go func() {
		_, err := view.ResolveProjectDirectoryAccess(observed, ws, f.data.Viewer.ID, nil)
		done <- err
	}()
	select {
	case <-observed.waiting:
		cancel()
		t.Fatalf("pinned admission entered the wait queue: %v", <-done)
	case err := <-done:
		if !MetadataWorkContended(err) {
			t.Fatalf("expected retryable refusal, got %v", err)
		}
	}
}
