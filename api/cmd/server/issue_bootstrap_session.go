package main

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// Only a browser GET reaching the registered paged bootstrap can
// release its policy snapshot and open an independent projection below.
func (s *server) sessionBootstrapUsesSQL(r *http.Request, workspace string) bool {
	if s.coordinator == nil || !s.ownedIssueBootstrap(r) || !s.store.RecordJournalReady() || workspace == "" ||
		r.Header.Get("X-Workspace-Key") != workspace || r.URL.RawQuery != "" ||
		r.Header.Get("X-Flow-Projection") != "" && !s.peerSnapshot(r, workspace) ||
		r.Header.Get("X-Flow-File-Urls-Expire-In") != "" ||
		r.Header.Get("Public-File-Urls-Expire-In") != "" || localStoreBrowserViewer(r) == "" {
		return false
	}
	if capability := r.Header.Get(localStoreHeader); capability != "" && capability != localStoreShadowCapability {
		return false
	}
	if _, run := agentRunFrom(r.Context()); run || !(&writeAdmission{rule: personalPointWrite}).bindCredential(r) {
		return false
	}
	if projection := r.Header.Values("X-Flow-Projection"); len(projection) > 0 && (len(projection) != 1 ||
		projection[0] != "project-list" && projection[0] != "issue-detail" || r.Header.Get(localStoreHeader) != "" || r.Header.Get(journalBarrierHeader) != "") {
		return false
	}
	if _, eligible := s.issueBootstrapBatchScope(r); !eligible {
		return false
	}
	mux, _ := r.Context().Value(coldAuthorizationMuxKey{}).(*http.ServeMux)
	if mux == nil {
		return false
	}
	_, pattern := mux.Handler(r)
	return pattern == "GET /api/issue-records/bootstrap" && s.store.HasWorkspace(workspace)
}

type sessionBootstrapKey struct{}

// Keep only the policy scalars needed to check this session again. Nothing
// from the preflight's team graph or read transaction crosses the batch wait.
type sessionBootstrap struct {
	workspace, workspaceID, principal, role, epoch string
	settings                                       domain.WorkspaceSettings
}

func sessionBootstrapFor(r *http.Request) *sessionBootstrap {
	session, _ := r.Context().Value(sessionBootstrapKey{}).(*sessionBootstrap)
	return session
}

func finishSessionBootstrapAuthorization(w http.ResponseWriter, r *http.Request, data domain.Bootstrap, role string) bool {
	read, ok := r.Context().Value(issueReadSnapshotKey{}).(*issueReadAttempt)
	if !ok || read == nil || read.IssueReadSnapshot == nil {
		writeIssueBootstrapReadError(w, store.ErrBoundedMetadataCoverage)
		return false
	}
	workspaceID, epoch := read.Authority()
	live, err := read.End()
	read.Close()
	if err != nil {
		writeIssueBootstrapReadError(w, err)
		return false
	}
	if workspaceID == "" || workspaceID != data.Workspace.ID || epoch == "" || data.Workspace.URLKey != workspaceKey(r) {
		writeIssueBootstrapReadError(w, store.ErrAuthForbidden)
		return false
	}
	settings := data.WorkspaceSettings
	session := &sessionBootstrap{
		workspace: workspaceKey(r), workspaceID: workspaceID, principal: authUser(r).ID, role: role, epoch: epoch,
		settings: domain.WorkspaceSettings{
			SessionDurationDays: settings.SessionDurationDays, RequireTwoFactor: settings.RequireTwoFactor,
			DisableAdminBypass: settings.DisableAdminBypass, EmailAuthEnabled: settings.EmailAuthEnabled,
			GoogleAuthEnabled: settings.GoogleAuthEnabled,
		},
	}
	*r = *r.WithContext(context.WithValue(live, sessionBootstrapKey{}, session))
	return true
}

// Both the producer and every batch recipient must still satisfy the session
// policy. Session revocation and MFA can change without a workspace epoch bump.
func (s *server) allowSessionBootstrapDelivery(w http.ResponseWriter, r *http.Request, workspaceID, epoch string) bool {
	session := sessionBootstrapFor(r)
	if session == nil {
		if installed, _ := r.Context().Value(installedReadKey{}).(*issueReadRetry); installed != nil && installed.workspaceID != "" && installed.workspaceID != workspaceID {
			w.Header().Del(changeCursorHeader)
			writeIssueBootstrapReadError(w, store.ErrAuthForbidden)
			return false
		}
		return true
	}
	credential, _ := r.Context().Value(authenticatedCredentialKey{}).(authenticatedCredential)
	cookie, err := r.Cookie(sessionCookieName)
	if err != nil || cookie.Value != credential.sessionToken || credential.userID != session.principal ||
		session.principal != localStoreBrowserViewer(r) || session.workspace != workspaceKey(r) ||
		workspaceID != session.workspaceID || epoch != session.epoch {
		writeIssueBootstrapReadError(w, store.ErrAuthForbidden)
		return false
	}
	// The duration was read before a possible batch wait. Never delete
	// the session on this path: the live policy may have been relaxed.
	created, err := s.store.SessionCreatedAt(r.Context(), credential.sessionToken)
	if errors.Is(err, sql.ErrNoRows) {
		writeIssueBootstrapReadError(w, store.ErrAuthForbidden)
		return false
	}
	if err != nil {
		writeIssueBootstrapReadError(w, err)
		return false
	}
	if !time.Now().Before(created.Add(workspaceSessionDuration(session.settings))) {
		// Reauthorize against current settings before expiring the cookie.
		if !deferAuthorizationRetry(r, store.ErrAccessChanged) {
			writeIssueBootstrapReadError(w, store.ErrAccessChanged)
		}
		return false
	}
	if !s.authorizeAuthenticationPolicy(w, r, domain.Bootstrap{WorkspaceSettings: session.settings}, session.role) {
		return false
	}
	if err := s.validateReadCredential(r); err != nil {
		writeIssueBootstrapReadError(w, err)
		return false
	}
	current, err := s.store.AuthzEpoch(r.Context(), workspaceID)
	if err == nil && current != epoch && s.store.SessionPolicyEpoch(r.Context(), workspaceID, epoch) == "" {
		err = store.ErrAccessChanged
	}
	if err != nil {
		if !deferAuthorizationRetry(r, err) {
			writeIssueBootstrapReadError(w, err)
		}
		return false
	}
	return true
}
