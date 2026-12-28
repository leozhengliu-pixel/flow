package main

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

func oldSyncDescendants(data *domain.Bootstrap, root string) []string {
	var ids []string
	for _, id := range domain.TeamSubtreeIDs(data, []string{root}) {
		if id != root {
			ids = append(ids, id)
		}
	}
	return ids
}

type syncDescendantReads map[string][][]string

func (reads syncDescendantReads) observe(t *testing.T, root, q string, args []any) bool {
	switch {
	case strings.Contains(q, "max_allowed_packet"):
		t.Error("unexpected packet size query during sync")
		return false
	case q == "SELECT role FROM team_memberships WHERE workspace_id=? AND team_id=? AND user_id=?" && strings.HasPrefix(args[1].(string), root+"-"):
		person := args[2].(string)
		reads[person] = append(reads[person], []string{args[1].(string)})
	case strings.HasPrefix(q, "SELECT 1 FROM team_memberships WHERE workspace_id=? AND user_id=? AND team_id IN ("):
		if len(args) < 4 {
			t.Error("expected a point lookup for a single descendant")
		}
		person := args[1].(string)
		page := make([]string, len(args)-2)
		for i, id := range args[2:] {
			page[i] = id.(string)
		}
		reads[person] = append(reads[person], page)
	default:
		return false
	}
	return true
}

func (reads syncDescendantReads) check(t *testing.T, want syncDescendantReads) {
	t.Helper()
	if len(reads) != len(want) {
		t.Fatalf("checked %d people, want %d", len(reads), len(want))
	}
	for person, pages := range want {
		if got := reads[person]; !reflect.DeepEqual(got, pages) {
			t.Fatalf("descendant reads for %s (%d pages, want %d): %s", person, len(got), len(pages), policyFirstDifference(pages, got))
		}
	}
}

func TestTeamSyncDescendantStatements(t *testing.T) {
	for _, tc := range []struct{ n, width int }{
		{0, 100}, {1, 100}, {2, 100}, {100, 100}, {101, 100}, {500, 100}, {501, 100},
		{92, 91}, // 91 IDs of 180 bytes plus four more bytes fit exactly in 16 KiB.
	} {
		n, root := tc.n, teamSyncRoot(tc.n)
		for _, preview := range []bool{true, false} {
			t.Run(fmt.Sprintf("teams=%d/preview=%t", n, preview), func(t *testing.T) {
				f := newTeamSyncFixture(t, 8)
				personalCheck(t, f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), f.data.Workspace.URLKey, "test.teams", "", nil, func(d *domain.Bootstrap) error {
					seedSyncTree(d, n)
					if tc.width == 91 {
						children := d.Teams[len(d.Teams)-n:]
						for i := range children {
							team := &children[i]
							delete(d.TeamSettings, team.ID)
							team.ID += strings.Repeat("é", 82)
							if i == 0 {
								team.ID += "xxxx"
							}
							d.TeamSettings[team.ID] = domain.TeamSettings{TeamID: team.ID, ParentTeamID: root, Access: "public"}
						}
					}
					return nil
				}))
				f.seedRoster(t, root, f.users)
				m := f.measure(t, nil, n, f.users, preview, tc.width)
				want := 8 * ((n + tc.width - 1) / tc.width)
				if got := m.counts["descendants"]; got != want || m.largestPage != min(n, tc.width) {
					t.Errorf("descendant SELECTs=%d largest page=%d, want %d and %d", got, m.largestPage, want, min(n, tc.width))
				}
			})
		}
	}
}
