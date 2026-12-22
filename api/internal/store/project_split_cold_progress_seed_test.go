//go:build loadtest

package store

import (
	"testing"

	"flow/api/internal/domain"
)

func TestProjectSplitColdProgressSeed(t *testing.T) {
	shape := coldProgressHistoryFixture()
	p := scaleSyntheticProject(domain.User{}, SyntheticMetadata{Projects: 1, TeamIDs: []string{"team"}, Relations: true}, 0, shape.ProgressHistory[0].Date)
	if shape.ID != p.ID || !sameSplitProgress(&shape, &p) {
		t.Fatal("update the untagged progress test to match the current load fixture")
	}
}
