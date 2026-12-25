package domain

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// Matches evaluates a rule against the issue as it will be saved.
func (rule SLARule) Matches(issue Issue) bool {
	if !rule.Enabled || len(rule.TeamIDs) > 0 && !slices.Contains(rule.TeamIDs, issue.Team.ID) {
		return false
	}
	for key, raw := range rule.Filters {
		value := fmt.Sprint(raw)
		switch key {
		case "priority":
			if strconv.Itoa(issue.Priority) != value {
				return false
			}
		case "status":
			if issue.State.ID != value && issue.State.Type != value {
				return false
			}
		case "label":
			if !slices.ContainsFunc(issue.Labels, func(label IssueLabel) bool { return label.ID == value || strings.EqualFold(label.Name, value) }) {
				return false
			}
		case "project":
			if issue.Project == nil || issue.Project.ID != value {
				return false
			}
		}
	}
	return true
}
