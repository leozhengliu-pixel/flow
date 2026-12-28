package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"slices"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

const (
	postCommitPoll    = 250 * time.Millisecond
	postCommitTimeout = 3 * time.Minute
	postCommitLease   = postCommitTimeout + 30*time.Second
	labelCascadePace  = 75 * time.Millisecond
)

func (s *server) postCommitTriageEditDelay() time.Duration {
	if s.triageEditDebounce > 0 {
		return s.triageEditDebounce
	}
	return triageAIEditDebounce
}

func (s *server) stageTriageWork(plan *store.PostCommitPlan, r *http.Request, data *domain.Bootstrap, issues []domain.Issue) {
	if !triageIntelligenceEnabled(data.WorkspaceSettings) || !slices.ContainsFunc(issues, func(issue domain.Issue) bool { return isTriageIssue(data, &issue) }) {
		return
	}
	key, _ := r.Context().Value(apiKeyContextKey{}).(domain.APIKey)
	job := store.PostCommitJob{Kind: store.PostCommitTriage, Workspace: data.Workspace.URLKey, UserID: authUser(r).ID, CredentialID: key.ID, UseModel: s.agent.Enabled}
	if !job.UseModel {
		job.IDs = make([]string, 0, len(issues))
		for _, issue := range issues {
			job.IDs = append(job.IDs, issue.ID)
		}
		plan.Add(job)
		return
	}
	job.FirstOnly = len(issues) > 1
	for _, issue := range issues {
		if !isTriageIssue(data, &issue) {
			continue
		}
		job.Subject, job.AvailableAt = issue.ID, time.Time{}
		if !job.FirstOnly && issue.SuggestionsGeneratedAt != nil && issue.SuggestionsSource == triageSourceAI {
			if !triageRunEdited.wanted(&issue) {
				continue
			}
			job.AvailableAt = time.Now().Add(s.postCommitTriageEditDelay())
		}
		plan.Add(job)
	}
}

func stageCollaborationWork(plan *store.PostCommitPlan, workspace, document, replaced, compact string, updates []string) {
	if replaced != "" {
		plan.Add(store.PostCommitJob{Kind: store.PostCommitDiscard, Workspace: workspace, IDs: []string{replaced}, ReplacedDocument: document})
	}
	if compact != "" && len(updates) != 0 {
		plan.Add(store.PostCommitJob{Kind: store.PostCommitCompact, Workspace: workspace, Subject: compact, IDs: updates})
	}
}

func stageIssueCollaborationWork(plan *store.PostCommitPlan, workspace string, issue domain.Issue, previous string, updates []string) {
	if issue.DocumentContent == nil {
		return
	}
	if previous == issue.DocumentContent.ID {
		previous = ""
	}
	stageCollaborationWork(plan, workspace, "", previous, issue.DocumentContent.ID, updates)
}

func stageSuggestionPrune(plan *store.PostCommitPlan, workspace, kind string, ids []string) {
	if len(ids) != 0 {
		plan.Add(store.PostCommitJob{Kind: store.PostCommitPrune, Workspace: workspace, Subject: kind, IDs: ids, Before: time.Now().UTC()})
	}
}

func projectEditWithSuggestionPrune(ctx context.Context, plan *store.PostCommitPlan, id string, input domain.ProjectMutationInput, removable func(string) bool, updated *domain.Project) func(*domain.Bootstrap) error {
	return func(data *domain.Bootstrap) error {
		plan.Reset()
		err := projectEditCallback(id, keepUnseenProjectTeams(ctx, data, id, input), removable, updated)(data)
		if err == nil && input.Archived != nil && *input.Archived && updated.ArchivedAt != nil {
			plan.Add(store.PostCommitJob{Kind: store.PostCommitPrune, Workspace: data.Workspace.URLKey, Subject: "project", IDs: []string{id}, Before: *updated.ArchivedAt})
		}
		return err
	}
}

func attachmentUploadNames(attachments []domain.Attachment) []string {
	var names []string
	for _, attachment := range attachments {
		if name := uploadNameFromURL(attachment.URL); name != "" {
			names = append(names, name)
		}
	}
	return names
}

func stageFileCleanup(plan *store.PostCommitPlan, workspace string, keys []string) {
	if len(keys) != 0 {
		plan.Add(store.PostCommitJob{Kind: store.PostCommitDeleteFiles, Workspace: workspace, IDs: keys})
	}
}

func stageTrashCleanup(plan *store.PostCommitPlan, workspace string, collaborationIDs, loopIDs, uploads []string, documentIDs ...string) {
	if len(collaborationIDs) != 0 {
		plan.Add(store.PostCommitJob{Kind: store.PostCommitDiscard, Workspace: workspace, Subject: "document", IDs: collaborationIDs, PurgedDocuments: documentIDs})
	}
	if len(loopIDs) != 0 {
		plan.Add(store.PostCommitJob{Kind: store.PostCommitPurgeLoopRuns, Workspace: workspace, IDs: loopIDs})
	}
	if len(uploads) != 0 {
		plan.Add(store.PostCommitJob{Kind: store.PostCommitReleaseUploads, Workspace: workspace, IDs: uploads})
	}
}

type postCommitDeferred struct{ due time.Time }

func (postCommitDeferred) Error() string { return "post-commit work deferred" }

func (s *server) runPostCommitWork(ctx context.Context, run func(context.Context, store.PostCommitJob) error) {
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		claim, cancel := context.WithTimeout(ctx, 5*time.Second)
		job, err := s.store.ClaimPostCommitJob(claim, time.Now(), postCommitLease)
		cancel()
		if err != nil && job.ID == "" {
			if ctx.Err() == nil {
				slog.Warn("claim post-commit work failed", "error", err)
			}
			timer.Reset(time.Second)
			continue
		}
		if job.ID == "" {
			timer.Reset(postCommitPoll)
			continue
		}
		attempt, cancel := context.WithTimeout(ctx, postCommitTimeout)
		attempt, timing := s.telemetry.BeginJob(attempt, "post_commit")
		if err == nil {
			err = run(s.coldWorkerContext(attempt), job)
		}
		timing.End()
		cancel()
		status := "completed"
		switch {
		case err == nil:
		case errors.Is(err, store.ErrPostCommitLeaseLost):
			status = "lease_lost"
		default:
			status = s.reschedulePostCommitJob(ctx, job, err)
		}
		s.telemetry.RecordPostCommit(job.Kind, status)
		delay := time.Duration(0)
		if job.Kind == store.PostCommitCascadeIssueLabels {
			// A burst can have many independently runnable jobs. Leave time
			// for other work even when the next job is already due.
			delay = labelCascadePace
		}
		timer.Reset(delay)
	}
}

func (s *server) reschedulePostCommitJob(ctx context.Context, job store.PostCommitJob, attemptErr error) string {
	var deferred postCommitDeferred
	status := "deferred"
	if !errors.As(attemptErr, &deferred) {
		status = "retry"
		delay := min(time.Second<<min(job.Attempts-1, 9), 5*time.Minute)
		deferred.due = time.Now().Add(delay)
		slog.Warn("post-commit work will retry", "kind", job.Kind, "job", job.ID, "attempt", job.Attempts, "error", attemptErr)
	}
	retry, done := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer done()
	if err := s.store.RetryPostCommitJob(retry, job, deferred.due); err != nil {
		if errors.Is(err, store.ErrPostCommitLeaseLost) {
			return "lease_lost"
		}
		slog.Warn("post-commit retry could not reschedule", "kind", job.Kind, "job", job.ID, "error", err)
	}
	return status
}

func (s *server) runPostCommitJob(ctx context.Context, job store.PostCommitJob) error {
	switch job.Kind {
	case store.PostCommitProjectProgress:
		err := s.store.RunProjectProgressJob(ctx, job)
		// A fresh source may be awaiting its writer's sequence allocation.
		// Keep polling at the worker cadence through the rescue window.
		// A persistently missing journal entry still backs off normally.
		if errors.Is(err, store.ErrRecordJournalUnavailable) && job.Attempts <= 12 {
			return postCommitDeferred{due: time.Now().Add(postCommitPoll)}
		}
		return err
	case store.PostCommitCascadeIssueLabels:
		return s.store.RunIssueLabelCascadeBatch(ctx, job)
	case store.PostCommitCompact, store.PostCommitDiscard:
		return s.store.FinishCollaborationJob(ctx, job)
	case store.PostCommitTriage:
		return s.runCommittedTriage(ctx, job)
	case store.PostCommitDeleteFiles:
		storage, err := s.storage()
		if err != nil {
			return err
		}
		for _, key := range job.IDs {
			if err := storage.Delete(ctx, key); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	case store.PostCommitPurgeLoopRuns:
		for _, id := range job.IDs {
			if err := s.store.DeleteLoopRuns(ctx, job.Workspace, id); err != nil {
				return err
			}
		}
	case store.PostCommitReleaseUploads:
		if err := s.ensureCurrentWorkspace(ctx, job.Workspace); err != nil {
			return err
		}
		if err := s.releaseTrashedUploads(ctx, job.Workspace, job.IDs); err != nil {
			return err
		}
	case store.PostCommitPrune:
		if err := s.ensureCurrentWorkspace(ctx, job.Workspace); err != nil {
			return err
		}
		if job.Subject == "issue" {
			// A family can be restored in part before this job runs.
			present, err := s.store.VisibleIssueRecordIDs(ctx, store.IssueRecordQuery{Workspace: job.Workspace}, job.IDs)
			if err != nil {
				return err
			}
			job.IDs = slices.DeleteFunc(slices.Clone(job.IDs), func(id string) bool { return present[id] })
			if len(job.IDs) == 0 {
				break
			}
		}
		if err := s.pruneIssueSuggestionTargets(ctx, job.Workspace, job.Subject == "project", postCommitStaleSuggestion(job)); err != nil {
			return err
		}
	default:
		return fmt.Errorf("unknown post-commit job kind")
	}
	return s.store.FinishPostCommitJob(ctx, job)
}

func (s *server) committedTriageActor(ctx context.Context, job store.PostCommitJob) (mcpActor, error) {
	actor := mcpActor{WorkspaceKey: job.Workspace}
	if job.CredentialID != "" {
		live, err := s.store.APIKeyAuthenticationByID(ctx, job.Workspace, job.CredentialID, applicationApproved)
		if err != nil {
			return actor, err
		}
		if live.User.ID != job.UserID {
			return actor, store.ErrAuthForbidden
		}
		actor.User, actor.APIKey = live.User, live.Key
	} else if job.UserID != "" {
		user, err := s.store.UserByID(ctx, job.UserID)
		if err != nil {
			return actor, err
		}
		actor.User = user
	} else if s.store.BoundedMetadataEnabled() {
		// Only without sign-in does a request leave no user; the workspace
		// then has a single one. See runCommittedTriage for jobs of nobody.
		viewer, found, err := s.store.BeginInstalledViewerRead(ctx, job.Workspace)
		if err != nil || !found {
			return actor, err
		}
		defer viewer.Close()
		actor.User = viewer.Viewer()
	} else if data, ok := s.store.WorkspaceMetadataFields(job.Workspace, "viewer"); ok {
		actor.User = data.Viewer
	}
	return actor, nil
}

func postCommitTriageObsolete(err error) bool {
	return errors.Is(err, sql.ErrNoRows) || errors.Is(err, store.ErrAuthForbidden) ||
		errors.Is(err, store.ErrAuthInvalid) || errors.Is(err, store.ErrAuthExpired) ||
		errors.Is(err, store.ErrNoMutation) || errors.Is(err, errInvalid)
}

func (s *server) runCommittedTriage(ctx context.Context, job store.PostCommitJob) error {
	if err := s.ensureCurrentWorkspace(ctx, job.Workspace); err != nil {
		return err
	}
	ctx, release := beginIndependentMetadataOutputReads(ctx)
	defer release()
	var actor mcpActor
	var err error
	team := job.RecoveryTeamID
	if job.UserID == "" && job.CredentialID == "" && !s.authDisabled {
		// Nobody signed in for this issue, so nobody's access applies.
		actor, team, err = s.unattendedTriageActor(ctx, job)
	} else {
		actor, err = s.committedTriageActor(ctx, job)
	}
	if err != nil {
		if postCommitTriageObsolete(err) {
			return s.store.FinishPostCommitJob(ctx, job)
		}
		return err
	}
	ctx = context.WithValue(ctx, triageTeamContextKey{}, team)
	if job.RecoveryTeamID != "" {
		// Recovery has no original request credential. Use the live creator
		// with a scope limited to the issue's team.
		if !s.agent.Enabled {
			return s.store.FinishPostCommitJob(ctx, job)
		}
		if err := s.workspaceAIPolicy(ctx, job.Workspace, actor.User.ID); err != nil {
			if !errors.Is(err, store.ErrAuthForbidden) {
				return err
			}
			return s.store.FinishPostCommitJob(ctx, job)
		}
		actor.APIKey.TeamIDs = []string{job.RecoveryTeamID}
	}
	ctx = store.WithPostCommitCompletion(ctx, "issue.suggestions_generated", job)
	ctx = context.WithValue(ctx, authUserContextKey{}, actor.User)
	ctx = context.WithValue(ctx, apiKeyContextKey{}, actor.APIKey)
	if job.UserID != "" {
		ctx = store.ContextWithActor(ctx, actor.User)
	}
	if !job.UseModel {
		results, err := s.generateTriageIntelligenceForIssues(ctx, job.Workspace, job.IDs)
		if err == nil && len(results) != 0 {
			return nil // The suggestion transaction consumed the job.
		}
		if err == nil || postCommitTriageObsolete(err) {
			return s.store.FinishPostCommitJob(ctx, job)
		}
		return err
	}
	return s.runCommittedTriageModel(ctx, actor, job)
}

func (s *server) runCommittedTriageModel(ctx context.Context, actor mcpActor, job store.PostCommitJob) error {
	query, err := s.triageIssueQuery(ctx, actor)
	if err != nil {
		if postCommitTriageObsolete(err) {
			return s.store.FinishPostCommitJob(ctx, job)
		}
		return err
	}
	issue, err := s.store.AuthorizedIssueRecord(ctx, query, job.Subject)
	if err != nil {
		if postCommitTriageObsolete(err) {
			return s.store.FinishPostCommitJob(ctx, job)
		}
		return err
	}
	reason := triageRunPending
	key := triageRunKey(job.Workspace, issue.ID)
	if job.RecoveryTeamID != "" {
		if job.FirstOnly {
			if issue.UpdatedAt.After(job.Before) {
				return s.store.FinishPostCommitJob(ctx, job)
			}
		} else {
			if issue.SuggestionsGeneratedAt == nil || issue.SuggestionsGeneratedAt.After(job.Before) {
				return s.store.FinishPostCommitJob(ctx, job)
			}
			reason = triageRunUpgrade
		}
	} else if issue.SuggestionsGeneratedAt != nil && !job.FirstOnly {
		switch {
		case triageRunUpgrade.wanted(&issue) && s.workspaceAIPolicy(ctx, job.Workspace, "") == nil:
			if last, ok := s.triageUpgrades.Load(key); ok && time.Since(last.(time.Time)) < triageAIUpgradeRetry {
				return s.store.FinishPostCommitJob(ctx, job)
			}
			reason = triageRunUpgrade
		case triageRunEdited.wanted(&issue):
			reason = triageRunEdited
		}
	}
	if !reason.wanted(&issue) {
		return s.store.FinishPostCommitJob(ctx, job)
	}
	if due := issue.UpdatedAt.Add(s.postCommitTriageEditDelay()); reason == triageRunEdited && time.Now().Before(due) {
		return postCommitDeferred{due: due}
	}
	if !s.claimTriageRun(key) {
		return errors.New("triage run already active")
	}
	clearFailure := false
	defer func() { s.finishTriageRun(key, time.Time{}, clearFailure) }()
	select {
	case triageAISlots <- struct{}{}:
		defer func() { <-triageAISlots }()
	case <-ctx.Done():
		return ctx.Err()
	}
	// Nobody asks the model for an unattended job without the application.
	updated, _, err := s.runTriageIntelligence(ctx, actor, issue.ID, triageRunOptions{useAI: actor.User.ID != "", reason: reason, eventType: "issue.suggestions_generated", recoveryTeam: job.RecoveryTeamID})
	if err == nil && updated.ID != "" {
		clearFailure = true
		return nil
	}
	if err == nil || postCommitTriageObsolete(err) {
		return s.store.FinishPostCommitJob(ctx, job)
	}
	return err
}

func postCommitStaleSuggestion(job store.PostCommitJob) func(domain.IssueSuggestion) bool {
	return func(item domain.IssueSuggestion) bool {
		if !job.Before.IsZero() && item.CreatedAt.After(job.Before) {
			return false
		}
		switch job.Subject {
		case "issue":
			return (item.Type == "similarIssue" || item.Type == "relatedIssue") && slices.Contains(job.IDs, item.SuggestedIssueID)
		case "project":
			return item.Type == job.Subject && slices.Contains(job.IDs, item.SuggestedProjectID)
		case "label":
			return item.Type == job.Subject && slices.Contains(job.IDs, item.SuggestedLabelID)
		case "team":
			return item.Type == job.Subject && slices.Contains(job.IDs, item.SuggestedTeamID)
		case "assignee":
			return item.Type == job.Subject && slices.Contains(job.IDs, item.SuggestedUserID)
		}
		return false
	}
}
