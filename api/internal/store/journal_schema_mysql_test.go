package store

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

const mysqlRootUpdateTrigger = "flow_rj_workspace_states_update"

func installPre47MySQLJournalTrigger(t *testing.T, previous *SQLiteStore) {
	t.Helper()
	ctx := t.Context()
	if _, err := previous.db.ExecContext(ctx, `DELETE FROM schema_migrations WHERE version=?`, mysqlJournalInlinePolicyVersion); err != nil {
		t.Fatal(err)
	}
	for _, spec := range recordJournalTriggerSpecs("mysql") {
		if spec.name != mysqlRootUpdateTrigger {
			continue
		}
		oldBody := strings.NewReplacer(
			"CONCAT('$.',p.entry_key)", "CONCAT('$.',JSON_QUOTE(p.entry_key))",
			"JSON_OBJECTAGG(JSON_UNQUOTE(p.entry_key),", "JSON_OBJECTAGG(p.entry_key,",
			"COLUMNS(entry_key JSON PATH", "COLUMNS(entry_key VARCHAR(2304) PATH",
		).Replace(spec.body)
		if oldBody == spec.body {
			t.Fatal("fixture did not restore the pre-47 inline policy")
		}
		spec.body = oldBody
		if _, err := previous.db.ExecContext(ctx, `DROP TRIGGER `+spec.name); err != nil {
			t.Fatal(err)
		}
		if err := previous.installRecordJournalTrigger(ctx, spec); err != nil {
			t.Fatal(err)
		}
		return
	}
	t.Fatal("missing MySQL root update trigger")
}

func testMySQLTriggerUpgradePreservesCoverage(t *testing.T) {
	const journalStartupBudget = 5 * time.Second
	type stageSample struct {
		elapsed    time.Duration
		statements int
	}
	var small map[string]stageSample
	for _, size := range []int{1_000, 10_000} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			ctx := t.Context()
			config := newCaptureSchema(t, false).privileged
			config.RecordJournalCapture = RecordJournalCaptureTriggers
			previous := openCaptureStore(t, config, RecordJournalCaptureTriggers)
			defer previous.Close()
			ws := createCaptureWorkspace(t, previous)
			// Populate the canonical table through the triggers a legacy writer uses.
			if _, err := previous.db.DB.ExecContext(ctx, `INSERT INTO workspace_metadata_records(workspace_key,field,record_key,collection_order,data)
				SELECT ?,'documents',CONCAT('upgrade-doc-',n),n,JSON_OBJECT('id',CONCAT('upgrade-doc-',n),'title','Upgrade fixture')
				FROM JSON_TABLE(?, '$[*]' COLUMNS(n FOR ORDINALITY)) AS fixture`, ws.key, "[0"+strings.Repeat(",0", size-1)+"]"); err != nil {
				t.Fatal(err)
			}
			if report, err := previous.PrepareBoundedMetadata(ctx); err != nil || !report.Ready {
				t.Fatalf("prepare pre-47 fixture: %+v, %v", report, err)
			}
			readCheckpoint := func(repo *SQLiteStore) (generation, revision string) {
				t.Helper()
				if err := repo.db.QueryRowContext(ctx, `SELECT m.generation,c.revision FROM record_journal_mode m CROSS JOIN metadata_catalog_collections c
					WHERE m.id=1 AND m.enabled=1 AND c.workspace_key=? AND c.field='documents' AND c.phase=2`, ws.key).Scan(&generation, &revision); err != nil {
					t.Fatal(err)
				}
				return generation, revision
			}
			generation, revision := readCheckpoint(previous)
			installPre47MySQLJournalTrigger(t, previous)
			if err := previous.Close(); err != nil {
				t.Fatal(err)
			}
			var coverageWrites, catalogWrites, triggerChanges, statements int
			openCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
			defer cancel()
			observed := WithSQLStatementObserver(openCtx, func(query string) {
				statements++
				switch {
				case strings.HasPrefix(query, "INSERT INTO record_journal_coverage("),
					strings.HasPrefix(query, "UPDATE record_journal_coverage "),
					strings.HasPrefix(query, "DELETE FROM record_journal_coverage "):
					coverageWrites++
				case strings.HasPrefix(query, "INSERT INTO metadata_catalog_collections("),
					strings.HasPrefix(query, "UPDATE metadata_catalog_collections "),
					strings.HasPrefix(query, "DELETE FROM metadata_catalog_collections "):
					catalogWrites++
				case strings.HasPrefix(query, "CREATE TRIGGER flow_rj_"),
					strings.HasPrefix(query, "DROP TRIGGER flow_rj_"),
					strings.HasPrefix(query, "DROP TRIGGER IF EXISTS flow_rj_"):
					triggerChanges++
				}
			})
			stages := map[string]stageSample{}
			observed = context.WithValue(observed, journalStartupStageObserverKey{}, func(name string) func() {
				started, before := time.Now(), statements
				return func() {
					stages[name] = stageSample{time.Since(started), statements - before}
				}
			})
			upgraded, err := OpenDatabaseContext(observed, config)
			t.Logf("documents=%d coverage writes=%d catalog checkpoint writes=%d trigger DDL=%d", size, coverageWrites, catalogWrites, triggerChanges)
			if err != nil {
				t.Fatal(err)
			}
			defer upgraded.Close()
			if !upgraded.RecordJournalReady() || !upgraded.BoundedMetadataEnabled() {
				t.Fatal("upgrade did not admit bounded metadata")
			}
			if coverageWrites != 0 || catalogWrites != 0 {
				t.Errorf("trigger-body upgrade rewrote coverage or walked the catalog")
			}
			if triggerChanges != 4 {
				t.Errorf("trigger upgrade ran %d DDL statements, want four to swap one changed trigger", triggerChanges)
			}
			if gotGeneration, gotRevision := readCheckpoint(upgraded); gotGeneration != generation || gotRevision != revision {
				t.Error("trigger-body upgrade changed the journal generation or catalog revision")
			}
			// Statement counts detect a growing journal walk independently of
			// runner load. The time budget covers just these two stages.
			var elapsed time.Duration
			for _, name := range []string{"ensureRecordJournal", "prepareStartupMetadata"} {
				sample, ok := stages[name]
				if !ok {
					t.Fatalf("startup did not run %s", name)
				}
				t.Logf("%s=%s statements=%d", name, sample.elapsed.Round(time.Millisecond), sample.statements)
				elapsed += sample.elapsed
				if baseline, ok := small[name]; ok && sample.statements != baseline.statements {
					t.Errorf("%s ran %d statements, want %d as on the 1,000-document fixture", name, sample.statements, baseline.statements)
				}
			}
			if elapsed > journalStartupBudget {
				t.Errorf("journal startup stages took %s, want at most %s", elapsed, journalStartupBudget)
			}
			if small == nil {
				small = stages
			}
		})
	}
}

func testMySQLTriggerUpgradeResumesCapture(t *testing.T) {
	schema := newCaptureSchema(t, false)
	ctx := t.Context()
	previous := openCaptureStore(t, schema.privileged, RecordJournalCaptureTriggers)
	defer previous.Close()
	ws := createCaptureWorkspace(t, previous)
	writer, err := previous.db.DB.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	triggerCount := schema.triggers(t)
	installPre47MySQLJournalTrigger(t, previous)
	if _, err := previous.db.ExecContext(ctx, `INSERT INTO record_journal_coverage(workspace_key,phase,last_field,last_key,seed_cursor)
		VALUES(?,?,'documents','cursor-key','saved-page')`, ws.key, journalActivationSeed); err != nil {
		t.Fatal(err)
	}
	checkCoverage := func() {
		t.Helper()
		var enabled, phase int
		var field, key, cursor string
		if err := previous.db.QueryRowContext(ctx, `SELECT m.enabled,c.phase,c.last_field,c.last_key,COALESCE(c.seed_cursor,'')
			FROM record_journal_mode m CROSS JOIN record_journal_coverage c WHERE m.id=1 AND c.workspace_key=?`, ws.key).Scan(&enabled, &phase, &field, &key, &cursor); err != nil {
			t.Fatal(err)
		}
		if enabled != 1 || phase != journalActivationSeed || field != "documents" || key != "cursor-key" || cursor != "saved-page" {
			t.Fatalf("migration disturbed coverage: enabled=%d phase=%d position=%s/%s cursor=%q", enabled, phase, field, key, cursor)
		}
	}
	readVersion := func() int64 {
		t.Helper()
		var version int64
		if err := previous.db.QueryRowContext(ctx, `SELECT version FROM record_versions WHERE workspace_key=? AND field='@core' AND record_key='root'`, ws.key).Scan(&version); err != nil {
			t.Fatal(err)
		}
		return version
	}
	write := func(value string, delta int64) {
		t.Helper()
		before := readVersion()
		// This is a separate, untracked SQL writer while startup is paused at DDL.
		if _, err := writer.ExecContext(ctx, `UPDATE workspace_states SET data=JSON_SET(CONVERT(data USING utf8mb4),'$.triggerUpgradeProbe',?) WHERE workspace_key=?`, value, ws.key); err != nil {
			t.Fatal(err)
		}
		var dirty int
		if err := previous.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM record_journal_dirty WHERE tx_id='' AND workspace_key=? AND field='@core' AND record_key='root'`, ws.key).Scan(&dirty); err != nil {
			t.Fatal(err)
		}
		if after := readVersion(); after-before != delta || dirty != 1 {
			t.Fatalf("%s write: version %d -> %d (want +%d), dirty keys=%d", value, before, after, delta, dirty)
		}
	}
	interrupted, cancel := context.WithCancel(ctx)
	defer cancel()
	overlap, gap := false, false
	err = previous.ensureRecordJournal(WithSQLStatementObserver(interrupted, func(query string) {
		switch {
		case query == "DROP TRIGGER "+mysqlRootUpdateTrigger:
			overlap = true
			write("both triggers installed", 2)
		case strings.HasPrefix(query, "CREATE TRIGGER "+mysqlRootUpdateTrigger+" "):
			gap = true
			write("temporary trigger only", 1)
			cancel()
		}
	}))
	if !errors.Is(err, context.Canceled) || !overlap || !gap {
		t.Fatalf("interrupt replacement after drop: overlap=%t, temporary-only=%t, err=%v", overlap, gap, err)
	}
	if applied, err := previous.migrationApplied(ctx, mysqlJournalInlinePolicyVersion); err != nil || applied {
		t.Fatalf("interrupted migration marked complete: applied=%t, err=%v", applied, err)
	}
	checkCoverage()
	write("after interruption", 1)
	if err := previous.ensureRecordJournal(ctx); err != nil {
		t.Fatal(err)
	}
	checkCoverage()
	if count := schema.triggers(t); count != triggerCount {
		t.Fatalf("resumed migration left %d triggers, want %d", count, triggerCount)
	}
	write("after resume", 1)
	if applied, err := previous.migrationApplied(ctx, mysqlJournalInlinePolicyVersion); err != nil || !applied {
		t.Fatalf("resumed migration: applied=%t, err=%v", applied, err)
	}
	if err := previous.ensureRecordJournal(WithSQLStatementObserver(ctx, func(query string) {
		if strings.HasPrefix(query, "CREATE TRIGGER ") || strings.HasPrefix(query, "DROP TRIGGER ") {
			t.Error("a second startup still changed triggers")
		}
	})); err != nil {
		t.Fatal(err)
	}
}

func TestMySQLJournalTriggerMigrationGuard(t *testing.T) {
	hash := sha256.New()
	for _, spec := range recordJournalTriggerSpecs("mysql") {
		fmt.Fprintln(hash, spec.name, spec.table, spec.event, recordJournalTriggerTiming(spec), mysqlRecordJournalTriggerBody(spec))
	}
	latest := recordJournalTriggerMigrations[len(recordJournalTriggerMigrations)-1].version
	const reviewed = "53:6a08378f4caa8c005bbcf5b96d7d26f4a292500c4864b485760d8105e8878b24"
	if got := fmt.Sprintf("%d:%x", latest, hash.Sum(nil)); got != reviewed {
		t.Fatalf("MySQL trigger definitions changed: %s. Register a trigger-body migration and update the reviewed digest.", got)
	}
}

func TestMySQLAccountLockOrderUpgrade(t *testing.T) {
	config := newCaptureSchema(t, false).privileged
	previous := openCaptureStore(t, config, RecordJournalCaptureTriggers)
	defer previous.Close()
	ctx := t.Context()
	const name = "flow_rj_auth_users_update"
	const order = " ORDER BY CAST(workspace_id AS BINARY)"
	if _, err := previous.db.ExecContext(ctx, "DELETE FROM schema_migrations WHERE version=?", mysqlAccountEpochOrderVersion); err != nil {
		t.Fatal(err)
	}
	for _, spec := range recordJournalTriggerSpecs("mysql") {
		if spec.name == name {
			if !strings.Contains(spec.body, order) {
				t.Fatal("missing workspace order")
			}
			spec.body = strings.Replace(spec.body, order, "", 1)
			if err := previous.ensureMySQLRecordJournalTrigger(ctx, spec, true); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := previous.Close(); err != nil {
		t.Fatal(err)
	}
	upgraded := openCaptureStore(t, config, RecordJournalCaptureTriggers)
	defer upgraded.Close()
	var body string
	if err := upgraded.db.QueryRowContext(ctx, "SELECT action_statement FROM information_schema.triggers WHERE trigger_schema=DATABASE() AND trigger_name=?", name).Scan(&body); err != nil {
		t.Fatal(err)
	}
	if applied, err := upgraded.migrationApplied(ctx, mysqlAccountEpochOrderVersion); err != nil || !applied || !strings.Contains(body, order) {
		t.Fatalf("ordered account trigger after upgrade: applied=%t err=%v", applied, err)
	}
}
