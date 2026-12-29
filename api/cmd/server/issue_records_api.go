package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
	"flow/api/internal/telemetry"
)

// The records API is the bounded query contract. The legacy /issues endpoint
// remains available while clients migrate their richer filter expressions.
func isIssueRecordsRequest(r *http.Request) bool {
	if pagedRealtimeRequest(r) {
		return true
	}
	return r.URL.Path == "/api/issue-records" || strings.HasPrefix(r.URL.Path, "/api/issue-records/")
}

// issueRecordAccess is the issue access of the request's viewer (data and
// access from requestIssueQueryAccess) and the teams its API key is limited
// to (nil: not limited).
func (s *server) issueRecordAccess(r *http.Request, data domain.Bootstrap, access store.IssueRecordAccess) (*store.IssueRecordAccess, []string) {
	return issueRecordAccess(r, data, access, s.authDisabled)
}

func issueRecordAccess(r *http.Request, data domain.Bootstrap, access store.IssueRecordAccess, authDisabled bool) (*store.IssueRecordAccess, []string) {
	if authDisabled {
		// Development mode has no viewer, but deleted teams still stay hidden.
		if archived := store.ArchivedTeamIDs(data); len(archived) > 0 {
			return &store.IssueRecordAccess{Admin: true, ArchivedTeamIDs: archived}, nil
		}
		return nil, nil
	}
	var allowed []string
	if key, ok := r.Context().Value(apiKeyContextKey{}).(domain.APIKey); ok && apiKeyTeamRestrictionSelected(key) {
		allowed = slices.Clone(key.TeamIDs)
		if allowed == nil {
			allowed = []string{}
		}
	}
	return &access, allowed
}

func (s *server) issueRecordsQuery(r *http.Request) (domain.Bootstrap, store.IssueRecordQuery, error) {
	return s.issueRecordsQueryWithStore(r, s.store)
}

func (s issueQueryReader) issueRecordsQuery(r *http.Request) (domain.Bootstrap, store.IssueRecordQuery, error) {
	key := workspaceKey(r)
	query := store.IssueRecordQuery{Workspace: key, Archived: r.URL.Query().Get("archived"), Sort: r.URL.Query().Get("sort"), Direction: r.URL.Query().Get("direction"), Cursor: r.URL.Query().Get("cursor"), Text: r.URL.Query().Get("q"), IncludeTotal: r.URL.Query().Get("includeTotal") == "true", GroupBy: r.URL.Query().Get("groupBy")}
	query.Limit, _ = strconv.Atoi(r.URL.Query().Get("limit"))
	query.Summary = r.URL.Query().Get("projection") == "list"
	data, access, err := s.requestIssueQueryAccess(r)
	if err != nil {
		return data, query, err
	}
	query.Workspace = data.Workspace.URLKey
	if s.authDisabled && !s.store.BoundedMetadataEnabled() && r.Method != http.MethodGet && r.Method != http.MethodHead && r.URL.Path != "/api/issue-records/visibility" {
		if err := s.store.RefreshColdMetadataRead(r.Context(), query.Workspace); err != nil {
			return data, query, err
		}
		data, _ = s.store.WorkspaceMetadata(query.Workspace)
		data.ViewerRole = "admin"
	}
	query.Access, query.AllowedTeamIDs = issueRecordAccess(r, data, access, s.authDisabled)
	query.TeamIDs = splitQueryValues(r.URL.Query().Get("teamId"))
	if len(query.TeamIDs) > 0 && r.URL.Query().Get("includeSubTeams") == "true" {
		query.TeamIDs = domain.TeamSubtreeIDs(&data, query.TeamIDs)
	}
	query.ProjectIDs = splitQueryValues(r.URL.Query().Get("projectId"))
	query.StateIDs = splitQueryValues(r.URL.Query().Get("stateId"))
	query.ReleaseIDs = splitQueryValues(r.URL.Query().Get("releaseId"))
	if len(query.ReleaseIDs) != 0 && (r.URL.Path == "/api/issue-records" || r.URL.Path == "/api/issue-records/groups" && r.URL.Query().Get("aggregate") != "insightCountsV1") {
		if read, ok := r.Context().Value(issueReadSnapshotKey{}).(*issueReadAttempt); ok && r.Method == http.MethodGet {
			ctx, err := read.WithIssueReleases(r.Context(), query)
			if err != nil {
				return data, query, err
			}
			*r = *r.WithContext(ctx)
		}
	}
	if value, ok := r.URL.Query()["groupValue"]; ok {
		v := ""
		if len(value) > 0 {
			v = value[0]
		}
		query.GroupValue = &v
	}
	// groupValues pages one group of several status IDs (a status shared by several team workflows).
	query.GroupValues = splitQueryValues(r.URL.Query().Get("groupValues"))
	root, err := decodeIssueQuery(r.URL.Query().Get("filter"))
	if err != nil {
		return data, query, store.ErrIssueQuery
	}
	query.Filter = root.storeFilter()
	if query.GroupBy == "labelGroup" {
		// labelGroupId: the label group whose labels the issues group by.
		query.GroupBy = "labels"
		if query.GroupLabelIDs, err = s.issueGroupLabelIDs(r.Context(), query.Workspace, r.URL.Query().Get("labelGroupId")); err != nil {
			return data, query, err
		}
	}
	if query.GroupBy == "cases" {
		// groupCases: [{"value": "…", "filter": <filter expression>}, …], the groups in order.
		cases, err := decodeIssueGroupCases(r.URL.Query().Get("groupCases"))
		if err != nil {
			return data, query, store.ErrIssueQuery
		}
		for _, item := range cases {
			query.GroupCases = append(query.GroupCases, store.IssueGroupCase{Value: item.Value, Filter: item.Filter.storeFilter()})
		}
	}
	return data, query, nil
}

func (node issueQueryNode) storeFilter() store.IssueFilter {
	result := store.IssueFilter{Field: node.Field, Operator: node.Operator, Values: node.values()}
	for _, child := range node.And {
		result.And = append(result.And, child.storeFilter())
	}
	for _, child := range node.Or {
		result.Or = append(result.Or, child.storeFilter())
	}
	if node.Not != nil {
		negated := node.Not.storeFilter()
		result.Not = &negated
	}
	return result
}

type issueGroupCaseNode struct {
	Value  string          `json:"value"`
	Filter json.RawMessage `json:"filter"`
}

type decodedIssueGroupCase struct {
	Value  string
	Filter issueQueryNode
}

func decodeIssueGroupCases(raw string) ([]decodedIssueGroupCase, error) {
	if strings.TrimSpace(raw) == "" || len(raw) > 256<<10 {
		return nil, store.ErrIssueQuery
	}
	var nodes []issueGroupCaseNode
	if err := json.Unmarshal([]byte(raw), &nodes); err != nil || len(nodes) == 0 || len(nodes) > store.MaxIssueGroupCases {
		return nil, store.ErrIssueQuery
	}
	cases := make([]decodedIssueGroupCase, len(nodes))
	for index, node := range nodes {
		filter, err := decodeIssueQuery(string(node.Filter))
		if err != nil {
			return nil, store.ErrIssueQuery
		}
		cases[index] = decodedIssueGroupCase{Value: node.Value, Filter: filter}
	}
	return cases, nil
}

func (s *server) listIssueRecords(w http.ResponseWriter, r *http.Request) {
	if connectionRequested(r) {
		s.listIssueRecordsConnection(w, r)
		return
	}
	metadata, query, err := s.issueRecordsQuery(r)
	if err != nil {
		issueRecordsErrorFor(w, r, err)
		return
	}
	query.Limit = listPageSize(r, query.Limit)
	query.Nested = r.URL.Query().Get("nested") == "true"
	page, err := s.store.QueryIssueRecords(r.Context(), query)
	if err != nil {
		issueRecordsErrorFor(w, r, err)
		return
	}
	page.Items, err = s.projectIssueRecordReferences(r, metadata, query, page.Items)
	if err != nil {
		issueRecordsErrorFor(w, r, err)
		return
	}
	if len(page.Descendants) > 0 {
		if page.Descendants, err = s.projectIssueRecordReferences(r, metadata, query, page.Descendants); err != nil {
			issueRecordsErrorFor(w, r, err)
			return
		}
	}
	if query.Summary && r.URL.Query().Get("includeViewerActivity") == "true" {
		ids := make([]string, 0, len(page.Items)+len(page.Descendants))
		for _, issue := range page.Items {
			ids = append(ids, issue.ID)
		}
		for _, issue := range page.Descendants {
			ids = append(ids, issue.ID)
		}
		page.ViewerActivity, err = s.store.IssueViewerActivity(r.Context(), query.Workspace, requestActor(s, r).ID, ids)
		if err != nil {
			issueRecordsErrorFor(w, r, err)
			return
		}
	}
	if r.URL.Query().Get("includeStatusHistory") == "true" {
		intervals, err := s.store.IssueInsightIntervals(r.Context(), query, page.Items, metadata.States)
		if err != nil {
			issueRecordsErrorFor(w, r, err)
			return
		}
		s.writeIssueRead(w, r, struct {
			store.IssueRecordPage
			StatusIntervals map[string][]store.IssueStatusInterval `json:"statusIntervals"`
		}{page, intervals})
		return
	}
	s.writeIssueRead(w, r, page)
}

func (s *server) issueRecordsBootstrap(w http.ResponseWriter, r *http.Request) {
	if s.store.BoundedMetadataEnabled() {
		s.issueRecordsBootstrapBounded(w, r)
		return
	}
	enterIssueBootstrapStage(r.Context(), telemetry.BootstrapRead)
	started := time.Now()
	data, ok := s.issueRecordsBootstrapData(w, r)
	if !ok {
		return
	}
	if err := omitPagedIssueBootstrapBodies(r, &data, nil); err != nil {
		issueRecordsErrorFor(w, r, err)
		return
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Add("Server-Timing", fmt.Sprintf("bootstrap;dur=%.2f", float64(time.Since(started).Microseconds())/1000))
	// Streamed: a large workspace's bootstrap is tens of MiB of JSON, which
	// writeJSON would hold in one buffer until the client has read it all.
	writeStreamedJSON(r.Context(), w, 200, data)
}

// omitPagedIssueBootstrapBodies leaves project descriptions and document
// bodies out of the route's default (paged) response; the project-list and
// issue-detail projections already leave them out. Chat reads the metadata in
// process through issueRecordsBootstrapData and keeps the bodies.
func omitPagedIssueBootstrapBodies(r *http.Request, data *domain.Bootstrap, chunks store.ResourceBodyChunks) error {
	if !pagedIssueBootstrapOmitsBodies(r) {
		return nil
	}
	return store.PagedIssueBootstrapBodies(r.Context(), data, chunks)
}

func pagedIssueBootstrapOmitsBodies(r *http.Request) bool {
	return !projectListBootstrapRequested(r) && r.Header.Get("X-Flow-Projection") != "issue-detail"
}

// issueRecordsBootstrapData is the viewer's workspace metadata the bootstrap
// returns; on failure it has written the error (ok false). Chat workflows read
// it in process (chat_authorization.go): a large workspace's bootstrap is many
// MiB of JSON.
func (s *server) issueRecordsBootstrapData(w http.ResponseWriter, r *http.Request) (domain.Bootstrap, bool) {
	key := workspaceKey(r)
	s.setChangeCursor(w, r, key)
	var data domain.Bootstrap
	if s.authDisabled {
		var ok bool
		data, ok = s.store.WorkspaceMetadataForRead(r.Context(), key)
		if !ok {
			writeError(w, 404, "workspace not found")
			return data, false
		}
		data.ViewerRole = "admin"
		if err := s.store.ApplyTeamDefaultFavorites(r.Context(), &data, data.Viewer.ID); err != nil {
			issueRecordsErrorFor(w, r, err)
			return data, false
		}
	} else {
		var err error
		data, err = s.store.PagedWorkspaceMetadata(r.Context(), key, authUser(r).ID)
		if err != nil {
			issueRecordsErrorFor(w, r, err)
			return data, false
		}
		store.OmitAdminPrivateTeamsFromDirectory(&data)
		filterBootstrapForAPIKey(&data, r)
	}
	data.IssueCollectionPaged = true
	data.CommentActions = nil
	s.filterCycleResources(r, &data)
	if err := s.filterPreferenceIssueTeams(r, &data); err != nil {
		issueRecordsErrorFor(w, r, err)
		return data, false
	}
	if projectListBootstrapRequested(r) {
		if err := s.projectListIssueBootstrap(r.Context(), &data); err != nil {
			issueRecordsErrorFor(w, r, err)
			return data, false
		}
	} else if r.Header.Get("X-Flow-Projection") == "issue-detail" {
		store.IssueDetailBootstrapProjection(&data)
	} else if err := s.store.PopulateReleaseProgress(r.Context(), &data); err != nil {
		issueRecordsErrorFor(w, r, err)
		return data, false
	}
	if err := s.decorateCycleCapacity(r.Context(), &data); err != nil {
		issueRecordsErrorFor(w, r, err)
		return data, false
	}
	if s.authDisabled && r.Header.Get(localStoreHeader) == localStoreShadowCapability {
		materializeDevelopmentMembers(&data)
	}
	sanitizeBootstrap(&data)
	s.applyCalendarAway(r.Context(), &data)
	s.hideUnreadableLoops(r, &data)
	s.applyLoopRunCounts(r.Context(), data.Workspace.URLKey, data.Loops)
	// Paged clients read project and initiative updates (with their comments
	// and reactions) from /api/pulse/feed and the per-project and
	// per-initiative update endpoints instead of the bootstrap.
	data.ProjectUpdates = map[string][]domain.ProjectUpdate{}
	data.InitiativeUpdates = map[string][]domain.InitiativeUpdate{}
	return data, true
}

func (s *server) createIssueRecord(w http.ResponseWriter, r *http.Request) {
	markCreateReceiptRefused(w)
	prepare := telemetry.Begin(r.Context(), telemetry.IssueCreatePrepare)
	defer func() { prepare.End() }()
	var input domain.IssueCreateInput
	if !peekRequestJSON(r, &input) {
		writeAuthorizationBodyError(w, r)
		return
	}
	if err := checkIssueTitle(strings.TrimSpace(input.Title)); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	metadata, query, err := s.issueRecordsQuery(r)
	if err != nil {
		issueRequestAccessError(w, r, err)
		return
	}
	// The middleware can retain a prior projection. Bind its workspace ID
	// before loading target rows. The transaction repeats the team check.
	user := authUser(r)
	credential, _ := r.Context().Value(authenticatedCredentialKey{}).(authenticatedCredential)
	cookie, cookieErr := r.Cookie(sessionCookieName)
	_, chat := chatIdentityFromRequest(r)
	if !s.authDisabled && !chat && r.Header.Get("Authorization") == "" && cookieErr == nil &&
		credential.apiKey == nil && credential.userID == user.ID && user.Active && !user.App && user.Via == nil && user.OAuthClientID == "" &&
		credential.sessionToken != "" && credential.sessionToken == cookie.Value {
		if retry, _ := r.Context().Value(authorizationRetryKey{}).(*authorizationRetry); retry != nil {
			if retry.createWorkspaceID != "" && retry.createWorkspaceID != metadata.Workspace.ID {
				issueRequestAccessError(w, r, store.ErrAuthForbidden)
				return
			}
			retry.createWorkspaceID = metadata.Workspace.ID
		}
		ctx, err := s.store.WithIssueCreateSession(r.Context(), query.Workspace, metadata.Workspace.ID, credential.sessionToken, input, allowedAuthenticationMethodPolicy)
		if err != nil {
			issueRequestAccessError(w, r, err)
			return
		}
		r = r.WithContext(ctx)
	}
	var release func()
	var installed *store.InstalledMetadataRead
	defer func() {
		if release != nil {
			finishIssueCreateRead(r.Context(), release)
		}
	}()
	if s.store.BoundedMetadataEnabled() {
		var ok bool
		metadata, installed, release, ok = s.boundedIssueCreateTargets(w, r, query.Workspace, input)
		if !ok {
			return
		}
	} else if !s.authDisabled {
		// The authorization built this projection a moment ago, before any
		// write (request_metadata.go); otherwise build it.
		var handedOff bool
		if metadata, handedOff = takeIssueWriteMetadata(r, query.Workspace, authUser(r).ID); !handedOff {
			metadata, err = s.store.PagedWorkspaceMetadata(r.Context(), query.Workspace, authUser(r).ID)
		}
		if err != nil {
			issueRecordsErrorFor(w, r, err)
			return
		}
	}
	if !s.store.BoundedMetadataEnabled() {
		filterBootstrapForAPIKey(&metadata, r)
	}
	// A workspace admin sees private teams they have not joined, but adds
	// issues to them only as a member.
	teamAllowed := func(id string) bool {
		return id == "" || slices.ContainsFunc(metadata.Teams, func(team domain.Team) bool { return team.ID == id }) && (s.authDisabled || teamContentVisible(metadata, id))
	}
	if !teamAllowed(input.TeamID) {
		writeError(w, 403, "Team is outside your workspace access")
		return
	}
	if !s.authorizeIssueAssignee(w, r, query.Workspace, metadata.Users, input.AssigneeID) {
		return
	}
	if input.ProjectID != nil && *input.ProjectID != "" && !slices.ContainsFunc(metadata.Projects, func(project domain.Project) bool { return project.ID == *input.ProjectID }) {
		writeError(w, 403, "Project is outside your teams")
		return
	}
	if input.CycleID != nil && *input.CycleID != "" && !slices.ContainsFunc(metadata.Cycles, func(cycle domain.Cycle) bool { return cycle.ID == *input.CycleID }) {
		writeError(w, 403, "Cycle is outside your teams")
		return
	}
	if input.TemplateID != "" {
		index := slices.IndexFunc(metadata.IssueTemplates, func(template domain.IssueTemplate) bool { return template.ID == input.TemplateID })
		if index < 0 {
			writeError(w, 403, "Template is outside your teams")
			return
		}
		for _, child := range metadata.IssueTemplates[index].SubIssues {
			if !teamAllowed(child.TeamID) {
				writeError(w, 403, "Template includes an inaccessible team")
				return
			}
		}
	}
	if input.ParentID != nil && *input.ParentID != "" {
		query.Filter = store.IssueFilter{Field: "id", Values: []string{*input.ParentID}}
		query.Archived = "all"
		query.Limit = 1
		page, err := s.store.QueryIssueRecords(r.Context(), query)
		if authorizationRetryAfter(err) > 0 {
			issueRecordsErrorFor(w, r, err)
			return
		}
		if err != nil || len(page.Items) == 0 {
			writeError(w, 403, "Parent issue is outside your teams")
			return
		}
	}
	// Preserve target access errors before reporting an invalid state. The
	// writer rechecks the team's workflow against its own snapshot. Inputs it
	// refuses before the state keep their own answer, and a keyed creation
	// first checks for an existing issue in the transaction.
	if installed != nil && input.StateID != nil && input.TeamID != "" && input.TemplateID == "" && strings.TrimSpace(input.Title) != "" &&
		input.DescriptionData == nil && input.DescriptionState == nil && input.ContentState == nil && store.IssueCreationKey(r.Context()) == "" {
		unknown, err := installed.UnknownIssueCreateState(r.Context(), input.TeamID, *input.StateID)
		if err != nil {
			issueRecordsError(w, err)
			return
		}
		if unknown {
			writeError(w, http.StatusBadRequest, "invalid input: unknown state")
			return
		}
	}
	prepare.End()
	prepare = telemetry.Timing{}
	if release != nil {
		finishIssueCreateRead(r.Context(), release)
		release = nil
	}
	s.createIssue(w, r.WithContext(store.WithIssueRecordMutations(r.Context())))
}

func finishIssueCreateRead(ctx context.Context, release func()) {
	defer telemetry.Begin(ctx, telemetry.RequestCleanup).End()
	release()
}

// searchIssueRecordIDs answers the list filters that match descriptions, which
// lean bootstrap records no longer carry: ids only, under the viewer's access.
func (s *server) searchIssueRecordIDs(w http.ResponseWriter, r *http.Request) {
	_, query, err := s.issueRecordsQuery(r)
	if err != nil {
		issueRecordsErrorFor(w, r, err)
		return
	}
	limit := query.Limit
	if limit < 1 {
		limit = maxPageSize
	}
	limit = listPageSize(r, limit)
	ids, truncated, err := s.store.SearchIssueIDs(r.Context(), query, r.URL.Query().Get("q"), limit)
	if err != nil {
		issueRecordsErrorFor(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ids": ids, "truncated": truncated})
}

// issueRecordGroupPoints is a group with its estimate point total
// (aggregate=estimatePoints); groups without one leave it out.
type issueRecordGroupPoints struct {
	store.IssueRecordGroup
	EstimatePoints *float64 `json:"estimatePoints,omitempty"`
}

func (s *server) listInsightCounts(w http.ResponseWriter, r *http.Request, q store.IssueRecordQuery) {
	p, err := url.ParseQuery(r.URL.RawQuery)
	slice, segment := p.Get("slice"), p.Get("segment")
	valid := err == nil && p.Get("groupBy") == "none" && slices.Contains([]string{"status", "statusType", "priority"}, slice) && (segment == "none" || segment == "priority")
	for key, values := range p {
		valid = valid && len(values) == 1
		switch key {
		case "aggregate", "groupBy", "slice", "segment", "teamId", "stateId", "projectId", "releaseId", "q", "filter":
		case "includeSubTeams", "hideEmptySlice", "hideEmptySegment":
			valid = valid && (values[0] == "true" || values[0] == "false")
		case "archived":
			valid = valid && (values[0] == "false" || values[0] == "all")
		default:
			valid = false
		}
	}
	if !valid {
		issueRecordsErrorFor(w, r, store.ErrIssueQuery)
		return
	}
	result, err := s.store.QueryInsightCounts(r.Context(), q, slice, segment, p.Get("hideEmptySlice") == "true", p.Get("hideEmptySegment") == "true")
	if err != nil {
		issueRecordsErrorFor(w, r, err)
		return
	}
	if result == nil {
		s.writeIssueRead(w, r, map[string]any{"kind": "insightCountsV1", "complete": false, "fallback": "pages"})
		return
	}
	s.writeIssueRead(w, r, result)
}

func (s *server) listIssueRecordGroups(w http.ResponseWriter, r *http.Request) {
	data, query, err := s.issueRecordsQuery(r)
	if err != nil {
		issueRecordsErrorFor(w, r, err)
		return
	}
	query.Nested = r.URL.Query().Get("nested") == "true"
	aggregate := r.URL.Query().Get("aggregate")
	if slices.Contains(r.URL.Query()["aggregate"], "insightCountsV1") {
		s.listInsightCounts(w, r.WithContext(store.WithDeliveryWorkspace(r.Context(), data.Workspace.ID)), query)
		return
	}
	if aggregate != "" && aggregate != "estimatePoints" {
		writeError(w, http.StatusBadRequest, "Unsupported aggregate")
		return
	}
	groups, err := s.store.QueryIssueGroups(r.Context(), query)
	if err == nil {
		groups, err = s.orderIssueRecordGroups(r.Context(), query, groups)
	}
	if err != nil {
		issueRecordsErrorFor(w, r, err)
		return
	}
	if aggregate == "" {
		s.writeIssueRead(w, r, map[string]any{"groups": groups})
		return
	}
	points, err := s.store.QueryIssueGroupEstimatePoints(r.Context(), query)
	if err != nil {
		issueRecordsErrorFor(w, r, err)
		return
	}
	result := make([]issueRecordGroupPoints, len(groups))
	for index, group := range groups {
		result[index].IssueRecordGroup = group
		if total, ok := points[group.Value]; ok {
			result[index].EstimatePoints = &total
		}
	}
	s.writeIssueRead(w, r, map[string]any{"groups": result})
}

func (s *server) issueRecordProjectSummary(w http.ResponseWriter, r *http.Request) {
	_, query, err := s.issueRecordsQuery(r)
	if err != nil {
		issueRecordsErrorFor(w, r, err)
		return
	}
	if len(query.ProjectIDs) != 1 {
		writeError(w, http.StatusNotFound, "project not found")
		return
	}
	metadata, err := s.store.IssueReferenceMetadata(r.Context(), query, []domain.Issue{{Project: &domain.ProjectSummary{ID: query.ProjectIDs[0]}}})
	if err != nil {
		issueRecordsErrorFor(w, r, err)
		return
	}
	if len(metadata.Projects) == 0 {
		writeError(w, http.StatusNotFound, "project not found")
		return
	}
	summary, err := s.store.QueryIssueRecordSummary(r.Context(), query)
	if err != nil {
		issueRecordsErrorFor(w, r, err)
		return
	}
	s.writeIssueRead(w, r, summary)
}

func (s *server) getIssueRecord(w http.ResponseWriter, r *http.Request) {
	cost := measureIssueDetail(r)
	metadata, query, err := s.issueRecordsQuery(r)
	if err != nil {
		issueRecordsErrorFor(w, r, err)
		return
	}
	cost.mark()
	id := r.PathValue("id")
	issue, err := s.store.AuthorizedIssueRecord(r.Context(), query, id)
	if err != nil {
		issueDetailReadError(w, err)
		return
	}
	cost.mark()
	items, err := s.projectIssueRecordReferences(r, metadata, query, []domain.Issue{issue})
	if err != nil {
		issueRecordsErrorFor(w, r, err)
		return
	}
	cost.finish()
	s.writeIssueRead(w, r, items[0])
}

// issuePatchTarget reads the full row after the point policy has resolved
// the path. Only an unfiltered PATCH can replace the collection predicate
// with a walk up the target's ancestors. Keep the live row's permissions
// even when an older cached copy has the same version.
func (s *server) issuePatchTarget(r *http.Request, query store.IssueRecordQuery, id string) (store.IssueRecordPage, error) {
	read, _ := r.Context().Value(boundedIssueWriteAuthorizationContext{}).(*store.IssueWriteAuthorizationRead)
	if !read.HasPointPolicy() || s.authDisabled || !boundedIssuePointPatchRequest(r) ||
		query.Access == nil || query.Access.Admin || query.Access.UserID == "" ||
		read.Data.Workspace.URLKey != query.Workspace || read.Data.Viewer.ID != query.Access.UserID ||
		!slices.ContainsFunc(read.Data.Issues, func(issue domain.Issue) bool { return issue.ID == id }) {
		return s.store.QueryIssueRecords(r.Context(), query)
	}
	issue, err := s.store.AuthorizedIssueRecordByID(r.Context(), query, id)
	if errors.Is(err, sql.ErrNoRows) {
		// The caller retains the original identifier and alias fallback.
		return store.IssueRecordPage{}, nil
	}
	if err != nil {
		return store.IssueRecordPage{}, err
	}
	return store.IssueRecordPage{Items: []domain.Issue{issue}, Total: -1}, nil
}

func (s *server) updateIssueRecord(w http.ResponseWriter, r *http.Request) {
	if admitted := writeAdmissionFrom(r.Context()); admitted != nil && admitted.issueUpdate != nil {
		plan := admitted.issueUpdate
		admitted.issueUpdate = nil
		ctx := r.Context()
		if plan.mutationKey != "" {
			ctx = store.WithChatMutationKey(ctx, plan.mutationKey)
		}
		if s.commitIssueUpdate(w, r, ctx, plan) {
			return
		}
		// Collections stored in the workspace root need the installed copy,
		// and the writer that has no admitted authority.
		*r = *r.WithContext(store.WithWriteAuthority(r.Context(), nil))
		if !s.authorizeInstalledWrite(w, r) {
			return
		}
	}
	var input domain.IssueUpdateInput
	if !peekStrictRequestJSON(r, &input) || !checkIssueSetEdit(w, r, &input) || !checkIssueUpdateInput(w, input) {
		writeAuthorizationBodyError(w, r)
		return
	}
	_, query, err := s.issueRecordsQuery(r)
	if err != nil {
		issueRequestAccessError(w, r, err)
		return
	}
	ctx, ok := s.localStoreIssueWriteContext(w, r, query.Workspace)
	if !ok {
		return
	}
	plan := s.prepareIssueUpdate(w, r, input, r.PathValue("id"), store.ChatMutationKey(ctx) == "")
	if plan == nil {
		return
	}
	defer plan.release()
	s.commitIssueUpdate(w, r, ctx, plan)
}

func checkIssueUpdateInput(w http.ResponseWriter, input domain.IssueUpdateInput) bool {
	// The legacy route shares the field-level precondition, checked against
	// change history under the issue lock in UpdateIssueRecord.
	if len(input.DocumentUpdateIDs) > 10_000 || slices.ContainsFunc(input.DocumentUpdateIDs, func(id string) bool { return len(id) > 191 }) {
		writeError(w, http.StatusBadRequest, "Too many document updates")
		return false
	}
	if input.Title != nil {
		if err := checkIssueTitle(strings.TrimSpace(*input.Title)); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return false
		}
	}
	return true
}

// issueUpdatePlan is what an update reads before it writes. An admitted write
// reads it in the snapshot that authorized it.
type issueUpdatePlan struct {
	mutationKey string
	id          string
	input       domain.IssueUpdateInput
	metadata    domain.Bootstrap
	query       store.IssueRecordQuery
	before      domain.Issue
	related     []string
	references  *issueReferenceProjection
	release     func()
}

func issueUpdateTarget(s *server, r *http.Request) string {
	var input domain.IssueUpdateInput
	if !boundedIssuePointPatchRequest(r) || !peekStrictRequestJSON(r, &input) {
		return ""
	}
	_, id, _, _ := issuePathReference(r.URL.Path)
	return id
}

// issueUpdateGrant runs the ordinary resource check on the snapshot's rows.
func issueUpdateGrant(s *server, r *http.Request, admitted *writeAdmission) (bool, error) {
	data, err := s.boundedIssueRecordAuthorizationMetadata(r)
	if err != nil {
		return false, err
	}
	if data.Workspace.ID != admitted.workspaceID {
		return false, nil
	}
	*r = *r.WithContext(context.WithValue(r.Context(), issueRecordAuthorizationKey{}, &issueRecordAuthorization{path: r.URL.Path, workspace: admitted.workspace, userID: admitted.actor, data: data}))
	return s.resourceAllowedLegacy(r, admitted.workspace, admitted.actor), nil
}

func prepareAdmittedIssueUpdate(s *server, w http.ResponseWriter, r *http.Request, admitted *writeAdmission) bool {
	var input domain.IssueUpdateInput
	if !peekStrictRequestJSON(r, &input) {
		writeAuthorizationBodyError(w, r)
		return false
	}
	if !checkIssueSetEdit(w, r, &input) || !checkIssueUpdateInput(w, input) {
		return false
	}
	bound := r.WithContext(context.WithValue(r.Context(), writeAdmissionKey{}, admitted))
	ctx, ok := s.localStoreIssueWriteContext(w, bound, admitted.workspace)
	if !ok {
		return false
	}
	_, id, _, _ := issuePathReference(r.URL.Path)
	key := store.ChatMutationKey(ctx)
	admitted.issueUpdate = s.prepareIssueUpdate(w, r, input, id, key == "")
	if admitted.issueUpdate == nil {
		return false
	}
	admitted.issueUpdate.mutationKey = key
	return true
}

// prepareIssueUpdate returns nil when it has written the response. The caller
// releases the plan's metadata.
func (s *server) prepareIssueUpdate(w http.ResponseWriter, r *http.Request, input domain.IssueUpdateInput, id string, answerNoop bool) (plan *issueUpdatePlan) {
	metadata, query, err := s.issueRecordsQuery(r)
	if err != nil {
		issueRequestAccessError(w, r, err)
		return nil
	}
	query.Filter = store.IssueFilter{Field: "id", Values: []string{id}}
	query.Limit = 1
	query.Archived = "all"
	page, err := s.issuePatchTarget(r, query, id)
	if err != nil {
		issueRecordsErrorFor(w, r, err)
		return nil
	}
	if len(page.Items) == 0 {
		// The path may name the issue by its identifier, or by one it had
		// before it moved to another team.
		resolved, resolveErr := s.store.AuthorizedIssueRecordID(r.Context(), query, id)
		if authorizationRetryAfter(resolveErr) > 0 {
			issueRecordsErrorFor(w, r, resolveErr)
			return nil
		}
		if resolveErr == nil && resolved != id {
			id = resolved
			query.Filter = store.IssueFilter{Field: "id", Values: []string{id}}
			if page, err = s.store.QueryIssueRecords(r.Context(), query); err != nil {
				issueRecordsErrorFor(w, r, err)
				return nil
			}
		}
	}
	if len(page.Items) == 0 {
		writeError(w, 404, "issue not found")
		return nil
	}
	if !s.authDisabled && issuePermissionRank(issueRole(s, metadata, page.Items[0])) < issuePermissionRank("editor") {
		writeError(w, http.StatusForbidden, issueEditForbiddenMessage)
		return nil
	}
	if input.ExpectedVersion == nil && answerNoop && r.Context().Value(agentIssueReplayKey{}) == nil && issueUpdateIsNoopWithSettings(metadata.TeamSettings, page.Items[0], input) {
		// grantWrite validates a pinned result after releasing the snapshot.
		_, pinned := r.Context().Value(issueReadSnapshotKey{}).(*issueReadAttempt)
		if read, _ := r.Context().Value(boundedIssueWriteAuthorizationContext{}).(*store.IssueWriteAuthorizationRead); !pinned && read.HasPointPolicy() {
			if err := s.validateReadCredential(r); err != nil {
				issueRecordsErrorFor(w, r, err)
				return nil
			}
			if err := read.ValidatePointPolicy(r.Context()); err != nil {
				if !deferAuthorizationRetry(r, err) {
					issueRecordsErrorFor(w, r, err)
				}
				return nil
			}
		}
		projected, projectionErr := s.projectIssueRecordReferences(r, metadata, query, []domain.Issue{page.Items[0]})
		if projectionErr != nil {
			issueRecordsErrorFor(w, r, projectionErr)
			return nil
		}
		writeJSON(w, http.StatusOK, projected[0])
		return nil
	}
	release := func() {}
	if s.store.BoundedMetadataEnabled() {
		// The same projection and destination checks over one installed
		// generation, without the complete workspace.
		if s.authDisabled {
			filterBootstrapForAPIKey(&metadata, r)
			if !s.boundedIssueUpdatePresence(w, r, query.Workspace, input) {
				return nil
			}
		} else {
			var ok bool
			if metadata, release, ok = s.boundedIssueUpdateTargets(w, r, query.Workspace, input); !ok {
				return nil
			}
			defer func() {
				if plan == nil {
					release()
				}
			}()
		}
	} else {
		if !s.authDisabled {
			// The authorization built this projection a moment ago, before any
			// write (request_metadata.go); otherwise build it.
			var handedOff bool
			if metadata, handedOff = takeIssueWriteMetadata(r, query.Workspace, authUser(r).ID); !handedOff {
				// The checks below read the viewer policy and the project and
				// cycle the input names (issue #244).
				var projectIDs, cycleIDs []string
				if input.ProjectID != nil && *input.ProjectID != "" {
					projectIDs = []string{*input.ProjectID}
				}
				if input.CycleID != nil && *input.CycleID != "" {
					cycleIDs = []string{*input.CycleID}
				}
				err = store.ErrLegacyIssueAuthorizationUnscoped
				if !completeIssueWriteReads.Load() {
					metadata, err = s.store.LegacyIssueWriteAuthorization(r.Context(), query.Workspace, authUser(r).ID, projectIDs, cycleIDs)
				}
				if errors.Is(err, store.ErrLegacyIssueAuthorizationUnscoped) {
					if err = acquireIssueAuthorizationProjection(r); err == nil {
						metadata, err = s.store.PagedWorkspaceMetadata(r.Context(), query.Workspace, authUser(r).ID)
					}
				}
			}
			if err != nil {
				issueRecordsErrorFor(w, r, err)
				return nil
			}
		}
		filterBootstrapForAPIKey(&metadata, r)
		if input.ProjectID != nil && *input.ProjectID != "" && !slices.ContainsFunc(metadata.Projects, func(project domain.Project) bool { return project.ID == *input.ProjectID }) {
			writeError(w, 403, "Project is outside your teams")
			return nil
		}
		if input.CycleID != nil && *input.CycleID != "" && !slices.ContainsFunc(metadata.Cycles, func(cycle domain.Cycle) bool { return cycle.ID == *input.CycleID }) {
			writeError(w, 403, "Cycle is outside your teams")
			return nil
		}
		if !s.authorizeIssueAssignee(w, r, query.Workspace, metadata.Users, input.AssigneeID) {
			return nil
		}
	}
	if input.TeamID != nil && *input.TeamID != page.Items[0].Team.ID {
		// A team move needs access to the target team too (and a new number
		// from the workspace sequence).
		if message := issueTeamMoveForbidden(s, metadata, *input.TeamID); message != "" {
			writeError(w, http.StatusForbidden, message)
			return nil
		}
	}
	extra := []string{}
	if input.ParentID != nil && *input.ParentID != "" {
		parentQuery := query
		parentQuery.Filter = store.IssueFilter{Field: "id", Values: []string{*input.ParentID}}
		parent, err := s.store.QueryIssueRecords(r.Context(), parentQuery)
		if authorizationRetryAfter(err) > 0 {
			issueRecordsErrorFor(w, r, err)
			return nil
		}
		if err != nil || len(parent.Items) == 0 {
			writeError(w, 403, "Parent issue is outside your teams")
			return nil
		}
		extra = append(extra, *input.ParentID)
	}
	if input.StateID != nil {
		stateTeamID := page.Items[0].Team.ID
		if input.TeamID != nil && *input.TeamID != "" {
			stateTeamID = *input.TeamID
		}
		for _, direction := range []string{"asc", "desc"} {
			boundary, err := s.store.QueryIssueRecords(r.Context(), store.IssueRecordQuery{Workspace: query.Workspace, TeamIDs: []string{stateTeamID}, StateIDs: []string{*input.StateID}, Sort: "sortOrder", Direction: direction, Archived: "all", Limit: 1})
			if err != nil {
				issueRecordsErrorFor(w, r, err)
				return nil
			}
			if len(boundary.Items) > 0 {
				extra = append(extra, boundary.Items[0].ID)
			}
		}
	}
	// Resolve the references the receipt can expose before writing. A
	// concurrent edit can introduce other references, which we omit unless
	// this request already established their visibility.
	before := page.Items[0]
	var references *issueReferenceProjection
	if !input.EditsLabels() {
		references, err = s.loadIssueReferenceProjection(r.Context(), query, before, issueUpdateReferenceTargets(input))
	}
	if err != nil {
		issueRecordsErrorFor(w, r, err)
		return nil
	}
	if err := s.decorateAgentSessionStates(r.Context(), query.Workspace, page.Items[:1]); err != nil {
		issueRecordsErrorFor(w, r, err)
		return nil
	}
	return &issueUpdatePlan{id: id, input: input, metadata: metadata, query: query, before: page.Items[0], related: extra, references: references, release: release}
}

// answerIssueUpdateRefusal answers what respondMutation would call an internal
// error: an update that was refused with nothing written.
func answerIssueUpdateRefusal(w http.ResponseWriter, r *http.Request, err error) bool {
	switch {
	case storeBusyRetryAfter(err) > 0:
		return false // An outage says nothing about the issue.
	case errors.Is(err, store.ErrAuthForbidden), errors.Is(err, store.ErrResourceAccessChanged), errors.Is(err, store.ErrIssueQuery):
		issueRecordsErrorFor(w, r, err)
	case errors.Is(err, store.ErrRecordJournalUnavailable):
		// The journal is being rebuilt or switched.
		(&metadataReadGate{}).busy(w, busyDeadlineRetryAfter)
	case errors.Is(err, sql.ErrNoRows):
		writeError(w, http.StatusNotFound, "issue not found") // Deleted since it was read.
	default:
		return false
	}
	return true
}

// commitIssueUpdate returns false only when an admitted write needs the
// installed workspace. Nothing is written then, nor answered.
func (s *server) commitIssueUpdate(w http.ResponseWriter, r *http.Request, ctx context.Context, plan *issueUpdatePlan) bool {
	id, input, metadata, query, before := plan.id, plan.input, plan.metadata, plan.query, plan.before
	if input.TeamID != nil && *input.TeamID != before.Team.ID {
		ctx = store.WithIssueRenumbering(ctx)
	}
	mutationScope := store.IssueMutationScope{RelatedIDs: plan.related, IncludeFamily: input.StateID != nil || input.ParentID != nil, Payload: input}
	if before.ParentID != nil {
		mutationScope.KnownParentID = *before.ParentID
	}
	var rebaseVersion int64
	if r.Header.Get("X-Flow-Local-Mutation") != "" {
		mutationScope.RebaseVersion = &rebaseVersion
	}
	if input.ParentID != nil {
		mutationScope.NewParentID = *input.ParentID
	}
	var pendingEmail bool
	ctx, postCommit := store.WithPostCommitPlan(ctx, "issue.updated")
	updated, err := s.store.UpdateIssueRecord(ctx, query.Workspace, id, input.ExpectedVersion, mutationScope, func(data *domain.Bootstrap, issue *domain.Issue) error {
		postCommit.Reset()
		pendingEmail = false
		accessData := metadata
		accessData.Issues = data.Issues
		if issuePermissionRank(issueRole(s, accessData, *issue)) < issuePermissionRank("editor") {
			return store.ErrAuthForbidden
		}
		input := plan.input
		if replay, ok := ctx.Value(agentLabelReplayKey{}).(*agentLabelReplay); ok {
			replay.filter(data, issue, &input)
		}
		if input.ExpectedDocumentVersion != nil {
			var version int64
			if issue.DocumentContent != nil {
				version = issue.DocumentContent.Version
			}
			if version != *input.ExpectedDocumentVersion {
				return store.ErrIssueVersion
			}
		}
		normalized, _ := ctx.Value(agentIssueReplayKey{}).(*bool)
		if issueUpdateIsNoopWithSettings(data.TeamSettings, *issue, input) && (normalized == nil || issueUpdateIsNoop(*issue, input)) {
			return store.ErrNoMutation
		}
		previousDocumentID := "document_content_" + issue.ID
		if issue.DocumentContent != nil {
			previousDocumentID = firstNonEmpty(issue.DocumentContent.ID, previousDocumentID)
		}
		if err := refuseNewFormerMemberDescriptionMentions(data, issue, input); err != nil {
			return err
		}
		changes, err := applyUpdate(data, issue, input, &query)
		if err != nil {
			return err
		}
		if normalized != nil && (input.Estimate != nil && !sameEstimate(issue.Estimate, *input.Estimate) || input.CycleID != nil && optionalID(issue.CycleID) != *input.CycleID) {
			*normalized = true
			return errConflict
		}
		if len(changes) == 0 && len(input.DocumentUpdateIDs) == 0 {
			return store.ErrNoMutation
		}
		issue.UpdatedAt = time.Now().UTC()
		applySLARules(data, issue, issue.UpdatedAt)
		activity := appendIssueUpdateActivity(data, id, changes)
		pendingEmail = appendIssueNotifications(data, *issue, activity, nil, postCommit)
		s.stageTriageWork(postCommit, r, data, []domain.Issue{*issue})
		stageIssueCollaborationWork(postCommit, query.Workspace, *issue, previousDocumentID, input.DocumentUpdateIDs)
		return nil
	})
	if err == nil && pendingEmail {
		s.queueNotificationEmails(query.Workspace)
	}
	if errors.Is(err, store.ErrIssueWriteShape) {
		return false
	}
	if s.restartWrite(r, err) || deferAuthorizationRetry(r, err) {
		return true
	}
	// Project the resolved labels once, including choices committed since admission.
	if input.EditsLabels() && (err == nil || errors.Is(err, store.ErrIssueVersion)) {
		if err == nil {
			readCtx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 2*time.Second)
			defer cancel()
			r = r.WithContext(readCtx)
		}
		var readErr error
		if plan.references, readErr = s.loadIssueReferenceProjection(r.Context(), query, updated); readErr != nil {
			if err == nil {
				writeUnconfirmed(w, readErr)
			} else {
				issueRecordsErrorFor(w, r, readErr)
			}
			return true
		}
	}
	if errors.Is(err, store.ErrIssueVersion) {
		if updated.AgentSessionID == before.AgentSessionID {
			updated.AgentSessionState = before.AgentSessionState
		}
		plan.references.apply(&updated, query)
		writeVersionConflict(w, updated)
		return true
	}
	if answerIssueUpdateRefusal(w, r, err) {
		return true
	}
	if err == nil && rebaseVersion > 0 {
		w.Header().Set("X-Flow-Local-Rebase-Version", strconv.FormatInt(rebaseVersion, 10))
	}
	if updated.AgentSessionID == before.AgentSessionID {
		updated.AgentSessionState = before.AgentSessionState
	}
	if err == nil && updated.Version == before.Version && input.ExpectedVersion == nil && issueUpdateIsNoop(before, input) {
		// An edit that changes nothing answers like a read, with usage counts.
		for i := range updated.Labels {
			if j := slices.IndexFunc(before.Labels, func(label domain.IssueLabel) bool { return label.ID == updated.Labels[i].ID }); j >= 0 {
				updated.Labels[i].IssueCount = before.Labels[j].IssueCount
			}
		}
	}
	plan.references.apply(&updated, query)
	respondMutation(w, err, http.StatusOK, updated)
	return true
}

func (s *server) getIssueRecordContext(w http.ResponseWriter, r *http.Request) {
	metadata, query, err := s.issueRecordsQuery(r)
	if err != nil {
		issueRecordsErrorFor(w, r, err)
		return
	}
	issue, err := s.store.AuthorizedIssueRecord(r.Context(), query, r.PathValue("id"))
	if err != nil {
		issueDetailReadError(w, err)
		return
	}
	items, err := s.projectIssueRecordReferences(r, metadata, query, []domain.Issue{issue})
	if err != nil {
		issueRecordsErrorFor(w, r, err)
		return
	}
	issue = items[0]
	history, err := s.store.IssueHistoryPage(r.Context(), query.Workspace, issue.ID, r.URL.Query().Get("commentsCursor"), r.URL.Query().Get("activitiesCursor"))
	if err != nil {
		issueRecordsErrorFor(w, r, err)
		return
	}
	ids := []string{}
	if issue.ParentID != nil {
		ids = append(ids, *issue.ParentID)
	}
	ids = append(ids, issue.SubIssueIDs...)
	if len(ids) > 1000 {
		ids = ids[:1000]
	}
	related := []domain.Issue{}
	if len(ids) > 0 {
		query.Filter = store.IssueFilter{Field: "id", Values: ids}
		query.Limit = 500
		result, err := s.store.QueryIssueRecords(r.Context(), query)
		if err != nil {
			issueRecordsErrorFor(w, r, err)
			return
		}
		related, err = s.projectIssueRecordReferences(r, metadata, query, result.Items)
		if err != nil {
			issueRecordsErrorFor(w, r, err)
			return
		}
	}
	s.writeIssueRead(w, r, map[string]any{"issue": issue, "relatedIssues": related, "comments": history.Comments, "activities": history.Activities, "commentsCursor": history.CommentsCursor, "activitiesCursor": history.ActivitiesCursor})
}

func (s *server) projectIssueRecordReferences(r *http.Request, metadata domain.Bootstrap, query store.IssueRecordQuery, issues []domain.Issue) ([]domain.Issue, error) {
	if err := s.decorateAgentSessionStates(r.Context(), firstNonEmpty(query.Workspace, metadata.Workspace.URLKey), issues); err != nil {
		return nil, err
	}
	projection, err := s.loadIssueReferenceProjection(r.Context(), query, issues...)
	if err != nil {
		return nil, err
	}
	for i := range issues {
		projection.apply(&issues[i], query)
	}
	return issues, nil
}

func issueUpdateReferenceTargets(input domain.IssueUpdateInput) domain.Issue {
	added := domain.Issue{ParentID: input.ParentID, CycleID: input.CycleID}
	if input.ProjectID != nil && *input.ProjectID != "" {
		added.Project = &domain.ProjectSummary{ID: *input.ProjectID}
	}
	if input.LabelIDs != nil {
		for _, id := range *input.LabelIDs {
			added.Labels = append(added.Labels, domain.IssueLabel{ID: id})
		}
	}
	return added
}

type issueReferenceProjection struct {
	issues, projects, labels, teams, cycles map[string]bool
}

func (s *server) loadIssueReferenceProjection(ctx context.Context, query store.IssueRecordQuery, issues ...domain.Issue) (*issueReferenceProjection, error) {
	if (query.Access == nil || query.Access.Admin) && query.AllowedTeamIDs == nil {
		return nil, nil
	}
	metadata, err := s.store.IssueReferenceMetadata(ctx, query, issues)
	if err != nil {
		return nil, err
	}
	ids := []string{}
	for _, issue := range issues {
		if issue.ParentID != nil {
			ids = append(ids, *issue.ParentID)
		}
		ids = append(ids, issue.SubIssueIDs...)
		for _, relation := range issue.Relations {
			ids = append(ids, relation.IssueID, relation.RelatedIssueID)
		}
		ids = append(ids, issue.SuggestedDuplicateIDs...)
		ids = append(ids, issue.SuggestedRelatedIDs...)
	}
	visible, err := s.store.VisibleIssueRecordIDs(ctx, query, ids)
	if err != nil {
		return nil, err
	}
	projects, labels, teams, cycles := map[string]bool{}, map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, project := range metadata.Projects {
		projects[project.ID] = true
	}
	for _, team := range metadata.Teams {
		teams[team.ID] = true
	}
	for _, label := range metadata.Labels {
		labels[label.ID] = true
	}
	for _, cycle := range metadata.Cycles {
		cycles[cycle.ID] = true
	}
	return &issueReferenceProjection{issues: visible, projects: projects, labels: labels, teams: teams, cycles: cycles}, nil
}

func (p *issueReferenceProjection) apply(issue *domain.Issue, query store.IssueRecordQuery) {
	if p != nil {
		if query.AllowedTeamIDs != nil {
			allowed := func(id string) bool { return slices.Contains(query.AllowedTeamIDs, id) }
			for _, user := range []*domain.User{&issue.Creator, issue.Assignee, issue.Delegate} {
				if user != nil {
					store.RedactUserTeams(user, allowed)
				}
			}
		}
		if query.AllowedTeamIDs != nil && issue.CycleID != nil && !p.cycles[*issue.CycleID] {
			issue.CycleID = nil
		}
		if issue.ParentID != nil && !p.issues[*issue.ParentID] {
			issue.ParentID = nil
		}
		issue.SubIssueIDs = slices.DeleteFunc(issue.SubIssueIDs, func(id string) bool { return !p.issues[id] })
		issue.Relations = slices.DeleteFunc(issue.Relations, func(relation domain.IssueRelation) bool {
			if query.AllowedTeamIDs == nil {
				return !p.issues[relation.RelatedIssueID]
			}
			return relation.IssueID != "" && relation.IssueID != issue.ID && !p.issues[relation.IssueID] || relation.RelatedIssueID != issue.ID && !p.issues[relation.RelatedIssueID]
		})
		issue.Labels = slices.DeleteFunc(issue.Labels, func(label domain.IssueLabel) bool { return !p.labels[label.ID] })
		if query.AllowedTeamIDs != nil {
			// Embedded label counters come from the owner's workspace, not
			// this credential's issue projection.
			for i := range issue.Labels {
				issue.Labels[i].IssueCount = 0
			}
		}
		// Suggestion targets the viewer cannot see are not disclosed.
		issue.SuggestedLabelIDs = slices.DeleteFunc(issue.SuggestedLabelIDs, func(id string) bool { return !p.labels[id] })
		issue.SuggestedProjectIDs = slices.DeleteFunc(issue.SuggestedProjectIDs, func(id string) bool { return !p.projects[id] })
		issue.SuggestedTeamIDs = slices.DeleteFunc(issue.SuggestedTeamIDs, func(id string) bool { return !p.teams[id] })
		issue.SuggestedDuplicateIDs = slices.DeleteFunc(issue.SuggestedDuplicateIDs, func(id string) bool { return !p.issues[id] })
		issue.SuggestedRelatedIDs = slices.DeleteFunc(issue.SuggestedRelatedIDs, func(id string) bool { return !p.issues[id] })
		if issue.Project != nil && !p.projects[issue.Project.ID] {
			issue.Project = nil
			issue.ProjectMilestoneID = nil
		}
	}
}

// issueEditForbiddenMessage is the refusal of a change to an issue the caller can see but not edit (a public team's
// issue for someone outside the team, a viewer share). It names the real reason rather than workspace access, so
// people and agents relaying it say what was refused.
const issueEditForbiddenMessage = "You can view this issue but don't have permission to edit it"

func issueRecordsError(w http.ResponseWriter, err error) {
	issueRecordsErrorFor(w, nil, err)
}

func (s *server) authorizeIssueAssignee(w http.ResponseWriter, r *http.Request, workspace string, users []domain.User, assignee *string) bool {
	if assignee == nil || *assignee == "" {
		return true
	}
	known, err := s.workspacePersonKnown(r.Context(), workspace, users, *assignee)
	if err != nil {
		issueRequestAccessError(w, r, err)
		return false
	}
	if !known {
		writeError(w, http.StatusForbidden, "Assignee is outside this workspace")
	}
	return known
}

// issueRecordsErrorFor classifies retryable errors and logs the cause without
// including the error text or request data.
func issueRecordsErrorFor(w http.ResponseWriter, r *http.Request, err error) {
	if store.MayHaveCommitted(err) {
		writeUnconfirmed(w, err)
		return
	}
	if err == nil || errors.Is(err, context.Canceled) {
		return
	}
	if errors.Is(err, store.ErrIssueQuery) {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	// A policy source that moved during resolution is retryable (below), not
	// a denial, although it also matches ErrAuthForbidden.
	retryAfter := storeBusyRetryAfter(err)
	if errors.Is(err, store.ErrResourceAccessChanged) {
		noteWriteRefusal(w, err)
		retryAfter = authorizationRetryAfter(err)
	} else if !errors.Is(err, store.ErrDatabaseWriteBusy) && errors.Is(err, store.ErrAuthForbidden) && !errors.Is(err, store.ErrEventAccessStale) {
		writeError(w, http.StatusForbidden, "You don't have access to this workspace")
		return
	}
	if r == nil {
		r = apiErrorRequest(w)
	}
	if retryAfter == 0 {
		retryAfter, _ = retryableBusy(err)
	}
	if r != nil {
		level := slog.LevelError
		if retryAfter > 0 {
			level = slog.LevelWarn
		}
		attrs := []any{"request_id", serverRequestIDFrom(r.Context()), "cause", requestErrorCode(err), "retry_after", retryAfter}
		if budget := workBudgetLogAttrs(err); budget != nil {
			// The handler's own reads, after authorization admitted the request.
			attrs = append(append(attrs, "phase", "handler"), budget...)
		}
		slog.Log(r.Context(), level, "issue query failed", attrs...)
	}
	if retryAfter > 0 {
		(&metadataReadGate{}).busy(w, retryAfter)
		return
	}
	writeStoreFailure(w, err, internalErrorMessage)
}

func optionalID(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func sameStringSet(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	counts := map[string]int{}
	for _, id := range left {
		counts[id]++
	}
	for _, id := range right {
		if counts[id] == 0 {
			return false
		}
		counts[id]--
	}
	return true
}

func sameEstimate(current *float64, requested float64) bool {
	if requested == -1 {
		return current == nil
	}
	return current != nil && *current == requested
}

// A move applies the destination's rules after validating the new team.
func normalizeZeroEstimate(settings map[string]domain.TeamSettings, issue *domain.Issue, input *domain.IssueUpdateInput) {
	if input.Estimate == nil || *input.Estimate != 0 || sameEstimate(issue.Estimate, 0) {
		return
	}
	if (input.TeamID == nil || *input.TeamID == issue.Team.ID) && !domain.EffectiveEstimates(settings, issue.Team.ID).EstimateAllowZero {
		input.Estimate = new(-1.0)
	}
}

func issueUpdateIsNoopWithSettings(settings map[string]domain.TeamSettings, issue domain.Issue, input domain.IssueUpdateInput) bool {
	normalizeZeroEstimate(settings, &issue, &input)
	return issueUpdateIsNoop(issue, input)
}

func issueUpdateIsNoop(issue domain.Issue, input domain.IssueUpdateInput) bool {
	if input.Description != nil || input.DescriptionState != nil || input.DescriptionData != nil || input.ContentState != nil || input.ExpectedDocumentVersion != nil || len(input.DocumentUpdateIDs) > 0 {
		return false
	}
	if input.Title != nil && strings.TrimSpace(*input.Title) != issue.Title {
		return false
	}
	if input.TeamID != nil && *input.TeamID != issue.Team.ID {
		return false
	}
	if input.StateID != nil && *input.StateID != issue.State.ID {
		return false
	}
	if input.Priority != nil && *input.Priority != issue.Priority {
		return false
	}
	if input.Estimate != nil && !sameEstimate(issue.Estimate, *input.Estimate) {
		return false
	}
	if input.AssigneeID != nil {
		current := ""
		if issue.Assignee != nil {
			current = issue.Assignee.ID
		}
		if current != *input.AssigneeID {
			return false
		}
	}
	if input.DelegateID != nil {
		current := ""
		if issue.Delegate != nil {
			current = issue.Delegate.ID
		}
		if current != *input.DelegateID {
			return false
		}
	}
	if input.ProjectID != nil {
		current := ""
		if issue.Project != nil {
			current = issue.Project.ID
		}
		if current != *input.ProjectID {
			return false
		}
	}
	if input.ProjectMilestoneID != nil && *input.ProjectMilestoneID != optionalID(issue.ProjectMilestoneID) {
		return false
	}
	if input.CycleID != nil && *input.CycleID != optionalID(issue.CycleID) {
		return false
	}
	if input.DueDate != nil && *input.DueDate != optionalID(issue.DueDate) {
		return false
	}
	if input.SLABreachesAt != nil {
		current := ""
		if issue.SLABreachesAt != nil {
			current = issue.SLABreachesAt.UTC().Format(time.RFC3339)
		}
		if *input.SLABreachesAt != current && !(*input.SLABreachesAt == "" && issue.SLABreachesAt == nil) {
			return false
		}
	}
	if input.SLAType != nil && *input.SLAType != issue.SLAType {
		return false
	}
	if input.LabelIDs != nil {
		ids := make([]string, 0, len(issue.Labels))
		for _, label := range issue.Labels {
			ids = append(ids, label.ID)
		}
		if !sameStringSet(ids, *input.LabelIDs) {
			return false
		}
	}
	if input.SubscriberIDs != nil && !sameStringSet(issue.SubscriberIDs, *input.SubscriberIDs) {
		return false
	}
	if input.Archived != nil {
		if (issue.ArchivedAt != nil) != *input.Archived {
			return false
		}
	}
	if input.ParentID != nil && *input.ParentID != optionalID(issue.ParentID) {
		return false
	}
	if input.SortOrder != nil && *input.SortOrder != issue.SortOrder {
		return false
	}
	if input.Recurrence != nil && strings.TrimSpace(*input.Recurrence) != issue.Recurrence {
		return false
	}
	if input.NextOccurrenceAt != nil && (strings.TrimSpace(*input.NextOccurrenceAt) != "" || issue.NextOccurrenceAt != nil) {
		// The legacy first-due-date alias always goes through the write path.
		return false
	}
	if input.Icon != nil && strings.TrimSpace(*input.Icon) != issue.Icon {
		return false
	}
	if input.SnoozedUntil != nil {
		current := ""
		if issue.SnoozedUntil != nil {
			current = issue.SnoozedUntil.UTC().Format(time.RFC3339)
		}
		if strings.TrimSpace(*input.SnoozedUntil) != current {
			return false
		}
	}
	return !input.EditsSet()
}

// decorateAgentSessionStates sets Issue.AgentSessionState from the delegated
// task rows (one batched primary-key lookup; sessions are sparse).
func (s *server) decorateAgentSessionStates(ctx context.Context, workspace string, issues []domain.Issue) error {
	ids := []string{}
	for _, issue := range issues {
		if issue.AgentSessionID != "" {
			ids = append(ids, issue.AgentSessionID)
		}
	}
	if len(ids) == 0 || workspace == "" {
		return nil
	}
	states, err := s.store.AgentSessionStates(ctx, workspace, ids)
	if err != nil {
		return err
	}
	for index := range issues {
		if issues[index].AgentSessionID != "" {
			issues[index].AgentSessionState = states[issues[index].AgentSessionID]
		}
	}
	return nil
}
