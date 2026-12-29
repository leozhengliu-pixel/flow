package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
	"flow/api/internal/telemetry"
)

// callFlowTool runs a Flow tool for MCP clients and the built-in agent, and
// logs failures (they don't go through an HTTP route of their own).
func (s *server) callFlowTool(ctx context.Context, actor mcpActor, name string, args map[string]any) (any, error) {
	ctx = store.WithToolWriteOutcome(ctx)
	// A model or client can send NUL in any text argument (see json_nul.go).
	stripArgumentNUL(args)
	if mcpPatchNotAList(args) {
		// /mcp and executeAgentTool refuse it by the tool's schema first
		// (checkFlowToolArgs); this covers server-side calls that skip that
		// check (replaying a recorded change), where the tools would otherwise
		// ignore the patch and report a save that changed nothing.
		return nil, fmt.Errorf("Invalid arguments for %s: %s; nothing was saved. Call it again with corrected arguments.", strings.TrimPrefix(name, "mcp__flow."), mcpPatchShapeHint)
	}
	if _, batch := args["ids"]; batch && mcpBatchDeleteTools()[name] {
		return s.callFlowBatchDelete(ctx, actor, name, args)
	}
	started := time.Now()
	enterMCPStage(ctx, telemetry.MCPSlotWait.String())
	ctx, release, err := s.toolCalls().acquire(ctx)
	telemetry.Record(ctx, telemetry.MCPSlotWait, started, time.Since(started))
	if err != nil {
		logToolFailure(ctx, name, started, err)
		return nil, publicToolError(ctx, name, err)
	}
	defer release()
	enterMCPStage(ctx, telemetry.MCPRun.String())
	defer telemetry.Begin(ctx, telemetry.MCPRun).End()
	result, err := s.runFlowTool(ctx, actor, name, args)
	retryBearer := actor.APIKey.SecretHash != "" && mcpProjectReadTool(name) && errors.Is(err, store.ErrResourceAccessChanged)
	if retryBearer || retryIssueProject(name, args, err) && ctx.Value(agentRunContextKey{}) == nil {
		// The run handler reauthenticates its own grant before retrying.
		result, err = s.runFlowTool(ctx, actor, name, args)
	}
	if context.Cause(ctx) == errPublicReadTimeout {
		err = errPublicReadTimeout
	}
	if err != nil && (ctx.Value(agentRunContextKey{}) == nil || ctx.Value(mcpReportedKey{}) == nil || requestErrorCode(err) != "access_changed") {
		logToolFailure(ctx, name, started, err)
	}
	return result, publicToolError(ctx, name, err)
}

func retryIssueProject(name string, args map[string]any, err error) bool {
	return err != nil && name == "list_issues" && stringArg(args, "project") != "" &&
		(errors.Is(err, store.ErrAccessPolicyMoved) || errors.Is(err, store.ErrResourceAccessChanged))
}

type mcpLogToolKey struct{}
type mcpReportedKey struct{}
type mcpStageKey struct{}

func logToolName(ctx context.Context, name string) string {
	// An individual failure does not finish the batch.
	if reported, ok := ctx.Value(mcpReportedKey{}).(*atomic.Bool); ok && ctx.Value(mcpBatchItemKey{}) == nil {
		reported.Store(true)
	}
	fallback, _ := ctx.Value(mcpLogToolKey{}).(string)
	name = agentToolBaseName(firstNonEmpty(name, fallback))
	// Return the table's own name: what a caller sent never reaches the log.
	for known := range agentChangeToolAccess() {
		if known == name {
			return known
		}
	}
	return "other"
}

func logToolFailure(ctx context.Context, name string, started time.Time, err error) {
	if reported, ok := ctx.Value(mcpReportedKey{}).(*atomic.Bool); ok && ctx.Err() != nil && reported.Swap(true) {
		return
	}
	logger := requestLoggerFrom(ctx)
	if loop, _ := ctx.Value(loopRunRequestKey{}).(bool); loop {
		logger.WarnContext(ctx, "loop tool failed", "duration_ms", time.Since(started).Milliseconds(), "tool", logToolName(ctx, name), "cause", requestErrorCode(err))
		return
	}
	tool := logToolName(ctx, name)
	logger = logger.With("duration_ms", time.Since(started).Milliseconds())
	if databaseUnavailable(err) {
		logger.WarnContext(ctx, "database unavailable", "tool", tool, "cause", requestErrorCode(err))
		return
	}
	if agentChangeToolAccess()[tool] == "write" && refusedWrite(err) && !store.MayHaveCommitted(err) && !store.WriteMayHaveCommitted(ctx) {
		stage, cause := writeRefusalStage(err)
		telemetry.RecordWriteRefusal(ctx, stage, cause)
		logger.WarnContext(ctx, "write refused", "tool", tool, "stage", stage.String(), "cause", requestErrorCode(err))
		return
	}
	logger.WarnContext(ctx, "flow tool failed", "tool", tool, "cause", requestErrorCode(err))
}

// requesterView is the workspace as the person sees it for whom an application
// acts, and data itself for another actor.
func (s *server) requesterView(ctx context.Context, actor mcpActor, data domain.Bootstrap) (domain.Bootstrap, error) {
	if actor.AuthorizationUserID == "" {
		return data, nil
	}
	viewer, err := s.store.UserByID(ctx, actor.AuthorizationUserID)
	if err != nil || !viewer.Active {
		return data, toolAccessError(err, errors.New("requester access was revoked"))
	}
	data.Viewer = viewer
	data.ViewerRole, _, err = s.store.WorkspaceRole(ctx, data.Workspace.ID, viewer.ID)
	return data, err
}

var errDocumentSaveNotStarted = errors.New("The previous document edit could not be confirmed. The save did not run.")

func (s *server) runFlowTool(ctx context.Context, actor mcpActor, name string, args map[string]any) (any, error) {
	// Tools also run outside HTTP routing, including in background agent
	// work. Compatibility tools must be allowed to borrow a COLD view.
	ctx = store.WithColdTool(ctx)
	if s.store.BoundedMetadataEnabled() {
		var finish func()
		ctx, finish = beginMetadataOutputReads(ctx)
		defer finish()
	}
	if agentToolBaseName(name) == attachSessionFileTool {
		return s.attachAgentSessionFile(ctx, actor, args)
	}
	tool, known := flowToolByName(name)
	if known && tool.Access == "write" || mcpIssueQueryTool(name) || mcpAgentSessionTool(name) || mcpProjectReadTool(name) {
		var err error
		if actor.APIKey.ID != "" && actor.APIKey.SecretHash != "" {
			authentication, authErr := s.recheckAdmittedAPIKey(ctx, actor.WorkspaceKey, authenticatedCredential{userID: actor.User.ID, apiKey: &actor.APIKey})
			if authErr != nil || known && !mcpToolAllowed(tool, authentication.Key, false, args) {
				return nil, toolAccessError(authErr, errors.New("credential access was revoked"))
			}
			authentication.User.Via = actor.User.Via
			actor.User, actor.APIKey = authentication.User, authentication.Key
			// Routed handlers must recheck the same policy the tool uses.
			ctx = context.WithValue(ctx, authenticatedCredentialKey{}, authenticatedCredential{userID: actor.User.ID, apiKey: &authentication.Key})
		}
		actor, err = s.internalToolActor(ctx, actor)
		if err != nil {
			return nil, err
		}
		if actor.AuthorizationUserID != "" && actor.User.App {
			// internalToolActor intersected the current installation with
			// the key. Use those teams for both projection and mutation.
			actor.User.AppTeamIDs = slices.Clone(actor.APIKey.TeamIDs)
			ctx = mcpRouteContext(ctx, actor)
		}
		ctx = context.WithValue(ctx, internalRequesterAuthorizationKey{}, internalRequesterAuthorization{service: s, actor: actor})
	}
	ctx = context.WithValue(ctx, apiKeyContextKey{}, actor.APIKey)
	ctx = context.WithValue(ctx, credentialReadPrincipalKey{}, firstNonEmpty(actor.AuthorizationUserID, actor.User.ID))
	if result, handled, err := s.internalProjectTool(ctx, actor, name, args); handled {
		return result, err
	}
	recoverDocuments := s.store.DocumentCheckpointRecoveryEnabled()
	if recoverDocuments && (name == "list_documents" || name == "search_documents") {
		if err := s.flushDocumentCheckpoints(ctx, actor.WorkspaceKey, true); err != nil {
			return nil, err
		}
	}
	if name == "save_comment" && apiKeyTeamRestrictionSelected(actor.APIKey) {
		actor.mentionPublicTeams = make(map[string]bool)
	}
	data, err := s.mcpWorkspaceDataForTool(ctx, actor, name, args)
	if err != nil {
		return nil, err
	}
	if recoverDocuments && slices.Contains([]string{"get_document", "list_document_history", "save_document",
		"delete_document", "restore_document_version", "save_document_permissions"}, name) {
		if document, findErr := s.mcpDocumentTarget(ctx, data, stringArg(args, "id"), name == "delete_document"); findErr == nil && (ctx.Value(agentReplayKey{}) == nil || ctx.Value(agentReplayKey{}) == document.ID) {
			head, err := s.store.DocumentCheckpoint(ctx, data.Workspace.URLKey, document.ID)
			if err != nil {
				return nil, err
			}
			if head.Receipt != "" {
				if err := s.flushDocumentCheckpointForRef(ctx, data.Workspace.URLKey, document.ID); err != nil {
					if store.MayHaveCommitted(err) {
						switch name {
						case "delete_document":
							return nil, errors.New("The document edit could not be confirmed. The delete did not run.")
						case "save_document", "save_document_permissions":
							return nil, errDocumentSaveNotStarted
						case "restore_document_version":
							return nil, errors.New("The previous document edit could not be confirmed. The restore did not run.")
						}
					}
					return nil, err
				}
				data, err = s.mcpWorkspaceDataForTool(ctx, actor, name, args)
				if err != nil {
					return nil, err
				}
			}
		}
	}
	// get_issue resolves and authorizes its target from the already scoped workspace data;
	// hydrating the same id first adds a redundant point query to every detail read.
	if name != "list_issues" && name != "count_issues" && name != "search_issues" && name != "get_issue" && (strings.Contains(name, "issue") || strings.Contains(name, "comment") || strings.Contains(name, "attachment") || name == "save_release" || name == "create_reminder") {
		if err := s.hydrateMCPIssueArguments(ctx, actor, &data, args); err != nil {
			return nil, err
		}
	}
	if actor.AuthorizationUserID != "" && (name == "save_issue" || strings.Contains(name, "attachment") || name == "save_comment") {
		authorized, err := s.requesterView(ctx, actor, data)
		if err != nil {
			return nil, err
		}
		allowed := func(view domain.Bootstrap, issue domain.Issue) bool {
			rank := issuePermissionRank(issueRole(s, view, issue))
			if name == "save_comment" {
				return canCommentIssue(view, issue, rank)
			}
			return rank >= issuePermissionRank("editor")
		}
		for _, field := range []string{"id", "issue", "issueId"} {
			query := stringArg(args, field)
			if query == "" {
				continue
			}
			for _, issue := range data.Issues {
				if issueAnswersTo(issue, query) && !allowed(authorized, issue) {
					if name == "save_comment" && issue.ParentID != nil {
						// Resolve inherited roles with the same parent headers as the
						// comment route, without adding ancestors to the tool's results.
						person := actor
						person.User = authorized.Viewer
						r, err := internalJSONRequest(mcpRouteContext(ctx, person), http.MethodPost, "/api/issue-records/"+pathID(issue.ID)+"/comments", map[string]string{"id": issue.ID}, args)
						if err != nil {
							return nil, err
						}
						view, err := s.issueRecordAuthorizationData(r)
						if err != nil {
							return nil, err
						}
						if stored, err := issueByID(&view, issue.ID); err == nil && allowed(view, *stored) {
							continue
						}
					}
					return nil, fmt.Errorf("requester cannot modify this issue")
				}
			}
		}
	}
	if known && tool.Access == "write" && !s.authDisabled {
		ctx = withToolWriteAccess(ctx, actor, data)
	}
	switch name {
	case "get_workspace":
		return map[string]any{"id": data.Workspace.ID, "name": data.Workspace.Name, "urlKey": data.Workspace.URLKey, "viewer": data.Viewer}, nil
	case "list_teams":
		if !s.authDisabled {
			store.OmitAdminPrivateTeamsFromDirectory(&data)
		}
		items := slices.Clone(data.Teams)
		query := lowerArg(args, "query")
		items = slices.DeleteFunc(items, func(item domain.Team) bool { return query != "" && !containsFold(item.Name+" "+item.Key, query) })
		return paginate(items, args), nil
	case "get_team":
		return mcpFindTeam(data, stringArg(args, "query"))
	case "list_users":
		items := slices.Clone(data.Users)
		query := lowerArg(args, "query")
		if teamQuery := stringArg(args, "team"); teamQuery != "" {
			team, err := mcpFindTeam(data, teamQuery)
			if err != nil {
				return nil, err
			}
			allowed := map[string]bool{}
			for _, member := range data.TeamMembers {
				if member.TeamID == team.ID {
					allowed[member.UserID] = true
				}
			}
			items = slices.DeleteFunc(items, func(item domain.User) bool { return !allowed[item.ID] })
		}
		items = slices.DeleteFunc(items, func(item domain.User) bool {
			return query != "" && !containsFold(item.Name+" "+item.DisplayName+" "+item.Email, query)
		})
		if stringArg(args, "orderBy") == "createdAt" {
			// Members in the order they joined the workspace ("the first 40 members").
			joined := map[string]time.Time{}
			for _, member := range data.Members {
				joined[member.User.ID] = member.JoinedAt
			}
			slices.SortStableFunc(items, func(left, right domain.User) int { return joined[left.ID].Compare(joined[right.ID]) })
		}
		return paginate(items, args), nil
	case "get_user":
		if queries := stringsArg(args, "queries"); len(queries) > 0 {
			// Bulk lookup: every reference's outcome in one result.
			if len(queries) > mcpMaxUserQueries {
				return nil, fmt.Errorf("queries accepts at most %d people per call", mcpMaxUserQueries)
			}
			results := make([]mcpUserMatch, 0, len(queries))
			counts := map[string]int{}
			for _, query := range queries {
				match := mcpResolveUser(data, query)
				counts[match.Status]++
				results = append(results, match)
			}
			return map[string]any{"results": results, "found": counts[mcpUserFound], "notFound": counts[mcpUserNotFound], "ambiguous": counts[mcpUserAmbiguous]}, nil
		}
		if stringArg(args, "query") == "" {
			return nil, fmt.Errorf("provide query, or queries to look up several people")
		}
		return mcpFindUser(data, stringArg(args, "query"))
	case "list_issue_statuses":
		team, err := mcpFindTeam(data, stringArg(args, "team"))
		if err != nil {
			return nil, err
		}
		return s.issueWorkflow(ctx, data.Workspace.URLKey, team.ID)
	case "get_issue_status":
		team, err := mcpFindTeam(data, stringArg(args, "team"))
		if err != nil {
			return nil, err
		}
		id, nameArg := stringArg(args, "id"), stringArg(args, "name")
		if id == "" && nameArg == "" {
			return nil, fmt.Errorf("provide id or name")
		}
		if id != "" && nameArg != "" {
			return nil, fmt.Errorf("provide either id or name, not both")
		}
		states, err := s.issueWorkflow(ctx, data.Workspace.URLKey, team.ID)
		if err != nil {
			return nil, err
		}
		if state := findWorkflowState(states, id, nameArg); state != nil {
			return *state, nil
		}
		return nil, fmt.Errorf("issue status not found")
	case "list_issue_labels", "list_project_labels", "list_initiative_labels":
		items := slices.Clone(data.Labels)
		resourceType := strings.TrimSuffix(strings.TrimPrefix(name, "list_"), "_labels")
		items = slices.DeleteFunc(items, func(item domain.IssueLabel) bool {
			if resourceType == "issue" && item.ResourceType != "" && item.ResourceType != "issue" {
				return true
			}
			if resourceType != "issue" && item.ResourceType != resourceType {
				return true
			}
			return lowerArg(args, "name") != "" && !containsFold(item.Name, lowerArg(args, "name"))
		})
		if teamQuery := stringArg(args, "team"); teamQuery != "" {
			team, err := mcpFindTeam(data, teamQuery)
			if err != nil {
				return nil, err
			}
			items = slices.DeleteFunc(items, func(item domain.IssueLabel) bool { return !labelScopeIsWorkspace(item.Scope) && item.Scope != team.ID })
		}
		// Anchor before archive filtering. Legacy offsets still count active labels.
		start := 0
		if raw, ok := strings.CutPrefix(stringArg(args, "cursor"), "label:"); ok {
			position, id, _ := strings.Cut(raw, ":")
			index, err := strconv.Atoi(position)
			if err != nil || index < 0 || index >= len(items) || items[index].ID != id {
				return nil, fmt.Errorf("label cursor no longer matches, restart the list")
			}
			start = index + 1
			args = maps.Clone(args)
			delete(args, "cursor")
		}
		active, positions := items[:0], make([]int, 0, len(items)-start)
		for i, item := range items[start:] {
			if item.ArchivedAt == nil {
				active = append(active, item)
				positions = append(positions, start+i)
			}
		}
		page := paginate(active, args)
		if end, err := strconv.Atoi(page["nextCursor"].(string)); err == nil {
			page["nextCursor"] = fmt.Sprintf("label:%d:%s", positions[end-1], active[end-1].ID)
		}
		return page, nil
	case "list_issues":
		return s.pagedMCPIssues(ctx, actor, data, args)
	case "count_issues":
		return s.countMCPIssues(ctx, actor, data, args)
	case "list_cycles":
		team, err := mcpFindTeam(data, stringArg(args, "teamId"))
		if err != nil {
			return nil, err
		}
		planned := data
		if err := s.decorateCycleCapacity(ctx, &planned); err != nil {
			return nil, err
		}
		items := planned.Cycles
		filter := stringArg(args, "type")
		items = slices.DeleteFunc(items, func(item domain.Cycle) bool {
			if item.TeamID != team.ID {
				return true
			}
			if filter == "current" {
				return item.Status != "current" && item.Status != "active"
			}
			if filter == "previous" {
				return item.Status != "completed"
			}
			if filter == "next" {
				return item.Status != "upcoming"
			}
			return false
		})
		return items, nil
	case "list_projects":
		items := slices.Clone(data.Projects)
		items = filterProjects(data, items, args)
		return paginate(items, args), nil
	case "get_project":
		project, err := mcpFindProject(data, stringArg(args, "query"))
		if err != nil {
			return nil, err
		}
		return project, nil
	case "list_milestones":
		project, err := mcpFindProject(data, stringArg(args, "project"))
		if err != nil {
			return nil, err
		}
		return store.ChildrenOf(&project).Milestones(), nil
	case "list_initiatives":
		items := slices.Clone(data.Initiatives)
		query := lowerArg(args, "query")
		items = slices.DeleteFunc(items, func(item domain.Initiative) bool {
			return query != "" && !containsFold(item.Name+" "+item.Summary+" "+item.Description, query) || stringArg(args, "status") != "" && !equalFoldAny(stringArg(args, "status"), item.Status) || !matchesUser(item.Owner, data.Viewer, stringArg(args, "owner")) || !matchesTeamID(data, item.LeadTeamID, stringArg(args, "leadTeam")) || stringArg(args, "parentInitiative") != "" && !slices.ContainsFunc(item.ParentInitiativeIDs, func(id string) bool {
				parent, _ := mcpFindInitiative(data, id)
				return equalFoldAny(stringArg(args, "parentInitiative"), parent.ID, parent.Name, parent.SlugID)
			})
		})
		return paginate(items, args), nil
	case "get_initiative":
		return mcpFindInitiative(data, stringArg(args, "query"))
	case "list_documents":
		items := slices.Clone(data.Documents)
		items = slices.DeleteFunc(items, func(item domain.Document) bool {
			return !boolArg(args, "includeArchived") && item.ArchivedAt != nil || stringArg(args, "creatorId") != "" && item.Creator.ID != stringArg(args, "creatorId") || stringArg(args, "projectId") != "" && !slices.Contains(item.ProjectIDs, stringArg(args, "projectId")) || stringArg(args, "teamId") != "" && !slices.Contains(item.TeamIDs, stringArg(args, "teamId"))
		})
		if query := lowerArg(args, "query"); query != "" && len(documentSearchTerms(query)) > 0 {
			// Every keyword, anywhere in the title or body, best match first.
			matches, err := s.rankDocumentMatches(ctx, data.Workspace.URLKey, items, query, false)
			if err != nil {
				return nil, err
			}
			items = items[:0]
			for _, match := range matches {
				items = append(items, match.document)
			}
		} else if query != "" {
			items = slices.DeleteFunc(items, func(item domain.Document) bool { return !containsFold(item.Title+" "+item.Content, query) })
		}
		page := paginate(items, args)
		// Documents carry their versions whole: load the page's offloaded bodies.
		if documents, ok := page["items"].([]domain.Document); ok {
			loaded := make([]domain.Document, len(documents))
			for index, document := range documents {
				loaded[index] = s.documentWithVersions(ctx, data.Workspace.URLKey, document)
			}
			page["items"] = loaded
		}
		return page, nil
	case "search_documents":
		return s.searchMCPDocuments(ctx, data, args)
	case "get_document":
		document, err := mcpFindDocument(data, stringArg(args, "id"))
		if err != nil {
			return nil, err
		}
		return s.documentWithVersions(ctx, data.Workspace.URLKey, document), nil
	case "list_document_history":
		return s.listMCPDocumentHistory(ctx, actor, data, args)
	case "get_document_permissions":
		return s.getMCPDocumentPermissions(ctx, actor, data, args)
	case "list_comments":
		return s.listMCPComments(ctx, data, args)
	case "list_comment_actions", "resolve_comment_action":
		issue, err := mcpFindIssue(data, stringArg(args, "issueId"))
		if err != nil {
			return nil, err
		}
		path := "/api/issue-records/" + issue.ID + "/comment-actions"
		values := map[string]string{"id": issue.ID}
		if name == "list_comment_actions" {
			return s.invokeMCPRoute(ctx, actor, "GET", path, values, nil, s.issueRecordAlias(s.listCommentActions))
		}
		values["actionId"] = stringArg(args, "id")
		return s.invokeMCPRoute(ctx, actor, "POST", path+"/"+values["actionId"], values, domain.CommentActionResolveInput{Status: stringArg(args, "status")}, s.issueRecordAlias(s.resolveCommentAction))
	case "get_status_updates":
		return statusUpdates(data, args)
	case "list_release_pipelines":
		items := slices.Clone(data.ReleasePipelines)
		for i := range items {
			items[i] = publicReleasePipeline(items[i])
		}
		query := lowerArg(args, "query")
		items = slices.DeleteFunc(items, func(item domain.ReleasePipeline) bool {
			return query != "" && !containsFold(item.Name, query) || hasBoolArg(args, "isProduction") && item.Production != boolArg(args, "isProduction") || stringArg(args, "type") != "" && item.Type != stringArg(args, "type")
		})
		return paginate(items, args), nil
	case "list_releases":
		items := slices.Clone(data.Releases)
		query := lowerArg(args, "query")
		pipeline := stringArg(args, "pipeline")
		items = slices.DeleteFunc(items, func(item domain.Release) bool {
			return !boolArg(args, "includeArchived") && item.ArchivedAt != nil || query != "" && !containsFold(item.Name+" "+item.Version, query) || stringArg(args, "version") != "" && item.Version != stringArg(args, "version") || pipeline != "" && !releasePipelineMatches(data, item.PipelineID, pipeline) || stringArg(args, "stage") != "" && !equalFoldAny(stringArg(args, "stage"), item.Stage, item.Status) || hasBoolArg(args, "hasReleaseNotes") && (item.ReleaseNotes != "") != boolArg(args, "hasReleaseNotes")
		})
		return paginate(items, args), nil
	case "list_release_notes":
		items := []map[string]any{}
		for _, release := range data.Releases {
			if release.ReleaseNotes == "" && !boolArg(args, "includeArchived") {
				continue
			}
			items = append(items, map[string]any{"id": release.ID + "_notes", "title": release.Name + " release notes", "content": release.ReleaseNotes, "release": release, "createdAt": release.CreatedAt, "updatedAt": release.UpdatedAt})
		}
		return paginate(items, args), nil
	case "list_diffs":
		items := slices.Clone(data.Reviews)
		query := lowerArg(args, "query")
		items = slices.DeleteFunc(items, func(item domain.CodeReview) bool {
			return query != "" && !containsFold(item.Title+" "+item.HeadBranch+" "+item.SlugID+" "+strconv.Itoa(item.Number), query) || stringArg(args, "owner") != "" && !equalFoldAny(stringArg(args, "owner"), item.RepositoryOwner) || stringArg(args, "repo") != "" && !equalFoldAny(stringArg(args, "repo"), item.RepositoryName) || stringArg(args, "status") != "" && !equalFoldAny(stringArg(args, "status"), item.Status)
		})
		return paginate(items, args), nil
	case "get_diff":
		return mcpFindReview(data, stringArg(args, "urlOrId"))
	case "get_diff_threads":
		review, err := mcpFindReview(data, stringArg(args, "urlOrId"))
		if err != nil {
			return nil, err
		}
		items := slices.Clone(review.Events)
		items = slices.DeleteFunc(items, func(item domain.ReviewEvent) bool {
			return !slices.Contains([]string{"comment", "commented"}, item.Type)
		})
		if threadID := stringArg(args, "threadId"); threadID != "" {
			root := threadID
			visited := map[string]bool{}
			for !visited[root] {
				visited[root] = true
				index := slices.IndexFunc(items, func(item domain.ReviewEvent) bool { return item.ID == root })
				if index < 0 || items[index].ParentID == "" {
					break
				}
				root = items[index].ParentID
			}
			items = slices.DeleteFunc(items, func(item domain.ReviewEvent) bool { return item.ID != root && item.ParentID != root })
		}
		if hasBoolArg(args, "resolved") {
			resolved := map[string]bool{}
			for _, item := range items {
				if item.ParentID == "" {
					resolved[item.ID] = item.Resolved
				}
			}
			items = slices.DeleteFunc(items, func(item domain.ReviewEvent) bool {
				root := item.ID
				if item.ParentID != "" {
					root = item.ParentID
				}
				return resolved[root] != boolArg(args, "resolved")
			})
		}
		return items, nil
	case "extract_images":
		return extractMarkdownImages(stringArg(args, "markdown")), nil
	case "list_agent_skills":
		return s.listAgentSkills(data, args), nil
	case "get_agent_skill":
		for _, item := range s.listAgentSkills(data, map[string]any{})["items"].([]map[string]any) {
			if item["id"] == stringArg(args, "id") {
				return item, nil
			}
		}
		return nil, fmt.Errorf("agent skill not found")
	case "search_documentation":
		return searchFlowDocumentation(stringArg(args, "query"), intArg(args, "page", 1)), nil
	case "get_issue":
		return s.getMCPIssue(ctx, actor, data, args)
	case "list_issue_history":
		return s.listMCPIssueHistory(ctx, data, args)
	case "list_project_activity":
		return s.listMCPProjectActivity(ctx, data, args)
	case "search_issues":
		return s.searchMCPIssues(ctx, actor, data, args)
	case "list_notifications":
		return s.listMCPNotifications(ctx, actor, data, args)
	case "list_views":
		return listMCPViews(data, args)
	case "list_templates":
		return listMCPTemplates(data, args)
	case "list_customers":
		return s.listMCPCustomers(ctx, actor, data, args)
	case "get_customer":
		return s.getMCPCustomer(ctx, actor, data, args)
	case "list_agent_sessions":
		return s.listMCPAgentSessions(ctx, actor, data, args)
	case "get_agent_session":
		return s.getMCPAgentSession(ctx, actor, data, args)
	default:
		return s.callFlowWriteTool(ctx, actor, data, name, args)
	}
}

// mcpWorkspaceDataForTool keeps the high-volume agent paths on the bounded
// metadata projection. The compatibility bootstrap is still used by tools
// that genuinely operate on a whole workspace, but issue and directory tools
// only need the small catalogs below plus point reads from issue_records.
func (s *server) mcpWorkspaceDataForTool(ctx context.Context, actor mcpActor, name string, args map[string]any) (domain.Bootstrap, error) {
	ctx = context.WithValue(ctx, credentialReadPrincipalKey{}, firstNonEmpty(actor.AuthorizationUserID, actor.User.ID))
	common := map[string]bool{
		"get_issue": true, "list_issues": true, "count_issues": true, "search_issues": true,
		"list_cycles": true, "list_projects": true, "get_team": true, "list_users": true,
		"save_issue": true, "save_comment": true,
	}
	if !common[name] && !mcpAgentSessionTool(name) {
		return s.mcpWorkspaceData(ctx, actor)
	}
	userID := actor.User.ID
	if actor.AuthorizationUserID != "" {
		userID = actor.AuthorizationUserID
	}
	data, access, err := s.store.IssueQueryAccess(ctx, actor.WorkspaceKey, userID)
	if err != nil {
		return domain.Bootstrap{}, toolAccessError(err, errors.New("workspace access denied"))
	}
	fields := []string{"users", "members", "labels", "cycles", "cycleSettings", "projects", "releases", "issueSuggestions"}
	if name == "get_team" {
		fields = nil
	}
	if name == "list_users" {
		fields = []string{"users", "members"}
	}
	if name == "list_cycles" {
		fields = []string{"users", "members", "cycles", "cycleSettings"}
	}
	if name == "list_projects" {
		fields = []string{"users", "members", "projects", "initiatives", "labels"}
	}
	if mcpAgentSessionTool(name) {
		fields = nil
	}
	issueReleases := name == "save_issue" && mcpIssueChangesReleases(args)
	if issueReleases {
		if !workspaceFeatureEnabled(data.WorkspaceSettings, "releases") {
			return domain.Bootstrap{}, fmt.Errorf("This workspace feature is disabled")
		}
		fields = append(fields, "releasePipelines")
	}
	fields = internalIssueToolFields(name, args, fields)
	filter := store.IssueProjectFilter{Teams: access.VisibleTeamIDs, Label: stringArg(args, "label"), Data: &data}
	// Keep all requested catalogs on one generation, including joint label and project lookups.
	if name == "list_issues" && s.store.BoundedMetadataEnabled() && filter.Label != "" && len(fields) == 1 {
		if err := s.store.IssueFilterLabels(ctx, actor.WorkspaceKey, &filter); err != nil {
			return domain.Bootstrap{}, workspaceProjectionError{cause: err}
		}
		fields = nil
	}
	if name == "list_issues" && slices.Contains(fields, "projects") &&
		(len(fields) == 1 || len(fields) == 2 && filter.Label != "") {
		policy, err := s.store.ResolveProjectDirectoryAccess(ctx, actor.WorkspaceKey, userID, &actor.APIKey)
		if err != nil {
			return domain.Bootstrap{}, workspaceProjectionError{cause: err}
		}
		ref := stringArg(args, "project")
		id, choices, err := s.store.InternalProjectLookup(ctx, policy, ref, mcpSlugRef(ref, "project"), &filter)
		if err == nil {
			err = s.store.ValidateAccess(ctx, policy)
		}
		if err != nil {
			return domain.Bootstrap{}, workspaceProjectionError{cause: err}
		}
		// Without a certified index the ordinary projection reads both together.
		if id != "" || choices != nil {
			fields = nil
		}
	}
	if len(fields) > 0 {
		catalog, ok, err := s.store.WorkspaceMetadataFieldsContext(ctx, actor.WorkspaceKey, fields...)
		if err != nil {
			return domain.Bootstrap{}, workspaceProjectionError{cause: err}
		}
		if !ok {
			return domain.Bootstrap{}, fmt.Errorf("workspace access denied")
		}
		data.Users, data.Members = catalog.Users, catalog.Members
		if slices.Contains(fields, "labels") {
			data.Labels = catalog.Labels
		}
		data.Cycles, data.CycleSettings = catalog.Cycles, catalog.CycleSettings
		if slices.Contains(fields, "projects") {
			data.Projects = catalog.Projects
		}
		data.Releases = catalog.Releases
		data.ReleasePipelines = catalog.ReleasePipelines
		data.Initiatives = catalog.Initiatives
		data.IssueSuggestions = catalog.IssueSuggestions
	}
	if mcpAgentSessionTool(name) {
		data.Members, err = s.store.ListMembers(ctx, data.Workspace.ID)
		if err != nil {
			return domain.Bootstrap{}, err
		}
		data.Users = make([]domain.User, 0, len(data.Members))
		for _, member := range data.Members {
			data.Users = append(data.Users, member.User)
		}
		data.TeamMembers, err = s.store.ListTeamMembers(ctx, data.Workspace.ID)
		if err != nil {
			return domain.Bootstrap{}, err
		}
	}
	principalRole := accessRole(data, userID)
	data.Viewer, data.ViewerRole = actor.User, principalRole
	if actor.AuthorizationUserID != "" {
		data.ViewerRole = "app"
	}
	data.Issues = []domain.Issue{}
	data.IssueCollectionPaged = true
	data.Comments = map[string][]domain.Comment{}
	allowed := map[string]bool{}
	for _, id := range access.VisibleTeamIDs {
		allowed[id] = true
	}
	data.Teams = slices.DeleteFunc(data.Teams, func(item domain.Team) bool { return !allowed[item.ID] })
	data.TeamMembers = slices.DeleteFunc(data.TeamMembers, func(item domain.TeamMember) bool { return !allowed[item.TeamID] })
	data.Cycles = slices.DeleteFunc(data.Cycles, func(item domain.Cycle) bool { return !allowed[item.TeamID] })
	data.Projects = slices.DeleteFunc(data.Projects, func(item domain.Project) bool {
		return len(item.TeamIDs) > 0 && !slices.ContainsFunc(item.TeamIDs, func(id string) bool { return allowed[id] })
	})
	visibleProjects := make(map[string]bool, len(data.Projects))
	for _, project := range data.Projects {
		visibleProjects[project.ID] = true
	}
	// Keep the compatibility adapter on the HTTP permission baseline too.
	// A visible mixed-team project must not name private teams/dependencies.
	for i := range data.Projects {
		data.Projects[i].TeamIDs = slices.DeleteFunc(data.Projects[i].TeamIDs, func(id string) bool { return !allowed[id] })
		data.Projects[i].DependencyIDs = slices.DeleteFunc(data.Projects[i].DependencyIDs, func(id string) bool { return !visibleProjects[id] })
	}
	data.Labels = slices.DeleteFunc(data.Labels, func(item domain.IssueLabel) bool { return !labelScopeIsWorkspace(item.Scope) && !allowed[item.Scope] })
	if principalRole == "guest" {
		data.Initiatives = []domain.Initiative{}
		visibleUsers := map[string]bool{actor.User.ID: true}
		for _, member := range data.TeamMembers {
			visibleUsers[member.UserID] = true
		}
		data.Users = slices.DeleteFunc(data.Users, func(item domain.User) bool { return !visibleUsers[item.ID] })
		data.Members = slices.DeleteFunc(data.Members, func(item domain.WorkspaceMember) bool { return !visibleUsers[item.User.ID] })
	}
	if apiKeyTeamRestrictionSelected(actor.APIKey) {
		keyAllowed := func(id string) bool { return slices.Contains(actor.APIKey.TeamIDs, id) }
		if actor.mentionPublicTeams != nil {
			public := domain.PublicTeams(data.Teams, data.TeamSettings)
			for _, id := range actor.APIKey.TeamIDs {
				actor.mentionPublicTeams[id] = public(id)
			}
		}
		data.Teams = slices.DeleteFunc(data.Teams, func(item domain.Team) bool { return !keyAllowed(item.ID) })
		data.TeamMembers = slices.DeleteFunc(data.TeamMembers, func(item domain.TeamMember) bool { return !keyAllowed(item.TeamID) })
		data.Cycles = slices.DeleteFunc(data.Cycles, func(item domain.Cycle) bool { return !keyAllowed(item.TeamID) })
		data.Projects = slices.DeleteFunc(data.Projects, func(item domain.Project) bool {
			return len(item.TeamIDs) > 0 && !slices.ContainsFunc(item.TeamIDs, keyAllowed)
		})
		data.Labels = slices.DeleteFunc(data.Labels, func(item domain.IssueLabel) bool {
			return !labelScopeIsWorkspace(item.Scope) && !keyAllowed(item.Scope)
		})
	}
	if issueReleases {
		visible := map[string]bool{"": true}
		for _, pipeline := range data.ReleasePipelines {
			visible[pipeline.ID] = len(pipeline.TeamIDs) == 0 || slices.ContainsFunc(pipeline.TeamIDs, func(id string) bool {
				return allowed[id] && (!apiKeyTeamRestrictionSelected(actor.APIKey) || slices.Contains(actor.APIKey.TeamIDs, id))
			})
		}
		data.Releases = slices.DeleteFunc(data.Releases, func(r domain.Release) bool { return !visible[r.PipelineID] })
	}
	request := (&http.Request{}).WithContext(context.WithValue(ctx, apiKeyContextKey{}, actor.APIKey))
	if name == "list_cycles" {
		data.ProjectEstimates()
	}
	filterBootstrapForAPIKey(&data, request)
	if err := s.filterPreferenceIssueTeams(request, &data); err != nil {
		return domain.Bootstrap{}, err
	}
	return data, nil
}

func accessRole(data domain.Bootstrap, userID string) string {
	if data.ViewerRole != "" {
		return data.ViewerRole
	}
	for _, member := range data.Members {
		if member.User.ID == userID {
			return member.Role
		}
	}
	return "member"
}

func (s *server) mcpWorkspaceData(ctx context.Context, actor mcpActor) (domain.Bootstrap, error) {
	return s.mcpWorkspaceDataFrom(ctx, actor, s.store.PagedWorkspaceMetadata)
}

// toolAccessError keeps a failed read distinct from an access decision.
func toolAccessError(err, denial error) error {
	if errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	if storeReadRetryAfter(err) != 0 || isRetryableBusy(err) {
		return workspaceProjectionError{cause: err}
	}
	return denial
}

// workspaceProjectionError preserves the store cause for classification. Its
// text is safe for tool responses and background triage logs.
type workspaceProjectionError struct{ cause error }

func (e workspaceProjectionError) Error() string {
	if errors.Is(e.cause, store.ErrAuthForbidden) && !errors.Is(e.cause, store.ErrEventAccessStale) {
		return "workspace access denied"
	}
	return "project workspace: " + requestErrorCode(e.cause)
}

func (e workspaceProjectionError) Unwrap() error { return e.cause }

// mcpWorkspaceDataFrom is mcpWorkspaceData over a paged projection source.
func (s *server) mcpWorkspaceDataFrom(ctx context.Context, actor mcpActor, paged func(context.Context, string, string) (domain.Bootstrap, error)) (domain.Bootstrap, error) {
	ctx = context.WithValue(ctx, credentialReadPrincipalKey{}, firstNonEmpty(actor.AuthorizationUserID, actor.User.ID))
	userID := actor.User.ID
	if actor.AuthorizationUserID != "" {
		userID = actor.AuthorizationUserID
	}
	data, err := paged(ctx, actor.WorkspaceKey, userID)
	if err != nil {
		return data, workspaceProjectionError{cause: err}
	}
	filterApplicationScopeProjection(&data, actor.APIKey)
	if !s.authDisabled && len(data.Loops) > 0 {
		readable := s.loopReadableFilter(&data)
		if apiKeyTeamRestrictionSelected(actor.APIKey) {
			inner := readable
			allowed := actor.APIKey.TeamIDs
			readable = func(loop domain.Loop) bool {
				return inner(loop) && (loop.TeamID == "" || slices.Contains(allowed, loop.TeamID))
			}
		}
		data.Loops = slices.DeleteFunc(slices.Clone(data.Loops), func(loop domain.Loop) bool { return !readable(loop) })
	}
	if actor.AuthorizationUserID != "" {
		appData, err := paged(ctx, actor.WorkspaceKey, actor.User.ID)
		if err != nil {
			return data, workspaceProjectionError{cause: err}
		}
		data.Documents = slices.DeleteFunc(data.Documents, func(doc domain.Document) bool {
			return !slices.ContainsFunc(appData.Documents, func(other domain.Document) bool { return other.ID == doc.ID })
		})
		data.Viewer, data.ViewerRole = actor.User, "app"
	}
	if data.Viewer.ID == actor.User.ID && data.Viewer.Via == nil {
		// Records the tool writes keep the caller's attribution ("via <App>", "Flow … on behalf of").
		data.Viewer.Via = actor.User.Via
	}
	// Passkeys are account-scoped metadata. MCP callers may inspect workspace
	// resources, but must not enumerate credentials belonging to other users.
	data.Passkeys = slices.DeleteFunc(data.Passkeys, func(item domain.Passkey) bool { return item.UserID != actor.User.ID })
	for index := range data.Passkeys {
		data.Passkeys[index].CredentialJSON = ""
	}
	data.PasskeyRegistrationChallenges = nil
	reviews := data.Reviews
	documents := slices.Clone(data.Documents)
	initiatives := slices.Clone(data.Initiatives)
	initiativeUpdates := maps.Clone(data.InitiativeUpdates)
	for i := range initiatives {
		initiatives[i].ProjectIDs = slices.Clone(initiatives[i].ProjectIDs)
		initiatives[i].ContributingTeamIDs = slices.Clone(initiatives[i].ContributingTeamIDs)
		initiatives[i].ParentInitiativeIDs = slices.Clone(initiatives[i].ParentInitiativeIDs)
		initiatives[i].LabelIDs = slices.Clone(initiatives[i].LabelIDs)
	}
	request := (&http.Request{}).WithContext(context.WithValue(ctx, apiKeyContextKey{}, actor.APIKey))
	hiddenRestricted := filterBootstrapForAPIKey(&data, request)
	var teams map[string]bool
	allowed := func(id string) bool { return teams[id] }
	if apiKeyTeamRestrictionSelected(actor.APIKey) {
		teams = apiKeyTeamSet(actor.APIKey)
		restored := domain.Bootstrap{Initiatives: initiatives}
		store.HideRestrictedDocumentLinks(&restored, hiddenRestricted)
		data.Initiatives = slices.DeleteFunc(restored.Initiatives, func(item domain.Initiative) bool {
			return !initiativeInTeams(item, data.ViewerRole, allowed, func(id string) bool { return resourceExists(&data, "project", id) })
		})
		data.InitiativeUpdates = initiativeUpdates
		visible := make(map[string]domain.Document, len(data.Documents))
		for _, item := range data.Documents {
			if projectedDocumentRole(item) != "none" {
				visible[item.ID] = item
			}
		}
		workspaceRoles := store.NewDocumentRoleEvaluator(data, nil)
		data.Documents = []domain.Document{}
		for _, item := range documents {
			if projected, ok := visible[item.ID]; ok {
				data.Documents = append(data.Documents, projected)
			} else if !item.Restricted && len(item.TeamIDs) == 0 && len(item.InheritedTeamIDs) == 0 {
				explicit := len(item.Permissions) != 0
				item.Permissions = filterOwned(item.Permissions, func(p domain.DocumentPermission) bool {
					return p.SubjectType != "team" || allowed(p.SubjectID)
				})
				item.ProjectedRole, _ = workspaceRoles.ProjectedRoleWithGrants(item, explicit)
				data.Documents = append(data.Documents, item)
			}
		}
		redactAPIKeyReferences(&data, teams)
	}
	if err := s.filterPreferenceIssueTeams(request, &data); err != nil {
		return domain.Bootstrap{}, err
	}
	if !apiKeyTeamRestrictionSelected(actor.APIKey) {
		return data, nil
	}
	data.Teams = slices.DeleteFunc(data.Teams, func(item domain.Team) bool { return !allowed(item.ID) })
	data.States = slices.DeleteFunc(data.States, func(item domain.WorkflowState) bool { return item.TeamID != "" && !allowed(item.TeamID) })
	data.Issues = slices.DeleteFunc(data.Issues, func(item domain.Issue) bool { return !allowed(item.Team.ID) })
	data.Cycles = slices.DeleteFunc(data.Cycles, func(item domain.Cycle) bool { return !allowed(item.TeamID) })
	data.Projects = slices.DeleteFunc(data.Projects, func(item domain.Project) bool {
		return len(item.TeamIDs) > 0 && !slices.ContainsFunc(item.TeamIDs, allowed)
	})
	data.Labels = slices.DeleteFunc(data.Labels, func(item domain.IssueLabel) bool { return !labelScopeIsWorkspace(item.Scope) && !allowed(item.Scope) })
	data.Documents = slices.DeleteFunc(data.Documents, func(item domain.Document) bool {
		return len(item.TeamIDs) > 0 && !slices.ContainsFunc(item.TeamIDs, allowed)
	})
	data.TeamMembers = slices.DeleteFunc(data.TeamMembers, func(item domain.TeamMember) bool { return !allowed(item.TeamID) })
	// An initiative reaches teams through its lead, contributing teams and
	// linked projects (the projects left above), see initiativeInTeams.
	visibleProjects := make(map[string]bool, len(data.Projects))
	for _, project := range data.Projects {
		visibleProjects[project.ID] = true
	}
	data.Initiatives = slices.DeleteFunc(data.Initiatives, func(item domain.Initiative) bool {
		return !initiativeInTeams(item, data.ViewerRole, allowed, func(id string) bool { return visibleProjects[id] })
	})
	visibleInitiatives := map[string]bool{}
	for _, item := range data.Initiatives {
		visibleInitiatives[item.ID] = true
	}
	for i := range data.Initiatives {
		data.Initiatives[i].ParentInitiativeIDs = slices.DeleteFunc(data.Initiatives[i].ParentInitiativeIDs, func(id string) bool { return !visibleInitiatives[id] })
	}
	data.InitiativeRelations = slices.DeleteFunc(data.InitiativeRelations, func(item domain.InitiativeRelation) bool {
		return !visibleInitiatives[item.InitiativeID] || !visibleInitiatives[item.RelatedInitiativeID]
	})
	// Reviews are linked to issues rather than teams directly. Keep only
	// reviews whose linked issues survived the team projection; unlinked
	// reviews cannot be safely attributed to an allowed team.
	query, err := s.mcpIssueQuery(ctx, actor)
	if err != nil {
		return data, err
	}
	var linkedIDs []string
	for _, review := range reviews {
		linkedIDs = append(linkedIDs, review.IssueIDs...)
	}
	visibleIssues, err := s.store.VisibleIssueRecordIDs(ctx, query, linkedIDs)
	if err != nil {
		return data, err
	}
	data.Reviews = reviews
	data.Reviews = slices.DeleteFunc(data.Reviews, func(review domain.CodeReview) bool {
		if len(review.IssueIDs) == 0 {
			return true
		}
		return !slices.ContainsFunc(review.IssueIDs, func(id string) bool { return visibleIssues[id] })
	})
	for index := range data.Reviews {
		data.Reviews[index].IssueIDs = slices.DeleteFunc(data.Reviews[index].IssueIDs, func(id string) bool { return !visibleIssues[id] })
		data.Reviews[index].TeamReviewers = slices.DeleteFunc(data.Reviews[index].TeamReviewers, func(id string) bool { return !allowed(id) })
	}
	redactAPIKeyReferences(&data, teams)
	return data, nil
}

func (s *server) mcpIssueQuery(ctx context.Context, actor mcpActor) (store.IssueRecordQuery, error) {
	userID := actor.User.ID
	if actor.AuthorizationUserID != "" {
		userID = actor.AuthorizationUserID
	}
	data, access, err := s.store.IssueQueryAccess(ctx, actor.WorkspaceKey, userID)
	q := store.IssueRecordQuery{Workspace: data.Workspace.URLKey, Access: &access, Archived: "all"}
	if apiKeyTeamRestrictionSelected(actor.APIKey) {
		q.AllowedTeamIDs = slices.Clone(actor.APIKey.TeamIDs)
		if q.AllowedTeamIDs == nil {
			q.AllowedTeamIDs = []string{}
		}
	}
	return q, err
}

func (s *server) hydrateMCPIssueArguments(ctx context.Context, actor mcpActor, data *domain.Bootstrap, args map[string]any) error {
	q, err := s.mcpIssueQuery(ctx, actor)
	if err != nil {
		return err
	}
	values := map[string]bool{}
	budget := 1024
	var walk func(any, int)
	walk = func(v any, depth int) {
		budget--
		if budget < 0 || depth > 8 {
			return
		}
		switch x := v.(type) {
		case string:
			if len(x) <= 191 && x != "" {
				values[x] = true
			}
			// Chip text or a link names its issue by the identifier it starts with (see mcpFindIssue).
			if key := agentIssueReferenceKey(x); key != "" && len(key) <= 191 {
				values[key] = true
			}
		case []string:
			for _, v := range x {
				walk(v, depth+1)
			}
		case []any:
			for _, v := range x {
				walk(v, depth+1)
			}
		case map[string]any:
			for _, v := range x {
				walk(v, depth+1)
			}
		}
	}
	// Only resource references need hydration; prose, URLs and patch text do not.
	for _, field := range []string{"id", "issue", "issueId", "parentId", "duplicateOf", "blocks", "blockedBy", "relatedTo", "removeBlocks", "removeBlockedBy", "removeRelatedTo"} {
		walk(args[field], 0)
	}
	if budget < 0 || len(values) > 128 {
		return fmt.Errorf("too many issue references")
	}
	seen := map[string]bool{}
	for value := range values {
		issue, err := s.store.AuthorizedIssueRecord(ctx, q, value)
		if err != nil {
			resource, comment, commentErr := s.store.CommentResource(ctx, q.Workspace, value)
			if commentErr == nil {
				visible, err := s.store.VisibleIssueRecordIDs(ctx, q, []string{resource})
				if err != nil {
					return err
				}
				if visible[resource] || slices.ContainsFunc(data.Documents, func(d domain.Document) bool { return d.ID == resource }) {
					data.Comments[resource] = append(data.Comments[resource], comment)
					if visible[resource] && !seen[resource] {
						parent, err := s.store.IssueRecord(ctx, q.Workspace, resource)
						if err != nil {
							return err
						}
						data.Issues = append(data.Issues, parent)
						seen[resource] = true
					}
				}
			}
			continue
		}
		visible, err := s.store.VisibleIssueRecordIDs(ctx, q, []string{issue.ID})
		if err != nil {
			return err
		}
		if visible[issue.ID] && !seen[issue.ID] {
			seen[issue.ID] = true
			data.Issues = append(data.Issues, issue)
		}
	}
	request := (&http.Request{}).WithContext(ctx)
	data.Issues, err = s.projectIssueRecordReferences(request, *data, q, data.Issues)
	return err
}

func (s *server) pagedMCPIssues(ctx context.Context, actor mcpActor, data domain.Bootstrap, args map[string]any) (any, error) {
	q, err := s.mcpIssueQuery(ctx, actor)
	if err != nil {
		return nil, err
	}
	q.Cursor = stringArg(args, "cursor")
	anchor := time.Now().UTC()
	if q.Cursor != "" {
		var cursor mcpIssuePageCursor
		raw, decodeErr := base64.RawURLEncoding.DecodeString(q.Cursor)
		if decodeErr != nil || json.Unmarshal(raw, &cursor) != nil || cursor.Anchor.IsZero() || cursor.Cursor == "" {
			return nil, fmt.Errorf("invalid issue cursor")
		}
		anchor, q.Cursor = cursor.Anchor, cursor.Cursor
	}
	q.Limit = listPageSize(nil, max(intArg(args, "limit", 50), 1))
	q.Sort = stringArg(args, "orderBy")
	if q.Sort == "" {
		q.Sort = "createdAt"
	}
	q.Direction = "desc"
	q.Summary = true
	fields := stringsArg(args, "fields")
	if slices.Contains(fields, "customerRequestCount") && customerRequestsFeatureEnabled(&data) {
		key := actor.APIKey
		q.CountCustomerRequests = data.ViewerRole != "guest" && (actor.requester == nil || actor.requester.ViewerRole != "guest") &&
			(key.Actor != "app" || apiKeyHasScope(key, "customer:read") || apiKeyHasScope(key, "customer:write"))
	}
	q.IncludeDescription = len(fields) == 0 || slices.Contains(fields, "description")
	if err := s.applyMCPIssueFilters(ctx, &q, data, args, anchor); err != nil {
		return nil, err
	}
	readCtx := ctx
	milestones := store.IssueMilestoneNames{}
	if slices.Contains(fields, "projectMilestone") {
		readCtx = milestones.Context(ctx)
	}
	page, err := s.store.QueryIssueRecords(readCtx, q)
	if err != nil {
		return nil, err
	}
	page.Items, err = s.projectIssueRecordReferences((&http.Request{}).WithContext(ctx), data, q, page.Items)
	if err != nil {
		return nil, err
	}
	if page.NextCursor != "" {
		raw, _ := json.Marshal(mcpIssuePageCursor{Cursor: page.NextCursor, Anchor: anchor})
		page.NextCursor = base64.RawURLEncoding.EncodeToString(raw)
	}
	childIDs := map[string]bool{}
	for _, issue := range page.Items {
		for _, id := range issue.SubIssueIDs {
			if id != "" {
				childIDs[id] = true
			}
		}
	}
	visibleChildren, err := s.visibleActiveMCPSubIssueIDs(ctx, q, childIDs)
	if err != nil {
		return nil, err
	}
	for index := range page.Items {
		page.Items[index].SubIssueIDs = slices.DeleteFunc(page.Items[index].SubIssueIDs, func(id string) bool { return !visibleChildren[id] })
	}
	if len(fields) > 0 {
		items := make([]map[string]any, 0, len(page.Items))
		for _, issue := range page.Items {
			var raw map[string]any
			_ = jsonClone(issue, &raw)
			raw["status"], raw["statusType"] = issue.State.Name, issue.State.Type
			raw["teamId"], raw["createdBy"], raw["createdById"] = issue.Team.ID, issue.Creator, issue.Creator.ID
			if issue.Assignee != nil {
				raw["assigneeId"] = issue.Assignee.ID
			}
			if issue.Delegate != nil {
				raw["delegateId"] = issue.Delegate.ID
			}
			if issue.Project != nil {
				raw["projectId"] = issue.Project.ID
				if id := issue.ProjectMilestoneID; id != nil {
					if name := milestones[[2]string{issue.Project.ID, *id}]; name != "" {
						raw["projectMilestone"] = map[string]any{"id": *id, "name": name}
					}
				}
			}
			if slices.Contains(fields, "triageIntel") {
				raw["triageIntel"] = activeIssueSuggestions(&data, issue.ID)
			}
			if slices.Contains(fields, "attachmentCount") {
				raw["attachmentCount"] = len(issue.Attachments)
			}
			if slices.Contains(fields, "customerRequestCount") {
				raw["customerRequestCount"] = page.CustomerRequestCounts[issue.ID]
			}
			if slices.Contains(fields, "subIssueCount") {
				raw["subIssueCount"] = len(issue.SubIssueIDs)
			}
			if slices.Contains(fields, "hasChildren") {
				raw["hasChildren"] = len(issue.SubIssueIDs) > 0
			}
			// Always carry the human identifier (e.g. ENG-12) so agents never cite internal ids.
			projected := map[string]any{"id": issue.ID, "identifier": issue.Identifier}
			for _, field := range fields {
				switch field {
				case "url":
					projected[field] = mcpIssueURL(data.Workspace.URLKey, issue.Identifier, args)
				default:
					projected[field] = raw[field]
				}
			}
			if slices.Contains(fields, "priority") {
				// The numeric scale (0 = none, 1 = urgent … 4 = low) is easy to misread; ship the label too.
				projected["priorityLabel"] = issue.PriorityLabel
			}
			items = append(items, projected)
		}
		return map[string]any{"items": items, "nextCursor": page.NextCursor}, nil
	}
	return map[string]any{"items": page.Items, "nextCursor": page.NextCursor}, nil
}

// visibleActiveMCPSubIssueIDs projects relationship ids with the same access
// scope as list_issues. Web sub-issue lists omit archived rows, so archived
// children are excluded here even when the parent query includes them.
func (s *server) visibleActiveMCPSubIssueIDs(ctx context.Context, query store.IssueRecordQuery, ids map[string]bool) (map[string]bool, error) {
	visible := map[string]bool{}
	all := make([]string, 0, len(ids))
	for id := range ids {
		all = append(all, id)
	}
	for start := 0; start < len(all); start += 500 {
		end := min(start+500, len(all))
		childQuery := query
		childQuery.Filter = store.IssueFilter{}
		childQuery.CountCustomerRequests = false
		childQuery.TeamIDs, childQuery.ProjectIDs, childQuery.StateIDs, childQuery.ReleaseIDs = nil, nil, nil, nil
		childQuery.IssueIDs = all[start:end]
		childQuery.RestrictToIssueIDs = true
		childQuery.Archived = "false"
		childQuery.Limit = end - start
		childQuery.Cursor = ""
		childQuery.Sort, childQuery.Direction = "", ""
		childQuery.IncludeTotal, childQuery.Summary, childQuery.IncludeDescription = false, true, false
		page, err := s.store.QueryIssueRecords(ctx, childQuery)
		if err != nil {
			return nil, err
		}
		for _, issue := range page.Items {
			visible[issue.ID] = true
		}
	}
	return visible, nil
}

// applyMCPIssueFilters adds list_issues' filters (team, state, assignee, project, dates…) to an issue query; dates
// relative to now (-P1D) are resolved against anchor.
func (s *server) applyMCPIssueFilters(ctx context.Context, q *store.IssueRecordQuery, data domain.Bootstrap, args map[string]any, anchor time.Time) error {
	if err := applyMCPIssueFilterTree(q, args); err != nil {
		return err
	}
	q.SearchText = stringArg(args, "query")
	if !boolArg(args, "includeArchived") {
		q.Archived = "false"
	}
	add := func(field string, values ...string) {
		q.Filter.And = append(q.Filter.And, store.IssueFilter{Field: field, Values: values})
	}
	var teamID string
	if value := stringArg(args, "team"); value != "" {
		team, err := mcpFindTeam(data, value)
		if err != nil {
			return err
		}
		teamID = team.ID
		add("team", teamID)
	}
	if value := stringArg(args, "state"); value != "" {
		states, err := s.issueWorkflowFilterStates(ctx, data, teamID)
		if err != nil {
			return err
		}
		ids := []string{}
		for _, state := range matchWorkflowFilterStates(states, value) {
			ids = append(ids, state.ID)
		}
		add("status", ids...)
	}
	for _, field := range []string{"assignee", "delegate"} {
		value, present := nullableStringArg(args, field)
		if !present {
			continue
		}
		id := ""
		if value != "" && value != "null" {
			user, err := mcpFindUser(data, value)
			if err != nil {
				return err
			}
			id = user.ID
		}
		column := field
		if field == "delegate" {
			column = "delegateId"
		}
		add(column, id)
	}
	if value := stringArg(args, "project"); value != "" {
		project, err := mcpFindProject(data, value)
		if err != nil {
			return err
		}
		add("project", project.ID)
	}
	if value := stringArg(args, "parentId"); value != "" {
		id, err := s.store.AuthorizedIssueRecordID(ctx, *q, value)
		if err != nil {
			return err
		}
		add("parent", id)
	}
	if value := stringArg(args, "label"); value != "" {
		ids := []string{}
		for _, label := range data.Labels {
			if equalFoldAny(value, label.ID, label.Name) {
				ids = append(ids, label.ID)
			}
		}
		add("labels", ids...)
	}
	if value := stringArg(args, "cycle"); value != "" {
		ids := []string{}
		for _, cycle := range data.Cycles {
			if cycleMatches(data, cycle.ID, value) {
				ids = append(ids, cycle.ID)
			}
		}
		add("cycle", ids...)
	}
	if value := stringArg(args, "release"); value != "" {
		ids := []string{}
		for _, release := range data.Releases {
			if equalFoldAny(value, release.ID, release.SlugID) {
				ids = append(ids, release.IssueIDs...)
			}
		}
		add("id", ids...)
	}
	for _, item := range []struct{ arg, field string }{{"hasAttachments", "hasLinks"}, {"hasSubIssues", "hasSubIssues"}} {
		if hasBoolArg(args, item.arg) {
			op := "isNotEmpty"
			if !boolArg(args, item.arg) {
				op = "isEmpty"
			}
			q.Filter.And = append(q.Filter.And, store.IssueFilter{Field: item.field, Operator: op})
		}
	}
	if hasBoolArg(args, "hasCustomerRequests") {
		value := "customer-count:gte:1"
		if !boolArg(args, "hasCustomerRequests") {
			value = "customer-count:0"
		}
		add("customers", value)
	}
	if hasNumberArg(args, "priority") {
		add("priority", strconv.Itoa(intArg(args, "priority", 0)))
	}
	for _, field := range []string{"createdAt", "updatedAt"} {
		if value := stringArg(args, field); value != "" {
			date, err := mcpDateAt(value, anchor)
			if err != nil {
				return err
			}
			q.Filter.And = append(q.Filter.And, store.IssueFilter{Field: field, Operator: "gte", Values: []string{date.Format(time.RFC3339Nano)}})
		}
	}
	return nil
}

func applyMCPIssueFilterTree(q *store.IssueRecordQuery, args map[string]any) error {
	value, ok := args["filter"]
	if !ok {
		return nil
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return store.ErrIssueQuery
	}
	node, err := decodeIssueQuery(string(raw))
	if err != nil {
		return err
	}
	filter := node.storeFilter()
	if err := store.ValidateIssueFilter(filter); err != nil {
		return err
	}
	q.Filter.And = append(q.Filter.And, filter)
	return nil
}

// countMCPIssues counts the issues list_issues would return for the same filters (every page), so an agent
// never counts by paging through lists.
func (s *server) countMCPIssues(ctx context.Context, actor mcpActor, data domain.Bootstrap, args map[string]any) (any, error) {
	q, err := s.mcpIssueQuery(ctx, actor)
	if err != nil {
		return nil, err
	}
	// The common count_issues(team=...) shape is covered by the maintained
	// per-team counters. Avoid a 75k-row COUNT(*) while retaining the general
	// query path for richer predicates.
	if teamValue := stringArg(args, "team"); teamValue != "" && simpleMCPTeamCount(args) {
		team, findErr := mcpFindTeam(data, teamValue)
		if findErr != nil {
			return nil, findErr
		}
		count, countErr := s.store.IssueCountByTeam(ctx, q.Workspace, team.ID, boolArg(args, "includeArchived"))
		if countErr != nil {
			return nil, countErr
		}
		return map[string]any{"count": count}, nil
	}
	if err := s.applyMCPIssueFilters(ctx, &q, data, args, time.Now().UTC()); err != nil {
		return nil, err
	}
	q.Limit, q.Summary, q.IncludeTotal = 1, true, true
	page, err := s.store.QueryIssueRecords(ctx, q)
	if err != nil {
		return nil, err
	}
	if page.Total < 0 {
		return nil, fmt.Errorf("issues could not be counted")
	}
	return map[string]any{"count": page.Total}, nil
}

func simpleMCPTeamCount(args map[string]any) bool {
	// Keep this an allow-list: count_issues deliberately shares its filter
	// surface with list_issues, so a newly added predicate must not be silently
	// ignored by the counter fast path.
	for key := range args {
		// __flowBaseURL is injected into every MCP tool call; it is not a filter.
		if key != "team" && key != "includeArchived" && key != "__flowBaseURL" {
			return false
		}
	}
	return true
}

func activeIssueSuggestions(data *domain.Bootstrap, issueID string) []domain.IssueSuggestion {
	result := make([]domain.IssueSuggestion, 0)
	for _, suggestion := range data.IssueSuggestions {
		if suggestion.IssueID == issueID && suggestion.State == "active" && !suggestion.IsSelfTarget() {
			result = append(result, suggestion)
		}
	}
	return result
}

var mcpDurationPattern = regexp.MustCompile(`^-P(?:(\d+)W)?(?:(\d+)D)?(?:T(?:(\d+)H)?(?:(\d+)M)?(?:(\d+)S)?)?$`)

type mcpIssuePageCursor struct {
	Cursor string    `json:"cursor"`
	Anchor time.Time `json:"anchor"`
}

func mcpDate(value string) (time.Time, error) {
	return mcpDateAt(value, time.Now().UTC())
}

func mcpDateAt(value string, anchor time.Time) (time.Time, error) {
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02"} {
		if date, err := time.Parse(layout, value); err == nil {
			return date, nil
		}
	}
	if matches := mcpDurationPattern.FindStringSubmatch(value); matches != nil && strings.Trim(value, "-PT") != "" {
		var duration time.Duration
		for i, unit := range []time.Duration{7 * 24 * time.Hour, 24 * time.Hour, time.Hour, time.Minute, time.Second} {
			if matches[i+1] == "" {
				continue
			}
			n, err := strconv.ParseInt(matches[i+1], 10, 64)
			if err != nil || n > int64((100*365*24*time.Hour-duration)/unit) {
				return time.Time{}, fmt.Errorf("date duration exceeds 100 years")
			}
			duration += time.Duration(n) * unit
		}
		return anchor.Add(-duration), nil
	}
	return time.Time{}, fmt.Errorf("invalid date %q", value)
}

func filterProjects(data domain.Bootstrap, items []domain.Project, args map[string]any) []domain.Project {
	query := lowerArg(args, "query")
	return slices.DeleteFunc(items, func(item domain.Project) bool {
		if query != "" && !containsFold(item.Name+" "+item.Summary+" "+item.Description, query) || stringArg(args, "state") != "" && !equalFoldAny(stringArg(args, "state"), item.Status.ID, item.Status.Name, item.Status.Type) {
			return true
		}
		if team := stringArg(args, "team"); team != "" && !slices.ContainsFunc(item.TeamIDs, func(id string) bool { return matchesTeamID(data, id, team) }) {
			return true
		}
		if member := stringArg(args, "member"); member != "" && !slices.ContainsFunc(item.MemberIDs, func(id string) bool { user, _ := mcpFindUser(data, id); return matchesUser(&user, data.Viewer, member) }) {
			return true
		}
		if initiative := stringArg(args, "initiative"); initiative != "" && !slices.ContainsFunc(item.Initiatives, func(id string) bool {
			found, _ := mcpFindInitiative(data, id)
			return equalFoldAny(initiative, found.ID, found.Name, found.SlugID)
		}) {
			return true
		}
		return false
	})
}

func (s *server) listMCPComments(ctx context.Context, data domain.Bootstrap, args map[string]any) (any, error) {
	parents := []string{"issueId", "projectId", "initiativeId", "documentId", "milestoneId", "statusUpdateId"}
	provided := []string{}
	for _, key := range parents {
		if value := stringArg(args, key); value != "" {
			provided = append(provided, value)
		}
	}
	if len(provided) != 1 {
		return nil, fmt.Errorf("provide exactly one comment parent")
	}
	id := provided[0]
	page := func(resource string) (any, error) {
		items, cursor, err := s.store.ResourceCommentsPage(ctx, data.Workspace.URLKey, resource, stringArg(args, "cursor"), listPageSize(nil, intArg(args, "limit", 50)))
		return map[string]any{"items": items, "nextCursor": cursor}, err
	}
	if issue, err := mcpFindIssue(data, id); err == nil {
		return page(issue.ID)
	}
	if project, err := mcpFindProject(data, id); err == nil {
		return paginate(store.ChildrenOf(&project).Comments(), args), nil
	}
	if initiative, err := mcpFindInitiative(data, id); err == nil {
		return paginate(initiative.Comments, args), nil
	}
	if document, err := mcpFindDocument(data, id); err == nil {
		items, cursor, err := s.store.ResourceCommentsPage(ctx, data.Workspace.URLKey, document.ID, stringArg(args, "cursor"), listPageSize(nil, intArg(args, "limit", 50)))
		if err != nil {
			return nil, err
		}
		return map[string]any{"items": mcpDocumentCommentViews(items), "nextCursor": cursor}, nil
	}
	for _, project := range data.Projects {
		for _, milestone := range store.ChildrenOf(&project).Milestones() {
			if milestone.ID == id {
				return page(id)
			}
		}
	}
	for _, updates := range appendProjectAndInitiativeUpdates(data) {
		if updates.ID == id {
			return paginate(updates.Comments, args), nil
		}
	}
	return nil, fmt.Errorf("comment parent not found")
}

func mcpCommentParentVisible(data domain.Bootstrap, id string) bool {
	if _, err := mcpFindIssue(data, id); err == nil {
		return true
	}
	if _, err := mcpFindProject(data, id); err == nil {
		return true
	}
	if _, err := mcpFindInitiative(data, id); err == nil {
		return true
	}
	if _, err := mcpFindDocument(data, id); err == nil {
		return true
	}
	for _, project := range data.Projects {
		for _, milestone := range store.ChildrenOf(&project).Milestones() {
			if milestone.ID == id {
				return true
			}
		}
	}
	for _, update := range appendProjectAndInitiativeUpdates(data) {
		if update.ID == id {
			return true
		}
	}
	return false
}

func mcpCommentVisible(data domain.Bootstrap, id string) bool {
	_, visible := mcpVisibleComment(data, id)
	return visible
}

func mcpVisibleComment(data domain.Bootstrap, id string) (found domain.Comment, visible bool) {
	if id == "" {
		return found, false
	}
	in := func(comments []domain.Comment) bool {
		index := slices.IndexFunc(comments, func(comment domain.Comment) bool { return comment.ID == id })
		if index >= 0 {
			found = comments[index]
		}
		return index >= 0
	}
	for parentID, comments := range data.Comments {
		if mcpCommentParentVisible(data, parentID) && in(comments) {
			return found, true
		}
	}
	for _, project := range data.Projects {
		if comment := store.ChildrenOf(&project).Comment(id); comment != nil {
			return *comment, true
		}
		for _, update := range data.ProjectUpdates[project.ID] {
			if in(update.Comments) {
				return found, true
			}
		}
	}
	for _, initiative := range data.Initiatives {
		if in(initiative.Comments) {
			return found, true
		}
		for _, update := range data.InitiativeUpdates[initiative.ID] {
			if in(update.Comments) {
				return found, true
			}
		}
	}
	return found, false
}

type mcpStatusUpdate struct {
	ID         string            `json:"id"`
	Type       string            `json:"type"`
	ParentID   string            `json:"parentId"`
	ParentName string            `json:"parentName,omitempty"`
	Body       string            `json:"body"`
	Health     string            `json:"health"`
	User       domain.User       `json:"user"`
	Comments   []domain.Comment  `json:"comments"`
	Diff       *domain.PulseDiff `json:"diff,omitempty"`
	CreatedAt  time.Time         `json:"createdAt"`
	UpdatedAt  time.Time         `json:"updatedAt"`
}

// statusUpdates lists project or initiative updates with the reference app's filters:
// id, project, initiative, user, createdAt/updatedAt (after an ISO date or
// -P duration), includeArchived, and orderBy createdAt|updatedAt (newest
// first, ties broken by id so pages are stable).
func statusUpdates(data domain.Bootstrap, args map[string]any) (any, error) {
	typeName := stringArg(args, "type")
	if typeName != "project" && typeName != "initiative" {
		return nil, fmt.Errorf("type must be project or initiative")
	}
	since := func(name string) (time.Time, error) {
		value := stringArg(args, name)
		if value == "" {
			return time.Time{}, nil
		}
		date, err := mcpDate(value)
		if err != nil {
			return time.Time{}, fmt.Errorf("%s must be an ISO date or an ISO-8601 duration such as -P1D", name)
		}
		return date, nil
	}
	createdAfter, err := since("createdAt")
	if err != nil {
		return nil, err
	}
	updatedAfter, err := since("updatedAt")
	if err != nil {
		return nil, err
	}
	orderBy := stringArg(args, "orderBy")
	if orderBy == "" {
		orderBy = "createdAt"
	}
	if orderBy != "createdAt" && orderBy != "updatedAt" {
		return nil, fmt.Errorf("orderBy must be createdAt or updatedAt")
	}
	parents := map[string]string{}
	if typeName == "project" {
		if value := stringArg(args, "project"); value != "" {
			project, err := mcpFindProject(data, value)
			if err != nil {
				return nil, err
			}
			parents[project.ID] = project.Name
		} else {
			for _, project := range data.Projects {
				if project.ArchivedAt == nil || boolArg(args, "includeArchived") {
					parents[project.ID] = project.Name
				}
			}
		}
		if value := stringArg(args, "initiative"); value != "" {
			initiative, err := mcpFindInitiative(data, value)
			if err != nil {
				return nil, err
			}
			for id := range parents {
				if !slices.Contains(initiative.ProjectIDs, id) && !slices.ContainsFunc(data.Projects, func(project domain.Project) bool {
					return project.ID == id && slices.Contains(project.Initiatives, initiative.ID)
				}) {
					delete(parents, id)
				}
			}
		}
	} else {
		if stringArg(args, "project") != "" {
			return nil, fmt.Errorf("project filters project updates; use initiative for initiative updates")
		}
		if value := stringArg(args, "initiative"); value != "" {
			initiative, err := mcpFindInitiative(data, value)
			if err != nil {
				return nil, err
			}
			parents[initiative.ID] = initiative.Name
		} else {
			for _, initiative := range data.Initiatives {
				parents[initiative.ID] = initiative.Name
			}
		}
	}
	items := []mcpStatusUpdate{}
	keep := func(item mcpStatusUpdate) {
		if id := stringArg(args, "id"); id != "" && item.ID != id {
			return
		}
		if !matchesUser(&item.User, data.Viewer, stringArg(args, "user")) {
			return
		}
		if !createdAfter.IsZero() && item.CreatedAt.Before(createdAfter) || !updatedAfter.IsZero() && item.UpdatedAt.Before(updatedAfter) {
			return
		}
		items = append(items, item)
	}
	updatedAt := func(created time.Time, edited *time.Time) time.Time {
		if edited != nil && edited.After(created) {
			return *edited
		}
		return created
	}
	if typeName == "project" {
		for parentID, name := range parents {
			for _, update := range data.ProjectUpdates[parentID] {
				keep(mcpStatusUpdate{ID: update.ID, Type: "project", ParentID: parentID, ParentName: name, Body: update.Body, Health: update.Health, User: update.User, Comments: update.Comments, Diff: update.Diff, CreatedAt: update.CreatedAt, UpdatedAt: updatedAt(update.CreatedAt, update.EditedAt)})
			}
		}
	} else {
		for parentID, name := range parents {
			for _, update := range data.InitiativeUpdates[parentID] {
				keep(mcpStatusUpdate{ID: update.ID, Type: "initiative", ParentID: parentID, ParentName: name, Body: update.Body, Health: update.Health, User: update.User, Comments: update.Comments, Diff: update.Diff, CreatedAt: update.CreatedAt, UpdatedAt: updatedAt(update.CreatedAt, update.EditedAt)})
			}
		}
	}
	slices.SortFunc(items, func(a, b mcpStatusUpdate) int {
		left, right := a.CreatedAt, b.CreatedAt
		if orderBy == "updatedAt" {
			left, right = a.UpdatedAt, b.UpdatedAt
		}
		if order := right.Compare(left); order != 0 {
			return order
		}
		return strings.Compare(a.ID, b.ID)
	})
	return paginate(items, args), nil
}

func appendProjectAndInitiativeUpdates(data domain.Bootstrap) []mcpStatusUpdate {
	items := []mcpStatusUpdate{}
	for parentID, updates := range data.ProjectUpdates {
		for _, update := range updates {
			items = append(items, mcpStatusUpdate{ID: update.ID, Type: "project", ParentID: parentID, Comments: update.Comments})
		}
	}
	for parentID, updates := range data.InitiativeUpdates {
		for _, update := range updates {
			items = append(items, mcpStatusUpdate{ID: update.ID, Type: "initiative", ParentID: parentID, Comments: update.Comments})
		}
	}
	return items
}

func (s *server) listAgentSkills(data domain.Bootstrap, args map[string]any) map[string]any {
	items := []map[string]any{}
	settings := data.UserSettings[data.Viewer.ID]
	if strings.TrimSpace(settings.AgentInstructions) != "" {
		items = append(items, map[string]any{"id": "flow-workspace-guidance", "name": "Flow workspace guidance", "instructions": settings.AgentInstructions, "createdAt": settings.UpdatedAt, "updatedAt": settings.UpdatedAt})
	}
	// Personal and team skills too, so skills saved with save_agent_skill are visible to the agent that saved them.
	for _, skill := range data.AgentSkills {
		if skill.UserID == data.Viewer.ID {
			items = append(items, map[string]any{"id": skill.ID, "name": skill.Name, "instructions": skill.Instructions, "scope": "personal", "createdAt": skill.CreatedAt, "updatedAt": skill.UpdatedAt})
		}
	}
	for _, team := range data.Teams {
		for _, skill := range data.TeamSettings[team.ID].AgentSkills {
			items = append(items, map[string]any{"id": skill.ID, "name": skill.Name, "instructions": skill.Instructions, "scope": "team", "teamId": team.ID, "team": team.Name, "enabled": skill.Enabled})
		}
	}
	return paginate(items, args)
}

var markdownImagePattern = regexp.MustCompile(`!\[[^\]]*\]\(([^\s)]+)(?:\s+"[^"]*")?\)|<img[^>]+src=["']([^"']+)["']`)

func extractMarkdownImages(markdown string) map[string]any {
	images := []map[string]string{}
	for _, match := range markdownImagePattern.FindAllStringSubmatch(markdown, -1) {
		url := match[1]
		if url == "" {
			url = match[2]
		}
		images = append(images, map[string]string{"url": url, "markdown": match[0]})
	}
	return map[string]any{"images": images}
}

func searchFlowDocumentation(query string, page int) map[string]any {
	docs := []map[string]string{
		{"title": "Flow MCP", "content": "Connect MCP clients to /mcp for read-write access or /mcp/readonly for read-only access. Flow supports OAuth 2.1 with PKCE and scoped API keys."},
		{"title": "Issues", "content": "Issues belong to a team and can have status, priority, assignee, project, cycle, labels, due date, parent, relations, comments, and attachments."},
		{"title": "Projects and initiatives", "content": "Projects group issues, milestones, resources, updates, members, teams, and initiatives. Initiatives group projects for workspace-level planning."},
		{"title": "Pulse", "content": "Pulse collects project and initiative updates into one feed (For me, Popular, Recent and custom feeds), explains why an update is shown, records what changed since the previous update, and sends daily or weekly summary notifications at 06:00 local time."},
	}
	query = strings.ToLower(strings.TrimSpace(query))
	results := slices.DeleteFunc(docs, func(item map[string]string) bool {
		return query != "" && !containsFold(item["title"]+" "+item["content"], query)
	})
	return map[string]any{"results": results, "page": max(1, page), "hasMore": false}
}

func paginate[T any](items []T, args map[string]any) map[string]any {
	start, err := strconv.Atoi(stringArg(args, "cursor"))
	if start < 0 || start > len(items) || err != nil && stringArg(args, "cursor") != "" {
		start = len(items)
	}
	limit := intArg(args, "limit", 50)
	limit = listPageSize(nil, max(limit, 1))
	end := min(start+limit, len(items))
	next := ""
	if end < len(items) {
		next = strconv.Itoa(end)
	}
	return map[string]any{"items": items[start:end], "nextCursor": next}
}

func mcpFindIssue(data domain.Bootstrap, query string) (domain.Issue, error) {
	query = strings.TrimSpace(query)
	for _, item := range data.Issues {
		if equalFoldAny(query, item.ID, item.Identifier) {
			return item, nil
		}
	}
	// Chip text or a link copied from the conversation ("DEV-42 Fix login", "[DEV-42](…/issue/DEV-42)").
	key := agentIssueReferenceKey(query)
	if key != "" {
		for _, item := range data.Issues {
			if equalFoldAny(key, item.ID, item.Identifier) {
				return item, nil
			}
		}
	}
	// An identifier the issue had before it moved to another team.
	for _, item := range data.Issues {
		if issueAnswersTo(item, query) || key != "" && issueAnswersTo(item, key) {
			return item, nil
		}
	}
	choices := make([]string, 0, min(len(data.Issues), 12))
	for _, item := range data.Issues {
		if item.Identifier != "" {
			choices = append(choices, item.Identifier)
		}
		if len(choices) == 12 {
			break
		}
	}
	return domain.Issue{}, fmt.Errorf("issue %q not found; use an issue ID or identifier%s", query, mcpChoiceHint(choices))
}

// issueAnswersTo reports whether query names the issue: its id, identifier,
// or an identifier it had before it moved to another team.
func issueAnswersTo(issue domain.Issue, query string) bool {
	return equalFoldAny(query, issue.ID, issue.Identifier) || slices.ContainsFunc(issue.PreviousIdentifiers, func(identifier string) bool { return strings.EqualFold(identifier, query) })
}

func mcpFindTeam(data domain.Bootstrap, query string) (domain.Team, error) {
	query = strings.TrimSpace(query)
	for _, item := range data.Teams {
		if equalFoldAny(query, item.ID, item.Key, item.Name) {
			return item, nil
		}
	}
	choices := make([]string, 0, len(data.Teams))
	for _, item := range data.Teams {
		label := item.Key
		if label == "" {
			label = item.Name
		}
		if label != "" {
			choices = append(choices, label)
		}
	}
	return domain.Team{}, fmt.Errorf("team %q not found; use a team ID, key, or name%s", query, mcpChoiceHint(choices))
}

func mcpFindUser(data domain.Bootstrap, query string) (domain.User, error) {
	match := mcpResolveUser(data, query)
	switch match.Status {
	case mcpUserFound:
		return match.found, nil
	case mcpUserAmbiguous:
		candidates := make([]string, 0, len(match.Candidates))
		for _, candidate := range match.Candidates {
			if name, ok := candidate["name"].(string); ok && name != "" {
				candidates = append(candidates, name)
			}
		}
		return domain.User{}, fmt.Errorf("user %q is ambiguous; choose one of: %s", query, strings.Join(candidates, ", "))
	default:
		choices := make([]string, 0, len(data.Users))
		for _, item := range data.Users {
			if item.DisplayName != "" {
				choices = append(choices, item.DisplayName)
			} else if item.Name != "" {
				choices = append(choices, item.Name)
			}
		}
		return domain.User{}, fmt.Errorf("user %q not found; use a user ID, email, display name, or `me`%s", query, mcpChoiceHint(choices))
	}
}

// mcpUserMatch is what one person reference in a bulk request (save_team members, get_user queries) resolved to.
// Bulk requests resolve every reference and report each outcome instead of failing on the first one they cannot
// resolve, so a model adding 40 people learns in one result who was found, who is not in the workspace, and which
// names fit several people.
type mcpUserMatch struct {
	Query  string `json:"query"`
	Status string `json:"status"` // found, not_found or ambiguous
	// User is the person found; Candidates are the people an ambiguous name fits.
	User       map[string]any   `json:"user,omitempty"`
	Candidates []map[string]any `json:"candidates,omitempty"`
	found      domain.User
}

const (
	mcpUserFound     = "found"
	mcpUserNotFound  = "not_found"
	mcpUserAmbiguous = "ambiguous"
	// mcpMaxUserQueries bounds one bulk lookup.
	mcpMaxUserQueries = 250
)

// mcpResolveUser resolves one person reference: "me", a user ID, an email ("Name <email>" too), a name or display
// name (in either order, "Zhang Wei" for Wei Zhang), or an email's local part. A name several people share is
// ambiguous rather than the first match.
func mcpResolveUser(data domain.Bootstrap, query string) mcpUserMatch {
	match := mcpUserMatch{Query: query, Status: mcpUserNotFound}
	ref := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(query), "@"))
	if lt, gt := strings.LastIndex(ref, "<"), strings.LastIndex(ref, ">"); lt >= 0 && gt > lt && strings.Contains(ref[lt:gt], "@") {
		ref = strings.TrimSpace(ref[lt+1 : gt])
	}
	ref = strings.Join(strings.Fields(ref), " ")
	found := func(user domain.User) mcpUserMatch {
		match.Status, match.found, match.User = mcpUserFound, user, mcpUserRef(&user)
		return match
	}
	if ref == "" {
		return match
	}
	if strings.EqualFold(ref, "me") {
		return found(data.Viewer)
	}
	for _, user := range data.Users {
		if user.ID == ref || strings.Contains(ref, "@") && strings.EqualFold(user.Email, ref) {
			return found(user)
		}
	}
	if strings.Contains(ref, "@") {
		return match
	}
	pick := func(matches func(domain.User) bool) bool {
		hits := []domain.User{}
		for _, user := range data.Users {
			if matches(user) && !slices.ContainsFunc(hits, func(hit domain.User) bool { return hit.ID == user.ID }) {
				hits = append(hits, user)
			}
		}
		switch {
		case len(hits) == 1:
			match = found(hits[0])
		case len(hits) > 1:
			match.Status = mcpUserAmbiguous
			for index := range hits {
				match.Candidates = append(match.Candidates, mcpUserRef(&hits[index]))
			}
		}
		return len(hits) > 0
	}
	sameName := func(name string) func(domain.User) bool {
		return func(user domain.User) bool {
			return strings.EqualFold(strings.Join(strings.Fields(user.Name), " "), name) || strings.EqualFold(strings.Join(strings.Fields(user.DisplayName), " "), name)
		}
	}
	if pick(sameName(ref)) {
		return match
	}
	if words := strings.Fields(ref); len(words) == 2 && pick(sameName(words[1]+" "+words[0])) {
		return match
	}
	pick(func(user domain.User) bool {
		local, _, ok := strings.Cut(user.Email, "@")
		return ok && strings.EqualFold(local, ref)
	})
	return match
}

// mcpResolveUsers resolves bulk person references in order; the same person named twice is listed once.
func mcpResolveUsers(data domain.Bootstrap, queries []string) (found []domain.User, unresolved []mcpUserMatch) {
	for _, query := range queries {
		match := mcpResolveUser(data, query)
		if match.Status != mcpUserFound {
			unresolved = append(unresolved, match)
			continue
		}
		if !slices.ContainsFunc(found, func(user domain.User) bool { return user.ID == match.found.ID }) {
			found = append(found, match.found)
		}
	}
	return found, unresolved
}

func mcpFindProject(data domain.Bootstrap, query string) (domain.Project, error) {
	query = strings.TrimSpace(query)
	for _, item := range data.Projects {
		if equalFoldAny(query, item.ID, item.Name, item.SlugID) {
			return item, nil
		}
	}
	// A slug with a stale prefix, a legacy name-only slug, or a project URL.
	if index := domain.ProjectIndexBySlugRef(data.Projects, mcpSlugRef(query, "project")); index >= 0 {
		return data.Projects[index], nil
	}
	choices := make([]string, 0, len(data.Projects))
	for _, item := range data.Projects {
		if item.Name != "" {
			choices = append(choices, item.Name)
		}
	}
	return domain.Project{}, fmt.Errorf("project %q not found; use a project ID, slug, or name%s", query, mcpChoiceHint(choices))
}

func mcpFindInitiative(data domain.Bootstrap, query string) (domain.Initiative, error) {
	query = strings.TrimSpace(query)
	for _, item := range data.Initiatives {
		if equalFoldAny(query, item.ID, item.Name, item.SlugID) {
			return item, nil
		}
	}
	if index := domain.InitiativeIndexBySlugRef(data.Initiatives, mcpSlugRef(query, "initiative")); index >= 0 {
		return data.Initiatives[index], nil
	}
	choices := make([]string, 0, len(data.Initiatives))
	for _, item := range data.Initiatives {
		if item.Name != "" {
			choices = append(choices, item.Name)
		}
	}
	return domain.Initiative{}, fmt.Errorf("initiative %q not found; use an initiative ID, slug, or name%s", query, mcpChoiceHint(choices))
}

func mcpChoiceHint(choices []string) string {
	if len(choices) == 0 {
		return ""
	}
	if len(choices) > 12 {
		choices = choices[:12]
	}
	return "; valid choices: " + strings.Join(choices, ", ")
}

// mcpSlugRef is the slug a project / initiative URL (".../project/<slug>/...")
// names, or the query itself when it is not such a URL.
func mcpSlugRef(query, kind string) string {
	query = strings.TrimSpace(query)
	marker := "/" + kind + "/"
	index := strings.Index(query, marker)
	if index < 0 {
		return query
	}
	rest := query[index+len(marker):]
	if end := strings.IndexAny(rest, "/?#"); end >= 0 {
		rest = rest[:end]
	}
	if unescaped, err := url.PathUnescape(rest); err == nil {
		rest = unescaped
	}
	return rest
}

// Imported and generated document IDs share this prefix.
var mcpDocumentIDPrefix = regexp.MustCompile(`(?i)^document_`)

func (s *server) mcpDocumentTarget(ctx context.Context, data domain.Bootstrap, query string, deleting bool) (domain.Document, error) {
	if deleting {
		ref := strings.TrimSpace(query)
		if !mcpDocumentIDPrefix.MatchString(ref) {
			ref = strings.TrimSpace(mcpSlugRef(ref, "document"))
		}
		for _, item := range data.Documents {
			if equalFoldAny(ref, item.ID) {
				return item, nil
			}
		}
		deleted := func(entry domain.TrashEntry) bool {
			return entry.ResourceType == "document" && strings.EqualFold(entry.ResourceID, ref)
		}
		missing := fmt.Errorf("document %q not found", query)
		if slices.ContainsFunc(data.Trash, deleted) {
			return domain.Document{}, missing
		}
		if mcpDocumentIDPrefix.MatchString(ref) {
			byTitle := func(item domain.Document) bool { return equalFoldAny(query, item.Title) }
			i := slices.IndexFunc(data.Documents, byTitle)
			if i < 0 || slices.ContainsFunc(data.Documents[i+1:], byTitle) {
				return domain.Document{}, missing
			}
			// The ID may name a document outside the caller's teams. This
			// reads every document, so only do it when a title matches.
			all, ok, err := s.store.WorkspaceMetadataFieldsContext(ctx, data.Workspace.URLKey, "documents", "trash")
			if err != nil {
				return domain.Document{}, workspaceProjectionError{cause: err}
			}
			if ok && !slices.ContainsFunc(all.Trash, deleted) && !slices.ContainsFunc(all.Documents, func(d domain.Document) bool { return equalFoldAny(ref, d.ID) }) {
				return data.Documents[i], nil
			}
			return domain.Document{}, missing
		}
	}
	return mcpFindDocument(data, query)
}

func mcpFindDocument(data domain.Bootstrap, query string) (domain.Document, error) {
	query = strings.TrimSpace(query)
	for _, item := range data.Documents {
		if equalFoldAny(query, item.ID, item.SlugID, item.Title) {
			return item, nil
		}
	}
	// Links made before a rename keep the document's earlier slugs.
	for _, item := range data.Documents {
		if equalFoldAny(query, item.PreviousSlugIDs...) {
			return item, nil
		}
	}
	if slug := mcpSlugRef(query, "document"); slug != query {
		for _, item := range data.Documents {
			refs := append([]string{item.ID, item.SlugID, item.Title}, item.PreviousSlugIDs...)
			if equalFoldAny(slug, refs...) {
				return item, nil
			}
		}
	}
	choices := make([]string, 0, len(data.Documents))
	for _, item := range data.Documents {
		if item.Title != "" {
			choices = append(choices, item.Title)
		}
	}
	return domain.Document{}, fmt.Errorf("document %q not found; use a document ID, slug, or title%s", query, mcpChoiceHint(choices))
}

func mcpFindReview(data domain.Bootstrap, query string) (domain.CodeReview, error) {
	for _, item := range data.Reviews {
		if equalFoldAny(query, item.ID, item.SlugID, item.ExternalID, item.URL, strconv.Itoa(item.Number)) || strings.HasSuffix(strings.TrimRight(query, "/"), "/"+item.SlugID) {
			return item, nil
		}
	}
	return domain.CodeReview{}, fmt.Errorf("diff %q not found", query)
}

func stringArg(args map[string]any, key string) string {
	value, _ := args[key].(string)
	return strings.TrimSpace(value)
}
func lowerArg(args map[string]any, key string) string   { return strings.ToLower(stringArg(args, key)) }
func boolArg(args map[string]any, key string) bool      { value, _ := args[key].(bool); return value }
func hasBoolArg(args map[string]any, key string) bool   { _, ok := args[key].(bool); return ok }
func hasNumberArg(args map[string]any, key string) bool { _, ok := args[key].(float64); return ok }
func intArg(args map[string]any, key string, fallback int) int {
	value, ok := args[key].(float64)
	if !ok {
		return fallback
	}
	return int(value)
}
func stringsArg(args map[string]any, key string) []string {
	raw, _ := args[key].([]any)
	result := make([]string, 0, len(raw))
	for _, item := range raw {
		if value, ok := item.(string); ok && strings.TrimSpace(value) != "" {
			result = append(result, strings.TrimSpace(value))
		}
	}
	return result
}

func objectArg(args map[string]any, key string) map[string]any {
	value, _ := args[key].(map[string]any)
	return value
}
func containsFold(value, query string) bool {
	return strings.Contains(strings.ToLower(value), strings.ToLower(query))
}
func equalFoldAny(query string, values ...string) bool {
	if query == "" {
		return false
	}
	return slices.ContainsFunc(values, func(value string) bool { return strings.EqualFold(strings.TrimSpace(query), strings.TrimSpace(value)) })
}
func matchesUser(user *domain.User, viewer domain.User, query string) bool {
	if query == "" {
		return true
	}
	if user == nil {
		return strings.EqualFold(query, "null")
	}
	if strings.EqualFold(query, "me") {
		return user.ID == viewer.ID
	}
	return equalFoldAny(query, user.ID, user.Name, user.DisplayName, user.Email)
}
func matchesTeamID(data domain.Bootstrap, id, query string) bool {
	if query == "" {
		return true
	}
	team, err := mcpFindTeam(data, query)
	return err == nil && team.ID == id
}
func cycleMatches(data domain.Bootstrap, id, query string) bool {
	return slices.ContainsFunc(data.Cycles, func(item domain.Cycle) bool {
		return item.ID == id && equalFoldAny(query, item.ID, item.Name, strconv.Itoa(item.Number))
	})
}
func releasePipelineMatches(data domain.Bootstrap, id, query string) bool {
	return slices.ContainsFunc(data.ReleasePipelines, func(item domain.ReleasePipeline) bool {
		return item.ID == id && equalFoldAny(query, item.ID, item.SlugID, item.Name)
	})
}

func jsonClone[T any](value any, target *T) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, target)
}
