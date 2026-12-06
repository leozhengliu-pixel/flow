package main

import (
	"errors"
	"net/http"
	"slices"
	"strings"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func projectRecordAuthorizationBody(r *http.Request, parts []string) any {
	if len(parts) < 2 || parts[0] != "api" {
		return nil
	}
	if r.Method == http.MethodPatch || r.Method == http.MethodPost && len(parts) == 2 {
		switch parts[1] {
		case "projects":
			return new(domain.ProjectMutationInput)
		case "initiatives":
			return new(domain.InitiativeMutationInput)
		}
	}
	if r.Method == http.MethodPost && len(parts) >= 4 && parts[3] == "relations" {
		switch parts[1] {
		case "projects":
			return new(domain.ProjectRelation)
		case "initiatives":
			return new(domain.InitiativeRelation)
		}
	}
	return nil
}

// Reuse the existing middleware's permission predicates with owned, selected
// metadata. Slug resolution happens against the canonical collection first.
// Bounded servers authorize portfolio writes through the cold route facade.
func (s *server) projectRecordAuthorizationMetadata(r *http.Request, workspace, userID string) (domain.Bootstrap, error, bool) {
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if s.store.BoundedMetadataEnabled() || len(parts) < 2 || parts[0] != "api" || parts[1] != "projects" && parts[1] != "initiatives" || r.Method == http.MethodGet || r.Method == http.MethodHead || !store.RecordHydrationEnabled(r.Context()) {
		return domain.Bootstrap{}, nil, false
	}
	body := projectRecordAuthorizationBody(r, parts)
	if body != nil && !peekRequestJSON(r, body) {
		return domain.Bootstrap{}, authorizationBodyError(r), true
	}
	var data domain.Bootstrap
	var err error
	collections := []string{"projects", "initiatives"}
	if len(parts) >= 5 && parts[3] == "relations" {
		if parts[1] == "projects" {
			collections = append(collections, "projectRelations")
		} else {
			collections = append(collections, "initiativeRelations")
		}
	}
	for attempt := 0; attempt < 3; attempt++ {
		data, err = s.store.SelectedDocumentMetadata(r.Context(), workspace, userID, documentRecordCredential(r), collections, func(source domain.Bootstrap) (store.MetadataRecordScope, bool) {
			scope := store.MetadataRecordScope{Fields: []string{"teams", "teamSettings", "teamParents", "workspaceSettings"}}
			project := func(ref string) {
				for index := range source.Projects {
					item := &source.Projects[index]
					if domain.MatchSlugRef(ref, item.ID, item.SlugID, item.PreviousSlugIDs) == domain.SlugNoMatch {
						continue
					}
					key := store.RecordKey{Kind: "projects", ID: item.ID}
					if !slices.Contains(scope.Read, key) {
						scope.Read = append(scope.Read, key)
					}
				}
			}
			initiative := func(ref string) {
				for index := range source.Initiatives {
					item := &source.Initiatives[index]
					if domain.MatchSlugRef(ref, item.ID, item.SlugID, item.PreviousSlugIDs) == domain.SlugNoMatch {
						continue
					}
					key := store.RecordKey{Kind: "initiatives", ID: item.ID}
					if !slices.Contains(scope.Read, key) {
						scope.Read = append(scope.Read, key)
					}
					for _, id := range item.ProjectIDs {
						project(id)
					}
				}
			}
			if len(parts) > 2 {
				if parts[1] == "projects" {
					project(parts[2])
				} else {
					initiative(parts[2])
				}
			}
			switch input := body.(type) {
			case *domain.ProjectMutationInput:
				for _, id := range input.Initiatives {
					initiative(id)
				}
				for _, id := range input.Customers {
					scope.Read = append(scope.Read, store.RecordKey{Kind: "customers", ID: id})
				}
				for _, id := range input.DependencyIDs {
					project(id)
				}
				for _, relation := range input.DependencyRelations {
					project(relation.ProjectID)
				}
			case *domain.InitiativeMutationInput:
				if input.ProjectIDs != nil {
					for _, id := range *input.ProjectIDs {
						project(id)
					}
				}
				if input.ParentInitiativeIDs != nil {
					for _, id := range *input.ParentInitiativeIDs {
						initiative(id)
					}
				}
			case *domain.ProjectRelation:
				project(input.RelatedProjectID)
			case *domain.InitiativeRelation:
				initiative(input.RelatedInitiativeID)
			}
			if len(parts) >= 4 && parts[3] == "relations" {
				if parts[1] == "projects" {
					for _, relation := range source.ProjectRelations {
						if len(parts) >= 5 && relation.ID == parts[4] {
							scope.Read = append(scope.Read, store.RecordKey{Kind: "projectRelations", ID: relation.ID})
							project(relation.RelatedProjectID)
						}
					}
				} else {
					for _, relation := range source.InitiativeRelations {
						if len(parts) >= 5 && relation.ID == parts[4] {
							scope.Read = append(scope.Read, store.RecordKey{Kind: "initiativeRelations", ID: relation.ID})
							initiative(relation.RelatedInitiativeID)
						}
					}
				}
			}
			return scope, len(scope.Read) <= store.MetadataRecordBatchMaxKeys
		})
		if bodyErr := authorizationBodyError(r); bodyErr != nil {
			return domain.Bootstrap{}, bodyErr, true
		}
		if !errors.Is(err, store.ErrResourceAccessChanged) || !errors.Is(err, store.ErrAuthForbidden) {
			break
		}
	}
	if errors.Is(err, store.ErrMetadataPageBudget) || errors.Is(err, store.ErrMetadataRecordQuery) || errors.Is(err, store.ErrResourceAccessChanged) && !errors.Is(err, store.ErrAuthForbidden) {
		return domain.Bootstrap{}, nil, false
	}
	return data, err, true
}
