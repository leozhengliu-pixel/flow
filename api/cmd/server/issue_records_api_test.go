package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestIssueRecordPageViewerActivity(t *testing.T) {
	repository, err := store.OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repository.Close()
	handler := newHandler(&server{store: repository, authDisabled: true, uploadPath: t.TempDir()})
	issue := requestJSON[domain.Issue](t, handler, "POST", "/api/issue-records", map[string]any{"title": "Viewer activity test"}, http.StatusCreated)
	comment := requestJSON[domain.Comment](t, handler, "POST", "/api/issue-records/"+issue.ID+"/comments", map[string]any{"body": "Viewer activity"}, http.StatusCreated)
	path := "/api/issue-records?projection=list&q=Viewer%20activity%20test"
	page := requestJSON[store.IssueRecordPage](t, handler, "GET", path, nil, http.StatusOK)
	if len(page.Items) != 1 || len(page.ViewerActivity) != 0 {
		t.Fatalf("unexpected default response: %d items, activity %v", len(page.Items), page.ViewerActivity)
	}
	page = requestJSON[store.IssueRecordPage](t, handler, "GET", path+"&includeViewerActivity=true", nil, http.StatusOK)
	history := requestJSON[store.IssueHistory](t, handler, "GET", "/api/issue-records/"+issue.ID+"/history", nil, http.StatusOK)
	var latest time.Time
	for _, event := range history.Activities {
		if event.Actor.ID == comment.User.ID && event.CreatedAt.After(latest) {
			latest = event.CreatedAt
		}
	}
	activityAt, parseErr := time.Parse(time.RFC3339Nano, page.ViewerActivity[issue.ID])
	if len(page.ViewerActivity) != 1 || parseErr != nil || latest.Before(comment.CreatedAt) || !activityAt.Equal(latest) {
		t.Fatalf("activity did not match the latest viewer event: %v, expected %s", page.ViewerActivity, latest)
	}
}

func TestInsightPagesCoverFullScopeWithBoundedResponses(t *testing.T) {
	repository, err := store.OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repository.Close()
	data := repository.Bootstrap()
	issues := make([]domain.Issue, 1101)
	for i := range issues {
		issue := data.Issues[0]
		issue.ID = fmt.Sprintf("insight-%04d", i)
		issue.Identifier = fmt.Sprintf("INSIGHT-%d", i)
		issue.Title = "Insight pagination record"
		issue.Description = "Description must not be included in insight pages"
		issues[i] = issue
	}
	for start := 0; start < len(issues); start += 500 {
		if err := repository.ImportIssues(t.Context(), data.Workspace.URLKey, issues[start:min(start+500, len(issues))]); err != nil {
			t.Fatal(err)
		}
	}
	handler := newHandler(&server{store: repository, authDisabled: true, uploadPath: t.TempDir()})
	type page struct {
		store.IssueRecordPage
		StatusIntervals map[string][]store.IssueStatusInterval `json:"statusIntervals"`
	}
	cursor := ""
	seen := map[string]bool{}
	for {
		result := requestJSON[page](t, handler, "GET", "/api/issue-records?projection=list&includeStatusHistory=true&limit=500&q=Insight%20pagination%20record&cursor="+url.QueryEscape(cursor), nil, 200)
		if len(result.Items) > 500 || len(result.StatusIntervals) != len(result.Items) {
			t.Fatal("unbounded or missing insight metadata")
		}
		for _, issue := range result.Items {
			if seen[issue.ID] || issue.Description != "" || !issue.IsSummary {
				t.Fatal("duplicate or unbounded insight record")
			}
			seen[issue.ID] = true
		}
		if !result.HasMore {
			break
		}
		if result.NextCursor == "" || result.NextCursor == cursor {
			t.Fatal("invalid insight cursor")
		}
		cursor = result.NextCursor
	}
	if len(seen) != len(issues) {
		t.Fatalf("insights truncated to visible records: %d", len(seen))
	}
}

func TestDevelopmentDraftRetainsClientIDWithoutIssueHydration(t *testing.T) {
	repository, err := store.OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repository.Close()
	s := &server{store: repository, authDisabled: true, uploadPath: t.TempDir()}
	handler := newHandler(s)
	var event domain.RealtimeEvent
	repository.SetRealtimeSink(func(_ string, received domain.RealtimeEvent) { event = received })
	r := httptest.NewRequest("POST", "/api/drafts", strings.NewReader(`{"type":"issue","title":"Unsent"}`))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-Client-ID", "draft-owner-client")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	if w.Code != 201 || event.ClientID != "draft-owner-client" {
		t.Fatalf("draft echo would remount the editor: status=%d event=%+v", w.Code, event)
	}
}

func TestIssueRecordSnapshotCompactsOnlyAcknowledgedCollaborationUpdates(t *testing.T) {
	repository, err := store.OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repository.Close()
	service := &server{store: repository, authDisabled: true, uploadPath: t.TempDir()}
	handler := newHandler(service)
	issue := requestJSON[domain.Issue](t, handler, "POST", "/api/issue-records", map[string]any{"title": "Collaboration snapshot"}, 201)
	documentID := "document_content_" + issue.ID
	for _, id := range []string{"collab-included", "collab-concurrent"} {
		_, err := repository.AppendDocumentCollaborationUpdate(context.Background(), "test-workspace", store.DocumentCollaborationUpdate{ID: id, DocumentID: documentID, ClientID: "client", Data: []byte{1, 2, 3}, CreatedAt: time.Now().UTC()})
		if err != nil {
			t.Fatal(err)
		}
	}
	requestJSON[domain.Issue](t, handler, "PATCH", "/api/issue-records/"+issue.ID, map[string]any{
		"description": "Saved", "descriptionData": map[string]any{"type": "doc"}, "contentState": "AQID", "expectedDocumentVersion": 0, "documentUpdateIds": []string{"collab-included"},
	}, 200)
	drainPostCommitJobs(t, service)
	updates, err := repository.DocumentCollaborationUpdates(context.Background(), "test-workspace", documentID)
	if err != nil || len(updates) != 1 || updates[0].ID != "collab-concurrent" {
		t.Fatalf("snapshot lost concurrent updates or retained acknowledged updates: %+v %v", updates, err)
	}
	requestJSON[any](t, handler, "PATCH", "/api/issue-records/"+issue.ID, map[string]any{
		"descriptionData": map[string]any{"type": "doc"}, "expectedDocumentVersion": 0, "documentUpdateIds": []string{"collab-concurrent"},
	}, 409)
	drainPostCommitJobs(t, service)
	updates, err = repository.DocumentCollaborationUpdates(context.Background(), "test-workspace", documentID)
	if err != nil || len(updates) != 1 {
		t.Fatal("conflicting snapshot pruned uncommitted updates")
	}
}

func TestIssueRecordsBootstrapOmitsOrgLeafTeams(t *testing.T) {
	repository, err := store.OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repository.Close()
	data := repository.Bootstrap()
	err = repository.MutateWorkspace(workspaceFixtureContext(t.Context()), data.Workspace.URLKey, "test.org_leaf_bootstrap", "team_hr_leaf", nil, func(next *domain.Bootstrap) error {
		next.Teams = append(next.Teams, domain.Team{ID: "team_hr_leaf", Name: "智造生产节点", Key: "X988G", ExternalSource: "hr:org:node:00013902", Private: true})
		next.TeamSettings["team_hr_leaf"] = domain.TeamSettings{TeamID: "team_hr_leaf"}
		next.States = append(next.States, domain.WorkflowState{ID: "node-todo", TeamID: "team_hr_leaf", Name: "Todo", Type: "unstarted"})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	handler := newHandler(&server{store: repository, authDisabled: true, uploadPath: t.TempDir()})
	metadata := requestJSON[domain.Bootstrap](t, handler, "GET", "/api/issue-records/bootstrap", nil, 200)
	if slices.ContainsFunc(metadata.Teams, func(team domain.Team) bool { return team.ID == "team_hr_leaf" }) {
		t.Fatal("org leaf team leaked into bootstrap")
	}
	if slices.ContainsFunc(metadata.States, func(state domain.WorkflowState) bool { return state.ID == "node-todo" }) {
		t.Fatal("org leaf states leaked into bootstrap")
	}
	if _, ok := metadata.TeamSettings["team_hr_leaf"]; ok {
		t.Fatal("org leaf settings leaked into bootstrap")
	}
}

func TestIssueRecordsCreateUpdateAndContext(t *testing.T) {
	repository, err := store.OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repository.Close()
	handler := newHandler(&server{store: repository, authDisabled: true, uploadPath: t.TempDir()})
	metadata := requestJSON[domain.Bootstrap](t, handler, "GET", "/api/issue-records/bootstrap", nil, 200)
	if !metadata.IssueCollectionPaged || len(metadata.Issues) != 0 {
		t.Fatal("paged bootstrap materialized issue collection")
	}
	created := requestJSON[domain.Issue](t, handler, "POST", "/api/issue-records", map[string]any{"title": "Created through row storage", "teamId": metadata.Teams[0].ID}, 201)
	// Past the creator's grace window, so the update is recorded.
	created = ageIssueForActivityTest(t, repository, metadata.Workspace.URLKey, created)
	updated := requestJSON[domain.Issue](t, handler, "PATCH", "/api/issue-records/"+created.ID, map[string]any{"title": "Updated through row storage", "priority": 1, "expectedVersion": created.Version}, 200)
	if updated.Version != created.Version+1 || updated.Priority != 1 {
		t.Fatalf("update %#v", updated)
	}
	requestJSON[any](t, handler, "PATCH", "/api/issue-records/"+created.ID, map[string]any{"title": "Stale write", "expectedVersion": created.Version}, 409)
	child := requestJSON[domain.Issue](t, handler, "POST", "/api/issue-records", map[string]any{"title": "Row child", "teamId": metadata.Teams[0].ID, "parentId": created.ID}, 201)
	if child.Number <= created.Number {
		t.Fatal("issue numbers were reused")
	}
	context := requestJSON[struct {
		Issue      domain.Issue           `json:"issue"`
		Related    []domain.Issue         `json:"relatedIssues"`
		Activities []domain.ActivityEvent `json:"activities"`
	}](t, handler, "GET", "/api/issue-records/"+created.Identifier+"/context", nil, 200)
	if context.Issue.Title != updated.Title || !slices.ContainsFunc(context.Related, func(issue domain.Issue) bool { return issue.ID == child.ID }) || len(context.Activities) != 2 {
		t.Fatalf("context lost state: %#v", context)
	}
	legacy := requestJSON[domain.Bootstrap](t, handler, "GET", "/api/bootstrap", nil, 200)
	if !slices.ContainsFunc(legacy.Issues, func(issue domain.Issue) bool { return issue.ID == created.ID && issue.Title == updated.Title }) {
		t.Fatal("compatibility bootstrap lost row mutation")
	}
	comment := requestJSON[domain.Comment](t, handler, "POST", "/api/issue-records/"+created.ID+"/comments", map[string]string{"body": "Native comment"}, 201)
	requestJSON[domain.Comment](t, handler, "PATCH", "/api/issue-records/"+created.ID+"/comments/"+comment.ID, map[string]any{"body": "Edited native comment", "expectedVersion": comment.Version}, 200)
	comments := requestJSON[struct {
		Comments []domain.Comment `json:"comments"`
	}](t, handler, "GET", "/api/issue-records/"+created.ID+"/context", nil, 200)
	if len(comments.Comments) != 1 || comments.Comments[0].Body != "Edited native comment" {
		t.Fatalf("comment persistence: %#v", comments)
	}
	requestJSON[any](t, handler, "DELETE", "/api/issue-records/"+created.ID+"/comments/"+comment.ID, nil, 204)
	requestJSON[any](t, handler, "DELETE", "/api/issue-records/"+created.ID, nil, 204)
	requestJSON[any](t, handler, "GET", "/api/issue-records/"+created.ID, nil, 404)
	// Like the reference app, the sub-issue is deleted (trashed) with its parent.
	requestJSON[any](t, handler, "GET", "/api/issue-records/"+child.ID, nil, 404)
}

func TestIssueRecordNoopPatchDoesNotBumpVersion(t *testing.T) {
	repository, err := store.OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repository.Close()
	handler := newHandler(&server{store: repository, authDisabled: true, uploadPath: t.TempDir()})
	metadata := requestJSON[domain.Bootstrap](t, handler, "GET", "/api/issue-records/bootstrap", nil, 200)
	created := requestJSON[domain.Issue](t, handler, "POST", "/api/issue-records", map[string]any{"title": "No-op patch", "teamId": metadata.Teams[0].ID, "priority": 3}, 201)
	same := requestJSON[domain.Issue](t, handler, "PATCH", "/api/issue-records/"+created.ID, map[string]any{"priority": created.Priority, "expectedVersion": created.Version}, 200)
	if same.Version != created.Version || !same.UpdatedAt.Equal(created.UpdatedAt) || same.Priority != created.Priority {
		t.Fatalf("no-op patch wrote an issue update: %#v -> %#v", created, same)
	}
	legacy := requestJSON[domain.Issue](t, handler, "PATCH", "/api/issues/"+created.ID, map[string]any{"priority": created.Priority}, 200)
	if legacy.Version != created.Version || !legacy.UpdatedAt.Equal(created.UpdatedAt) {
		t.Fatalf("legacy no-op patch wrote an issue update: %#v -> %#v", created, legacy)
	}
	changed := requestJSON[domain.Issue](t, handler, "PATCH", "/api/issue-records/"+created.ID, map[string]any{"priority": 4, "expectedVersion": created.Version}, 200)
	if changed.Version != created.Version+1 || changed.Priority != 4 {
		t.Fatalf("real patch %#v", changed)
	}
}

func TestIssueRecordsRespectPrivateTeamsAndSharedPermissions(t *testing.T) {
	t.Setenv("FLOW_DEV_AUTH_TOKENS", "true")
	repository, err := store.OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repository.Close()
	host := httptest.NewServer(newHandler(&server{store: repository, uploadPath: t.TempDir()}))
	defer host.Close()
	admin := authClient(t)
	authRequest[domain.AuthSession](t, admin, http.MethodPost, host.URL+"/api/auth/login", map[string]string{"email": "admin@example.test", "password": "test-password"}, "", 200)
	member, memberUser := verifiedAuthClient(t, host.URL, "Record reader", "record-reader@example.test")
	invite := authRequest[[]domain.Invitation](t, admin, "POST", host.URL+"/api/workspaces/test-workspace/invitations", map[string]any{"emails": []string{memberUser.Email}, "role": "member"}, "", 201)
	authRequest[domain.WorkspaceMembership](t, member, "POST", host.URL+"/api/invitations/accept", map[string]string{"token": invite[0].Token}, "", 200)
	team := authRequest[domain.Team](t, admin, "POST", host.URL+"/api/workspaces/test-workspace/teams", map[string]any{"name": "Private record team", "key": "REC", "private": true}, "", 201)
	issue := authRequest[domain.Issue](t, admin, "POST", host.URL+"/api/issue-records", map[string]any{"title": "Private record", "teamId": team.ID}, "test-workspace", 201)
	type insightPage struct {
		store.IssueRecordPage
		StatusIntervals map[string][]store.IssueStatusInterval `json:"statusIntervals"`
	}
	insight := authRequest[insightPage](t, member, "GET", host.URL+"/api/issue-records?projection=list&includeStatusHistory=true&teamId="+team.ID, nil, "test-workspace", 200)
	if len(insight.Items) != 0 || len(insight.StatusIntervals) != 0 {
		t.Fatal("insight history leaked private issues")
	}
	authRequest[any](t, member, "GET", host.URL+"/api/issue-records/"+issue.ID, nil, "test-workspace", 404)
	authRequest[any](t, member, "POST", host.URL+"/api/issue-records", map[string]any{"title": "Forbidden", "teamId": team.ID}, "test-workspace", 403)
	permissions := authRequest[[]domain.IssuePermission](t, admin, "PUT", host.URL+"/api/issues/"+issue.ID+"/permissions", map[string]any{"permissions": []map[string]string{{"subjectType": "user", "subjectId": memberUser.ID, "role": "viewer"}}}, "test-workspace", 200)
	_ = permissions
	authRequest[domain.Issue](t, member, "GET", host.URL+"/api/issue-records/"+issue.ID, nil, "test-workspace", 200)
	insight = authRequest[insightPage](t, member, "GET", host.URL+"/api/issue-records?projection=list&includeStatusHistory=true&teamId="+team.ID, nil, "test-workspace", 200)
	if len(insight.Items) != 1 || len(insight.StatusIntervals[issue.ID]) == 0 || insight.Items[0].Description != "" {
		t.Fatal("shared insight projection is incomplete or unbounded")
	}
	authRequest[any](t, member, "PATCH", host.URL+"/api/issue-records/"+issue.ID, map[string]string{"title": issue.Title}, "test-workspace", 403)
	authRequest[any](t, member, "PATCH", host.URL+"/api/issue-records/"+issue.ID, map[string]string{"title": "Not allowed"}, "test-workspace", 403)
}

func TestIssueRecordsReleaseScope(t *testing.T) {
	repository, err := store.OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repository.Close()
	handler := newHandler(&server{store: repository, uploadPath: t.TempDir(), authDisabled: true})
	bootstrap := requestJSON[domain.Bootstrap](t, handler, http.MethodGet, "/api/bootstrap", nil, http.StatusOK)
	if len(bootstrap.Issues) < 2 || len(bootstrap.Teams) == 0 {
		t.Fatal("fixture must include issues")
	}
	teamID := bootstrap.Teams[0].ID
	completed := requestJSON[domain.Issue](t, handler, http.MethodPost, "/api/issue-records", map[string]any{"title": "Release completed", "teamId": teamID, "stateId": "state_done"}, 201)
	started := requestJSON[domain.Issue](t, handler, http.MethodPost, "/api/issue-records", map[string]any{"title": "Release started", "teamId": teamID, "stateId": "state_progress"}, 201)
	unstarted := requestJSON[domain.Issue](t, handler, http.MethodPost, "/api/issue-records", map[string]any{"title": "Release unstarted", "teamId": teamID, "stateId": "state_todo"}, 201)
	outside := requestJSON[domain.Issue](t, handler, http.MethodPost, "/api/issue-records", map[string]any{"title": "Outside release", "teamId": teamID}, 201)
	pipeline := requestJSON[domain.ReleasePipeline](t, handler, http.MethodPost, "/api/release-pipelines", map[string]any{
		"name": "Web", "teamIds": []string{teamID}, "type": "scheduled", "stages": []string{"Planning", "Released"},
	}, http.StatusCreated)
	release := requestJSON[domain.Release](t, handler, http.MethodPost, "/api/releases", map[string]any{
		"name": "v1.0.0", "pipelineId": pipeline.ID, "stage": "Planning", "status": "inProgress",
		"issueIds": []string{completed.ID, started.ID, unstarted.ID},
	}, http.StatusCreated)
	if len(release.IssueIDs) != 3 {
		t.Fatalf("release associations: %#v", release)
	}

	paged := requestJSON[domain.Bootstrap](t, handler, http.MethodGet, "/api/issue-records/bootstrap", nil, http.StatusOK)
	if !paged.IssueCollectionPaged || len(paged.Issues) != 0 {
		t.Fatalf("bootstrap dumped issue records: %#v", paged.Issues)
	}
	if len(paged.Releases) != 1 || paged.Releases[0].IssueCount != 3 || paged.Releases[0].CompletedCount != 1 {
		t.Fatalf("paged bootstrap lost release progress: %#v", paged.Releases)
	}

	unknown := requestJSON[store.IssueRecordPage](t, handler, http.MethodGet, "/api/issue-records?releaseId=missing-release&includeTotal=true&limit=100", nil, http.StatusOK)
	if unknown.Total != 0 || len(unknown.Items) != 0 {
		t.Fatalf("unknown release scanned workspace: %#v", unknown)
	}

	page := requestJSON[store.IssueRecordPage](t, handler, http.MethodGet, "/api/issue-records?releaseId="+release.ID+"&includeTotal=true&limit=2&sort=title", nil, http.StatusOK)
	if page.Total != 3 || len(page.Items) != 2 || !page.HasMore {
		t.Fatalf("release page: %#v", page)
	}
	seen := map[string]string{}
	for _, issue := range page.Items {
		seen[issue.ID] = issue.State.Type
	}
	next := requestJSON[store.IssueRecordPage](t, handler, http.MethodGet, "/api/issue-records?releaseId="+release.ID+"&includeTotal=true&limit=2&sort=title&cursor="+page.NextCursor, nil, http.StatusOK)
	for _, issue := range next.Items {
		seen[issue.ID] = issue.State.Type
	}
	if len(seen) != 3 || seen[completed.ID] != "completed" || seen[started.ID] != "started" || seen[unstarted.ID] != "unstarted" {
		t.Fatalf("associated statuses: %#v", seen)
	}
	if _, ok := seen[outside.ID]; ok {
		t.Fatal("unassociated issue leaked into release query")
	}

	unscoped := requestJSON[store.IssueRecordPage](t, handler, http.MethodGet, "/api/issue-records?limit=1", nil, http.StatusOK)
	if unscoped.NextCursor == "" {
		t.Fatal("expected unscoped cursor")
	}
	requestJSON[map[string]any](t, handler, http.MethodGet, "/api/issue-records?releaseId="+release.ID+"&cursor="+unscoped.NextCursor, nil, http.StatusBadRequest)

	groups := requestJSON[struct {
		Groups []store.IssueRecordGroup `json:"groups"`
	}](t, handler, http.MethodGet, "/api/issue-records/groups?releaseId="+release.ID+"&groupBy=none", nil, http.StatusOK)
	if len(groups.Groups) != 1 || groups.Groups[0].Count != 3 {
		t.Fatalf("release groups: %#v", groups)
	}
}
