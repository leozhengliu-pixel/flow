package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

type realtimeSessionKey struct{}
type realtimeSession struct {
	workspaceID string
	read        *store.IssueReadSnapshot
	metadata    domain.Bootstrap
	access      store.IssueRecordAccess
}

func (s *server) realtimeSessionRead(r *http.Request, workspace string) bool {
	if r.Method != http.MethodGet || r.URL.Path != "/api/realtime/events" || workspace == "" ||
		r.URL.RawQuery != "" && !s.peerSnapshot(r, workspace) ||
		r.Header.Get("Last-Event-ID") != "" || r.Header.Get("X-Flow-Sync") != "" ||
		s.authDisabled || s.coordinator == nil || !s.store.BoundedMetadataEnabled() || !s.store.RecordJournalReady() {
		return false
	}
	// Match EventSource's parameter order. realtimeEvents checks the ID
	// against the snapshot before registering the subscriber.
	header := r.Header.Get("X-Workspace-Key")
	if r.URL.RawQuery == "" {
		if header != workspace {
			return false
		}
	} else {
		query := "workspace=" + url.QueryEscape(workspace) + "&issues=paged"
		values := r.URL.Query()
		if id := values.Get("workspaceId"); id != "" {
			summary := values.Get("sync") == "2"
			if summary {
				query += "&sync=2"
			}
			query += "&workspaceId=" + url.QueryEscape(id)
			if surface := values.Get("surface"); summary && (surface == "projects-page" || surface == "initiatives-page") {
				query += "&surface=" + surface
				if epoch := values.Get("authzEpoch"); epoch != "" {
					query += "&authzEpoch=" + url.QueryEscape(epoch)
				}
			}
			if since := values.Get("since"); since != "" {
				seq, err := strconv.ParseUint(since, 10, 63)
				if err != nil {
					return false
				}
				query += "&since=" + strconv.FormatUint(seq, 10)
			}
		}
		if header != "" || r.URL.RawQuery != query {
			return false
		}
	}
	mux, _ := r.Context().Value(coldAuthorizationMuxKey{}).(*http.ServeMux)
	if mux == nil {
		return false
	}
	_, pattern := mux.Handler(r)
	if pattern != "GET /api/realtime/events" {
		return false
	}
	_, run := agentRunFrom(r.Context())
	return !run && (&writeAdmission{rule: personalPointWrite}).bindCredential(r)
}

// End the SQL snapshot before Redis, registration or any network write.
// Retain the policy reservation only until the initial roster is checked.
func (s *server) endRealtimeSessionRead(w http.ResponseWriter, r *http.Request, data domain.Bootstrap, access store.IssueRecordAccess) bool {
	attempt := r.Context().Value(issueReadSnapshotKey{}).(*issueReadAttempt)
	live, err := attempt.End()
	if err != nil {
		attempt.Close()
		issueRecordsErrorFor(w, r, err)
		return false
	}
	// Inbox and drafts own separate SQL reads. Keep the policy for delivery.
	if r.URL.Path != "/api/realtime/events" {
		attempt.detached = live
		ctx := context.WithValue(live, issueRequestAccessKey{}, r.Context().Value(issueRequestAccessKey{}))
		if point := projectPointReadFor(r); point != nil {
			ctx = context.WithValue(ctx, projectPointReadKey{}, point)
		}
		*r = *r.WithContext(context.WithValue(ctx, issueReadSnapshotKey{}, attempt))
		return true
	}
	session := &realtimeSession{workspaceID: data.Workspace.ID, read: attempt.IssueReadSnapshot, metadata: data, access: access}
	*r = *r.WithContext(context.WithValue(live, realtimeSessionKey{}, session))
	return true
}

func (session *realtimeSession) release() {
	if session.read != nil {
		session.read.Close()
		session.read = nil
		session.metadata = domain.Bootstrap{}
		session.access = store.IssueRecordAccess{}
	}
}

func (s *server) initialRealtimePresence(r *http.Request, session *realtimeSession, values []domain.Presence) ([]domain.Presence, error) {
	if session == nil {
		return s.pagedPresence(r, values)
	}
	query := store.IssueRecordQuery{Workspace: workspaceKey(r)}
	query.Access, query.AllowedTeamIDs = s.issueRecordAccess(r, session.metadata, session.access)
	return s.pagedPresenceFor(r, session.metadata, query, values)
}

// Keep the original subscription and cursor. A policy change while we
// registered can invalidate the roster, but registering again could drop
// events queued since the first head read. No response has started yet.
func (s *server) admitRealtimePresence(w http.ResponseWriter, r *http.Request, session *realtimeSession, values []domain.Presence, stopped, refuseOpening func() bool) ([]domain.Presence, bool) {
	for attempt := 0; ; attempt++ {
		visible, err := s.initialRealtimePresence(r, session, values)
		if stopped() {
			return nil, false
		}
		if err != nil {
			if !refuseOpening() && !writeStoreReadUnavailable(w, err) {
				issueRecordsError(w, err)
			}
			return nil, false
		}
		if session == nil {
			return visible, true
		}
		// A session that ended meanwhile fails the sign-in rules too, but its
		// answer asks for a new sign-in.
		refused := &scimBulkRecorder{header: http.Header{}}
		policy := r.WithContext(session.read.RealtimePolicyContext(r.Context()))
		if !s.authorizeAuthenticationPolicy(refused, policy, session.metadata, session.metadata.ViewerRole) {
			session.release()
			if err := s.freshStreamCredentialError(r.Context()); err != nil {
				// A live session can fail the same sign-in rule twice. Keep
				// the policy response when it names the required step.
				var policy struct{ Code string }
				if !errors.Is(err, errStreamPolicyRefused) || refused.status != http.StatusForbidden ||
					json.Unmarshal(refused.body.Bytes(), &policy) != nil || policy.Code == "" {
					writeStreamCredentialError(w, err)
					return nil, false
				}
			}
			maps.Copy(w.Header(), refused.header)
			w.WriteHeader(refused.status)
			_, _ = w.Write(refused.body.Bytes())
			return nil, false
		}
		err = s.checkRealtimeCredential(r, session)
		if stopped() {
			return nil, false
		}
		if err == nil {
			session.release()
			return visible, true
		}
		if attempt == 0 && err == store.ErrResourceAccessChanged && r.Context().Err() == nil &&
			!strings.HasPrefix(authUser(r).ID, "app_") && s.realtimeSessionRead(r, workspaceKey(r)) {
			// End returned the live context. Release the old policy before
			// admission, then filter the original roster using the new one.
			_, previous := session.read.Authority()
			session.release()
			if !s.authorizeWorkspaceRequest(w, r, authUser(r)) {
				return nil, false
			}
			fresh, _ := r.Context().Value(realtimeSessionKey{}).(*realtimeSession)
			if fresh != nil && fresh != session {
				defer fresh.release()
				_, current := fresh.read.Authority()
				if fresh.workspaceID == session.workspaceID && realtimeEpochAdvanced(previous, current) {
					session = fresh
					continue
				}
			}
		}
		session.release()
		if !writeAuthorizationReadFailure(w, r, err) {
			// Without an answer about the credential this is not a refusal.
			writeStreamCredentialError(w, cmp.Or(s.freshStreamCredentialError(r.Context()), errStreamAccessRefused))
		}
		return nil, false
	}
}

// A different journal generation cannot validate the original cursor.
func realtimeEpochAdvanced(previous, current string) bool {
	generation, value, ok := strings.Cut(previous, ":")
	next, number, found := strings.Cut(current, ":")
	if !ok || !found || generation == "" || generation != next {
		return false
	}
	before, err := strconv.ParseInt(value, 10, 64)
	after, nextErr := strconv.ParseInt(number, 10, 64)
	return err == nil && nextErr == nil && before >= 0 && after > before
}

func (s *server) checkRealtimeCredential(r *http.Request, session *realtimeSession) error {
	credential, ok := r.Context().Value(authenticatedCredentialKey{}).(authenticatedCredential)
	cookie, cookieErr := r.Cookie(sessionCookieName)
	userID := authUser(r).ID
	var err error
	switch {
	case !ok || cookieErr != nil || credential.apiKey != nil || credential.userID != userID ||
		credential.sessionToken == "" || cookie.Value != credential.sessionToken:
		err = store.ErrAuthForbidden
	case strings.HasPrefix(userID, "app_"):
		// Application sessions additionally validate the installation.
		if err = s.issueReadCredentialValid(r.Context(), r); err == nil {
			err = session.read.ValidateMember(workspaceKey(r), userID)
		}
	default:
		err = session.read.ValidateRealtimeSession(r.Context(), workspaceKey(r), credential.sessionToken, userID)
	}
	return err
}

// Each roster uses a single source, including when a lagging replica must
// recover documents from SQL. Keep the original team policy for visibility.
func (s *server) sessionDocumentPresence(r *http.Request, session *realtimeSession, data domain.Bootstrap, values []domain.Presence) ([]domain.Presence, error) {
	ctx := r.Context()
	point, err := s.store.BeginPointAuthorization(ctx, workspaceKey(r), authUser(r).ID, nil, "documents")
	if err != nil {
		return nil, err
	}
	defer point.Close()
	if point.Workspace.ID != session.workspaceID || data.Workspace.ID != session.workspaceID {
		return nil, store.ErrAuthForbidden
	}
	visible := make(map[string]bool)
	filtered := make([]domain.Presence, 0, len(values))
	for _, value := range values {
		if ref := value.DocumentID; ref != "" {
			allowed, ok := visible[ref]
			if !ok {
				doc, found, err := point.PresenceDocument(ctx, ref)
				if err != nil {
					return nil, err
				}
				allowed = found && s.rosterDocumentVisible(r, data, doc)
				visible[ref] = allowed
			}
			if !allowed {
				continue
			}
		}
		filtered = append(filtered, value)
	}
	return filtered, point.Validate(ctx)
}

// sessionPresenceRoster filters one roster for the session. A stale answer
// means that it must be filtered again, a refusal ends the stream.
func (s *server) sessionPresenceRoster(r *http.Request, session *realtimeSession, event domain.RealtimeEvent) (domain.RealtimeEvent, bool, error) {
	access, err := s.resolveSyncAccess(r)
	if err != nil {
		return event, false, err
	}
	if access.WorkspaceID != session.workspaceID {
		return event, false, store.ErrAuthForbidden
	}
	data, query, err := access.RealtimePolicy()
	if err != nil {
		return event, false, err
	}
	projected, visible, err := s.projectPresenceRoster(r, event, data, query)
	if errors.Is(err, store.ErrResourceAccessChanged) {
		// Only a still-authorized session should retry the changed roster.
		if refusal := s.freshStreamCredentialError(r.Context()); refusal != nil {
			return event, false, refusal
		}
		return event, false, store.ErrEventAccessStale
	}
	if err != nil {
		return event, false, err
	}
	if err = s.issueReadCredentialValid(r.Context(), r); err != nil {
		return event, false, err
	}
	if err = access.Validate(r.Context()); err != nil {
		return event, false, err
	}
	return projected, visible, nil
}

// Keep the negotiated wire format for events outside the journal.
func (s *server) sessionEventFallback(r *http.Request, session *realtimeSession, event domain.RealtimeEvent) (domain.RealtimeEvent, bool, error) {
	if event.Type == "presence.updated" {
		// Any concurrent edit moves the revision this roster was checked
		// against. Filter it again from current access before giving up.
		for attempt := 1; ; attempt++ {
			projected, visible, err := s.sessionPresenceRoster(r, session, event)
			if !errors.Is(err, store.ErrEventAccessStale) || attempt == syncAccessAttempts || r.Context().Err() != nil {
				return projected, visible, err
			}
		}
	}
	sidechannel, _ := r.Context().Value(syncV2SidechannelKey{}).(bool)
	check := func() (store.EventSourceVersion, string, error) {
		// Personal events use the viewer's identity. Inbox rows also check
		// ownership in SQL and validate source access under point authorization.
		// Neither needs the installed workspace's content revisions.
		if personalRealtimeEvent(event.Type) {
			id, epoch, _, err := s.store.ReadMemberJournalStamp(r.Context(), workspaceKey(r), authUser(r).ID)
			if err == nil && (id == "" || id != session.workspaceID) {
				err = errStreamAccessRefused
			}
			// A matching policy may lag. A snapshot-only reconnect needs
			// the shared installer to supply a missing or replaced workspace.
			if err == nil && s.store.MustWorkspaceID(workspaceKey(r)) != id {
				s.startWorkspacePeerRefresh(workspaceKey(r))
				err = store.ErrEventAccessStale
			}
			return store.EventSourceVersion{WorkspaceID: id}, epoch, err
		}
		version, epoch, err := s.store.InstalledEventVersion(r.Context(), workspaceKey(r), session.workspaceID)
		if errors.Is(err, store.ErrEventAccessStale) {
			if stream, _ := r.Context().Value(syncV2StreamKey{}).(*syncV2Stream); sidechannel && stream != nil && stream.subscriber != nil {
				stream.subscriber.installing.Store(true)
				defer stream.subscriber.installing.Store(false)
			}
			load := s.startWorkspacePeerRefresh(workspaceKey(r))
			if sidechannel {
				// Keep this signal in the bounded batch through one shared install.
				sidechannel = false
				ctx, cancel := context.WithTimeout(r.Context(), workspaceFreshnessTimeout)
				defer cancel()
				if load.wait(ctx) == nil && s.freshStreamCredentialError(r.Context()) == nil {
					return s.store.InstalledEventVersion(r.Context(), workspaceKey(r), session.workspaceID)
				}
			}
		}
		return version, epoch, err
	}
	project := s.legacyPagedRealtimeEvent
	if _, summary := r.Context().Value(syncV2StreamKey{}).(*syncV2Stream); summary {
		project = s.pagedRealtimeEvent
	}
	// A concurrent write can move the revision during projection. Recheck
	// access and rebuild the event before returning anything to the stream.
	for attempt := 1; ; attempt++ {
		before, epoch, err := check()
		if err != nil {
			return event, false, err
		}
		projected, visible, err := project(r, event)
		if err != nil {
			return event, false, err
		}
		after, current, err := check()
		if err != nil {
			return event, false, err
		}
		if before == after && epoch == current {
			return projected, visible, nil
		}
		if attempt == syncAccessAttempts || r.Context().Err() != nil {
			return event, false, store.ErrEventAccessStale
		}
	}
}
