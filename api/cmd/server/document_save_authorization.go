package main

import (
	"context"
	"net/http"
	"slices"
	"strings"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

type documentSaveAdmissionKey struct{}

type documentSaveAdmission struct {
	workspaceID string
	recordID    string
}

// Browser saves have a recheckable session. Delegated callers, explicit
// issue links, template expansion, subscriptions and favorites retain their
// existing resource-specific authorizers and writers.
func (s *server) documentSQLWrite(r *http.Request, input documentInput) bool {
	if !s.canUseDocumentPointSave(r) || input.TemplateID != nil || input.SubscriberIDs != nil ||
		input.Favorite != nil || input.SnapshotDelta != nil || input.IssueID != nil && strings.TrimSpace(*input.IssueID) != "" {
		return false
	}
	if s.authDisabled {
		return true
	}
	credential, ok := r.Context().Value(authenticatedCredentialKey{}).(authenticatedCredential)
	return ok && credential.apiKey == nil && credential.sessionToken != "" && credential.userID == authUser(r).ID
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

func (s *server) authorizeDocumentSQL(w http.ResponseWriter, r *http.Request, workspace, workspaceID string) bool {
	read := r.Context().Value(issueReadSnapshotKey{}).(*issueReadAttempt)
	input := requestDocumentBody(r).input
	ref := ""
	if r.Method == http.MethodPatch {
		parts, ok := scaleEscapedRouteParts(r, "/api/documents/{id}")
		if !ok || len(parts) != 3 || parts[2] == "" {
			read.Close()
			writeError(w, http.StatusNotFound, "Document not found")
			return false
		}
		ref = parts[2]
	}
	data, err := read.DocumentSaveAccess(workspace, authUser(r).ID, ref, documentSaveProjects(input))
	if err == nil {
		err = s.checkDocumentDestinations(data, input)
	}
	admission := documentSaveAdmission{workspaceID: strings.Clone(workspaceID)}
	if err == nil && ref != "" && len(data.Documents) == 1 {
		if !canEditDocument(documentRole(s, data, data.Documents[0])) {
			err = store.ErrAuthForbidden
		}
		admission.recordID = strings.Clone(data.Documents[0].ID)
	}
	live, endErr := read.End()
	*r = *r.WithContext(live)
	if err == nil {
		err = endErr
	}
	if err == nil {
		err = s.validateReadCredential(r)
	}
	if err == nil {
		err = read.Validate()
	}
	read.Close()
	if err != nil || data.Workspace.ID != workspaceID {
		if !writeAuthorizationReadFailure(w, r, err) {
			writeError(w, http.StatusForbidden, "This resource is outside your teams")
		}
		return false
	}
	*r = *r.WithContext(context.WithValue(live, documentSaveAdmissionKey{}, admission))
	return true
}

func (s *server) documentSQLRequest(r *http.Request, input documentInput, ref string, directory *memberDirectory) store.DocumentUpdateWriteRequest {
	credential, _ := r.Context().Value(authenticatedCredentialKey{}).(authenticatedCredential)
	request := store.DocumentUpdateWriteRequest{Ref: ref, EditorSave: true, EditorSessionToken: credential.sessionToken,
		ProjectIDs: documentSaveProjects(input), ReadExistingIssue: input.ProjectIDs != nil && input.IssueID == nil}
	request.PrepareEditorSave = func(ctx context.Context, data domain.Bootstrap) error {
		if admitted, ok := ctx.Value(documentSaveAdmissionKey{}).(documentSaveAdmission); ok {
			recordID := ""
			if len(data.Documents) != 0 {
				recordID = data.Documents[0].ID
			}
			if data.Workspace.ID != admitted.workspaceID || recordID != admitted.recordID {
				return store.ErrAuthForbidden
			}
		}
		if err := s.checkDocumentDestinations(data, input); err != nil {
			return err
		}
		attempt := r.WithContext(ctx)
		if err := s.checkDocumentSavePolicy(attempt, data, nil); err != nil {
			return err
		}
		if directory != nil {
			*directory = s.memberDirectoryForWorkspace(ctx, data.Workspace.ID, true)
		}
		return nil
	}
	return request
}
