package main

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// Comment writes and their domain events. Every write path (the REST routes,
// MCP and the agent tools built on it, chat thread replies, which call the
// REST route) records a comment write under the event its resource's REST
// route uses, with the resource as the aggregate and the comment's ID in the
// payload:
//
//	issue (and milestone)  comment.created / comment.updated / comment.deleted
//	project                project.commented / project.comment_updated / project.comment_deleted
//	initiative             initiative.commented / initiative.comment_updated / initiative.comment_deleted
//	document               document.comment_created / document.comment_updated / document.comment_deleted
//	project update         project.update_commented / project.update_comment_updated / project.update_comment_deleted
//	initiative update      initiative.update_commented / initiative.update_comment_updated / initiative.update_comment_deleted
//
// A reply is a created comment with its parent comment in the payload. The
// consumers (chat group sync, webhooks, realtime, Slack, loops) key on
// these names and read the comment through the aggregate.

// commentEventPayload is the payload of a comment write recorded by MCP. The
// REST routes record their input with the comment's ID beside it
// (commentCreatedPayload, commentUpdatedPayload).
type commentEventPayload struct {
	CommentID string  `json:"commentId,omitempty"`
	ParentID  *string `json:"parentId,omitempty"`
	// UpdateID names the project or initiative update a comment is on.
	UpdateID string `json:"updateId,omitempty"`
	Body     string `json:"body,omitempty"`
}

type commentCreatedPayload struct {
	*domain.CommentCreateInput
	CommentID string `json:"commentId"`
}

type commentUpdatedPayload struct {
	domain.CommentUpdateInput
	CommentID string `json:"commentId"`
}

// mcpCommentEvent is the event type and aggregate of an MCP comment write:
// operation is create (targetID is the resource), or reply, update or delete
// (targetID is a comment). updateID names the update a comment is on.
func mcpCommentEvent(data domain.Bootstrap, targetID, operation string) (eventType, aggregateID, updateID string) {
	verb := map[string]string{"create": "created", "reply": "created", "update": "updated", "delete": "deleted"}[operation]
	named := func(kind, resource, update string) (string, string, string) {
		switch kind {
		case "project", "initiative":
			if verb == "created" {
				return kind + ".commented", resource, update
			}
			return kind + ".comment_" + verb, resource, update
		case "project_update", "initiative_update":
			prefix := kind[:len(kind)-len("_update")]
			if verb == "created" {
				return prefix + ".update_commented", resource, update
			}
			return prefix + ".update_comment_" + verb, resource, update
		case "document":
			return "document.comment_" + verb, resource, update
		}
		return "comment." + verb, resource, update
	}
	contentKind := func(resource string) string {
		if slices.ContainsFunc(data.Documents, func(document domain.Document) bool { return document.ID == resource }) {
			return "document"
		}
		return "issue"
	}
	if operation == "create" {
		if issue, err := mcpFindIssue(data, targetID); err == nil {
			return named("issue", issue.ID, "")
		}
		// The resources the write itself finds (mutateAnyComment), by ID.
		for _, project := range data.Projects {
			if equalFoldAny(targetID, project.ID, project.SlugID) {
				return named("project", project.ID, "")
			}
		}
		for _, initiative := range data.Initiatives {
			if equalFoldAny(targetID, initiative.ID, initiative.SlugID) {
				return named("initiative", initiative.ID, "")
			}
		}
		for _, document := range data.Documents {
			if equalFoldAny(targetID, document.ID, document.SlugID) {
				return named("document", document.ID, "")
			}
		}
		for projectID, updates := range data.ProjectUpdates {
			if slices.ContainsFunc(updates, func(update domain.ProjectUpdate) bool { return update.ID == targetID }) {
				return named("project_update", projectID, targetID)
			}
		}
		for initiativeID, updates := range data.InitiativeUpdates {
			if slices.ContainsFunc(updates, func(update domain.InitiativeUpdate) bool { return update.ID == targetID }) {
				return named("initiative_update", initiativeID, targetID)
			}
		}
		// A milestone keeps its comments under its own ID.
		return named("issue", targetID, "")
	}
	has := func(comments []domain.Comment) bool {
		return slices.ContainsFunc(comments, func(comment domain.Comment) bool { return comment.ID == targetID })
	}
	for resource, comments := range data.Comments {
		if has(comments) {
			return named(contentKind(resource), resource, "")
		}
	}
	for _, project := range data.Projects {
		if has(store.ChildrenOf(&project).Comments()) {
			return named("project", project.ID, "")
		}
	}
	for _, initiative := range data.Initiatives {
		if has(initiative.Comments) {
			return named("initiative", initiative.ID, "")
		}
	}
	for projectID, updates := range data.ProjectUpdates {
		for _, update := range updates {
			if has(update.Comments) {
				return named("project_update", projectID, update.ID)
			}
		}
	}
	for initiativeID, updates := range data.InitiativeUpdates {
		for _, update := range updates {
			if has(update.Comments) {
				return named("initiative_update", initiativeID, update.ID)
			}
		}
	}
	return named("issue", targetID, "")
}

// ownComment reports whether the viewer wrote the comment. Only the author
// edits the text of a comment on an issue, a project or an initiative.
func ownComment(data *domain.Bootstrap, comment domain.Comment) bool {
	return comment.User.ID == data.Viewer.ID
}

// canModerateComment reports whether the viewer may delete the comment, and
// edit its text on a document: the author, or a workspace admin.
func canModerateComment(data *domain.Bootstrap, comment domain.Comment) bool {
	return ownComment(data, comment) || workspaceAdminRole(data.ViewerRole)
}

// commentToolWrite is a tool's write of a comment that passed the checks in
// front of the REST route for it (authorizeCommentTool). The check of the
// comment itself is made in the write.
type commentToolWrite struct {
	key       domain.APIKey
	milestone bool
	// person, role and teams are set when an application acts for a person.
	person *domain.User
	role   string
	teams  []domain.TeamMember
}

// authorizeCommentTool makes the checks of the REST route that adds a comment to
// the resource (POST), or edits or deletes the given one. Comments on milestones,
// and the changes of comments on updates, have no such route; they follow the
// comments of their project or initiative.
func (s *server) authorizeCommentTool(ctx context.Context, actor mcpActor, data domain.Bootstrap, comment domain.Comment, eventType, resource, update, method string, input any) (commentToolWrite, error) {
	write := commentToolWrite{key: actor.APIKey}
	kind := "issue-records"
	switch {
	case strings.HasPrefix(eventType, "project."):
		kind = "projects"
	case strings.HasPrefix(eventType, "initiative."):
		kind = "initiatives"
	case strings.HasPrefix(eventType, "document."):
		kind = "documents"
	default:
		if issue, err := mcpFindIssue(data, resource); err == nil {
			resource = issue.ID
			break
		}
		project := slices.IndexFunc(data.Projects, func(project domain.Project) bool {
			return slices.ContainsFunc(project.Milestones, func(milestone domain.ProjectMilestone) bool { return milestone.ID == resource })
		})
		if project < 0 {
			return write, errNotFound
		}
		write.milestone = true
		kind, resource = "projects", data.Projects[project].ID
	}
	if actor.AuthorizationUserID != "" {
		person, err := s.store.UserByID(ctx, actor.AuthorizationUserID)
		if err != nil || !person.Active {
			return write, fmt.Errorf("requester access was revoked")
		}
		role, status, err := s.store.WorkspaceRole(ctx, data.Workspace.ID, person.ID)
		if err != nil || status != "active" {
			return write, fmt.Errorf("requester access was revoked")
		}
		write.person, write.role = &person, role
		if actor.requester != nil {
			write.teams = actor.requester.TeamMembers
		}
	}
	path, values := "/api/"+kind+"/"+pathID(resource), map[string]string{"id": resource}
	if method != http.MethodPost {
		path += "/comments/" + pathID(comment.ID)
		values["commentId"] = comment.ID
	} else if update != "" {
		path += "/updates/" + pathID(update) + "/comments"
		values["updateId"] = update
	} else {
		path += "/comments"
	}
	request, err := internalJSONRequest(mcpRouteContext(ctx, actor), method, path, values, input)
	if err != nil {
		return write, err
	}
	if write.person == nil {
		return write, s.authorizeMCPRequest(request, actor)
	}
	// The application keeps the scopes of its key. Its teams already decided
	// what the tool found.
	if !apiKeyAllowsRequest(request, actor.APIKey) {
		return write, fmt.Errorf("this API key's scopes do not allow this action")
	}
	err = s.internalAuthorizeRequester(request, actor)
	if err != nil && method != http.MethodPost && comment.User.ID == actor.User.ID {
		// An application may change what it wrote, whoever asks it to.
		actor.AuthorizationUserID = ""
		err = s.authorizeMCPRequest(request, actor)
	}
	return write, err
}

// allows checks the stored comment as the REST handlers do. resource is the key
// of the comment's list for an issue, a document or a milestone.
func (write commentToolWrite) allows(s *server, data *domain.Bootstrap, resource string, comment domain.Comment, operation string) bool {
	if s.authDisabled {
		return true
	}
	adds := operation == "create" || operation == "reply"
	if document, err := documentByID(data, resource); err == nil && !canCommentDocument(store.DocumentRole(*data, *document, &write.key)) {
		return false
	}
	if write.person != nil && (adds || !ownComment(data, comment)) {
		view := *data
		view.Viewer, view.ViewerRole = *write.person, write.role
		// The memberships in the write are the application's.
		view.ViewerTeamIDs, view.TeamMembers, view.DocumentRolesProjected = nil, write.teams, false
		data = &view
	}
	if document, err := documentByID(data, resource); err == nil {
		return canCommentDocument(documentRole(s, *data, *document)) && (adds || canModerateComment(data, comment))
	}
	if adds {
		return true
	}
	if operation == "update" {
		return ownComment(data, comment)
	}
	return canModerateComment(data, comment)
}
