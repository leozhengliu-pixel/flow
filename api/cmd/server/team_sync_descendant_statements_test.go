package main

import (
	"fmt"
	"testing"

	"flow/api/internal/domain"
)

func TestTeamSyncDescendantStatements(t *testing.T) {
	for _, n := range []int{0, 1, 2, 100, 500, 501} {
		for _, preview := range []bool{true, false} {
			t.Run(fmt.Sprintf("teams=%d/preview=%t", n, preview), func(t *testing.T) {
				f := newTeamSyncFixture(t, 8)
				personalCheck(t, f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), f.data.Workspace.URLKey, "test.teams", "", nil, func(d *domain.Bootstrap) error {
					seedSyncTree(d, n)
					return nil
				}))
				f.seedRoster(t, teamSyncRoot(n), f.users)
				m := f.measure(t, nil, n, f.users, preview)
				want := 8 * ((n + 499) / 500)
				if got := m.counts["descendants"]; got != want || m.largestPage != min(n, 500) {
					t.Errorf("descendant SELECTs=%d largest page=%d, want %d and %d", got, m.largestPage, want, min(n, 500))
				}
			})
		}
	}
}
