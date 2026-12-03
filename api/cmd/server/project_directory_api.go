package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func projectListBootstrapRequested(r *http.Request) bool {
	return strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Flow-Projection")), "project-list") || r.URL.Query().Get("projection") == "project-list"
}

func (s *server) projectListIssueBootstrap(ctx context.Context, data *domain.Bootstrap) error {
	if s.authDisabled && len(data.TeamMembers) == 0 {
		// Workspace creation stores the starter team's membership separately
		// from the development metadata. The sidebar only needs the viewer's rows.
		members, err := s.store.ListTeamMembersForUser(ctx, data.Workspace.ID, data.Viewer.ID)
		if err != nil {
			return err
		}
		data.TeamMembers = members
	}
	store.ProjectListBootstrapProjection(data)
	return nil
}

func (s *server) listProjectRecords(w http.ResponseWriter, r *http.Request) {
	metadata, access, err := s.requestIssueQueryAccess(r)
	if err != nil {
		issueRequestAccessError(w, r, err)
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	filters := []store.ProjectDirectoryFilter{}
	if raw := r.URL.Query().Get("filter"); raw != "" && json.Unmarshal([]byte(raw), &filters) != nil {
		writeError(w, http.StatusBadRequest, "invalid project filter")
		return
	}
	allowedFilters := map[string]bool{"status": true, "priority": true, "lead": true, "members": true, "health": true, "dates": true, "milestones": true, "labels": true, "teams": true, "project": true, "customers": true}
	customerFilters := false
	for _, filter := range filters {
		// The reference app's Customers blocks: names/owners/statuses/tiers use is / is not, the number blocks compare.
		numeric := filter.Field == "customers" && slices.Contains([]string{"gte", "lte", "eq", "neq"}, filter.Operator)
		if !allowedFilters[filter.Field] || len(filter.Values) == 0 || len(filter.Values) > 100 || filter.Operator != "is" && filter.Operator != "isNot" && !numeric {
			writeError(w, http.StatusBadRequest, "invalid project filter")
			return
		}
		if filter.Field == "customers" {
			if _, err := store.MatchProjectCustomerFilter(nil, filter.Operator, filter.Values); err != nil {
				writeError(w, http.StatusBadRequest, "invalid project filter")
				return
			}
			customerFilters = true
		}
	}
	query := store.ProjectRecordQuery{
		Workspace:    metadata.Workspace.URLKey,
		TeamIDs:      splitQueryValues(r.URL.Query().Get("teamId")),
		Search:       r.URL.Query().Get("q"),
		Archived:     r.URL.Query().Get("archived"),
		Cursor:       r.URL.Query().Get("cursor"),
		Limit:        limit,
		IncludeTotal: r.URL.Query().Get("includeTotal") == "true",
		Admin:        s.authDisabled || access.Admin,
		Filters:      filters,
	}
	var projected *domain.Bootstrap
	var boundedProjects *store.ResourceDirectoryRead
	if key, ok := r.Context().Value(apiKeyContextKey{}).(domain.APIKey); ok && (apiKeyTeamRestrictionSelected(key) || key.Actor == "app") {
		if s.store.BoundedMetadataEnabled() {
			workspace, userID := workspaceKey(r), ""
			if workspace == "" && !s.authDisabled {
				writeAPIError(w, http.StatusBadRequest, apiErrorInvalidInput, "Select a workspace with the X-Workspace-Key header (API keys and OAuth tokens select it automatically)")
				return
			}
			ctx := r.Context()
			var credential *domain.APIKey
			var handed *domain.Bootstrap
			if s.authDisabled {
				ctx = context.WithoutCancel(ctx)
			} else {
				userID, credential = authUser(r).ID, &key
				if data, ok := takePagedMetadata(r, workspace, userID); ok {
					handed = &data
				} else if !acquireProjection(r) {
					if retryAfter, refused := projectionRefused(r); refused {
						writeProjectionBusy(w, retryAfter)
					}
					return
				}
			}
			boundedProjects, err = s.store.BeginResourceDirectoryRead(ctx, workspace, userID, credential, "projects", handed)
			if err != nil {
				if s.authDisabled && errors.Is(err, store.ErrAuthForbidden) {
					writeAPIError(w, http.StatusNotFound, apiErrorNotFound, "workspace not found")
				} else if errors.Is(err, store.ErrAuthForbidden) {
					writeAPIError(w, http.StatusForbidden, apiErrorForbidden, "You don't have access to this workspace")
				} else {
					writeAPIError(w, http.StatusInternalServerError, apiErrorInternal, "Could not load workspace data")
				}
				return
			}
			defer boundedProjects.Close()
			if !s.authDisabled {
				filterBootstrapForAPIKey(&boundedProjects.Data, r)
				if err := s.filterPreferenceIssueTeams(r, &boundedProjects.Data); err != nil {
					issueRecordsError(w, err)
					return
				}
			}
			projected = &boundedProjects.Data
		} else {
			data, ok := s.publicMetadata(w, r)
			if !ok {
				return
			}
			projected = &data
		}
	}
	if !query.Admin {
		query.AllowedTeamIDs = access.VisibleTeamIDs
		if key, ok := r.Context().Value(apiKeyContextKey{}).(domain.APIKey); ok && apiKeyTeamRestrictionSelected(key) {
			query.AllowedTeamIDs = slices.DeleteFunc(query.AllowedTeamIDs, func(id string) bool { return !slices.Contains(key.TeamIDs, id) })
		}
	}
	// An absent flag counts as enabled, like the web client.
	customersEnabled, flagged := metadata.WorkspaceSettings.FeatureFlags["customer-requests"]
	key, credential := r.Context().Value(apiKeyContextKey{}).(domain.APIKey)
	customerScope := !credential || key.Actor != "app" || apiKeyHasScope(key, "customer:read") || apiKeyHasScope(key, "customer:write")
	includeCustomers := (customersEnabled || !flagged) && metadata.ViewerRole != "guest" && customerScope
	summaryQuery := store.IssueRecordQuery{Workspace: query.Workspace}
	if includeCustomers {
		if credential && apiKeyTeamRestrictionSelected(key) {
			summaryQuery.Access = &access
			summaryQuery.AllowedTeamIDs = append([]string{}, key.TeamIDs...)
		}
		if customerFilters {
			query.CustomerSummaries, err = s.store.ScopedProjectCustomerSummaries(r.Context(), summaryQuery)
			if err != nil {
				issueRecordsError(w, err)
				return
			}
		}
	} else if customerFilters {
		writeError(w, http.StatusBadRequest, "invalid project filter")
		return
	}
	var page store.ProjectRecordPage
	var boundedPage *store.ProjectDirectoryQueryRead
	indexed := false
	if projected == nil && syncFlagEnabled("FLOW_INDEXED_READS") && !s.authDisabled {
		status, statusErr := s.store.MetadataCatalogStatus(r.Context(), query.Workspace, "projects")
		indexed = statusErr == nil && status.Ready
	}
	if boundedProjects != nil {
		query.Admin = true
		boundedPage, err = boundedProjects.QueryProjectDirectory(r.Context(), query)
	} else if projected != nil {
		query.Admin = true
		page = store.QueryProjectedProjectDirectory(projected.Projects, query)
	} else if indexed {
		var credential *domain.APIKey
		if key, ok := r.Context().Value(apiKeyContextKey{}).(domain.APIKey); ok {
			credential = &key
		}
		recordAccess, accessErr := s.store.ResolveAccess(r.Context(), query.Workspace, authUser(r).ID, credential)
		if accessErr != nil {
			issueRecordsError(w, accessErr)
			return
		}
		if s.store.BoundedMetadataEnabled() {
			boundedPage, err = s.store.BeginProjectDirectoryQueryWithAccess(r.Context(), recordAccess, query)
		} else {
			page, err = s.store.QueryProjectDirectoryWithAccess(r.Context(), recordAccess, query)
		}
	} else if s.store.BoundedMetadataEnabled() {
		boundedPage, err = s.store.BeginProjectDirectoryQuery(r.Context(), query)
	} else {
		page, err = s.store.QueryProjectDirectory(r.Context(), query)
	}
	if boundedPage != nil {
		defer boundedPage.Close()
		page = boundedPage.Page
	}
	if err != nil {
		issueRecordsError(w, err)
		return
	}
	if includeCustomers {
		summaries := query.CustomerSummaries
		if !customerFilters {
			summaryQuery.ProjectIDs = make([]string, 0, len(page.Items))
			for _, project := range page.Items {
				summaryQuery.ProjectIDs = append(summaryQuery.ProjectIDs, project.ID)
			}
			summaries, err = s.store.ScopedProjectCustomerSummaries(r.Context(), summaryQuery)
			if err != nil {
				issueRecordsError(w, err)
				return
			}
		}
		writeJSON(w, http.StatusOK, s.projectPageWithCustomers(r, query.Workspace, page, summaries))
		return
	}
	writeJSON(w, http.StatusOK, page)
}

// projectCustomerPage adds the reference app's per-project customer data (the Customers /
// Customer revenue properties and orderings) for the page's projects only.
type projectCustomerPage struct {
	store.ProjectRecordPage
	CustomerSummaries map[string]*store.ProjectCustomerSummary `json:"customerSummaries"`
	Customers         []domain.Customer                        `json:"customers"`
}

func (s *server) projectPageWithCustomers(r *http.Request, workspace string, page store.ProjectRecordPage, summaries map[string]*store.ProjectCustomerSummary) projectCustomerPage {
	result := projectCustomerPage{ProjectRecordPage: page, CustomerSummaries: map[string]*store.ProjectCustomerSummary{}, Customers: []domain.Customer{}}
	ids := []string{}
	seen := map[string]bool{}
	for _, project := range page.Items {
		summary := summaries[project.ID]
		if summary == nil {
			continue
		}
		result.CustomerSummaries[project.ID] = summary
		for _, customer := range summary.Customers {
			if !seen[customer.ID] {
				seen[customer.ID] = true
				ids = append(ids, customer.ID)
			}
		}
	}
	if customers, err := s.store.CustomersByID(r.Context(), workspace, ids); err == nil {
		result.Customers = customers
	}
	return result
}
