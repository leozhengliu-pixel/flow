package store

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

func TestRequiredStartupRetriesAbortedJournalRepair(t *testing.T) {
	config := DatabaseConfig{Driver: "sqlite", Path: filepath.Join(t.TempDir(), "aborted-repair.db")}
	f := openJournalScaleDatabase(t, config)
	workspace, id := f.data.Workspace.URLKey, f.data.Workspace.ID
	after := scaleHead(t, f)
	if count, err := f.ScheduleRecordJournalResync(t.Context(), workspace); err != nil || count != 1 {
		t.Fatalf("schedule repair: count=%d err=%v", count, err)
	}
	epoch, err := f.AuthzEpoch(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(t.Context(), `CREATE TRIGGER abort_startup_repair BEFORE INSERT ON record_journal BEGIN SELECT RAISE(ABORT,'repair interrupted'); END`); err != nil {
		t.Fatal(err)
	}
	if repo, err := OpenDatabaseContext(t.Context(), config); repo != nil || !errors.Is(err, ErrBoundedMetadataCoverage) {
		if repo != nil {
			_ = repo.Close()
		}
		t.Fatalf("startup with interrupted repair: %v", err)
	}
	if page, err := f.ReadCommittedChanges(t.Context(), id, after, 100, 4096); !errors.Is(err, ErrRecordJournalCoverage) || page.Head != after || page.AuthzEpoch != epoch {
		t.Fatalf("aborted repair changed the journal head or epoch: %+v, %v", page, err)
	}
	if _, err := f.db.ExecContext(t.Context(), `DROP TRIGGER abort_startup_repair`); err != nil {
		t.Fatal(err)
	}
	repo, err := OpenDatabaseContext(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	if page, err := repo.ReadCommittedChanges(t.Context(), id, after, 100, 4096); err != nil || len(page.Transactions) != 1 || page.ResyncRequired || page.Next == after || page.AuthzEpoch != epoch {
		t.Fatalf("retry did not publish the workspace invalidation: %+v, %v", page, err)
	}
}

func scaleResidentProbe(repo *SQLiteStore) *SQLiteStore {
	probe := &SQLiteStore{db: repo.db, dialect: repo.dialect, maxStateBytes: repo.maxStateBytes, workspaces: map[string]domain.Bootstrap{}, metadataResidency: newMetadataResidency()}
	// Exercise the storage primitive independently of the production gate.
	// Existing business consumers cannot run against this partial snapshot.
	probe.metadataResidency.requireCoverage = false
	return probe
}

func TestScaleResidentRecoveryKeepsPolicyAndEvictsRecords(t *testing.T) {
	f := journalScaleDatabase(t)
	workspace := f.data.Workspace.URLKey
	const seededTeams = 300
	parent := f.data.Teams[0].ID
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), workspace, "scale_p21.seed", "", nil, func(data *domain.Bootstrap) error {
		for i := 0; i < seededTeams; i++ {
			id := fmt.Sprintf("p21-policy-%04d", i)
			data.Teams = append(data.Teams, domain.Team{ID: id, Key: id, Private: i%3 == 0})
			data.TeamSettings[id] = domain.TeamSettings{TeamID: id, Access: "private", ParentTeamID: parent}
		}
		data.Projects = append(data.Projects, domain.Project{ID: "p21-large-project", Description: strings.Repeat("body", 200000)})
		data.Projects = append(data.Projects, domain.Project{ID: "p21-small-project", Description: "owned small detail"})
		data.Trash = append(data.Trash, domain.TrashEntry{ID: "p21-large-trash", Payload: []byte(`{"body":"` + strings.Repeat("x", 800000) + `"}`)})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	probe := scaleResidentProbe(f.SQLiteStore)
	probe.metadataResidency.cacheLimit = 2048
	if err := probe.loadResidentWorkspaces(t.Context()); err != nil {
		t.Fatal(err)
	}
	resident, ok := probe.storedWorkspace(workspace)
	if !ok {
		t.Fatal("resident workspace missing")
	}
	first := len(f.data.Teams)
	if resident.Workspace.ID != f.data.Workspace.ID || resident.Workspace.URLKey != workspace || len(resident.Teams) != first+seededTeams {
		t.Fatal("resident policy lost the workspace or its team directory")
	}
	for i, team := range resident.Teams[first:] {
		id := fmt.Sprintf("p21-policy-%04d", i)
		settings := resident.TeamSettings[id]
		if team.ID != id || team.Private != (i%3 == 0) || settings.Access != "private" || settings.ParentTeamID != parent {
			t.Fatalf("resident team %d lost its order or policy: %+v / %+v", i, team, settings)
		}
	}
	if len(resident.Projects) != 0 || len(resident.Documents) != 0 || len(resident.Trash) != 0 || len(resident.Users) != 0 {
		t.Fatal("recovery retained record collections")
	}
	if probe.WorkspaceMetadataDecodes() != 0 {
		t.Fatal("resident recovery decoded full workspace")
	}
	if probe.metadataResidency.cacheBytes > probe.metadataResidency.cacheLimit {
		t.Fatal("record cache exceeded byte budget")
	}
	changedTeam := resident.Teams[first].ID
	if err := f.MutateWorkspace(WithMetadataFields(WithColdWork(t.Context(), "workspace fixture"), "teams", "teamSettings"), workspace, "team.updated", changedTeam, map[string]string{"name": "P21 policy change"}, func(data *domain.Bootstrap) error {
		for i := range data.Teams {
			if data.Teams[i].ID == changedTeam {
				data.Teams[i].Private = !data.Teams[i].Private
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := probe.ReloadWorkspace(t.Context(), workspace); err != nil {
		t.Fatal(err)
	}
	updated, _ := probe.storedWorkspace(workspace)
	if len(updated.Teams) != len(resident.Teams) || updated.Teams[first].ID != changedTeam || updated.Teams[first].Private {
		t.Fatal("record cache reused a stale policy revision or changed an earlier snapshot")
	}
	if err := probe.ReloadAllWorkspaces(t.Context()); err != nil {
		t.Fatal(err)
	}
	if probe.WorkspaceMetadataDecodes() != 0 {
		t.Fatal("reload decoded full workspace")
	}
	// Scoped snapshots cannot mistake the resident policy for a complete copy.
	small, err := probe.HydrateWorkspaceMetadata(t.Context(), workspace, MetadataRecordScope{Read: []RecordKey{{"projects", "p21-small-project"}}})
	if err != nil || len(small.Data.Projects) != 1 || small.Data.Projects[0].Description != "owned small detail" {
		t.Fatalf("bounded detail did not read its canonical record: %v", err)
	}
	hydrated, err := probe.HydrateWorkspaceMetadata(t.Context(), workspace, MetadataRecordScope{Read: []RecordKey{{"projects", "p21-large-project"}}})
	if !errors.Is(err, ErrMetadataPageBudget) || len(hydrated.Data.Projects) != 0 {
		t.Fatalf("oversized detail bypassed record budget: %v", err)
	}
	if probe.WorkspaceMetadataDecodes() != 0 {
		t.Fatal("scoped canonical detail took the full decoder path")
	}
	if _, _, err := probe.BeginWorkspaceRead(t.Context(), workspace); !errors.Is(err, ErrBoundedMetadataCoverage) {
		t.Fatalf("unregistered read silently used partial residency: %v", err)
	}
	called := false
	if err := probe.mutateFull(t.Context(), workspace, "unregistered.new_handler", nil, func(*domain.Bootstrap) (string, error) { called = true; return "", nil }); !errors.Is(err, ErrBoundedMetadataCoverage) || called {
		t.Fatalf("unregistered full mutation ran: called=%v error=%v", called, err)
	}
}

func TestScaleResidentRecoveryRejectsUnknownFieldsAndPreservesInstalledCopy(t *testing.T) {
	f := journalScaleDatabase(t)
	probe := scaleResidentProbe(f.SQLiteStore)
	workspace := f.data.Workspace.URLKey
	if err := probe.loadResidentWorkspaces(t.Context()); err != nil {
		t.Fatal(err)
	}
	before, _ := probe.storedWorkspace(workspace)
	// Corrupt only the owned workspace's root; the failed recovery must not
	// publish any of the newly read workspaces or ledger reservations.
	var raw []byte
	if err := f.db.QueryRowContext(t.Context(), `SELECT data FROM workspace_states WHERE workspace_key=?`, workspace).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_, _ = f.db.ExecContext(context.Background(), `UPDATE workspace_states SET data=? WHERE workspace_key=?`, raw, workspace)
	}()
	unknown := append([]byte(`{"newUnregisteredCollection":[],`), raw[1:]...)
	if _, err := f.db.ExecContext(t.Context(), `UPDATE workspace_states SET data=? WHERE workspace_key=?`, unknown, workspace); err != nil {
		t.Fatal(err)
	}
	if err := probe.ReloadAllWorkspaces(t.Context()); !errors.Is(err, ErrBoundedMetadataCoverage) {
		t.Fatalf("unknown field was silently ignored: %v", err)
	}
	after, _ := probe.storedWorkspace(workspace)
	if !reflect.DeepEqual(before, after) || probe.metadataResidency.work.used != 0 {
		t.Fatal("failed recovery changed installed state or leaked work lease")
	}
}

func TestScalePolicyBudgetIsSharedAcrossWorkspaces(t *testing.T) {
	f := journalScaleDatabase(t)
	other, err := f.CreateWorkspace(ContextWithActor(t.Context(), f.data.Viewer), "P21 additional owned workspace", idgen.New("scale-p21-"), "us")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := f.DeleteWorkspace(context.Background(), other.Workspace.URLKey); err != nil {
			t.Errorf("clean up additional owned workspace: %v", err)
		}
	})
	probe := scaleResidentProbe(f.SQLiteStore)
	if err := probe.loadResidentWorkspaces(t.Context()); err != nil {
		t.Fatal(err)
	}
	probe.metadataResidency.mu.Lock()
	used := probe.metadataResidency.policyBytes
	if probe.metadataResidency.policy[other.Workspace.URLKey] == 0 || probe.metadataResidency.policy[f.data.Workspace.URLKey] == 0 {
		t.Fatal("both workspaces were not charged")
	}
	probe.metadataResidency.mu.Unlock()
	probe.metadataResidency.policyLimit = used - 1
	before := probe.workspaces
	if err := probe.ReloadAllWorkspaces(t.Context()); !errors.Is(err, ErrMetadataWorkBudget) {
		t.Fatalf("recovery crossed aggregate policy budget: %v", err)
	}
	if reflect.ValueOf(before).Pointer() != reflect.ValueOf(probe.workspaces).Pointer() {
		t.Fatal("budget failure partially replaced installed workspaces")
	}
}

func TestScaleRecoveryRejectsCanonicalFieldsOutsideManifest(t *testing.T) {
	f := journalScaleDatabase(t)
	workspace := f.data.Workspace.URLKey
	probe := scaleResidentProbe(f.SQLiteStore)
	if err := probe.loadResidentWorkspaces(t.Context()); err != nil {
		t.Fatal(err)
	}
	before, _ := probe.storedWorkspace(workspace)
	tx, err := f.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	scaleSeedRow(t, tx, workspace, "unregisteredP21Field", "new-record", 0, map[string]string{"body": strings.Repeat("x", 800000)})
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := probe.ReloadWorkspace(t.Context(), workspace); !errors.Is(err, ErrBoundedMetadataCoverage) {
		t.Fatalf("canonical field outside manifest was silently ignored: %v", err)
	}
	after, _ := probe.storedWorkspace(workspace)
	if !reflect.DeepEqual(before, after) || probe.metadataResidency.work.used != 0 {
		t.Fatal("rejected canonical field changed installed state or leaked a lease")
	}
}

func TestScaleRecoveryRejectsUnknownPolicySetting(t *testing.T) {
	f := journalScaleDatabase(t)
	workspace := f.data.Workspace.URLKey
	tx, err := f.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	scaleSeedRow(t, tx, workspace, "workspaceSettings", "unregisteredP21Policy", 0, true)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	probe := scaleResidentProbe(f.SQLiteStore)
	if err := probe.loadResidentWorkspaces(t.Context()); !errors.Is(err, ErrBoundedMetadataCoverage) {
		t.Fatalf("unknown policy setting was silently ignored: %v", err)
	}
}

func TestScalePolicyCopiesDoNotReplaceCanonicalDetails(t *testing.T) {
	f := journalScaleDatabase(t)
	workspace := f.data.Workspace.URLKey
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), workspace, "scale_p21.seed", "", nil, func(data *domain.Bootstrap) error {
		data.Projects = append(data.Projects, domain.Project{ID: "p21-canonical-detail", Name: "Canonical project", Description: "canonical body", TeamIDs: []string{data.Teams[0].ID}})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	probe := scaleResidentProbe(f.SQLiteStore)
	if err := probe.loadResidentWorkspaces(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, exact := probe.copyRevisionOf(workspace); exact {
		t.Fatal("policy-only copy claimed a complete metadata revision")
	}
	access, err := probe.ResolveAccess(t.Context(), workspace, f.data.Viewer.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	data, allowed, err := probe.ResourceReadMetadata(scaleResourceOutputContext(t), access, "projects", "p21-canonical-detail")
	if err != nil || !allowed || len(data.Projects) != 1 || data.Projects[0].Description != "canonical body" {
		t.Fatalf("partial residency hid canonical detail: allowed=%v error=%v projects=%d", allowed, err, len(data.Projects))
	}
	if probe.WorkspaceMetadataDecodes() != 0 {
		t.Fatal("native detail decoded the whole workspace")
	}
}

func TestScaleInternalWorkAdmissionCancelsAndDoesNotLeak(t *testing.T) {
	budget := newMetadataWorkBudget(100)
	ctx, release, err := budget.acquire(t.Context(), 100)
	if err != nil {
		t.Fatal(err)
	}
	_, nestedRelease, err := budget.acquire(ctx, 100)
	if err != nil {
		t.Fatal(err)
	}
	nestedRelease()
	if _, _, err := budget.acquire(ctx, 101); !errors.Is(err, ErrMetadataWorkBudget) {
		t.Fatal("nested operation enlarged its lease")
	}
	var wait sync.WaitGroup
	for range 16 {
		wait.Add(1)
		go func() {
			defer wait.Done()
			cancelled, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
			defer cancel()
			if _, _, err := budget.acquire(cancelled, 1); !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("waiting work ignored cancellation: %v", err)
			}
		}()
	}
	wait.Wait()
	release()
	release()
	if budget.used != 0 || budget.waiting != 0 {
		t.Fatalf("leaked admission: used=%d waiting=%d", budget.used, budget.waiting)
	}
}

func TestScaleResidentBackfillCoverageRejectsOldWriterGaps(t *testing.T) {
	f := journalScaleDatabase(t)
	workspace := f.data.Workspace.URLKey
	// Limit this owned fixture to policy collections. Scalar catalog parsing
	// is a separate metadata catalog concern; readiness must still cover every row present.
	tx, err := f.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(t.Context(), `DELETE FROM workspace_metadata_records WHERE workspace_key=? AND field NOT IN ('teams','teamSettings')`, workspace); err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(t.Context(), `DELETE FROM metadata_catalog_collections WHERE workspace_key=? AND field='teams'`, workspace); err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	check := func() error {
		tx, err := f.db.BeginTx(t.Context(), metadataReadOptions(f.dialect))
		if err != nil {
			return err
		}
		defer tx.Rollback()
		return f.validateResidentBackfill(t.Context(), tx, workspace)
	}
	if err := check(); !errors.Is(err, ErrBoundedMetadataCoverage) {
		t.Fatalf("incomplete catalog was accepted: %v", err)
	}
	rows, err := f.db.QueryContext(t.Context(), `SELECT DISTINCT field FROM workspace_metadata_records WHERE workspace_key=? ORDER BY field`, workspace)
	if err != nil {
		t.Fatal(err)
	}
	fields := []string{}
	for rows.Next() {
		var field string
		if err := rows.Scan(&field); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		fields = append(fields, field)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range fields {
		for {
			progress, err := f.BackfillMetadataCatalog(t.Context(), workspace, field)
			if err != nil {
				t.Fatal(err)
			}
			if progress.Complete {
				break
			}
		}
	}
	if err := check(); err != nil {
		t.Fatalf("completed canonical backfill rejected: %v", err)
	}
	t.Run("live authority disabled", func(t *testing.T) {
		tx, err := f.db.BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		// Roll back the mode change so other shared-database fixtures never
		// observe it. The store's startup-ready bit deliberately stays true.
		defer tx.Rollback()
		if _, err := tx.ExecContext(t.Context(), `UPDATE record_journal_mode SET enabled=0 WHERE id=1`); err != nil {
			t.Fatal(err)
		}
		if err := f.validateResidentBackfill(t.Context(), tx, workspace); !errors.Is(err, ErrBoundedMetadataCoverage) {
			t.Fatalf("disabled live journal authority was accepted: %v", err)
		}
	})
	t.Run("journal repair pending", func(t *testing.T) {
		tx, err := f.db.BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if _, err := tx.ExecContext(t.Context(), `INSERT INTO record_journal_coverage(workspace_key,phase,last_field,last_key) VALUES(?,0,'','') ON CONFLICT(workspace_key) DO UPDATE SET phase=0`, workspace); err != nil {
			t.Fatal(err)
		}
		if err := f.validateResidentBackfill(t.Context(), tx, workspace); !errors.Is(err, ErrBoundedMetadataCoverage) {
			t.Fatalf("pending journal repair was accepted: %v", err)
		}
	})
	if _, err := f.db.DB.ExecContext(t.Context(), rewriteSQL(`UPDATE workspace_metadata_records SET collection_order=collection_order+1 WHERE workspace_key=? AND field=?`, f.dialect), workspace, fields[0]); err != nil {
		t.Fatal(err)
	}
	if f.RecordJournalCapture() == RecordJournalCaptureApplication {
		if _, err := f.ScheduleRecordJournalResync(t.Context(), workspace); err != nil {
			t.Fatal(err)
		}
	}
	if err := check(); !errors.Is(err, ErrBoundedMetadataCoverage) {
		t.Fatalf("old-writer gap was accepted: %v", err)
	}
}
