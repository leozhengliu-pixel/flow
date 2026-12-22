package main

import (
	"context"
	"net/http"
	"slices"
	"strings"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// Browser saves have a recheckable session. Delegated callers, explicit
// issue links, template expansion, subscriptions and favorites retain their
// existing resource-specific authorizers and writers.
func documentSaveTarget(s *server, r *http.Request) string {
	if !s.canUseDocumentPointSave(r) {
		return ""
	}
	body := requestDocumentBody(r)
	if body.decode(r.Context()) != nil || !documentSaveShape(body.input) {
		return ""
	}
	if r.Method == http.MethodPost {
		return "create"
	}
	parts, ok := scaleEscapedRouteParts(r, "/api/documents/{id}")
	if !ok || len(parts) != 3 {
		return ""
	}
	return parts[2]
}

func documentSaveShape(input documentInput) bool {
	return input.TemplateID == nil && input.SubscriberIDs == nil && input.Favorite == nil &&
		input.SnapshotDelta == nil && (input.IssueID == nil || strings.TrimSpace(*input.IssueID) == "")
}

func (s *server) documentSQLWrite(r *http.Request, input documentInput) bool {
	return s.canUseDocumentPointSave(r) && documentSaveShape(input) && (s.authDisabled || writeAdmissionFrom(r.Context()) != nil)
}

func documentSaveProjects(input documentInput) []string {
	if input.ProjectIDs == nil {
		return nil
	}
	return normalizedStrings(*input.ProjectIDs)
}

func (s *server) checkDocumentDestinations(data domain.Bootstrap, input documentInput) error {
	if s.authDisabled {
		return nil
	}
	allowed := func(id string) bool {
		return store.TeamContentVisible(data, strings.TrimSpace(id), data.Viewer.ID, data.ViewerRole)
	}
	if input.TeamIDs != nil {
		for _, id := range *input.TeamIDs {
			if !allowed(id) {
				return store.ErrAuthForbidden
			}
		}
	}
	for _, id := range documentSaveProjects(input) {
		i := slices.IndexFunc(data.Projects, func(p domain.Project) bool { return p.ID == id })
		if i < 0 || len(data.Projects[i].TeamIDs) > 0 && !slices.ContainsFunc(data.Projects[i].TeamIDs, allowed) {
			return store.ErrAuthForbidden
		}
	}
	return nil
}

func documentSaveGrant(s *server, r *http.Request, admitted *writeAdmission) (bool, error) {
	read := r.Context().Value(issueReadSnapshotKey{}).(*issueReadAttempt)
	input := requestDocumentBody(r).input
	ref := ""
	if r.Method == http.MethodPatch {
		ref = admitted.target
	}
	data, err := read.DocumentSaveAccess(admitted.workspace, admitted.actor, ref, documentSaveProjects(input))
	if err != nil || data.Workspace.ID != admitted.workspaceID {
		return false, err
	}
	if err := s.checkDocumentDestinations(data, input); err != nil {
		return false, err
	}
	if len(data.Documents) == 1 {
		if !canEditDocument(documentRole(s, data, data.Documents[0])) {
			return false, nil
		}
		admitted.documentID = strings.Clone(data.Documents[0].ID)
	}
	if restart, _ := r.Context().Value(writeRestartKey{}).(*writeRestart); restart != nil && restart.admitted != nil && restart.admitted.documentID != admitted.documentID {
		return false, nil
	}
	return true, nil
}

func (s *server) documentSQLRequest(r *http.Request, input documentInput, ref string, directory *memberDirectory) store.DocumentUpdateWriteRequest {
	credential, _ := r.Context().Value(authenticatedCredentialKey{}).(authenticatedCredential)
	request := store.DocumentUpdateWriteRequest{Ref: ref, EditorSave: true, EditorSessionToken: credential.sessionToken,
		ProjectIDs: documentSaveProjects(input), ReadExistingIssue: input.ProjectIDs != nil && input.IssueID == nil}
	admitted := writeAdmissionFrom(r.Context())
	create := r.Method == http.MethodPost
	plain := input.ProjectIDs == nil && input.IssueID == nil && input.Archived == nil && input.Icon == nil && input.Color == nil &&
		(create || input.TeamIDs == nil && (input.Title != nil || documentBodyFields(input)))
	if plain && s.coordinator == nil && !s.authDisabled && admitted != nil && admitted.key == nil &&
		admitted.session != "" && credential.sessionToken == admitted.session {
		permission, restricted := permissionForRequest(r), guestRestrictedPath(r.URL.Path)
		request.RecheckEditorSave = func(ctx context.Context, data domain.Bootstrap) error {
			role := data.ViewerRole
			if data.Workspace.ID != admitted.workspaceID || data.Viewer.ID != admitted.actor ||
				!data.Viewer.Active || data.Viewer.Deleted || data.Viewer.App ||
				role == "guest" && restricted || permission != "" && !workspacePermissionAllows(data.WorkspaceSettings, permission, role) ||
				!workspaceFeatureEnabled(data.WorkspaceSettings, "documents") {
				return store.ErrAuthForbidden
			}
			auth, err := s.store.SessionAuthentication(ctx, admitted.session)
			if err != nil {
				return err
			}
			principal := policyPrincipal{auth: auth, found: true}
			if failure := s.workspaceAuthenticationFailure(ctx, admitted.workspace, data, role, principal, false); failure != nil {
				if failure.cause != nil {
					return failure.cause
				}
				return store.ErrAuthForbidden
			}
			if !create && (len(data.Documents) != 1 || data.Documents[0].ID != admitted.documentID ||
				!canEditDocument(documentRole(s, data, data.Documents[0]))) {
				return store.ErrAuthForbidden
			}
			return s.checkDocumentDestinations(data, input)
		}
	}
	request.PrepareEditorSave = func(ctx context.Context, data domain.Bootstrap) error {
		if admitted := writeAdmissionFrom(ctx); admitted != nil {
			recordID := ""
			if len(data.Documents) != 0 {
				recordID = data.Documents[0].ID
			}
			if data.Workspace.ID != admitted.workspaceID || recordID != admitted.documentID {
				return store.ErrAuthForbidden
			}
		}
		if err := s.checkDocumentDestinations(data, input); err != nil {
			return err
		}
		if !workspaceFeatureEnabled(data.WorkspaceSettings, "documents") {
			return store.ErrAuthForbidden
		}
		if directory != nil {
			*directory = s.documentSaveDirectory(data)
		}
		return nil
	}
	return request
}
