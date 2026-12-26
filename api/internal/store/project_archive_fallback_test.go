package store

import (
	"strings"
	"testing"

	"flow/api/internal/domain"
)

// Force the exact-image path. The third stamp read is in persistence,
// after the snapshot and current checks. A peer extending the archive
// interval must invalidate the pending write before it can publish.
func TestPointProjectArchiveFallbackSettingsChange(t *testing.T) {
	f, view, ws, snapshot, now := archiveProjectFixture(t, 2)
	before := view.metadataResidency.requireCoverage
	view.metadataResidency.requireCoverage = false
	defer func() { view.metadataResidency.requireCoverage = before }()
	team := snapshot.Projects[0].TeamIDs[0]
	if view.SmallRecordWritesEnabled() {
		t.Fatal("fixture needs the exact-image writer")
	}
	events := 0
	view.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) {
		if e.Type == "settings.project_archive" {
			events++
		}
	})
	var reads int
	ctx := WithSQLStatementObserver(t.Context(), func(query string) {
		if !strings.HasPrefix(query, "SELECT "+metadataStampColumns+" FROM workspace_states WHERE workspace_key=") {
			return
		}
		reads++
		if reads != 3 {
			return
		}
		err := f.MutateWorkspace(WithColdWork(t.Context(), "archive settings fixture"), ws, "test.archive_settings", "", nil, func(b *domain.Bootstrap) error {
			settings := b.TeamSettings[team]
			settings.AutoArchiveMonths = 24
			b.TeamSettings[team] = settings
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	})
	if err := view.ArchiveStaleProjects(ctx, ws, snapshot, now); err != nil {
		t.Fatal(err)
	}
	if reads < 3 || events != 0 {
		t.Fatalf("stamp reads=%d events=%d", reads, events)
	}
	var count int
	if err := f.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND event_type='settings.project_archive'", f.data.Workspace.ID).Scan(&count); err != nil || count != 0 {
		t.Fatalf("archive event count=%d err=%v", count, err)
	}
	for _, p := range snapshot.Projects {
		got := documentPointStoredProject(t, f, p.ID)
		if got.ArchivedAt != nil || !got.UpdatedAt.Equal(p.UpdatedAt) {
			t.Fatalf("stale archive changed project %s", p.ID)
		}
	}
}
