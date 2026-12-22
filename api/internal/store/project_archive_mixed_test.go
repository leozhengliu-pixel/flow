package store

import (
	"encoding/json"
	"errors"
	"reflect"
	"testing"

	"flow/api/internal/domain"
)

// A mixed array has a native prefix and an ordered tail in SQL rows. Only
// the prefix is due. Its absent row must not be mistaken for a peer deletion.
func TestPointProjectArchiveMixedPrefix(t *testing.T) {
	ctx := t.Context()
	f, _, ws, snapshot, now := archiveProjectFixture(t, 1)
	tail := documentPointStoredProject(t, f, snapshot.Projects[0].ID)
	tail.UpdatedAt = now
	prefix := documentPointProjects(2, 0, tail.CreatedAt)[1]
	prefix.Status, prefix.TeamIDs, prefix.UpdatedAt = tail.Status, tail.TeamIDs, tail.CreatedAt

	tx := beginFenceTx(t, f.SQLiteStore)
	journalScalePut(t, tx, ws, "projects", tail.ID, tail)
	var raw []byte
	if err := tx.QueryRowContext(ctx, "SELECT data FROM workspace_states WHERE workspace_key=?", ws).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var root map[string]json.RawMessage
	if err := json.Unmarshal(raw, &root); err != nil {
		t.Fatal(err)
	}
	var err error
	root["projects"], err = json.Marshal([]domain.Project{prefix})
	if err != nil {
		t.Fatal(err)
	}
	raw, err = json.Marshal(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, "UPDATE workspace_states SET data=? WHERE workspace_key=?", raw, ws); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	// Observe SQL independently of the installation. Neither an inline-only
	// reader nor a row-only reader would detect a missing half of this list.
	stored := func(field scaleIssuePhysicalField) []domain.Project {
		t.Helper()
		var projects []domain.Project
		if len(field.Root) != 0 {
			if err := json.Unmarshal(field.Root, &projects); err != nil {
				t.Fatal(err)
			}
		}
		if len(field.Rows) != 0 {
			if field.Shape != "array" {
				t.Fatalf("project rows without array manifest: %q", field.Shape)
			}
			projects = append(projects, scaleIssueStoredProjects(t, field)...)
		}
		return projects
	}
	field := scaleIssuePhysical(t, f.SQLiteStore, ws, "projects")
	beforeSQL := stored(field)
	if len(field.Rows) != 1 || len(beforeSQL) != 2 || beforeSQL[0].ID != prefix.ID || beforeSQL[1].ID != tail.ID {
		t.Fatal("fixture requires one inline project followed by one stored row")
	}
	view := coldIncrementalReloadedView(t, f, ws)
	installed := func() []domain.Project {
		return scaleIssueNative(t, view, ws, "projects").([]domain.Project)
	}
	beforeView := installed()
	read, found, err := view.BeginTeamMaintenanceRead(ctx, ws)
	if err != nil || !found {
		t.Fatalf("maintenance read found=%t err=%v", found, err)
	}
	defer read.Close()
	projects := read.Data.Projects
	if len(beforeView) != 2 || len(projects) != 2 || projects[0].ID != prefix.ID || projects[1].ID != tail.ID ||
		!projectAutoArchiveDue(projects[0], read.Data.TeamSettings, now) || projectAutoArchiveDue(projects[1], read.Data.TeamSettings, now) {
		t.Fatal("only the inline prefix should be due")
	}
	events := func() int {
		t.Helper()
		var count int
		if err := f.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND event_type='settings.project_archive'", f.data.Workspace.ID).Scan(&count); err != nil {
			t.Fatal(err)
		}
		return count
	}
	beforeEvents, realtime := events(), 0
	view.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) {
		if e.Type == "settings.project_archive" {
			realtime++
		}
	})
	err = view.ArchiveStaleProjects(ctx, ws, read.Data, now)
	afterField := scaleIssuePhysical(t, f.SQLiteStore, ws, "projects")
	afterSQL, afterView := stored(afterField), installed()
	persisted := events() - beforeEvents
	if err != nil {
		if !errors.Is(err, ErrBoundedMetadataCoverage) || !reflect.DeepEqual(field, afterField) ||
			!reflect.DeepEqual(beforeView, afterView) || persisted != 0 || realtime != 0 {
			t.Fatalf("unexpected error or partial archive: err=%v SQL=%d installed=%d events=%d/%d", err, len(afterSQL), len(afterView), persisted, realtime)
		}
		t.Log("mixed layout explicitly refused without changes")
		return
	}
	beforeSQL[0].ArchivedAt, beforeSQL[0].UpdatedAt = &now, now
	beforeView[0].ArchivedAt, beforeView[0].UpdatedAt = &now, now
	if !reflect.DeepEqual(afterSQL, beforeSQL) || !reflect.DeepEqual(afterView, beforeView) || persisted != 1 || realtime != 1 {
		t.Fatalf("archive returned success: SQL projects=%d match=%t installed projects=%d match=%t events=%d/%d",
			len(afterSQL), reflect.DeepEqual(afterSQL, beforeSQL), len(afterView), reflect.DeepEqual(afterView, beforeView), persisted, realtime)
	}
}
