package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"flow/api/internal/telemetry"
)

func (s *SQLiteStore) requireStartupMetadata(ctx context.Context) error {
	ready, err := s.prepareStartupMetadata(ctx)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil || !ready {
		if err == nil {
			err = ErrBoundedMetadataCoverage
		}
		boundedAdmissionFailure("startup metadata preparation failed", err)
		return fmt.Errorf("startup metadata preparation: %w", err)
	}
	return nil
}

func (s *SQLiteStore) loadStartupMetadata(ctx context.Context) error {
	if err := s.requireStartupMetadata(ctx); err != nil {
		return err
	}
	if err := checkMetadataSpoolSpace(0); err != nil {
		return err
	}
	// Discard any temporary image used for historical migrations before
	// admitting the workspace from SQL.
	s.workspaces, s.copyRevisions = nil, nil
	s.metadataResidency = newMetadataResidency()
	budget := s.metadataResidency.work
	if recorder := telemetry.FromContext(ctx); recorder != nil {
		budget.recorder = recorder
		recorder.SetSource(func(bool) telemetry.LocalStats {
			return telemetry.LocalStats{Work: budget.telemetryStats()}
		})
	}
	// One operation (and one record) may use the whole work budget.
	setMetadataOperationWork(budget.limit)
	err := telemetry.RunStartupPhase(ctx, telemetry.StartupMetadataAdmission, func() error {
		// Admission audits rows; preparation checked collections and the
		// journal. Row drift it finds is repaired here (#333).
		if err := s.admitStartupWorkspaces(ctx); err != nil {
			return err
		}
		// Only startup and creation establish the initial local history.
		// A later reload can overlap a commit, even for an absent key.
		r := s.metadataResidency
		r.mu.Lock()
		r.localHeads = make(map[string]localMetadataHead, len(r.stamps))
		for key, stamp := range r.stamps {
			r.localHeads[key] = localMetadataHead{minimum: stamp}
		}
		r.mu.Unlock()
		return checkMetadataSpoolSpace(r.startupSpoolReserve())
	})
	if err == nil {
		applyMetadataMemoryPlan()
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	boundedAdmissionFailure("startup metadata: bounded workspace admission failed", err)
	return err
}

// Reload can encounter writes from a replica that was already serving when
// startup installed the journal triggers. They have durable dirty keys and
// record versions, but only a journaled transaction can update the catalog.
func (s *SQLiteStore) repairJournalBeforeReload(ctx context.Context, workspace string) error {
	if !s.metadataResidency.requireCoverage || s.startupLock == nil {
		return nil
	}
	pending := func(ctx context.Context) (string, error) {
		var id string
		err := s.db.QueryRowContext(ctx, `SELECT w.workspace_id FROM workspace_states w
			WHERE w.workspace_key=? AND EXISTS(SELECT 1 FROM record_journal_mode WHERE id=1 AND enabled=1)
			AND (EXISTS(SELECT 1 FROM record_journal_coverage WHERE workspace_key=w.workspace_key)
				OR EXISTS(SELECT 1 FROM record_journal_dirty WHERE workspace_key=w.workspace_key)
				OR `+s.recordJournalWorkspaceMarkersSQL()+`)`,
			workspace).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return "", nil
		}
		return id, err
	}
	if id, err := pending(ctx); err != nil || id == "" {
		return err
	}
	return s.WithStartupLock(ctx, "journal reload repair", func(ctx context.Context) error {
		id, err := pending(ctx)
		if err != nil || id == "" {
			return err
		}
		if err := s.repairRecordJournalWorkspace(ctx, id); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return ErrRecordJournalCoverage
		}
		return nil
	})
}

// prepareStartupMetadata runs under the schema startup lock. A completed
// checkpoint is maintained by journaled writes and must never be reset by
// a replica starting alongside an already serving bounded replica.
func (s *SQLiteStore) prepareStartupMetadata(ctx context.Context) (bool, error) {
	defer observeJournalStartupStage(ctx, "prepareStartupMetadata")()
	var report BoundedMetadataPreparation
	if !s.RecordJournalReady() {
		return false, ErrRecordJournalUnavailable
	}
	began := time.Now()
	var journal RecordJournalRepairReport
	repair := func() error {
		pending, err := s.recordJournalStartupPending(ctx)
		if err != nil || !pending {
			return err
		}
		return telemetry.RunStartupPhase(ctx, telemetry.StartupJournalRepair, func() error {
			pass, err := s.RepairRecordJournalPass(ctx)
			journal.Repaired += pass.Repaired
			journal.Duration += pass.Duration
			return err
		})
	}
	if err := repair(); err != nil {
		return false, err
	}
	if err := s.boundedMetadataReadiness(ctx, &report); err != nil {
		return false, err
	}
	var catalog MetadataCatalogPassReport
	if report.IncompleteCollections > 0 {
		if err := telemetry.RunStartupPhase(ctx, telemetry.StartupMetadataCatalog, func() error {
			var err error
			catalog, err = s.metadataCatalogPass(ctx, catalogRepairOnly)
			return err
		}); err != nil {
			return false, err
		}
		if err := s.boundedMetadataReadiness(ctx, &report); err != nil {
			return false, err
		}
	}
	// A replica running the previous release can still write while this
	// replica prepares the catalog. Drain those captured keys before trying
	// to admit the workspace. Admission checks coverage in its own snapshot.
	if report.UncoveredWorkspaces > 0 && report.IncompleteCollections == 0 {
		if err := repair(); err != nil {
			return false, err
		}
		if err := s.boundedMetadataReadiness(ctx, &report); err != nil {
			return false, err
		}
	}
	slog.Info("startup metadata preparation", "ready", report.Ready,
		"workspaces_repaired", journal.Repaired, "workspaces_uncovered", report.UncoveredWorkspaces,
		"collections_completed", catalog.Completed, "collections_incomplete", report.IncompleteCollections,
		"journal_ms", journal.Duration.Milliseconds(), "catalog_ms", catalog.Duration.Milliseconds(),
		"duration_ms", time.Since(began).Milliseconds())
	return report.Ready, nil
}

// Check durable journal gaps before running any repair.
func (s *SQLiteStore) recordJournalStartupPending(ctx context.Context) (bool, error) {
	var pending bool
	workspaces := "FROM workspace_states w WHERE " + s.recordJournalWorkspaceMarkersSQL()
	if s.dialect == "mysql" {
		workspaces = s.mysqlJournalMarkerWorkspacesSQL("")
	}
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM record_journal_coverage)
		OR EXISTS(SELECT 1 FROM record_journal_dirty)
		OR EXISTS(SELECT 1 `+workspaces+`)`).Scan(&pending)
	return pending, err
}

// BoundedMetadataPreparation reports PrepareBoundedMetadata: the journal
// repair and catalog passes it ran and what a bounded start would still
// refuse afterwards.
type BoundedMetadataPreparation struct {
	Journal RecordJournalRepairReport `json:"journal"`
	Catalog MetadataCatalogPassReport `json:"catalog"`
	// JournalSeconds and CatalogSeconds are the passes' wall times.
	JournalSeconds float64 `json:"journalSeconds"`
	CatalogSeconds float64 `json:"catalogSeconds"`
	// UncoveredWorkspaces counts workspaces whose journal writer coverage
	// is still incomplete; IncompleteCollections the collections whose
	// catalog is not complete. Ready is true when both are zero.
	UncoveredWorkspaces   int  `json:"uncoveredWorkspaces"`
	IncompleteCollections int  `json:"incompleteCollections"`
	Ready                 bool `json:"ready"`
	// Uncovered details the first uncoveredReportLimit uncovered
	// workspace keys.
	Uncovered []RecordJournalUncovered `json:"uncovered"`
}

// RecordJournalUncovered is a workspace key whose journal coverage a bounded
// start would still refuse after the preparation.
type RecordJournalUncovered struct {
	Workspace string `json:"workspace"`
	// WorkspaceExists is false for a key no workspace owns (the next
	// repair pass discards its keys).
	WorkspaceExists bool `json:"workspaceExists"`
	// ActivationWalk is true while the walk over the workspace's records
	// after the journal was enabled is unfinished.
	ActivationWalk bool `json:"activationWalk"`
	// Pending counts the keys old writers changed, by journal scope (field;
	// "@authz" for memberships and permissions, "@core" for the root) and
	// source table.
	Pending []RecordJournalPendingScope `json:"pending"`
}

type RecordJournalPendingScope struct {
	Field  string `json:"field"`
	Source string `json:"source"`
	Keys   int    `json:"keys"`
}

const uncoveredReportLimit = 20

// PrepareBoundedMetadata runs, once and to the end, the maintenance a
// serving startup needs: the record journal repair
// over every workspace that still needs it, then the metadata catalog over
// every collection, in bounded, checkpointed transactions. It is safe on a
// database that older replicas are serving, idempotent, and resumable
// after an interruption. Rows it cannot catalog are reported, not fatal.
func (s *SQLiteStore) PrepareBoundedMetadata(ctx context.Context) (BoundedMetadataPreparation, error) {
	var result BoundedMetadataPreparation
	journal, err := s.RepairRecordJournalPass(ctx)
	result.Journal, result.JournalSeconds = journal, durationSeconds(journal.Duration)
	if err != nil {
		return result, err
	}
	catalog, err := s.metadataCatalogPass(ctx, catalogRevisit)
	result.Catalog, result.CatalogSeconds = catalog, durationSeconds(catalog.Duration)
	if err != nil {
		return result, err
	}
	return result, s.boundedMetadataReadiness(ctx, &result)
}

func (s *SQLiteStore) boundedMetadataReadiness(ctx context.Context, result *BoundedMetadataPreparation) error {
	catalogs, err := s.MetadataCatalogCompleteness(ctx)
	if err != nil {
		return err
	}
	result.IncompleteCollections = 0
	for _, catalog := range catalogs {
		result.IncompleteCollections += catalog.Incomplete
	}
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM (`+s.recordJournalUncoveredSQL("")+`) uncovered`).Scan(&result.UncoveredWorkspaces); err != nil {
		return err
	}
	result.Uncovered = []RecordJournalUncovered{}
	if result.UncoveredWorkspaces > 0 {
		keys, err := s.recordJournalReadinessKeys(ctx)
		if err != nil {
			return err
		}
		for _, key := range keys {
			gap, err := s.recordJournalUncovered(ctx, key)
			if err != nil {
				return err
			}
			result.Uncovered = append(result.Uncovered, gap)
		}
	}
	result.Ready = result.IncompleteCollections == 0 && result.UncoveredWorkspaces == 0
	return nil
}

func (s *SQLiteStore) recordJournalReadinessKeys(ctx context.Context) ([]string, error) {
	return queryStrings(ctx, s.db, s.recordJournalUncoveredSQL("")+` ORDER BY 1 LIMIT `+fmt.Sprint(uncoveredReportLimit))
}

func (s *SQLiteStore) recordJournalUncovered(ctx context.Context, workspace string) (RecordJournalUncovered, error) {
	gap := RecordJournalUncovered{Workspace: workspace, Pending: []RecordJournalPendingScope{}}
	var exists, walk int
	if err := s.db.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM workspace_states WHERE workspace_key=?),(SELECT COUNT(*) FROM record_journal_coverage WHERE workspace_key=?)`, workspace, workspace).Scan(&exists, &walk); err != nil {
		return gap, err
	}
	gap.WorkspaceExists, gap.ActivationWalk = exists != 0, walk != 0
	rows, err := s.db.QueryContext(ctx, `SELECT field,source,COUNT(*) FROM record_journal_dirty WHERE workspace_key=? GROUP BY field,source ORDER BY field,source LIMIT `+fmt.Sprint(uncoveredReportLimit), workspace)
	if err != nil {
		return gap, err
	}
	defer rows.Close()
	for rows.Next() {
		var scope RecordJournalPendingScope
		if err := rows.Scan(&scope.Field, &scope.Source, &scope.Keys); err != nil {
			return gap, err
		}
		gap.Pending = append(gap.Pending, scope)
	}
	return gap, rows.Err()
}

// durationSeconds keeps reports readable.
func durationSeconds(d time.Duration) float64 { return d.Round(time.Millisecond).Seconds() }
