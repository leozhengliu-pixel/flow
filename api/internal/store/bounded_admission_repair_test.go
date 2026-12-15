package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

// admissionDriftFixture creates a workspace with documents and API keys,
// admits it once, and returns the closed database and its workspace key.
func admissionDriftFixture(t *testing.T) (DatabaseConfig, string) {
	t.Helper()
	config := preparationDatabase(t)
	ctx := WithColdWork(t.Context(), "admission drift fixture")
	repo := openAdmissionDrift(t, config)
	user, token, err := repo.Register(ctx, "Drift owner", idgen.New("drift-")+"@example.test", "drift-fixture-password")
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.VerifyEmail(ctx, token); err != nil {
		t.Fatal(err)
	}
	user.EmailVerified = true
	created, err := repo.CreateWorkspace(ContextWithActor(ctx, user), "Drift workspace", "drift-workspace", "us")
	if err != nil {
		t.Fatal(err)
	}
	workspace := created.Workspace.URLKey
	at := time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)
	if err := repo.MutateWorkspace(WithMetadataFields(ctx, "documents", "apiKeys"), workspace, "test.admission_drift_seed", "", nil, func(data *domain.Bootstrap) error {
		for i := range 3 {
			data.Documents = append(data.Documents, domain.Document{ID: fmt.Sprintf("drift-document-%d", i), Title: "Drift document",
				TeamIDs: []string{data.Teams[0].ID}, Content: "Drift notes.", Creator: data.Viewer, Version: 1, CreatedAt: at, UpdatedAt: at})
		}
		for i := range 2 {
			data.APIKeys = append(data.APIKeys, domain.APIKey{ID: fmt.Sprintf("drift-key-%d", i), CreatorID: user.ID,
				Scopes: []string{"read"}, TeamRestriction: "all", CreatedAt: at})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := repo.Close(); err != nil {
		t.Fatal(err)
	}
	// Admit it once, as the first bounded replica of the rollout did.
	if err := openAdmissionDrift(t, config).Close(); err != nil {
		t.Fatal(err)
	}
	return config, workspace
}

func openAdmissionDrift(t *testing.T, config DatabaseConfig) *SQLiteStore {
	t.Helper()
	repo, err := OpenDatabaseContext(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	if !repo.BoundedMetadataEnabled() || !repo.RecordJournalReady() {
		t.Fatal("opened without bounded metadata and journal readiness")
	}
	return repo
}

// injectAdmissionDrift leaves what a writer outside the record journal left
// in #333: a canonical document with neither a record version nor a catalog
// row, a document re-created after a journaled delete (a tombstone version and
// no catalog row), and API key catalog rows without canonical records. Every collection
// checkpoint stays complete and no journal key is pending.
func injectAdmissionDrift(ctx context.Context, t *testing.T, repo *SQLiteStore, workspace string) {
	t.Helper()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := repo.db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	const document = "drift-document-1"
	exec(`DELETE FROM record_versions WHERE workspace_key=? AND field='documents' AND record_key=?`, workspace, document)
	exec(`DELETE FROM metadata_catalog_relations WHERE workspace_key=? AND field='documents' AND record_key=?`, workspace, document)
	exec(`DELETE FROM metadata_catalog WHERE workspace_key=? AND field='documents' AND record_key=?`, workspace, document)
	// A journaled delete left a tombstone and retired the catalog row, then
	// the old writer wrote the record again.
	const recreated = "drift-document-0"
	exec(`UPDATE record_versions SET version=version+1,deleted=1 WHERE workspace_key=? AND field='documents' AND record_key=?`, workspace, recreated)
	exec(`DELETE FROM metadata_catalog_relations WHERE workspace_key=? AND field='documents' AND record_key=?`, workspace, recreated)
	exec(`DELETE FROM metadata_catalog WHERE workspace_key=? AND field='documents' AND record_key=?`, workspace, recreated)
	for i := range 3 {
		exec(`INSERT INTO metadata_catalog(workspace_key,field,record_key,collection_order,version,body_bytes,summary,omitted,created_at,updated_at,archived)
			SELECT workspace_key,field,?,collection_order,version,body_bytes,summary,omitted,created_at,updated_at,archived FROM metadata_catalog
			WHERE workspace_key=? AND field='apiKeys' AND record_key='drift-key-0'`, fmt.Sprintf("drift-orphan-key-%d", i), workspace)
	}
}

// catalogCheckpoints returns every checkpoint row of the workspace.
func catalogCheckpoints(ctx context.Context, t *testing.T, repo *SQLiteStore, workspace string) []string {
	t.Helper()
	rows, err := repo.db.QueryContext(ctx, `SELECT field,last_record_key,started,phase,omissions,digest,revision FROM metadata_catalog_collections WHERE workspace_key=? ORDER BY field`, workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	result := []string{}
	for rows.Next() {
		var field, last, digest, revision string
		var started, phase int
		var omissions int64
		if err := rows.Scan(&field, &last, &started, &phase, &omissions, &digest, &revision); err != nil {
			t.Fatal(err)
		}
		if phase != 2 {
			t.Fatalf("checkpoint %s phase = %d, want 2", field, phase)
		}
		result = append(result, fmt.Sprint(field, last, started, phase, omissions, digest, revision))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return result
}

func recordAdmissionDriftRepairs(t *testing.T) *[]admissionDriftReport {
	t.Helper()
	reports := &[]admissionDriftReport{}
	hook := func(_ *SQLiteStore, _ int, report admissionDriftReport) { *reports = append(*reports, report) }
	admissionDriftRepairHookForTesting.Store(&hook)
	t.Cleanup(func() { admissionDriftRepairHookForTesting.Store(nil) })
	return reports
}

// A bounded replica started after a writer outside the journal left row
// drift that the collection and journal checks do not see (#333).
// Preparation reports ready and admission alone refuses the workspace;
// startup now repairs the drift and admits it.
func TestStartupAdmissionRepairsOldWriterRowDrift(t *testing.T) {
	config, workspace := admissionDriftFixture(t)
	ctx := WithColdWork(t.Context(), "admission drift")
	repo := openAdmissionDrift(t, config)
	injectAdmissionDrift(ctx, t, repo, workspace)

	// The state that crash-looped: preparation reports ready, admission
	// refuses the workspace.
	if pending, err := repo.recordJournalStartupPending(ctx); err != nil || pending {
		t.Fatalf("journal pending = %v, %v", pending, err)
	}
	if ready, err := repo.prepareStartupMetadata(ctx); err != nil || !ready {
		t.Fatalf("startup preparation ready = %v, %v", ready, err)
	}
	if err := repo.loadResidentWorkspaces(ctx); !errors.Is(err, ErrBoundedMetadataCoverage) {
		t.Fatalf("admission without the repair = %v, want coverage refusal", err)
	}
	var workspaceID string
	var tombstone int64
	if err := repo.db.QueryRowContext(ctx, `SELECT workspace_id FROM workspace_states WHERE workspace_key=?`, workspace).Scan(&workspaceID); err != nil {
		t.Fatal(err)
	}
	if err := repo.db.QueryRowContext(ctx, `SELECT version FROM record_versions WHERE workspace_key=? AND field='documents' AND record_key='drift-document-0' AND deleted=1`, workspace).Scan(&tombstone); err != nil {
		t.Fatal(err)
	}
	head := scaleHeadOf(t, repo, workspaceID)
	if err := repo.Close(); err != nil {
		t.Fatal(err)
	}

	reports := recordAdmissionDriftRepairs(t)
	repo = openAdmissionDrift(t, config)
	if len(*reports) != 1 || (*reports)[0] != (admissionDriftReport{Workspaces: 1, Journal: 1, Revived: 1, Collections: 2}) {
		t.Fatalf("drift repairs = %+v, want one round reviving a document and revisiting documents and apiKeys", *reports)
	}
	// The re-created document is revived as a journaled write records it
	// (version+1, live) and the repair publishes a journal change.
	if version, deleted, err := repo.RecordVersion(ctx, workspace, RecordKey{"documents", "drift-document-0"}); err != nil || deleted || version != fmt.Sprint(tombstone+1) {
		t.Fatalf("re-created document version = %q deleted=%t (%v), want %d live", version, deleted, err, tombstone+1)
	}
	if after := scaleHeadOf(t, repo, workspaceID); after == head {
		t.Fatalf("revival published no journal change (head %s)", head)
	}
	found := false
	for _, key := range repo.WorkspaceKeys() {
		found = found || key == workspace
	}
	if !found {
		t.Fatalf("workspace %q not admitted: %v", workspace, repo.WorkspaceKeys())
	}
	tx, err := repo.db.BeginTx(ctx, metadataReadOptions(repo.dialect))
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.validateResidentBackfill(ctx, tx, workspace); err != nil {
		t.Fatalf("admission audit after repair: %v", err)
	}
	if drifted, err := residentDriftCollections(ctx, tx, workspace); err != nil || len(drifted) != 0 {
		t.Fatalf("drifted collections after repair = %v, %v", drifted, err)
	}
	_ = tx.Rollback()
	for _, field := range []string{"documents", "apiKeys"} {
		var canonical, catalog int
		if err := repo.db.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM workspace_metadata_records WHERE workspace_key=? AND field=?),(SELECT COUNT(*) FROM metadata_catalog WHERE workspace_key=? AND field=?)`,
			workspace, field, workspace, field).Scan(&canonical, &catalog); err != nil {
			t.Fatal(err)
		}
		if canonical == 0 || canonical != catalog {
			t.Fatalf("%s: canonical %d, catalog %d", field, canonical, catalog)
		}
	}
	var versions int
	if err := repo.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM record_versions WHERE workspace_key=? AND field='documents' AND record_key='drift-document-1' AND deleted=0`, workspace).Scan(&versions); err != nil || versions != 1 {
		t.Fatalf("seeded document versions = %d, %v", versions, err)
	}
	catalogCheckpoints(ctx, t, repo, workspace)
	if err := repo.Close(); err != nil {
		t.Fatal(err)
	}

	// The repaired workspace starts without another repair.
	*reports = nil
	if err := openAdmissionDrift(t, config).Close(); err != nil {
		t.Fatal(err)
	}
	if len(*reports) != 0 {
		t.Fatalf("restart after repair ran drift repairs: %+v", *reports)
	}
}

// A workspace without drift is admitted without the audit sweep or any
// collection revisit: its checkpoints stay exactly as they were.
func TestStartupAdmissionWithoutDriftSkipsRepair(t *testing.T) {
	config, workspace := admissionDriftFixture(t)
	ctx := WithColdWork(t.Context(), "admission without drift")
	repo := openAdmissionDrift(t, config)
	before := catalogCheckpoints(ctx, t, repo, workspace)
	if err := repo.Close(); err != nil {
		t.Fatal(err)
	}
	reports := recordAdmissionDriftRepairs(t)
	repo = openAdmissionDrift(t, config)
	if len(*reports) != 0 {
		t.Fatalf("startup without drift ran drift repairs: %+v", *reports)
	}
	if after := catalogCheckpoints(ctx, t, repo, workspace); strings.Join(after, "\n") != strings.Join(before, "\n") {
		t.Fatalf("checkpoints changed without drift:\n%v\n%v", before, after)
	}
}

// A writer that drifts the workspace again after every repair cannot hold
// startup in a loop: it fails after the bounded rounds with the reason.
func TestStartupAdmissionDriftRepairIsBounded(t *testing.T) {
	config, workspace := admissionDriftFixture(t)
	ctx := WithColdWork(t.Context(), "admission drift rounds")
	repo := openAdmissionDrift(t, config)
	injectAdmissionDrift(ctx, t, repo, workspace)
	if err := repo.Close(); err != nil {
		t.Fatal(err)
	}
	rounds := 0
	hook := func(s *SQLiteStore, _ int, _ admissionDriftReport) {
		rounds++
		if _, err := s.db.ExecContext(ctx, `DELETE FROM metadata_catalog WHERE workspace_key=? AND field='documents' AND record_key='drift-document-2'`, workspace); err != nil {
			t.Error(err)
		}
	}
	admissionDriftRepairHookForTesting.Store(&hook)
	t.Cleanup(func() { admissionDriftRepairHookForTesting.Store(nil) })
	failed, err := OpenDatabaseContext(t.Context(), config)
	if failed != nil {
		_ = failed.Close()
	}
	if !errors.Is(err, ErrBoundedMetadataCoverage) || !strings.Contains(err.Error(), "repair rounds") {
		t.Fatalf("startup under a drifting writer = %v, want a bounded coverage refusal", err)
	}
	if rounds != admissionDriftRepairRounds {
		t.Fatalf("repair rounds = %d, want %d", rounds, admissionDriftRepairRounds)
	}
}
