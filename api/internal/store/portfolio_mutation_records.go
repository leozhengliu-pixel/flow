package store

import (
	"context"
	"slices"
	"strings"

	"flow/api/internal/domain"
)

type portfolioProjectWriteKey struct{}
type portfolioDocumentCreateKey struct{}

func usesLegacyPortfolioRecords(ctx context.Context, event string) bool {
	switch event {
	case "project.updated":
		return ctx.Value(portfolioProjectWriteKey{}) != nil
	case "document.created":
		return ctx.Value(portfolioDocumentCreateKey{}) != nil
	default:
		return documentUpdateWriteEvent(ctx, event)
	}
}

// legacyPortfolioRecords selects from the installed, decoded metadata. Only
// the named records are cloned for the callback. Unselected records stay
// shared with the committed snapshot when the delta is assembled.
func legacyPortfolioRecords(ctx context.Context, data domain.Bootstrap, event string) (MetadataRecordScope, bool) {
	scope := MetadataRecordScope{Fields: []string{"users", "viewer"}}
	write := func(kind, id string) {
		key := RecordKey{Kind: kind, ID: id}
		if !slices.Contains(scope.Write, key) {
			scope.Write = append(scope.Write, key)
		}
	}
	read := func(kind, id string) {
		if id == "" {
			return
		}
		key := RecordKey{Kind: kind, ID: id}
		if !slices.Contains(scope.Read, key) && !slices.Contains(scope.Write, key) {
			scope.Read = append(scope.Read, key)
		}
	}
	switch {
	case event == "project.updated":
		profile, ok := ctx.Value(portfolioProjectWriteKey{}).(*portfolioProjectImage)
		if !ok {
			return MetadataRecordScope{}, false
		}
		input := profile.input
		scope.Fields = append(scope.Fields, profile.inputFields()...)
		write("projects", profile.ref)
		if input.UpdateSchedule != nil && input.UpdateSchedule.Mode == "never" {
			scope.Fields = append(scope.Fields, "projectUpdates")
		}
		for _, id := range input.DependencyIDs {
			read("projects", strings.TrimSpace(id))
		}
		for _, relation := range input.DependencyRelations {
			read("projects", strings.TrimSpace(relation.ProjectID))
		}
		if input.Initiatives != nil {
			linked := make([]string, 0, len(input.Initiatives))
			for _, id := range input.Initiatives {
				linked = append(linked, strings.TrimSpace(id))
			}
			for _, project := range data.Projects {
				if project.ID == profile.ref {
					linked = append(linked, project.Initiatives...)
				}
			}
			for _, initiative := range data.Initiatives {
				if slices.Contains(linked, initiative.ID) {
					write("initiatives", initiative.ID)
					if slices.Contains(initiative.ProjectIDs, profile.ref) && !slices.Contains(input.Initiatives, initiative.ID) {
						for _, id := range initiative.ProjectIDs {
							read("projects", id)
						}
					}
				}
			}
		}
		if input.TeamIDs != nil {
			for _, document := range data.Documents {
				if slices.Contains(document.ProjectIDs, profile.ref) {
					write("documents", document.ID)
					for _, id := range document.ProjectIDs {
						read("projects", id)
					}
				}
			}
		}
	case event == "document.created":
		selection, ok := ctx.Value(portfolioDocumentCreateKey{}).(PortfolioDocumentCreate)
		if !ok {
			return MetadataRecordScope{}, false
		}
		scope.Fields = append(scope.Fields, "teams")
		read("documentTemplates", selection.TemplateID)
		for _, id := range selection.ProjectIDs {
			write("projects", id)
		}
	case documentUpdateWriteEvent(ctx, event):
		request, _ := documentUpdateWriteFromContext(ctx)
		scope.Fields = append(slices.Clone(documentUpdateCallbackFields), "users", "pushSubscriptions", "subscriptions")
		scope.Fields = slices.DeleteFunc(scope.Fields, func(field string) bool { return field == "auditLog" })
		document, index := residentDocumentSelect(data.Documents, request.Ref)
		if index >= 0 {
			write("documents", document.ID)
			for _, id := range document.ProjectIDs {
				write("projects", id)
			}
			// The callback repairs reverse links even on a title-only edit.
			for _, project := range data.Projects {
				if slices.ContainsFunc(project.Resources, func(resource domain.ProjectResource) bool { return resource.ID == document.ID }) {
					write("projects", project.ID)
				}
			}
		}
		for _, id := range request.ProjectIDs {
			write("projects", id)
		}
	default:
		return MetadataRecordScope{}, false
	}
	// Old imports may have duplicate or unkeyable IDs. Keep the canonical
	// scoped issue/content path for these shapes and for very wide cascades.
	if validateMetadataRecordScope(scope) != nil || validateMetadataRecordSelection(data, scope) != nil {
		if event == "project.updated" {
			// The callback still needs to see every occurrence in the affected
			// collections. Leave unrelated workspace metadata out of its input.
			return MetadataRecordScope{Fields: metadataRecordFields(scope)}, true
		}
		return MetadataRecordScope{}, false
	}
	return scope, true
}

func mergeLegacyPortfolioRecords(ctx context.Context, next *domain.Bootstrap, stored domain.Bootstrap, scope MetadataRecordScope, createdID string) {
	if createdID != "" {
		// The create callback allocated the key. The new record belongs at
		// the head, which the existing document merge preserves.
		scope.Write = append(scope.Write, RecordKey{Kind: "documents", ID: createdID})
		mergeDocumentRecordMutation(ctx, next, stored, scope)
		return
	}
	restoreMetadataRecordFields(WithMetadataRecords(ctx, scope), next, stored, metadataRecordFields(scope))
}
