package main

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func (s *server) familyEditor(r *http.Request) func(domain.Bootstrap, domain.Issue) bool {
	teams, limited := requestKeyTeams(r)
	return func(data domain.Bootstrap, issue domain.Issue) bool {
		return s.authDisabled || (!limited || slices.Contains(teams, issue.Team.ID)) &&
			(store.TeamContentVisible(data, issue.Team.ID, data.Viewer.ID, data.ViewerRole) || issueGrantedRole(data, issue) != "") &&
			issuePermissionRank(issueRole(s, data, issue)) >= issuePermissionRank("editor")
	}
}

func (s *server) deleteIssue(w http.ResponseWriter, r *http.Request) {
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
	batch, _ := ctx.Value(issueBatchKey{}).(*batchDeleteResult)
	var receipts map[string]map[string]any
	payload := map[string]any{"id": id}
	ctx, postCommit := store.WithPostCommitPlan(ctx, "issue.deleted")
	mutate := func(data *domain.Bootstrap, descendants []string) error {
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
		children := map[string][]string{}
		if !keep {
			if !bounded || !records {
				descendants = issueDescendants(data, id, s.familyEditor(r))
			}
			for _, issue := range data.Issues {
				if issue.ParentID != nil {
					children[*issue.ParentID] = append(children[*issue.ParentID], issue.ID)
				}
			}
		}
		// Each retry captures the audience and cleanup from its own preimage.
		trashed, documentIDs = nil, nil
		if batch != nil {
			receipts = batch.issueReceipts(*data, id, descendants)
		}
		delete(payload, "issueIds")
		delete(payload, "issueAccess")
		access := deletedIssueAccessEntries(data, append([]string{id}, descendants...))
		for index := len(descendants) - 1; index >= 0; index-- {
			documentID, err := trashIssue(data, descendants[index], id, children[descendants[index]])
			if err != nil {
				return err
			}
			trashed, documentIDs = append(trashed, descendants[index]), append(documentIDs, documentID)
		}
		documentID, err := trashIssue(data, id, "", children[id])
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
		err = s.writeIssueFamily(r.WithContext(ctx), func(ctx context.Context, editors issueEditors) error {
			// Bind the session at the same attempt as the editors.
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
					var err error
					ctx, err = s.store.WithIssueDeleteSession(ctx, workspace, read.Data.Workspace.ID, credential.sessionToken, selection, allowedAuthenticationMethodPolicy)
					if err != nil {
						return err
					}
				}
			}
			return s.store.DeleteIssueScoped(ctx, workspace, selection, payload, editors.familyEdit(s), mutate)
		})
	} else {
		if records && !keep {
			// The scoped writer loads the whole sub-issue family, not only
			// the direct children, so nested sub-issues are trashed too.
			ctx = store.WithIssueDeleteFamily(ctx)
		}
		err = s.writeIssueFamily(r.WithContext(ctx), func(ctx context.Context, _ issueEditors) error {
			return s.store.MutateWorkspace(ctx, workspace, "issue.deleted", id, payload, func(data *domain.Bootstrap) error { return mutate(data, nil) })
		})
	}
	if errors.Is(err, store.ErrAuthForbidden) && errors.Is(err, store.ErrResourceAccessChanged) {
		writeError(w, http.StatusForbidden, "This resource is outside your teams")
		return
	}
	if err != nil {
		respondMutation(w, err, http.StatusOK, nil)
		return
	}
	if batch != nil {
		maps.Copy(batch.confirmed, receipts)
	}
	w.WriteHeader(http.StatusNoContent)
}

func issueDeleteNotificationKey(notification domain.Notification) string {
	if notification.IssueID == "" {
		return notification.SourceID
	}
	return notification.IssueID
}
