package main

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func (s *server) deleteIssue(w http.ResponseWriter, r *http.Request) {
	if !s.bindIssueLifecycle(w, r, "issue.deleted") {
		return
	}
	ctx := r.Context()
	id := r.PathValue("id")
	workspace := workspaceKey(r)
	bounded := s.store.BoundedMetadataEnabled()
	if workspace == "" {
		if bounded {
			metadata, _ := s.store.WorkspaceSettingsMetadata("")
			workspace = metadata.Workspace.URLKey
		} else {
			workspace = s.store.Bootstrap().Workspace.URLKey
		}
	}
	keep := r.URL.Query().Get("subIssues") == "keep"
	records := store.UsesIssueRecordMutations(ctx)
	var trashed, documentIDs []string
	payload := map[string]any{"id": id}
	ctx, postCommit := store.WithPostCommitPlan(ctx, "issue.deleted")
	mutate := func(data *domain.Bootstrap) error {
		postCommit.Reset()
		if issueIndexByID(data, id) < 0 {
			return errNotFound
		}
		if records {
			// The legacy scoped writer gathers its rows from a map.
			slices.SortFunc(data.Issues, func(a, b domain.Issue) int { return strings.Compare(a.ID, b.ID) })
			slices.SortStableFunc(data.Notifications, func(a, b domain.Notification) int {
				return strings.Compare(issueDeleteNotificationKey(a), issueDeleteNotificationKey(b))
			})
		}
		// Trash sub-issues deepest first. Keep detaches direct children.
		var descendants, children []string
		if !keep {
			descendants = issueDescendants(data, id)
			for _, issue := range data.Issues {
				if issue.ParentID != nil && *issue.ParentID == id {
					children = append(children, issue.ID)
				}
			}
		}
		// Each retry captures the audience and cleanup from its own preimage.
		trashed, documentIDs = nil, nil
		delete(payload, "issueIds")
		delete(payload, "issueAccess")
		access := deletedIssueAccessEntries(data, append([]string{id}, descendants...))
		for index := len(descendants) - 1; index >= 0; index-- {
			documentID, err := trashIssue(data, descendants[index], id, nil)
			if err != nil {
				return err
			}
			trashed, documentIDs = append(trashed, descendants[index]), append(documentIDs, documentID)
		}
		documentID, err := trashIssue(data, id, "", children)
		if err != nil {
			return err
		}
		trashed, documentIDs = append(trashed, id), append(documentIDs, documentID)
		payload["issueIds"] = slices.Clone(trashed)
		payload["issueAccess"] = access
		// A later restore may reopen the same collaboration generation.
		postCommit.Add(store.PostCommitJob{Kind: store.PostCommitDiscard, Workspace: workspace, IDs: documentIDs, Before: time.Now().UTC()})
		stageSuggestionPrune(postCommit, workspace, "issue", trashed)
		return nil
	}
	var err error
	// boundedLegacyIssueWrites sends both production routes through the
	// record alias before request authorization and dispatch.
	if bounded && records {
		selection := store.IssueDeleteSelection{ID: id, KeepChildren: keep}
		if !s.authDisabled {
			selection.Principal = authUser(r).ID
			if key, ok := ctx.Value(apiKeyContextKey{}).(domain.APIKey); ok {
				selection.Key = &key
			}
		}
		// Only the ordinary session behind this request can use the
		// retained authorization. Keep all other principals on their
		// existing paths, including credentials supplied alongside cookies.
		read, _ := ctx.Value(boundedIssueWriteAuthorizationContext{}).(*store.IssueWriteAuthorizationRead)
		if !s.authDisabled && !keep && selection.Key == nil && read != nil && read.Data.Workspace.ID != "" && read.Data.Workspace.URLKey == workspace {
			user := authUser(r)
			credential, _ := ctx.Value(authenticatedCredentialKey{}).(authenticatedCredential)
			cookie, cookieErr := r.Cookie(sessionCookieName)
			_, chat := chatIdentityFromRequest(r)
			if !chat && r.Header.Get("Authorization") == "" && cookieErr == nil &&
				credential.apiKey == nil && credential.userID == user.ID && user.Active && !user.App && user.Via == nil && user.OAuthClientID == "" &&
				credential.sessionToken != "" && credential.sessionToken == cookie.Value {
				if !bindLifecycleSession(w, r, read.Data.Workspace.ID) {
					return
				}
				ctx, err = s.store.WithIssueDeleteSession(ctx, workspace, read.Data.Workspace.ID, credential.sessionToken, selection, allowedAuthenticationMethodPolicy)
				if err != nil {
					issueRequestAccessError(w, r, err)
					return
				}
			}
		}
		err = s.store.DeleteIssueScoped(ctx, workspace, selection, payload, func(data domain.Bootstrap, issue domain.Issue) bool {
			return issuePermissionRank(issueRole(s, data, issue)) >= issuePermissionRank("editor")
		}, mutate)
	} else {
		if records && !keep {
			// The scoped writer loads the whole sub-issue family, not only
			// the direct children, so nested sub-issues are trashed too.
			ctx = store.WithIssueDeleteFamily(ctx)
		}
		err = s.store.MutateWorkspace(ctx, workspace, "issue.deleted", id, payload, mutate)
	}
	if errors.Is(err, store.ErrAuthForbidden) && errors.Is(err, store.ErrResourceAccessChanged) {
		s.recheckIssueDelete(w, r, workspace)
		return
	}
	if s.restartIssueLifecycle(w, r, err) {
		return
	}
	if err != nil {
		respondMutation(w, err, http.StatusOK, nil)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// A changed policy can invalidate a previously granted delete. Decide
// only the response on a fresh snapshot. Never run the mutation again.
func (s *server) recheckIssueDelete(w http.ResponseWriter, r *http.Request, workspace string) {
	snapshot, err := s.store.BeginIssueReadSnapshot(r.Context(), workspace)
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusNotFound, "workspace not found")
		return
	}
	if err != nil {
		writeProjectionBusy(w, busyDeadlineRetryAfter)
		return
	}
	defer snapshot.Close()
	ctx := context.WithValue(snapshot.Context(), issueRequestAccessKey{}, nil)
	ctx = context.WithValue(ctx, lifecycleRequestKey{}, &lifecycleRequest{event: "issue.deleted"})
	admission := &writeAdmission{workspace: workspace, actor: authUser(r).ID}
	admission.workspaceID, _ = snapshot.Authority()
	if key, ok := r.Context().Value(apiKeyContextKey{}).(domain.APIKey); ok {
		admission.key = &key
	}
	allowed, err := grantIssueLifecycle(s, r.WithContext(ctx), admission)
	live, endErr := snapshot.End()
	if endErr == nil && err == nil {
		err = s.validateReadCredential(r.WithContext(live))
		if err == nil {
			err = snapshot.Validate()
		}
	}
	if endErr == nil && !errors.Is(err, store.ErrAccessChanged) && (authorizationDenied(err) || err == nil && !allowed) {
		writeError(w, http.StatusForbidden, "This resource is outside your teams")
		return
	}
	writeProjectionBusy(w, busyDeadlineRetryAfter)
}

func issueDeleteNotificationKey(notification domain.Notification) string {
	if notification.IssueID == "" {
		return notification.SourceID
	}
	return notification.IssueID
}
