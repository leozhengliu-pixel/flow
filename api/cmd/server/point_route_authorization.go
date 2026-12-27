package main

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"

	"flow/api/internal/store"
)

type legacyPointRouteKey struct{} // differential tests exercise the previous route

func (s *server) pointRoute(r *http.Request) bool {
	return s.store.BoundedMetadataEnabled() && r.Context().Value(legacyPointRouteKey{}) == nil
}

func pointWorkspaceQuery(r *http.Request) bool {
	query, err := url.ParseQuery(r.URL.RawQuery)
	if r.URL.Path == "/api/realtime/presence" && len(query["issues"]) == 1 && query.Get("issues") == "paged" && len(query["workspace"]) <= 1 {
		query.Del("issues")
	}
	return err == nil && (len(query) == 0 || len(query) == 1 && query.Has("workspace"))
}

func (s *server) beginPointAuthorization(r *http.Request, collections ...string) (*store.PointAuthorization, error) {
	userID := authUser(r).ID
	if s.authDisabled {
		userID = ""
	} else if userID == "" {
		return nil, store.ErrAuthForbidden
	}
	return s.store.BeginPointAuthorization(r.Context(), workspaceKey(r), userID, documentRecordCredential(r), collections...)
}

func (s *server) validatePointAuthorization(r *http.Request, point *store.PointAuthorization) error {
	if err := s.validateReadCredential(r); err != nil {
		return err
	}
	return point.Validate(r.Context())
}

type projectPointReadKey struct{}

type projectPointRead struct {
	authority *store.PointAuthorization
}

func projectPointReadFor(r *http.Request) *projectPointRead {
	read, _ := r.Context().Value(projectPointReadKey{}).(*projectPointRead)
	return read
}

func (s *server) projectPointAuthorization(r *http.Request, workspace, userID string) (allowed, handled bool) {
	_, pinned := r.Context().Value(issueReadSnapshotKey{}).(*issueReadAttempt)
	if !s.pointRoute(r) || s.authDisabled || workspace != workspaceKey(r) || userID != authUser(r).ID {
		return false, false
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false, false
	}
	for _, tail := range []string{"/updates", "/history"} {
		parts, ok := scaleEscapedRouteParts(r, "/api/projects/{id}"+tail)
		if !ok || len(parts) != 4 || strings.Contains(parts[2], "/") {
			continue
		}
		if r.Context().Value(requestResourceReadsKey{}) == nil {
			return false, pinned
		}
		point, allowed, err := s.store.BeginProjectRouteAuthorization(r.Context(), workspace, userID, documentRecordCredential(r), parts[2], tail == "/updates")
		if !pinned && errors.Is(err, store.ErrPointAuthorizationSource) {
			return false, false
		}
		if err != nil {
			noteAuthorizationError(r, err)
			return false, true
		}
		read := &projectPointRead{authority: point}
		if !pinned {
			err = point.Validate(r.Context())
		}
		if err == nil && allowed {
			if registerRequestReadClose(r.Context(), point.Close) {
				*r = *r.WithContext(context.WithValue(r.Context(), projectPointReadKey{}, read))
				return true, true
			}
			err = store.ErrBoundedMetadataCoverage
		}
		point.Close()
		noteAuthorizationError(r, err)
		return false, true
	}
	return false, false
}
