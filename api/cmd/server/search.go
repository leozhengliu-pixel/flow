package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"flow/api/internal/domain"
	"flow/api/internal/store"
	"flow/api/internal/telemetry"
)

func (s *server) searchWorkspace(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	ctx, phase, finish := searchRequestTiming(ctx)
	defer finish()
	r = r.WithContext(ctx)
	policyDone := phase("policy")
	policy, scope, err := s.searchQuery(r)
	policyDone()
	if err != nil {
		issueRecordsErrorFor(w, r, err)
		return
	}
	query := strings.TrimSpace(r.URL.Query().Get("q"))
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit < 1 || limit > 100 {
		limit = 30
	}
	types := searchTypes(r.URL.Query().Get("types"))
	if key, ok := r.Context().Value(apiKeyContextKey{}).(domain.APIKey); ok && key.Actor == "app" {
		if !apiKeyHasScope(key, "initiative:read") && !apiKeyHasScope(key, "initiative:write") {
			delete(types, "initiative")
		}
		if !apiKeyHasScope(key, "customer:read") && !apiKeyHasScope(key, "customer:write") {
			delete(types, "customer")
		}
		if !apiKeyHasScope(key, "release:read") {
			delete(types, "release")
		}
	}
	if query != "" && types["document"] && !s.authorizeAfterSearchCheckpoints(w, r, scope.Workspace) {
		return
	}
	read, pinned := r.Context().Value(issueReadSnapshotKey{}).(*issueReadAttempt)
	var history []domain.SearchHistoryEntry
	recent := []domain.RecentResource{}
	loadHistory := func(ctx context.Context) {
		historyDone := phase("history")
		defer historyDone()
		if query != "" {
			_ = s.store.RecordSearch(ctx, policy.Workspace.ID, policy.Viewer.ID, query)
		}
		history, _ = s.store.SearchHistory(ctx, policy.Workspace.ID, policy.Viewer.ID, 8)
		if query == "" {
			recent, _ = s.store.RecentResources(ctx, policy.Workspace.ID, policy.Viewer.ID, 12)
		}
	}
	if !pinned || query == "" {
		loadHistory(ctx)
	}
	terms := []string{}
	if query != "" {
		terms = append(terms, query)
	}
	candidateLimit := min(max(limit*4, 40), 200)
	data, err := s.store.SearchMetadata(r.Context(), policy, searchMetadataQueryForRequest(r, scope, types, terms, recent, candidateLimit))
	if err != nil {
		issueRecordsErrorFor(w, r, err)
		return
	}
	if key, ok := r.Context().Value(apiKeyContextKey{}).(domain.APIKey); ok {
		filterApplicationScopeProjection(&data, key)
	}
	results := []domain.SearchResult{}
	if query != "" {
		results = buildSearchResultsLimited(data, query, types, candidateLimit, scope.Archived == "all", true)
	}
	if query != "" && types["issue"] {
		issueDone := phase("issue")
		scope.Text = ""
		seen := map[string]bool{}
		for _, result := range results {
			if result.Type == "issue" {
				seen[result.ID] = true
			}
		}
		labelDone := phase("issue_labels")
		labelIDs, labelErr := s.store.MatchingIssueSearchLabels(r.Context(), scope, query)
		labelDone()
		if labelErr != nil {
			issueDone()
			issueRecordsErrorFor(w, r, labelErr)
			return
		}
		err := s.store.SearchIssueCandidates(r.Context(), scope, query, labelIDs, candidateLimit, func(issue domain.Issue) error {
			if seen[issue.ID] {
				return nil
			}
			seen[issue.ID] = true
			data.Issues = append(data.Issues, issue)
			results = append(results, scoreIssueSearchResult(issue, query))
			return nil
		})
		issueDone()
		if err != nil {
			issueRecordsErrorFor(w, r, err)
			return
		}
	}
	if query == "" {
		ids := []string{}
		for _, item := range recent {
			if item.ResourceType == "issue" && types["issue"] {
				ids = append(ids, item.ResourceID)
			}
		}
		if len(ids) > 0 {
			issues, err := s.store.SearchRecentIssues(r.Context(), scope, ids)
			if err != nil {
				issueRecordsErrorFor(w, r, err)
				return
			}
			data.Issues = issues
		}
		results = resolveRecentResults(data, recent, types)
		visibleRecent := map[string]bool{}
		for _, result := range results {
			visibleRecent[result.Type+":"+result.ID] = true
		}
		recent = slices.DeleteFunc(recent, func(item domain.RecentResource) bool { return !visibleRecent[item.ResourceType+":"+item.ResourceID] })
	}
	enrichSearchResults(results, data)
	if query != "" {
		searchResultOrder(results, scope)
	}
	if len(results) > limit {
		results = results[:limit]
	}
	s.attachSearchResultLinks(r, results, data)
	if pinned {
		if !s.validateIssueRead(w, r, nil) {
			return
		}
		if query != "" {
			// History is personal state. Record only the accepted attempt, once
			// the read transaction has released even a single-connection pool.
			deadline, _ := ctx.Deadline()
			live, stop := context.WithDeadline(read.request.Context(), deadline)
			loadHistory(live)
			stop()
		}
	}
	encodeDone := phase("encode")
	writeJSON(w, http.StatusOK, domain.SearchResponse{Results: results, History: history, Recent: recent})
	encodeDone()
}

func searchRequestTiming(ctx context.Context) (context.Context, func(string) func(), func()) {
	if os.Getenv("FLOW_LOADRIG_SEARCH_TIMINGS") != "on" {
		return ctx, func(string) func() { return func() {} }, func() {}
	}
	started := time.Now()
	var phases []string
	observe := func(name string, elapsed time.Duration) {
		phases = append(phases, name+"="+strconv.FormatInt(elapsed.Microseconds(), 10))
	}
	return store.WithSearchMetadataTiming(ctx, observe), func(name string) func() {
			start := time.Now()
			return func() { observe(name, time.Since(start)) }
		}, func() {
			observe("handler", time.Since(started))
			log.Printf("search timings us: %s request_id=%q", strings.Join(phases, " "), requestIDFrom(ctx))
		}
}

func searchMetadataQueryForRequest(r *http.Request, scope store.IssueRecordQuery, types map[string]bool, terms []string, recent []domain.RecentResource, limit int) store.SearchMetadataQuery {
	key, _ := r.Context().Value(apiKeyContextKey{}).(domain.APIKey)
	return store.SearchMetadataQuery{Scope: scope, Types: types, Terms: terms, Recent: recent, Limit: limit, CredentialID: key.ID, SkipSharedCache: key.Actor == "app"}
}

func (s *server) reconcileSearchDocuments(w http.ResponseWriter, r *http.Request, workspace string) bool {
	// Only a fold updates the index. Reconcile within the search deadline
	// before opening the search snapshot or looking up cached results.
	if err := s.flushDocumentCheckpoints(r.Context(), workspace, false); err != nil {
		issueRequestAccessError(w, r, err)
		return false
	}
	return true
}

func (s *server) clearSearchHistory(w http.ResponseWriter, r *http.Request) {
	data, _, err := s.searchQuery(r)
	if err != nil {
		issueRecordsErrorFor(w, r, err)
		return
	}
	userID := authUser(r).ID
	if s.authDisabled {
		userID = data.Viewer.ID
	}
	respondMutation(w, s.store.ClearSearchHistory(r.Context(), data.Workspace.ID, userID), http.StatusNoContent, nil)
}

func sortSearchResults(results []domain.SearchResult) {
	slices.SortStableFunc(results, func(a, b domain.SearchResult) int {
		if a.Score != b.Score {
			return b.Score - a.Score
		}
		return b.UpdatedAt.Compare(a.UpdatedAt)
	})
}

func recentPointRequest(r *http.Request) bool {
	return r.Method == http.MethodPost && r.URL.Path == "/api/recent" && pointWorkspaceQuery(r)
}

func (s *server) recordRecentResource(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Type string `json:"type"`
		ID   string `json:"id"`
	}
	if !decodeJSON(w, r, &input) {
		return
	}
	input.Type, input.ID = strings.TrimSpace(input.Type), strings.TrimSpace(input.ID)
	if s.pointRoute(r) && recentPointRequest(r) && !s.authDisabled {
		workspaceID, visible, err := s.authorizeRecentResource(r, input.Type, input.ID)
		if err != nil {
			issueRecordsErrorFor(w, r, err)
			return
		}
		if !visible {
			writeError(w, http.StatusForbidden, "Resource is outside your workspace")
			return
		}
		credential, _ := r.Context().Value(authenticatedCredentialKey{}).(authenticatedCredential)
		ctx := store.WithProjectResourceSession(r.Context(), credential.sessionToken, allowedAuthenticationMethodPolicy)
		if err = s.store.RecordRecent(ctx, workspaceID, authUser(r).ID, input.Type, input.ID); errors.Is(err, store.ErrResourceAccessChanged) {
			issueRecordsErrorFor(w, r, err)
			return
		}
		respondMutation(w, err, http.StatusNoContent, nil)
		return
	}
	data, query, err := s.issueRecordsQuery(r)
	if err != nil {
		issueRecordsErrorFor(w, r, err)
		return
	}
	visible := false
	if input.Type == "issue" {
		ids, err := s.store.VisibleIssueRecordIDs(r.Context(), query, []string{input.ID})
		if err != nil {
			issueRecordsErrorFor(w, r, err)
			return
		}
		visible = ids[input.ID]
	} else {
		// Non-issue recents validate their resource directory; the issue query
		// projection intentionally contains only policy and team hierarchy.
		data, err = s.preferenceMetadata(r)
		if err != nil {
			issueRecordsErrorFor(w, r, err)
			return
		}
		visible = searchResourceVisible(data, input.Type, input.ID)
	}
	if !visible {
		writeError(w, http.StatusForbidden, "Resource is outside your workspace")
		return
	}
	userID := authUser(r).ID
	if s.authDisabled {
		userID = data.Viewer.ID
	}
	respondMutation(w, s.store.RecordRecent(r.Context(), data.Workspace.ID, userID, input.Type, input.ID), http.StatusNoContent, nil)
}

func (s *server) authorizeRecentResource(r *http.Request, kind, id string) (string, bool, error) {
	defer telemetry.Begin(r.Context(), telemetry.Authorization).End()
	for attempt := 1; ; attempt++ {
		workspace, visible, err := s.checkRecentResource(r, kind, id)
		if !errors.Is(err, store.ErrResourceAccessChanged) || attempt == 3 || r.Context().Err() != nil {
			return workspace, visible, err
		}
		// With an authorization epoch, BeginRecentAuthorization can recheck
		// the entire reference chain in SQL. Only a store without that
		// journal needs a matching installed source before retrying.
		if key := workspaceKey(r); key != "" && !s.store.RecordJournalReady() {
			ctx, cancel := context.WithTimeout(r.Context(), workspaceFreshnessTimeout)
			err := s.store.RefreshInstalledMetadataSource(ctx, key)
			cancel()
			if err != nil {
				return "", false, err
			}
		}
		if err := s.validateReadCredential(r); err != nil {
			return "", false, err
		}
	}
}

func (s *server) checkRecentResource(r *http.Request, kind, id string) (string, bool, error) {
	point, visible, err := s.store.BeginRecentAuthorization(r.Context(), workspaceKey(r), authUser(r).ID, documentRecordCredential(r), kind, id)
	if err != nil {
		return "", false, err
	}
	defer point.Close()
	if visible {
		err = s.validatePointAuthorization(r, point)
	}
	return point.Workspace.ID, visible, err
}

func buildSearchResults(data domain.Bootstrap, query string, types map[string]bool) []domain.SearchResult {
	return buildSearchResultsLimited(data, query, types, 0)
}

func buildSearchResultsLimited(data domain.Bootstrap, query string, types map[string]bool, limit int, includeArchived ...bool) []domain.SearchResult {
	archived := len(includeArchived) > 0 && includeArchived[0]
	results := []domain.SearchResult{}
	sortAndTrim := func() {
		slices.SortStableFunc(results, func(left, right domain.SearchResult) int {
			if left.Score != right.Score {
				return right.Score - left.Score
			}
			return right.UpdatedAt.Compare(left.UpdatedAt)
		})
		if limit > 0 && len(results) > limit {
			results = results[:limit]
		}
	}
	add := func(item domain.SearchResult, fields ...string) {
		item.Score = fuzzyScore(query, fields...)
		if item.Score == 0 && len(includeArchived) > 1 && includeArchived[1] {
			item.Score = 1
		}
		if item.Score > 0 {
			results = append(results, item)
			if limit > 0 && len(results) >= limit*2 {
				sortAndTrim()
			}
		}
	}
	if types["issue"] {
		for _, issue := range data.Issues {
			labels := make([]string, 0, len(issue.Labels))
			for _, label := range issue.Labels {
				labels = append(labels, label.Name)
			}
			add(domain.SearchResult{ID: issue.ID, Type: "issue", Title: issue.Title, Subtitle: issue.Team.Name, Identifier: issue.Identifier, Color: issue.State.Color, UpdatedAt: issue.UpdatedAt}, issue.Identifier, issue.Title, issue.Description, strings.Join(labels, " "))
		}
	}
	if types["project"] {
		for _, project := range data.Projects {
			add(domain.SearchResult{ID: project.ID, Type: "project", Title: project.Name, Subtitle: project.Summary, Icon: project.Icon, Color: project.Color, UpdatedAt: project.UpdatedAt}, project.Name, project.Summary, project.Description)
		}
	}
	if types["initiative"] {
		for _, initiative := range data.Initiatives {
			add(domain.SearchResult{ID: initiative.ID, Type: "initiative", Title: initiative.Name, Subtitle: initiative.Summary, Icon: initiative.Icon, Color: initiative.Color, UpdatedAt: initiative.UpdatedAt}, initiative.Name, initiative.Summary, initiative.Description)
		}
	}
	if types["document"] {
		indexed := map[string]bool{}
		for _, document := range data.Documents {
			if document.ArchivedAt != nil && !archived {
				continue
			}
			subtitle := "Document"
			if len(document.ProjectIDs) > 0 {
				if index := slices.IndexFunc(data.Projects, func(project domain.Project) bool { return project.ID == document.ProjectIDs[0] }); index >= 0 {
					subtitle = data.Projects[index].Name
				}
			}
			add(domain.SearchResult{ID: document.ID, Type: "document", Title: documentDisplayTitle(document.Title), Subtitle: subtitle, Icon: document.Icon, Color: document.Color, UpdatedAt: document.UpdatedAt}, document.Title, document.Content, subtitle)
			indexed[document.ID] = true
		}
		for _, project := range data.Projects {
			for _, resource := range project.Resources {
				if resource.Type == "document" && !indexed[resource.ID] {
					add(domain.SearchResult{ID: resource.ID, Type: "document", Title: resource.Title, Subtitle: project.Name, ParentID: project.ID, ParentType: "project", UpdatedAt: resource.CreatedAt}, resource.Title, resource.URL, project.Name)
					indexed[resource.ID] = true
				}
			}
		}
		for _, initiative := range data.Initiatives {
			for _, resource := range initiative.Resources {
				documentID := resource.DocumentID
				if documentID == "" {
					documentID = resource.ID
				}
				if resource.Type == "document" && !indexed[documentID] {
					result := domain.SearchResult{ID: documentID, Type: "document", Title: resource.Title, Subtitle: initiative.Name, ParentID: initiative.ID, ParentType: "initiative", UpdatedAt: resource.CreatedAt}
					if index := slices.IndexFunc(data.Documents, func(item domain.Document) bool { return item.ID == documentID }); index >= 0 {
						result.Icon, result.Color, result.UpdatedAt = data.Documents[index].Icon, data.Documents[index].Color, data.Documents[index].UpdatedAt
					}
					add(result, resource.Title, resource.URL, initiative.Name)
					indexed[documentID] = true
				}
			}
		}
	}
	if types["member"] {
		for _, user := range data.Users {
			add(domain.SearchResult{ID: user.ID, Type: "member", Title: user.DisplayName, Subtitle: user.Email, Email: user.Email}, user.DisplayName, user.Name, user.Email)
		}
	}
	if types["customer"] {
		for _, customer := range data.Customers {
			owner := ""
			if index := slices.IndexFunc(data.Users, func(user domain.User) bool { return user.ID == customer.OwnerID }); index >= 0 {
				owner = data.Users[index].DisplayName
			}
			subtitle := strings.Join(customer.Domains, ", ")
			add(domain.SearchResult{ID: customer.ID, Type: "customer", Title: customer.Name, Subtitle: subtitle, UpdatedAt: customer.UpdatedAt}, customer.Name, subtitle, customer.Tier, customer.Status, owner)
		}
	}
	if types["release"] {
		for _, release := range data.Releases {
			if release.ArchivedAt != nil && !archived {
				continue
			}
			subtitle := strings.TrimSpace(strings.Join([]string{release.Version, release.Status}, " "))
			add(domain.SearchResult{ID: release.ID, Type: "release", Title: release.Name, Subtitle: subtitle, UpdatedAt: release.UpdatedAt}, release.Name, release.Version, release.Description, release.Status)
		}
	}
	if types["view"] {
		for _, view := range data.SavedViews {
			subtitle := strings.TrimSpace(strings.Join([]string{view.Scope, view.Resource}, " "))
			add(domain.SearchResult{ID: view.ID, Type: "view", Title: view.Name, Subtitle: subtitle, Icon: view.Icon, Color: view.Color, UpdatedAt: view.UpdatedAt}, view.Name, view.Description, view.Scope, view.Resource)
		}
	}
	sortAndTrim()
	return results
}

func searchTypes(raw string) map[string]bool {
	result := map[string]bool{"issue": true, "project": true, "initiative": true, "document": true, "member": true, "customer": true, "release": true, "view": true}
	if strings.TrimSpace(raw) == "" {
		return result
	}
	clear(result)
	for _, value := range strings.Split(raw, ",") {
		value = strings.TrimSpace(strings.ToLower(value))
		if value == "issue" || value == "project" || value == "initiative" || value == "document" || value == "member" || value == "customer" || value == "release" || value == "view" {
			result[value] = true
		}
	}
	return result
}

func fuzzyScore(query string, fields ...string) int {
	query = normalizeSearch(query)
	if query == "" {
		return 1
	}
	best := 0
	for _, field := range fields {
		field = normalizeSearch(field)
		if field == "" {
			continue
		}
		score := 0
		switch {
		case field == query:
			score = 1200
		case strings.HasPrefix(field, query):
			score = 900 - min(200, len([]rune(field))-len([]rune(query)))
		case strings.Contains(field, query):
			score = 650 - min(200, strings.Index(field, query))
		case allTokensPresent(field, strings.Fields(query)):
			score = 500
		case isSubsequence([]rune(query), []rune(field)):
			score = 250
		}
		best = max(best, score)
	}
	return best
}

func normalizeSearch(value string) string {
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsNumber(r) {
			return unicode.ToLower(r)
		}
		return ' '
	}, value))
}

func allTokensPresent(value string, tokens []string) bool {
	if len(tokens) == 0 {
		return false
	}
	return !slices.ContainsFunc(tokens, func(token string) bool { return !strings.Contains(value, token) })
}

func isSubsequence(needle, value []rune) bool {
	if len(needle) < 2 {
		return false
	}
	index := 0
	for _, current := range value {
		if current == needle[index] {
			index++
			if index == len(needle) {
				return true
			}
		}
	}
	return false
}

func issueSearchResult(issue domain.Issue) domain.SearchResult {
	return domain.SearchResult{ID: issue.ID, Type: "issue", Title: issue.Title, Subtitle: issue.Team.Name, Identifier: issue.Identifier, Color: issue.State.Color, UpdatedAt: issue.UpdatedAt, CreatedAt: issue.CreatedAt}
}

func scoreIssueSearchResult(issue domain.Issue, query string) domain.SearchResult {
	result := issueSearchResult(issue)
	labels := make([]string, 0, len(issue.Labels))
	for _, label := range issue.Labels {
		labels = append(labels, label.Name)
	}
	result.Score = fuzzyScore(query, issue.Identifier, issue.Title, issue.Description, strings.Join(labels, " "))
	if result.Score == 0 {
		result.Score = 1
	}
	return result
}

func resolveRecentResults(data domain.Bootstrap, recent []domain.RecentResource, types map[string]bool) []domain.SearchResult {
	index := map[string]domain.SearchResult{}
	for _, item := range buildSearchResults(data, "", types) {
		index[item.Type+":"+item.ID] = item
	}
	result := make([]domain.SearchResult, 0, len(recent))
	for _, item := range recent {
		if candidate, ok := index[item.ResourceType+":"+item.ResourceID]; ok {
			result = append(result, candidate)
		}
	}
	return result
}

func searchResourceVisible(data domain.Bootstrap, resourceType, id string) bool {
	switch resourceType {
	case "issue":
		return slices.ContainsFunc(data.Issues, func(item domain.Issue) bool { return item.ID == id })
	case "project":
		return slices.ContainsFunc(data.Projects, func(item domain.Project) bool { return item.ID == id })
	case "initiative":
		return slices.ContainsFunc(data.Initiatives, func(item domain.Initiative) bool { return item.ID == id })
	case "member":
		return slices.ContainsFunc(data.Users, func(item domain.User) bool { return item.ID == id })
	case "document":
		return slices.ContainsFunc(buildSearchResults(data, "", map[string]bool{"document": true}), func(item domain.SearchResult) bool { return item.ID == id })
	case "customer":
		return slices.ContainsFunc(data.Customers, func(item domain.Customer) bool { return item.ID == id })
	case "release":
		return slices.ContainsFunc(data.Releases, func(item domain.Release) bool { return item.ID == id && item.ArchivedAt == nil })
	case "view":
		return slices.ContainsFunc(data.SavedViews, func(item domain.SavedView) bool { return item.ID == id })
	default:
		return false
	}
}
