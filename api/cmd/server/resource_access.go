package main

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"flow/api/internal/domain"
	"flow/api/internal/store"
	"flow/api/internal/telemetry"
)

func recordAccessRoute(r *http.Request) (kind, ref string, ok bool) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return "", "", false
	}
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(parts) != 3 || parts[0] != "api" || parts[2] == "" || parts[1] != "projects" && parts[1] != "initiatives" {
		return "", "", false
	}
	return parts[1], parts[2], true
}

func projectDetailRequest(r *http.Request) bool {
	kind, _, ok := recordAccessRoute(r)
	return ok && kind == "projects"
}

func takeInstalledProjectRetry(r *http.Request) bool {
	retry, _ := r.Context().Value(installedReadKey{}).(*issueReadRetry)
	if retry == nil || retry.workspaceID == "" || retry.projectRetried {
		return false
	}
	retry.projectRetried = true
	return true
}

func (s *server) requestResourceRead(r *http.Request, workspace, userID string) *resourceReadHandoff {
	kind, ref, _ := recordAccessRoute(r)
	var key *domain.APIKey
	if credential, ok := r.Context().Value(apiKeyContextKey{}).(domain.APIKey); ok {
		key = &credential
	}
	if cached, ok := r.Context().Value(resourceReadHandoffKey{}).(*resourceReadHandoff); ok && !cached.released && cached.workspace == workspace && cached.userID == userID && cached.kind == kind && cached.ref == ref && cached.access.MatchesCredential(key) {
		return cached
	}
	result := &resourceReadHandoff{workspace: workspace, userID: userID, kind: kind, ref: ref, bounded: s.store.BoundedMetadataEnabled()}
	if result.bounded {
		if scope, ok := r.Context().Value(requestResourceReadsKey{}).(*requestResourceReads); ok && !scope.add(result) {
			result.err = store.ErrMetadataRecordQuery
			return result
		}
	}
	read, pinned := r.Context().Value(issueReadSnapshotKey{}).(*issueReadAttempt)
	point := s.pointRoute(r) && kind == "projects" && !strings.Contains(ref, "/")
	for attempt := 0; ; attempt++ {
		switch {
		case point:
			timing := telemetry.Begin(r.Context(), telemetry.ProjectDetailPointRead)
			result.owner, result.access, result.err = s.store.PreparePointProjectRead(r.Context(), workspace, userID, key, ref)
			timing.End()
		case kind == "projects":
			timing := telemetry.Begin(r.Context(), telemetry.ProjectDetailFallbackAccess)
			result.owner, result.access, result.err = s.store.PrepareProjectRead(r.Context(), workspace, userID, key, ref)
			timing.End()
		default:
			ctx := r.Context()
			if result.bounded {
				// Policy resolution can retain application metadata as well as the detail reader.
				ctx, result.closeOutputs = beginIndependentMetadataOutputReads(ctx)
			}
			result.access, result.err = s.store.ResolveAccess(ctx, workspace, userID, key)
			if result.err == nil && result.bounded {
				result.owner, result.err = s.store.BeginResourceRead(ctx, result.access, kind, ref)
			} else if result.err == nil {
				result.data, result.allowed, result.err = s.store.ResourceReadMetadata(ctx, result.access, kind, ref)
			}
		}
		if installed, _ := r.Context().Value(installedReadKey{}).(*issueReadRetry); installed != nil && !pinned && kind == "projects" &&
			result.err == nil && result.access.WorkspaceID != installed.workspaceID {
			result.err = store.ErrAuthForbidden
		}
		if pinned && kind == "projects" && result.err == nil && !result.owner.Allowed {
			live, err := read.End()
			result.err = errors.Join(err, s.validateResourceReadAccess(r.WithContext(context.WithValue(live, credentialInPolicyKey{}, true)), result.access))
		}
		if result.err == nil {
			result.released = false
			if result.owner != nil {
				result.data, result.allowed = result.owner.Data, result.owner.Allowed
				if !result.bounded {
					// The legacy projection owns its Go values without an admission lease.
					result.owner.Close()
					result.owner = nil
				}
			}
			break
		}
		result.release()
		if pinned || !errors.Is(result.err, store.ErrResourceAccessChanged) || attempt == 2 || kind == "projects" && !takeInstalledProjectRetry(r) {
			break
		}
		if err := s.validateResourceReadCredential(r); err != nil {
			result.data, result.allowed, result.err = domain.Bootstrap{}, false, err
			break
		}
	}
	handOffResourceRead(r, result)
	return result
}

func (s *server) serveResourceRead(w http.ResponseWriter, r *http.Request, kind string) bool {
	if s.authDisabled {
		return false
	}
	if _, _, ok := recordAccessRoute(r); !ok {
		return false
	}
	for attempt := 0; ; attempt++ {
		result := s.requestResourceRead(r, workspaceKey(r), authUser(r).ID)
		defer result.releaseUnscoped()
		if result.err != nil {
			if !writeAuthorizationReadFailure(w, r, result.err) {
				writeAPIError(w, http.StatusForbidden, apiErrorForbidden, "You don't have access to this workspace")
			}
			return true
		}
		read, pinned := r.Context().Value(issueReadSnapshotKey{}).(*issueReadAttempt)
		if pinned && kind == "initiatives" {
			if s.validateIssueRead(w, r, result.release) {
				if len(result.data.Initiatives) == 1 {
					writeJSON(w, http.StatusOK, result.data.Initiatives[0])
				} else {
					writePublicRecordNotFound(w, "initiative")
				}
			}
			return true
		}
		if pinned && kind == "projects" {
			// Return the connection before the live credential and epoch checks.
			// A retry must start with the request from before this snapshot.
			finish := telemetry.Begin(r.Context(), telemetry.ProjectDetailAccessCheck)
			live, err := read.End()
			read.Close()
			finish.End()
			if err != nil {
				issueRecordsErrorFor(w, r, err)
				return true
			}
			r = r.WithContext(live)
		}
		if err := s.validateResourceReadCredential(r); err != nil {
			issueRecordsErrorFor(w, r, err)
			return true
		}
		var timing telemetry.Timing
		if kind == "projects" {
			timing = telemetry.Begin(r.Context(), telemetry.ProjectDetailAccessCheck)
		}
		err := s.store.ValidateAccess(r.Context(), result.access)
		timing.End()
		if err != nil {
			// Direct handoff readers have no admitted credential to replay.
			_, authenticated := r.Context().Value(authenticatedCredentialKey{}).(authenticatedCredential)
			if kind == "projects" && !authenticated && errors.Is(err, store.ErrAuthForbidden) {
				err = store.ErrAuthForbidden
			}
			if attempt == 0 && errors.Is(err, store.ErrResourceAccessChanged) && (kind != "projects" || pinned || takeInstalledProjectRetry(r)) {
				result.release()
				if pinned && kind == "projects" {
					// Delivery spends the same retry as preparation.
					if !s.retryIssueRead(w, context.WithValue(r.Context(), authorizationRetryKey{}, nil), read) {
						issueRecordsErrorFor(w, r, err)
					}
					return true
				}
				if s.authorizeWorkspaceRequest(w, r, authUser(r)) {
					continue
				}
			} else {
				issueRecordsErrorFor(w, r, err)
			}
			return true
		}
		if kind == "initiatives" && !s.validateIssueRead(w, r, result.release) {
			return true
		}
		var item any
		if kind == "projects" && len(result.data.Projects) == 1 {
			item = result.data.Projects[0]
		}
		if kind == "initiatives" && len(result.data.Initiatives) == 1 {
			item = result.data.Initiatives[0]
		}
		if item == nil {
			writePublicRecordNotFound(w, strings.TrimSuffix(kind, "s"))
		} else if project, ok := item.(domain.Project); ok {
			defer telemetry.Begin(r.Context(), telemetry.ProjectDetailEncode).End()
			writeProjectDetail(w, project)
		} else {
			writeJSON(w, http.StatusOK, item)
		}
		return true
	}
}

func (s *server) validateResourceReadAccess(r *http.Request, access store.AccessContext) error {
	if err := s.validateResourceReadCredential(r); err != nil {
		return err
	}
	return s.store.ValidateAccess(r.Context(), access)
}

func (s *server) validateResourceReadCredential(r *http.Request) error {
	credential, authenticated := r.Context().Value(authenticatedCredentialKey{}).(authenticatedCredential)
	if !authenticated {
		return nil
	}
	kind := "session"
	if credential.apiKey != nil {
		kind = "bearer"
	}
	if r.Context().Value(credentialInPolicyKey{}) == nil {
		defer telemetry.Begin(r.Context(), telemetry.ResourceCredentialCheck).EndKind(kind)
	}
	if credential.apiKey != nil && s.store.BoundedMetadataEnabled() {
		ctx, release := beginIndependentMetadataOutputReads(r.Context())
		defer release()
		r = r.WithContext(ctx)
	}
	return s.validateReadCredential(r)
}

// Keep the source-resource decision through delivery, including when the
// compatibility authorization did not hand an AccessContext to the handler.
func (s *server) beginResourceSubview(w http.ResponseWriter, r *http.Request, kind, id string) (store.AccessContext, bool) {
	if access, ok := requestPointResourceAuthority(r, kind, id); ok {
		return access, true
	}
	if _, authenticated := r.Context().Value(authenticatedCredentialKey{}).(authenticatedCredential); !authenticated {
		return store.AccessContext{}, true
	}
	access, err := s.store.ResolveAccess(r.Context(), workspaceKey(r), authUser(r).ID, documentRecordCredential(r))
	if err == nil {
		var read *store.ResourceAuthorizationRead
		read, err = s.store.BeginResourceAuthorizationRead(r.Context(), access, kind, id)
		if err == nil {
			allowed := read.Allowed
			read.Close()
			if !allowed {
				err = store.ErrAuthForbidden
			}
		}
	}
	if err != nil {
		issueRecordsErrorFor(w, r, err)
	}
	return access, err == nil
}

func (s *server) finishResourceSubview(w http.ResponseWriter, r *http.Request, access store.AccessContext) bool {
	if access.WorkspaceID != "" {
		if err := s.validateResourceReadAccess(r, access); err != nil {
			issueRecordsErrorFor(w, r, err)
			return false
		}
	}
	return true
}
