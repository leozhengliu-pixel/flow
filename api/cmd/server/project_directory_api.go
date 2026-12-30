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
	"flow/api/internal/telemetry"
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
	// The request is in one step at a time, so a slow log accounts for all of
	// the handler's time.
	timing := telemetry.Begin(r.Context(), telemetry.ProjectListAccess)
	defer func() { timing.End() }()
	enter := func(stage telemetry.Stage) {
		timing.End()
		timing = telemetry.Begin(r.Context(), stage)
	}
	var metadata domain.Bootstrap
	pinned := pinnedProjectList(r)
	if pinned {
		// The installed copy can be behind: settings come from the read's
		// snapshot (resolved during authorization).
		var err error
		metadata, _, err = s.requestIssueQueryAccess(r)
		if err != nil {
			issueRequestAccessError(w, r, err)
			return
		}
	} else {
		var found bool
		metadata, found = s.store.WorkspaceSettingsMetadata(workspaceKey(r))
		if !found {
			issueRequestAccessError(w, r, store.ErrAuthForbidden)
			return
		}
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
	var (
		err          error
		access       store.IssueRecordAccess
		recordAccess store.AccessContext
	)
	if !s.authDisabled {
		recordAccess, err = s.projectDirectoryAccess(r, metadata.Workspace.URLKey)
		if err == nil && recordAccess.WorkspaceID != metadata.Workspace.ID {
			err = store.ErrAuthForbidden
		}
		if err == nil {
			access, metadata.ViewerRole, err = s.store.ProjectDirectoryScope(recordAccess)
		}
		if err != nil {
			issueRequestAccessError(w, r, err)
			return
		}
	}
	enter(telemetry.ProjectListPage)
	query := store.ProjectRecordQuery{
		Workspace:    metadata.Workspace.URLKey,
		TeamIDs:      splitQueryValues(r.URL.Query().Get("teamId")),
		Search:       r.URL.Query().Get("q"),
		Archived:     r.URL.Query().Get("archived"),
		Cursor:       r.URL.Query().Get("cursor"),
		Limit:        listPageSize(r, limit),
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
				if s.writePolicyMoved(w, r, &err) {
					return
				}
				if s.authDisabled && errors.Is(err, store.ErrAuthForbidden) {
					writeAPIError(w, http.StatusNotFound, apiErrorNotFound, "workspace not found")
				} else if errors.Is(err, store.ErrAuthForbidden) {
					writeAPIError(w, http.StatusForbidden, apiErrorForbidden, "You don't have access to this workspace")
				} else {
					writeAPIStoreFailure(w, err, "Could not load workspace data")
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
			data, ok := s.publicMetadataFrom(w, r, s.store.ProjectDirectoryMetadata)
			if !ok {
				return
			}
			projected = &data
		}
	}
	if !query.Admin {
		query.AllowedTeamIDs = access.VisibleTeamIDs
		if key, ok := r.Context().Value(apiKeyContextKey{}).(domain.APIKey); ok && apiKeyTeamRestrictionSelected(key) {
			query.AllowedTeamIDs = slices.DeleteFunc(slices.Clone(query.AllowedTeamIDs), func(id string) bool { return !slices.Contains(key.TeamIDs, id) })
		}
	}
	// An absent flag counts as enabled, like the web client.
	customersEnabled, flagged := metadata.WorkspaceSettings.FeatureFlags["customer-requests"]
	key, credential := r.Context().Value(apiKeyContextKey{}).(domain.APIKey)
	customerScope := !credential || key.Actor != "app" || apiKeyHasScope(key, "customer:read") || apiKeyHasScope(key, "customer:write")
	includeCustomers := (customersEnabled || !flagged) && metadata.ViewerRole != "guest" && customerScope
	summaryQuery := store.IssueRecordQuery{Workspace: query.Workspace}
	if includeCustomers {
		// A visible project may span a private team. Bind both the filter
		// and the page summary to the issue policy used for the counts.
		selected := credential && apiKeyTeamRestrictionSelected(key)
		if !s.authDisabled || selected {
			summaryQuery.Access = &access
		}
		if selected {
			summaryQuery.AllowedTeamIDs = append([]string{}, key.TeamIDs...)
		}
		if customerFilters {
			enter(telemetry.ProjectListCustomers)
			query.CustomerSummaries, err = s.store.ScopedProjectCustomerSummaries(r.Context(), summaryQuery)
			if err != nil {
				issueRecordsError(w, err)
				return
			}
			enter(telemetry.ProjectListPage)
		}
	} else if customerFilters {
		writeError(w, http.StatusBadRequest, "invalid project filter")
		return
	}
	var page store.ProjectRecordPage
	var boundedPage *store.ProjectDirectoryQueryRead
	if boundedProjects != nil {
		query.Admin = true
		boundedPage, err = boundedProjects.QueryProjectDirectory(r.Context(), query)
	} else if projected != nil {
		query.Admin = true
		page = store.QueryProjectedProjectDirectory(projected.Projects, query)
	} else if !s.authDisabled {
		boundedPage, err = s.store.BeginProjectDirectoryQueryWithAccess(r.Context(), recordAccess, query)
	} else if s.store.BoundedMetadataEnabled() {
		boundedPage, err = s.store.BeginProjectDirectoryQuery(r.Context(), query)
	} else {
		page, err = s.store.QueryProjectDirectory(r.Context(), query)
	}
	if boundedPage != nil {
		defer boundedPage.Close()
		page = boundedPage.Page
	}
	if err == nil && projected != nil && !s.authDisabled {
		enter(telemetry.ProjectListIssueCounts)
		err = s.store.CountProjectPage(r.Context(), recordAccess, page.Items)
	}
	if err != nil {
		if !s.writePolicyMoved(w, r, &err) {
			issueRecordsError(w, err)
		}
		return
	}
	var response any = page
	if includeCustomers {
		enter(telemetry.ProjectListCustomers)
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
		response, err = s.projectPageWithCustomers(r, query.Workspace, page, summaries)
		if err != nil {
			issueRecordsErrorFor(w, r, err)
			return
		}
	}
	enter(telemetry.ProjectListAccessCheck)
	if pinned {
		// Ends the snapshot, then checks the credential and the
		// authorization epoch the access was resolved at, live.
		// Redispatch is synchronous. Drop a rejected page before the
		// next attempt requests memory, but keep a valid page through encoding.
		if s.validateIssueRead(w, r, func() {
			timing.End() // The next attempt times its own steps.
			timing = telemetry.Timing{}
			response = nil
			page = store.ProjectRecordPage{}
			boundedPage.Close()
		}) {
			enter(telemetry.ProjectListEncode)
			writeJSON(w, http.StatusOK, response)
		}
		return
	}
	if err := s.validateProjectDirectoryAccess(r, recordAccess); err != nil {
		if !s.writePolicyMoved(w, r, &err) {
			issueRequestAccessError(w, r, err)
		}
		return
	}
	enter(telemetry.ProjectListEncode)
	writeJSON(w, http.StatusOK, response)
}

func (s *server) projectDirectoryAccess(r *http.Request, workspace string) (store.AccessContext, error) {
	var key *domain.APIKey
	if credential, ok := r.Context().Value(apiKeyContextKey{}).(domain.APIKey); ok {
		key = &credential
	}
	principal := authUser(r).ID
	if cached, ok := r.Context().Value(projectDirectoryAccessKey{}).(projectDirectoryRequestAccess); ok &&
		cached.workspace == workspace && cached.access.PrincipalID == principal && cached.access.MatchesCredential(key) {
		return cached.access, nil
	}
	access, err := s.store.ResolveProjectDirectoryAccess(r.Context(), workspace, principal, key)
	if err == nil {
		*r = *r.WithContext(context.WithValue(r.Context(), projectDirectoryAccessKey{}, projectDirectoryRequestAccess{workspace, access}))
	}
	return access, err
}

type projectDirectoryAccessKey struct{}

type projectDirectoryRequestAccess struct {
	workspace string
	access    store.AccessContext
}

func (s *server) validateProjectDirectoryAccess(r *http.Request, access store.AccessContext) error {
	if s.authDisabled {
		return nil
	}
	if err := s.validateReadCredential(r); err != nil {
		return err
	}
	return s.store.ValidateAccess(r.Context(), access)
}

// projectCustomerPage adds the reference app's per-project customer data (the Customers /
// Customer revenue properties and orderings) for the page's projects only.
type projectCustomerPage struct {
	store.ProjectRecordPage
	CustomerSummaries map[string]*store.ProjectCustomerSummary `json:"customerSummaries"`
	Customers         []domain.Customer                        `json:"customers"`
}

func (s *server) projectPageWithCustomers(r *http.Request, workspace string, page store.ProjectRecordPage, summaries map[string]*store.ProjectCustomerSummary) (projectCustomerPage, error) {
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
	customers, err := s.store.CustomersByID(r.Context(), workspace, ids)
	if err != nil {
		return projectCustomerPage{}, err
	}
	result.Customers = customers
	return result, nil
}
