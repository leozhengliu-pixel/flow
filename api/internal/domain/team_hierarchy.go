package domain

import (
	"fmt"
	"strings"
)

// Depth counts edges: a root and four generations of children form five levels.
const MaxTeamDepth = 4

func ValidateTeamParent(data *Bootstrap, teamID, parentID string) error {
	if parentID == "" {
		return nil
	}
	EnsureTeamDirectory(data)
	if index, ok := data.TeamByID[parentID]; !ok || data.Teams[index].RetiredAt != nil {
		return fmt.Errorf("parent team is unavailable")
	}
	seen := map[string]bool{teamID: true}
	depth := 0
	for id := parentID; id != ""; id = data.TeamSettings[id].ParentTeamID {
		if seen[id] {
			return fmt.Errorf("a team cannot be its own ancestor")
		}
		if index, ok := data.TeamByID[id]; !ok || data.Teams[index].RetiredAt != nil {
			return fmt.Errorf("parent team is unavailable")
		}
		seen[id] = true
		depth++
	}
	type node struct {
		id    string
		depth int
	}
	stack := []node{{teamID, depth}}
	seen = map[string]bool{}
	for len(stack) > 0 {
		item := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if seen[item.id] {
			return fmt.Errorf("team hierarchy contains a cycle")
		}
		seen[item.id] = true
		if item.depth > MaxTeamDepth {
			return fmt.Errorf("teams can only be nested five levels deep")
		}
		for _, child := range data.TeamChildren[item.id] {
			stack = append(stack, node{child, item.depth + 1})
		}
	}
	return nil
}

// Only expand through the supplied (already authorized) team metadata.
func TeamSubtreeIDs(data *Bootstrap, roots []string) []string {
	EnsureTeamDirectory(data)
	result := make([]string, 0, len(roots))
	seen := map[string]bool{}
	queue := append([]string(nil), roots...)
	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		if seen[id] {
			continue
		}
		seen[id] = true
		if index, ok := data.TeamByID[id]; ok && data.Teams[index].RetiredAt != nil && !containsString(roots, id) {
			continue
		}
		result = append(result, id)
		queue = append(queue, data.TeamChildren[id]...)
	}
	return result
}

func TeamDescendantIDs(data *Bootstrap, root string) []string {
	EnsureTeamDirectory(data)
	result := []string{}
	seen := map[string]bool{root: true}
	queue := append([]string(nil), data.TeamChildren[root]...)
	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		if seen[id] {
			continue
		}
		seen[id] = true
		if index, ok := data.TeamByID[id]; ok && data.Teams[index].RetiredAt != nil {
			continue
		}
		result = append(result, id)
		queue = append(queue, data.TeamChildren[id]...)
	}
	return result
}

func TeamKeyTaken(data *Bootstrap, key, exceptID string) bool {
	EnsureTeamDirectory(data)
	id, ok := data.TeamByKey[strings.ToLower(strings.TrimSpace(key))]
	return ok && id != exceptID
}

// FirstActiveTeamID preserves the order of the supplied teams. Callers with
// a viewer must restrict the list to that viewer's allowed destinations.
func FirstActiveTeamID(teams []Team) string {
	for _, team := range teams {
		if team.ArchivedAt == nil && team.RetiredAt == nil {
			return team.ID
		}
	}
	return ""
}

func TeamIndex(data *Bootstrap, id string) int {
	EnsureTeamDirectory(data)
	index, ok := data.TeamByID[id]
	if !ok {
		return -1
	}
	return index
}

func EnsureTeamDirectory(data *Bootstrap) {
	if data == nil {
		return
	}
	if data.TeamByID != nil && len(data.TeamByID) == len(data.Teams) {
		return
	}
	RebuildTeamDirectory(data)
}

func RebuildTeamDirectory(data *Bootstrap) {
	data.TeamByID = make(map[string]int, len(data.Teams))
	data.TeamByKey = make(map[string]string, len(data.Teams))
	data.TeamChildren = make(map[string][]string, len(data.Teams))
	data.LabelIndex = make(map[string][]int)
	for index, team := range data.Teams {
		data.TeamByID[team.ID] = index
		if team.Key != "" {
			data.TeamByKey[strings.ToLower(team.Key)] = team.ID
		}
		parent := ""
		if data.TeamSettings != nil {
			parent = data.TeamSettings[team.ID].ParentTeamID
		}
		if team.RetiredAt == nil {
			data.TeamChildren[parent] = append(data.TeamChildren[parent], team.ID)
		}
	}
	for index, label := range data.Labels {
		if label.Scope != "" {
			data.LabelIndex[label.Scope] = append(data.LabelIndex[label.Scope], index)
		}
	}
}

func NoteTeamAppended(data *Bootstrap, team Team) {
	NoteTeamsAppended(data, len(data.Teams)-1)
}

func NoteTeamsAppended(data *Bootstrap, from int) {
	if data.TeamByID == nil || data.TeamByKey == nil || data.TeamChildren == nil {
		RebuildTeamDirectory(data)
		return
	}
	if from < 0 {
		from = 0
	}
	for i := from; i < len(data.Teams); i++ {
		team := data.Teams[i]
		data.TeamByID[team.ID] = i
		if team.Key != "" {
			data.TeamByKey[strings.ToLower(team.Key)] = team.ID
		}
		parent := ""
		if data.TeamSettings != nil {
			parent = data.TeamSettings[team.ID].ParentTeamID
		}
		if team.RetiredAt == nil {
			data.TeamChildren[parent] = append(data.TeamChildren[parent], team.ID)
		}
	}
}

func NoteTeamParentChanged(data *Bootstrap, teamID, oldParent, newParent string) {
	if data.TeamChildren == nil || oldParent == newParent {
		return
	}
	data.TeamChildren[oldParent] = removeString(data.TeamChildren[oldParent], teamID)
	data.TeamChildren[newParent] = append(data.TeamChildren[newParent], teamID)
}

// NoteTeamRemoved drops one team from the in-memory directory without rebuilding it.
// The team must still occupy index. It is swapped with the last team so later indexes stay valid.
func NoteTeamRemoved(data *Bootstrap, index int) {
	if data == nil || data.TeamByID == nil || index < 0 || index >= len(data.Teams) {
		RebuildTeamDirectory(data)
		return
	}
	team := data.Teams[index]
	parent := ""
	if data.TeamSettings != nil {
		parent = data.TeamSettings[team.ID].ParentTeamID
	}
	var children []string
	if data.TeamChildren != nil {
		children = append([]string(nil), data.TeamChildren[team.ID]...)
	}
	last := len(data.Teams) - 1
	if index != last {
		moved := data.Teams[last]
		data.Teams[index] = moved
		data.TeamByID[moved.ID] = index
	}
	data.Teams = data.Teams[:last]
	delete(data.TeamByID, team.ID)
	if data.TeamByKey != nil && team.Key != "" {
		delete(data.TeamByKey, strings.ToLower(team.Key))
	}
	if data.TeamChildren != nil {
		data.TeamChildren[parent] = removeString(data.TeamChildren[parent], team.ID)
		delete(data.TeamChildren, team.ID)
		if len(children) > 0 {
			data.TeamChildren[""] = append(data.TeamChildren[""], children...)
		}
	}
}

func NoteTeamKeyChanged(data *Bootstrap, teamID, oldKey, newKey string) {
	if data.TeamByKey == nil {
		return
	}
	if oldKey != "" {
		delete(data.TeamByKey, strings.ToLower(oldKey))
	}
	if newKey != "" {
		data.TeamByKey[strings.ToLower(newKey)] = teamID
	}
}

// InheritsParentTeams reports whether joining a team also joins its parents.
func InheritsParentTeams(workspaceRole string) bool {
	return workspaceRole != "guest" && workspaceRole != "app"
}

func SyncTeamAncestorMembers(data *Bootstrap) {
	directOnly := map[string]bool{}
	for _, member := range data.Members {
		if !InheritsParentTeams(member.Role) {
			directOnly[member.User.ID] = true
		}
	}
	seen := make(map[string]bool, len(data.TeamMembers))
	for _, member := range data.TeamMembers {
		seen[member.TeamID+"\x00"+member.UserID] = true
	}
	for _, member := range data.TeamMembers {
		visited := map[string]bool{member.TeamID: true}
		if directOnly[member.UserID] {
			continue
		}
		for parent := data.TeamSettings[member.TeamID].ParentTeamID; parent != "" && !visited[parent]; parent = data.TeamSettings[parent].ParentTeamID {
			visited[parent] = true
			key := parent + "\x00" + member.UserID
			if !seen[key] {
				seen[key] = true
				data.TeamMembers = append(data.TeamMembers, TeamMember{TeamID: parent, UserID: member.UserID, Role: "member", JoinedAt: member.JoinedAt})
			}
		}
	}
}

func removeString(items []string, target string) []string {
	next := make([]string, 0, len(items))
	for _, item := range items {
		if item != target {
			next = append(next, item)
		}
	}
	return next
}

func containsString(items []string, target string) bool {
	for _, item := range items {
		if item == target {
			return true
		}
	}
	return false
}

func (s TeamSettings) EstimateParent() (string, bool) {
	return s.ParentTeamID, s.InheritIssueEstimation
}

// EstimateSource follows the same chain for full settings and compact group totals.
// A missing link or a cycle leaves the original team in charge.
func EstimateSource[T interface{ EstimateParent() (string, bool) }](all map[string]T, id string) (T, bool) {
	own, found := all[id]
	seen := map[string]bool{}
	for id != "" && !seen[id] {
		row, ok := all[id]
		if !ok {
			break
		}
		parent, inherit := row.EstimateParent()
		if !inherit {
			return row, true
		}
		seen[id] = true
		id = parent
	}
	return own, found
}

// EffectiveEstimates keeps unrelated settings, including the timezone, local.
func EffectiveEstimates(all map[string]TeamSettings, id string) TeamSettings {
	local := all[id]
	if local.InheritIssueEstimation {
		source, _ := EstimateSource(all, id)
		local.EstimateType, local.EstimateExtended = source.EstimateType, source.EstimateExtended
		local.EstimateAllowZero, local.EstimateCountUnestimated = source.EstimateAllowZero, source.EstimateCountUnestimated
	}
	return local
}

// ProjectEstimates fills the viewer's copy before parent rows are filtered.
func (data *Bootstrap) ProjectEstimates() {
	for id, row := range data.TeamSettings {
		if row.InheritIssueEstimation {
			data.TeamSettings[id] = EffectiveEstimates(data.TeamSettings, id)
		}
	}
}
