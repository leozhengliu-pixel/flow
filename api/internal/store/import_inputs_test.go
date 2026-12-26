package store

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

func inputRows(t *testing.T, repo *SQLiteStore, workspace string) map[string][32]byte {
	t.Helper()
	rows, err := repo.db.QueryContext(t.Context(), `SELECT kind,id,data FROM workspace_content_records WHERE workspace_key=? AND kind IN ('import_input','migration_input')`, workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	result := map[string][32]byte{}
	for rows.Next() {
		var kind, id string
		var raw []byte
		if err := rows.Scan(&kind, &id, &raw); err != nil {
			t.Fatal(err)
		}
		result[kind+"/"+id] = sha256.Sum256(raw)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return result
}

func TestScopedImportInputMembership(t *testing.T) {
	for _, name := range []string{"unrelated-setting", "read-only-import", "import-point", "complete-import", "delete-migration", "import-field", "migration-field"} {
		t.Run(name, func(t *testing.T) {
			f := journalScaleDatabase(t)
			workspace := f.data.Workspace.URLKey
			prefix := idgen.New("sw51_")
			first, second := prefix+"first", prefix+"second"
			now := time.Date(2026, 11, 13, 1, 2, 3, 0, time.UTC)
			var results []map[string][32]byte
			for _, bounded := range []bool{false, true} {
				if err := f.ReloadWorkspace(t.Context(), workspace); err != nil {
					t.Fatal(err)
				}
				body := "unrelated body"
				if name == "unrelated-setting" {
					body = strings.Repeat("x", 2<<20)
				}
				seed := WithColdWork(t.Context(), "import input fixture")
				err := f.MutateWorkspace(WithMetadataFields(seed, "importJobs", "migrationJobs"), workspace, "application_policy.updated", "", nil, func(data *domain.Bootstrap) error {
					data.ImportJobs = []domain.ImportJob{
						{ID: first, Status: "pending", Rows: []map[string]string{{"title": "first"}}, CreatedAt: now},
						{ID: second, Status: "pending", Rows: []map[string]string{{"title": body}}, CreatedAt: now},
					}
					data.MigrationJobs = []domain.MigrationJob{
						{ID: first, Status: "pending", Bundle: json.RawMessage(`{"input":"first"}`), CreatedAt: now},
						{ID: second, Status: "pending", Bundle: json.RawMessage(`{"input":"second"}`), CreatedAt: now},
					}
					return nil
				})
				if err != nil {
					t.Fatal(err)
				}
				before := inputRows(t, f.SQLiteStore, workspace)
				if len(before) != 4 {
					t.Fatal("real upload inputs were not seeded", len(before))
				}
				source := f.SQLiteStore
				if bounded {
					source, err = f.BoundedMetadataViewForWorkspacesForTesting(t.Context(), workspace)
					if err != nil {
						t.Fatal(err)
					}
				}
				scope := MetadataRecordScope{Write: []RecordKey{{Kind: "settings", ID: "sw51"}}}
				switch name {
				case "read-only-import":
					scope.Read = []RecordKey{{Kind: "importJobs", ID: first}}
				case "import-point", "complete-import":
					scope = MetadataRecordScope{Write: []RecordKey{{Kind: "importJobs", ID: first}}}
				case "delete-migration":
					scope = MetadataRecordScope{Write: []RecordKey{{Kind: "migrationJobs", ID: first}}}
				case "import-field":
					scope = MetadataRecordScope{Fields: []string{"importJobs"}}
				case "migration-field":
					scope = MetadataRecordScope{Fields: []string{"migrationJobs"}}
				}
				ctx := WithMetadataFields(t.Context(), metadataRecordFields(scope)...)
				err = source.MutateWorkspaceScoped(ctx, workspace, "application_policy.updated", "", nil, scope, func(data *domain.Bootstrap) error {
					switch name {
					case "unrelated-setting", "read-only-import":
						data.Settings["sw51"] = "after"
					case "import-point":
						data.ImportJobs[0].Status = "cancelled"
					case "complete-import":
						data.ImportJobs[0].Status = "completed"
					case "delete-migration":
						data.MigrationJobs = slices.DeleteFunc(data.MigrationJobs, func(job domain.MigrationJob) bool { return job.ID == first })
					case "import-field":
						data.ImportJobs = slices.DeleteFunc(data.ImportJobs, func(job domain.ImportJob) bool { return job.ID == first })
					case "migration-field":
						data.MigrationJobs = []domain.MigrationJob{}
					}
					return nil
				})
				if err != nil {
					t.Fatal("input mutation", bounded, err)
				}
				after := inputRows(t, f.SQLiteStore, workspace)
				expected := map[string][32]byte{}
				for key, value := range before {
					expected[key] = value
				}
				switch name {
				case "complete-import", "import-field":
					delete(expected, "import_input/"+first)
				case "delete-migration":
					delete(expected, "migration_input/"+first)
				case "migration-field":
					delete(expected, "migration_input/"+first)
					delete(expected, "migration_input/"+second)
				}
				if !reflect.DeepEqual(after, expected) {
					t.Fatalf("input membership/body changed outside declared writes: bounded=%v before=%v after=%v expected=%v", bounded, before, after, expected)
				}
				if bounded {
					if source.WorkspaceMetadataDecodes() != 0 || source.metadataResidency.work.used != 0 {
						t.Fatal("bounded input maintenance hydrated full state or leaked work")
					}
					source.releaseMetadataLogicalSources()
				}
				results = append(results, after)
			}
			if !reflect.DeepEqual(results[0], results[1]) {
				t.Fatal("old versus bounded input effects differ")
			}
		})
	}
}

func TestImportRecoveryIdleReads(t *testing.T) {
	f := journalScaleDatabase(t)
	key := f.data.Workspace.URLKey
	ctx := WithColdWork(t.Context(), "delivery-scheduler")
	cutoff := time.Now().UTC().Add(-30 * time.Minute)
	check := func(jobs int) {
		t.Helper()
		var headers, inputs, metadataBytes, inputBytes int64
		if err := f.db.QueryRowContext(ctx, "SELECT COUNT(*),COALESCE(SUM(LENGTH(data)),0) FROM workspace_metadata_records WHERE workspace_key=? AND field='importJobs'", key).Scan(&headers, &metadataBytes); err != nil {
			t.Fatal(err)
		}
		if err := f.db.QueryRowContext(ctx, "SELECT COUNT(*),COALESCE(SUM(LENGTH(data)),0) FROM workspace_content_records WHERE workspace_key=? AND kind='import_input'", key).Scan(&inputs, &inputBytes); err != nil {
			t.Fatal(err)
		}
		if headers != int64(jobs) || inputs != headers || inputBytes < inputs*5_000_000 || metadataBytes >= 5_000_000 {
			t.Fatalf("unexpected fixture: headers=%d bytes=%d inputs=%d bytes=%d", headers, metadataBytes, inputs, inputBytes)
		}

		var query string
		var issued time.Time
		statements := 0
		observed := WithSQLStatementObserver(ctx, func(q string) {
			query = q
			statements++
			issued = time.Now()
		})
		pool := f.db.queryPool(ctx, "SELECT 1")
		wait := pool.Stats().WaitDuration
		start := time.Now()
		next, err := f.FailInterruptedImport(observed, key, cutoff, nil)
		end := time.Now()
		wait = pool.Stats().WaitDuration - wait
		if err != nil {
			t.Fatal(err)
		}
		if next != nil || statements != 1 || !strings.Contains(query, "workspace_metadata_records") || strings.Contains(query, "workspace_content_records") {
			t.Fatalf("recovery executed %d statements, last %q", statements, query)
		}
		t.Logf("failed=%d stored metadata=%d B stored inputs=%d B statements=%d pre-query=%v metadata query through return=%v pool wait (included)=%v total=%v",
			jobs, metadataBytes, inputBytes, statements, issued.Sub(start), end.Sub(issued), wait, end.Sub(start))
	}
	check(0)
	rows := make([]map[string]string, 5000)
	title := strings.Repeat("x", 1000)
	for i := range rows {
		rows[i] = map[string]string{"title": title}
	}
	for range 10 {
		if err := f.MutateWorkspace(WithMetadataFields(ctx, "importJobs"), key, "test.imports", "", nil, func(data *domain.Bootstrap) error {
			data.ImportJobs = append(data.ImportJobs, domain.ImportJob{
				ID: idgen.New("import_"), UserID: f.data.Viewer.ID, Status: "failed",
				Rows: rows, RowsTotal: len(rows), CreatedAt: cutoff, UpdatedAt: cutoff,
			})
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	check(10)
}

func TestImportRecoveryCursor(t *testing.T) {
	f := journalScaleDatabase(t)
	key := f.data.Workspace.URLKey
	ctx := WithColdWork(t.Context(), "delivery-scheduler")
	now := time.Now().UTC()
	if err := f.MutateWorkspace(WithMetadataFields(ctx, "importJobs"), key, "test.imports", "", nil, func(data *domain.Bootstrap) error {
		for range 65 {
			data.ImportJobs = append(data.ImportJobs, domain.ImportJob{
				ID: idgen.New("import_"), UserID: f.data.Viewer.ID, Status: "failed", CreatedAt: now, UpdatedAt: now,
			})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	next, err := f.FailInterruptedImport(ctx, key, now, nil)
	if err != nil || next == nil {
		t.Fatal("expected another import page", err)
	}
	if end, err := f.FailInterruptedImport(ctx, key, now, next); err != nil || end != nil {
		t.Fatal("expected end of import history", err)
	}
	if _, err := f.ScheduleWorkspaceDeletion(ctx, key); err != nil {
		t.Fatal(err)
	}
	if next, err := f.FailInterruptedImport(ctx, key, now, nil); err != nil || next != nil {
		t.Fatal("scanned imports pending workspace deletion", err)
	}
	if _, err := f.CancelWorkspaceDeletion(ctx, key); err != nil {
		t.Fatal(err)
	}
}

func TestImportRecoveryBackoff(t *testing.T) {
	f := journalScaleDatabase(t)
	key := f.data.Workspace.URLKey
	ctx := WithColdWork(t.Context(), "delivery-scheduler")
	now := time.Now().UTC()
	if err := f.MutateWorkspace(WithMetadataFields(ctx, "importJobs"), key, "test.imports", "", nil, func(data *domain.Bootstrap) error {
		data.ImportJobs = []domain.ImportJob{{ID: "old", UserID: f.data.Viewer.ID, Status: "running", CreatedAt: now, UpdatedAt: now}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	injected := errors.New("import commit failed")
	fault := injected
	f.SetWriteCommitForTesting(t, true, func() error { return fault }, nil, false)
	var cursor *ImportRecoveryCursor
	for minute := range 14 {
		next, err := f.FailInterruptedImport(ctx, key, now.Add(time.Duration(minute)*time.Minute), cursor)
		want := minute == 0 || minute == 2 || minute == 6
		if errors.Is(err, injected) != want || !want && err != nil {
			t.Fatalf("minute %d: want failed attempt=%t, got %v", minute, want, err)
		}
		cursor = next
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	due := now.Add(14 * time.Minute)
	if next, err := f.FailInterruptedImport(canceled, key, due, cursor); !errors.Is(err, context.Canceled) || next != cursor {
		t.Fatalf("failed page read changed the retry cursor: %v", err)
	}
	fault = nil
	if next, err := f.FailInterruptedImport(ctx, key, due, cursor); err != nil || next != nil {
		t.Fatalf("expected recovery to finish after the eight-minute pause, got %+v, %v", next, err)
	}
}
