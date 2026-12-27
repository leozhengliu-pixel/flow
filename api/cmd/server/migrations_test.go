package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"

	"flow/api/internal/store"
)

func TestMigrationSaveWarningVisible(t *testing.T) {
	job := domain.MigrationJob{Errors: make([]string, 10), Mappings: []domain.MigrationEntityMapping{{TargetID: "saved"}}}
	for i := range job.Errors {
		job.Errors[i] = "unmapped user"
	}
	w := httptest.NewRecorder()
	writeMigrationResult(w, job, http.StatusOK, errors.New("save failed"))
	var result domain.MigrationJob
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if w.Code != http.StatusMultiStatus || len(result.Errors) != 11 ||
		!strings.Contains(result.Errors[0], "confirm saved mappings") || !slices.Equal(result.Errors[1:], job.Errors) ||
		len(result.Mappings) != 1 || result.Mappings[0].TargetID != "saved" {
		t.Fatal("expected the save warning first, all earlier warnings and the saved ID")
	}
}

func TestIssueMigrationRollback(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo := openScaleServerTestStore(t, config)
	f := resourceAccessScaleFixture(t, repo)
	ws, team := f.data.Workspace.URLKey, f.data.Teams[0].ID
	api := f.host.URL + "/api"
	create := func(title string) domain.Issue {
		return authRequest[domain.Issue](t, f.admin, http.MethodPost, api+"/issue-records",
			map[string]string{"teamId": team, "title": title}, ws, http.StatusCreated)
	}
	imported, own := create("Imported issue"), create("Added later")
	now := time.Now().UTC()
	const jobID = "completed-import"
	milestone := domain.ProjectMilestone{ID: "imported-milestone", ProjectID: "imported-project", Name: "First", CreatedAt: now, UpdatedAt: now}
	project := domain.Project{ID: milestone.ProjectID, Name: "Imported project", TeamIDs: []string{team}, Milestones: []domain.ProjectMilestone{milestone}, CreatedAt: now, UpdatedAt: now}
	cycle := domain.Cycle{ID: "imported-cycle", TeamID: team, Name: "Imported cycle", Status: "current", StartsAt: now, EndsAt: now.AddDate(0, 0, 7), CreatedAt: now, UpdatedAt: now}
	ctx := workspaceFixtureContext(t.Context())
	if err := repo.MutateWorkspace(ctx, ws, "test.migration", jobID, nil, func(data *domain.Bootstrap) error {
		job := domain.MigrationJob{ID: jobID, UserID: data.Viewer.ID, Target: "flow", Status: "completed", CreatedAt: now, UpdatedAt: now}
		completeMapping(&job, "project", "p", project.ID, project.Name)
		completeMapping(&job, "cycle", "c", cycle.ID, cycle.Name)
		completeMapping(&job, "issue", "i", imported.ID, imported.Identifier)
		data.MigrationJobs = append(data.MigrationJobs, job)
		data.Projects = append(data.Projects, project)
		data.Cycles = append(data.Cycles, cycle)
		for _, id := range []string{imported.ID, own.ID} {
			issue, err := issueByID(data, id)
			if err != nil {
				return err
			}
			issue.Project = &domain.ProjectSummary{ID: project.ID, Name: project.Name}
			issue.ProjectMilestoneID, issue.CycleID = &milestone.ID, &cycle.ID
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	before, err := repo.IssueRecord(ctx, ws, own.ID)
	if err != nil || before.Project == nil || before.Project.ID != project.ID || optionalID(before.ProjectMilestoneID) != milestone.ID || optionalID(before.CycleID) != cycle.ID {
		t.Fatalf("missing links before rollback: %v", err)
	}
	job := authRequest[domain.MigrationJob](t, f.admin, http.MethodPost, api+"/migrations/"+jobID+"/rollback", nil, ws, http.StatusOK)
	if job.Status != "rolled_back" {
		t.Fatalf("rollback status %q", job.Status)
	}
	after, ok := repo.BootstrapForContext(ctx, ws)
	if !ok || slices.ContainsFunc(after.Projects, func(p domain.Project) bool { return p.ID == project.ID }) ||
		slices.ContainsFunc(after.Cycles, func(c domain.Cycle) bool { return c.ID == cycle.ID }) {
		t.Fatal("expected the workspace without the imported project and cycle")
	}
	db := &scaleDatabase{config: config}
	rows := db.query(t, "SELECT id,project_id,cycle_id,data FROM issue_records WHERE workspace_key=?", ws)
	defer db.reader.Close()
	defer rows.Close()
	found := false
	for rows.Next() {
		var id, projectID, cycleID string
		var raw []byte
		if err := rows.Scan(&id, &projectID, &cycleID, &raw); err != nil {
			t.Fatal(err)
		}
		if id == imported.ID || projectID == project.ID || cycleID == cycle.ID {
			t.Fatalf("issue %q retains imported data", id)
		}
		if id == own.ID {
			found = true
			var issue domain.Issue
			if err := json.Unmarshal(raw, &issue); err != nil {
				t.Fatal(err)
			}
			if issue.Title != own.Title || issue.ArchivedAt != nil || issue.Project != nil || issue.ProjectMilestoneID != nil || issue.CycleID != nil {
				t.Fatal("expected the later issue to stay active without its imported links")
			}
		}
	}
	if err := rows.Err(); err != nil || !found {
		t.Fatalf("later issue found=%t err=%v", found, err)
	}
}

func TestFlowMigrationTeamSettings(t *testing.T) {
	data := domain.Bootstrap{States: []domain.WorkflowState{{ID: "shared", Default: true}}}
	bundle := domain.MigrationBundle{Teams: []domain.Team{{ID: "source", Name: "Imported", Key: "IMP", Private: true}}}
	if err := applyFlowMigration(&data, &domain.MigrationJob{}, bundle, ""); err != nil {
		t.Fatal(err)
	}
	team := data.Teams[0]
	settings := data.TeamSettings[team.ID]
	if !team.Private || settings.TeamID != team.ID || settings.Access != "private" || settings.DefaultStateID != "shared" || !settings.TriageEnabled {
		t.Errorf("imported team settings = %+v", settings)
	}
}

func TestFlowMigrationBundleExecuteAndRollback(t *testing.T) {
	repository, err := store.OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repository.Close()
	handler := newHandler(&server{store: repository, uploadPath: t.TempDir(), authDisabled: true})
	before := requestJSON[domain.Bootstrap](t, handler, http.MethodGet, "/api/bootstrap", nil, http.StatusOK)
	bundleRecorder := httptest.NewRecorder()
	handler.ServeHTTP(bundleRecorder, httptest.NewRequest(http.MethodGet, "/api/migrations/bundle", nil))
	if bundleRecorder.Code != http.StatusOK {
		t.Fatalf("bundle export failed: %d %s", bundleRecorder.Code, bundleRecorder.Body.String())
	}
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("file", "flow-bundle.json")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = part.Write(bundleRecorder.Body.Bytes()); err != nil {
		t.Fatal(err)
	}
	_ = writer.Close()
	previewRequest := httptest.NewRequest(http.MethodPost, "/api/migrations/preview", &body)
	previewRequest.Header.Set("Content-Type", writer.FormDataContentType())
	previewRecorder := httptest.NewRecorder()
	handler.ServeHTTP(previewRecorder, previewRequest)
	if previewRecorder.Code != http.StatusCreated {
		t.Fatalf("migration preview failed: %d %s", previewRecorder.Code, previewRecorder.Body.String())
	}
	var job domain.MigrationJob
	if json.Unmarshal(previewRecorder.Body.Bytes(), &job) != nil || job.ID == "" || job.Bundle != nil {
		t.Fatalf("invalid public migration job: %#v", job)
	}
	job = requestJSON[domain.MigrationJob](t, handler, http.MethodPost, "/api/migrations/"+job.ID+"/execute", map[string]any{"target": "flow", "targetTeamId": before.Teams[0].ID}, http.StatusOK)
	if job.Status != "completed" || job.Progress != 100 {
		t.Fatalf("migration did not complete: %#v", job)
	}
	after := requestJSON[domain.Bootstrap](t, handler, http.MethodGet, "/api/bootstrap", nil, http.StatusOK)
	if len(after.Issues) <= len(before.Issues) {
		t.Fatalf("migration did not restore issues: before=%d after=%d", len(before.Issues), len(after.Issues))
	}
	rolledBack := requestJSON[domain.MigrationJob](t, handler, http.MethodPost, "/api/migrations/"+job.ID+"/rollback", nil, http.StatusOK)
	if rolledBack.Status != "rolled_back" {
		t.Fatalf("migration rollback failed: %#v", rolledBack)
	}
	final := requestJSON[domain.Bootstrap](t, handler, http.MethodGet, "/api/bootstrap", nil, http.StatusOK)
	if len(final.Issues) != len(before.Issues) {
		t.Fatalf("rollback left migrated issues: before=%d final=%d", len(before.Issues), len(final.Issues))
	}
}

func TestLinearMigrationScanBuildsInteractiveMappings(t *testing.T) {
	repository, err := store.OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repository.Close()
	handler := newHandler(&server{store: repository, uploadPath: t.TempDir(), authDisabled: true})
	bundleRecorder := httptest.NewRecorder()
	handler.ServeHTTP(bundleRecorder, httptest.NewRequest(http.MethodGet, "/api/migrations/bundle", nil))
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, _ := writer.CreateFormFile("file", "flow-bundle.json")
	_, _ = part.Write(bundleRecorder.Body.Bytes())
	_ = writer.Close()
	request := httptest.NewRequest(http.MethodPost, "/api/migrations/preview", &body)
	request.Header.Set("Content-Type", writer.FormDataContentType())
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	var job domain.MigrationJob
	_ = json.Unmarshal(recorder.Body.Bytes(), &job)
	fakeLinear := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"data": map[string]any{"viewer": map[string]any{"id": "linear_viewer"}, "team": map[string]any{"id": "linear_team", "name": "Linear team", "key": "LIN", "members": map[string]any{"nodes": []map[string]any{{"id": "linear_user", "name": "Test admin", "email": "admin@example.test"}}}, "states": map[string]any{"nodes": []any{}}, "labels": map[string]any{"nodes": []any{}}, "projects": map[string]any{"nodes": []map[string]any{{"id": "linear_project", "name": "Test project"}}}}}})
	}))
	defer fakeLinear.Close()
	t.Setenv("FLOW_LINEAR_API_URL", fakeLinear.URL)
	job = requestJSON[domain.MigrationJob](t, handler, http.MethodPost, "/api/migrations/"+job.ID+"/linear/scan", map[string]any{"apiToken": "test-token", "targetTeamId": "linear_team"}, http.StatusOK)
	if job.Target != "linear" || job.TargetTeamID != "linear_team" {
		t.Fatalf("Linear scan did not set target: %#v", job)
	}
	if !slices.ContainsFunc(job.Mappings, func(item domain.MigrationEntityMapping) bool {
		return item.EntityType == "user" && item.TargetID == "linear_user" && item.Action == "map"
	}) {
		t.Fatalf("Linear user was not mapped: %#v", job.Mappings)
	}
}

func TestLinearMigrationExecutesIssueAndMetadataPhases(t *testing.T) {
	testMigrationResult(t, false)
}

func TestMigrationReportsMissingMappingDestination(t *testing.T) {
	testMigrationResult(t, true)
}

func testMigrationResult(t *testing.T, removeJob bool) {
	repository := selectedFixtureStore(t)
	handler := newHandler(&server{store: repository, uploadPath: t.TempDir(), authDisabled: true})
	bootstrap := requestJSON[domain.Bootstrap](t, handler, http.MethodGet, "/api/bootstrap", nil, http.StatusOK)
	bundle := domain.MigrationBundle{Version: 1, Source: "flow", ExportedAt: time.Now().UTC(), Workspace: domain.Workspace{ID: "source_workspace", Name: "Source", URLKey: "source"}, Users: []domain.User{bootstrap.Viewer}, Teams: []domain.Team{{ID: "source_team", Name: "Source team", Key: "SRC"}}, Issues: []domain.Issue{{ID: "source_issue", Identifier: "SRC-1", Title: "Migrated issue", Description: "Body", Priority: 2, PriorityLabel: "High", CreatedAt: time.Now().UTC().Add(-time.Hour), UpdatedAt: time.Now().UTC().Add(-30 * time.Minute), Team: domain.Team{ID: "source_team", Name: "Source team", Key: "SRC"}, State: domain.WorkflowState{ID: "source_state", Name: "Todo", Type: "unstarted"}, Creator: bootstrap.Viewer, SubscriberIDs: []string{bootstrap.Viewer.ID}, Labels: []domain.IssueLabel{}, Relations: []domain.IssueRelation{}, Attachments: []domain.Attachment{}}}, Comments: map[string][]domain.Comment{"source_issue": []domain.Comment{{ID: "source_comment", Body: "Original comment", CreatedAt: time.Now().UTC().Add(-20 * time.Minute), User: bootstrap.Viewer}}}}
	raw, _ := json.Marshal(bundle)
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, _ := writer.CreateFormFile("file", "bundle.json")
	_, _ = part.Write(raw)
	_ = writer.Close()
	request := httptest.NewRequest(http.MethodPost, "/api/migrations/preview", &body)
	request.Header.Set("Content-Type", writer.FormDataContentType())
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	var job domain.MigrationJob
	_ = json.Unmarshal(recorder.Body.Bytes(), &job)
	fakeLinear := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		_ = json.NewDecoder(r.Body).Decode(&payload)
		query, _ := payload["query"].(string)
		var data map[string]any
		switch {
		case strings.Contains(query, "MigrationTarget"):
			data = map[string]any{"viewer": map[string]any{"id": "linear_viewer"}, "team": map[string]any{"id": "linear_team", "name": "Linear team", "key": "LIN", "members": map[string]any{"nodes": []map[string]any{{"id": "linear_user", "name": bootstrap.Viewer.DisplayName, "email": bootstrap.Viewer.Email}}}, "states": map[string]any{"nodes": []map[string]any{{"id": "linear_state", "name": "Todo", "type": "unstarted"}}}, "labels": map[string]any{"nodes": []any{}}, "projects": map[string]any{"nodes": []any{}}}}
		case strings.Contains(query, "CreateIssue"):
			if removeJob {
				if err := repository.MutateWorkspace(workspaceFixtureContext(r.Context()), "test-workspace", "test.remove", "", nil, func(data *domain.Bootstrap) error {
					data.MigrationJobs = nil
					return nil
				}); err != nil {
					t.Error(err)
				}
			}
			data = map[string]any{"issueCreate": map[string]any{"success": true, "issue": map[string]any{"id": "linear_issue", "identifier": "LIN-1"}}}
		case strings.Contains(query, "commentCreate"):
			data = map[string]any{"commentCreate": map[string]any{"success": true, "comment": map[string]any{"id": "linear_comment"}}}
		default:
			t.Fatalf("unexpected Linear query: %s", query)
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": data})
	}))
	defer fakeLinear.Close()
	t.Setenv("FLOW_LINEAR_API_URL", fakeLinear.URL)
	want := http.StatusOK
	if removeJob {
		want = http.StatusMultiStatus
	}
	job = requestJSON[domain.MigrationJob](t, handler, http.MethodPost, "/api/migrations/"+job.ID+"/execute", map[string]any{"target": "linear", "targetTeamId": "linear_team", "apiToken": "temporary"}, want)
	if job.Status != "completed" || !slices.ContainsFunc(job.Mappings, func(item domain.MigrationEntityMapping) bool {
		return item.EntityType == "issue" && item.TargetID == "linear_issue"
	}) {
		t.Fatalf("Linear migration failed: %#v", job)
	}
	if removeJob {
		if len(job.Errors) == 0 {
			t.Fatal("expected a mapping save warning")
		}
		return
	}
	persisted := requestJSON[domain.MigrationJob](t, handler, http.MethodGet, "/api/migrations/"+job.ID, nil, http.StatusOK)
	if persisted.Bundle != nil {
		t.Fatal("migration API leaked raw bundle")
	}
}

func TestFlowMigrationCommentThreads(t *testing.T) {
	thread := func() []domain.Comment {
		root, missing := "root", "missing"
		return []domain.Comment{
			{ID: "reply", ParentID: &root, Body: "Reply"},
			{ID: root, Body: "Root", Resolved: true, Reactions: map[string][]string{"heart": {"reader"}}},
			{ID: "orphan", ParentID: &missing, Body: "No parent"},
		}
	}
	data := domain.Bootstrap{
		Comments:          map[string][]domain.Comment{},
		Viewer:            domain.User{ID: "viewer"},
		ProjectUpdates:    map[string][]domain.ProjectUpdate{},
		InitiativeUpdates: map[string][]domain.InitiativeUpdate{},
	}
	bundle := domain.MigrationBundle{
		Issues:            []domain.Issue{{ID: "issue", Title: "Issue"}},
		Comments:          map[string][]domain.Comment{"issue": thread()},
		Projects:          []domain.Project{{ID: "p", Comments: thread()}},
		Initiatives:       []domain.Initiative{{ID: "i", Comments: thread()}},
		ProjectUpdates:    map[string][]domain.ProjectUpdate{"p": {{ID: "pu", Comments: thread()}}},
		InitiativeUpdates: map[string][]domain.InitiativeUpdate{"i": {{ID: "iu", Comments: thread()}}},
	}
	job := domain.MigrationJob{}
	if err := applyFlowMigration(&data, &job, bundle, ""); err != nil {
		t.Fatal(err)
	}
	issueComments := data.Comments[data.Issues[0].ID]
	if mapping := findMigrationMapping(&job, "comment", "root"); mapping == nil || mapping.TargetID != issueComments[1].ID {
		t.Fatal("missing issue comment mapping")
	}
	again := domain.MigrationBundle{Initiatives: []domain.Initiative{{ID: "i", Comments: thread()}}}
	if err := applyFlowMigration(&data, &domain.MigrationJob{}, again, ""); err != nil {
		t.Fatal(err)
	}
	project := data.Projects[0]
	seen := map[string]bool{}
	for name, comments := range map[string][]domain.Comment{
		"issue":             issueComments,
		"project":           project.Comments,
		"project update":    data.ProjectUpdates[project.ID][0].Comments,
		"initiative":        data.Initiatives[0].Comments,
		"second initiative": data.Initiatives[1].Comments,
		"initiative update": data.InitiativeUpdates[data.Initiatives[0].ID][0].Comments,
	} {
		if len(comments) != 3 || comments[0].Body != "Reply" || comments[1].Body != "Root" || comments[2].Body != "No parent" {
			t.Fatalf("%s changed the comments or their order", name)
		}
		root := comments[1].ID
		if root == "" || root == "root" || seen[root] || comments[1].User.ID != data.Viewer.ID {
			t.Errorf("%s did not get its own imported root", name)
		}
		seen[root] = true
		if !comments[1].Resolved || !slices.Equal(comments[1].Reactions["heart"], []string{"reader"}) {
			t.Errorf("%s did not preserve resolution and reactions", name)
		}
		if comments[0].ParentID == nil || *comments[0].ParentID != root || comments[1].ParentID != nil || comments[2].ParentID != nil {
			t.Errorf("%s did not link replies to their imported parent", name)
		}
	}
}

func TestFlowMigrationInitiativeParents(t *testing.T) {
	repo := openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t))
	f := resourceAccessScaleFixture(t, repo)
	ws := f.data.Workspace.URLKey
	ctx := workspaceFixtureContext(t.Context())
	const id = "initiative-import"
	bundle := domain.MigrationBundle{Initiatives: []domain.Initiative{
		{ID: "child", Name: "Child", ParentInitiativeIDs: []string{"second", "absent", "first"}},
		{ID: "first", Name: "First"},
		{ID: "second", Name: "Second"},
	}}
	if err := repo.MutateWorkspace(ctx, ws, "test.migration", id, nil, func(data *domain.Bootstrap) error {
		now := time.Now().UTC()
		data.MigrationJobs = append(data.MigrationJobs, domain.MigrationJob{
			ID: id, UserID: data.Viewer.ID, Target: "flow", Status: "mapping", CreatedAt: now, UpdatedAt: now,
			Bundle: jsonSnapshot(bundle), Mappings: buildMigrationMappings(bundle, *data),
		})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	path := f.host.URL + "/api/migrations/" + id
	job := authRequest[domain.MigrationJob](t, f.admin, http.MethodPost, path+"/execute", map[string]string{"target": "flow"}, ws, http.StatusOK)
	target := func(source string) string { return findMigrationMapping(&job, "initiative", source).TargetID }
	child := target("child")
	want := []string{target("second"), target("first")}
	data, ok := repo.BootstrapForContext(ctx, ws)
	item, err := initiativeByID(&data, child)
	if !ok || err != nil || !slices.Equal(item.ParentInitiativeIDs, want) {
		t.Fatal("expected both imported parents in source order")
	}
	for i, parent := range want {
		if !slices.ContainsFunc(data.InitiativeRelations, func(r domain.InitiativeRelation) bool {
			return r.InitiativeID == child && r.Type == "parent" && r.RelatedInitiativeID == parent && r.SortOrder == float64(i)
		}) {
			t.Errorf("missing parent relation at position %d", i)
		}
	}
	authRequest[domain.MigrationJob](t, f.admin, http.MethodPost, path+"/rollback", nil, ws, http.StatusOK)
	after, ok := repo.BootstrapForContext(ctx, ws)
	if !ok || slices.ContainsFunc(after.InitiativeRelations, func(r domain.InitiativeRelation) bool { return r.InitiativeID == child }) {
		t.Fatal("rollback should remove the imported parent relations")
	}
	bundle.Initiatives[1].ParentInitiativeIDs = []string{"child"}
	if err := applyFlowMigration(&domain.Bootstrap{}, &domain.MigrationJob{}, bundle, ""); !errors.Is(err, errInvalid) {
		t.Errorf("expected invalid initiative cycle, got %v", err)
	}
}
