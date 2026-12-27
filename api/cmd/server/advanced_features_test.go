package main

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"mime/multipart"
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

func TestProjectUpdateReminderLifecycle(t *testing.T) {
	repository, err := store.OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repository.Close()
	svc := &server{store: repository, uploadPath: t.TempDir(), authDisabled: true}
	handler := newHandler(svc)
	bootstrap := requestJSON[domain.Bootstrap](t, handler, http.MethodGet, "/api/bootstrap", nil, http.StatusOK)
	project := bootstrap.Projects[0]
	requestJSON[map[string]any](t, handler, http.MethodPut, "/api/project-update-settings", map[string]any{"cadenceDays": 1}, http.StatusOK)
	if err := repository.MutateWorkspace(store.WithColdWork(context.Background(), "workspace fixture"), bootstrap.Workspace.URLKey, "test.project_aged", project.ID, nil, func(data *domain.Bootstrap) error {
		for index := range data.Projects {
			if data.Projects[index].ID == project.ID {
				data.Projects[index].CreatedAt = time.Now().UTC().Add(-72 * time.Hour)
				data.Projects[index].Health = "onTrack"
			}
		}
		delete(data.ProjectUpdates, project.ID)
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	if err := svc.processDueDeliveries(store.WithColdWork(t.Context(), "delivery-scheduler"), now); err != nil {
		t.Fatal(err)
	}
	bootstrap = requestJSON[domain.Bootstrap](t, handler, http.MethodGet, "/api/bootstrap", nil, http.StatusOK)
	reminders := slices.DeleteFunc(append([]domain.Notification{}, bootstrap.Notifications...), func(item domain.Notification) bool {
		return item.ProjectID != project.ID || item.Type != "projectUpdateReminder"
	})
	if len(reminders) == 0 || reminders[0].Category != "reminders" || reminders[0].ArchivedAt != nil {
		t.Fatalf("missing project update reminder was not generated: %#v", reminders)
	}
	reminderCount := len(reminders)
	if err := svc.processDueDeliveries(store.WithColdWork(t.Context(), "delivery-scheduler"), now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	bootstrap = requestJSON[domain.Bootstrap](t, handler, http.MethodGet, "/api/bootstrap", nil, http.StatusOK)
	if count := len(slices.DeleteFunc(append([]domain.Notification{}, bootstrap.Notifications...), func(item domain.Notification) bool {
		return item.ProjectID != project.ID || item.Type != "projectUpdateReminder"
	})); count != reminderCount {
		t.Fatalf("project update reminder was duplicated: %d", count)
	}
	requestJSON[domain.ProjectUpdate](t, handler, http.MethodPost, "/api/projects/"+project.ID+"/updates", map[string]any{"body": "Update posted after reminder"}, http.StatusCreated)
	bootstrap = requestJSON[domain.Bootstrap](t, handler, http.MethodGet, "/api/bootstrap", nil, http.StatusOK)
	projectIndex := slices.IndexFunc(bootstrap.Projects, func(item domain.Project) bool { return item.ID == project.ID })
	if projectIndex < 0 {
		t.Fatalf("posting a project update lost its records: project=%d", projectIndex)
	}
	if bootstrap.Projects[projectIndex].Health != "onTrack" {
		t.Fatalf("posting a project update did not resolve its reminder: project=%#v", bootstrap.Projects[projectIndex])
	}
	// The full bootstrap only streams live notifications; the resolved
	// reminder is archived and therefore served by the inbox history only.
	if slices.ContainsFunc(bootstrap.Notifications, func(item domain.Notification) bool {
		return item.ProjectID == project.ID && item.Type == "projectUpdateReminder"
	}) {
		t.Fatalf("archived project update reminder leaked into the bootstrap: %#v", bootstrap.Notifications)
	}
	history, err := repository.QueryNotifications(context.Background(), store.NotificationQuery{
		Workspace: bootstrap.Workspace.URLKey, UserID: bootstrap.Viewer.ID, IncludeArchived: true, IncludeDeleted: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	reminderIndex := slices.IndexFunc(history.Notifications, func(item domain.Notification) bool {
		return item.ProjectID == project.ID && item.Type == "projectUpdateReminder"
	})
	if reminderIndex < 0 || history.Notifications[reminderIndex].ArchivedAt == nil {
		t.Fatalf("posting a project update did not archive its reminder: %#v", history.Notifications)
	}
}

func TestDocumentHistoryProjectAssociationAndTrashRestore(t *testing.T) {
	repository, err := store.OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repository.Close()
	handler := newHandler(&server{store: repository, uploadPath: t.TempDir(), authDisabled: true})
	bootstrap := requestJSON[domain.Bootstrap](t, handler, http.MethodGet, "/api/bootstrap", nil, http.StatusOK)
	project := bootstrap.Projects[0]
	issue := bootstrap.Issues[0]

	document := requestJSON[domain.Document](t, handler, http.MethodPost, "/api/documents", map[string]any{
		"title": "Advanced document", "icon": "Page", "color": "#8b8b90", "content": "First version", "projectIds": []string{project.ID}, "issueId": issue.ID,
	}, http.StatusCreated)
	if document.IssueID != issue.ID || document.Icon != "Page" || document.Color != "#8b8b90" {
		t.Fatalf("document issue association = %q, want %q", document.IssueID, issue.ID)
	}
	// The issue's team is inherited as scope; the document's own teams and
	// its default workspace grant are left as they are.
	if !slices.Contains(document.InheritedTeamIDs, issue.Team.ID) || len(document.TeamIDs) != 0 || !slices.ContainsFunc(document.Permissions, func(permission domain.DocumentPermission) bool {
		return permission.SubjectType == "workspace" && permission.Role == "editor"
	}) {
		t.Fatalf("issue-linked document scope: teams=%v inherited=%v permissions=%#v", document.TeamIDs, document.InheritedTeamIDs, document.Permissions)
	}
	requestJSON[any](t, handler, http.MethodDelete, "/api/subscriptions/document/"+document.ID, nil, http.StatusNoContent)
	bootstrap = requestJSON[domain.Bootstrap](t, handler, http.MethodGet, "/api/bootstrap", nil, http.StatusOK)
	unsubscribedIndex := slices.IndexFunc(bootstrap.Documents, func(item domain.Document) bool { return item.ID == document.ID })
	if unsubscribedIndex < 0 || slices.Contains(bootstrap.Documents[unsubscribedIndex].SubscriberIDs, bootstrap.Viewer.ID) {
		t.Fatalf("unsubscribing did not persist on the document: %#v", bootstrap.Documents)
	}
	requestJSON[domain.Subscription](t, handler, http.MethodPut, "/api/subscriptions/document/"+document.ID, nil, http.StatusOK)
	document = requestJSON[domain.Document](t, handler, http.MethodPatch, "/api/documents/"+document.ID, map[string]any{"icon": "BookOpen", "color": "#eb5757"}, http.StatusOK)
	if document.Icon != "BookOpen" || document.Color != "#eb5757" {
		t.Fatalf("document visual did not persist: %#v", document)
	}
	bootstrap = requestJSON[domain.Bootstrap](t, handler, http.MethodGet, "/api/bootstrap", nil, http.StatusOK)
	if !slices.ContainsFunc(bootstrap.Documents, func(item domain.Document) bool {
		return item.ID == document.ID && item.IssueID == issue.ID && item.Icon == "BookOpen" && item.Color == "#eb5757" && slices.Contains(item.SubscriberIDs, bootstrap.Viewer.ID)
	}) {
		t.Fatal("document issue association did not survive bootstrap")
	}
	if !projectHasResource(bootstrap.Projects, project.ID, document.ID) {
		t.Fatal("creating an associated document did not add the project resource")
	}

	document = requestJSON[domain.Document](t, handler, http.MethodPatch, "/api/documents/"+document.ID, map[string]any{
		"title": "Renamed document", "content": "Second version", "projectIds": []string{},
	}, http.StatusOK)
	// History stores post-update snapshots: the newest version is the
	// current state; the first edit also keeps the body it replaced.
	if len(document.Revisions) != 2 || document.Revisions[0].Content != "Second version" || document.Revisions[0].Title != "Renamed document" || document.Revisions[1].Content != "First version" || document.Revisions[1].Title != "Advanced document" {
		t.Fatalf("document revision was not recorded: %#v", document.Revisions)
	}
	bootstrap = requestJSON[domain.Bootstrap](t, handler, http.MethodGet, "/api/bootstrap", nil, http.StatusOK)
	if projectHasResource(bootstrap.Projects, project.ID, document.ID) {
		t.Fatal("removing a project association left a stale project resource")
	}

	document = requestJSON[domain.Document](t, handler, http.MethodPatch, "/api/documents/"+document.ID, map[string]any{"projectIds": []string{project.ID}}, http.StatusOK)
	requestJSON[any](t, handler, http.MethodDelete, "/api/documents/"+document.ID, nil, http.StatusNoContent)
	bootstrap = requestJSON[domain.Bootstrap](t, handler, http.MethodGet, "/api/bootstrap", nil, http.StatusOK)
	trashIndex := slices.IndexFunc(bootstrap.Trash, func(item domain.TrashEntry) bool { return item.ResourceID == document.ID })
	if trashIndex < 0 {
		t.Fatal("deleted document was not retained in recently deleted")
	}
	requestJSON[domain.Document](t, handler, http.MethodPost, "/api/trash/"+bootstrap.Trash[trashIndex].ID+"/restore", nil, http.StatusOK)
	bootstrap = requestJSON[domain.Bootstrap](t, handler, http.MethodGet, "/api/bootstrap", nil, http.StatusOK)
	if !slices.ContainsFunc(bootstrap.Documents, func(item domain.Document) bool { return item.ID == document.ID }) || !projectHasResource(bootstrap.Projects, project.ID, document.ID) {
		t.Fatal("restoring a document did not restore the document and project resource")
	}
}

func TestInitiativeDocumentResourceCreatesRealDocumentBinding(t *testing.T) {
	repository, err := store.OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repository.Close()
	handler := newHandler(&server{store: repository, uploadPath: t.TempDir(), authDisabled: true})
	bootstrap := requestJSON[domain.Bootstrap](t, handler, http.MethodGet, "/api/bootstrap", nil, http.StatusOK)
	var initiative domain.Initiative
	if len(bootstrap.Initiatives) > 0 {
		initiative = bootstrap.Initiatives[0]
	} else {
		initiative = requestJSON[domain.Initiative](t, handler, http.MethodPost, "/api/initiatives", map[string]any{"name": "Resource initiative"}, http.StatusCreated)
	}
	document := requestJSON[domain.Document](t, handler, http.MethodPost, "/api/documents", map[string]any{"title": "Initiative brief"}, http.StatusCreated)
	resource := requestJSON[domain.InitiativeResource](t, handler, http.MethodPost, "/api/initiatives/"+initiative.ID+"/resources", map[string]any{"type": "document", "documentId": document.ID}, http.StatusCreated)
	if resource.DocumentID != document.ID || resource.URL != "/"+bootstrap.Workspace.URLKey+"/document/"+document.SlugID || resource.Title != document.Title {
		t.Fatalf("document resource was not bound to the document: %#v", resource)
	}
}

func TestDocumentCommentThreads(t *testing.T) {
	repository, err := store.OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repository.Close()
	handler := newHandler(&server{store: repository, uploadPath: t.TempDir(), authDisabled: true})
	document := requestJSON[domain.Document](t, handler, http.MethodPost, "/api/documents", map[string]any{"title": "Commented doc"}, http.StatusCreated)
	comment := requestJSON[domain.Comment](t, handler, http.MethodPost, "/api/documents/"+document.ID+"/comments", map[string]any{"body": "Top-level"}, http.StatusCreated)
	if comment.ParentID != nil || comment.Version != 1 {
		t.Fatalf("unexpected root comment: %#v", comment)
	}
	reply := requestJSON[domain.Comment](t, handler, http.MethodPost, "/api/documents/"+document.ID+"/comments", map[string]any{"body": "Reply", "parentId": comment.ID}, http.StatusCreated)
	if reply.ParentID == nil || *reply.ParentID != comment.ID {
		t.Fatalf("reply parent = %#v", reply.ParentID)
	}
	edited := requestJSON[domain.Comment](t, handler, http.MethodPatch, "/api/documents/"+document.ID+"/comments/"+comment.ID, map[string]any{"body": "Edited", "expectedVersion": comment.Version}, http.StatusOK)
	if edited.Body != "Edited" || edited.Version != comment.Version+1 {
		t.Fatalf("edited comment = %#v", edited)
	}
	reacted := requestJSON[domain.Comment](t, handler, http.MethodPost, "/api/documents/"+document.ID+"/comments/"+comment.ID+"/reactions", map[string]string{"emoji": "👍"}, http.StatusOK)
	if len(reacted.Reactions["👍"]) != 1 {
		t.Fatalf("reaction missing: %#v", reacted.Reactions)
	}
	requestJSON[any](t, handler, http.MethodDelete, "/api/documents/"+document.ID+"/comments/"+comment.ID, nil, http.StatusNoContent)
	bootstrap := requestJSON[domain.Bootstrap](t, handler, http.MethodGet, "/api/bootstrap", nil, http.StatusOK)
	if len(bootstrap.Comments[document.ID]) != 0 {
		t.Fatalf("deleting root did not delete thread: %#v", bootstrap.Comments[document.ID])
	}
}

func TestDocumentPermissionsAndPresenceEndpoints(t *testing.T) {
	repository, err := store.OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repository.Close()
	handler := newHandler(&server{store: repository, uploadPath: t.TempDir(), authDisabled: true})
	document := requestJSON[domain.Document](t, handler, http.MethodPost, "/api/documents", map[string]any{"title": "Permissions"}, http.StatusCreated)
	permissions := requestJSON[[]domain.DocumentPermission](t, handler, http.MethodGet, "/api/documents/"+document.ID+"/permissions", nil, http.StatusOK)
	// New documents are owned by their creator and editable by everyone who
	// can see them (the workspace for an unscoped document, its teams' members
	// for a team document), like the reference app.
	if len(permissions) != 2 || permissions[0].Role != "owner" || permissions[1].SubjectType != "workspace" || permissions[1].Role != "editor" {
		t.Fatalf("default document permission = %#v", permissions)
	}
	bootstrap := requestJSON[domain.Bootstrap](t, handler, http.MethodGet, "/api/bootstrap", nil, http.StatusOK)
	firstTeam := bootstrap.Teams[0].ID
	teamDocument := requestJSON[domain.Document](t, handler, http.MethodPost, "/api/documents", map[string]any{"title": "Team doc", "teamIds": []string{firstTeam}}, http.StatusCreated)
	if !slices.ContainsFunc(teamDocument.Permissions, func(item domain.DocumentPermission) bool {
		return item.SubjectType == "team" && item.SubjectID == firstTeam && item.Role == "editor"
	}) {
		t.Fatalf("team document grants = %#v", teamDocument.Permissions)
	}
	otherTeam := ""
	for _, team := range bootstrap.Teams {
		if team.ID != firstTeam {
			otherTeam = team.ID
			break
		}
	}
	if otherTeam != "" {
		moved := requestJSON[domain.Document](t, handler, http.MethodPatch, "/api/documents/"+teamDocument.ID, map[string]any{"teamIds": []string{otherTeam}}, http.StatusOK)
		if slices.ContainsFunc(moved.Permissions, func(item domain.DocumentPermission) bool {
			return item.SubjectType == "team" && item.SubjectID == firstTeam
		}) ||
			!slices.ContainsFunc(moved.Permissions, func(item domain.DocumentPermission) bool {
				return item.SubjectType == "team" && item.SubjectID == otherTeam && item.Role == "editor"
			}) {
			t.Fatalf("moving the document did not move its team access: %#v", moved.Permissions)
		}
	}
	permissionPath := "/api/documents/" + document.ID + "/permissions"
	recipient := bootstrap.Users[1].ID
	grants := requestJSON[[]domain.DocumentPermission](t, handler, http.MethodPut, permissionPath, map[string]any{"permissions": []map[string]any{
		{"subjectType": "workspace", "role": "viewer"},
		{"subjectType": "user", "subjectId": recipient, "role": "commenter"},
	}}, http.StatusOK)
	if !slices.ContainsFunc(grants, func(grant domain.DocumentPermission) bool {
		return grant.SubjectID == recipient && grant.Role == "commenter"
	}) {
		t.Fatal("document permissions did not retain the user grant")
	}
	requestJSON[any](t, handler, http.MethodPut, permissionPath, map[string]any{"permissions": []map[string]any{
		{"subjectType": "user", "subjectId": "unknown-user", "role": "viewer"},
	}}, http.StatusBadRequest)
	comments := requestJSON[[]domain.Comment](t, handler, http.MethodGet, "/api/documents/"+document.ID+"/comments", nil, http.StatusOK)
	if comments == nil {
		t.Fatal("document comments endpoint returned null")
	}
	presence := requestJSON[[]domain.Presence](t, handler, http.MethodGet, "/api/realtime/presence", nil, http.StatusOK)
	if presence == nil {
		t.Fatal("presence endpoint returned null")
	}
}

func TestDocumentIndexFiltersAndTeamBinding(t *testing.T) {
	repository, err := store.OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repository.Close()
	handler := newHandler(&server{store: repository, uploadPath: t.TempDir(), authDisabled: true})
	bootstrap := requestJSON[domain.Bootstrap](t, handler, http.MethodGet, "/api/bootstrap", nil, http.StatusOK)
	team := bootstrap.Teams[0]
	visible := requestJSON[domain.Document](t, handler, http.MethodPost, "/api/documents", map[string]any{"title": "Team handbook", "teamIds": []string{team.ID}}, http.StatusCreated)
	requestJSON[domain.Document](t, handler, http.MethodPost, "/api/documents", map[string]any{"title": "Workspace notes"}, http.StatusCreated)
	requestJSON[domain.Document](t, handler, http.MethodPatch, "/api/documents/"+visible.ID, map[string]any{"archived": true}, http.StatusOK)
	var current []domain.Document
	current = requestJSON[[]domain.Document](t, handler, http.MethodGet, "/api/documents?teamId="+team.ID, nil, http.StatusOK)
	if len(current) != 0 {
		t.Fatalf("archived document leaked into default team index: %#v", current)
	}
	current = requestJSON[[]domain.Document](t, handler, http.MethodGet, "/api/documents?teamId="+team.ID+"&archived=all", nil, http.StatusOK)
	if len(current) != 1 || current[0].ID != visible.ID {
		t.Fatalf("team document archive filter = %#v", current)
	}
	current = requestJSON[[]domain.Document](t, handler, http.MethodGet, "/api/documents?q=workspace", nil, http.StatusOK)
	if len(current) != 1 || current[0].Title != "Workspace notes" {
		t.Fatalf("document search index = %#v", current)
	}
}

func TestDocumentTemplateCRUDAndApplication(t *testing.T) {
	repository, err := store.OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repository.Close()
	handler := newHandler(&server{store: repository, uploadPath: t.TempDir(), authDisabled: true})
	bootstrap := requestJSON[domain.Bootstrap](t, handler, http.MethodGet, "/api/bootstrap", nil, http.StatusOK)
	team := bootstrap.Teams[0]
	template := requestJSON[domain.DocumentTemplate](t, handler, http.MethodPost, "/api/document-templates", map[string]any{
		"teamId": team.ID, "name": "Decision record", "title": "Architecture decision", "content": "Context\n\nDecision", "icon": "BookOpen", "color": "#5e6ad2",
	}, http.StatusCreated)
	if template.ID == "" || template.TeamID != team.ID || template.Color != "#5e6ad2" {
		t.Fatalf("document template was not created: %#v", template)
	}
	document := requestJSON[domain.Document](t, handler, http.MethodPost, "/api/documents", map[string]any{"templateId": template.ID}, http.StatusCreated)
	if document.Title != "Architecture decision" || document.Content != "Context\n\nDecision" || !slices.Contains(document.TeamIDs, team.ID) || document.Icon != "BookOpen" || document.Color != "#5e6ad2" {
		t.Fatalf("document did not apply template defaults: %#v", document)
	}
	requestJSON[any](t, handler, http.MethodPatch, "/api/document-templates/"+template.ID, map[string]any{"color": "purple"}, http.StatusBadRequest)
	template = requestJSON[domain.DocumentTemplate](t, handler, http.MethodPatch, "/api/document-templates/"+template.ID, map[string]any{"name": "Updated decision record"}, http.StatusOK)
	if template.Name != "Updated decision record" {
		t.Fatalf("document template was not updated: %#v", template)
	}
	requestJSON[any](t, handler, http.MethodDelete, "/api/document-templates/"+template.ID, nil, http.StatusNoContent)
	bootstrap = requestJSON[domain.Bootstrap](t, handler, http.MethodGet, "/api/bootstrap", nil, http.StatusOK)
	if slices.ContainsFunc(bootstrap.DocumentTemplates, func(item domain.DocumentTemplate) bool { return item.ID == template.ID }) {
		t.Fatal("document template was not deleted")
	}
}

func TestTemplatesAskApprovalSLAAndUnifiedUserState(t *testing.T) {
	repository, err := store.OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repository.Close()
	handler := newHandler(&server{store: repository, uploadPath: t.TempDir(), authDisabled: true})
	bootstrap := requestJSON[domain.Bootstrap](t, handler, http.MethodGet, "/api/bootstrap", nil, http.StatusOK)
	team, project := bootstrap.Teams[0], bootstrap.Projects[0]
	issueLabelIndex := slices.IndexFunc(bootstrap.Labels, func(label domain.IssueLabel) bool { return labelResourceType(label) == "issue" })
	projectLabelIndex := slices.IndexFunc(bootstrap.Labels, func(label domain.IssueLabel) bool { return labelResourceType(label) == "project" })
	if issueLabelIndex < 0 || projectLabelIndex < 0 {
		t.Fatal("seed needs issue and project labels")
	}
	issueLabel, projectLabel := bootstrap.Labels[issueLabelIndex], bootstrap.Labels[projectLabelIndex]
	states := statesForTeam(&bootstrap, team.ID)
	if len(states) == 0 {
		t.Fatal("seed team has no workflow states")
	}
	state := states[0]

	projectTemplate := requestJSON[domain.ProjectTemplate](t, handler, http.MethodPost, "/api/project-templates", map[string]any{
		"name": "Launch template", "summary": "Template summary", "description": "Template body", "statusId": bootstrap.ProjectStatuses[0].ID,
		"priority": 2, "teamIds": []string{team.ID}, "labelIds": []string{projectLabel.ID}, "color": "#d15f5f", "icon": "◇",
	}, http.StatusCreated)
	createdProject := requestJSON[domain.Project](t, handler, http.MethodPost, "/api/projects", map[string]any{"templateId": projectTemplate.ID}, http.StatusCreated)
	if createdProject.Name != projectTemplate.Name || createdProject.Summary != projectTemplate.Summary || createdProject.Priority != 2 || !slices.Contains(createdProject.LabelIDs, projectLabel.ID) {
		t.Fatalf("project template was not applied: %#v", createdProject)
	}

	issueTemplate := requestJSON[domain.IssueTemplate](t, handler, http.MethodPost, "/api/teams/"+team.ID+"/templates", map[string]any{
		"name": "Approved request", "body": "Template issue body", "stateId": state.ID, "priority": 2, "projectId": project.ID, "labelIds": []string{issueLabel.ID},
	}, http.StatusCreated)
	ask := requestJSON[domain.Ask](t, handler, http.MethodPost, "/api/asks", map[string]any{
		"title": "Customer ask", "teamId": team.ID, "templateId": issueTemplate.ID,
	}, http.StatusCreated)
	ask = requestJSON[domain.Ask](t, handler, http.MethodPost, "/api/asks/"+ask.ID+"/decision", map[string]any{"decision": "approved", "note": "Ready"}, http.StatusOK)
	if ask.IssueID == "" || ask.Status != "approved" || len(ask.Approvals) != 1 {
		t.Fatalf("ask approval did not create an issue: %#v", ask)
	}
	bootstrap = requestJSON[domain.Bootstrap](t, handler, http.MethodGet, "/api/bootstrap", nil, http.StatusOK)
	approvedIssue := findIssue(t, bootstrap.Issues, ask.IssueID)
	if approvedIssue.Description != issueTemplate.Body || approvedIssue.Project == nil || approvedIssue.Project.ID != project.ID || !slices.ContainsFunc(approvedIssue.Labels, func(item domain.IssueLabel) bool { return item.ID == issueLabel.ID }) {
		t.Fatalf("approved ask did not apply its issue template: %#v", approvedIssue)
	}

	rule := requestJSON[domain.SLARule](t, handler, http.MethodPost, "/api/sla-rules", map[string]any{
		"name": "Priority response", "teamIds": []string{team.ID}, "filters": map[string]any{"priority": "2"}, "targetMinutes": 60, "pauseStatuses": []string{state.ID},
	}, http.StatusCreated)
	bootstrap = requestJSON[domain.Bootstrap](t, handler, http.MethodGet, "/api/bootstrap", nil, http.StatusOK)
	issueSLAIndex := slices.IndexFunc(bootstrap.IssueSLAs, func(item domain.IssueSLA) bool { return item.IssueID == ask.IssueID && item.RuleID == rule.ID })
	if issueSLAIndex < 0 || bootstrap.IssueSLAs[issueSLAIndex].Status != "paused" {
		t.Fatalf("matching SLA did not start paused for a pause status: %#v", bootstrap.IssueSLAs)
	}

	draft := requestJSON[domain.Draft](t, handler, http.MethodPost, "/api/drafts", map[string]any{"type": "issue", "title": "Cross-device draft", "body": "Draft body"}, http.StatusCreated)
	draft = requestJSON[domain.Draft](t, handler, http.MethodPatch, "/api/drafts/"+draft.ID, map[string]any{"body": "Updated draft body"}, http.StatusOK)
	if draft.Body != "Updated draft body" {
		t.Fatal("draft update did not persist")
	}
	loopDraft := requestJSON[domain.Draft](t, handler, http.MethodPost, "/api/drafts", map[string]any{"type": "loop", "title": "Automation draft", "body": "Review issues", "metadata": map[string]any{"level": "workspace", "triggerType": "schedule"}}, http.StatusCreated)
	if loopDraft.Type != "loop" || loopDraft.Title != "Automation draft" {
		t.Fatalf("loop draft was not persisted: %#v", loopDraft)
	}
	projectUpdateDraft := requestJSON[domain.Draft](t, handler, http.MethodPost, "/api/drafts", map[string]any{
		"type": "projectUpdate", "resourceId": project.ID, "title": "Project update draft", "body": "Progress is on track",
	}, http.StatusCreated)
	if projectUpdateDraft.Type != "project_update" || projectUpdateDraft.ResourceID != project.ID {
		t.Fatalf("project update draft was not normalized: %#v", projectUpdateDraft)
	}
	if len(bootstrap.Initiatives) > 0 {
		initiativeDraft := requestJSON[domain.Draft](t, handler, http.MethodPost, "/api/drafts", map[string]any{
			"type": "initiative_update", "resourceId": bootstrap.Initiatives[0].ID, "body": "Initiative update in progress",
		}, http.StatusCreated)
		if initiativeDraft.Type != "initiative_update" {
			t.Fatalf("initiative update draft was not persisted: %#v", initiativeDraft)
		}
	}
	projectCommentDraft := requestJSON[domain.Draft](t, handler, http.MethodPost, "/api/drafts", map[string]any{
		"type": "comment", "resourceId": project.ID, "body": "A project comment in progress", "metadata": map[string]any{"resourceType": "project"},
	}, http.StatusCreated)
	if projectCommentDraft.Type != "comment" {
		t.Fatalf("project comment draft was not persisted: %#v", projectCommentDraft)
	}
	requestJSON[any](t, handler, http.MethodPost, "/api/drafts", map[string]any{"type": "unknown", "title": "Invalid draft"}, http.StatusBadRequest)
	requestJSON[any](t, handler, http.MethodPost, "/api/drafts", map[string]any{"type": "comment", "resourceId": "missing-issue", "body": "Orphan comment"}, http.StatusBadRequest)
	favoriteA := requestJSON[domain.Favorite](t, handler, http.MethodPut, "/api/favorites/project/"+project.ID, nil, http.StatusOK)
	favoriteB := requestJSON[domain.Favorite](t, handler, http.MethodPut, "/api/favorites/project/"+project.ID, nil, http.StatusOK)
	if favoriteA.ID != favoriteB.ID {
		t.Fatal("favorite endpoint created duplicates")
	}
	folder := requestJSON[domain.FavoriteFolder](t, handler, http.MethodPost, "/api/favorite-folders", map[string]any{"name": "Planning"}, http.StatusCreated)
	favoriteA = requestJSON[domain.Favorite](t, handler, http.MethodPatch, "/api/favorites/project/"+project.ID, map[string]any{"folderId": folder.ID, "position": 4.5}, http.StatusOK)
	if favoriteA.FolderID != folder.ID || favoriteA.Position != 4.5 {
		t.Fatalf("favorite move = %#v", favoriteA)
	}
	teamFavorite := requestJSON[domain.Favorite](t, handler, http.MethodPut, "/api/favorites/team/"+team.ID, nil, http.StatusOK)
	if teamFavorite.ResourceType != "team" || teamFavorite.ResourceID != team.ID {
		t.Fatalf("team favorite = %#v", teamFavorite)
	}
	document := requestJSON[domain.Document](t, handler, http.MethodPost, "/api/documents", map[string]any{"title": "Favorite lifecycle"}, http.StatusCreated)
	requestJSON[domain.Favorite](t, handler, http.MethodPut, "/api/favorites/document/"+document.ID, nil, http.StatusOK)
	bootstrap = requestJSON[domain.Bootstrap](t, handler, http.MethodGet, "/api/bootstrap", nil, http.StatusOK)
	documentIndex := slices.IndexFunc(bootstrap.Documents, func(item domain.Document) bool { return item.ID == document.ID })
	if documentIndex < 0 || !bootstrap.Documents[documentIndex].Favorite {
		t.Fatalf("generic favorite did not update document state: %#v", bootstrap.Documents)
	}
	requestJSON[any](t, handler, http.MethodDelete, "/api/favorites/document/"+document.ID, nil, http.StatusNoContent)
	bootstrap = requestJSON[domain.Bootstrap](t, handler, http.MethodGet, "/api/bootstrap", nil, http.StatusOK)
	documentIndex = slices.IndexFunc(bootstrap.Documents, func(item domain.Document) bool { return item.ID == document.ID })
	if documentIndex < 0 || bootstrap.Documents[documentIndex].Favorite || slices.ContainsFunc(bootstrap.Favorites, func(item domain.Favorite) bool {
		return item.ResourceType == "document" && item.ResourceID == document.ID
	}) {
		t.Fatalf("generic unfavorite did not clear document state: document=%#v favorites=%#v", bootstrap.Documents[documentIndex], bootstrap.Favorites)
	}
	requestJSON[domain.Favorite](t, handler, http.MethodPut, "/api/favorites/document/"+document.ID, nil, http.StatusOK)
	requestJSON[any](t, handler, http.MethodDelete, "/api/documents/"+document.ID, nil, http.StatusNoContent)
	bootstrap = requestJSON[domain.Bootstrap](t, handler, http.MethodGet, "/api/bootstrap", nil, http.StatusOK)
	if slices.ContainsFunc(bootstrap.Favorites, func(item domain.Favorite) bool {
		return item.ResourceType == "document" && item.ResourceID == document.ID
	}) {
		t.Fatalf("deleted document favorite remains: %#v", bootstrap.Favorites)
	}
	folder = requestJSON[domain.FavoriteFolder](t, handler, http.MethodPatch, "/api/favorite-folders/"+folder.ID, map[string]any{"name": "Roadmap", "position": 2}, http.StatusOK)
	if folder.Name != "Roadmap" || folder.Position != 2 {
		t.Fatalf("favorite folder update = %#v", folder)
	}
	requestJSON[any](t, handler, http.MethodDelete, "/api/favorite-folders/"+folder.ID, nil, http.StatusNoContent)
	bootstrap = requestJSON[domain.Bootstrap](t, handler, http.MethodGet, "/api/bootstrap", nil, http.StatusOK)
	if len(bootstrap.FavoriteFolders) != 0 || slices.ContainsFunc(bootstrap.Favorites, func(item domain.Favorite) bool { return item.ID == favoriteA.ID && item.FolderID != "" }) {
		t.Fatalf("favorite folder deletion did not preserve root favorites: folders=%#v favorites=%#v", bootstrap.FavoriteFolders, bootstrap.Favorites)
	}
	subscriptionA := requestJSON[domain.Subscription](t, handler, http.MethodPut, "/api/subscriptions/project/"+project.ID, nil, http.StatusOK)
	subscriptionB := requestJSON[domain.Subscription](t, handler, http.MethodPut, "/api/subscriptions/project/"+project.ID, nil, http.StatusOK)
	if subscriptionA.ID != subscriptionB.ID {
		t.Fatal("subscription endpoint created duplicates")
	}
	subscriptionC := requestJSON[domain.Subscription](t, handler, http.MethodPut, "/api/subscriptions/project/"+project.ID, map[string]any{"events": []string{"project-added"}}, http.StatusOK)
	if subscriptionC.ID != subscriptionA.ID || !slices.Equal(subscriptionC.Events, []string{"project-added"}) {
		t.Fatalf("subscription event update = %#v", subscriptionC)
	}
	customer := requestJSON[domain.Customer](t, handler, http.MethodPost, "/api/customers", map[string]any{"name": "Attachment customer"}, http.StatusCreated)
	request := requestJSON[domain.CustomerRequest](t, handler, http.MethodPost, "/api/customer-requests", map[string]any{"customerId": customer.ID, "body": "Attachment request"}, http.StatusCreated)
	attachment := uploadCustomerRequestAttachmentForTest(t, handler, request.ID, "evidence.txt", "customer evidence")
	bootstrap = requestJSON[domain.Bootstrap](t, handler, http.MethodGet, "/api/bootstrap", nil, http.StatusOK)
	requestIndex := slices.IndexFunc(bootstrap.CustomerRequests, func(item domain.CustomerRequest) bool { return item.ID == request.ID })
	if requestIndex < 0 || len(bootstrap.CustomerRequests[requestIndex].Attachments) != 1 || bootstrap.CustomerRequests[requestIndex].Attachments[0].ID != attachment.ID {
		t.Fatalf("customer request attachment was not persisted: %#v", bootstrap.CustomerRequests)
	}
	requestJSON[any](t, handler, http.MethodDelete, "/api/customer-requests/"+request.ID+"/attachments/"+attachment.ID, nil, http.StatusNoContent)
}

func TestImportMappingAndBackgroundExport(t *testing.T) {
	repository, err := store.OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repository.Close()
	handler := newHandler(&server{store: repository, uploadPath: t.TempDir(), authDisabled: true})
	bootstrap := requestJSON[domain.Bootstrap](t, handler, http.MethodGet, "/api/bootstrap", nil, http.StatusOK)
	team, project, label, user := bootstrap.Teams[0], bootstrap.Projects[0], bootstrap.Labels[0], bootstrap.Users[0]
	state := statesForTeam(&bootstrap, team.ID)[0]
	csvBody := "Title,Description,Priority,Status,Assignee,Labels,Project,Due Date\nImported workflow,Imported body,High," + state.Name + "," + user.Email + "," + label.Name + "," + project.Name + ",2026-09-30\n"
	job := previewImportRequest(t, handler, "issues.csv", csvBody)
	commitPath := "/api/imports/" + job.ID + "/commit"
	input := string(mustJSON(t, map[string]any{
		"teamId":  team.ID,
		"mapping": map[string]string{"title": "Title", "description": "Description", "priority": "Priority", "status": "Status", "assignee": "Assignee", "labels": "Labels", "project": "Project", "dueDate": "Due Date"},
	}))
	malformed := httptest.NewRecorder()
	handler.ServeHTTP(malformed, httptest.NewRequest(http.MethodPost, commitPath, strings.NewReader(input+"{")))
	if malformed.Code != http.StatusBadRequest {
		t.Fatalf("malformed import was queued: %d", malformed.Code)
	}
	assertInvalidAuthorizationBody(t, malformed.Body.Bytes())
	accepted := httptest.NewRecorder()
	handler.ServeHTTP(accepted, httptest.NewRequest(http.MethodPost, commitPath, strings.NewReader(strings.Repeat(" ", 1<<20)+input)))
	if accepted.Code != http.StatusAccepted {
		t.Fatalf("large import was refused: %d %s", accepted.Code, accepted.Body)
	}
	job = waitForImport(t, handler, job.ID)
	if job.Status != "completed" || job.Imported != 1 || len(job.Errors) != 0 {
		t.Fatalf("import did not complete: %#v", job)
	}
	bootstrap = requestJSON[domain.Bootstrap](t, handler, http.MethodGet, "/api/bootstrap", nil, http.StatusOK)
	importedIndex := slices.IndexFunc(bootstrap.Issues, func(item domain.Issue) bool { return item.Title == "Imported workflow" })
	if importedIndex < 0 {
		t.Fatal("imported issue was not persisted")
	}
	imported := bootstrap.Issues[importedIndex]
	if imported.Priority != 2 || imported.State.ID != state.ID || imported.Assignee == nil || imported.Assignee.ID != user.ID || imported.Project == nil || imported.Project.ID != project.ID || len(imported.Labels) != 1 || imported.DueDate == nil || *imported.DueDate != "2026-09-30" {
		t.Fatalf("mapped import fields were not applied: %#v", imported)
	}
	invalidJob := previewImportRequest(t, handler, "invalid.csv", "Title,Priority,Status,Assignee,Labels,Project,Due Date\nNeeds review,Maximum,Unknown state,nobody@example.com,Unknown label,Unknown project,09/30/2026\n")
	requestJSON[domain.ImportJob](t, handler, http.MethodPost, "/api/imports/"+invalidJob.ID+"/commit", map[string]any{
		"teamId":  team.ID,
		"mapping": map[string]string{"title": "Title", "priority": "Priority", "status": "Status", "assignee": "Assignee", "labels": "Labels", "project": "Project", "dueDate": "Due Date"},
	}, http.StatusAccepted)
	invalidJob = waitForImport(t, handler, invalidJob.ID)
	if invalidJob.Imported != 1 || len(invalidJob.Errors) != 4 {
		t.Fatalf("unmatched import values were not reported: %#v", invalidJob)
	}

	export := requestJSON[domain.ExportJob](t, handler, http.MethodPost, "/api/exports", map[string]any{"format": "json"}, http.StatusAccepted)
	deadline := time.Now().Add(2 * time.Second)
	for export.Status != "completed" && time.Now().Before(deadline) {
		time.Sleep(25 * time.Millisecond)
		bootstrap = requestJSON[domain.Bootstrap](t, handler, http.MethodGet, "/api/bootstrap", nil, http.StatusOK)
		index := slices.IndexFunc(bootstrap.ExportJobs, func(item domain.ExportJob) bool { return item.ID == export.ID })
		if index >= 0 {
			export = bootstrap.ExportJobs[index]
		}
	}
	if export.Status != "completed" || export.Filename == "" {
		t.Fatalf("background export did not complete: %#v", export)
	}
	req := httptest.NewRequest(http.MethodGet, "/api/exports/"+export.ID+"/download", nil)
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusOK || !strings.Contains(recorder.Header().Get("Content-Disposition"), export.Filename) {
		t.Fatalf("export download failed: status=%d headers=%v body=%s", recorder.Code, recorder.Header(), recorder.Body.String())
	}
	var payload map[string]json.RawMessage
	if err := json.Unmarshal(recorder.Body.Bytes(), &payload); err != nil || len(payload["issues"]) == 0 || len(payload["documents"]) == 0 {
		t.Fatalf("export package is incomplete: keys=%v error=%v", payload, err)
	}
}

func TestCSVExportUsesIssueSchema(t *testing.T) {
	repository, err := store.OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repository.Close()
	handler := newHandler(&server{store: repository, uploadPath: t.TempDir(), authDisabled: true})
	export := requestJSON[domain.ExportJob](t, handler, http.MethodPost, "/api/exports", map[string]any{"format": "csv"}, http.StatusAccepted)
	deadline := time.Now().Add(2 * time.Second)
	for export.Status != "completed" && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
		bootstrap := requestJSON[domain.Bootstrap](t, handler, http.MethodGet, "/api/bootstrap", nil, http.StatusOK)
		if index := slices.IndexFunc(bootstrap.ExportJobs, func(item domain.ExportJob) bool { return item.ID == export.ID }); index >= 0 {
			export = bootstrap.ExportJobs[index]
		}
	}
	recorder := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/exports/"+export.ID+"/download", nil)
	handler.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusOK {
		t.Fatalf("CSV export failed: %d %s", recorder.Code, recorder.Body.String())
	}
	rows, err := csv.NewReader(strings.NewReader(recorder.Body.String())).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"ID", "Team", "Title", "Description", "Status", "Estimate", "Priority", "Project ID", "Project", "Creator", "Assignee", "Labels", "Cycle Number", "Cycle Name", "Cycle Start", "Cycle End", "Created", "Updated", "Started", "Triaged", "Completed", "Canceled", "Archived", "Due Date", "Parent issue", "Initiatives", "Project Milestone ID", "Project Milestone", "SLA Status"}
	if len(rows) < 2 || !slices.Equal(rows[0], want) {
		t.Fatalf("unexpected CSV schema: %#v", rows)
	}
}

func TestImportRetryAndIntegrationOAuthLifecycle(t *testing.T) {
	enableConnectorSecrets(t)
	repository, err := store.OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repository.Close()
	handler := newHandler(&server{store: repository, uploadPath: t.TempDir(), authDisabled: true})
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/token" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"access","refresh_token":"refresh","expires_in":3600}`))
	}))
	defer provider.Close()
	bootstrap := requestJSON[domain.Bootstrap](t, handler, http.MethodGet, "/api/bootstrap", nil, http.StatusOK)
	team := bootstrap.Teams[0]
	job := previewImportRequest(t, handler, "retry.csv", "Title,Description\n,missing title\n")
	requestJSON[domain.ImportJob](t, handler, http.MethodPost, "/api/imports/"+job.ID+"/commit", map[string]any{
		"teamId": team.ID, "mapping": map[string]string{"title": "Title"},
	}, http.StatusAccepted)
	job = waitForImport(t, handler, job.ID)
	if job.Status != "failed" || job.Progress != 100 || job.Error == "" {
		t.Fatalf("failed import did not expose recoverable state: %#v", job)
	}
	job = requestJSON[domain.ImportJob](t, handler, http.MethodPost, "/api/imports/"+job.ID+"/retry", nil, http.StatusOK)
	if job.Status != "mapping" || job.RetryCount != 1 || job.Progress != 0 {
		t.Fatalf("retry did not reset import state: %#v", job)
	}
	connection := requestJSON[domain.IntegrationConnection](t, handler, http.MethodPut, "/api/integrations/slack", map[string]any{
		"config": map[string]string{"authorizationURL": "https://idp.example.test/authorize", "tokenURL": provider.URL + "/token", "clientID": "flow-client", "redirectURI": "https://flow.example.test/api/integrations/slack/oauth/callback"},
	}, http.StatusOK)
	started := requestJSON[map[string]string](t, handler, http.MethodPost, "/api/integrations/slack/oauth/start", nil, http.StatusOK)
	if started["state"] == "" || !strings.Contains(started["authorizationURL"], "client_id=flow-client") {
		t.Fatalf("OAuth start URL/state missing: %#v", started)
	}
	completed := requestJSON[map[string]string](t, handler, http.MethodGet, "/api/integrations/slack/oauth/callback?workspace="+url.QueryEscape(bootstrap.Workspace.URLKey)+"&state="+url.QueryEscape(started["state"])+"&code=test-code", nil, http.StatusOK)
	if completed["status"] != "connected" || completed["connectionId"] != connection.ID {
		t.Fatalf("OAuth callback did not complete: %#v", completed)
	}
	replayed := requestJSON[map[string]any](t, handler, http.MethodGet, "/api/integrations/slack/oauth/callback?workspace="+url.QueryEscape(bootstrap.Workspace.URLKey)+"&state="+url.QueryEscape(started["state"])+"&code=test-code", nil, http.StatusNotFound)
	_ = replayed
}

func previewImportRequest(t *testing.T, handler http.Handler, filename, content string) domain.ImportJob {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("file", filename)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write([]byte(content)); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/imports/preview", &body)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusCreated {
		t.Fatalf("preview import status %d: %s", recorder.Code, recorder.Body.String())
	}
	var job domain.ImportJob
	if err := json.Unmarshal(recorder.Body.Bytes(), &job); err != nil {
		t.Fatal(err)
	}
	return job
}

func waitForImport(t *testing.T, handler http.Handler, id string) domain.ImportJob {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	var job domain.ImportJob
	for time.Now().Before(deadline) {
		job = requestJSON[domain.ImportJob](t, handler, http.MethodGet, "/api/imports/"+id, nil, http.StatusOK)
		if job.Status == "completed" || job.Status == "failed" || job.Status == "cancelled" {
			return job
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("import job %s did not finish: %#v", id, job)
	return job
}

func uploadCustomerRequestAttachmentForTest(t *testing.T, handler http.Handler, requestID, filename, content string) domain.Attachment {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("file", filename)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write([]byte(content)); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/customer-requests/"+requestID+"/attachments", &body)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusCreated {
		t.Fatalf("customer request attachment status %d: %s", recorder.Code, recorder.Body.String())
	}
	var attachment domain.Attachment
	if err := json.Unmarshal(recorder.Body.Bytes(), &attachment); err != nil {
		t.Fatal(err)
	}
	return attachment
}

func projectHasResource(projects []domain.Project, projectID, resourceID string) bool {
	index := slices.IndexFunc(projects, func(item domain.Project) bool { return item.ID == projectID })
	return index >= 0 && slices.ContainsFunc(projects[index].Resources, func(item domain.ProjectResource) bool { return item.ID == resourceID })
}

func TestWorkspaceUpdateScheduleRemindsProjectLead(t *testing.T) {
	repo, err := store.OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	service := &server{store: repo, authDisabled: true, uploadPath: t.TempDir()}
	handler := newHandler(service)
	data := repo.Bootstrap()
	key := data.Workspace.URLKey
	now := time.Now().UTC().Truncate(time.Hour)
	if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), key, "test.schedule", "", nil, func(next *domain.Bootstrap) error {
		delete(next.Settings, "projectUpdates")
		next.Projects = append(next.Projects, deliveryMaintenanceProject("weekly", next.Viewer, now.Add(-156*time.Hour)))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	requestJSON[any](t, handler, http.MethodPut, "/api/project-update-settings", map[string]any{
		"cadenceDays": 7, "updateDay": (int(now.Add(12*time.Hour).Weekday())+6)%7 + 1, "updateHour": now.Add(12 * time.Hour).Hour(),
	}, http.StatusOK)
	if err := service.maintainAdvancedSchedulesAt(store.WithColdWork(t.Context(), "delivery-scheduler"), key, now); err != nil {
		t.Fatal(err)
	}
	for _, n := range repo.Bootstrap().Notifications {
		if n.ProjectID == "weekly" && n.Type == "projectUpdateDueReminder" && n.RecipientID == data.Viewer.ID && n.ArchivedAt == nil {
			return
		}
	}
	t.Fatal("expected a reminder for the project lead before the weekly update")
}
