package store

import (
	"fmt"
	"maps"
	"math/rand"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// scannedTeamVisibleToUser is teamVisibleToUser as it was before the index:
// every lookup scans data.Teams or data.TeamMembers. It is the oracle for the
// indexed projection.
func scannedTeamVisibleToUser(data domain.Bootstrap, teamID, userID, workspaceRole string) bool {
	var team *domain.Team
	for i := range data.Teams {
		if data.Teams[i].ID == teamID {
			team = &data.Teams[i]
			break
		}
	}
	if team == nil || team.ArchivedAt != nil {
		return false
	}
	memberRole := ""
	for _, membership := range data.TeamMembers {
		if membership.TeamID == teamID && membership.UserID == userID {
			memberRole = membership.Role
			break
		}
	}
	if workspaceRole == "app" {
		return data.Viewer.ID == userID && data.Viewer.App && data.Viewer.Active && slices.Contains(data.Viewer.AppTeamIDs, teamID) && (memberRole != "" || !directoryExcludedTeam(*team))
	}
	if memberRole != "" {
		return true
	}
	if directoryExcludedTeam(*team) {
		return false
	}
	if isWorkspaceAdminRole(workspaceRole) {
		return true
	}
	settings := data.TeamSettings[teamID]
	access := strings.ToLower(strings.TrimSpace(settings.Access))
	if access == "" {
		for _, item := range data.Teams {
			if item.ID == teamID && item.Private {
				access = "private"
				break
			}
		}
	}
	if workspaceRole == "guest" {
		return false
	}
	if access == "private" || strings.EqualFold(settings.MembershipRestriction, "members") || strings.EqualFold(settings.MembershipRestriction, "owners") {
		return false
	}
	seen := map[string]bool{teamID: true}
	for parent := settings.ParentTeamID; parent != "" && !seen[parent]; parent = data.TeamSettings[parent].ParentTeamID {
		seen[parent] = true
		parentSettings := data.TeamSettings[parent]
		private := strings.EqualFold(parentSettings.Access, "private") || strings.EqualFold(parentSettings.Access, "restricted") && parentSettings.ParentTeamID == ""
		for _, team := range data.Teams {
			if team.ID == parent && team.Private {
				private = true
			}
		}
		if private {
			return slices.ContainsFunc(data.TeamMembers, func(member domain.TeamMember) bool { return member.TeamID == parent && member.UserID == userID })
		}
	}
	return access != "restricted"
}

// randomTeamPolicy builds a workspace exercising every input the visibility
// rule reads: duplicate, archived, retired, org-leaf and private team rows,
// access and membership-restriction settings (in mixed case and with
// spaces), parent chains with cycles and missing parents, duplicate and
// empty-role memberships, and an application viewer.
func randomTeamPolicy(random *rand.Rand, teams int) (domain.Bootstrap, []string) {
	data := domain.Bootstrap{TeamSettings: map[string]domain.TeamSettings{}}
	users := []string{"owner", "admin", "member", "guest", "app", "outsider"}
	id := func(index int) string { return fmt.Sprintf("team-%d", index) }
	archived := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for index := range teams {
		team := domain.Team{ID: id(index), Key: fmt.Sprintf("K%d", index), Private: random.Intn(4) == 0}
		switch random.Intn(12) {
		case 0:
			team.ArchivedAt = &archived
		case 1:
			team.RetiredAt = &archived
		case 2:
			team.ExternalSource = "org-leaf"
		}
		data.Teams = append(data.Teams, team)
		if random.Intn(10) == 0 {
			// A duplicate row: the first row decides existence and
			// archival; any private row makes the ID private.
			duplicate := team
			duplicate.Private = !team.Private
			duplicate.ArchivedAt = nil
			data.Teams = append(data.Teams, duplicate)
		}
		settings := domain.TeamSettings{TeamID: team.ID}
		settings.Access = []string{"", "", "public", "private", "restricted", " Private ", "RESTRICTED"}[random.Intn(7)]
		settings.MembershipRestriction = []string{"", "", "", "members", "Owners", "anyone"}[random.Intn(6)]
		if index > 0 && random.Intn(2) == 0 {
			settings.ParentTeamID = id(random.Intn(teams + 2)) // May be a descendant, itself or missing.
		}
		if random.Intn(8) != 0 {
			data.TeamSettings[team.ID] = settings
		}
	}
	for _, user := range users {
		for range random.Intn(teams/3 + 2) {
			membership := domain.TeamMember{TeamID: id(random.Intn(teams + 1)), UserID: user, Role: []string{"member", "owner", ""}[random.Intn(3)]}
			data.TeamMembers = append(data.TeamMembers, membership)
		}
	}
	data.Viewer = domain.User{ID: "app", App: true, Active: random.Intn(4) != 0}
	for range random.Intn(teams/2 + 1) {
		data.Viewer.AppTeamIDs = append(data.Viewer.AppTeamIDs, id(random.Intn(teams+1)))
	}
	return data, users
}

func TestTeamVisibilityIndexDifferential(t *testing.T) {
	random := rand.New(rand.NewSource(277))
	roles := []string{"owner", "admin", " Admin ", "member", "guest", "app", ""}
	checked := map[bool]int{}
	for round := range 400 {
		data, users := randomTeamPolicy(random, 1+round%40)
		ids := []string{"missing-team", ""}
		for _, team := range data.Teams {
			ids = append(ids, team.ID)
		}
		for _, user := range users {
			for _, role := range roles {
				want := map[string]bool{}
				for _, team := range data.Teams {
					if scannedTeamVisibleToUser(data, team.ID, user, role) {
						want[team.ID] = true
					}
				}
				if got := visibleTeamSet(&data, user, role); !maps.Equal(got, want) {
					t.Fatalf("round %d user %s role %q: indexed set %v, scanned %v", round, user, role, got, want)
				}
				index := newTeamVisibilityIndex(&data)
				for _, id := range ids {
					want := scannedTeamVisibleToUser(data, id, user, role)
					if got := teamVisibleToUser(data, id, user, role); got != want {
						t.Fatalf("round %d team %s user %s role %q: teamVisibleToUser %t, scanned %t", round, id, user, role, got, want)
					}
					if got := teamVisible(&data, index, id, user, role); got != want {
						t.Fatalf("round %d team %s user %s role %q: indexed %t, scanned %t", round, id, user, role, got, want)
					}
					checked[want]++
				}
			}
		}
	}
	if checked[true] == 0 || checked[false] == 0 {
		t.Fatal("fixtures lost visible or hidden teams", checked)
	}
}

// BenchmarkTeamVisibilityProjection decides every team of a projection with
// the scans (N*(N+1)/2 ID comparisons for N teams) and with the index.
func BenchmarkTeamVisibilityProjection(b *testing.B) {
	for _, teams := range []int{100, 1000, 4000} {
		data := domain.Bootstrap{TeamSettings: map[string]domain.TeamSettings{}}
		for index := range teams {
			id := fmt.Sprintf("team-%05d", index)
			data.Teams = append(data.Teams, domain.Team{ID: id, Key: id, Private: index%3 == 0})
			data.TeamSettings[id] = domain.TeamSettings{TeamID: id}
		}
		b.Run(fmt.Sprintf("scanned/%d", teams), func(b *testing.B) {
			for b.Loop() {
				allowed := map[string]bool{}
				for _, team := range data.Teams {
					if scannedTeamVisibleToUser(data, team.ID, "member", "member") {
						allowed[team.ID] = true
					}
				}
			}
		})
		b.Run(fmt.Sprintf("indexed/%d", teams), func(b *testing.B) {
			for b.Loop() {
				visibleTeamSet(&data, "member", "member")
			}
		})
	}
}
