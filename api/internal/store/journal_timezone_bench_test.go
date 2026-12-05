package store

import (
	"testing"

	"flow/api/internal/domain"
)

func BenchmarkJournalTimezoneWrite(b *testing.B) {
	repo, workspace := benchmarkWorkspace(b, "journal-timezone", 1000)
	if !repo.RecordJournalReady() {
		b.Fatal("journal is unready")
	}
	write := func(index int) {
		zone := []string{"Asia/Shanghai", "UTC"}[index%2]
		if err := repo.MutateWorkspace(b.Context(), workspace, "team.settings_updated", "bulk-team-00000", map[string]string{"timezone": zone}, func(next *domain.Bootstrap) error {
			settings := next.TeamSettings["bulk-team-00000"]
			settings.Timezone = zone
			next.TeamSettings["bulk-team-00000"] = settings
			return nil
		}); err != nil {
			b.Fatal(err)
		}
	}
	for index := range 20 {
		write(index)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for index := range b.N {
		write(index)
	}
}
