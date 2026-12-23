package store

import (
	"encoding/json"
	"slices"

	"flow/api/internal/domain"
)

const meetingsSetting = "meetings.v1"

// LinkedMeetings sets the meetings aside before a projection without loaded
// issues, which hides every meeting whose access depends on its issues.
type LinkedMeetings struct {
	all      []domain.Meeting
	teamIDs  []string
	IssueIDs []string
}

// SetAsideLinkedMeetings covers the meetings without teams and those of
// teamIDs. Their issues are named in IssueIDs. The projection continues with
// the decoded meetings.
func SetAsideLinkedMeetings(settings map[string]any, teamIDs ...string) LinkedMeetings {
	m := LinkedMeetings{all: DecodeSetting[domain.Meeting](settings, meetingsSetting), teamIDs: teamIDs}
	if settings[meetingsSetting] != nil {
		settings[meetingsSetting] = m.all
	}
	for _, item := range m.all {
		if m.covers(item) {
			m.IssueIDs = append(m.IssueIDs, item.IssueIDs...)
		}
	}
	return m
}

func (m LinkedMeetings) covers(item domain.Meeting) bool {
	return len(item.TeamIDs) == 0 || slices.ContainsFunc(item.TeamIDs, func(id string) bool { return slices.Contains(m.teamIDs, id) })
}

// Restore puts back, in their order, the covered meetings whose issues are all
// readable. A meeting with a removed issue stays hidden.
func (m LinkedMeetings) Restore(settings map[string]any, readable map[string]bool) {
	if len(m.IssueIDs) == 0 {
		return
	}
	kept := map[string]bool{}
	for _, item := range DecodeSetting[domain.Meeting](settings, meetingsSetting) {
		kept[item.ID] = true
	}
	settings[meetingsSetting] = slices.DeleteFunc(m.all, func(item domain.Meeting) bool {
		return !kept[item.ID] && (!m.covers(item) || slices.ContainsFunc(item.IssueIDs, func(id string) bool { return !readable[id] }))
	})
}

// DecodeSetting returns a collection of the settings map. A projection leaves
// its collections decoded; those are not decoded again, and only the list is
// the caller's own then, not what its items point to.
func DecodeSetting[T any](settings map[string]any, key string) []T {
	return decodeSettingValue[T](settings[key])
}

func decodeSettingValue[T any](value any) []T {
	if decoded, ok := value.([]T); ok {
		return append([]T{}, decoded...)
	}
	items := []T{}
	if value == nil {
		return items
	}
	raw, err := json.Marshal(value)
	if err != nil || json.Unmarshal(raw, &items) != nil || items == nil {
		return []T{}
	}
	return items
}
