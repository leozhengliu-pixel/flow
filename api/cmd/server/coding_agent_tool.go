package main

import (
	"context"
	"slices"
	"strings"

	"flow/api/internal/coding"
	"flow/api/internal/domain"
)

// The start_coding_session tool (docs/coding-sessions-design.md §15, track
// L). The Flow agent calls it from chat, from a delegated or mentioned issue,
// and from a Loop run ("Autofix bugs" → "Start a coding session"). It follows
// the reference rule: a request to fix, implement or open a PR starts a session
// right away; a request to investigate, plan or create tasks does not (the
// tool re-checks the user's words and refuses with guidance).

const startCodingSessionTool = "start_coding_session"

// codingLoopRunKey carries the running Loop into tool calls.
type codingLoopRunKey struct{}

type codingLoopRun struct {
	loop       domain.Loop
	runID      string
	trigger    loopTrigger
	codeAccess string
}

// withCodingLoopRun marks a Loop run's tool context (loop_runtime.go).
func withCodingLoopRun(ctx context.Context, loop domain.Loop, runID string, trigger loopTrigger, codeAccess string) context.Context {
	return context.WithValue(ctx, codingLoopRunKey{}, codingLoopRun{loop: loop, runID: runID, trigger: trigger, codeAccess: codeAccess})
}

func codingLoopRunFrom(ctx context.Context) (codingLoopRun, bool) {
	run, ok := ctx.Value(codingLoopRunKey{}).(codingLoopRun)
	return run, ok
}

// codingToolError is a tool result the agent can act on.
type codingToolError struct {
	Started bool                   `json:"started"`
	Code    domain.CodingErrorCode `json:"code"`
	Error   string                 `json:"error"`
}

func (s *server) startCodingSessionFromTool(ctx context.Context, actor mcpActor, args map[string]any) (any, error) {
	workspace := actor.WorkspaceKey
	metadata, ok, err := s.store.WorkspaceMetadataFieldsContext(ctx, workspace, "workspaceSettings", "asks", "emailIntakeMessages", "reviews")
	if err != nil {
		return nil, workspaceProjectionError{cause: err}
	}
	if !ok {
		return nil, errNotFound
	}
	if !s.codingEnabled() || !workspaceFeatureEnabled(metadata.WorkspaceSettings, "coding-sessions") {
		return codingToolError{Code: domain.CodingErrSandboxDisabled, Error: "Coding sessions are not enabled in this workspace. Tell the user an admin can turn them on in Settings › Coding sessions."}, nil
	}
	triggers, ok := s.codingTriggers(workspace)
	if !ok {
		return codingToolError{Code: domain.CodingErrSandboxDisabled, Error: "Coding sessions are not available on this server yet."}, nil
	}
	prompt := strings.TrimSpace(stringArg(args, "prompt"))
	request := strings.TrimSpace(firstNonEmpty(stringArg(args, "userRequest"), prompt))
	if prompt == "" {
		return nil, errInvalid
	}
	loopRun, inLoop := codingLoopRunFrom(ctx)
	trigger := coding.IssueTrigger{
		WorkspaceKey: workspace, Settings: metadata.WorkspaceSettings.CodingAgentSettings, SpendLimits: metadata.WorkspaceSettings.SpendLimits,
		Source: domain.CodingSourceAgentChat, CreatorID: firstNonEmpty(actor.AuthorizationUserID, actor.User.ID),
		AnchorAppUserID: s.builtinAgentUserID(ctx, workspace), EnvironmentID: strings.TrimSpace(stringArg(args, "environmentId")),
		CheckIntent: true, Request: request, ContextText: stringArg(args, "repository"),
	}
	var target *domain.Issue
	if issueID := strings.TrimSpace(stringArg(args, "issueId")); issueID != "" {
		// The requesting person's read of the issue, not the server's.
		issue, err := s.codingIssueReadable(ctx, workspace, firstNonEmpty(actor.AuthorizationUserID, actor.User.ID), issueID)
		if err != nil {
			return nil, toolAccessError(err, errNotFound)
		}
		if key := actor.APIKey; key.TeamRestriction == "selected" && !slices.Contains(key.TeamIDs, issue.Team.ID) {
			return nil, errNotFound
		}
		target = &issue
		withIssue := s.issueCodingTrigger(ctx, workspace, metadata, issue, actor.User)
		trigger.Issue, trigger.SourceID, trigger.RecentEnvironmentIDs = withIssue.Issue, issue.ID, withIssue.RecentEnvironmentIDs
		trigger.Prompt = coding.IssuePrompt(*withIssue.Issue, prompt)
		trigger.Source = domain.CodingSourceComment
		if !actor.User.App {
			trigger.Source = domain.CodingSourceAgentChat
		}
		if !inLoop && withIssue.AnchorTaskID != "" {
			// Editors share the delegation's session. The requester remains
			// the author of the turn, including when the agent posts it.
			trigger.AnchorTaskID, trigger.IdempotencyKey = withIssue.AnchorTaskID, withIssue.IdempotencyKey
			task, err := s.store.AgentTask(ctx, workspace, withIssue.AnchorTaskID)
			if err != nil {
				return nil, err
			}
			ownAgent := actor.User.App && actor.User.BuiltinAgent && task.AppUserID == actor.User.ID && task.IssueID == issue.ID
			if ownAgent && actor.AuthorizationUserID == "" && task.CreatorID != "" {
				trigger.CreatorID = task.CreatorID
			}
			if ownAgent && task.CreatorID == trigger.CreatorID {
				trigger.Source = domain.CodingSourceIssue
				trigger.CheckIntent = false
			}
		}
	}
	if !inLoop {
		view := domain.Bootstrap{Viewer: actor.User, ViewerRole: "admin"}
		if !s.authDisabled {
			var err error
			view, _, err = s.store.IssueQueryAccess(ctx, workspace, trigger.CreatorID)
			if err != nil {
				return nil, toolAccessError(err, errNotFound)
			}
		}
		guestRequest := view.ViewerRole == "guest" && actor.User.App && actor.AuthorizationUserID != "" && target != nil
		if agentWorkspacePolicy(metadata.WorkspaceSettings, view.ViewerRole) != nil || view.ViewerRole == "guest" && !guestRequest {
			return codingToolError{Code: domain.CodingErrPermissionDenied, Error: "You cannot start coding sessions in this workspace."}, nil
		}
		if target != nil && issuePermissionRank(issueRole(s, view, *target)) < issuePermissionRank("editor") {
			return codingToolError{Code: domain.CodingErrPermissionDenied, Error: "You cannot change this issue."}, nil
		}
		if guestRequest {
			trigger.AnchorTaskID, trigger.IdempotencyKey = "", ""
			trigger.OwnSessionOnly = true
			trigger.Settings.TrustedExternalSources = nil
			if !trigger.Issue.Origin.External {
				trigger.Issue.Origin = coding.ExternalOrigin{External: true, Source: "guest:" + view.Viewer.ID, Label: firstNonEmpty(view.Viewer.DisplayName, view.Viewer.Name)}
			}
		}
	}
	if inLoop {
		if loopRun.codeAccess != "readWrite" {
			return codingToolError{Code: domain.CodingErrPermissionDenied, Error: "This loop cannot change code: set its code access to read and write (and allow automation access to repositories) to start coding sessions."}, nil
		}
		if trigger.Issue == nil && loopRun.trigger.EntityType == "issue" && loopRun.trigger.EntityID != "" {
			if issue, err := s.codingIssueReadable(ctx, workspace, firstNonEmpty(loopRun.loop.OwnerID, actor.User.ID), loopRun.trigger.EntityID); err == nil {
				withIssue := s.issueCodingTrigger(ctx, workspace, metadata, issue, actor.User)
				trigger.Issue, trigger.RecentEnvironmentIDs = withIssue.Issue, withIssue.RecentEnvironmentIDs
				trigger.Prompt = coding.IssuePrompt(*withIssue.Issue, prompt)
			}
		}
		trigger.Source, trigger.LoopID, trigger.SourceID = domain.CodingSourceLoop, loopRun.loop.ID, loopRun.runID
		trigger.CreatorID = firstNonEmpty(loopRun.loop.OwnerID, trigger.CreatorID)
		trigger.CheckIntent = false // the loop's instructions decided
		trigger.AnchorTaskID = ""
		trigger.IdempotencyKey = "loop:" + loopRun.loop.ID + ":" + loopRun.runID + ":" + trigger.SourceID
		if trigger.Issue != nil {
			trigger.IdempotencyKey += ":" + trigger.Issue.ID
		}
	}
	if trigger.Prompt == "" {
		trigger.Prompt = prompt
	}
	result, err := triggers.StartForIssue(ctx, trigger)
	if err != nil && !codingNotificationOnly(err) {
		if code := coding.TriggerErrorCode(err); code != "" {
			return codingToolError{Code: code, Error: strings.TrimPrefix(err.Error(), "coding trigger: "+string(code)+": ")}, nil
		}
		return nil, err
	}
	if trigger.AnchorTaskID != "" && !result.Created && result.Session != nil && result.Session.Phase == domain.CodingPhaseDone {
		result.Outcome = coding.OutcomeNotStarted
		result.Message = "This delegation's coding session has finished. Send a prompt to the session to resume it."
	}
	return codingToolResult(result), nil
}

// codingToolResult is the compact result the agent sees.
func codingToolResult(result coding.TriggerResult) map[string]any {
	out := map[string]any{"outcome": result.Outcome, "started": result.Outcome == coding.OutcomeStarted || result.Outcome == coding.OutcomeContinued || result.Outcome == coding.OutcomeEnvironmentChosen}
	if result.Session != nil {
		out["sessionId"] = result.Session.ID
		out["agentSessionId"] = result.Session.AgentSessionID
		out["state"] = result.Session.State
		out["phase"] = result.Session.Phase
		out["environmentId"] = result.Session.EnvironmentID
	}
	if result.Approval {
		out["approvalRequired"] = true
		out["message"] = "The request came from an external source, so a team member must approve the session before it runs. Tell the user it is waiting for approval."
	}
	if result.Pick != nil && result.Pick.Ambiguous {
		suggestions := make([]map[string]any, 0, len(result.Pick.Suggestions))
		for _, suggestion := range result.Pick.Suggestions {
			suggestions = append(suggestions, map[string]any{"environmentId": suggestion.EnvironmentID, "name": suggestion.Name, "repository": suggestion.Repository})
		}
		out["environmentSuggestions"] = suggestions
		out["message"] = "The repository is ambiguous; the session asks the user to pick one. You can also call the tool again with environmentId."
	}
	if result.Message != "" && out["message"] == nil {
		out["message"] = result.Message
	}
	if result.Intent != nil {
		out["intent"] = result.Intent.Intent
	}
	return out
}
