package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

const (
	maxTriageSuggestionCandidates = 2000
	maxTriageSuggestionTextRunes  = store.IssueCandidateDescriptionRunes
)

type triageSuggestionCandidate struct {
	issue            domain.Issue
	score            float64
	titleScore       float64
	descriptionScore float64
}

type triageSuggestionPreview struct {
	Type string `json:"type"`
	ID   string `json:"id"`
}

func isTriageIssue(data *domain.Bootstrap, issue *domain.Issue) bool {
	if issue == nil || issue.TriagedAt != nil || issue.State.Type != "backlog" {
		return false
	}
	settings := teamSettings(data, issue.Team.ID)
	return settings.TriageEnabled
}

func triageIntelligenceEnabled(settings domain.WorkspaceSettings) bool {
	return workspaceFeatureEnabled(settings, "triage-intelligence")
}

// storeTriageSuggestions replaces the issue's suggestions with generated ones.
// Dismissed suggestions are retained and never re-suggested; "auto" actions
// are applied immediately and recorded as accepted.
func storeTriageSuggestions(data *domain.Bootstrap, issue *domain.Issue, generated []domain.IssueSuggestion, now time.Time, source, thinking string) []domain.IssueSuggestion {
	return persistTriageSuggestions(data, issue, generated, now, source, thinking, true)
}

func persistTriageSuggestions(data *domain.Bootstrap, issue *domain.Issue, generated []domain.IssueSuggestion, now time.Time, source, thinking string, applyActions bool) []domain.IssueSuggestion {
	dismissed := slices.DeleteFunc(slices.Clone(data.IssueSuggestions), func(item domain.IssueSuggestion) bool {
		return item.IssueID != issue.ID || item.State != "dismissed" || item.IsSelfTarget()
	})
	dismissedTargets := map[string]bool{}
	for _, item := range dismissed {
		dismissedTargets[issueSuggestionTargetKey(item)] = true
	}
	data.IssueSuggestions = slicesDeleteIssueSuggestions(data.IssueSuggestions, issue.ID, "")
	data.IssueSuggestions = append(data.IssueSuggestions, dismissed...)
	suggestions := make([]domain.IssueSuggestion, 0, len(generated))
	for _, suggestion := range generated {
		if suggestion.IsSelfTarget() || dismissedTargets[issueSuggestionTargetKey(suggestion)] {
			continue
		}
		if applyActions && applyTriageSuggestionAction(data, issue, &suggestion, now) {
			suggestion.State = "accepted"
			suggestion.StateChangedAt = now
		}
		suggestions = append(suggestions, suggestion)
	}
	data.IssueSuggestions = append(data.IssueSuggestions, suggestions...)
	issue.SuggestionsGeneratedAt = &now
	issue.SuggestionsSource = source
	issue.SuggestionsThinking = thinking
	issue.SuggestionsInputSketch = triageInputSketch(issue)
	syncIssueSuggestionTargets(data, issue)
	return suggestions
}

// syncIssueSuggestionTargets mirrors the issue's active suggestions onto the
// issue record (suggestedAssigneeIds, suggestedProjectIds, …) so Triage
// Intelligence filters are sparse indexed attributes. Accepted and dismissed
// suggestions, and targets that no longer exist, drop out. It reports whether
// any target list changed.
func syncIssueSuggestionTargets(data *domain.Bootstrap, issue *domain.Issue) bool {
	var labels, assignees, projects, teams, duplicates, related []string
	add := func(list *[]string, id string) {
		if id != "" && !slices.Contains(*list, id) {
			*list = append(*list, id)
		}
	}
	for _, item := range data.IssueSuggestions {
		if item.IssueID != issue.ID || item.State != "active" || item.IsSelfTarget() {
			continue
		}
		switch item.Type {
		case "label":
			if labelByID(data, item.SuggestedLabelID) != nil {
				add(&labels, item.SuggestedLabelID)
			}
		case "assignee":
			if user := userByID(data, item.SuggestedUserID); user != nil && user.Active {
				add(&assignees, item.SuggestedUserID)
			}
		case "project":
			if slices.ContainsFunc(data.Projects, func(project domain.Project) bool {
				return project.ID == item.SuggestedProjectID && project.ArchivedAt == nil
			}) {
				add(&projects, item.SuggestedProjectID)
			}
		case "team":
			if teamByID(data, item.SuggestedTeamID) != nil {
				add(&teams, item.SuggestedTeamID)
			}
		case "similarIssue":
			add(&duplicates, item.SuggestedIssueID)
		case "relatedIssue":
			add(&related, item.SuggestedIssueID)
		}
	}
	changed := false
	for _, pair := range []struct {
		target *[]string
		next   []string
	}{{&issue.SuggestedLabelIDs, labels}, {&issue.SuggestedAssigneeIDs, assignees}, {&issue.SuggestedProjectIDs, projects}, {&issue.SuggestedTeamIDs, teams}, {&issue.SuggestedDuplicateIDs, duplicates}, {&issue.SuggestedRelatedIDs, related}} {
		slices.Sort(pair.next)
		if !slices.Equal(*pair.target, pair.next) {
			changed = changed || len(*pair.target) > 0 || len(pair.next) > 0
			*pair.target = pair.next
		}
	}
	return changed
}

// pruneIssueSuggestionTargets drops suggestions whose target was deleted,
// archived or deactivated, and rewrites only the affected issues (found from
// the in-memory suggestion records) through the scoped issue-record path.
func (s *server) pruneIssueSuggestionTargets(ctx context.Context, job store.PostCommitJob, stale func(domain.IssueSuggestion) bool) error {
	var ids []string
	if s.store.BoundedMetadataEnabled() {
		var err error
		if ids, err = s.staleIssueSuggestionIssues(ctx, job.Workspace, stale); err != nil {
			return err
		}
		owned, closeOwned := beginIndependentMetadataOutputReads(ctx)
		defer closeOwned()
		ctx = owned
	} else {
		metadata, ok := s.store.WorkspaceMetadata(job.Workspace)
		if !ok {
			return nil
		}
		ids = []string{}
		for _, item := range metadata.IssueSuggestions {
			if stale(item) && !slices.Contains(ids, item.IssueID) {
				ids = append(ids, item.IssueID)
			}
		}
	}
	input := store.IssueSuggestionWrite{PruneProjects: job.Subject == "project"}
	var present map[string]bool
	if job.Subject == "issue" {
		input.PruneIssueIDs, input.PresentTargets = job.IDs, &present
	}
	ctx = store.ContextWithIssueSuggestionWrite(ctx, input)
	for start := 0; start < len(ids); start += 500 {
		batch := ids[start:min(start+500, len(ids))]
		selected := make(map[string]bool, len(batch))
		for _, id := range batch {
			selected[id] = true
		}
		err := s.store.MutateWorkspace(store.WithIssueRecordMutations(ctx, batch...), job.Workspace, "issue.suggestions_pruned", batch[0], nil, func(data *domain.Bootstrap) error {
			before := len(data.IssueSuggestions)
			data.IssueSuggestions = slices.DeleteFunc(data.IssueSuggestions, func(item domain.IssueSuggestion) bool {
				if !selected[item.IssueID] || present[item.SuggestedIssueID] || !stale(item) {
					return false
				}
				if job.Subject == "project" {
					project, err := fullProjectByID(data, item.SuggestedProjectID)
					return err != nil || project.ArchivedAt != nil
				}
				return true
			})
			if len(data.IssueSuggestions) == before {
				return store.ErrNoMutation
			}
			now := time.Now().UTC()
			for index := range data.Issues {
				if selected[data.Issues[index].ID] && syncIssueSuggestionTargets(data, &data.Issues[index]) {
					data.Issues[index].Version++
					data.Issues[index].UpdatedAt = now
				}
			}
			return nil
		})
		if err != nil && !errors.Is(err, store.ErrNoMutation) {
			log.Printf("prune issue suggestions workspace=%s: %v", job.Workspace, err)
			return err
		}
	}
	return nil
}

func issueSuggestionTargetKey(item domain.IssueSuggestion) string {
	return item.Type + "\x00" + firstNonEmpty(item.SuggestedIssueID, item.SuggestedProjectID, item.SuggestedUserID, item.SuggestedLabelID, item.SuggestedTeamID)
}

func (s *server) generateTriageIntelligenceForIssues(ctx context.Context, workspace string, issueIDs []string) ([]domain.Issue, error) {
	if s.store.BoundedMetadataEnabled() {
		return s.generateTriageIntelligenceForIssuesBounded(ctx, workspace, issueIDs)
	}
	var updated domain.Issue
	results := make([]domain.Issue, 0, len(issueIDs))
	generated := false
	actor := mcpActor{WorkspaceKey: workspace}
	if user, ok := ctx.Value(authUserContextKey{}).(domain.User); ok {
		actor.User = user
	}
	if actor.User.ID == "" && triageOnlyTeam(ctx) == "" {
		if metadata, ok := s.store.WorkspaceMetadata(workspace); ok {
			actor.User = metadata.Viewer
		}
	}
	if key, ok := ctx.Value(apiKeyContextKey{}).(domain.APIKey); ok {
		actor.APIKey = key
	}
	query, err := s.triageIssueQuery(ctx, actor)
	if err != nil {
		return nil, err
	}
	// The feature switch and the triage test (isTriageIssue: team settings,
	// with the team's states as their default) read only these fields; the
	// whole workspace is not copied after every issue edit (issue #244).
	metadata, ok := s.store.WorkspaceMetadataFields(workspace, "workspaceSettings", "teamSettings", "states")
	if completeIssueWriteReads.Load() {
		metadata, ok = s.store.WorkspaceMetadata(workspace)
	}
	if !ok || !triageIntelligenceEnabled(metadata.WorkspaceSettings) {
		return nil, store.ErrNoMutation
	}
	if s.agent.Enabled && !store.CompletesPostCommitWork(ctx) {
		// Like the reference app, model-backed suggestions are generated in the background:
		// the issue stays pending (no suggestionsGeneratedAt) until the run
		// writes its results, so the request never waits on the model. A single
		// issue being edited also gets its heuristic suggestions upgraded and,
		// after material title/description edits, regenerated (debounced);
		// bulk updates only start first generations.
		actor.WorkspaceKey = firstNonEmpty(metadata.Workspace.URLKey, actor.WorkspaceKey)
		single := len(issueIDs) == 1
		for _, issueID := range issueIDs {
			issue, readErr := s.store.AuthorizedIssueRecord(ctx, query, issueID)
			if readErr != nil || !isTriageIssue(&metadata, &issue) {
				continue
			}
			s.refreshTriageIntelligence(ctx, actor, &issue, triageRefreshScope{upgrade: single, edits: single})
		}
		return nil, store.ErrNoMutation
	}
	candidateSets := map[string][]domain.Issue{}
	var visible []string
	for _, issueID := range issueIDs {
		issue, readErr := s.store.AuthorizedIssueRecord(ctx, query, issueID)
		if readErr != nil {
			if !postCommitTriageObsolete(readErr) {
				return nil, readErr
			}
			continue
		}
		visible = append(visible, issueID)
		if !isTriageIssue(&metadata, &issue) {
			continue
		}
		candidates, candidateErr := s.triageCandidateIssues(ctx, &issue, query)
		if candidateErr != nil {
			return nil, candidateErr
		}
		candidateSets[issueID] = candidates
	}
	if len(candidateSets) == 0 {
		return nil, store.ErrNoMutation
	}
	issueIDs = visible
	if triageTeamAutoMove(metadata.WorkspaceSettings.FeatureSettings.TriageIntelligence) {
		ctx = store.WithIssueRenumbering(ctx)
	}
	err = s.store.MutateWorkspace(store.WithIssueRecordMutations(ctx, issueIDs...), workspace, "issue.suggestions_generated", "issue_suggestions_batch", nil, generateTriageMutation(ctx, issueIDs, candidateSets, &updated, &results, &generated))
	if err == nil && !generated {
		return nil, store.ErrNoMutation
	}
	return results, err
}

// generateTriageMutation stores heuristic suggestions for the scoped triage
// issues, scoring each against its candidate issues.
func generateTriageMutation(ctx context.Context, issueIDs []string, candidateSets map[string][]domain.Issue, updated *domain.Issue, results *[]domain.Issue, generated *bool) func(*domain.Bootstrap) error {
	team := triageOnlyTeam(ctx)
	return func(data *domain.Bootstrap) error {
		// A write that lost a race to another server runs the callback
		// again: the results are those of the attempt that commits.
		*updated, *results, *generated = domain.Issue{}, (*results)[:0], false
		// Candidates are appended after the scoped issues for scoring only.
		// They are search summaries, so even a candidate copy of another
		// scoped issue must never be written back over its full row.
		scoped := len(data.Issues)
		index, cache := newTriageCandidateIndex(nil), newTriageGenerationCache(nil)
		for _, issueID := range issueIDs {
			issue, err := issueByID(data, issueID)
			if err != nil {
				continue
			}
			if !triageIntelligenceEnabled(data.WorkspaceSettings) || !isTriageIssue(data, issue) || team != "" && issue.Team.ID != team {
				continue
			}
			data.Issues = append(data.Issues, candidateSets[issueID]...)
			issue, err = issueByID(data, issueID)
			if err != nil {
				continue
			}
			// Score candidates using the index and this generation's cached
			// project and label tokens.
			now := time.Now().UTC()
			if triageIntelligenceEnabled(data.WorkspaceSettings) && isTriageIssue(data, issue) {
				candidates := index.similarTriageIssues(data, issue)
				storeTriageSuggestions(data, issue, generateTeamIssueSuggestions(team, data, issue, now, candidates, cache), now, triageSourceHeuristic, "")
			}
			*updated = *issue
			*results = append(*results, *updated)
			*generated = true
		}
		allowed := map[string]bool{}
		for _, id := range issueIDs {
			allowed[id] = true
		}
		data.Issues = slices.DeleteFunc(data.Issues[:scoped], func(item domain.Issue) bool { return !allowed[item.ID] })
		if !*generated {
			return store.ErrNoMutation
		}
		return nil
	}
}

func (s *server) triageCandidateIssues(ctx context.Context, issue *domain.Issue, q store.IssueRecordQuery) ([]domain.Issue, error) {
	if issue == nil || strings.TrimSpace(issue.Title) == "" {
		return nil, nil
	}
	items := []domain.Issue{}
	err := s.triageCandidateIssuesVisit(ctx, issue, q, func(candidate domain.Issue) error {
		items = append(items, candidate)
		return nil
	})
	return items, err
}

func (s *server) triageCandidateIssuesVisit(ctx context.Context, issue *domain.Issue, q store.IssueRecordQuery, visit func(domain.Issue) error) error {
	if issue == nil || strings.TrimSpace(issue.Title) == "" {
		return nil
	}
	q.Limit, q.Summary, q.Archived = maxTriageSuggestionCandidates, true, "false"
	q.IncludeDescription = strings.TrimSpace(issue.Description) != ""
	terms := []string{issue.Title}
	for _, token := range strings.Fields(issue.Title) {
		if len([]rune(token)) >= 3 && !slices.Contains(terms, token) {
			terms = append(terms, token)
		}
		if len(terms) >= 8 {
			break
		}
	}
	q.CandidateCaller = store.TriageCandidates
	return s.store.SearchIssueCandidateTerms(ctx, q, terms, nil, maxTriageSuggestionCandidates, func(candidate domain.Issue) error {
		if candidate.ID != issue.ID {
			return visit(candidate)
		}
		return nil
	})
}

func slicesDeleteIssueSuggestions(items []domain.IssueSuggestion, issueID, keepID string) []domain.IssueSuggestion {
	result := items[:0]
	for _, item := range items {
		if item.IssueID == issueID && item.ID != keepID {
			continue
		}
		result = append(result, item)
	}
	return result
}

func generateIssueSuggestions(data *domain.Bootstrap, issue *domain.Issue, now time.Time) []domain.IssueSuggestion {
	return generateIssueSuggestionsWithCandidates(data, issue, now, similarTriageIssues(data, issue))
}

func generateIssueSuggestionsWithCandidates(data *domain.Bootstrap, issue *domain.Issue, now time.Time, candidates []triageSuggestionCandidate) []domain.IssueSuggestion {
	return generateIssueSuggestionsCached(data, issue, now, candidates, nil)
}

// generateIssueSuggestionsCached is generateIssueSuggestionsWithCandidates
// with the project and label tokens of a generation computed once (cache).
func generateIssueSuggestionsCached(data *domain.Bootstrap, issue *domain.Issue, now time.Time, candidates []triageSuggestionCandidate, cache *triageGenerationCache) []domain.IssueSuggestion {
	settings := data.WorkspaceSettings.FeatureSettings.TriageIntelligence
	result := make([]domain.IssueSuggestion, 0, 7)
	rank := 0
	add := func(kind, target string, score float64, reasons []string) {
		action, exists := triageActionForTarget(settings, kind, target)
		if !exists || action == "hide" || strings.TrimSpace(target) == "" {
			return
		}
		rank++
		metadata := map[string]any{
			"rank":    rank,
			"score":   score,
			"reasons": reasons,
			"source":  triageSourceHeuristic,
		}
		suggestion := domain.IssueSuggestion{
			ID:             fmt.Sprintf("issue_suggestion_%s_%d", idgen.Stamp(), rank),
			IssueID:        issue.ID,
			Type:           kind,
			State:          "active",
			StateChangedAt: now,
			Metadata:       metadata,
			CreatedAt:      now,
			UpdatedAt:      now,
		}
		switch kind {
		case "assignee":
			suggestion.SuggestedUserID = target
		case "project":
			suggestion.SuggestedProjectID = target
		case "label":
			suggestion.SuggestedLabelID = target
		case "team":
			suggestion.SuggestedTeamID = target
		case "similarIssue", "relatedIssue":
			suggestion.SuggestedIssueID = target
		default:
			return
		}
		result = append(result, suggestion)
	}

	duplicateID := ""
	for _, candidate := range candidates {
		if candidate.score < 0.52 {
			break
		}
		// A shared title can describe distinct findings.
		if candidate.descriptionScore >= 0.4 {
			add("similarIssue", candidate.issue.ID, candidate.score, duplicateReasons(issue, &candidate.issue))
			if len(result) > 0 {
				duplicateID = candidate.issue.ID
			}
			break
		}
	}
	for _, candidate := range candidates {
		if candidate.score < 0.18 {
			break
		}
		if candidate.issue.ID == duplicateID {
			continue
		}
		add("relatedIssue", candidate.issue.ID, candidate.score, relatedReasons(issue, &candidate.issue))
		if countSuggestionType(result, "relatedIssue") >= 3 {
			break
		}
	}

	if issue.Project == nil {
		if projectID, score, reasons := inferProjectCached(data, issue, candidates, cache); projectID != "" {
			add("project", projectID, score, reasons)
		}
	}
	if issue.Assignee == nil {
		if userID, score, reasons := inferAssignee(data, issue, candidates); userID != "" {
			add("assignee", userID, score, reasons)
		}
	}
	if labelID, score, reasons := inferLabelCached(data, issue, candidates, cache); labelID != "" {
		add("label", labelID, score, reasons)
	}
	if teamID, score, reasons := inferTeam(data, issue, candidates); teamID != "" {
		add("team", teamID, score, reasons)
	}
	return result
}

func countSuggestionType(items []domain.IssueSuggestion, kind string) int {
	count := 0
	for _, item := range items {
		if item.Type == kind {
			count++
		}
	}
	return count
}

func triageSuggestionAction(settings domain.TriageIntelligenceSettings, kind string) (string, bool) {
	var action string
	switch kind {
	case "assignee":
		action = settings.AssigneeAction
	case "project":
		action = settings.ProjectAction
	case "label":
		action = settings.LabelAction
	case "team":
		action = settings.TeamAction
	case "similarIssue":
		action = settings.DuplicateAction
	case "relatedIssue":
		action = settings.RelatedAction
	default:
		return "", false
	}
	if action == "" {
		action = "suggest"
	}
	return action, true
}

// triageValueRuleKinds are the suggestion kinds a per-value rule can target.
var triageValueRuleKinds = []string{"assignee", "project", "label", "team"}

// triageActionForTarget is the action for one suggestion: the per-value rule for its target (a user, project, label or
// team) when there is one, else the setting for its kind.
func triageActionForTarget(settings domain.TriageIntelligenceSettings, kind, target string) (string, bool) {
	action, exists := triageSuggestionAction(settings, kind)
	if !exists || target == "" {
		return action, exists
	}
	for _, rule := range settings.ValueRules {
		if rule.Kind == kind && rule.Value == target {
			return rule.Action, true
		}
	}
	return action, true
}

const maxTriageValueRules = 200

// normalizeTriageValueRules validates the per-value rules of a settings patch: a known kind and action, an existing
// target, and one rule per target (the last wins). A rule equal to its kind's default is kept: it still pins the value
// when the default changes later.
func normalizeTriageValueRules(data *domain.Bootstrap, settings *domain.TriageIntelligenceSettings) error {
	if len(settings.ValueRules) > maxTriageValueRules {
		return fmt.Errorf("%w: at most %d Triage Intelligence value rules", errInvalid, maxTriageValueRules)
	}
	rules := make([]domain.TriageValueRule, 0, len(settings.ValueRules))
	index := map[string]int{}
	for _, rule := range settings.ValueRules {
		rule.Kind, rule.Value, rule.Action = strings.TrimSpace(rule.Kind), strings.TrimSpace(rule.Value), strings.TrimSpace(rule.Action)
		if !slices.Contains(triageValueRuleKinds, rule.Kind) || !slices.Contains([]string{"suggest", "auto", "hide"}, rule.Action) {
			return fmt.Errorf("%w: invalid Triage Intelligence value rule", errInvalid)
		}
		known := false
		switch rule.Kind {
		case "assignee":
			known = userByID(data, rule.Value) != nil
		case "project":
			known = projectByID(data, rule.Value) != nil
		case "label":
			known = labelByID(data, rule.Value) != nil
		case "team":
			known = teamByID(data, rule.Value) != nil
		}
		if !known {
			return fmt.Errorf("%w: unknown %s in Triage Intelligence value rule", errInvalid, rule.Kind)
		}
		key := rule.Kind + "\x00" + rule.Value
		if at, seen := index[key]; seen {
			rules[at] = rule
			continue
		}
		index[key] = len(rules)
		rules = append(rules, rule)
	}
	if len(rules) == 0 {
		rules = nil
	}
	settings.ValueRules = rules
	return nil
}

// triageSuggestionTarget is the id a suggestion points at.
func triageSuggestionTarget(suggestion *domain.IssueSuggestion) string {
	switch suggestion.Type {
	case "assignee":
		return suggestion.SuggestedUserID
	case "project":
		return suggestion.SuggestedProjectID
	case "label":
		return suggestion.SuggestedLabelID
	case "team":
		return suggestion.SuggestedTeamID
	case "similarIssue", "relatedIssue":
		return suggestion.SuggestedIssueID
	}
	return ""
}

func similarTriageIssues(data *domain.Bootstrap, issue *domain.Issue) []triageSuggestionCandidate {
	if issue == nil {
		return nil
	}
	score := triageIssueScorer(issue)
	candidates := make([]triageSuggestionCandidate, 0, min(len(data.Issues), maxTriageSuggestionCandidates))
	for index := range data.Issues {
		if len(candidates) >= maxTriageSuggestionCandidates {
			break
		}
		if candidate, ok := score(data.Issues[index]); ok {
			candidates = append(candidates, candidate)
		}
	}
	sortTriageSuggestionCandidates(candidates)
	return candidates
}

func triageIssueScorer(issue *domain.Issue) func(domain.Issue) (triageSuggestionCandidate, bool) {
	s := newTriageIssueScore(issue)
	return func(candidate domain.Issue) (triageSuggestionCandidate, bool) {
		if !s.eligible(candidate) {
			return triageSuggestionCandidate{}, false
		}
		titleScore := triageSimilarity(s.title, triageTokens(candidate.Title))
		descriptionScore := triageSimilarity(s.description, triageTokens(truncateTriageText(candidate.Description)))
		return s.finish(candidate, titleScore, descriptionScore)
	}
}

// triageIssueScore scores candidates against one issue (triageIssueScorer);
// the candidate index supplies the similarities from its token counts.
type triageIssueScore struct {
	issue              *domain.Issue
	title, description map[string]bool
	labels             map[string]bool
}

func newTriageIssueScore(issue *domain.Issue) triageIssueScore {
	s := triageIssueScore{
		issue:       issue,
		title:       triageTokens(issue.Title),
		description: triageTokens(truncateTriageText(issue.Description)),
		labels:      make(map[string]bool, len(issue.Labels)),
	}
	for _, label := range issue.Labels {
		s.labels[label.ID] = true
	}
	return s
}

func (s triageIssueScore) eligible(candidate domain.Issue) bool {
	return candidate.ID != s.issue.ID && candidate.ArchivedAt == nil && candidate.State.Type != "completed" && candidate.State.Type != "canceled"
}

func (s triageIssueScore) finish(candidate domain.Issue, titleScore, descriptionScore float64) (triageSuggestionCandidate, bool) {
	issue := s.issue
	// Round each product before adding, as in triageSimilarityCount.
	score := float64(titleScore*0.72) + float64(descriptionScore*0.18)
	if candidate.Team.ID == issue.Team.ID {
		score += 0.04
	}
	if issue.Project != nil && candidate.Project != nil && issue.Project.ID == candidate.Project.ID {
		score += 0.05
	}
	for _, label := range candidate.Labels {
		if s.labels[label.ID] {
			score += 0.03
			break
		}
	}
	score = minFloat(1, score)
	if score < 0.14 {
		return triageSuggestionCandidate{}, false
	}
	return triageSuggestionCandidate{
		issue: candidate, score: score, titleScore: titleScore, descriptionScore: descriptionScore,
	}, true
}

func sortTriageSuggestionCandidates(candidates []triageSuggestionCandidate) {
	sort.SliceStable(candidates, func(i, j int) bool {
		if candidates[i].score == candidates[j].score {
			return candidates[i].issue.UpdatedAt.After(candidates[j].issue.UpdatedAt)
		}
		return candidates[i].score > candidates[j].score
	})
}

func previewIssueSuggestions(data *domain.Bootstrap, text, teamID string) []triageSuggestionPreview {
	text = strings.TrimSpace(text)
	if text == "" {
		return []triageSuggestionPreview{}
	}
	probe := domain.Issue{Title: text, Team: domain.Team{ID: teamID}}
	candidates := similarTriageIssues(data, &probe)
	result := make([]triageSuggestionPreview, 0, 4)
	seen := map[string]bool{}
	add := func(kind, id string) {
		if id == "" || seen[kind+":"+id] {
			return
		}
		seen[kind+":"+id] = true
		result = append(result, triageSuggestionPreview{Type: kind, ID: id})
	}
	if len(candidates) > 0 {
		best := candidates[0]
		if best.issue.Assignee != nil {
			add("assignee", best.issue.Assignee.ID)
		}
		if best.issue.Project != nil {
			add("project", best.issue.Project.ID)
		}
		if len(best.issue.Labels) > 0 {
			add("label", best.issue.Labels[0].ID)
		}
		add("team", best.issue.Team.ID)
	}
	if len(result) < 4 {
		if projectID, _, _ := inferProject(data, &probe, candidates); projectID != "" {
			add("project", projectID)
		}
	}
	if len(result) < 4 {
		if userID, _, _ := inferAssignee(data, &probe, candidates); userID != "" {
			add("assignee", userID)
		}
	}
	if len(result) < 4 {
		if labelID, _, _ := inferLabel(data, &probe, candidates); labelID != "" {
			add("label", labelID)
		}
	}
	return result
}

// triageScores is a score per suggestion target that remembers the order the
// targets were first scored in. best breaks a tie toward the earliest of
// them, a choice the former map iteration could also make, so equal scores
// pick the same target on every run.
type triageScores struct {
	values map[string]float64
	order  []string
}

func newTriageScores() *triageScores {
	return &triageScores{values: map[string]float64{}}
}

func (s *triageScores) note(id string) {
	if _, seen := s.values[id]; !seen {
		s.order = append(s.order, id)
	}
}

func (s *triageScores) add(id string, delta float64) {
	s.note(id)
	s.values[id] += delta
}

// raise sets id's score to score when that is higher.
func (s *triageScores) raise(id string, score float64) {
	if score > s.values[id] {
		s.note(id)
		s.values[id] = score
	}
}

func (s *triageScores) best(keep func(string) bool) (string, float64) {
	var bestID string
	var bestScore float64
	for _, id := range s.order {
		if keep != nil && !keep(id) {
			continue
		}
		if score := s.values[id]; score > bestScore {
			bestID, bestScore = id, score
		}
	}
	return bestID, bestScore
}

func inferProject(data *domain.Bootstrap, issue *domain.Issue, candidates []triageSuggestionCandidate) (string, float64, []string) {
	return inferProjectCached(data, issue, candidates, nil)
}

func inferProjectCached(data *domain.Bootstrap, issue *domain.Issue, candidates []triageSuggestionCandidate, cache *triageGenerationCache) (string, float64, []string) {
	if issue.Project != nil || len(data.Projects) == 0 {
		return "", 0, nil
	}
	issueTokens := triageTokens(issue.Title, truncateTriageText(issue.Description), data.WorkspaceSettings.FeatureSettings.TriageIntelligence.WorkspaceGuidance)
	scores := newTriageScores()
	reasons := map[string][]string{}
	for _, candidate := range candidates[:min(len(candidates), 12)] {
		if candidate.issue.Project == nil {
			continue
		}
		id := candidate.issue.Project.ID
		scores.add(id, candidate.score)
		reasons[id] = append(reasons[id], fmt.Sprintf("%s is linked to a closely related issue.", identifierOrTitle(&candidate.issue)))
	}
	for index := range data.Projects {
		project := &data.Projects[index]
		if project.ArchivedAt != nil {
			continue
		}
		score := triageSimilarity(issueTokens, cache.tokens(cache.projectTokens(), project.ID, project.Name, project.Summary, project.Description))
		scores.raise(project.ID, score)
		if score >= 0.3 {
			reasons[project.ID] = append(reasons[project.ID], "The project name and context overlap with this request.")
		}
		if project.Lead != nil && project.Lead.ID == issue.Creator.ID {
			scores.add(project.ID, 0.04)
		}
	}
	bestID, bestScore := scores.best(nil)
	if bestScore < 0.22 {
		return "", 0, nil
	}
	if len(reasons[bestID]) == 0 {
		reasons[bestID] = []string{"The project is the closest match in the current workspace."}
	}
	return bestID, minFloat(1, bestScore), uniqueStrings(reasons[bestID])
}

func inferAssignee(data *domain.Bootstrap, issue *domain.Issue, candidates []triageSuggestionCandidate) (string, float64, []string) {
	if issue.Assignee != nil {
		return "", 0, nil
	}
	scores := newTriageScores()
	reasons := map[string][]string{}
	for _, candidate := range candidates[:min(len(candidates), 12)] {
		if candidate.issue.Assignee != nil {
			id := candidate.issue.Assignee.ID
			scores.add(id, candidate.score)
			reasons[id] = append(reasons[id], fmt.Sprintf("Assigned to related issue %s.", identifierOrTitle(&candidate.issue)))
		}
	}
	for index := range data.Projects {
		project := &data.Projects[index]
		if project.Lead != nil && project.Lead.ID != "" && project.ID == issueProjectID(issue) {
			scores.add(project.Lead.ID, 0.28)
			reasons[project.Lead.ID] = append(reasons[project.Lead.ID], "Leads the issue's project.")
		}
	}
	// Conservative: creating the issue (or a related one) is not
	// evidence of ownership, so creators get no assignee bonus.
	bestID, bestScore := scores.best(func(id string) bool { return userByID(data, id) != nil })
	if bestID == "" || bestScore < 0.35 {
		return "", 0, nil
	}
	return bestID, minFloat(1, bestScore), uniqueStrings(reasons[bestID])
}

func inferLabel(data *domain.Bootstrap, issue *domain.Issue, candidates []triageSuggestionCandidate) (string, float64, []string) {
	return inferLabelCached(data, issue, candidates, nil)
}

func inferLabelCached(data *domain.Bootstrap, issue *domain.Issue, candidates []triageSuggestionCandidate, cache *triageGenerationCache) (string, float64, []string) {
	if len(issue.Labels) > 0 || len(data.Labels) == 0 {
		return "", 0, nil
	}
	issueTokens := triageTokens(issue.Title, truncateTriageText(issue.Description), data.WorkspaceSettings.FeatureSettings.TriageIntelligence.WorkspaceGuidance)
	scores := newTriageScores()
	reasons := map[string][]string{}
	for _, candidate := range candidates[:min(len(candidates), 12)] {
		for _, label := range candidate.issue.Labels {
			scores.add(label.ID, candidate.score)
			reasons[label.ID] = append(reasons[label.ID], fmt.Sprintf("Applied to related issue %s.", identifierOrTitle(&candidate.issue)))
		}
	}
	for index := range data.Labels {
		label := &data.Labels[index]
		if label.ArchivedAt != nil || (label.ResourceType != "" && label.ResourceType != "issue") {
			continue
		}
		score := triageSimilarity(issueTokens, cache.tokens(cache.labelTokens(), label.ID, label.Name, label.Description))
		scores.raise(label.ID, score)
		if score >= 0.35 {
			reasons[label.ID] = append(reasons[label.ID], "The label name and description match the request.")
		}
	}
	bestID, bestScore := scores.best(nil)
	if bestID == "" || bestScore < 0.2 {
		return "", 0, nil
	}
	return bestID, minFloat(1, bestScore), uniqueStrings(reasons[bestID])
}

func inferTeam(data *domain.Bootstrap, issue *domain.Issue, candidates []triageSuggestionCandidate) (string, float64, []string) {
	scores := newTriageScores()
	reasons := map[string][]string{}
	for _, candidate := range candidates[:min(len(candidates), 12)] {
		id := candidate.issue.Team.ID
		if id == "" || id == issue.Team.ID {
			continue
		}
		scores.add(id, candidate.score)
		reasons[id] = append(reasons[id], fmt.Sprintf("%s belongs to this team.", identifierOrTitle(&candidate.issue)))
	}
	for index := range data.Projects {
		project := &data.Projects[index]
		if project.ID != issueProjectID(issue) {
			continue
		}
		for _, teamID := range project.TeamIDs {
			if teamID != issue.Team.ID {
				scores.add(teamID, 0.3)
				reasons[teamID] = append(reasons[teamID], "The issue's project is owned by this team.")
			}
		}
	}
	bestID, bestScore := scores.best(func(id string) bool { return teamByID(data, id) != nil })
	if bestID == "" || bestScore < 0.25 {
		return "", 0, nil
	}
	return bestID, minFloat(1, bestScore), uniqueStrings(reasons[bestID])
}

// triageTeamAutoMove reports whether generated team suggestions may be
// applied at once, moving the issue (and renumbering it, see moveIssueToTeam).
func triageTeamAutoMove(settings domain.TriageIntelligenceSettings) bool {
	if action, _ := triageSuggestionAction(settings, "team"); action == "auto" {
		return true
	}
	return slices.ContainsFunc(settings.ValueRules, func(rule domain.TriageValueRule) bool { return rule.Kind == "team" && rule.Action == "auto" })
}

func applyTriageSuggestionAction(data *domain.Bootstrap, issue *domain.Issue, suggestion *domain.IssueSuggestion, now time.Time) bool {
	action, exists := triageActionForTarget(data.WorkspaceSettings.FeatureSettings.TriageIntelligence, suggestion.Type, triageSuggestionTarget(suggestion))
	if !exists || action != "auto" {
		return false
	}
	if err := applyIssueSuggestion(data, issue, suggestion, now); err != nil {
		return false
	}
	return true
}

func applyIssueSuggestion(data *domain.Bootstrap, issue *domain.Issue, suggestion *domain.IssueSuggestion, now time.Time) error {
	switch suggestion.Type {
	case "assignee":
		user := userByID(data, suggestion.SuggestedUserID)
		if user == nil {
			return errInvalid
		}
		issue.Assignee = user
	case "project":
		project := projectByID(data, suggestion.SuggestedProjectID)
		if project == nil {
			return errInvalid
		}
		issue.Project = project
		issue.ProjectMilestoneID = nil
	case "label":
		label := labelByID(data, suggestion.SuggestedLabelID)
		if label == nil {
			return errInvalid
		}
		if !slicesContainsIssueLabel(issue.Labels, label.ID) {
			issue.Labels = append(issue.Labels, *label)
		}
	case "team":
		team := teamByID(data, suggestion.SuggestedTeamID)
		if team == nil || team.ArchivedAt != nil || team.RetiredAt != nil {
			return errInvalid
		}
		if issue.Team.ID == team.ID {
			return nil
		}
		// A triage issue lands in the new team's default (triage) status.
		settings := teamSettings(data, team.ID)
		nextState := stateForTeam(data, team.ID, settings.DefaultStateID)
		if nextState == nil {
			states := statesForTeam(data, team.ID)
			if len(states) == 0 {
				return errInvalid
			}
			nextState = &states[0]
		}
		changes := map[string]string{}
		moveIssueToTeam(data, issue, *team, nextState, changes)
		appendActivity(data, issue.ID, "issue.updated", data.Viewer, changes)
	case "similarIssue":
		target := issueByIDValue(data, suggestion.SuggestedIssueID)
		if target == nil {
			return errInvalid
		}
		addBidirectionalIssueRelation(data, issue, target, "duplicate", now)
	case "relatedIssue":
		target := issueByIDValue(data, suggestion.SuggestedIssueID)
		if target == nil {
			return errInvalid
		}
		addBidirectionalIssueRelation(data, issue, target, "related", now)
	default:
		return errInvalid
	}
	return nil
}

func addBidirectionalIssueRelation(data *domain.Bootstrap, issue, target *domain.Issue, relationType string, now time.Time) {
	if issue == nil || target == nil || issue.ID == target.ID || hasIssueRelation(issue, target.ID, relationType) {
		return
	}
	relation := domain.IssueRelation{
		ID:             idgen.New("relation_"),
		Type:           relationType,
		IssueID:        issue.ID,
		RelatedIssueID: target.ID,
	}
	issue.Relations = append(issue.Relations, relation)
	if targetIssue, err := issueByID(data, target.ID); err == nil {
		targetIssue.Relations = append(targetIssue.Relations, domain.IssueRelation{
			ID:             relation.ID,
			Type:           relationType,
			IssueID:        target.ID,
			RelatedIssueID: issue.ID,
		})
	}
}

func issueProjectID(issue *domain.Issue) string {
	if issue == nil || issue.Project == nil {
		return ""
	}
	return issue.Project.ID
}

func teamByID(data *domain.Bootstrap, id string) *domain.Team {
	for index := range data.Teams {
		if data.Teams[index].ID == id {
			team := data.Teams[index]
			return &team
		}
	}
	return nil
}

func labelByID(data *domain.Bootstrap, id string) *domain.IssueLabel {
	for index := range data.Labels {
		if data.Labels[index].ID == id {
			label := data.Labels[index]
			return &label
		}
	}
	return nil
}

func issueByIDValue(data *domain.Bootstrap, id string) *domain.Issue {
	if id == "" {
		return nil
	}
	for index := range data.Issues {
		if data.Issues[index].ID == id {
			issue := data.Issues[index]
			return &issue
		}
	}
	return nil
}

func hasIssueRelation(issue *domain.Issue, relatedID, relationType string) bool {
	for _, relation := range issue.Relations {
		if relation.RelatedIssueID == relatedID && relation.Type == relationType {
			return true
		}
	}
	return false
}

func slicesContainsIssueLabel(labels []domain.IssueLabel, id string) bool {
	for _, label := range labels {
		if label.ID == id {
			return true
		}
	}
	return false
}

func duplicateReasons(issue, candidate *domain.Issue) []string {
	reasons := []string{fmt.Sprintf("Title and description overlap strongly with %s.", identifierOrTitle(candidate))}
	if issue.Team.ID == candidate.Team.ID {
		reasons = append(reasons, "Both issues are in the same team.")
	}
	if issue.Project != nil && candidate.Project != nil && issue.Project.ID == candidate.Project.ID {
		reasons = append(reasons, "Both issues are linked to the same project.")
	}
	return reasons
}

func relatedReasons(issue, candidate *domain.Issue) []string {
	reasons := []string{fmt.Sprintf("The wording and context are similar to %s.", identifierOrTitle(candidate))}
	if len(candidate.Labels) > 0 {
		reasons = append(reasons, "The related issue carries matching labels.")
	}
	if issue.Team.ID == candidate.Team.ID {
		reasons = append(reasons, "Both issues belong to the same team.")
	}
	return reasons
}

func identifierOrTitle(issue *domain.Issue) string {
	if issue == nil {
		return "the related issue"
	}
	if issue.Identifier != "" {
		return issue.Identifier
	}
	return issue.Title
}

func truncateTriageText(value string) string {
	runes := []rune(value)
	if len(runes) > maxTriageSuggestionTextRunes {
		runes = runes[:maxTriageSuggestionTextRunes]
	}
	return string(runes)
}

func triageTokens(values ...string) map[string]bool {
	tokens := map[string]bool{}
	for _, value := range values {
		var word []rune
		flush := func() {
			if len(word) < 2 {
				word = word[:0]
				return
			}
			tokens[strings.ToLower(string(word))] = true
			word = word[:0]
		}
		for _, character := range strings.ToLower(value) {
			if unicode.IsLetter(character) || unicode.IsDigit(character) {
				word = append(word, character)
				continue
			}
			flush()
		}
		flush()
		for _, segment := range strings.FieldsFunc(value, func(character rune) bool {
			return !unicode.IsLetter(character) && !unicode.IsDigit(character)
		}) {
			runes := []rune(segment)
			if len(runes) < 2 {
				continue
			}
			cjk := 0
			for _, character := range runes {
				if unicode.In(character, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Hangul) {
					cjk++
				}
			}
			if cjk == 0 {
				continue
			}
			for size := 2; size <= 4 && size <= len(runes); size++ {
				for index := 0; index+size <= len(runes); index++ {
					tokens[strings.ToLower(string(runes[index:index+size]))] = true
				}
			}
		}
	}
	return tokens
}

func triageSimilarity(left, right map[string]bool) float64 {
	if len(left) == 0 || len(right) == 0 {
		return 0
	}
	intersection := 0
	for token := range left {
		if right[token] {
			intersection++
		}
	}
	return triageSimilarityCount(intersection, len(left), len(right))
}

// triageSimilarityCount is triageSimilarity from the sizes of both token sets
// and their intersection.
func triageSimilarityCount(intersection, left, right int) float64 {
	if left == 0 || right == 0 {
		return 0
	}
	union := left + right - intersection
	if union == 0 {
		return 0
	}
	coverage := float64(intersection) / float64(min(left, right))
	jaccard := float64(intersection) / float64(union)
	// Round each product before adding so the scan and index agree even if
	// inlining leads the compiler to fuse different multiply-adds.
	return float64(coverage*0.72) + float64(jaccard*0.28)
}

func minFloat(left, right float64) float64 {
	if left < right {
		return left
	}
	return right
}

func (s *server) previewIssueSuggestions(w http.ResponseWriter, r *http.Request) {
	text := strings.TrimSpace(r.URL.Query().Get("text"))
	if len([]rune(text)) > 500 {
		writeError(w, http.StatusBadRequest, "text is too long")
		return
	}
	teamID := strings.TrimSpace(r.URL.Query().Get("teamId"))
	if s.store.BoundedMetadataEnabled() {
		s.previewIssueSuggestionsBounded(w, r, text, teamID)
		return
	}
	actor := mcpActor{WorkspaceKey: workspaceKey(r), User: authUser(r)}
	if actor.User.ID == "" {
		if metadata, ok := s.store.WorkspaceMetadata(actor.WorkspaceKey); ok {
			actor.User = metadata.Viewer
		}
	}
	if key, ok := r.Context().Value(apiKeyContextKey{}).(domain.APIKey); ok {
		actor.APIKey = key
	}
	data, err := s.mcpWorkspaceData(r.Context(), actor)
	if err != nil {
		issueRecordsError(w, err)
		return
	}
	s.writeIssueSuggestionPreview(w, r, actor, data, text, teamID)
}

// writeIssueSuggestionPreview scores text against candidate issues and the
// viewer's projected workspace.
func (s *server) writeIssueSuggestionPreview(w http.ResponseWriter, r *http.Request, actor mcpActor, data domain.Bootstrap, text, teamID string) {
	if teamID == "" && len(data.Teams) > 0 {
		teamID = data.Teams[0].ID
	}
	query, err := s.mcpIssueQuery(r.Context(), actor)
	if err != nil {
		issueRecordsError(w, err)
		return
	}
	probe := domain.Issue{Title: text, Team: domain.Team{ID: teamID}}
	candidates, err := s.triageCandidateIssues(r.Context(), &probe, query)
	if err != nil {
		issueRecordsError(w, err)
		return
	}
	data.Issues = candidates
	writeJSON(w, http.StatusOK, map[string]any{"suggestions": previewIssueSuggestions(&data, text, teamID)})
}

func (s *server) listIssueSuggestions(w http.ResponseWriter, r *http.Request) {
	if read, ok := r.Context().Value(triagePointReadKey{}).(*triagePointRead); ok {
		s.listPointTriageSuggestions(w, r, read)
		return
	}
	if s.store.BoundedMetadataEnabled() {
		s.listIssueSuggestionsBounded(w, r)
		return
	}
	actor := mcpActor{WorkspaceKey: workspaceKey(r), User: authUser(r)}
	if actor.User.ID == "" {
		if metadata, ok := s.store.WorkspaceMetadata(actor.WorkspaceKey); ok {
			actor.User = metadata.Viewer
		}
	}
	if key, ok := r.Context().Value(apiKeyContextKey{}).(domain.APIKey); ok {
		actor.APIKey = key
	}
	data, err := s.mcpWorkspaceData(r.Context(), actor)
	if err != nil {
		issueRecordsError(w, err)
		return
	}
	query, err := s.mcpIssueQuery(r.Context(), actor)
	if err != nil {
		issueRecordsError(w, err)
		return
	}
	issue, err := s.store.AuthorizedIssueRecord(r.Context(), query, r.PathValue("id"))
	if err != nil {
		writeError(w, http.StatusNotFound, "issue not found")
		return
	}
	running := false
	if metadata, ok := s.store.WorkspaceMetadata(actor.WorkspaceKey); ok {
		runActor := actor
		runActor.WorkspaceKey = firstNonEmpty(metadata.Workspace.URLKey, actor.WorkspaceKey)
		running = s.triageRunActive(runActor.WorkspaceKey, issue.ID)
		data.IssueSuggestions = slices.DeleteFunc(metadata.IssueSuggestions, func(item domain.IssueSuggestion) bool {
			if item.IssueID != issue.ID || item.IsSelfTarget() {
				return true
			}
			if item.SuggestedIssueID != "" {
				_, targetErr := s.store.AuthorizedIssueRecord(r.Context(), query, item.SuggestedIssueID)
				if targetErr != nil {
					return true
				}
			}
			if item.SuggestedProjectID != "" && !slices.ContainsFunc(data.Projects, func(project domain.Project) bool { return project.ID == item.SuggestedProjectID }) {
				return true
			}
			if item.SuggestedLabelID != "" && !slices.ContainsFunc(data.Labels, func(label domain.IssueLabel) bool { return label.ID == item.SuggestedLabelID }) {
				return true
			}
			if item.SuggestedTeamID != "" && !slices.ContainsFunc(data.Teams, func(team domain.Team) bool { return team.ID == item.SuggestedTeamID }) {
				return true
			}
			return false
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"issueId":                issue.ID,
		"suggestionsGeneratedAt": issue.SuggestionsGeneratedAt,
		"suggestions":            activeIssueSuggestions(&data, issue.ID),
		// pending: a generation has not finished yet (the model runs in the
		// background after the issue enters triage, is edited, or its
		// heuristic suggestions are being replaced).
		"pending":  issue.SuggestionsGeneratedAt == nil || running,
		"source":   issue.SuggestionsSource,
		"thinking": issue.SuggestionsThinking,
	})
}

func (s *server) refreshIssueSuggestions(w http.ResponseWriter, r *http.Request) {
	if read, ok := r.Context().Value(triagePointReadKey{}).(*triagePointRead); ok {
		s.enqueueTriageRefresh(w, r, read)
		return
	}
	id := r.PathValue("id")
	actor := mcpActor{WorkspaceKey: workspaceKey(r), User: authUser(r)}
	if key, ok := r.Context().Value(apiKeyContextKey{}).(domain.APIKey); ok {
		actor.APIKey = key
	}
	if actor.User.ID == "" {
		if s.store.BoundedMetadataEnabled() {
			// Legacy WorkspaceMetadata ignores cancellation; the run service
			// still receives the original request context and error ordering.
			read, ok, err := s.store.BeginInstalledViewerRead(context.WithoutCancel(r.Context()), actor.WorkspaceKey)
			if err != nil {
				respondMutation(w, err, http.StatusOK, nil)
				return
			}
			if ok {
				defer read.Close()
				actor.User = read.Viewer()
			}
		} else if metadata, ok := s.store.WorkspaceMetadata(actor.WorkspaceKey); ok {
			actor.User = metadata.Viewer
		}
	}
	_, updated, err := s.runTriageIntelligence(r.Context(), actor, id, triageRunOptions{useAI: true, bumpVersion: true, eventType: "issue.suggestions_refreshed"})
	if err == nil {
		updated, err = s.store.LiveIssueLabelSuggestions(r.Context(), actor.WorkspaceKey, updated)
	}
	if updated == nil {
		updated = []domain.IssueSuggestion{}
	}
	respondMutation(w, err, http.StatusOK, updated)
}

func (s *server) acceptIssueSuggestion(w http.ResponseWriter, r *http.Request) {
	s.updateIssueSuggestionState(w, r, true)
}

func (s *server) dismissIssueSuggestion(w http.ResponseWriter, r *http.Request) {
	s.updateIssueSuggestionState(w, r, false)
}

func (s *server) updateIssueSuggestionState(w http.ResponseWriter, r *http.Request, accept bool) {
	if s.store.BoundedMetadataEnabled() {
		s.updateIssueSuggestionStateBounded(w, r, accept)
		return
	}
	issueID := r.PathValue("id")
	suggestionID := r.PathValue("suggestionId")
	eventType := "issue.suggestion_dismissed"
	if accept {
		eventType = "issue.suggestion_accepted"
	}
	var updated domain.IssueSuggestion
	ctx := r.Context()
	metadata, ok := s.store.WorkspaceMetadata(workspaceKey(r))
	if !ok {
		respondMutation(w, store.ErrAuthForbidden, http.StatusOK, updated)
		return
	}
	var targetID string
	for _, item := range metadata.IssueSuggestions {
		if item.ID == suggestionID {
			if item.IsSelfTarget() {
				respondMutation(w, errNotFound, http.StatusOK, updated)
				return
			}
			targetID = item.SuggestedIssueID
			break
		}
	}
	actor := mcpActor{WorkspaceKey: workspaceKey(r), User: authUser(r)}
	if actor.User.ID == "" {
		actor.User = metadata.Viewer
	}
	if key, ok := r.Context().Value(apiKeyContextKey{}).(domain.APIKey); ok {
		actor.APIKey = key
	}
	query, queryErr := s.mcpIssueQuery(r.Context(), actor)
	if queryErr != nil {
		respondMutation(w, queryErr, http.StatusOK, updated)
		return
	}
	if targetID != "" {
		if _, queryErr = s.store.AuthorizedIssueRecord(r.Context(), query, targetID); queryErr != nil {
			respondMutation(w, store.ErrAuthForbidden, http.StatusOK, updated)
			return
		}
	}
	visible, visibleErr := s.mcpWorkspaceData(r.Context(), actor)
	if visibleErr != nil {
		respondMutation(w, visibleErr, http.StatusOK, updated)
		return
	}
	for _, item := range metadata.IssueSuggestions {
		if item.ID != suggestionID {
			continue
		}
		if item.SuggestedProjectID != "" && !slices.ContainsFunc(visible.Projects, func(project domain.Project) bool { return project.ID == item.SuggestedProjectID }) || item.SuggestedTeamID != "" && !slices.ContainsFunc(visible.Teams, func(team domain.Team) bool { return team.ID == item.SuggestedTeamID }) || item.SuggestedLabelID != "" && !slices.ContainsFunc(visible.Labels, func(label domain.IssueLabel) bool { return label.ID == item.SuggestedLabelID }) {
			respondMutation(w, store.ErrAuthForbidden, http.StatusOK, updated)
			return
		}
		if accept && item.Type == "team" && item.SuggestedTeamID != "" {
			// Accepting a team suggestion moves the issue like the team picker.
			if message := issueTeamMoveForbidden(s, visible, item.SuggestedTeamID); message != "" {
				writeError(w, http.StatusForbidden, message)
				return
			}
			ctx = store.WithIssueRenumbering(ctx)
		}
		break
	}
	scope := []string{issueID}
	if targetID != "" {
		scope = append(scope, targetID)
	}
	err := s.store.MutateWorkspace(store.WithIssueRecordMutations(ctx, scope...), workspaceKey(r), eventType, suggestionID, nil, issueSuggestionStateMutation(issueID, suggestionID, accept, &updated))
	s.respondIssueSuggestionMutation(w, r, updated, err)
}

func (s *server) respondIssueSuggestionMutation(w http.ResponseWriter, r *http.Request, updated domain.IssueSuggestion, err error) {
	if err == nil && updated.SuggestedLabelID != "" {
		items, readErr := s.store.LiveIssueLabelSuggestions(r.Context(), workspaceKey(r), []domain.IssueSuggestion{updated})
		err = readErr
		if err == nil && len(items) == 0 {
			err = errNotFound
		}
	}
	respondMutation(w, err, http.StatusOK, updated)
}

// issueSuggestionStateMutation accepts or dismisses one active suggestion of
// issueID, capturing the stored result in updated.
func issueSuggestionStateMutation(issueID, suggestionID string, accept bool, updated *domain.IssueSuggestion) func(*domain.Bootstrap) error {
	return func(data *domain.Bootstrap) error {
		index := -1
		for itemIndex := range data.IssueSuggestions {
			item := &data.IssueSuggestions[itemIndex]
			if item.ID == suggestionID && item.IssueID == issueID && item.State == "active" && !item.IsSelfTarget() {
				index = itemIndex
				break
			}
		}
		if index < 0 {
			return errNotFound
		}
		issue, err := issueByID(data, issueID)
		if err != nil {
			return err
		}
		now := time.Now().UTC()
		suggestion := &data.IssueSuggestions[index]
		if id := suggestion.SuggestedLabelID; id != "" && labelByID(data, id) == nil {
			return errNotFound
		}
		if accept {
			if err := applyIssueSuggestion(data, issue, suggestion, now); err != nil {
				return err
			}
			suggestion.State = "accepted"
			for other := range data.IssueSuggestions {
				item := &data.IssueSuggestions[other]
				if item.ID != suggestion.ID && item.IssueID == issueID && item.State == "active" && item.Type == suggestion.Type && !item.IsSelfTarget() {
					item.State = "dismissed"
					item.StateChangedAt = now
					item.UpdatedAt = now
				}
			}
			issue.UpdatedAt = now
			issue.Version++
			appendActivity(data, issue.ID, "issue.suggestion_accepted", data.Viewer, map[string]string{
				"type": suggestion.Type,
			})
		} else {
			suggestion.State = "dismissed"
		}
		suggestion.StateChangedAt = now
		suggestion.UpdatedAt = now
		*updated = *suggestion
		if syncIssueSuggestionTargets(data, issue) && !accept {
			issue.UpdatedAt = now
			issue.Version++
		}
		return nil
	}
}
