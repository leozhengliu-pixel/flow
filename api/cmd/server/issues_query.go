package main

// The issue query endpoint keeps large workspaces from having to download the
// complete bootstrap payload just to render a list.  Filters are intentionally
// represented as a small JSON AST so clients can compose nested AND/OR groups
// without inventing a new query parameter for every property.

import (
	"container/heap"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

type issueQueryResponse struct {
	Items      []domain.Issue `json:"items"`
	NextCursor string         `json:"nextCursor,omitempty"`
	HasMore    bool           `json:"hasMore"`
	Total      int            `json:"total"`
}

type issueQueryNode struct {
	And      []issueQueryNode `json:"and,omitempty"`
	Or       []issueQueryNode `json:"or,omitempty"`
	Not      *issueQueryNode  `json:"not,omitempty"`
	Field    string           `json:"field,omitempty"`
	Operator string           `json:"operator,omitempty"`
	Value    json.RawMessage  `json:"value,omitempty"`
	Values   json.RawMessage  `json:"values,omitempty"`
}

func (s *server) listIssues(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	r = r.WithContext(ctx)
	data, scope, scopeErr := s.pagedRealtimeMetadata(r)
	if scopeErr != nil {
		issueRecordsErrorFor(w, r, scopeErr)
		return
	}
	query := r.URL.Query()

	root, err := decodeIssueQuery(query.Get("filter"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid filter expression")
		return
	}

	limit, _ := strconv.Atoi(query.Get("limit"))
	if limit <= 0 {
		limit = 50
	}
	if limit > 100 {
		limit = 100
	}
	if root.empty() && query.Get("q") == "" {
		scope.Limit = limit
		scope.IncludeTotal = true
		if scope.Sort != "priority" && scope.Sort != "createdAt" && scope.Sort != "updatedAt" && scope.Sort != "title" {
			scope.Sort = "sortOrder"
		}
		page, err := s.store.QueryIssueRecords(ctx, scope)
		if err != nil {
			issueRecordsErrorFor(w, r, err)
			return
		}
		page.Items, err = s.projectIssueRecordReferences(r, data, scope, page.Items)
		if err != nil {
			issueRecordsErrorFor(w, r, err)
			return
		}
		writeJSON(w, 200, page)
		return
	}
	var cursor *domain.Issue
	if query.Get("cursor") != "" {
		raw, err := base64.RawURLEncoding.DecodeString(query.Get("cursor"))
		var value domain.Issue
		if err != nil || json.Unmarshal(raw, &value) != nil || value.ID == "" {
			writeError(w, 400, "invalid query cursor")
			return
		}
		cursor = &value
	}
	compare := func(a, b domain.Issue) int {
		return compareQueryIssues(a, b, query.Get("sort"), query.Get("direction"))
	}
	result := &boundedIssueHeap{compare: compare}
	retained := map[string]func(){}
	defer func() {
		for _, release := range retained {
			release()
		}
	}()
	total, remaining := 0, 0
	scope.Filter = store.IssueFilter{}
	scope.Text = ""
	scope.Cursor = ""
	var sessionStates map[string]string
	if root.references("agentsessionstate") {
		// Resolved before the walk, which holds the read connection.
		if sessionStates, err = s.store.WorkspaceAgentSessionStates(ctx, data.Workspace.URLKey); err != nil {
			issueRecordsErrorFor(w, r, err)
			return
		}
	}
	env := newIssueMatchEnv(data, root)
	err = s.store.WalkIssueRecords(ctx, scope, func(issue domain.Issue) error {
		if issue.AgentSessionID != "" && sessionStates != nil {
			issue.AgentSessionState = sessionStates[issue.AgentSessionID]
		}
		if !issueArchiveMatches(issue, query.Get("archived")) || !issueScopeMatches(issue, query) || !issueTextMatches(issue, query.Get("q")) || !root.matchesIn(issue, env) {
			return nil
		}
		total++
		if cursor != nil && compare(issue, *cursor) <= 0 {
			return nil
		}
		remaining++
		if len(result.items) == limit && compare(issue, result.items[0]) >= 0 {
			return nil
		}
		release, err := s.store.RetainIssueScanResult(ctx, issue)
		if err != nil {
			return err
		}
		retained[issue.ID] = release
		if len(result.items) < limit {
			heap.Push(result, issue)
		} else {
			replaced := result.items[0].ID
			result.items[0] = issue
			heap.Fix(result, 0)
			retained[replaced]()
			delete(retained, replaced)
		}
		return nil
	})
	if err != nil {
		issueRecordsErrorFor(w, r, err)
		return
	}
	sortIssues(result.items, query.Get("sort"), query.Get("direction"))
	items, err := s.projectIssueRecordReferences(r, data, scope, result.items)
	if err != nil {
		issueRecordsErrorFor(w, r, err)
		return
	}
	if items == nil {
		items = []domain.Issue{}
	}
	response := issueQueryResponse{Items: items, Total: total, HasMore: remaining > len(items)}
	if response.HasMore {
		last := items[len(items)-1]
		last = domain.Issue{ID: last.ID, Title: last.Title, Priority: last.Priority, SortOrder: last.SortOrder, CreatedAt: last.CreatedAt, UpdatedAt: last.UpdatedAt}
		raw, _ := json.Marshal(last)
		response.NextCursor = base64.RawURLEncoding.EncodeToString(raw)
	}
	if s.store.BoundedMetadataEnabled() {
		output, err := s.store.BeginMetadataJSONRead(ctx)
		if err != nil {
			issueRecordsErrorFor(w, r, err)
			return
		}
		defer output.Close()
		if err := output.ReserveEncoding(ctx, response); err != nil {
			issueRecordsErrorFor(w, r, err)
			return
		}
	}
	writeJSON(w, 200, response)
}

type boundedIssueHeap struct {
	items   []domain.Issue
	compare func(domain.Issue, domain.Issue) int
}

func (h boundedIssueHeap) Len() int           { return len(h.items) }
func (h boundedIssueHeap) Less(i, j int) bool { return h.compare(h.items[i], h.items[j]) > 0 }
func (h boundedIssueHeap) Swap(i, j int)      { h.items[i], h.items[j] = h.items[j], h.items[i] }
func (h *boundedIssueHeap) Push(v any)        { h.items = append(h.items, v.(domain.Issue)) }
func (h *boundedIssueHeap) Pop() any {
	last := h.items[len(h.items)-1]
	h.items = h.items[:len(h.items)-1]
	return last
}

func compareQueryIssues(left, right domain.Issue, field, direction string) int {
	if strings.EqualFold(direction, "desc") {
		left, right = right, left
	}
	var cmp int
	switch strings.ToLower(field) {
	case "priority":
		// "No priority" (0) sorts after Low (4), matching the SQL store.
		cmp = compareInt(priorityRank(left.Priority), priorityRank(right.Priority))
	case "createdat":
		cmp = compareTime(left.CreatedAt, right.CreatedAt)
	case "updatedat":
		cmp = compareTime(left.UpdatedAt, right.UpdatedAt)
	case "title":
		cmp = strings.Compare(strings.ToLower(left.Title), strings.ToLower(right.Title))
	default:
		cmp = compareFloat(left.SortOrder, right.SortOrder)
	}
	if cmp == 0 {
		return strings.Compare(left.ID, right.ID)
	}
	return cmp
}

func decodeIssueQuery(raw string) (issueQueryNode, error) {
	if strings.TrimSpace(raw) == "" {
		return issueQueryNode{}, nil
	}
	if len(raw) > 64<<10 {
		return issueQueryNode{}, store.ErrIssueQuery
	}
	var node issueQueryNode
	if err := json.Unmarshal([]byte(raw), &node); err != nil {
		return issueQueryNode{}, err
	}
	budget := 1000
	var validate func(issueQueryNode, int) bool
	validate = func(n issueQueryNode, depth int) bool {
		budget--
		if depth > 8 || budget < 0 {
			return false
		}
		for _, child := range n.And {
			if !validate(child, depth+1) {
				return false
			}
		}
		for _, child := range n.Or {
			if !validate(child, depth+1) {
				return false
			}
		}
		if n.Not != nil && !validate(*n.Not, depth+1) {
			return false
		}
		return true
	}
	if !validate(node, 0) {
		return issueQueryNode{}, store.ErrIssueQuery
	}
	return node, nil
}

// references reports whether any node filters on field (case-insensitive).
func (node issueQueryNode) references(field string) bool {
	if strings.EqualFold(strings.TrimSpace(node.Field), field) {
		return true
	}
	for _, children := range [][]issueQueryNode{node.And, node.Or} {
		for _, child := range children {
			if child.references(field) {
				return true
			}
		}
	}
	return node.Not != nil && node.Not.references(field)
}

func (node issueQueryNode) empty() bool {
	return node.Field == "" && len(node.And) == 0 && len(node.Or) == 0 && node.Not == nil
}

// issueMatchEnv is what leaf matching reads besides the issue: the workspace
// and, when the query filters on releases, each issue's releases (indexed once
// per query rather than scanned per issue).
type issueMatchEnv struct {
	data     domain.Bootstrap
	releases map[string][]*domain.Release
}

var issueReleaseFields = []string{"release", "releaseid", "releasepipeline", "releasepipelineid", "releasestage", "releasestatus", "releasedat"}

func newIssueMatchEnv(data domain.Bootstrap, root issueQueryNode) issueMatchEnv {
	env := issueMatchEnv{data: data}
	if !slices.ContainsFunc(issueReleaseFields, root.references) {
		return env
	}
	env.releases = map[string][]*domain.Release{}
	for i := range data.Releases {
		for _, id := range data.Releases[i].IssueIDs {
			env.releases[id] = append(env.releases[id], &data.Releases[i])
		}
	}
	return env
}

func (node issueQueryNode) matches(issue domain.Issue, data domain.Bootstrap) bool {
	return node.matchesIn(issue, newIssueMatchEnv(data, node))
}

func (node issueQueryNode) matchesIn(issue domain.Issue, env issueMatchEnv) bool {
	data := env.data
	if len(node.And) > 0 {
		for _, child := range node.And {
			if !child.matchesIn(issue, env) {
				return false
			}
		}
	}
	if len(node.Or) > 0 {
		matched := false
		for _, child := range node.Or {
			if child.matchesIn(issue, env) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	if node.Not != nil && node.Not.matchesIn(issue, env) {
		return false
	}
	if node.Field == "" {
		return true
	}
	values := node.values()
	operator := strings.ToLower(strings.TrimSpace(node.Operator))
	if operator == "" {
		operator = "is"
	}
	if field := strings.TrimSpace(node.Field); strings.EqualFold(field, "creator") || strings.EqualFold(field, "creatorId") {
		switch operator {
		case "isempty", "isnotempty":
			return (issue.Creator.ID == "") == (operator == "isempty")
		case "is", "in", "isnot", "notin":
			return issueContainsFold(values, issue.Creator.ID) == (operator == "is" || operator == "in")
		}
	}
	actual := issueFieldValues(issue, node.Field, data)
	if env.releases != nil && slices.Contains(issueReleaseFields, strings.ToLower(strings.TrimSpace(node.Field))) {
		actual = issueReleaseFieldValues(env.releases[issue.ID], node.Field)
	}
	if operator == "isempty" || operator == "isnotempty" {
		empty := len(actual) == 0 || (len(actual) == 1 && strings.TrimSpace(actual[0]) == "")
		return empty == (operator == "isempty")
	}
	if strings.HasPrefix(operator, "within") || operator == "before" || operator == "after" || operator == "between" {
		return dateMatch(actual, operator, values)
	}
	if operator == "contains" || operator == "doesnotcontain" {
		matched := false
		for _, left := range actual {
			for _, right := range values {
				if strings.Contains(strings.ToLower(left), strings.ToLower(right)) {
					matched = true
				}
			}
		}
		return matched == (operator == "contains")
	}
	if operator == "includesall" || operator == "excludesall" {
		// Every value must be present ("" = no values at all), like the SQL store.
		all := len(values) > 0
		for _, right := range values {
			found := right == "" && len(actual) == 0
			for _, left := range actual {
				if right != "" && strings.EqualFold(left, right) {
					found = true
					break
				}
			}
			if !found {
				all = false
				break
			}
		}
		return all == (operator == "includesall")
	}
	matched := false
	if strings.EqualFold(node.Field, "content") {
		for _, right := range values {
			if strings.HasPrefix(strings.ToLower(right), "query:") {
				matched = strings.Contains(strings.ToLower(issue.Title+" "+issue.Description), strings.ToLower(strings.TrimPrefix(right, "query:")))
				if matched {
					break
				}
			}
		}
		if operator == "isnot" || operator == "notin" {
			return !matched
		}
		return matched
	}
	for _, left := range actual {
		for _, right := range values {
			if strings.HasPrefix(strings.ToLower(left), "project-milestone-name-contains:") && strings.HasPrefix(strings.ToLower(right), "project-milestone-name-contains:") {
				matched = strings.Contains(strings.TrimPrefix(strings.ToLower(left), "project-milestone-name-contains:"), strings.TrimPrefix(strings.ToLower(right), "project-milestone-name-contains:"))
			} else if strings.EqualFold(left, right) {
				matched = true
			}
			if matched {
				break
			}
		}
		if matched {
			break
		}
	}
	if operator == "isnot" || operator == "notin" {
		return !matched
	}
	return matched
}

func (node issueQueryNode) values() []string {
	if len(node.Values) > 0 && string(node.Values) != "null" {
		var list []string
		if json.Unmarshal(node.Values, &list) == nil {
			return list
		}
		// Saved-view filters carry rich option objects. Prefer their stable id,
		// then value/label for clients that persist display data only.
		var options []map[string]any
		if json.Unmarshal(node.Values, &options) == nil {
			result := make([]string, 0, len(options))
			for _, option := range options {
				for _, key := range []string{"id", "value", "label"} {
					if value, ok := option[key].(string); ok {
						result = append(result, value)
						break
					}
				}
			}
			return result
		}
	}
	if len(node.Value) == 0 || string(node.Value) == "null" {
		return nil
	}
	var list []string
	if json.Unmarshal(node.Value, &list) == nil {
		return list
	}
	var scalar string
	if json.Unmarshal(node.Value, &scalar) == nil {
		return []string{scalar}
	}
	var number float64
	if json.Unmarshal(node.Value, &number) == nil {
		return []string{strconv.FormatFloat(number, 'f', -1, 64)}
	}
	return nil
}

func issueFieldValues(issue domain.Issue, field string, data domain.Bootstrap) []string {
	switch strings.ToLower(strings.TrimSpace(field)) {
	case "id":
		return []string{issue.ID}
	case "identifier":
		return []string{issue.Identifier}
	case "title":
		return []string{issue.Title}
	case "content", "description":
		return []string{issue.Title, issue.Description}
	case "team", "teamid":
		return []string{issue.Team.ID, issue.Team.Name, issue.Team.Key}
	case "status", "state", "stateid":
		return []string{issue.State.ID, issue.State.Name, issue.State.Type}
	case "priority":
		return []string{strconv.Itoa(issue.Priority), issue.PriorityLabel}
	case "assignee", "assigneeid":
		if issue.Assignee == nil {
			return nil
		}
		return []string{issue.Assignee.ID, issue.Assignee.DisplayName, issue.Assignee.Email}
	case "creator", "creatorid":
		return []string{issue.Creator.ID, issue.Creator.DisplayName, issue.Creator.Email}
	case "project", "projectid":
		if issue.Project == nil {
			return nil
		}
		values := []string{issue.Project.ID, issue.Project.Name}
		if project := findProject(data, issue.Project.ID); project != nil {
			values = append(values, "project-status:"+project.Status.ID, "project-status-type:"+project.Status.Type,
				"project-priority:"+strconv.Itoa(project.Priority), "project-milestone-name-contains:")
			if project.Lead != nil {
				values = append(values, "project-lead:"+project.Lead.ID)
			} else {
				values = append(values, "project-lead:")
			}
			for _, labelID := range project.LabelIDs {
				values = append(values, "project-label:"+labelID)
			}
			for _, milestone := range store.ChildrenOf(project).Milestones() {
				values = append(values, "project-milestone-name-contains:"+strings.ToLower(milestone.Name))
			}
		}
		return values
	case "cycle", "cycleid":
		if issue.CycleID == nil {
			return nil
		}
		return []string{*issue.CycleID}
	case "initiative", "initiativeid":
		if issue.Project == nil {
			return nil
		}
		if project := findProject(data, issue.Project.ID); project != nil {
			return project.Initiatives
		}
		return nil
	case "release", "releaseid":
		values := []string{}
		for _, release := range data.Releases {
			if issueContainsString(release.IssueIDs, issue.ID) {
				values = append(values, "release:"+release.ID, "release-pipeline:"+release.PipelineID, "release-stage:"+release.Stage, "release-stage-type:"+release.Status)
			}
		}
		if len(values) == 0 {
			return []string{"no-releases"}
		}
		return values
	case "addedtocycle":
		return []string{issue.AddedToCycle}
	case "subscriber", "subscriberid":
		return issue.SubscriberIDs
	case "suggestedlabel", "suggestedlabelid":
		return issue.SuggestedLabelIDs
	case "suggestedassignee", "suggestedassigneeid":
		return issue.SuggestedAssigneeIDs
	case "suggestedproject", "suggestedprojectid":
		return issue.SuggestedProjectIDs
	case "suggestedteam", "suggestedteamid":
		return issue.SuggestedTeamIDs
	case "suggestedduplicate", "suggestedduplicates":
		return issue.SuggestedDuplicateIDs
	case "suggestedrelated", "suggestedrelations":
		return issue.SuggestedRelatedIDs
	case "triageintelligence":
		// The filter-bar vocabulary: "<kind>:*", "<kind>:<id>", "related", "duplicate".
		values := []string{}
		for kind, ids := range map[string][]string{"assignee": issue.SuggestedAssigneeIDs, "project": issue.SuggestedProjectIDs, "label": issue.SuggestedLabelIDs, "team": issue.SuggestedTeamIDs} {
			if len(ids) > 0 {
				values = append(values, kind+":*")
			}
			for _, id := range ids {
				values = append(values, kind+":"+id)
			}
		}
		if len(issue.SuggestedRelatedIDs) > 0 {
			values = append(values, "related")
		}
		if len(issue.SuggestedDuplicateIDs) > 0 {
			values = append(values, "duplicate")
		}
		return values
	case "delegateid":
		if issue.Delegate == nil {
			return nil
		}
		return []string{issue.Delegate.ID}
	case "agentsessionstate":
		if issue.AgentSessionID == "" || issue.AgentSessionState == "" {
			return nil
		}
		return []string{issue.AgentSessionState}
	case "agent", "agentid":
		if issue.Delegate == nil {
			return nil
		}
		return []string{"*", issue.Delegate.ID, issue.Delegate.DisplayName}
	case "agentsession", "agentsessionid":
		if issue.AgentSessionID == "" {
			return nil
		}
		return []string{"*", issue.AgentSessionID}
	case "ai":
		values := []string{}
		if issue.Assignee != nil {
			values = append(values, "assigned-to-me:"+issue.Assignee.ID)
			if issue.Assignee.ID == data.Viewer.ID {
				values = append(values, "assigned-to-me")
			}
		}
		if issue.CompletedAt != nil && issue.CompletedAt.After(time.Now().UTC().AddDate(0, 0, -30)) {
			values = append(values, "completed-last-month")
		}
		if issue.DueDate != nil {
			values = append(values, "due-next-two-weeks")
		}
		return values
	case "advanced":
		values := []string{"status:" + issue.State.ID, "status:" + issue.State.Type, "priority:" + strconv.Itoa(issue.Priority)}
		if issue.Assignee == nil {
			values = append(values, "assignee:")
		} else {
			values = append(values, "assignee:"+issue.Assignee.ID)
		}
		for _, label := range issue.Labels {
			values = append(values, "labels:"+label.ID)
		}
		if issue.Project != nil {
			values = append(values, "project:"+issue.Project.ID)
		}
		return values
	case "relation", "relations":
		values := make([]string, 0, len(issue.Relations))
		for _, relation := range issue.Relations {
			values = append(values, relation.Type)
		}
		return values
	case "links":
		if len(issue.Attachments) > 0 {
			return []string{"has-links"}
		}
		return []string{"no-links"}
	case "label", "labels", "labelid":
		result := make([]string, 0, len(issue.Labels)*2)
		for _, label := range issue.Labels {
			result = append(result, label.ID, label.Name)
		}
		return result
	case "archived":
		if issue.ArchivedAt != nil {
			return []string{"true"}
		}
		return []string{"false"}
	case "external", "externalsource":
		return []string{issue.ExternalSource}
	case "duedate":
		if issue.DueDate == nil {
			return nil
		}
		return []string{*issue.DueDate}
	case "datefilter", "dates":
		return issueDateFilterValues(issue)
	case "autoclosed":
		if issue.AutoClosed {
			return []string{"true"}
		}
		return []string{"false"}
	case "template", "templateid":
		return []string{issue.TemplateID}
	case "createdat":
		return []string{issue.CreatedAt.UTC().Format(time.RFC3339)}
	case "updatedat":
		return []string{issue.UpdatedAt.UTC().Format(time.RFC3339)}
	case "startedat", "completedat", "canceledat", "triagedat", "statuschangedat", "autoclosedat":
		value := map[string]*time.Time{"startedat": issue.StartedAt, "completedat": issue.CompletedAt, "canceledat": issue.CanceledAt, "triagedat": issue.TriagedAt, "statuschangedat": issue.StatusChangedAt, "autoclosedat": issue.AutoClosedAt}[strings.ToLower(strings.TrimSpace(field))]
		if value == nil {
			return nil
		}
		return []string{value.UTC().Format(time.RFC3339)}
	default:
		_ = data // reserved for relationship-backed fields added by clients
		return issueAttributeFieldValues(issue, field)
	}
}

// issueAttributeFieldValues matches the sparse attribute vocabulary of the
// SQL store ("suggestedAssignee:<id>", "suggested:duplicate",
// "relation:blocks"): present attributes read "true", absent ones are empty,
// so isEmpty/isNotEmpty behave as in compileIssueAttribute.
func issueAttributeFieldValues(issue domain.Issue, field string) []string {
	kind, target, ok := strings.Cut(strings.TrimSpace(field), ":")
	if !ok || target == "" {
		return nil
	}
	present := false
	targets := map[string][]string{"suggestedlabel": issue.SuggestedLabelIDs, "suggestedassignee": issue.SuggestedAssigneeIDs, "suggestedproject": issue.SuggestedProjectIDs, "suggestedteam": issue.SuggestedTeamIDs, "suggestedduplicate": issue.SuggestedDuplicateIDs, "suggestedrelated": issue.SuggestedRelatedIDs}
	switch kind = strings.ToLower(kind); kind {
	case "suggested":
		present = len(targets["suggested"+strings.ToLower(target)]) > 0
	case "relation":
		for _, relation := range issue.Relations {
			present = present || relation.Type == target
		}
	default:
		ids, known := targets[kind]
		if !known {
			return nil
		}
		for _, id := range ids {
			present = present || id == target
		}
	}
	if !present {
		return nil
	}
	return []string{"true"}
}

// issueReleaseFieldValues reads the release fields (the reference app's Releases filters)
// from an issue's releases; "releasedAt" lists only released releases.
func issueReleaseFieldValues(releases []*domain.Release, field string) []string {
	values := []string{}
	for _, release := range releases {
		switch strings.ToLower(strings.TrimSpace(field)) {
		case "release", "releaseid":
			values = append(values, release.ID)
		case "releasepipeline", "releasepipelineid":
			values = append(values, release.PipelineID)
		case "releasestage":
			values = append(values, release.Stage)
		case "releasestatus":
			values = append(values, release.Status)
		case "releasedat":
			if release.ReleasedAt != nil {
				values = append(values, release.ReleasedAt.UTC().Format(time.RFC3339Nano))
			}
		}
	}
	return values
}

// dateMatch holds when any of the actual dates matches (one for most fields,
// one per released release for "releasedAt").
func dateMatch(actual []string, operator string, values []string) bool {
	for _, value := range actual {
		if singleDateMatch(value, operator, values) {
			return true
		}
	}
	return false
}

func singleDateMatch(actual string, operator string, values []string) bool {
	if len(values) == 0 {
		return false
	}
	date, err := parseQueryDate(actual)
	if err != nil {
		return false
	}
	now := time.Now().UTC()
	if strings.HasPrefix(operator, "within") {
		days := 0
		if len(values) > 0 {
			days, _ = strconv.Atoi(strings.TrimSuffix(strings.ToLower(values[0]), "d"))
		}
		if days <= 0 {
			days = 7
		}
		return !date.Before(now.AddDate(0, 0, -days)) && !date.After(now.AddDate(0, 0, days))
	}
	bound, err := parseQueryDate(values[0])
	if err != nil {
		return false
	}
	switch operator {
	case "before":
		return date.Before(bound)
	case "after":
		return date.After(bound)
	case "between":
		if len(values) < 2 {
			return false
		}
		end, parseErr := parseQueryDate(values[1])
		return parseErr == nil && !date.Before(bound) && !date.After(end)
	default:
		return date.Equal(bound)
	}
}

func parseQueryDate(value string) (time.Time, error) {
	value = strings.TrimSpace(value)
	// RFC 3339 needs its upper-case "T" / "Z": parse before folding keywords.
	if date, err := time.Parse(time.RFC3339, value); err == nil {
		return date, nil
	}
	value = strings.ToLower(value)
	now := time.Now().UTC()
	switch value {
	case "today":
		y, m, d := now.Date()
		return time.Date(y, m, d, 0, 0, 0, 0, time.UTC), nil
	case "yesterday":
		return now.AddDate(0, 0, -1), nil
	case "tomorrow":
		return now.AddDate(0, 0, 1), nil
	}
	if date, err := time.Parse(time.RFC3339, value); err == nil {
		return date, nil
	}
	return time.Parse("2006-01-02", value)
}

func issueArchiveMatches(issue domain.Issue, archived string) bool {
	switch strings.ToLower(strings.TrimSpace(archived)) {
	case "true", "archived":
		return issue.ArchivedAt != nil
	case "all":
		return true
	default:
		return issue.ArchivedAt == nil
	}
}

func issueScopeMatches(issue domain.Issue, query url.Values) bool {
	if teams := splitQueryValues(query.Get("teamId")); len(teams) > 0 && !issueContainsFold(teams, issue.Team.ID, issue.Team.Key, issue.Team.Name) {
		return false
	}
	if states := splitQueryValues(query.Get("stateId")); len(states) > 0 && !issueContainsFold(states, issue.State.ID, issue.State.Type, issue.State.Name) {
		return false
	}
	if projects := splitQueryValues(query.Get("projectId")); len(projects) > 0 {
		if issue.Project == nil || !issueContainsFold(projects, issue.Project.ID, issue.Project.Name) {
			return false
		}
	}
	return true
}

func issueTextMatches(issue domain.Issue, query string) bool {
	query = strings.TrimSpace(strings.ToLower(query))
	if query == "" {
		return true
	}
	haystack := strings.ToLower(strings.Join([]string{issue.Identifier, issue.Title, issue.Description}, " "))
	return strings.Contains(haystack, query)
}

func splitQueryValues(value string) []string {
	parts := strings.Split(value, ",")
	result := make([]string, 0, len(parts))
	for _, part := range parts {
		if part = strings.TrimSpace(part); part != "" {
			result = append(result, part)
		}
	}
	return result
}

func issueContainsFold(values []string, candidates ...string) bool {
	for _, value := range values {
		for _, candidate := range candidates {
			if strings.EqualFold(value, candidate) {
				return true
			}
		}
	}
	return false
}

func sortIssues(items []domain.Issue, field, direction string) {
	field = strings.ToLower(strings.TrimSpace(field))
	desc := strings.EqualFold(direction, "desc")
	sort.SliceStable(items, func(i, j int) bool {
		left, right := items[i], items[j]
		if desc {
			left, right = right, left
		}
		cmp := 0
		switch field {
		case "priority":
			cmp = compareInt(left.Priority, right.Priority)
		case "createdat":
			cmp = compareTime(left.CreatedAt, right.CreatedAt)
		case "updatedat":
			cmp = compareTime(left.UpdatedAt, right.UpdatedAt)
		case "title":
			cmp = strings.Compare(strings.ToLower(left.Title), strings.ToLower(right.Title))
		default:
			cmp = compareFloat(left.SortOrder, right.SortOrder)
		}
		if cmp != 0 {
			return cmp < 0
		}
		// Every page needs a deterministic tie breaker; otherwise inserts or
		// concurrent updates can make offset cursors skip or duplicate rows.
		if left.ID == right.ID {
			return false
		}
		return left.ID < right.ID
	})
}

func compareInt(left, right int) int {
	if left < right {
		return -1
	}
	if left > right {
		return 1
	}
	return 0
}

func compareFloat(left, right float64) int {
	if left < right {
		return -1
	}
	if left > right {
		return 1
	}
	return 0
}

func compareTime(left, right time.Time) int {
	if left.Before(right) {
		return -1
	}
	if left.After(right) {
		return 1
	}
	return 0
}

func findProject(data domain.Bootstrap, id string) *domain.Project {
	for index := range data.Projects {
		if data.Projects[index].ID == id {
			return &data.Projects[index]
		}
	}
	return nil
}

func issueContainsString(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

func issueDateFilterValues(issue domain.Issue) []string {
	now := time.Now().UTC()
	values := []string{}
	if !issue.CreatedAt.IsZero() {
		if !issue.CreatedAt.Before(now.Add(-24 * time.Hour)) {
			values = append(values, "created-past-day")
		}
		if !issue.CreatedAt.Before(now.AddDate(0, 0, -7)) {
			values = append(values, "created-past-week")
		}
		if !issue.CreatedAt.Before(now.AddDate(0, 0, -30)) {
			values = append(values, "created-past-month")
		}
	}
	if !issue.UpdatedAt.IsZero() {
		if !issue.UpdatedAt.Before(now.Add(-24 * time.Hour)) {
			values = append(values, "updated-past-day")
		}
		if !issue.UpdatedAt.Before(now.AddDate(0, 0, -7)) {
			values = append(values, "updated-past-week")
		}
		if !issue.UpdatedAt.Before(now.AddDate(0, 0, -30)) {
			values = append(values, "updated-past-month")
		}
	}
	if issue.StartedAt != nil {
		values = append(values, "started-any")
	}
	if issue.CompletedAt != nil {
		values = append(values, "completed-any")
	}
	if issue.AutoClosedAt != nil {
		values = append(values, "auto-closed-any")
	}
	if issue.TriagedAt != nil {
		values = append(values, "triaged-any")
	}
	if issue.StatusChangedAt != nil && issue.StatusChangedAt.Before(now.AddDate(0, 0, -7)) {
		values = append(values, "status-over-week")
	}
	if issue.DueDate == nil || strings.TrimSpace(*issue.DueDate) == "" {
		values = append(values, "no-due-date")
		return values
	}
	values = append(values, "has-due-date")
	dueValue := strings.TrimSpace(*issue.DueDate)
	if len(dueValue) > 10 {
		dueValue = dueValue[:10]
	}
	due, err := time.Parse("2006-01-02", dueValue)
	if err != nil {
		return values
	}
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	if due.Before(today) {
		values = append(values, "overdue")
	}
	if due.Equal(today) {
		values = append(values, "today")
	}
	if !due.Before(today) && !due.After(today.AddDate(0, 0, 7)) {
		values = append(values, "next-week")
	}
	return values
}

func priorityRank(priority int) int {
	if priority == 0 {
		return 5
	}
	return priority
}
