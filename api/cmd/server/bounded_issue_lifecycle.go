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

type issueDeleteInput struct {
	IssueIDs         []string             `json:"issueIds"`
	ExpectedVersions domain.IssueVersions `json:"expectedVersions,omitempty"`
	KeepSubIssues    bool                 `json:"keepSubIssues,omitempty"`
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
	var input issueDeleteInput
	if r.Method == http.MethodPost {
		valid := peekStrictRequestJSON(r, &input)
		ids, versions := uniqueStrings(input.IssueIDs), input.ExpectedVersions
		if !valid || !records || len(ids) == 0 || slices.Contains(input.IssueIDs, "") ||
			versions != nil && (len(versions) != len(ids) || slices.ContainsFunc(ids, func(id string) bool { return versions[id] < 1 })) {
			writeError(w, http.StatusBadRequest, "Select issues and supply one positive version per ID when using expectedVersions")
			return
		}
		input.IssueIDs, id, keep = ids, ids[0], input.KeepSubIssues
	}
	batch, _ := ctx.Value(issueBatchKey{}).(*batchDeleteResult)
	var receipts map[string]map[string]any
	payload := map[string]any{"id": id}
	ctx, postCommit := store.WithPostCommitPlan(ctx, "issue.deleted")
	prepare := func(data *domain.Bootstrap) map[string][]string {
		postCommit.Reset()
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
			for _, issue := range data.Issues {
				if issue.ParentID != nil {
					children[*issue.ParentID] = append(children[*issue.ParentID], issue.ID)
				}
			}
		}
		return children
	}
	trashFamily := func(data *domain.Bootstrap, id string, descendants []string, children map[string][]string, access []deletedIssueAccess) error {
		// Each retry captures the audience and cleanup from its own preimage.
		var trashed, documentIDs []string
		if batch != nil {
			receipts = batch.issueReceipts(*data, id, descendants)
		}
		if access == nil {
			access = deletedIssueAccessEntries(data, append([]string{id}, descendants...))
		}
		for index := len(descendants) - 1; index >= 0; index-- {
			documentID, err := trashIssue(postCommit, data, descendants[index], id, children[descendants[index]])
			if err != nil {
				return err
			}
			trashed, documentIDs = append(trashed, descendants[index]), append(documentIDs, documentID)
		}
		documentID, err := trashIssue(postCommit, data, id, "", children[id])
		if err != nil {
			return err
		}
		trashed, documentIDs = append(trashed, id), append(documentIDs, documentID)
		// A later restore may reopen the same collaboration generation.
		postCommit.Add(store.PostCommitJob{Kind: store.PostCommitDiscard, Workspace: workspace, IDs: documentIDs, Before: time.Now().UTC()})
		stageSuggestionPrune(postCommit, workspace, "issue", trashed)
		if postCommit.DeleteRoot != "" {
			return postCommit.AddIssueDelete(id, map[string]any{"id": id, "issueIds": trashed, "issueAccess": access})
		}
		postCommit.DeleteRoot = id
		payload["id"], payload["issueIds"], payload["issueAccess"] = id, trashed, access
		return nil
	}
	mutate := func(data *domain.Bootstrap, descendants []string) error {
		children := prepare(data)
		if input.IssueIDs == nil {
			if !keep && (!bounded || !records) {
				descendants = issueDescendants(data, id, s.familyEditor(r))
			}
			return trashFamily(data, id, descendants, children, nil)
		}
		allowed := s.familyEditor(r)
		if bounded {
			selected := slices.Concat(input.IssueIDs, descendants)
			allowed = func(_ domain.Bootstrap, i domain.Issue) bool { return slices.Contains(selected, i.ID) }
		}
		var stale []string
		roots := slices.Clone(input.IssueIDs)
		families := map[string][]string{}
		for _, root := range input.IssueIDs {
			issue, _ := issueByID(data, root)
			if issue == nil || !allowed(*data, *issue) {
				return errNotFound
			}
			if input.ExpectedVersions != nil && input.ExpectedVersions[root] != issue.Version {
				stale = append(stale, root)
			}
			if len(children[root]) > 0 {
				families[root] = issueDescendants(data, root, allowed)
				roots = slices.DeleteFunc(roots, func(id string) bool { return slices.Contains(families[root], id) })
			}
		}
		if len(stale) > 0 {
			return &store.IssueBatchConflict{StaleIDs: stale}
		}
		// Detaching children changes the grants they inherit from selected parents.
		audiences := make([][]deletedIssueAccess, len(roots))
		for i, root := range roots {
			audiences[i] = deletedIssueAccessEntries(data, append([]string{root}, families[root]...))
		}
		for i, root := range roots {
			if err := trashFamily(data, root, families[root], children, audiences[i]); err != nil {
				return err
			}
		}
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
		if input.IssueIDs != nil {
			// The editors and the scoped writer read the selection again.
			read, _ := ctx.Value(boundedIssueWriteAuthorizationContext{}).(*store.IssueWriteAuthorizationRead)
			read.ReleaseHeaders()
		}
		err = s.writeIssueFamily(r.WithContext(ctx), func(ctx context.Context, editors issueEditors) error {
			// Bind the session at the same attempt as the editors.
			// Only the ordinary session behind this request can use the
			// retained authorization. Keep all other principals on their
			// existing paths, including credentials supplied alongside cookies.
			read, _ := ctx.Value(boundedIssueWriteAuthorizationContext{}).(*store.IssueWriteAuthorizationRead)
			if input.IssueIDs == nil && !s.authDisabled && !keep && selection.Key == nil && read != nil && read.Data.Workspace.ID != "" && read.Data.Workspace.URLKey == workspace {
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
		var conflict *store.IssueBatchConflict
		if errors.As(err, &conflict) {
			writeJSON(w, http.StatusConflict, map[string]any{"error": "This item changed in another session", "code": "VERSION_CONFLICT", "staleIds": conflict.StaleIDs})
		} else if errors.Is(err, store.ErrIssueDeleteAncestors) {
			writeError(w, http.StatusRequestEntityTooLarge, store.ErrIssueDeleteAncestors.Error())
		} else if store.IssueDeleteLimit(err, input.IssueIDs != nil) {
			writeError(w, http.StatusRequestEntityTooLarge, "Issue deletion is limited to 1000 records")
		} else if input.IssueIDs != nil && errors.Is(err, store.ErrMetadataWorkBudget) && !store.MetadataWorkContended(err) &&
			!store.MayHaveCommitted(err) && !writeMayHaveCommitted(w) {
			writeError(w, http.StatusRequestEntityTooLarge, "These issues contain too much data to delete at once. Try a smaller selection.")
		} else if input.IssueIDs != nil {
			respondWorkflowMutation(w, err, http.StatusOK, nil)
		} else {
			respondMutation(w, err, http.StatusOK, nil)
		}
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
