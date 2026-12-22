package store

import (
	"maps"

	"flow/api/internal/domain"
)

// ID-only project roles must resolve to exactly DeletedUserIdentity, even
// on a second pass over a historical scrub that kept e.g. active or app
// fields. Normalize only the matching directory entries. Embedded copies
// elsewhere still follow the general personal-data scrub rules.
type scrubDirectory map[string]any

func newScrubDirectory(user domain.User) scrubDirectory {
	return scrubDirectory{
		"id": user.ID, "name": user.Name, "displayName": user.DisplayName,
		"email": "", "active": false, "emailVerified": false, "deleted": true,
	}
}

func (d scrubDirectory) forRow(table string, keys []string) func(any) bool {
	switch {
	case table == "workspace_metadata_records" && len(keys) == 2 && keys[0] == "users" && keys[1] == d["id"]:
		return d.entry
	case table == "workspace_states":
		return d.inline
	}
	return nil
}

func (d scrubDirectory) inline(value any) bool {
	root, _ := value.(map[string]any)
	users, _ := root["users"].([]any)
	changed := false
	for _, u := range users {
		if d.entry(u) {
			changed = true
		}
	}
	return changed
}

func (d scrubDirectory) entry(value any) bool {
	u, _ := value.(map[string]any)
	if u["id"] != d["id"] || maps.Equal(u, d) {
		return false
	}
	clear(u)
	maps.Copy(u, d)
	return true
}
