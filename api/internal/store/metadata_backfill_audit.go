package store

import (
	"context"
	"fmt"
)

// The canonical/catalog audit (validateResidentBackfill) certifies a
// workspace when a resident image is admitted from SQL: at startup and on
// ReloadAllWorkspaces (loadResidentWorkspaces), and when a created workspace
// is first installed (publishCreatedWorkspaceLocked). It visits every
// canonical row of the workspace.
//
// A write's own publication of the workspaces it changed
// (publishColdLegacyWriteLocked: the incremental COLD publication or its
// reload fallback) checks only the journal (validateResidentJournal): the
// live journal is authoritative and has no repair or dirty key pending. The
// write kept the catalog collections current in the same transaction as the
// canonical rows (bounded_catalog_collections.go).
//
// Every other reader of an admitted workspace (a stale read's snapshot
// recovery through the validated logical root or readResidentWorkspacePolicy,
// a journaled peer apply, a single-workspace reload) also checks that every
// field holding canonical rows has a complete catalog collection
// (validateResidentCollections). Both are indexed checks. Running the audit
// there made each stale-generation read a scan of the whole workspace (#331).
//
// The marker keys are unexported and only the admission and write
// publication entry points set them, so no request context can carry them.
type metadataBackfillAuditKey struct{}

func withMetadataBackfillAudit(ctx context.Context) context.Context {
	return context.WithValue(ctx, metadataBackfillAuditKey{}, true)
}

func metadataBackfillAuditing(ctx context.Context) bool {
	audit, _ := ctx.Value(metadataBackfillAuditKey{}).(bool)
	return audit
}

type metadataWritePublicationKey struct{}

func withMetadataWritePublication(ctx context.Context) context.Context {
	return context.WithValue(ctx, metadataWritePublicationKey{}, true)
}

func metadataWritePublishing(ctx context.Context) bool {
	publishing, _ := ctx.Value(metadataWritePublicationKey{}).(bool)
	return publishing
}

// validateResidentCoverage runs the full admission audit on an admission
// path, the journal check on a write's own publication, and the journal and
// collection checks everywhere else.
func (s *SQLiteStore) validateResidentCoverage(ctx context.Context, tx *sqlTx, workspace string) error {
	if metadataBackfillAuditing(ctx) {
		return s.validateResidentBackfill(ctx, tx, workspace)
	}
	if err := s.validateResidentJournal(ctx, tx, workspace); err != nil {
		return err
	}
	if metadataWritePublishing(ctx) {
		return nil
	}
	return validateResidentCollections(ctx, tx, workspace)
}

// validateResidentCollections rejects a workspace with canonical rows in a
// field whose catalog collection is missing or not yet complete. It reads
// the distinct fields from the (workspace_key,field,...) order index and
// looks each collection up by primary key. It reads index entries only:
// on MySQL the clustered primary key holds the record bodies, and scanning
// it took 2.2 s for 26k 4 KiB records against 6-21 ms on the order index.
func validateResidentCollections(ctx context.Context, tx *sqlTx, workspace string) error {
	records := "workspace_metadata_records"
	if tx.dialect == "mysql" {
		records += " IGNORE INDEX (PRIMARY)"
	}
	var incomplete int
	if err := tx.QueryRowContext(ctx, `SELECT CASE WHEN EXISTS(SELECT 1 FROM (SELECT DISTINCT field FROM `+records+` WHERE workspace_key=?) f
		WHERE NOT EXISTS(SELECT 1 FROM metadata_catalog_collections p WHERE p.workspace_key=? AND p.field=f.field AND p.phase=2)) THEN 1 ELSE 0 END`,
		workspace, workspace).Scan(&incomplete); err != nil {
		return err
	}
	if incomplete != 0 {
		return fmt.Errorf("%w: catalog collection is incomplete for %q", ErrBoundedMetadataCoverage, workspace)
	}
	return nil
}
