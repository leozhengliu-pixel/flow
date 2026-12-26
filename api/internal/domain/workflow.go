package domain

import "strings"

// WorkflowOwner follows inherited workflows to the team that defines them.
// An empty team ID denotes the workspace. Cycles have no workflow.
func WorkflowOwner(settings map[string]TeamSettings, teamID string) (string, bool) {
	for steps := 0; steps <= len(settings); steps++ {
		team := settings[teamID]
		if !team.InheritWorkflowStatuses || team.ParentTeamID == "" {
			return teamID, true
		}
		teamID = team.ParentTeamID
	}
	return "", false
}

// CompareWorkflowStates orders workflow choices, including the fallback
// used when the configured default is absent.
func CompareWorkflowStates(a, b WorkflowState) int {
	if a.Position < b.Position {
		return -1
	}
	if a.Position > b.Position {
		return 1
	}
	if order := strings.Compare(a.Name, b.Name); order != 0 {
		return order
	}
	return strings.Compare(a.ID, b.ID)
}
