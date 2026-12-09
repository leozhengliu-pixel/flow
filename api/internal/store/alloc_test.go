//go:build loadtest

package store

import (
	"context"
	"maps"
	"path/filepath"
	"runtime"
	"testing"

	"flow/api/internal/domain"
)

var scaleInputSink domain.Bootstrap

func scaleAllocationFixture(t testing.TB) domain.Bootstrap {
	t.Helper()
	repo, err := OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { repo.Close() })
	if err := repo.SeedSyntheticMetadata(context.Background(), "test-workspace", SyntheticMetadata{
		Projects: 2321, ProjectBytes: 12000, Trash: 210, TrashBytes: 41000,
		Documents: 78, DocumentBytes: 64000, Conversations: 400, ConversationBytes: 2000,
		TeamIDs: []string{"team_test"},
	}); err != nil {
		t.Fatal(err)
	}
	data, found := repo.BootstrapFor("test-workspace")
	if !found || len(data.Projects) < 2321 || len(data.Trash) < 210 {
		t.Fatal("allocation fixture is missing its unselected records")
	}
	return data
}

func BenchmarkScaleMutationInputs(b *testing.B) {
	data := scaleAllocationFixture(b)
	fields := issueRecordCallbackFields(domain.IssueUpdateInput{})
	b.Run("issue", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			scaleInputSink = issueUpdateMetadata(data, fields...)
		}
	})
	b.Run("comment", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			scaleInputSink, _ = issueScopeCallbackInput(data, true)
		}
	})
	b.Run("team", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			next, _ := teamCallbackInput(data, "team.updated", map[string]string{"name": "Renamed"})
			_ = snapshotTeamMutation("team.updated", "team_test", &data, false)
			scaleInputSink = next
		}
	})
}

func TestScaleCallbackAllocationBudget(t *testing.T) {
	data := scaleAllocationFixture(t)
	for _, kind := range []string{"issue", "comment"} {
		t.Run(kind, func(t *testing.T) {
			measure := func() uint64 {
				fields := issueRecordCallbackFields(domain.IssueUpdateInput{})
				apply := func() {
					if kind == "issue" {
						scaleInputSink = issueUpdateMetadata(data, fields...)
					} else {
						scaleInputSink, _ = issueScopeCallbackInput(data, true)
					}
				}
				apply()
				runtime.GC()
				var before, after runtime.MemStats
				runtime.ReadMemStats(&before)
				for range 20 {
					apply()
				}
				runtime.ReadMemStats(&after)
				return (after.TotalAlloc - before.TotalAlloc) / 20
			}
			const limit = 256 << 10
			if copied := measure(); copied > limit {
				t.Fatalf("%s callback allocated %d B/op, limit %d", kind, copied, limit)
			} else {
				t.Logf("%s callback input: %d B/op", kind, copied)
			}
		})
	}
}

func BenchmarkScaleTeamCreationInputs(b *testing.B) {
	repo, err := OpenSQLiteTestFixture(filepath.Join(b.TempDir(), "flow.db"))
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { repo.Close() })
	key := seedBulkTeams(b, repo, 1000)
	data, _ := repo.storedWorkspace(key)
	stamps := 0
	for _, team := range data.Teams {
		if team.CreatedAt != nil || team.UpdatedAt != nil {
			stamps++
		}
	}
	b.Logf("teams=%d settings=%d children=%d labels=%d stamps=%d", len(data.Teams), len(data.TeamSettings), len(data.TeamChildren), len(data.LabelIndex), stamps)
	b.Run("input", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			scaleInputSink, _ = teamCallbackInput(data, "team.created", nil)
		}
	})
	b.Run("settings", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			scaleInputSink.TeamSettings = maps.Clone(data.TeamSettings)
		}
	})
	b.Run("directory", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			next := data
			domain.RebuildTeamDirectory(&next)
			scaleInputSink = next
		}
	})
}
