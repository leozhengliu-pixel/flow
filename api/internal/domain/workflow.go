package domain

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
