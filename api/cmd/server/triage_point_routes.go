package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"hash/fnv"
	"log"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

const (
	triageRefreshStatusTTL = 3 * time.Minute
	maxTriagePointRereads  = 4
	triageRunStripeCount   = 256
)

var triageRefreshQueue = make(chan struct{}, 4*triageAIConcurrentRunsCap)

// triageRunState serializes completion and failure transitions for triageRuns
// so a suggestion read cannot pair a pre-commit snapshot with post-completion
// pending/failed flags. Fixed-size stripes keep memory bounded while avoiding
// retries when unrelated issues finish concurrently.
type triageRunState struct {
	mu      sync.Mutex
	seq     uint64
	stripes [triageRunStripeCount]uint64
}

func triageRunStripe(key string) uint32 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(key))
	return h.Sum32() & (triageRunStripeCount - 1)
}

func (s *server) triageRunSequence() uint64 {
	s.triageRunState.mu.Lock()
	seq := s.triageRunState.seq
	s.triageRunState.mu.Unlock()
	return seq
}

func (s *server) claimTriageRun(key string) bool {
	s.triageRunState.mu.Lock()
	defer s.triageRunState.mu.Unlock()
	_, running := s.triageRuns.LoadOrStore(key, struct{}{})
	return !running
}

func (s *server) releaseTriageRun(key string) {
	s.triageRunState.mu.Lock()
	s.triageRuns.Delete(key)
	s.triageRunState.mu.Unlock()
}

func (s *server) finishTriageRun(key string, failedAt time.Time, clearFailure bool) {
	s.triageRunState.mu.Lock()
	if !failedAt.IsZero() {
		s.triageRefreshFailures.Store(key, failedAt)
	} else if clearFailure {
		s.triageRefreshFailures.Delete(key)
	}
	s.triageRunState.seq++
	s.triageRunState.stripes[triageRunStripe(key)] = s.triageRunState.seq
	s.triageRuns.Delete(key)
	s.triageRunState.mu.Unlock()
}

func (s *server) expireTriageRefreshFailure(key string, failedAt time.Time) {
	s.triageRunState.mu.Lock()
	s.triageRefreshFailures.CompareAndDelete(key, failedAt)
	s.triageRunState.mu.Unlock()
}

func (s *server) triageRunStatus(workspace, issueID string) (running bool, failedAt time.Time, hasFailure bool, keySeq uint64) {
	key := triageRunKey(workspace, issueID)
	s.triageRunState.mu.Lock()
	_, running = s.triageRuns.Load(key)
	if value, ok := s.triageRefreshFailures.Load(key); ok {
		failedAt, hasFailure = value.(time.Time)
	}
	keySeq = s.triageRunState.stripes[triageRunStripe(key)]
	s.triageRunState.mu.Unlock()
	return running, failedAt, hasFailure, keySeq
}

func (s *server) triageRefreshSeqKey(workspace string) string {
	return s.coordinator.CacheKey(workspace, "triage-refresh-seq", "")
}

func (s *server) sharedTriageRefreshSeq(ctx context.Context, workspace string) (uint64, bool) {
	if s.coordinator == nil || workspace == "" {
		return 0, false
	}
	status, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	raw, err := s.coordinator.CacheGet(status, s.triageRefreshSeqKey(workspace))
	if err != nil {
		return 0, false
	}
	if len(raw) == 0 {
		return 0, true
	}
	seq, err := strconv.ParseUint(string(raw), 10, 64)
	if err != nil {
		return 0, false
	}
	return seq, true
}

type triagePointReadKey struct{}
type triagePointRead struct {
	point           *store.PointAuthorization
	issue           domain.Issue
	metadata        domain.Bootstrap
	ref             string
	seq             uint64
	sharedWorkspace string
	sharedSeq       uint64
	hasSharedSeq    bool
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
	return s.readPointTriageFor(r, ref, workspaceKey(r))
}

func (s *server) readPointTriageFor(r *http.Request, ref, sharedWorkspace string) (*triagePointRead, error) {
	seq := s.triageRunSequence()
	var sharedSeq uint64
	var hasSharedSeq bool
	if s.coordinator != nil && r.Method != http.MethodPost && sharedWorkspace != "" {
		sharedSeq, hasSharedSeq = s.sharedTriageRefreshSeq(r.Context(), sharedWorkspace)
	}
	collections := []string{"issueSuggestions", "projects"}
	if r.Method != http.MethodPost {
		collections = append(collections, "labels")
	}
	if read, ok := r.Context().Value(issueReadSnapshotKey{}).(*issueReadAttempt); ok && read.browser && read.detached != nil {
		r = r.WithContext(read.TriagePointContext(r.Context()))
	}
	point, err := s.beginPointAuthorization(r, collections...)
	if err != nil {
		return nil, err
	}
	edit := !s.authDisabled && r.Method == http.MethodPost
	issue, metadata, err := point.TriageIssue(r.Context(), ref, edit)
	if err == nil && edit && issuePermissionRank(issueRole(s, metadata, metadata.Issues[0])) < issuePermissionRank("editor") {
		err = store.ErrAuthForbidden
	}
	if err == nil {
		err = s.validatePointAuthorization(r, point)
	}
	if err != nil {
		point.Close()
		return nil, err
	}
	return &triagePointRead{
		point:           point,
		issue:           issue,
		metadata:        metadata,
		ref:             ref,
		seq:             seq,
		sharedWorkspace: sharedWorkspace,
		sharedSeq:       sharedSeq,
		hasSharedSeq:    hasSharedSeq,
	}, nil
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
	current := read
	var ownedPoint *store.PointAuthorization
	defer func() {
		if ownedPoint != nil {
			ownedPoint.Close()
		}
	}()

	var running, failed bool
	for attempt := 0; ; attempt++ {
		issue, point := current.issue, current.point
		if read, ok := ctx.Value(issueReadSnapshotKey{}).(*issueReadAttempt); ok {
			id, epoch := read.Authority()
			if id != point.Workspace.ID || epoch != point.AccessEpoch() {
				point.Close()
				if id != point.Workspace.ID || !s.retryIssueRead(w, read.detached, read) {
					issueRecordsErrorFor(w, r, store.ErrResourceAccessChanged)
				}
				return
			}
		}
		workspace := point.Workspace.URLKey
		var failedAt time.Time
		var hasFailure bool
		var keySeq uint64
		running, failedAt, hasFailure, keySeq = s.triageRunStatus(workspace, issue.ID)
		failed = hasFailure && (issue.SuggestionsGeneratedAt == nil || issue.SuggestionsGeneratedAt.Before(failedAt))
		stale := !running && keySeq > current.seq
		if s.coordinator != nil && !running && !stale {
			status, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
			pending, _ := s.coordinator.CacheGet(status, s.coordinator.CacheKey(workspace, "triage-refresh", issue.ID))
			if len(pending) != 0 {
				running = true
			} else {
				if failure, _ := s.coordinator.CacheGet(status, s.coordinator.CacheKey(workspace, "triage-refresh-failure", issue.ID)); len(failure) != 0 {
					if at, err := time.Parse(time.RFC3339Nano, string(failure)); err == nil {
						failed = issue.SuggestionsGeneratedAt == nil || issue.SuggestionsGeneratedAt.Before(at)
					}
				}
				if current.hasSharedSeq && current.sharedWorkspace == workspace {
					if afterSharedSeq, ok := s.sharedTriageRefreshSeq(status, workspace); ok && afterSharedSeq != current.sharedSeq {
						stale = true
					}
				}
			}
			cancel()
		}
		if !stale && !s.deliverTriageSuggestions(w, r, current, running, failed, attempt >= maxTriagePointRereads) {
			return
		}
		// Close the stale point read first so work reservations never overlap.
		point.Close()
		if ownedPoint == point {
			ownedPoint = nil
		}
		if attempt >= maxTriagePointRereads {
			issueRecordsErrorFor(w, r, store.ErrResourceAccessChanged)
			return
		}
		ref := firstNonEmpty(current.ref, issue.ID)
		fresh, err := s.readPointTriageFor(r, ref, workspace)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				writeError(w, http.StatusForbidden, "This resource is outside your teams")
				return
			}
			issueRecordsErrorFor(w, r, err)
			return
		}
		ownedPoint = fresh.point
		current = fresh
	}
}

func (s *server) deliverTriageSuggestions(w http.ResponseWriter, r *http.Request, current *triagePointRead, running, failed, last bool) (reread bool) {
	ctx := r.Context()
	issue, point := current.issue, current.point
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
		if id := item.SuggestedLabelID; id != "" {
			visible, err := point.TriageLabelVisible(ctx, id)
			if err != nil {
				issueRecordsErrorFor(w, r, err)
				return
			}
			if !visible {
				continue
			}
		}
		suggestions = append(suggestions, item)
	}
	response := map[string]any{
		"issueId": issue.ID, "suggestionsGeneratedAt": issue.SuggestionsGeneratedAt,
		"suggestions": suggestions, "pending": running || !failed && issue.SuggestionsGeneratedAt == nil,
		"source": issue.SuggestionsSource, "thinking": issue.SuggestionsThinking,
	}
	if failed && !running {
		response["failed"] = true
	}
	if err := s.validateReadCredential(r); err != nil {
		issueRecordsErrorFor(w, r, err)
		return
	}
	settings := current.metadata.WorkspaceSettings
	credential, _ := ctx.Value(authenticatedCredentialKey{}).(authenticatedCredential)
	if _, run := agentRunFrom(ctx); !run && credential.sessionToken != "" && credential.apiKey == nil && documentRecordCredential(r) == nil {
		days := int(workspaceSessionDuration(settings) / (24 * time.Hour))
		if err := s.store.CheckSessionDuration(ctx, credential.sessionToken, days); err != nil {
			if !writeAuthCheckFailure(w, err) {
				issueRecordsErrorFor(w, r, store.ErrAuthForbidden)
			}
			return
		}
		if !s.authorizeAuthenticationPolicy(w, r, current.metadata, point.Role) {
			return
		}
	}
	if !triageIntelligenceEnabled(settings) {
		writeError(w, http.StatusForbidden, "This workspace feature is disabled")
	} else if same, err := point.TriageCurrent(ctx); err != nil {
		issueRecordsErrorFor(w, r, err)
	} else if !same && !last {
		// Another edit moved the revision. Constant edits must not refuse a poll
		// whose authority is still valid, so the last attempt answers.
		return true
	} else {
		writeJSON(w, http.StatusOK, response)
	}
	return false
}

func (s *server) enqueueTriageRefresh(w http.ResponseWriter, r *http.Request, read *triagePointRead) {
	if !triageIntelligenceEnabled(read.metadata.WorkspaceSettings) || !isTriageIssue(&read.metadata, &read.issue) {
		respondMutation(w, fmt.Errorf("%w: Triage Intelligence is disabled or issue is not in triage", errInvalid), http.StatusAccepted, nil)
		return
	}
	workspace, id, user := read.point.Workspace.URLKey, read.issue.ID, authUser(r)
	key := triageRunKey(workspace, id)
	if !s.claimTriageRun(key) {
		writeJSON(w, http.StatusAccepted, map[string]any{"issueId": id, "pending": true})
		return
	}
	select {
	case triageRefreshQueue <- struct{}{}:
	default:
		s.releaseTriageRun(key)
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
			s.releaseTriageRun(key)
			if err != nil {
				writeError(w, http.StatusServiceUnavailable, "Could not refresh suggestions")
			} else {
				writeJSON(w, http.StatusAccepted, map[string]any{"issueId": id, "pending": true})
			}
			return
		}
	}
	finishShared := func(failedAt time.Time, clearFailure, bumpSeq bool) {
		if s.coordinator == nil {
			return
		}
		status, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		if !failedAt.IsZero() {
			_ = s.coordinator.CacheSet(status, failureKey, []byte(failedAt.Format(time.RFC3339Nano)), triageRefreshStatusTTL)
		} else if clearFailure {
			_ = s.coordinator.CacheDel(status, failureKey)
		}
		if bumpSeq {
			_, _ = s.coordinator.CacheIncr(status, s.triageRefreshSeqKey(workspace))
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
		var failedAt time.Time
		clearFailure := false
		defer func() {
			finishShared(failedAt, clearFailure, true)
			s.finishTriageRun(key, failedAt, clearFailure)
			if !failedAt.IsZero() {
				s.backgroundWork().afterFunc(triageRefreshStatusTTL, func() { s.expireTriageRefreshFailure(key, failedAt) })
			}
			<-triageRefreshQueue
		}()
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
		if err := run(); err != nil {
			log.Print("refresh triage suggestions: run failed")
			failedAt = time.Now().UTC()
		} else {
			clearFailure = true
		}
	}) {
		finishShared(time.Time{}, false, false)
		<-triageRefreshQueue
		s.releaseTriageRun(key)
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
