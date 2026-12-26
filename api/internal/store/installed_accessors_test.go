package store

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

// Installed accessors read record fields from the logical source and keep
// their results after rebuilding it from SQL.
func TestInstalledAccessorsSurviveReload(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx := t.Context()
	workspace := f.data.Workspace.URLKey
	team := f.data.Teams[0].ID
	now := time.Now().UTC().Truncate(time.Second)
	cycleID, documentID, projectID, trashID := idgen.New("sw559-cycle-"), idgen.New("sw559-document-"), idgen.New("sw559-project-"), idgen.New("sw559-trash-")
	const token = "flow_cycle_sw559_calendar"
	seed := WithMetadataFields(WithColdWork(ctx, "installed accessor fixture"), "cycles", "documents", "projects", "projectUpdates", "trash")
	if err := f.MutateWorkspace(seed, workspace, "scale_p21_sw559.accessors", "", nil, func(data *domain.Bootstrap) error {
		data.Cycles = append(data.Cycles, domain.Cycle{ID: cycleID, TeamID: team, Number: 59, Name: "SW559 cycle", Description: "calendar; feed", StartsAt: now, EndsAt: now.Add(14 * 24 * time.Hour), CalendarToken: token})
		data.Documents = append(data.Documents, domain.Document{ID: documentID, Title: "SW559 document", Content: "body", TeamIDs: []string{team}, CreatedAt: now, UpdatedAt: now})
		data.Projects = append(data.Projects, domain.Project{ID: projectID, Name: "SW559 project", TeamIDs: []string{team}, CreatedAt: now, UpdatedAt: now})
		if data.ProjectUpdates == nil {
			data.ProjectUpdates = map[string][]domain.ProjectUpdate{}
		}
		data.ProjectUpdates[projectID] = append(data.ProjectUpdates[projectID], domain.ProjectUpdate{ID: idgen.New("sw559-update-"), ProjectID: projectID, Body: "on track @P09", Health: "onTrack", CreatedAt: now})
		data.Trash = append(data.Trash, domain.TrashEntry{ID: trashID, ResourceType: "project", ResourceID: idgen.New("sw559-trashed-"), Title: "SW559 trashed", DeletedAt: now})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	encode := func(value any) string {
		raw, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	answers := func(s *SQLiteStore) map[string]string {
		result := map[string]string{}
		for _, ref := range []struct{ id, token string }{{cycleID, token}, {cycleID, "wrong"}, {"missing", token}} {
			cycle, found, err := s.CycleForCalendar(t.Context(), ref.id, ref.token)
			if err != nil {
				t.Fatal(err)
			}
			result["CycleForCalendar "+ref.id+" "+ref.token] = fmt.Sprint(found, encode(cycle))
		}
		for _, key := range []string{workspace, "", workspace + "-missing"} {
			result["TrashSnapshot "+key] = encode(s.TrashSnapshot(key))
			for _, id := range []string{documentID, "missing"} {
				document, found := s.DocumentByID(key, id)
				result["DocumentByID "+key+" "+id] = fmt.Sprint(found, encode(document))
			}
			for _, id := range []string{projectID, "missing"} {
				project, found := s.ProjectByID(key, id)
				result["ProjectByID "+key+" "+id] = fmt.Sprint(found, encode(project))
			}
		}
		current, found := s.memberDirectorySource(ctx, workspace)
		missing, err := s.membersMissingFromDirectory(ctx, current, nil)
		if err != nil {
			t.Fatal(err)
		}
		result["memberDirectory"] = fmt.Sprint(found, encode(missing))
		pending := []bool{}
		for _, key := range []string{workspace, workspace + "-missing"} {
			pending = append(pending, s.legacyAuditLogPending(ctx, key))
		}
		result["legacyAuditLogPending"] = fmt.Sprint(pending)
		return result
	}
	// Keep the same selection even when the database holds other fixtures.
	f.setLastWorkspaceKey(workspace)
	warm := answers(f.SQLiteStore)
	for _, key := range []string{"CycleForCalendar " + cycleID + " " + token, "DocumentByID " + workspace + " " + documentID, "ProjectByID " + workspace + " " + projectID} {
		if !strings.HasPrefix(warm[key], "true") {
			t.Fatalf("installed fixture lacks %s: %s", key, warm[key])
		}
	}
	for _, key := range []string{"CycleForCalendar " + cycleID + " wrong", "CycleForCalendar missing " + token, "DocumentByID " + workspace + " missing", "ProjectByID " + workspace + " missing"} {
		if !strings.HasPrefix(warm[key], "false") {
			t.Fatalf("invalid lookup %s returned %s", key, warm[key])
		}
	}
	if !strings.Contains(warm["TrashSnapshot "+workspace], trashID) {
		t.Fatalf("installed fixture lacks the trash entry: %s", warm["TrashSnapshot "+workspace])
	}
	for _, key := range []string{"TrashSnapshot " + workspace, "DocumentByID " + workspace + " " + documentID, "ProjectByID " + workspace + " " + projectID} {
		if warm[strings.Replace(key, workspace, "", 1)] != warm[key] {
			t.Fatalf("default workspace lookup differs from %s", key)
		}
	}
	for _, stage := range []string{"warm", "reloaded"} {
		if stage == "reloaded" {
			// Force a SQL rebuild without dropping the selected workspace.
			original, err := f.retainMetadataLogicalSource(ctx, workspace)
			if err != nil {
				t.Fatal(err)
			}
			defer original.Release()
			original.behind.Store(true)
			f.metadataResidency.forgetColdImage(workspace)
			if err := f.ReloadAllWorkspaces(ctx); err != nil {
				t.Fatal(err)
			}
			current, err := f.retainMetadataLogicalSource(ctx, workspace)
			if err != nil {
				t.Fatal(err)
			}
			defer current.Release()
			if current == original || current.behind.Load() {
				t.Fatal("reload did not rebuild the installed source")
			}
		}
		if got := f.DefaultWorkspaceKey(); got != workspace {
			t.Fatalf("%s default workspace = %q, want %q", stage, got, workspace)
		}
		got := answers(f.SQLiteStore)
		for key, want := range warm {
			if got[key] != want {
				t.Errorf("%s %s = %s, want %s", stage, key, got[key], want)
			}
		}
		// The skeleton itself still holds none of them: the answers came
		// from the installed source.
		skeleton, _ := scaleResidentOracle(f.SQLiteStore, workspace)
		if len(skeleton.Cycles)+len(skeleton.Documents)+len(skeleton.Projects)+len(skeleton.Trash)+len(skeleton.Users) != 0 {
			t.Fatal("the bounded view holds record fields in its image")
		}
		// A directory that holds every member writes nothing bounded either.
		if added, err := f.syncMemberDirectory(ctx, workspace); err != nil || added != 0 {
			t.Fatalf("%s bounded directory sync added %d members of a complete directory: %v", stage, added, err)
		}
	}
}

// An upgrade moves historical workspace audit entries into their durable chain.
func TestStartupMigratesLegacyAuditLogOnce(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "seed.db")
	open := func() *SQLiteStore {
		t.Helper()
		repo, err := OpenSQLiteTestFixture(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = repo.Close() })
		return repo
	}
	repo := open()
	workspaceID := auditTestWorkspaceID(t, repo)
	base := time.Date(2026, 6, 1, 9, 0, 0, 0, time.UTC)
	entries := []domain.AuditLogEntry{
		{ID: "audit_sw559_newer", Action: "updated", ResourceType: "project", ResourceID: "p1", CreatedAt: base.Add(time.Hour), Actor: domain.User{ID: "usr_a"}, Metadata: map[string]any{"ip": "198.51.100.7"}},
		{ID: "audit_sw559_older", Action: "created", ResourceType: "project", ResourceID: "p1", CreatedAt: base, Actor: domain.User{ID: "usr_a"}},
	}
	tx, err := repo.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM schema_migrations WHERE version=?`, auditLegacyMigrationVersion); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE workspace_states SET data=CAST(json_set(CAST(data AS TEXT),'$._flowCollections.auditLog','array') AS BLOB) WHERE workspace_key=?`, accessWorkspace); err != nil {
		t.Fatal(err)
	}
	for i, entry := range entries {
		raw, err := json.Marshal(entry)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO workspace_metadata_records(workspace_key,field,record_key,collection_order,data) VALUES(?,'auditLog',?,?,?)`, accessWorkspace, entry.ID, i, raw); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := repo.Close(); err != nil {
		t.Fatal(err)
	}
	for _, stage := range []string{"upgrade", "restart"} {
		repo := open()
		listed, err := repo.ListAuditEntries(ctx, workspaceID, AuditQuery{})
		if err != nil {
			t.Fatal(err)
		}
		if len(listed) != 2 || listed[0].ID != entries[0].ID || listed[1].ID != entries[1].ID ||
			listed[0].Seq != listed[1].Seq+1 || listed[0].Action != "updated" || listed[1].Action != "created" || listed[0].IP != "198.51.100.7" {
			t.Fatalf("%s audit chain lost rows or order: %+v", stage, listed)
		}
		data, found := repo.WorkspaceMetadataFields(accessWorkspace, "auditLog")
		if !found || len(data.AuditLog) != 0 || repo.legacyAuditLogPending(ctx, accessWorkspace) {
			t.Fatalf("%s retained the original audit entries", stage)
		}
		if err := repo.Close(); err != nil {
			t.Fatal(err)
		}
	}
}
