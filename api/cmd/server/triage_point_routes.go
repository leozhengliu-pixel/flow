package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net/http"
	"slices"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

const triageRefreshStatusTTL = 3 * time.Minute

var triageRefreshQueue = make(chan struct{}, 4*triageAIConcurrentRunsCap)

type triagePointReadKey struct{}
type triagePointRead struct {
	point    *store.PointAuthorization
	issue    domain.Issue
	metadata domain.Bootstrap
}

func pointTriageReference(r *http.Request) (string, bool) {
	_, ref, tail, ok := issuePathReference(r.URL.Path)
	if !ok || ref == "batch" || !pointWorkspaceQuery(r) {
		return "", false
	}
	if tail == "/suggestions" && (r.Method == http.MethodGet || r.Method == http.MethodHead) || tail == "/suggestions/refresh" && r.Method == http.MethodPost {
		return ref, true
	}
	return "", false
}

func (s *server) readPointTriage(r *http.Request, ref string) (*triagePointRead, error) {
	point, err := s.beginPointAuthorization(r)
	if err != nil {
		return nil, err
	}
	edit := !s.authDisabled && r.Method == http.MethodPost
	issue, metadata, err := point.TriageIssue(r.Context(), ref, edit)
	if err == nil && edit && issuePermissionRank(issueRole(s, metadata, metadata.Issues[0])) < issuePermissionRank("editor") {
		err = store.ErrAuthForbidden
	}
	if err == nil {
		err = point.Validate(r.Context())
	}
	if err != nil {
		point.Close()
		return nil, err
	}
	return &triagePointRead{point: point, issue: issue, metadata: metadata}, nil
}

func (s *server) triagePointAuthorization(r *http.Request, ref string) bool {
	if !s.authDisabled {
		if allowed, handled := s.boundedEmptyLegacyIssueDenial(r, workspaceKey(r)); handled {
			return allowed
		}
	}
	read, err := s.readPointTriage(r, ref)
	if err == nil {
		if registerRequestReadClose(r.Context(), read.point.Close) {
			*r = *r.WithContext(context.WithValue(r.Context(), triagePointReadKey{}, read))
			return true
		}
		read.point.Close()
		err = store.ErrBoundedMetadataCoverage
	}
	if !errors.Is(err, sql.ErrNoRows) {
		noteAuthorizationError(r, err)
	}
	return false
}

func (s *server) listPointTriageSuggestions(w http.ResponseWriter, r *http.Request, read *triagePointRead) {
	ctx := r.Context()
	issue, point := read.issue, read.point
	items, err := point.ActiveTriageSuggestions(ctx, issue.ID)
	if err != nil {
		issueRecordsErrorFor(w, r, err)
		return
	}
	var issueIDs []string
	for _, item := range items {
		if item.SuggestedIssueID != "" && !slices.Contains(issueIDs, item.SuggestedIssueID) {
			issueIDs = append(issueIDs, item.SuggestedIssueID)
		}
	}
	visibleIssues, err := point.VisibleIssues(ctx, store.IssueRecordQuery{}, issueIDs)
	if err != nil {
		issueRecordsErrorFor(w, r, err)
		return
	}
	projects := map[string]bool{}
	suggestions := items[:0]
	for _, item := range items {
		if item.SuggestedIssueID != "" && !visibleIssues[item.SuggestedIssueID] || item.SuggestedTeamID != "" && !point.TeamVisible(item.SuggestedTeamID) {
			continue
		}
		if id := item.SuggestedProjectID; id != "" {
			visible, checked := projects[id]
			if !checked {
				visible, err = point.ProjectVisible(ctx, id)
				if err != nil {
					issueRecordsErrorFor(w, r, err)
					return
				}
				projects[id] = visible
			}
			if !visible {
				continue
			}
		}
		suggestions = append(suggestions, item)
	}
	if err := point.Validate(ctx); err != nil {
		issueRecordsErrorFor(w, r, err)
		return
	}
	workspace := point.Workspace.URLKey
	key := triageRunKey(workspace, issue.ID)
	failed := false
	if value, ok := s.triageRefreshFailures.Load(key); ok {
		failed = issue.SuggestionsGeneratedAt == nil || issue.SuggestionsGeneratedAt.Before(value.(time.Time))
	}
	running := s.triageRunActive(workspace, issue.ID)
	if s.coordinator != nil && !running {
		status, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
		pending, _ := s.coordinator.CacheGet(status, s.coordinator.CacheKey(workspace, "triage-refresh", issue.ID))
		if len(pending) != 0 {
			running = true
		} else if failure, _ := s.coordinator.CacheGet(status, s.coordinator.CacheKey(workspace, "triage-refresh-failure", issue.ID)); len(failure) != 0 {
			if at, err := time.Parse(time.RFC3339Nano, string(failure)); err == nil {
				failed = issue.SuggestionsGeneratedAt == nil || issue.SuggestionsGeneratedAt.Before(at)
			}
		}
		cancel()
	}
	if !failed && !running && s.agent.Enabled && triageIntelligenceEnabled(read.metadata.WorkspaceSettings) && isTriageIssue(&read.metadata, &issue) {
		lost := issue.SuggestionsGeneratedAt == nil && time.Since(issue.UpdatedAt) > s.triageIntelligenceTimeout()+30*time.Second
		if lost || issue.SuggestionsGeneratedAt != nil {
			actor := mcpActor{WorkspaceKey: workspace, User: point.Viewer}
			if credential := documentRecordCredential(r); credential != nil {
				actor.APIKey = *credential
			}
			running = s.refreshTriageIntelligence(ctx, actor, &issue, triageRefreshScope{upgrade: true})
		}
	}
	response := map[string]any{
		"issueId": issue.ID, "suggestionsGeneratedAt": issue.SuggestionsGeneratedAt,
		"suggestions": suggestions, "pending": running || !failed && issue.SuggestionsGeneratedAt == nil,
		"source": issue.SuggestionsSource, "thinking": issue.SuggestionsThinking,
	}
	if failed && !running {
		response["failed"] = true
	}
	writeJSON(w, http.StatusOK, response)
}

func (s *server) enqueueTriageRefresh(w http.ResponseWriter, r *http.Request, read *triagePointRead) {
	if !triageIntelligenceEnabled(read.metadata.WorkspaceSettings) || !isTriageIssue(&read.metadata, &read.issue) {
		respondMutation(w, fmt.Errorf("%w: Triage Intelligence is disabled or issue is not in triage", errInvalid), http.StatusAccepted, nil)
		return
	}
	workspace, id, user := read.point.Workspace.URLKey, read.issue.ID, authUser(r)
	key := triageRunKey(workspace, id)
	if _, running := s.triageRuns.LoadOrStore(key, struct{}{}); running {
		writeJSON(w, http.StatusAccepted, map[string]any{"issueId": id, "pending": true})
		return
	}
	select {
	case triageRefreshQueue <- struct{}{}:
	default:
		s.triageRuns.Delete(key)
		writeError(w, http.StatusServiceUnavailable, "Could not refresh suggestions")
		return
	}
	var sharedKey, failureKey, claim string
	if s.coordinator != nil {
		sharedKey = s.coordinator.CacheKey(workspace, "triage-refresh", id)
		failureKey = s.coordinator.CacheKey(workspace, "triage-refresh-failure", id)
		claim = idgen.New("triage-")
		status, cancel := context.WithTimeout(r.Context(), 100*time.Millisecond)
		claimed, err := s.coordinator.CacheSetNX(status, sharedKey, []byte(claim), triageRefreshStatusTTL)
		cancel()
		if !claimed || err != nil {
			<-triageRefreshQueue
			s.triageRuns.Delete(key)
			if err != nil {
				writeError(w, http.StatusServiceUnavailable, "Could not refresh suggestions")
			} else {
				writeJSON(w, http.StatusAccepted, map[string]any{"issueId": id, "pending": true})
			}
			return
		}
	}
	finishShared := func(failedAt time.Time) {
		if s.coordinator == nil {
			return
		}
		status, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		if !failedAt.IsZero() {
			_ = s.coordinator.CacheSet(status, failureKey, []byte(failedAt.Format(time.RFC3339Nano)), triageRefreshStatusTTL)
		}
		_ = s.coordinator.CacheDeleteClaim(status, sharedKey, claim)
	}
	credential := documentRecordCredential(r)
	credentialID := ""
	if credential != nil {
		credentialID = credential.ID
	}
	cookie, _ := r.Cookie(sessionCookieName)
	identity, chat := chatIdentityFromRequest(r)
	audit, _ := store.AuditRequestFrom(r.Context())
	if !s.goBackground(func(lifetime context.Context) {
		defer func() { <-triageRefreshQueue }()
		defer s.triageRuns.Delete(key)
		ctx, cancel := context.WithTimeout(s.coldWorkerContext(lifetime), s.triageIntelligenceTimeout()+30*time.Second)
		defer cancel()
		ctx, release := beginIndependentMetadataOutputReads(ctx)
		defer release()
		run := func() error {
			select {
			case triageAISlots <- struct{}{}:
				defer func() { <-triageAISlots }()
			case <-ctx.Done():
				return ctx.Err()
			}
			request, err := http.NewRequestWithContext(ctx, http.MethodPost, "/api/issue-records/"+id+"/suggestions/refresh", nil)
			if err != nil {
				return err
			}
			if cookie != nil {
				request.AddCookie(cookie)
			}
			if chat {
				request = request.WithContext(withChatIdentityAuthentication(ctx, identity))
			}
			check := func() (mcpActor, error) { return s.recheckTriageRefresh(request, workspace, id, user, credentialID) }
			actor, err := check()
			if err != nil {
				return err
			}
			options := triageRunOptions{useAI: true, bumpVersion: true, eventType: "issue.suggestions_refreshed", beforeWrite: func() error {
				live, err := check()
				if err == nil && (!slices.Equal(actor.APIKey.TeamIDs, live.APIKey.TeamIDs) || actor.APIKey.TeamRestriction != live.APIKey.TeamRestriction) {
					return store.ErrAuthForbidden
				}
				return err
			}}
			ctx = store.WithAuditRequest(store.ContextWithActor(ctx, actor.User), audit)
			_, _, err = s.runTriageIntelligence(ctx, actor, id, options)
			return err
		}
		var failedAt time.Time
		if err := run(); err != nil {
			log.Print("refresh triage suggestions: run failed")
			failedAt = time.Now().UTC()
			s.triageRefreshFailures.Store(key, failedAt)
			s.backgroundWork().afterFunc(triageRefreshStatusTTL, func() { s.triageRefreshFailures.CompareAndDelete(key, failedAt) })
		} else {
			s.triageRefreshFailures.Delete(key)
		}
		finishShared(failedAt)
	}) {
		finishShared(time.Time{})
		<-triageRefreshQueue
		s.triageRuns.Delete(key)
		writeError(w, http.StatusServiceUnavailable, "Could not refresh suggestions")
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"issueId": id, "pending": true})
}

func (s *server) recheckTriageRefresh(r *http.Request, workspace, id string, user domain.User, credentialID string) (mcpActor, error) {
	ctx := r.Context()
	actor := mcpActor{WorkspaceKey: workspace, User: user}
	if err := s.ensureCurrentWorkspace(ctx, workspace); err != nil {
		return actor, err
	}
	if credentialID != "" {
		live, err := s.store.APIKeyAuthenticationByID(ctx, workspace, credentialID, applicationApproved)
		if err != nil {
			return actor, err
		}
		if live.User.ID != user.ID || !apiKeyAllowsRequest(r, live.Key) {
			return actor, store.ErrAuthForbidden
		}
		live.User.Via = user.Via
		actor.User, actor.APIKey = live.User, live.Key
		ctx = context.WithValue(ctx, apiKeyContextKey{}, live.Key)
	} else if !s.authDisabled {
		if _, chat := chatIdentityFromRequest(r); !chat {
			cookie, err := r.Cookie(sessionCookieName)
			if err != nil {
				return actor, err
			}
			live, err := s.store.AuthenticatePollingSession(ctx, cookie.Value)
			if err != nil {
				return actor, err
			}
			if live.ID != user.ID {
				return actor, store.ErrAuthForbidden
			}
			actor.User = live
		}
	}
	ctx = context.WithValue(ctx, workspaceKeyContextKey{}, workspace)
	ctx = context.WithValue(ctx, authUserContextKey{}, actor.User)
	read, err := s.readPointTriage(r.WithContext(ctx), id)
	if err != nil {
		return actor, err
	}
	defer read.point.Close()
	if !triageIntelligenceEnabled(read.metadata.WorkspaceSettings) || !isTriageIssue(&read.metadata, &read.issue) {
		return actor, errInvalid
	}
	if credentialID == "" && !s.authDisabled {
		if identity, chat := chatIdentityFromRequest(r); chat {
			if !chatIdentityWithinSession(identity, workspaceSessionDuration(read.metadata.WorkspaceSettings), time.Now()) {
				return actor, store.ErrAuthExpired
			}
		} else {
			cookie, _ := r.Cookie(sessionCookieName)
			days := read.metadata.WorkspaceSettings.SessionDurationDays
			if days < 1 {
				days = 30
			}
			if err := s.store.EnforceSessionDuration(ctx, cookie.Value, days); err != nil {
				return actor, err
			}
		}
		if s.workspaceAuthenticationFailure(ctx, workspace, read.metadata, read.point.Role, s.policyPrincipalFor(ctx, r), false) != nil {
			return actor, store.ErrAuthForbidden
		}
	}
	return actor, nil
}
