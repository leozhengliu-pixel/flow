package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"strings"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func recordAccessMode() string {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("FLOW_RECORD_ACCESS"))) {
	case "shadow":
		return "shadow"
	case "off", "0", "false":
		return "off"
	default:
		return "on"
	}
}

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
	for attempt := 0; attempt < 3; attempt++ {
		if result.bounded {
			result.release()
		}
		point := s.pointRoute(r) && kind == "projects" && recordAccessMode() == "on" && !strings.Contains(ref, "/") && (attempt == 0 || key != nil)
		if point {
			result.owner, result.access, result.err = s.store.BeginPointProjectRead(r.Context(), workspace, userID, key, ref)
		}
		if !point || errors.Is(result.err, store.ErrPointAuthorizationSource) {
			result.access, result.err = s.store.ResolveAccess(r.Context(), workspace, userID, key)
			if result.err == nil && result.bounded {
				result.owner, result.err = s.store.BeginResourceRead(r.Context(), result.access, kind, ref)
			} else if result.err == nil {
				result.data, result.allowed, result.err = s.store.ResourceReadMetadata(r.Context(), result.access, kind, ref)
			}
		}
		if result.err == nil && result.owner != nil {
			result.released = false
			result.data, result.allowed = result.owner.Data, result.owner.Allowed
		}
		if !errors.Is(result.err, store.ErrResourceAccessChanged) || attempt == 2 {
			break
		}
		if key != nil {
			user, current, currentWorkspace, err := s.authenticateAPIKey(r)
			if err != nil {
				result.data, result.allowed, result.err = domain.Bootstrap{}, false, err
				break
			}
			if current == nil || user.ID != userID || currentWorkspace != workspace || !apiKeyAllowsRequest(r, *current) {
				result.data, result.allowed, result.err = domain.Bootstrap{}, false, store.ErrAuthForbidden
				break
			}
			key = current
			*r = *r.WithContext(context.WithValue(r.Context(), apiKeyContextKey{}, *current))
		}
	}
	handOffResourceRead(r, result)
	return result
}

func logRecordAccessDifference(r *http.Request, stage string) {
	// Do not log bodies, identifiers, actors, scopes or credential material.
	kind, _, _ := recordAccessRoute(r)
	slog.Warn("record access shadow difference", "kind", kind, "stage", stage)
}

func (s *server) shadowResourceAuthorization(r *http.Request, workspace, userID string, allowed bool) bool {
	result := s.requestResourceRead(r, workspace, userID)
	defer result.releaseUnscoped()
	if result.err != nil || result.allowed != allowed {
		logRecordAccessDifference(r, "authorization")
	}
	return allowed
}

// The legacy handler remains the shadow oracle, including wire null/empty
// distinctions. Auth-disabled fixtures retain their existing unfiltered path.
func (s *server) serveResourceRead(w http.ResponseWriter, r *http.Request, kind string) bool {
	if s.authDisabled || recordAccessMode() == "off" {
		return false
	}
	if _, _, ok := recordAccessRoute(r); !ok {
		return false
	}
	result := s.requestResourceRead(r, workspaceKey(r), authUser(r).ID)
	defer result.releaseUnscoped()
	if recordAccessMode() == "shadow" {
		return false
	}
	if result.err != nil {
		if !writeAuthorizationReadFailure(w, r, result.err) {
			writeAPIError(w, http.StatusForbidden, apiErrorForbidden, "You don't have access to this workspace")
		}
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
		writeProjectDetail(w, project)
	} else {
		writeJSON(w, http.StatusOK, item)
	}
	return true
}

func (s *server) shadowResourceRecord(r *http.Request, kind string, item any) {
	if s.authDisabled || recordAccessMode() != "shadow" {
		return
	}
	if _, _, ok := recordAccessRoute(r); !ok {
		return
	}
	result := s.requestResourceRead(r, workspaceKey(r), authUser(r).ID)
	defer result.releaseUnscoped()
	var candidate any
	if kind == "projects" && len(result.data.Projects) == 1 {
		candidate = result.data.Projects[0]
	}
	if kind == "initiatives" && len(result.data.Initiatives) == 1 {
		candidate = result.data.Initiatives[0]
	}
	// JSON omits Go-only fields, sorts map keys and preserves null/empty.
	legacy, legacyErr := json.Marshal(item)
	current, currentErr := json.Marshal(candidate)
	if result.err != nil || legacyErr != nil || currentErr != nil || !bytes.Equal(legacy, current) {
		logRecordAccessDifference(r, "record")
	}
}
