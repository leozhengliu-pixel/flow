package main

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// withIssueScope runs a workspace mutation against just the named issue
// records (typically ids the callback validates) instead of loading every
// issue and content record in the workspace.
func withIssueScope(ctx context.Context, ids ...*string) context.Context {
	return store.WithMutationScope(ctx, store.MutationScope{IssueIDs: scopeIDs(ids...)})
}

func scopeIDs(ids ...*string) []string {
	result := []string{}
	for _, id := range ids {
		if id == nil {
			continue
		}
		for _, value := range []string{*id, strings.TrimSpace(*id)} {
			if value != "" && !slices.Contains(result, value) {
				result = append(result, value)
			}
		}
	}
	return result
}

// releaseMutationScope loads the issues a release write can touch: ids it
// validates, and — when the write can move the release to a released status —
// the release's current issues, which completion automations update.
func releaseMutationScope(ctx context.Context, input releaseInput, match func(domain.Release) bool) context.Context {
	scope := store.MutationScope{}
	if input.IssueIDs != nil {
		scope.IssueIDs = normalizedStrings(*input.IssueIDs)
	}
	if input.Status != nil || input.Stage != nil {
		scope.Resolve = func(data domain.Bootstrap) store.MutationScope {
			extra := store.MutationScope{}
			for _, release := range data.Releases {
				if match(release) {
					extra.IssueIDs = append(extra.IssueIDs, release.IssueIDs...)
				}
			}
			return extra
		}
	}
	return store.WithMutationScope(ctx, scope)
}

// documentContentScope loads just a document's comment thread (comments are
// content records owned by the document id; the route may use its slug).
func documentContentScope(ctx context.Context, id string) context.Context {
	return store.WithMutationScope(ctx, store.MutationScope{Resolve: func(data domain.Bootstrap) store.MutationScope {
		if document, err := documentByID(&data, id); err == nil {
			return store.MutationScope{Resources: []string{document.ID}}
		}
		return store.MutationScope{}
	}})
}

// projectIssueScope loads a project's issues (project deletion detaches them).
func projectIssueScope(ctx context.Context, projectID string) context.Context {
	return store.WithMutationScope(ctx, store.MutationScope{ProjectIssues: []string{projectID}, Retires: retiredRecords("projects", projectID)})
}

// Project updates archive reminder notifications owned by their parent.
func projectContentScope(ctx context.Context, resourceID string) context.Context {
	return store.WithMutationScope(ctx, store.MutationScope{Resources: []string{resourceID}})
}

// projectTemplateScope loads the issues a project template names (template
// edits validate them; creating a project from the template moves them) and,
// when creating a project from a template with template issues, lets the
// mutation create those issues.
func projectTemplateScope(ctx context.Context, issueIDs *[]string, templateID string) context.Context {
	scope := store.MutationScope{}
	if issueIDs != nil {
		scope.IssueIDs = normalizedStrings(*issueIDs)
	}
	if templateID != "" {
		scope.Resolve = func(data domain.Bootstrap) store.MutationScope {
			for _, template := range data.ProjectTemplates {
				if template.ID == templateID {
					return store.MutationScope{IssueIDs: slices.Clone(template.IssueIDs), CreateIssues: len(template.Issues) > 0}
				}
			}
			return store.MutationScope{}
		}
	}
	return store.WithMutationScope(ctx, scope)
}

// cycleIssueScope loads the issues in the listed teams' cycles: current and
// upcoming ones (cycle transitions migrate the previous cycle's open issues;
// inherited-cycle reconciliation clears removed upcoming cycles), or every
// cycle of the teams when allCycles is set.
func cycleIssueScope(ctx context.Context, allCycles bool, teams func(domain.Bootstrap) []string) context.Context {
	return store.WithMutationScope(ctx, store.MutationScope{Resolve: func(data domain.Bootstrap) store.MutationScope {
		wanted := map[string]bool{}
		var settings []store.RecordKey
		for i, id := range teams(data) {
			// Settings edits also update descendants that inherit cycles.
			if !allCycles && (i == 0 || data.TeamSettings[id].InheritCycles) {
				settings = append(settings, store.RecordKey{Kind: "cycleSettings", ID: id})
			}
			wanted[id] = true
		}
		ids := []string{}
		for _, cycle := range data.Cycles {
			if wanted[cycle.TeamID] && (allCycles || cycle.Status == "current" || cycle.Status == "upcoming") {
				ids = append(ids, cycle.ID)
			}
		}
		if len(ids) == 0 {
			return store.MutationScope{}
		}
		return store.MutationScope{IssueColumns: []store.IssueColumnScope{{Column: "cycle_id", Values: ids}}, Retires: retiredRecords("cycles", ids...), CycleSettings: settings}
	}})
}

// cycleScheduleScope returns the issue scope and the distinct due teams in
// callback order for a possible split of this transaction. Only
// transitions out of an ended cycle migrate issues: the current cycle's, or,
// after a long pause, an upcoming cycle whose days are already over too. The
// same pass can only start a cycle in another team. An issue edit locks the
// cycle it enters before the issue, so these cycles are locked first here too.
func cycleScheduleScope(data domain.Bootstrap, now time.Time) (store.MutationScope, []string) {
	var due []string
	migrates := map[string]bool{}
	for _, team := range data.Teams {
		if _, seen := migrates[team.ID]; !seen && cycleScheduleDue(&data, team.ID, now) {
			due = append(due, team.ID)
			migrates[team.ID] = cycleScheduleMigrates(&data, team.ID, now)
		}
	}
	left, changed := []string{}, []string{}
	for _, cycle := range data.Cycles {
		moves, selected := migrates[cycle.TeamID]
		if !selected || cycle.Status != "current" && cycle.Status != "upcoming" {
			continue
		}
		changed = append(changed, cycle.ID)
		if moves {
			left = append(left, cycle.ID)
		}
	}
	if len(left) == 0 {
		return store.MutationScope{}, due
	}
	return store.MutationScope{IssueColumns: []store.IssueColumnScope{{Column: "cycle_id", Values: left}}, Retires: retiredRecords("cycles", changed...)}, due
}

func retiredRecords(kind string, ids ...string) []store.RecordKey {
	keys := make([]store.RecordKey, len(ids))
	for i, id := range ids {
		keys[i] = store.RecordKey{Kind: kind, ID: id}
	}
	return keys
}

func teamAndDescendants(teamID string) func(domain.Bootstrap) []string {
	return func(data domain.Bootstrap) []string {
		return append([]string{teamID}, teamDescendantIDs(&data, teamID)...)
	}
}

// workflowIssueScope loads the issues a workflow status write can re-point:
// the team's issues while its statuses are still the shared defaults (the
// write materializes team-owned copies), issues of descendant teams that
// inherit the workflow, and issues in the listed statuses.
func workflowIssueScope(ctx context.Context, teamID string, stateIDs ...string) context.Context {
	return store.WithMutationScope(ctx, store.MutationScope{Resolve: func(data domain.Bootstrap) store.MutationScope {
		teams := []string{}
		scope := store.MutationScope{}
		for _, state := range data.States {
			if state.TeamID == teamID {
				scope.Retires = append(scope.Retires, store.RecordKey{Kind: "states", ID: state.ID})
			}
		}
		if len(scope.Retires) == 0 {
			teams = append(teams, teamID)
			for _, template := range data.IssueTemplates {
				if template.TeamID == teamID {
					scope.Retires = append(scope.Retires, store.RecordKey{Kind: "issueTemplates", ID: template.ID})
				}
			}
		}
		scope.Retires = append(scope.Retires, store.RecordKey{Kind: "teamSettings", ID: teamID})
		for _, id := range append([]string{teamID}, teamDescendantIDs(&data, teamID)...) {
			if settings := data.TeamSettings[id]; settings.InheritWorkflowStatuses && settings.ParentTeamID != "" {
				teams = append(teams, id)
			}
		}
		if len(teams) > 0 {
			scope.IssueColumns = append(scope.IssueColumns, store.IssueColumnScope{Column: "team_id", Values: teams})
		}
		if len(stateIDs) > 0 {
			scope.IssueColumns = append(scope.IssueColumns, store.IssueColumnScope{Column: "state_id", Values: stateIDs})
		}
		return scope
	}})
}

// slaRuleScope loads the issues applySLARules can change once the rule write
// lands: issues with an open SLA (non-matching ones are marked removed) and
// issues an enabled rule can match, found through the rule's team, project,
// label, status or priority. Rules without a selector use the full workspace path.
func slaRuleScope(ctx context.Context, ruleID string, input slaRuleInput) context.Context {
	return store.WithMutationScope(ctx, store.MutationScope{Resolve: func(data domain.Bootstrap) store.MutationScope {
		if !slaEnabled(&data) {
			return store.MutationScope{}
		}
		rules := slices.Clone(data.SLARules)
		candidate := domain.SLARule{TeamIDs: []string{}, Filters: map[string]any{}, TargetMinutes: 1440, PauseStatuses: []string{}, Enabled: true}
		if ruleID != "" {
			index := slices.IndexFunc(rules, func(rule domain.SLARule) bool { return rule.ID == ruleID })
			if index < 0 {
				return store.MutationScope{}
			}
			candidate = rules[index]
			rules = slices.Delete(rules, index, index+1)
		}
		if applySLARuleInput(&data, &candidate, input) != nil {
			return store.MutationScope{}
		}
		return slaIssueScope(data, append(rules, candidate))
	}})
}

// slaIssueScope lists the issues applySLARules can change under rules.
func slaIssueScope(data domain.Bootstrap, rules []domain.SLARule) store.MutationScope {
	scope := store.MutationScope{IssueFilter: func(issue domain.Issue) bool {
		return slices.ContainsFunc(rules, func(rule domain.SLARule) bool { return slaMatches(rule, issue) })
	}}
	for _, sla := range data.IssueSLAs {
		if sla.Status != "completed" && sla.Status != "removed" {
			scope.IssueIDs = append(scope.IssueIDs, sla.IssueID)
		}
	}
	for _, rule := range rules {
		if !rule.Enabled {
			continue
		}
		value := func(key string) (string, bool) {
			raw, ok := rule.Filters[key]
			return fmt.Sprint(raw), ok
		}
		switch {
		case len(rule.TeamIDs) > 0:
			scope.IssueColumns = append(scope.IssueColumns, store.IssueColumnScope{Column: "team_id", Values: rule.TeamIDs})
		default:
			if project, ok := value("project"); ok {
				scope.IssueColumns = append(scope.IssueColumns, store.IssueColumnScope{Column: "project_id", Values: []string{project}})
			} else if label, ok := value("label"); ok {
				for _, item := range data.Labels {
					if item.ID == label || strings.EqualFold(item.Name, label) {
						scope.LabelIssues = append(scope.LabelIssues, item.ID)
					}
				}
				scope.LabelIssues = append(scope.LabelIssues, label)
			} else if status, ok := value("status"); ok {
				states := []string{status}
				for _, state := range data.States {
					if state.Type == status {
						states = append(states, state.ID)
					}
				}
				scope.IssueColumns = append(scope.IssueColumns, store.IssueColumnScope{Column: "state_id", Values: states})
			} else if priority, ok := value("priority"); ok {
				n, err := strconv.ParseInt(priority, 10, 32)
				if err != nil || strconv.FormatInt(n, 10) != priority {
					return store.MutationScope{AllIssues: true}
				}
				scope.IssueColumns = append(scope.IssueColumns, store.IssueColumnScope{Column: "priority", Values: []string{priority}})
			} else {
				scope.AllIssues = true
			}
		}
	}
	return scope
}

// trashRestoreScope loads what restoring a trash entry touches: a deleted
// issue's record and content (and those of the sub-issues deleted with it)
// plus the parent, sub-issues and related issues it is re-linked to, or a
// deleted project's former issues. Other entries are
// metadata only.
func trashRestoreScope(ctx context.Context, entryID string) context.Context {
	return store.WithMutationScope(ctx, store.MutationScope{Resolve: func(data domain.Bootstrap) store.MutationScope {
		for _, entry := range data.Trash {
			if entry.ID != entryID {
				continue
			}
			switch entry.ResourceType {
			case "issue":
				var value deletedIssuePayload
				if json.Unmarshal(entry.Payload, &value) != nil || value.Issue.ID == "" {
					return store.MutationScope{}
				}
				scope := store.MutationScope{IssueAncestors: true, IssueIDs: trashedIssueScopeIDs(value.Issue, entry.Links), Resources: []string{value.Issue.ID}, CreateIssues: true}
				// Sub-issues deleted with it are restored with it.
				for _, child := range data.Trash {
					var cascaded deletedIssuePayload
					if child.ResourceType != "issue" || child.Links == nil || child.Links.DeletedWithIssueID != value.Issue.ID || json.Unmarshal(child.Payload, &cascaded) != nil || cascaded.Issue.ID == "" {
						continue
					}
					scope.IssueIDs = append(scope.IssueIDs, trashedIssueScopeIDs(cascaded.Issue, child.Links)...)
					scope.Resources = append(scope.Resources, cascaded.Issue.ID)
				}
				scope.IssueIDs = normalizedStrings(scope.IssueIDs)
				return scope
			case "project":
				if entry.Links == nil || len(entry.Links.ProjectIssues) == 0 {
					return store.MutationScope{}
				}
				ids := make([]string, 0, len(entry.Links.ProjectIssues))
				for _, item := range entry.Links.ProjectIssues {
					ids = append(ids, item.IssueID)
				}
				return store.MutationScope{IssueIDs: ids}
			}
			return store.MutationScope{}
		}
		return store.MutationScope{}
	}})
}

// issueCreationScope lets a callback create issues (numbered from the
// workspace sequence) without loading existing ones.
func issueCreationScope(ctx context.Context, resolve func(domain.Bootstrap) store.MutationScope) context.Context {
	return store.WithMutationScope(ctx, store.MutationScope{CreateIssues: true, Resolve: resolve})
}

// recurringIssueScope loads a recurring issue, its sub-issues (recreated on
// the next instance, through the indexed parent_id column) and an existing
// instance of its series due on the date the next instance would get
// (through the indexed recurrenceInstance attribute, so the callback skips an
// instance that already exists), and lets the callback create the next
// instance. The team time zone is not known here, so the candidate dates
// cover every UTC offset (-14h..+14h) of now.
func recurringIssueScope(ctx context.Context, sourceID string, now time.Time) context.Context {
	return store.WithMutationScope(ctx, store.MutationScope{IssueIDs: []string{sourceID}, CreateIssues: true, Expand: func(issues []domain.Issue) store.MutationScope {
		return recurringInstanceScope(issues, sourceID, now)
	}})
}

// recurringInstanceScope is recurringIssueScope's expansion from the loaded
// source issue.
func recurringInstanceScope(issues []domain.Issue, sourceID string, now time.Time) store.MutationScope {
	scope := store.MutationScope{IssueColumns: []store.IssueColumnScope{{Column: "parent_id", Values: []string{sourceID}}}}
	for _, issue := range issues {
		if issue.ID != sourceID {
			continue
		}
		series := issue.RecurrenceSeriesID
		if series == "" {
			series = sourceID
		}
		due, ok := issueDueDate(issue)
		rule, err := parseRecurrence(issue.Recurrence)
		if !ok || err != nil {
			break
		}
		rule = rule.anchored(due)
		values := []string{}
		for offset := -14; offset <= 14; offset++ {
			today := civilDate(now.Add(time.Duration(offset)*time.Hour), time.UTC)
			key := store.RecurrenceInstanceKey(series, recurrenceTarget(rule, due, today).Format("2006-01-02"))
			if !slices.Contains(values, key) {
				values = append(values, key)
			}
		}
		scope.IssueAttributes = []store.IssueColumnScope{{Column: "recurrenceInstance", Values: values}}
	}
	return scope
}

// codeReviewScope loads the issues a pull/merge request webhook can link or
// move: the review's linked issues, issues whose identifier appears in the
// request (and in the stored review), their status-automation family, and
// the notifications keyed by the delivery id.
func codeReviewScope(ctx context.Context, provider, eventID string, event externalCodeReviewEvent) context.Context {
	raw, _ := json.Marshal(event)
	return store.WithMutationScope(ctx, store.MutationScope{Resources: []string{eventID}, StatusAutomation: true, Resolve: func(data domain.Bootstrap) store.MutationScope {
		scope := store.MutationScope{}
		haystack := []string{string(raw)}
		for _, review := range data.Reviews {
			if review.Provider == provider && review.ExternalID == event.ExternalID() || slices.ContainsFunc(review.Events, func(item domain.ReviewEvent) bool { return item.ID == eventID }) {
				scope.IssueIDs = append(scope.IssueIDs, review.IssueIDs...)
				haystack = append(haystack, review.Title, review.Description, review.HeadBranch)
			}
		}
		scope.IssueIdentifiers = identifierCandidates(strings.Join(haystack, " "))
		return scope
	}})
}

// identifierCandidates lists every string an issue identifier (KEY-123)
// contained in text could be: each suffix of a key-like run before a hyphen
// combined with each prefix of the digits after it, in upper case and as
// written.
func identifierCandidates(text string) []string {
	seen := map[string]bool{}
	result := []string{}
	for _, value := range []string{strings.ToUpper(text), text} {
		for index := 0; index < len(value); index++ {
			if value[index] != '-' {
				continue
			}
			end := index + 1
			for end < len(value) && value[end] >= '0' && value[end] <= '9' {
				end++
			}
			if end == index+1 {
				continue
			}
			start := index
			for start > 0 && !unicode.IsSpace(rune(value[start-1])) && index-start < 64 {
				start--
			}
			for keyStart := start; keyStart < index; keyStart++ {
				for numberEnd := index + 2; numberEnd <= end && numberEnd-index <= 12; numberEnd++ {
					candidate := value[keyStart:numberEnd]
					if !seen[candidate] {
						seen[candidate] = true
						result = append(result, candidate)
					}
				}
			}
		}
	}
	return result
}

// Previews need only activity threads. Edits also need the linked issues
// and any requested replacements. Resolve current links on each attempt.
func reviewActivityScope(ctx context.Context, edit *reviewInput, match func(domain.CodeReview) bool) context.Context {
	return store.WithMutationScope(ctx, store.MutationScope{Resolve: func(data domain.Bootstrap) store.MutationScope {
		scope := store.MutationScope{}
		if edit != nil && edit.IssueIDs != nil {
			scope.IssueIDs = normalizedStrings(*edit.IssueIDs)
		}
		for _, review := range data.Reviews {
			if match(review) {
				scope.Resources = append(scope.Resources, review.IssueIDs...)
				if edit != nil {
					scope.Retires = retiredRecords("reviews", review.ID)
					scope.IssueIDs = uniqueStrings(append(scope.IssueIDs, review.IssueIDs...))
					break
				}
			}
		}
		return scope
	}})
}
