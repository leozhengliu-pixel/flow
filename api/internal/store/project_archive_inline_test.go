package store

import (
	"reflect"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// Duplicate IDs force the entire list to stay inline. Only the second
// occurrence is due, so selecting the first match or patching both is wrong.
func TestPointProjectArchiveInlineDuplicates(t *testing.T) {
	ctx := t.Context()
	f, _, ws := coldIncrementalFixture(t)
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	created := now.AddDate(-1, 0, 0)
	team := f.data.Teams[0].ID
	const id = "archive-duplicate"
	if err := f.MutateWorkspace(WithColdWork(ctx, "workspace fixture"), ws, "test.archive_inline_seed", "", nil, func(data *domain.Bootstrap) error {
		settings := data.TeamSettings[team]
		settings.AutoArchiveMonths = 1
		data.TeamSettings[team] = settings
		project := func(name string, updated time.Time) domain.Project {
			return domain.Project{
				ID: id, Name: name, Status: domain.ProjectStatus{Type: "completed"},
				TeamIDs: []string{team}, CreatedAt: created, UpdatedAt: updated,
			}
		}
		data.Projects = []domain.Project{project("Recent", now.AddDate(0, 0, -1)), project("Due", created)}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	view := coldIncrementalReloadedView(t, f, ws)
	if !view.SmallRecordWritesEnabled() || !view.RecordJournalReady() {
		t.Fatal("expected the journaled archive writer to inspect the layout")
	}
	stored := func() []domain.Project {
		t.Helper()
		field := scaleIssuePhysical(t, f.SQLiteStore, ws, "projects")
		if field.Shape != "" || len(field.Rows) != 0 {
			t.Fatalf("expected pure inline storage, shape=%q rows=%d", field.Shape, len(field.Rows))
		}
		return scaleIssueStoredProjects(t, field)
	}
	installed := func() []domain.Project {
		return scaleIssueNative(t, view, ws, "projects").([]domain.Project)
	}
	wantSQL, wantView := stored(), installed()
	for _, projects := range [][]domain.Project{wantSQL, wantView} {
		if len(projects) != 2 || projects[0].ID != id || projects[1].ID != id ||
			projects[0].Name != "Recent" || projects[1].Name != "Due" ||
			projects[0].ArchivedAt != nil || projects[1].ArchivedAt != nil {
			t.Fatal("expected two distinct unarchived occurrences in original order")
		}
		projects[1].ArchivedAt, projects[1].UpdatedAt = &now, now
	}
	read, found, err := view.BeginTeamMaintenanceRead(ctx, ws)
	if err != nil || !found {
		t.Fatalf("maintenance read found=%t err=%v", found, err)
	}
	defer read.Close()
	projects := read.Data.Projects
	if len(projects) != 2 || projects[0].ID != id || projects[1].ID != id ||
		projectAutoArchiveDue(projects[0], read.Data.TeamSettings, now) ||
		!projectAutoArchiveDue(projects[1], read.Data.TeamSettings, now) {
		t.Fatal("maintenance should select only the second occurrence")
	}
	realtime := 0
	view.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) {
		if e.Type == "settings.project_archive" {
			realtime++
		}
	})
	if err := view.ArchiveStaleProjects(ctx, ws, read.Data, now); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(stored(), wantSQL) {
		t.Error("SQL should change only the second project's archive and update timestamps")
	}
	if !reflect.DeepEqual(installed(), wantView) {
		t.Error("installed view should change only the second project's archive and update timestamps")
	}
	var persisted int
	if err := f.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND event_type='settings.project_archive'", f.data.Workspace.ID).Scan(&persisted); err != nil {
		t.Fatal(err)
	}
	if persisted != 1 || realtime != 1 {
		t.Fatalf("expected one archive event, persistent=%d realtime=%d", persisted, realtime)
	}
}
