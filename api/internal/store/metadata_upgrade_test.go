package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

func TestRequiredStartupRefusesAdmissionAndCanRetry(t *testing.T) {
	path := filepath.Join(t.TempDir(), "flow.db")
	open := func() *SQLiteStore {
		t.Helper()
		repo, err := OpenSQLiteTestFixture(path)
		if err != nil {
			t.Fatal(err)
		}
		return repo
	}
	old := open()
	t.Cleanup(func() { _ = old.Close() })
	workspace := old.Bootstrap().Workspace.URLKey
	const projectID = "upgrade-fallback-project"
	ctx := WithColdWork(t.Context(), "startup fixture")
	if err := old.MutateWorkspace(ctx, workspace, "test.upgrade_fallback", projectID, nil, func(data *domain.Bootstrap) error {
		data.Projects = append(data.Projects, domain.Project{ID: projectID, Name: "Committed before restart", TeamIDs: []string{data.Teams[0].ID}})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	workspaceID := old.Bootstrap().Workspace.ID
	head := scaleHeadOf(t, old, workspaceID)
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FLOW_METADATA_SOURCE_BYTES", "1")
	if failed, err := OpenSQLiteTestFixture(path); failed != nil || !errors.Is(err, ErrMetadataWorkBudget) {
		if failed != nil {
			_ = failed.Close()
		}
		t.Fatalf("startup with exhausted source budget must fail: %v", err)
	}
	inspection, err := OpenDatabaseForInspection(ctx, DatabaseConfig{Path: path})
	if err != nil {
		t.Fatal(err)
	}
	status, statusErr := inspection.RecordJournalCaptureStatus(ctx)
	if err := inspection.Close(); err != nil {
		t.Fatal(err)
	}
	if statusErr != nil || !status.Enabled || status.UncoveredWorkspaces != 0 {
		t.Fatalf("inspection after failed admission = %+v, %v", status, statusErr)
	}

	t.Setenv("FLOW_METADATA_SOURCE_BYTES", "")
	upgraded := open()
	defer upgraded.Close()
	if !upgraded.BoundedMetadataEnabled() || !upgraded.RecordJournalReady() {
		t.Fatal("restart did not admit the prepared workspace")
	}
	data, ok := upgraded.BootstrapForContext(ctx, workspace)
	if !ok || !slices.ContainsFunc(data.Projects, func(project domain.Project) bool {
		return project.ID == projectID && project.Name == "Committed before restart"
	}) || scaleHeadOf(t, upgraded, workspaceID) != head {
		t.Fatal("retry changed the committed project or journal cursor")
	}
}

func TestDefaultMetadataUpgradeReplacesSQLiteContentTriggers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "flow.db")
	old, err := OpenSQLiteTestFixture(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = old.Close() })
	fixture := old.Bootstrap()
	workspace, issue := fixture.Workspace.URLKey, fixture.Issues[0].ID
	const id = "legacy-comment"
	ctx := t.Context()
	tx, err := old.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := writeContentRecord(ctx, tx, workspace, "comment", issue, domain.Comment{ID: id, User: fixture.Viewer, Body: "Existing comment"}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := old.db.ExecContext(ctx, `UPDATE workspace_content_records SET id=? WHERE workspace_key=? AND kind='comment' AND resource_id=? AND id=?`, []byte(id), workspace, issue, id); err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{
		`DROP TRIGGER flow_rj_workspace_content_records_delete`,
		`CREATE TRIGGER flow_rj_workspace_content_records_delete AFTER DELETE ON workspace_content_records
			BEGIN SELECT json_array(OLD.resource_id,OLD.id); END`,
	} {
		if _, err := old.db.ExecContext(ctx, query); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := old.db.ExecContext(ctx, `DELETE FROM schema_migrations WHERE version=?`, sqliteJournalContentKeysVersion); err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}

	upgraded, err := OpenSQLiteTestFixture(path)
	if err != nil {
		t.Fatal(err)
	}
	defer upgraded.Close()
	if !upgraded.BoundedMetadataEnabled() {
		t.Fatal("default startup fell back with a legacy content key")
	}
	if _, err := upgraded.db.ExecContext(ctx, `DELETE FROM workspace_content_records WHERE workspace_key=? AND kind='comment' AND resource_id=? AND id=?`, workspace, issue, []byte(id)); err != nil {
		t.Fatal(err)
	}
	key, err := json.Marshal([]string{issue, id})
	if err != nil {
		t.Fatal(err)
	}
	var deleted int
	if err := upgraded.db.QueryRowContext(ctx, `SELECT deleted FROM record_versions WHERE workspace_key=? AND field='comments' AND record_key=?`, workspace, string(key)).Scan(&deleted); err != nil || deleted != 1 {
		t.Fatalf("removed legacy content was not journaled as deleted: %v", err)
	}
}

func TestStartupResumesJournalAndCatalogRepair(t *testing.T) {
	config := preparationDatabase(t)
	old := openPreparationDatabase(t, config)
	t.Cleanup(func() { _ = old.Close() })
	workspace := rolloutWorkspaces(t, old, 1)[0]
	ctx := WithColdWork(t.Context(), "upgrade fixture")
	if err := old.MutateWorkspace(ctx, workspace, "test.upgrade_projects", "", nil, func(data *domain.Bootstrap) error {
		for i := range MetadataCatalogBackfillBatch + 1 {
			data.Projects = append(data.Projects, domain.Project{
				ID: fmt.Sprintf("upgrade-project-%03d", i), Name: "Before upgrade", TeamIDs: []string{data.Teams[0].ID},
			})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	workspaceID, err := old.WorkspaceIDForKey(ctx, workspace)
	if err != nil {
		t.Fatal(err)
	}
	head := scaleHeadOf(t, old, workspaceID)
	if err := old.ResetMetadataCatalogBackfill(ctx, workspace, "projects"); err != nil {
		t.Fatal(err)
	}

	// Stop preparation after one committed page. Write the old replica's
	// canonical rows without a journal transaction token.
	progress, err := old.BackfillMetadataCatalog(ctx, workspace, "projects")
	if err != nil || progress.Complete || progress.Processed == 0 {
		t.Fatalf("expected a resumable catalog page: processed=%d, complete=%t, err=%v", progress.Processed, progress.Complete, err)
	}
	untracked := &sqlDatabase{DB: old.db.DB, dialect: old.dialect}
	putProject := func(id, name string) {
		t.Helper()
		body, err := json.Marshal(domain.Project{ID: id, Name: name})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := untracked.ExecContext(ctx, `UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field='projects' AND record_key=?`, body, workspace, id); err != nil {
			t.Fatal(err)
		}
	}
	const updatedID, removedID = "upgrade-project-000", "upgrade-project-001"
	putProject(updatedID, "Written during upgrade")
	if _, err := untracked.ExecContext(ctx, `DELETE FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND record_key=?`, workspace, removedID); err != nil {
		t.Fatal(err)
	}
	if err := checkRecordJournalCoverage(t.Context(), old.db, workspace); !errors.Is(err, ErrRecordJournalCoverage) {
		t.Fatalf("legacy changes from interrupted preparation must leave a coverage gap: %v", err)
	}
	// Previous releases have a completed search checkpoint with no rules
	// marker. Startup must reconcile it before treating the index as current.
	if _, err := old.db.ExecContext(t.Context(), `DELETE FROM metadata_search_index_rules WHERE workspace_key=? AND field='projects'`, workspace); err != nil {
		t.Fatal(err)
	}
	const searchID = "upgrade-project-002"
	if _, err := old.db.ExecContext(t.Context(), `UPDATE metadata_search_documents SET content='stale' WHERE workspace_key=? AND field='projects' AND record_key=?`, workspace, searchID); err != nil {
		t.Fatal(err)
	}

	upgraded := openPreparationDatabase(t, config)
	t.Cleanup(func() { _ = upgraded.Close() })
	if !upgraded.BoundedMetadataEnabled() {
		t.Fatal("startup fell back after an interrupted preparation")
	}
	var report BoundedMetadataPreparation
	if err := upgraded.boundedMetadataReadiness(t.Context(), &report); err != nil || !report.Ready {
		t.Fatalf("incomplete journal or catalog after restart: %v", err)
	}
	assertRepair := func(previous string) string {
		t.Helper()
		changes, cursor := readAllChanges(t, upgraded, workspaceID, previous)
		if cursor == previous || !slices.ContainsFunc(changes, func(change CommittedChange) bool {
			return slices.Contains(change.Invalidations, "workspace")
		}) {
			t.Fatalf("expected a new cursor with workspace invalidation, got %q from %q (%d changes)", cursor, previous, len(changes))
		}
		return cursor
	}
	head = assertRepair(head)
	keys, err := queryStrings(ctx, upgraded.db, `SELECT record_key FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND record_key LIKE 'upgrade-project-%' ORDER BY collection_order,record_key`, workspace)
	if err != nil {
		t.Fatal(err)
	}
	wantKeys := []string{updatedID}
	for i := 2; i <= MetadataCatalogBackfillBatch; i++ {
		wantKeys = append(wantKeys, fmt.Sprintf("upgrade-project-%03d", i))
	}
	if !slices.Equal(keys, wantKeys) {
		t.Fatalf("persisted order differs after repair (%d rows, want %d)", len(keys), len(wantKeys))
	}
	var searchContent, searchRules string
	if err := upgraded.db.QueryRowContext(t.Context(), `SELECT d.content,r.rules FROM metadata_search_documents d
		JOIN metadata_search_index_rules r ON r.workspace_key=d.workspace_key AND r.field=d.field
		WHERE d.workspace_key=? AND d.field='projects' AND d.record_key=?`, workspace, searchID).Scan(&searchContent, &searchRules); err != nil {
		t.Fatal(err)
	}
	wantContent := "Before upgrade"
	if upgraded.dialect == "postgres" {
		wantContent = strings.ToLower(wantContent) // its copies are stored folded
	}
	if !strings.Contains(searchContent, wantContent) || searchRules != upgraded.metadataSearchRules() {
		t.Fatalf("startup did not reconcile the index before recording the current search rules: content %q, current rules %t", searchContent, searchRules == upgraded.metadataSearchRules())
	}
	var summary []byte
	if err := upgraded.db.QueryRowContext(t.Context(), `SELECT summary FROM metadata_catalog WHERE workspace_key=? AND field='projects' AND record_key=?`, workspace, updatedID).Scan(&summary); err != nil {
		t.Fatal(err)
	}
	var project domain.Project
	if err := json.Unmarshal(summary, &project); err != nil || project.Name != "Written during upgrade" {
		t.Fatal("repaired catalog lost the legacy replica's edit")
	}
	var count int
	if err := upgraded.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM metadata_catalog WHERE workspace_key=? AND field='projects' AND record_key=?`, workspace, removedID).Scan(&count); err != nil || count != 0 {
		t.Fatalf("repaired catalog retained a deleted project: count=%d, err=%v", count, err)
	}

	// During a rolling upgrade an old replica can keep writing after the
	// first bounded replica admits the workspace.
	putProject(updatedID, "Written after admission")
	if err := checkRecordJournalCoverage(t.Context(), upgraded.db, workspace); !errors.Is(err, ErrRecordJournalCoverage) {
		t.Fatalf("expected a journal gap from the running legacy writer: %v", err)
	}
	if err := upgraded.ReloadWorkspace(t.Context(), workspace); err != nil {
		t.Fatal(err)
	}
	if err := checkRecordJournalCoverage(t.Context(), upgraded.db, workspace); err != nil {
		t.Fatalf("reload left a journal coverage gap: %v", err)
	}
	assertRepair(head)
	if err := upgraded.db.QueryRowContext(t.Context(), `SELECT summary FROM metadata_catalog WHERE workspace_key=? AND field='projects' AND record_key=?`, workspace, updatedID).Scan(&summary); err != nil {
		t.Fatal(err)
	}
	project = domain.Project{}
	if err := json.Unmarshal(summary, &project); err != nil || project.Name != "Written after admission" {
		t.Fatal("repaired catalog lost the live legacy update")
	}
	data, ok := upgraded.BootstrapForContext(WithColdWork(t.Context(), "upgrade fixture"), workspace)
	if !ok || !slices.ContainsFunc(data.Projects, func(p domain.Project) bool {
		return p.ID == updatedID && p.Name == "Written after admission"
	}) {
		t.Fatal("bounded replica did not install the legacy writer's edit")
	}

	newWorkspace := rolloutWorkspaces(t, old, 1)[0]
	if err := upgraded.ReloadAllWorkspaces(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !upgraded.HasWorkspace(newWorkspace) {
		t.Fatal("bounded replica did not install the workspace created by the legacy writer")
	}
	if err := upgraded.boundedMetadataReadiness(t.Context(), &report); err != nil || !report.Ready {
		t.Fatalf("new workspace was installed without complete journal and catalog coverage: %v", err)
	}
}
