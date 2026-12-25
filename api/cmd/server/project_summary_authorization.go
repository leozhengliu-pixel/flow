package main

import (
	"net/http"
	"reflect"
	"strings"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// Only a session editing the summary has a writer that rechecks all grants
// against SQL. Mixed edits and other credentials still require installed state.
func projectSummaryTarget(s *server, r *http.Request) string {
	if r.Header.Get("X-Workspace-Key") != workspaceKey(r) || r.URL.RawQuery != "" || connectionRequested(r) || !s.store.SmallRecordWritesEnabled() {
		return ""
	}
	parts, ok := scaleEscapedRouteParts(r, "/api/projects/{id}")
	if !ok || len(parts) != 3 || r.URL.Path != "/api/projects/"+parts[2] || strings.TrimSpace(parts[2]) != parts[2] {
		return ""
	}
	var input domain.ProjectMutationInput
	if !peekRequestJSON(r, &input) {
		prepareAuthorizationBody(r).afterAccess = true
		return ""
	}
	if input.Summary == nil || len(*input.Summary) > store.MetadataRecordPageMaxBytes || strings.ContainsRune(*input.Summary, 0) ||
		!reflect.DeepEqual(input, domain.ProjectMutationInput{Summary: input.Summary}) {
		return ""
	}
	if _, simple := boundedProjectEditScope(parts[2], input); !simple {
		return ""
	}
	return parts[2]
}

func projectSummaryGrant(s *server, r *http.Request, admitted *writeAdmission) (bool, error) {
	point, allowed, err := s.store.BeginProjectRouteAuthorization(r.Context(), admitted.workspace, admitted.actor, admitted.key, admitted.target, false)
	if point == nil {
		return false, err
	}
	defer point.Close()
	if err != nil || !allowed || point.Workspace.ID != admitted.workspaceID {
		return false, err
	}
	admitted.projectAccess, err = s.store.ResolveAccess(r.Context(), admitted.workspace, admitted.actor, admitted.key)
	return err == nil, err
}
