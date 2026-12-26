package main

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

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
	if body.decode(r.Context()) != nil {
		if r.Method == http.MethodPost {
			prepareAuthorizationBody(r).afterAccess = true
		}
		return ""
	}
	if !documentSaveShape(body.input) {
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
	if !s.canUseDocumentPointSave(r) || !documentSaveShape(input) {
		return false
	}
	return s.authDisabled || writeAdmissionFrom(r.Context()) != nil || requestDocumentBody(r).editorIdentity != nil || s.recheckedDocumentSave(r, input)
}

// writeAdmissionFor has matched the route, decoded the body, and bound
// the cookie to this actor. Keep aliases, mixed edits and admission retries
// on the ordinary grant path.
func (s *server) browserTextSession(r *http.Request, a *writeAdmission) (domain.Bootstrap, bool) {
	if a == nil || a.rule != routeWriteModes["PATCH /api/documents/{id}"] || a.session == "" ||
		!utf8.ValidString(r.URL.Path) || permissionForRequest(r) != "" || s.store.RecordJournalCapture() != store.RecordJournalCaptureTriggers ||
		!s.apiRateLimits().exempt(apiRateSubject{Category: apiRateSession}) {
		return domain.Bootstrap{}, false
	}
	input := requestDocumentBody(r).input
	restart := writeRestartFrom(r)
	if !documentTextSave(input) || input.DocumentUpdateIDs != nil || restart != nil && restart.admitted != nil {
		return domain.Bootstrap{}, false
	}
	policy, check, ok := s.store.DocumentSaveSession(r.Context(), a.workspace, a.target, a.actor, a.session)
	a.epoch, a.sessionCheck = check.Epoch, check
	return policy, ok
}

// Keys are not admitted on a snapshot, and a server without Redis admits no
// write. A title or text save still needs only its document: PrepareEditorSave
// repeats the checks of the request.
func (s *server) recheckedDocumentSave(r *http.Request, input documentInput) bool {
	credential, _ := r.Context().Value(authenticatedCredentialKey{}).(authenticatedCredential)
	session := s.coordinator == nil && credential.sessionToken != "" && credential.apiKey == nil
	return r.Method == http.MethodPatch && (s.authDisabled || session || documentRecordCredential(r) != nil) &&
		documentSaveShape(input) && documentTextSave(input)
}

// The ordinary writer resolves previous slugs and checks edit and key
// permissions on its own input. Links and other changes still need the
// current-reference check before the limiter.
func installedDocumentTextSave(r *http.Request) bool {
	body := requestDocumentBody(r)
	return r.Method == http.MethodPatch && body != nil && body.installedSave && documentSaveShape(body.input) && documentTextSave(body.input)
}

// documentTextSave reports a save of nothing but the title or the text.
func documentTextSave(input documentInput) bool {
	return (input.Title != nil || input.Content != nil || input.ContentState != nil || input.ContentData != nil) &&
		input.ProjectIDs == nil && input.IssueID == nil && input.TeamIDs == nil && input.Archived == nil && input.Icon == nil && input.Color == nil
}

// checkDocumentSaveCredential runs after the writer's snapshot, which supplied
// the policy and its epoch. The writer then locks that epoch, so a later change
// of the sign-in rules, members, sessions or keys prepares the save again. Only
// the clock moves no epoch: the writer compares the session's end at commit.
func (s *server) checkDocumentSaveCredential(ctx context.Context, r *http.Request, policy domain.Bootstrap, token string) error {
	if key := documentRecordCredential(r); key != nil {
		user, current, workspace, err := s.apiKeyForRequest(r.WithContext(ctx))
		if err != nil {
			return err
		}
		if workspace != policy.Workspace.URLKey || user.ID != authUser(r).ID || current.ID != key.ID || current.Actor != key.Actor ||
			current.TeamRestriction != key.TeamRestriction || !slices.Equal(current.Scopes, key.Scopes) || !slices.Equal(current.TeamIDs, key.TeamIDs) {
			return store.ErrAuthForbidden
		}
		return nil
	}
	if err := s.store.EnforceSessionDuration(ctx, token, int(workspaceSessionDuration(policy.WorkspaceSettings)/(24*time.Hour))); err != nil {
		return err
	}
	failure := s.workspaceAuthenticationFailure(ctx, policy.Workspace.URLKey, policy, policy.ViewerRole, s.policyPrincipalFor(ctx, r), false)
	if failure == nil {
		return nil
	}
	if failure.cause != nil {
		return failure.cause
	}
	return store.ErrAuthForbidden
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
		return store.DocumentTeamOpen(data, strings.TrimSpace(id), data.Viewer.ID, data.ViewerRole)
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
	// The installed authorizer also knows project slugs and reverse
	// links. It decides visibility only. A write still requires exact IDs.
	body := requestDocumentBody(r)
	body.invalidProjectID = !validateResourceIDs(&data, "project", documentSaveProjects(input))
	if body.invalidProjectID {
		admitted.installed = true
		return false, nil
	}
	if err := s.checkDocumentDestinations(data, input); err != nil {
		return false, err
	}
	if len(data.Documents) == 1 {
		// Changes other than a title or a text also need the document to be
		// among those the caller can read.
		document := data.Documents[0]
		role := s.requestDocumentRole(r.Context(), data, document)
		if !documentTextSave(input) && (role == "none" || !store.DocumentVisible(data, document)) {
			return false, nil
		}
		admitted.documentID = strings.Clone(document.ID)
		admitted.documentReadOnly = !canEditDocument(role)
	}
	if restart := writeRestartFrom(r); restart != nil && restart.admitted != nil && restart.admitted.documentID != admitted.documentID {
		return false, nil
	}
	return true, nil
}

func (s *server) documentSQLRequest(r *http.Request, input documentInput, ref string, directory *memberDirectory) store.DocumentUpdateWriteRequest {
	credential, _ := r.Context().Value(authenticatedCredentialKey{}).(authenticatedCredential)
	request := store.DocumentUpdateWriteRequest{
		Ref: ref, EditorSave: true, EditorSessionToken: credential.sessionToken,
		InlineFallback: writeAdmissionFrom(r.Context()) == nil,
		InstalledCopy:  ref != "" && documentTextSave(input), CopyFollowed: s.copyFollowsPeers(),
		LocalViewer: s.authDisabled && workspaceKey(r) == "",
		ProjectIDs:  documentSaveProjects(input), ReadExistingIssue: input.ProjectIDs != nil && input.IssueID == nil,
	}
	if ref != "" {
		request.CheckEditorRole = func(data domain.Bootstrap, doc domain.Document) bool {
			return canEditDocument(s.requestDocumentRole(r.Context(), data, doc)) && !apiKeyDocumentOutsideScope(r, data, doc)
		}
	}
	owner := writeAdmissionFrom(r.Context())
	var editor *writeAdmission
	if body := requestDocumentBody(r); owner == nil && body != nil && body.editorIdentity != nil && body.editorIdentity.epoch != "" {
		editor = body.editorIdentity
		owner = editor
	}
	if owner != nil && directory != nil && !s.authDisabled {
		request.LoadEditorDirectory = func(ctx context.Context, id, epoch string) error {
			if id != owner.workspaceID {
				return store.ErrAuthForbidden
			}
			var hit bool
			if editor != nil {
				// A different epoch needs the SQL preparation, which closes
				// its reader before checking the credential again.
				if epoch != editor.epoch {
					return store.ErrBoundedMetadataCoverage
				}
				*directory, hit = cachedMemberDirectoryAt(s.memberDirectoryKey(id), epoch)
			}
			if !hit {
				*directory = s.memberDirectoryForWorkspace(ctx, id, true)
			}
			if !directory.loaded || directory.epoch != epoch {
				return store.ErrBoundedMetadataCoverage
			}
			directory.activeOnly = true
			return nil
		}
	}
	preloaded := request.LoadEditorDirectory != nil
	request.PrepareEditorSave = func(ctx context.Context, data domain.Bootstrap, copyEpoch string) error {
		if admitted := writeAdmissionFrom(ctx); admitted != nil {
			recordID := ""
			if len(data.Documents) != 0 {
				recordID = data.Documents[0].ID
			}
			if data.Workspace.ID != admitted.workspaceID || recordID != admitted.documentID {
				return store.ErrAuthForbidden
			}
		} else if !s.authDisabled {
			if body := requestDocumentBody(r); body != nil && body.editorIdentity != nil {
				if data.Workspace.ID != body.editorIdentity.workspaceID || data.Workspace.URLKey != workspaceKey(r) || data.Viewer.ID != credential.userID ||
					ref != r.PathValue("id") || len(data.Documents) != 0 && data.Documents[0].ID != ref {
					return store.ErrAuthForbidden
				}
			}
			if editor == nil || copyEpoch != editor.epoch {
				if err := s.checkDocumentSaveCredential(ctx, r, data, credential.sessionToken); err != nil {
					return err
				}
			} else if editor.session != credential.sessionToken || editor.actor != credential.userID {
				return store.ErrAuthForbidden
			} else if time.Now().After(editor.sessionCheck.DurationEnd) {
				// Confirm against live settings and let EnforceSessionDuration
				// end an expired session after releasing the reader.
				return store.ErrBoundedMetadataCoverage
			}
		}
		if err := s.checkDocumentDestinations(data, input); err != nil {
			return err
		}
		if !workspaceFeatureEnabled(data.WorkspaceSettings, "documents") {
			return store.ErrAuthForbidden
		}
		if directory != nil && copyEpoch != "" && !s.authDisabled {
			// Prepared from the installed copy, which does not vouch for members.
			if !preloaded {
				*directory = s.memberDirectoryForWorkspace(ctx, data.Workspace.ID, true)
			}
			if !directory.loaded || directory.epoch != copyEpoch {
				return store.ErrBoundedMetadataCoverage
			}
			directory.activeOnly = true
		} else if directory != nil {
			*directory = s.documentSaveDirectory(data)
		}
		return nil
	}
	return request
}
