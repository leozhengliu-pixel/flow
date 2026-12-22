//go:build loadtest

package main

import (
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// The load rig seeds records under the ID prefixes the API gives real records
// (issue_, relation_, comment_, activity_, project_). Lookups by ID find their
// collection from that prefix, so an unprefixed fixture ID measured a
// whole-workspace search on every write that real data never takes.
func TestLoadRigSeedUsesRealIDPrefixes(t *testing.T) {
	team := domain.Team{ID: "team_load", Key: "LOAD"}
	world := &loadRigWorld{
		teams:  []domain.Team{team},
		states: map[string][]domain.WorkflowState{team.ID: {{ID: "state_load", Type: "started"}}},
		cycles: map[string][]string{},
		users:  []domain.User{{ID: "usr_load"}},
	}
	want := func(id, prefix string) {
		t.Helper()
		if !strings.HasPrefix(id, prefix) {
			t.Errorf("seeded ID %q lacks the %s prefix", id, prefix)
		}
	}
	relations := 0
	for i := range 100 {
		want(world.ref(i).ID, "issue_")
		for _, relation := range world.issue(i).Relations {
			relations++
			want(relation.ID, "relation_")
			want(relation.RelatedIssueID, "issue_")
		}
		for _, item := range world.content(i) {
			switch value := item.Item.(type) {
			case domain.Comment:
				want(value.ID, "comment_")
			case domain.ActivityEvent:
				want(value.ID, "activity_")
			default:
				t.Fatalf("unexpected seeded content %T", item.Item)
			}
		}
		want(store.SyntheticProjectID(i), "project_")
	}
	if relations == 0 {
		t.Fatal("no seeded relation was checked")
	}
}

// The driver gives each virtual user the issue references in its teams (all
// of them when it has none), so the sample must reach every team: a 50,000
// issue seed over 30 teams sampled only 5 teams, and members of the others
// read and edited issues outside their teams (404 and 403 answers).
func TestLoadRigIssueRefsCoverEveryTeam(t *testing.T) {
	for _, size := range []struct{ issues, teams int }{{50000, 30}, {1000, 6}, {500000, 30}, {120000, 12}, {50000, 7}} {
		step := loadRigIssueRefStep(size.issues, size.teams)
		seen := map[int]int{}
		for i := 0; i < size.issues; i += step {
			if i%25 != 0 {
				seen[i%size.teams]++
			}
		}
		if len(seen) != size.teams {
			t.Fatalf("%d issues over %d teams: step %d samples %d teams", size.issues, size.teams, step, len(seen))
		}
		if refs := size.issues / step; size.issues >= 8000 && (refs < 2000 || refs > 4500) {
			t.Fatalf("%d issues: step %d gives %d references", size.issues, step, refs)
		}
	}
}
