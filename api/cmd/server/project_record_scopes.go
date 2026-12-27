package main

import (
	"context"
	"net/http"
	"slices"
	"strings"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// These requirements describe callback inputs, including validation and
// reciprocal links. The point writer resolves selections and cascade pages.
func projectRecordRequirements(kind, operation, id string, input any) store.MetadataRecordScope {
	var scope store.MetadataRecordScope
	if operation != "edit" && operation != "milestone" && !(kind == "project" && operation == "resource") && !(operation == "comment" && input != nil) {
		scope.Fields = []string{"users"}
	}
	field := kind + "s"
	if id != "" {
		if len(id) > 191 || strings.ContainsRune(id, '\x00') {
			scope.Fields = append(scope.Fields, field)
		} else {
			scope.Write = []store.RecordKey{{Kind: field, ID: id}}
		}
	}
	fields := func(names ...string) { scope.Fields = append(scope.Fields, names...) }
	read := func(kind string, ids ...string) {
		for _, id := range ids {
			if id != "" {
				if len(id) > 191 || strings.ContainsRune(id, '\x00') {
					fields(kind)
					continue
				}
				key := store.RecordKey{Kind: kind, ID: id}
				if !slices.Contains(scope.Read, key) && !slices.Contains(scope.Write, key) {
					scope.Read = append(scope.Read, key)
				}
			}
		}
	}
	switch operation {
	case "create":
		// Creation allocates the next position from the complete collection.
		fields(field, "teams", "teamSettings", "teamParents", "labels", "labelGroups", "projectStatuses", "workspaceSettings", "settings")
		if kind == "project" {
			fields("projectTemplates", "projectRelations", "documents", "states", "cycles", "cycleSettings", "members", "teamMembers", "userSettings", "notificationPreferences", "pushSubscriptions")
			if value, ok := input.(domain.ProjectMutationInput); ok && (len(value.Initiatives) != 0 || value.TemplateID != "") {
				// The new project is added to its initiatives' project lists.
				fields("initiatives")
			}
		} else {
			fields("projects", "initiativeRelations", "initiativeUpdates", "favorites")
		}
	case "edit":
		if value, ok := input.(domain.ProjectMutationInput); ok {
			if value.StatusID != nil {
				read("projectStatuses", *value.StatusID)
			}
			if value.LeadID != nil {
				read("users", *value.LeadID)
			}
			read("users", value.MemberIDs...)
			if len(value.Initiatives) != 0 || len(value.Customers) != 0 {
				read("workspaceSettings", "featureFlags")
			}
			if value.LabelIDs != nil {
				fields("labels", "labelGroups", "teams", "teamSettings", "teamParents")
			}
			if value.DependencyIDs != nil || value.DependencyRelations != nil {
				fields("projectRelations")
			}
			for _, id := range value.DependencyIDs {
				read("projects", strings.TrimSpace(id))
			}
			for _, relation := range value.DependencyRelations {
				read("projects", strings.TrimSpace(relation.ProjectID))
			}
		} else if value, ok := input.(domain.InitiativeMutationInput); ok {
			// Even a rename reconciles links from both sides, including projects
			// linked through PATCH /projects rather than the initiative's list.
			fields("projects")
			if value.ProjectIDs != nil {
				fields("trash")
			}
			if value.OwnerID != nil {
				read("users", *value.OwnerID)
			}
			if value.ParentInitiativeIDs != nil {
				fields("initiatives", "initiativeRelations")
			}
			if value.LeadTeamID != nil || value.ContributingTeamIDs != nil {
				fields("teams")
			}
			if value.LabelIDs != nil {
				fields("labels")
			}
			if value.Favorite != nil {
				fields("favorites")
			}
		}
	case "delete":
		fields(field, "projects", kind+"Updates", kind+"Relations", "trash", "drafts", "favorites", "subscriptions", "threadSubscriptions")
	case "resource":
		if value, ok := input.(domain.ProjectResourceMutationInput); ok {
			if kind == "initiative" && value.DocumentID != nil {
				// documentByID also accepts historical slugs.
				fields("documents")
			}
			if value.PinnedTeamIDs != nil {
				read("teams", normalizedStrings(*value.PinnedTeamIDs)...)
			}
		}
	case "comment":
		if input == nil {
			fields("threadSubscriptions", "teams", "teamSettings", "teamParents")
		} else if patch, ok := input.(domain.CommentUpdateInput); ok {
			if kind == "project" && commentUpdateIsResolveOnly(patch) && *patch.Resolved {
				fields("teamSettings")
			}
			visitUserMentions(patch.BodyData, func(_ map[string]any, id string) { read("users", id) })
		}
	case "milestone", "reminder":
	case "update":
		// record hydration's split update collections require complete-field declarations.
		fields(kind+"Updates", "settings", "notificationPreferences", "pushSubscriptions", "userSettings", "members", "teamMembers")
	case "update-create":
		fields(kind+"Updates", "settings")
		if kind == "initiative" {
			fields("projects", "initiatives", "initiativeRelations")
		}
	case "relation":
		fields(kind + "Relations")
		if kind == "initiative" {
			fields("initiatives") // cycle/depth validation includes all ancestors
		} else if relation, ok := input.(domain.ProjectRelation); ok {
			read("projects", relation.RelatedProjectID)
		}
	}
	// For large validation lists, the admitted field fallback owns the
	// validation collection instead of exceeding the point-key limit.
	if len(scope.Read)+len(scope.Write) > store.MetadataRecordBatchMaxKeys {
		for _, key := range scope.Read {
			fields(key.Kind)
		}
		scope.Read = nil
	}
	slices.Sort(scope.Fields)
	scope.Fields = slices.Compact(scope.Fields)
	return scope
}

func projectRecordScope(ctx context.Context, kind, operation, id string, input any) context.Context {
	if kind == "project" && (operation == "resource" || operation == "create") {
		key, hasKey := ctx.Value(apiKeyContextKey{}).(domain.APIKey)
		// An agent run limits itself with a key it builds in memory. No stored
		// key exists to recheck: the writer checks the live access of the run's
		// actor and requester within the key's team limit. A stored key that
		// lost its ID or its hash stays bound and is refused.
		run := hasKey && key.ID == "" && key.SecretHash == ""
		if run {
			requester, _ := ctx.Value(credentialReadPrincipalKey{}).(string)
			if invoker, ok := ctx.Value(builtinInvokerContextKey{}).(domain.User); ok {
				requester = invoker.ID
			}
			ctx = store.WithProjectResourceRunScope(ctx, key, requester)
		}
		if admitted, ok := ctx.Value(authenticatedCredentialKey{}).(authenticatedCredential); ok {
			if admitted.apiKey != nil {
				ctx = store.WithProjectResourceCredential(ctx, *admitted.apiKey, applicationApproved)
			} else {
				ctx = store.WithProjectResourceSession(ctx, admitted.sessionToken, allowedAuthenticationMethodPolicy)
			}
		} else if hasKey && !run {
			ctx = store.WithProjectResourceCredential(ctx, key, applicationApproved)
		}
	}
	requirements := projectRecordRequirements(kind, operation, id, input)
	ctx = store.WithMetadataRecords(ctx, requirements)
	if slices.Contains([]string{"edit", "delete", "resource", "comment", "milestone", "update", "relation"}, operation) {
		ctx = store.WithProjectRecordSelection(ctx, func(data domain.Bootstrap) (store.MetadataRecordScope, bool) {
			scope := requirements
			if id != "" && len(scope.Write) == 0 {
				return scope, false
			}
			scope.Fields = slices.Clone(scope.Fields)
			scope.Fields = slices.DeleteFunc(scope.Fields, func(field string) bool {
				return slices.Contains([]string{"projects", "initiatives", "documents", "projectRelations", "initiativeRelations", "trash", "drafts", "favorites", "subscriptions", "threadSubscriptions"}, field)
			})
			if operation == "delete" {
				return scope, true
			}
			if operation != "edit" && !slices.Contains(scope.Fields, "users") {
				scope.Fields = append(scope.Fields, "users")
			}
			if operation == "comment" {
				for _, item := range data.ThreadSubscriptions {
					if kind == "project" && item.ProjectID == id || kind == "initiative" && item.InitiativeID == id {
						scope.Write = append(scope.Write, store.RecordKey{Kind: "threadSubscriptions", ID: item.ID})
					}
				}
			}
			if operation == "resource" {
				if value, ok := input.(domain.ProjectResourceMutationInput); ok && kind == "initiative" && value.DocumentID != nil {
					if document, err := documentByID(&data, strings.TrimSpace(*value.DocumentID)); err == nil {
						scope.Read = append(scope.Read, store.RecordKey{Kind: "documents", ID: document.ID})
					}
				}
			}
			if operation == "relation" {
				if kind == "initiative" {
					return scope, false
				}
				for _, item := range data.ProjectRelations {
					if item.ProjectID == id {
						scope.Write = append(scope.Write, store.RecordKey{Kind: "projectRelations", ID: item.ID})
					}
				}
			}
			if operation != "edit" {
				return scope, len(scope.Read)+len(scope.Write) <= store.MetadataRecordBatchMaxKeys
			}
			if value, ok := input.(domain.InitiativeMutationInput); ok {
				if value.ParentInitiativeIDs != nil {
					return scope, false
				}
				if value.ProjectIDs != nil {
					if len(*value.ProjectIDs)+len(scope.Read)+len(scope.Write) > store.MetadataRecordBatchMaxKeys {
						return scope, false
					}
					projects := normalizedStrings(*value.ProjectIDs)
					if initiative, err := initiativeByID(&data, id); err == nil {
						// The edit keeps the stored projects its caller cannot see.
						trashed := projectTrashLookup(data.Trash)
						for _, projectID := range initiative.ProjectIDs {
							if _, err := fullProjectByID(&data, projectID); err == nil {
								projects = appendUnique(projects, projectID)
								continue
							}
							if entry := trashed(projectID); entry != nil {
								scope.Read = append(scope.Read, store.RecordKey{Kind: "trash", ID: entry.ID})
							}
						}
					}
					for _, projectID := range projects {
						scope.Read = append(scope.Read, store.RecordKey{Kind: "projects", ID: projectID})
					}
				}
				if value.Favorite != nil {
					scope.Fields = append(scope.Fields, "favorites")
				}
				return scope, len(scope.Read)+len(scope.Write) <= store.MetadataRecordBatchMaxKeys
			}
			return scope, false
		})
		ctx = store.WithProjectRecordCascades(ctx, projectRecordCascades(kind, operation, id))
	}
	return ctx
}

// Route-owned callbacks outside main.go declare the same inputs. Their
// uploads and object deletion still happen once, outside the transaction.
func projectRecordHandler(kind, operation string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		next(w, r.WithContext(projectRecordScope(r.Context(), kind, operation, r.PathValue("id"), nil)))
	}
}
