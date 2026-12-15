package store

import (
	"errors"
	"strings"
	"sync/atomic"
	"testing"
)

// residentBackfillAuditProbe is a fragment only validateResidentBackfill's
// canonical/catalog audit statement contains.
const residentBackfillAuditProbe = "NOT EXISTS(SELECT 1 FROM metadata_catalog c WHERE"

// The canonical/catalog audit runs only when a workspace is admitted (#331):
// a request's snapshot recovery and a journaled peer apply run the journal
// checks alone.
func TestScaleResidentBackfillAuditAdmissionOnly(t *testing.T) {
	f := journalScaleDatabase(t)
	workspace := f.data.Workspace.URLKey
	var audits atomic.Int64
	var audited atomic.Bool
	observed := WithSQLStatementArgsObserverForTesting(t.Context(), func(query string, args []any) {
		if strings.Contains(query, residentBackfillAuditProbe) {
			audits.Add(1)
			for _, arg := range args {
				if arg == workspace {
					audited.Store(true)
				}
			}
		}
	})

	t.Run("request recovery", func(t *testing.T) {
		audits.Store(0)
		f.metadataResidency.mu.Lock()
		installed := f.metadataResidency.logical[workspace]
		f.metadataResidency.mu.Unlock()
		installed.behind.Store(true)
		read, err := f.BeginSnapshotRead(observed, workspace, "", true)
		if err != nil {
			t.Fatal(err)
		}
		recovered := read.owner.source != installed
		read.Close()
		if !recovered {
			t.Fatal("the read did not recover its snapshot")
		}
		if n := audits.Load(); n != 0 {
			t.Fatalf("snapshot recovery ran the admission audit %d times", n)
		}
	})

	t.Run("peer apply policy read", func(t *testing.T) {
		audits.Store(0)
		tx, err := f.db.BeginTx(observed, metadataReadOptions(f.dialect))
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if _, _, _, err := f.readResidentWorkspace(observed, tx, workspace); err != nil {
			t.Fatal(err)
		}
		if n := audits.Load(); n != 0 {
			t.Fatalf("resident policy read ran the admission audit %d times", n)
		}
	})

	t.Run("admission", func(t *testing.T) {
		audits.Store(0)
		audited.Store(false)
		if err := f.ReloadAllWorkspaces(observed); err != nil {
			t.Fatal(err)
		}
		if audits.Load() == 0 || !audited.Load() {
			t.Fatal("ReloadAllWorkspaces admitted the workspace without the audit")
		}
	})

	t.Run("marker", func(t *testing.T) {
		if metadataBackfillAuditing(t.Context()) || !metadataBackfillAuditing(withMetadataBackfillAudit(t.Context())) {
			t.Fatal("audit marker")
		}
		if metadataWritePublishing(t.Context()) || !metadataWritePublishing(withMetadataWritePublication(t.Context())) {
			t.Fatal("write publication marker")
		}
	})

	// A write's own publication checks the journal alone; every other
	// recovery also refuses an incomplete catalog collection.
	t.Run("write publication skips the collection check", func(t *testing.T) {
		tx, err := f.db.BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if _, err := tx.Tx.ExecContext(t.Context(), rewriteSQL(`UPDATE metadata_catalog_collections SET phase=1 WHERE workspace_key=?`, f.dialect), textArgs(f.dialect, []any{workspace})...); err != nil {
			t.Fatal(err)
		}
		if err := f.validateResidentCoverage(t.Context(), tx, workspace); !errors.Is(err, ErrBoundedMetadataCoverage) {
			t.Fatalf("read recovery accepted an incomplete collection: %v", err)
		}
		if err := f.validateResidentCoverage(withMetadataWritePublication(t.Context()), tx, workspace); err != nil {
			t.Fatal("write publication refused:", err)
		}
	})

	// The audit itself still refuses each kind of gap.
	gap := func(t *testing.T, statement string, args ...any) {
		t.Helper()
		tx, err := f.db.BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if err := f.validateResidentBackfill(t.Context(), tx, workspace); err != nil {
			t.Fatal("complete workspace refused:", err)
		}
		if _, err := tx.Tx.ExecContext(t.Context(), rewriteSQL(statement, f.dialect), textArgs(f.dialect, args)...); err != nil {
			t.Fatal(err)
		}
		if err := f.validateResidentBackfill(t.Context(), tx, workspace); !errors.Is(err, ErrBoundedMetadataCoverage) {
			t.Fatalf("gap accepted: %v", err)
		}
	}
	var field, key string
	if err := f.db.QueryRowContext(t.Context(), `SELECT field,record_key FROM workspace_metadata_records WHERE workspace_key=? ORDER BY field,record_key LIMIT 1`, workspace).Scan(&field, &key); err != nil {
		t.Fatal(err)
	}
	t.Run("orphan catalog row", func(t *testing.T) {
		gap(t, `INSERT INTO metadata_catalog(workspace_key,field,record_key,collection_order,version,body_bytes,summary,omitted,created_at,updated_at,archived)
			SELECT workspace_key,field,?,collection_order,version,body_bytes,summary,omitted,created_at,updated_at,archived FROM metadata_catalog WHERE workspace_key=? AND field=? AND record_key=?`,
			key+"-orphan", workspace, field, key)
	})
	t.Run("uncatalogued record", func(t *testing.T) {
		gap(t, `DELETE FROM metadata_catalog WHERE workspace_key=? AND field=? AND record_key=?`, workspace, field, key)
	})
	t.Run("deleted version", func(t *testing.T) {
		gap(t, `UPDATE record_versions SET deleted=1 WHERE workspace_key=? AND field=? AND record_key=?`, workspace, field, key)
	})
	t.Run("incomplete collection", func(t *testing.T) {
		gap(t, `UPDATE metadata_catalog_collections SET phase=1 WHERE workspace_key=? AND field=?`, workspace, field)
	})
}
