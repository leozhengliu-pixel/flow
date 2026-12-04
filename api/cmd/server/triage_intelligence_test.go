package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestTriageSelfTargetsAreFilteredAndPruned(t *testing.T) {
	issue := domain.Issue{ID: "source"}
	self := domain.IssueSuggestion{ID: "self", IssueID: issue.ID, Type: "similarIssue", SuggestedIssueID: issue.ID, State: "active"}
	dismissed := self
	dismissed.ID, dismissed.State = "dismissed-self", "dismissed"
	valid := domain.IssueSuggestion{ID: "valid", IssueID: issue.ID, Type: "relatedIssue", SuggestedIssueID: "other", State: "active"}
	data := domain.Bootstrap{IssueSuggestions: []domain.IssueSuggestion{self, dismissed, valid}}
	if got := activeIssueSuggestions(&data, issue.ID); len(got) != 1 || got[0].ID != valid.ID {
		t.Fatalf("active suggestions include a self-target: %+v", got)
	}
	projected := data
	filterBootstrapForAPIKey(&projected, httptest.NewRequest(http.MethodGet, "/api/bootstrap", nil))
	if len(projected.IssueSuggestions) != 1 || projected.IssueSuggestions[0].ID != valid.ID || len(data.IssueSuggestions) != 3 {
		t.Fatal("bootstrap did not filter self-targets from the response copy")
	}
	stored := storeTriageSuggestions(&data, &issue, []domain.IssueSuggestion{self, valid}, time.Now(), triageSourceHeuristic, "")
	if len(stored) != 1 || len(data.IssueSuggestions) != 1 || data.IssueSuggestions[0].ID != valid.ID {
		t.Fatal("regeneration retained a stored or generated self-target")
	}
}

func TestTriageSimilarityRecognizesRelatedTitles(t *testing.T) {
	left := triageTokens("Vehicle marketplace image preview component")
	right := triageTokens("Vehicle marketplace needs a reusable image preview component")
	if score := triageSimilarity(left, right); score < 0.6 {
		t.Fatalf("unexpected similarity: %.3f", score)
	}
}

func TestTriageSimilarityRecognizesCJKContext(t *testing.T) {
	left := triageTokens("车辆市场图片预览组件")
	right := triageTokens("车辆市场需要可复用的图片预览组件")
	if score := triageSimilarity(left, right); score < 0.55 {
		t.Fatalf("unexpected CJK similarity: %.3f", score)
	}
}

func TestTriageDuplicateRequiresDescriptionOverlap(t *testing.T) {
	now := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	data := domain.Bootstrap{}
	for _, location := range []string{"oak/cedar.txt:12", "birch/maple.go:34", "elm/fir.py:56"} {
		data.Issues = append(data.Issues, domain.Issue{
			ID: location, Title: "Sample lint finding", Description: location,
			Team: domain.Team{ID: "team"}, State: domain.WorkflowState{Type: "unstarted"}, UpdatedAt: now,
		})
	}
	for index := range data.Issues {
		issue := &data.Issues[index]
		suggestions := generateIssueSuggestions(&data, issue, now)
		if countSuggestionType(suggestions, "similarIssue") != 0 || countSuggestionType(suggestions, "relatedIssue") != 2 {
			t.Fatalf("%s: wanted both peers as related only, got %+v", issue.ID, suggestions)
		}
	}
	duplicate := data.Issues[0]
	duplicate.ID = "confirmed-duplicate"
	duplicate.Title = "Lint finding details"
	data.Issues = append(data.Issues, duplicate)
	issue := &data.Issues[0]
	candidates := similarTriageIssues(&data, issue)
	if len(candidates) != 3 || candidates[0].issue.ID == duplicate.ID {
		t.Fatalf("fixture must rank a title-only match first: %+v", candidates)
	}
	suggestions := generateIssueSuggestionsWithCandidates(&data, issue, now, candidates)
	if countSuggestionType(suggestions, "similarIssue") != 1 || suggestions[0].SuggestedIssueID != duplicate.ID {
		t.Fatalf("wanted a duplicate for the matching location, got %+v", suggestions)
	}
	if countSuggestionType(suggestions, "relatedIssue") != 2 || slices.ContainsFunc(suggestions, func(item domain.IssueSuggestion) bool {
		return item.Type == "relatedIssue" && item.SuggestedIssueID == duplicate.ID
	}) {
		t.Fatalf("wanted the two title-only peers as related, got %+v", suggestions)
	}
}

func TestTriageIntelligenceSuggestionsAndActions(t *testing.T) {
	repository, err := store.OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repository.Close()
	bootstrap := repository.Bootstrap()
	team := bootstrap.Teams[0]
	project := bootstrap.Projects[0]
	label := bootstrap.Labels[0]
	assignee := bootstrap.Users[1]
	backlogState := slices.IndexFunc(bootstrap.States, func(state domain.WorkflowState) bool { return state.Type == "backlog" })
	if backlogState < 0 {
		t.Fatal("test workspace has no backlog state")
	}
	backlogStateID := bootstrap.States[backlogState].ID
	if err := repository.MutateWorkspace(workspaceFixtureContext(t.Context()), bootstrap.Workspace.URLKey, "test.triage_intelligence_setup", team.ID, nil, func(data *domain.Bootstrap) error {
		settings := teamSettings(data, team.ID)
		settings.TriageEnabled = true
		data.TeamSettings[team.ID] = settings
		if data.WorkspaceSettings.FeatureFlags == nil {
			data.WorkspaceSettings.FeatureFlags = map[string]bool{}
		}
		data.WorkspaceSettings.FeatureFlags["triage-intelligence"] = true
		data.WorkspaceSettings.FeatureSettings.TriageIntelligence = domain.TriageIntelligenceSettings{
			AssigneeAction: "suggest", ProjectAction: "suggest", LabelAction: "suggest",
			TeamAction: "suggest", DuplicateAction: "suggest", RelatedAction: "suggest",
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	service := &server{store: repository, uploadPath: t.TempDir(), authDisabled: true}
	handler := newHandler(service)
	existing := requestJSON[domain.Issue](t, handler, http.MethodPost, "/api/issues", map[string]any{
		"title":       "Vehicle marketplace image preview component",
		"description": "Build a reusable image preview component for vehicle marketplace listings.",
		"teamId":      team.ID,
		"stateId":     backlogStateID,
		"projectId":   project.ID,
		"labelIds":    []string{label.ID},
		"assigneeId":  assignee.ID,
	}, http.StatusCreated)
	persistedBefore := requestJSON[domain.Bootstrap](t, handler, http.MethodGet, "/api/bootstrap", nil, http.StatusOK)
	probe := domain.Issue{
		ID:          "probe",
		Title:       "Vehicle marketplace needs a reusable image preview component",
		Description: "Vehicle marketplace listings need image preview behavior reused from the existing component.",
		Team:        team,
		State:       bootstrap.States[backlogState],
	}
	if candidates := similarTriageIssues(&persistedBefore, &probe); len(candidates) == 0 || candidates[0].score < 0.5 {
		t.Fatalf("similarity engine did not find the existing issue: %#v", candidates)
	}
	preview := requestJSON[struct {
		Suggestions []triageSuggestionPreview `json:"suggestions"`
	}](t, handler, http.MethodGet, "/api/issue-suggestions?text=Vehicle+marketplace+image+preview&teamId="+team.ID, nil, http.StatusOK)
	if len(preview.Suggestions) == 0 || !slices.ContainsFunc(preview.Suggestions, func(item triageSuggestionPreview) bool {
		return item.Type == "project" && item.ID == project.ID
	}) {
		t.Fatalf("quick suggestions did not infer the related project: %#v", preview.Suggestions)
	}

	created := requestJSON[domain.Issue](t, handler, http.MethodPost, "/api/issues", map[string]any{
		"title":       "Vehicle marketplace needs a reusable image preview component",
		"description": "Vehicle marketplace listings need image preview behavior reused from the existing component.",
		"teamId":      team.ID,
		"stateId":     backlogStateID,
	}, http.StatusCreated)
	drainPostCommitJobs(t, service)
	persisted := requestJSON[domain.Bootstrap](t, handler, http.MethodGet, "/api/bootstrap", nil, http.StatusOK)
	listed := requestJSON[struct {
		IssueID     string                   `json:"issueId"`
		Suggestions []domain.IssueSuggestion `json:"suggestions"`
	}](t, handler, http.MethodGet, "/api/issues/"+created.ID+"/suggestions", nil, http.StatusOK)
	if listed.IssueID != created.ID || len(listed.Suggestions) < 3 {
		t.Fatalf("issue suggestion query returned incomplete data: %#v", listed)
	}
	actualCreated, err := issueByID(&persisted, created.ID)
	if err != nil {
		t.Fatal(err)
	}
	actualCandidates := similarTriageIssues(&persisted, actualCreated)
	if len(actualCandidates) == 0 {
		for _, item := range persisted.Issues {
			t.Logf("issue=%s state=%s title=%q archived=%v", item.Identifier, item.State.Type, item.Title, item.ArchivedAt)
		}
		t.Fatalf("actual created issue did not match the existing issue: %#v", actualCreated)
	}
	createdSuggestions := slices.DeleteFunc(slices.Clone(persisted.IssueSuggestions), func(item domain.IssueSuggestion) bool {
		return item.IssueID != created.ID || item.State != "active"
	})
	if created.SuggestionsGeneratedAt != nil || actualCreated.SuggestionsGeneratedAt == nil || len(createdSuggestions) < 3 {
		t.Fatalf("expected suggestions after the create receipt: receipt=%v persisted=%v suggestions=%#v", created.SuggestionsGeneratedAt, actualCreated.SuggestionsGeneratedAt, createdSuggestions)
	}
	var related domain.IssueSuggestion
	if !slices.ContainsFunc(createdSuggestions, func(item domain.IssueSuggestion) bool {
		if item.Type == "similarIssue" || item.Type == "relatedIssue" {
			related = item
			return true
		}
		return false
	}) {
		t.Fatalf("expected a related or duplicate suggestion: %#v", createdSuggestions)
	}
	accepted := requestJSON[domain.IssueSuggestion](t, handler, http.MethodPost, "/api/issues/"+created.ID+"/suggestions/"+related.ID+"/accept", nil, http.StatusOK)
	if accepted.State != "accepted" {
		t.Fatalf("suggestion was not accepted: %#v", accepted)
	}
	afterAccept := requestJSON[domain.Bootstrap](t, handler, http.MethodGet, "/api/bootstrap", nil, http.StatusOK)
	updated, err := issueByID(&afterAccept, created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(updated.Relations, func(relation domain.IssueRelation) bool {
		return relation.RelatedIssueID == existing.ID && (relation.Type == "duplicate" || relation.Type == "related")
	}) {
		t.Fatalf("accepted suggestion did not update the issue: %#v", updated.Relations)
	}
	target, err := issueByID(&afterAccept, existing.ID)
	if err != nil {
		t.Fatal(err)
	}
	expectedRelationType := "related"
	if related.Type == "similarIssue" {
		expectedRelationType = "duplicate"
	}
	if !slices.ContainsFunc(target.Relations, func(relation domain.IssueRelation) bool {
		return relation.RelatedIssueID == created.ID && relation.Type == expectedRelationType
	}) {
		t.Fatalf("accepted suggestion did not create the inverse relation: %#v", target.Relations)
	}
	var dismissible domain.IssueSuggestion
	if !slices.ContainsFunc(afterAccept.IssueSuggestions, func(item domain.IssueSuggestion) bool {
		if item.IssueID == created.ID && item.State == "active" {
			dismissible = item
			return true
		}
		return false
	}) {
		t.Fatal("expected another active suggestion to dismiss")
	}
	dismissed := requestJSON[domain.IssueSuggestion](t, handler, http.MethodPost, "/api/issues/"+created.ID+"/suggestions/"+dismissible.ID+"/dismiss", nil, http.StatusOK)
	if dismissed.State != "dismissed" {
		t.Fatalf("suggestion was not dismissed: %#v", dismissed)
	}
}

func TestTriageIntelligenceAutoAppliesSettings(t *testing.T) {
	repository, err := store.OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repository.Close()
	bootstrap := repository.Bootstrap()
	team := bootstrap.Teams[0]
	project := bootstrap.Projects[0]
	backlogState := slices.IndexFunc(bootstrap.States, func(state domain.WorkflowState) bool { return state.Type == "backlog" })
	if backlogState < 0 {
		t.Fatal("test workspace has no backlog state")
	}
	backlogStateID := bootstrap.States[backlogState].ID
	if err := repository.MutateWorkspace(workspaceFixtureContext(t.Context()), bootstrap.Workspace.URLKey, "test.triage_auto_setup", team.ID, nil, func(data *domain.Bootstrap) error {
		settings := teamSettings(data, team.ID)
		settings.TriageEnabled = true
		data.TeamSettings[team.ID] = settings
		data.WorkspaceSettings.FeatureFlags["triage-intelligence"] = true
		data.WorkspaceSettings.FeatureSettings.TriageIntelligence.ProjectAction = "auto"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	service := &server{store: repository, uploadPath: t.TempDir(), authDisabled: true}
	handler := newHandler(service)
	requestJSON[domain.Issue](t, handler, http.MethodPost, "/api/issues", map[string]any{
		"title": "Vehicle marketplace image preview", "teamId": team.ID, "stateId": backlogStateID, "projectId": project.ID,
	}, http.StatusCreated)
	created := requestJSON[domain.Issue](t, handler, http.MethodPost, "/api/issues", map[string]any{
		"title": "Vehicle marketplace image preview behavior", "teamId": team.ID, "stateId": backlogStateID,
	}, http.StatusCreated)
	drainPostCommitJobs(t, service)
	stored, err := repository.IssueRecord(t.Context(), bootstrap.Workspace.URLKey, created.ID)
	if err != nil || stored.Project == nil || stored.Project.ID != project.ID {
		t.Fatalf("auto project suggestion was not applied: %#v %v", stored.Project, err)
	}
}

func TestTriageIntelligenceRegeneratesWhenIssueReturnsToTriage(t *testing.T) {
	repository, err := store.OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repository.Close()
	bootstrap := repository.Bootstrap()
	team := bootstrap.Teams[0]
	backlogState := slices.IndexFunc(bootstrap.States, func(state domain.WorkflowState) bool { return state.Type == "backlog" })
	todoState := slices.IndexFunc(bootstrap.States, func(state domain.WorkflowState) bool { return state.Type == "unstarted" })
	if backlogState < 0 || todoState < 0 {
		t.Fatal("test workspace needs backlog and unstarted states")
	}
	backlogStateID := bootstrap.States[backlogState].ID
	if err := repository.MutateWorkspace(workspaceFixtureContext(t.Context()), bootstrap.Workspace.URLKey, "test.triage_return_setup", team.ID, nil, func(data *domain.Bootstrap) error {
		settings := teamSettings(data, team.ID)
		settings.TriageEnabled = true
		data.TeamSettings[team.ID] = settings
		data.WorkspaceSettings.FeatureFlags["triage-intelligence"] = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	service := &server{store: repository, uploadPath: t.TempDir(), authDisabled: true}
	handler := newHandler(service)
	requestJSON[domain.Issue](t, handler, http.MethodPost, "/api/issues", map[string]any{
		"title":       "Returns to triage vehicle marketplace preview",
		"description": "Reusable vehicle marketplace image preview component.",
		"teamId":      team.ID,
		"stateId":     backlogStateID,
	}, http.StatusCreated)
	created := requestJSON[domain.Issue](t, handler, http.MethodPost, "/api/issues", map[string]any{
		"title":       "Returns to triage vehicle marketplace image preview",
		"description": "Reusable vehicle marketplace image preview component.",
		"teamId":      team.ID,
		"stateId":     bootstrap.States[todoState].ID,
	}, http.StatusCreated)
	if created.TriagedAt == nil {
		t.Fatal("issue created outside triage should be marked as already triaged")
	}
	updated := requestJSON[domain.Issue](t, handler, http.MethodPatch, "/api/issues/"+created.ID, map[string]any{
		"stateId":         backlogStateID,
		"expectedVersion": created.Version,
	}, http.StatusOK)
	if updated.TriagedAt != nil || updated.SuggestionsGeneratedAt != nil {
		t.Fatalf("returning to triage did not reset the suggestion state: %#v", updated)
	}
	drainPostCommitJobs(t, service)
	listed := requestJSON[struct {
		Suggestions []domain.IssueSuggestion `json:"suggestions"`
	}](t, handler, http.MethodGet, "/api/issues/"+created.ID+"/suggestions", nil, http.StatusOK)
	if len(listed.Suggestions) == 0 {
		t.Fatal("returning to triage produced no suggestions")
	}
}

func TestRefreshTriageSuggestionsPersistsIssueBookkeeping(t *testing.T) {
	repository, err := store.OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repository.Close()
	bootstrap := repository.Bootstrap()
	team := bootstrap.Teams[0]
	project := bootstrap.Projects[0]
	backlogState := slices.IndexFunc(bootstrap.States, func(state domain.WorkflowState) bool { return state.Type == "backlog" })
	if backlogState < 0 {
		t.Fatal("test workspace has no backlog state")
	}
	if err := repository.MutateWorkspace(workspaceFixtureContext(t.Context()), bootstrap.Workspace.URLKey, "test.refresh_triage_setup", team.ID, nil, func(data *domain.Bootstrap) error {
		settings := teamSettings(data, team.ID)
		settings.TriageEnabled = true
		data.TeamSettings[team.ID] = settings
		data.WorkspaceSettings.FeatureFlags["triage-intelligence"] = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	handler := newHandler(&server{store: repository, uploadPath: t.TempDir(), authDisabled: true})
	requestJSON[domain.Issue](t, handler, http.MethodPost, "/api/issues", map[string]any{
		"title": "Refresh vehicle marketplace image preview", "teamId": team.ID,
		"stateId": bootstrap.States[backlogState].ID, "projectId": project.ID,
	}, http.StatusCreated)
	target := requestJSON[domain.Issue](t, handler, http.MethodPost, "/api/issues", map[string]any{
		"title": "Refresh vehicle marketplace image preview behavior", "teamId": team.ID,
		"stateId": bootstrap.States[backlogState].ID,
	}, http.StatusCreated)
	before := requestJSON[domain.Bootstrap](t, handler, http.MethodGet, "/api/bootstrap", nil, http.StatusOK)
	beforeTarget, err := issueByID(&before, target.ID)
	if err != nil {
		t.Fatal(err)
	}
	beforeVersion := beforeTarget.Version
	requestJSON[[]domain.IssueSuggestion](t, handler, http.MethodPost, "/api/issues/"+target.ID+"/suggestions/refresh", nil, http.StatusOK)
	after := requestJSON[domain.Bootstrap](t, handler, http.MethodGet, "/api/bootstrap", nil, http.StatusOK)
	afterTarget, err := issueByID(&after, target.ID)
	if err != nil {
		t.Fatal(err)
	}
	if afterTarget.SuggestionsGeneratedAt == nil {
		t.Fatal("refresh did not persist suggestionsGeneratedAt")
	}
	if afterTarget.Version != beforeVersion+1 {
		t.Fatalf("refresh version was not persisted: before=%d after=%d", beforeVersion, afterTarget.Version)
	}
	if len(after.Issues) != len(before.Issues) {
		t.Fatalf("refresh changed issue collection size: before=%d after=%d", len(before.Issues), len(after.Issues))
	}
}

func TestTriageCandidateSearchDeduplicatesOverlappingTerms(t *testing.T) {
	repository, err := store.OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "dedup.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repository.Close()
	data := repository.Bootstrap()
	team, state := data.Teams[0], data.States[0]
	candidate := data.Issues[0]
	candidate.ID = "triage-dedup-candidate"
	candidate.Identifier = "DEDUP-1"
	candidate.Title = "Triage deduplication sentinel alpha beta"
	candidate.Description = "A candidate matched by the full title and individual terms."
	candidate.Team, candidate.State = team, state
	if err := repository.ImportIssues(t.Context(), data.Workspace.URLKey, []domain.Issue{candidate}); err != nil {
		t.Fatal(err)
	}
	probe := candidate
	probe.ID = "triage-dedup-probe"
	query := store.IssueRecordQuery{Workspace: data.Workspace.URLKey, Archived: "false"}
	service := &server{store: repository}
	items, err := service.triageCandidateIssues(t.Context(), &probe, query)
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, item := range items {
		if item.ID == candidate.ID {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("overlapping search terms returned candidate %d times: %#v", count, items)
	}
}

func BenchmarkTriageIntelligenceGenerate2000Candidates(b *testing.B) {
	repository, err := store.OpenSQLiteTestFixture(filepath.Join(b.TempDir(), "flow.db"))
	if err != nil {
		b.Fatal(err)
	}
	defer repository.Close()
	data := repository.Bootstrap()
	team := data.Teams[0]
	state := data.States[0]
	for index := 0; index < 2000; index++ {
		data.Issues = append(data.Issues, domain.Issue{
			ID:          fmt.Sprintf("benchmark_issue_%d", index),
			Identifier:  fmt.Sprintf("BEN-%d", index),
			Title:       fmt.Sprintf("Vehicle marketplace image preview component %d", index%100),
			Description: "Reusable image preview behavior for vehicle marketplace listings.",
			Team:        team,
			State:       state,
			Labels:      []domain.IssueLabel{},
			Relations:   []domain.IssueRelation{},
			Attachments: []domain.Attachment{},
		})
	}
	probe := domain.Issue{
		ID:          "benchmark_probe",
		Title:       "Vehicle marketplace needs a reusable image preview component",
		Description: "Vehicle marketplace listings need image preview behavior reused from the existing component.",
		Team:        team,
		State:       state,
		Labels:      []domain.IssueLabel{},
	}
	b.ReportAllocs()
	b.ResetTimer()
	for index := 0; index < b.N; index++ {
		_ = generateIssueSuggestions(&data, &probe, time.Now().UTC())
	}
}

// A batch whose scoped issue is another scoped issue's candidate must keep
// the full stored row: candidate copies are search summaries.
func TestTriageIntelligenceBatchKeepsScopedCandidateRows(t *testing.T) {
	repository, err := store.OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repository.Close()
	bootstrap := repository.Bootstrap()
	team := bootstrap.Teams[0]
	var backlogStateID, startedStateID string
	for _, state := range bootstrap.States {
		if state.TeamID != "" && state.TeamID != team.ID {
			continue
		}
		if state.Type == "backlog" && backlogStateID == "" {
			backlogStateID = state.ID
		}
		if state.Type == "started" && startedStateID == "" {
			startedStateID = state.ID
		}
	}
	if backlogStateID == "" || startedStateID == "" {
		t.Fatal("test workspace lacks backlog or started states")
	}
	if err := repository.MutateWorkspace(workspaceFixtureContext(t.Context()), bootstrap.Workspace.URLKey, "test.triage_batch_setup", team.ID, nil, func(data *domain.Bootstrap) error {
		settings := teamSettings(data, team.ID)
		settings.TriageEnabled = true
		data.TeamSettings[team.ID] = settings
		data.WorkspaceSettings.FeatureFlags["triage-intelligence"] = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	service := &server{store: repository, uploadPath: t.TempDir(), authDisabled: true}
	handler := newHandler(service)
	existing := requestJSON[domain.Issue](t, handler, http.MethodPost, "/api/issues", map[string]any{
		"title": "Vehicle marketplace image preview component", "teamId": team.ID, "stateId": startedStateID,
		"description": "Build a reusable image preview component for vehicle marketplace listings.",
	}, http.StatusCreated)
	triage := requestJSON[domain.Issue](t, handler, http.MethodPost, "/api/issues", map[string]any{
		"title": "Vehicle marketplace image preview", "teamId": team.ID, "stateId": backlogStateID,
	}, http.StatusCreated)
	stored := func() domain.Issue {
		t.Helper()
		data, ok := repository.BootstrapFor(bootstrap.Workspace.URLKey)
		if !ok {
			t.Fatal("workspace missing")
		}
		issue, err := issueByID(&data, existing.ID)
		if err != nil {
			t.Fatal(err)
		}
		return *issue
	}
	before := stored()
	ctx := context.WithValue(t.Context(), authUserContextKey{}, bootstrap.Viewer)
	results, err := service.generateTriageIntelligenceForIssues(ctx, bootstrap.Workspace.URLKey, []string{existing.ID, triage.ID})
	if err != nil || len(results) != 1 || results[0].ID != triage.ID || results[0].SuggestionsGeneratedAt == nil {
		t.Fatalf("batch generation: %v %#v", err, results)
	}
	if after := stored(); !reflect.DeepEqual(before, after) {
		t.Fatalf("scoped candidate row was replaced:\nbefore %#v\nafter  %#v", before, after)
	}
}
