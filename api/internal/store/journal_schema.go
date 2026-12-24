package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"flow/api/internal/idgen"
)

const recordJournalIdentitySchemaVersion = 29
const recordJournalSchemaVersion = 33
const sqliteJournalContentKeysVersion = 34
const sqliteRecordJournalPolicyEpochVersion = 35

// Version 43 could mark either the policy or the webhook migration.
const recordJournalScopedPolicyVersion = 45
const recordJournalSeedCursorVersion = 46
const mysqlJournalInlinePolicyVersion = 47
const recordJournalDocumentCreationVersion = 48
const metadataFieldCaptureVersion = 53
const sqliteRootVersionCaptureVersion = 58

var ErrRecordJournalTriggerPermission = errors.New("record journal trigger permission denied; grant TRIGGER or configure server.database.recordJournalCapture as auto or application")

type recordJournalTriggerMigration struct {
	version   int
	name      string
	mysqlOnly bool
}

// Register trigger-body changes here so MySQL can replace the definitions
// without resetting coverage or letting an older binary revert them on startup.
var recordJournalTriggerMigrations = []recordJournalTriggerMigration{
	{recordJournalScopedPolicyVersion, "scope record journal authorization epochs to policy changes", false},
	{mysqlJournalInlinePolicyVersion, "preserve full MySQL inline policy keys", true},
	{recordJournalDocumentCreationVersion, "keep authorization current on first document insert", false},
	{metadataFieldCaptureVersion, "capture metadata collection versions", false},
}

type journalStartupStageObserverKey struct{}

func observeJournalStartupStage(ctx context.Context, name string) func() {
	if observe, ok := ctx.Value(journalStartupStageObserverKey{}).(func(string) func()); ok {
		return observe(name)
	}
	return func() {}
}

// Triggers capture keys, never canonical bodies. The transaction token is
// connection-local on external databases. SQLite has one writer, so its
// token row is set with the first write and cleared before commit.
func (s *SQLiteStore) ensureRecordJournal(ctx context.Context) error {
	defer observeJournalStartupStage(ctx, "ensureRecordJournal")()
	capture := normalizeRecordJournalCapture(s.recordJournalCapture)
	if s.dialect != "mysql" {
		capture = RecordJournalCaptureTriggers
	}
	// application: this start records journal inputs in the application
	// (record_capture.go) and issues no trigger DDL. An automatic start
	// keeps triggers unless the account cannot install them, or the
	// database already switched (recorded below; switching back to triggers
	// takes an explicit setting).
	application := capture == RecordJournalCaptureApplication
	var persisted recordJournalCaptureState
	if s.dialect == "mysql" {
		if _, err := s.db.ExecContext(ctx, recordJournalCaptureSchema); err != nil {
			return fmt.Errorf("record journal capture schema: %w", err)
		}
		var err error
		if persisted, err = s.persistedRecordJournalCapture(ctx); err != nil {
			return err
		}
	}
	if capture == RecordJournalCaptureAuto {
		application = persisted.mode == RecordJournalCaptureApplication
		if !application {
			var err error
			if application, err = s.mysqlTriggerAuthorityDenied(ctx); err != nil {
				return err
			}
		}
	}
	applied, err := s.migrationApplied(ctx, recordJournalSchemaVersion)
	if err != nil {
		return err
	}
	var pendingTriggerMigrations []recordJournalTriggerMigration
	migrations := recordJournalTriggerMigrations
	if s.dialect == "sqlite" {
		migrations = append(slices.Clone(migrations), recordJournalTriggerMigration{
			version: sqliteRootVersionCaptureVersion, name: "share SQLite root parsing across collection versions",
		})
	}
	for _, migration := range migrations {
		if migration.mysqlOnly && s.dialect != "mysql" {
			continue
		}
		done, err := s.migrationApplied(ctx, migration.version)
		if err != nil {
			return err
		}
		if !done {
			pendingTriggerMigrations = append(pendingTriggerMigrations, migration)
		}
	}
	identityApplied, err := s.migrationApplied(ctx, recordJournalIdentitySchemaVersion)
	if err != nil {
		return err
	}
	key, blob := "VARCHAR(191)", "BLOB"
	if s.dialect == "mysql" {
		key, blob = "VARBINARY(191)", "LONGBLOB"
	} else if s.dialect == "postgres" {
		key, blob = `VARCHAR(191) COLLATE "C"`, "BYTEA"
	}
	recordKey := strings.Replace(key, "191", "2304", 1)
	statements := []string{
		`CREATE TABLE IF NOT EXISTS record_journal_mode(id INTEGER PRIMARY KEY,enabled INTEGER NOT NULL,capturing INTEGER NOT NULL,generation VARCHAR(64) NOT NULL)`,
		`INSERT INTO record_journal_mode(id,enabled,capturing,generation) SELECT 1,0,CASE WHEN EXISTS(SELECT 1 FROM schema_migrations WHERE version=26) THEN 1 ELSE 0 END,'' WHERE 1=1 ON CONFLICT(id) DO NOTHING`,
		`CREATE TABLE IF NOT EXISTS record_journal_coverage(workspace_key ` + key + ` PRIMARY KEY,phase INTEGER NOT NULL,last_field ` + key + ` NOT NULL,last_key ` + recordKey + ` NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS record_journal_context(id INTEGER PRIMARY KEY,tx_id VARCHAR(64) NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS record_journal_active(tx_id VARCHAR(64) PRIMARY KEY)`,
		`CREATE TABLE IF NOT EXISTS record_versions(workspace_key ` + key + ` NOT NULL,field ` + key + ` NOT NULL,record_key ` + recordKey + ` NOT NULL,version BIGINT NOT NULL,deleted INTEGER NOT NULL,PRIMARY KEY(workspace_key,field,record_key))`,
		metadataFieldVersionSchema(key),
		`CREATE TABLE IF NOT EXISTS record_journal_dirty(tx_id VARCHAR(64) NOT NULL,workspace_key ` + key + ` NOT NULL,field ` + key + ` NOT NULL,record_key ` + recordKey + ` NOT NULL,source VARCHAR(40) NOT NULL,PRIMARY KEY(tx_id,workspace_key,field,record_key))`,
		`CREATE TABLE IF NOT EXISTS workspace_authz_epochs(workspace_id VARCHAR(191) PRIMARY KEY,epoch BIGINT NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS workspace_record_journal_heads(workspace_id VARCHAR(191) PRIMARY KEY,head BIGINT NOT NULL,pruned BIGINT NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS record_journal(id VARCHAR(64) PRIMARY KEY,workspace_id VARCHAR(191) NOT NULL,seq BIGINT,authz_epoch VARCHAR(64) NOT NULL,payload ` + blob + ` NOT NULL,created_at VARCHAR(40) NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS record_journal_events(event_id VARCHAR(191) PRIMARY KEY,journal_id VARCHAR(64) NOT NULL,workspace_id VARCHAR(191) NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS record_journal_event_pending(tx_id VARCHAR(64) NOT NULL,event_id VARCHAR(191) PRIMARY KEY,workspace_id VARCHAR(191) NOT NULL)`,
		`INSERT INTO record_journal_context(id,tx_id) VALUES(1,'') ON CONFLICT(id) DO NOTHING`,
	}
	if s.dialect == "sqlite" {
		// These sidecars are addressed only by their declared keys. Avoid a
		// second rowid B-tree and its WAL frames for every journal insertion.
		for i, statement := range statements {
			if strings.HasPrefix(statement, "CREATE TABLE") && !strings.Contains(statement, "id INTEGER PRIMARY KEY") {
				statements[i] += " WITHOUT ROWID"
			}
		}
	}
	for _, index := range []string{
		`record_journal_workspace_idx ON record_journal(workspace_id,seq)`,
		`record_journal_events_tx_idx ON record_journal_events(journal_id)`,
		`record_journal_pending_tx_idx ON record_journal_event_pending(tx_id)`,
		`record_journal_pending_workspace_idx ON record_journal_event_pending(workspace_id)`,
		`record_journal_dirty_workspace_idx ON record_journal_dirty(workspace_key,tx_id)`,
	} {
		prefix := "CREATE INDEX IF NOT EXISTS "
		if s.dialect == "mysql" {
			prefix = "CREATE INDEX "
		}
		statements = append(statements, prefix+index)
	}
	if err := s.applyMigrationStatements(ctx, statements); err != nil {
		return fmt.Errorf("record journal schema: %w", err)
	}
	if err := s.migrateRecordJournalSeedCursor(ctx); err != nil {
		return err
	}
	if !identityApplied && s.dialect != "sqlite" {
		if err := s.widenRecordJournalKeys(ctx); err != nil {
			return err
		}
	}
	var enabled, capturing int
	var generation string
	if err := s.db.QueryRowContext(ctx, `SELECT enabled,capturing,generation FROM record_journal_mode WHERE id=1`).Scan(&enabled, &capturing, &generation); err != nil {
		return err
	}
	// triggers: an earlier start may have installed triggers. Before the
	// capture table existed, capturing meant exactly that.
	triggers := capturing != 0
	if persisted.found {
		triggers = persisted.triggers
	}
	// Activation of the older journal schema still requires repair.
	if !applied {
		if _, err := s.db.ExecContext(ctx, `UPDATE record_journal_mode SET enabled=0 WHERE id=1`); err != nil {
			return err
		}
		enabled = 0
		if !application {
			if err := s.dropRecordJournalTriggers(ctx, triggers); err != nil {
				if capture == RecordJournalCaptureTriggers && s.dialect == "mysql" && isMySQLSearchPermissionError(err) {
					return ErrRecordJournalTriggerPermission
				}
				if capture != RecordJournalCaptureAuto || !isMySQLSearchPermissionError(err) {
					return err
				}
				// Earlier triggers stay; application capture keeps them
				// tracked with the session token.
				application = true
			}
		}
	}
	// Persist intent before DDL, including a crash partway through MySQL's
	// nontransactional trigger installation. A restricted account cannot
	// mistake invisible information_schema rows for confirmed absence.
	if _, err := s.db.ExecContext(ctx, `UPDATE record_journal_mode SET capturing=1 WHERE id=1`); err != nil {
		return err
	}
	if s.dialect == "mysql" && !application {
		if err := s.persistRecordJournalCapture(ctx, RecordJournalCaptureTriggers, true); err != nil {
			return err
		}
	}
	if s.dialect == "sqlite" {
		if err := s.ensureSQLiteRecordJournalInline(ctx); err != nil {
			return err
		}
		if err := s.migrateSQLiteRecordJournalPolicyEpoch(ctx, capturing != 0 && applied); err != nil {
			return err
		}
		if len(pendingTriggerMigrations) > 0 && applied && triggers {
			if err := s.reinstallSQLiteAuthorizationTriggers(ctx); err != nil {
				return err
			}
		}
	}
	triggerSpecs := recordJournalTriggerSpecs(s.dialect)
	if application {
		triggerSpecs = nil
	}
	installTrigger := s.installRecordJournalTrigger
	if s.dialect == "mysql" && len(pendingTriggerMigrations) > 0 {
		installTrigger = func(ctx context.Context, spec recordJournalTrigger) error {
			return s.ensureMySQLRecordJournalTrigger(ctx, spec, true)
		}
	}
	for index, spec := range triggerSpecs {
		if err := installTrigger(ctx, spec); err != nil {
			denied := s.dialect == "mysql" && isMySQLSearchPermissionError(err)
			if denied {
				if index == 0 && !triggers {
					// Nothing was installed: record that no trigger fires.
					if err := s.persistRecordJournalCapture(ctx, RecordJournalCaptureTriggers, false); err != nil {
						return err
					}
				} else {
					triggers = true
				}
				if capture == RecordJournalCaptureTriggers {
					if capturing == 0 && index == 0 {
						if _, resetErr := s.db.ExecContext(ctx, `UPDATE record_journal_mode SET capturing=0 WHERE id=1`); resetErr != nil {
							return resetErr
						}
					}
					return ErrRecordJournalTriggerPermission
				}
				application = true
				break
			}
			return fmt.Errorf("record journal trigger %s: %w", spec.name, err)
		}
	}
	if s.dialect == "mysql" {
		if !application {
			triggers = true
		}
		persist := RecordJournalCaptureTriggers
		if application {
			persist = RecordJournalCaptureApplication
			slog.Info("record journal captures changes in the application", "triggers_recorded", triggers)
		}
		if err := s.persistRecordJournalCapture(ctx, persist, triggers); err != nil {
			return err
		}
		// Capture starts before activation below and before readiness.
		s.db.captureTriggers.Store(application && triggers)
		s.db.appCapture.Store(application)
	}
	if s.dialect == "sqlite" {
		if err := s.migrateSQLiteRecordJournalContentKeys(ctx); err != nil {
			return err
		}
		if err := s.ensureSQLiteRecordJournalFlush(ctx); err != nil {
			return err
		}
	}
	if enabled == 0 {
		generation = idgen.New("rjg")
		// An installation without versions can seed them without bumping
		// retained versions or reconciling tombstones from an earlier epoch.
		// Only use that walk when a separate catalog pass will build summaries.
		initialPhase := 0
		if s.db.boundedCatalog.Load() {
			initialPhase = journalActivationSeed
		}
		resetSeedCursor := ""
		if s.dialect != "sqlite" {
			resetSeedCursor = ",seed_cursor=NULL"
		}
		if _, err := s.db.ExecContext(ctx, `INSERT INTO record_journal_coverage(workspace_key,phase,last_field,last_key)
			SELECT w.workspace_key,CASE WHEN EXISTS(SELECT 1 FROM record_versions v WHERE v.workspace_key=w.workspace_key) THEN 0 ELSE ? END,'',''
			FROM workspace_states w WHERE 1=1
			ON CONFLICT(workspace_key) DO UPDATE SET phase=excluded.phase,last_field='',last_key=''`+resetSeedCursor, initialPhase); err != nil {
			return err
		}
		if _, err := s.db.ExecContext(ctx, `UPDATE metadata_catalog_collections SET last_record_key='',started=0,phase=0,omissions=0,digest='',revision=''`); err != nil {
			return err
		}
		if _, err := s.db.ExecContext(ctx, `UPDATE record_journal_mode SET enabled=1,generation=? WHERE id=1`, generation); err != nil {
			return err
		}
	}
	if !identityApplied {
		// One marker per legacy workspace prevents claiming historical
		// coverage. New/old replica writes are captured by the triggers above.
		if _, err := s.db.ExecContext(ctx, `INSERT INTO record_journal_event_pending(tx_id,event_id,workspace_id) SELECT '',MIN(id),workspace_id FROM domain_events WHERE workspace_id IS NOT NULL AND workspace_id<>'' GROUP BY workspace_id ON CONFLICT(event_id) DO NOTHING`); err != nil {
			return err
		}
	}
	if err := s.recordJournalMigration(ctx); err != nil {
		return err
	}
	// A restricted application-capture replica cannot replace lingering
	// MySQL triggers. Record completion after they have been removed.
	if !(application && triggers) {
		for _, migration := range pendingTriggerMigrations {
			if _, err := s.db.ExecContext(ctx, `INSERT INTO schema_migrations(version,name,applied_at) VALUES(?,?,?) ON CONFLICT(version) DO NOTHING`,
				migration.version, migration.name, formatStoredTime(time.Now())); err != nil {
				return err
			}
		}
	}
	s.db.journalReady.Store(true)
	return nil
}

func (s *SQLiteStore) migrateRecordJournalSeedCursor(ctx context.Context) error {
	if s.dialect == "sqlite" {
		return nil
	}
	applied, err := s.migrationApplied(ctx, recordJournalSeedCursorVersion)
	if err != nil || applied {
		return err
	}
	// MySQL can commit the ALTER before the migration marker is written.
	if _, err := s.db.ExecContext(ctx, `ALTER TABLE record_journal_coverage ADD COLUMN seed_cursor TEXT`); err != nil &&
		!strings.Contains(strings.ToLower(err.Error()), "duplicate column") && !strings.Contains(strings.ToLower(err.Error()), "already exists") {
		return fmt.Errorf("add record journal seed cursor: %w", err)
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO schema_migrations(version,name,applied_at) VALUES(?,?,?)`,
		recordJournalSeedCursorVersion, "primary key cursor for initial record journal coverage", formatStoredTime(time.Now()))
	return err
}

func (s *SQLiteStore) recordJournalMigration(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO schema_migrations(version,name,applied_at) VALUES(?,?,?) ON CONFLICT(version) DO NOTHING`, 26, "transaction record journal and authorization epochs", time.Now().UTC().Format(time.RFC3339Nano))
	if err == nil {
		_, err = s.db.ExecContext(ctx, `INSERT INTO schema_migrations(version,name,applied_at) VALUES(?,?,?) ON CONFLICT(version) DO NOTHING`, 27, "record journal activation and bounded commit maintenance", time.Now().UTC().Format(time.RFC3339Nano))
	}
	if err == nil {
		_, err = s.db.ExecContext(ctx, `INSERT INTO schema_migrations(version,name,applied_at) VALUES(?,?,?) ON CONFLICT(version) DO NOTHING`, 28, "bounded SQLite journal transaction input", time.Now().UTC().Format(time.RFC3339Nano))
	}
	if err == nil {
		_, err = s.db.ExecContext(ctx, `INSERT INTO schema_migrations(version,name,applied_at) VALUES(?,?,?) ON CONFLICT(version) DO NOTHING`, recordJournalIdentitySchemaVersion, "record journal identity comparisons across MySQL collations", time.Now().UTC().Format(time.RFC3339Nano))
	}
	if err == nil {
		_, err = s.db.ExecContext(ctx, `INSERT INTO schema_migrations(version,name,applied_at) VALUES(?,?,?) ON CONFLICT(version) DO NOTHING`, recordJournalSchemaVersion, "authorization epochs ignore pulse delivery cursors", time.Now().UTC().Format(time.RFC3339Nano))
	}
	return err
}

func (s *SQLiteStore) migrateSQLiteRecordJournalContentKeys(ctx context.Context) error {
	applied, err := s.migrationApplied(ctx, sqliteJournalContentKeysVersion)
	if err != nil || applied {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, spec := range recordJournalTriggerSpecs("sqlite") {
		if spec.table != "workspace_content_records" {
			continue
		}
		if _, err := tx.ExecContext(ctx, `DROP TRIGGER IF EXISTS `+spec.name); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, sqliteRecordJournalTriggerSQL(spec, "AFTER")); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations(version,name,applied_at) VALUES(?,?,?)`,
		sqliteJournalContentKeysVersion, "SQLite journal content keys from legacy rows", time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *SQLiteStore) migrateSQLiteRecordJournalPolicyEpoch(ctx context.Context, capturing bool) error {
	if s.dialect != "sqlite" {
		return nil
	}
	applied, err := s.migrationApplied(ctx, sqliteRecordJournalPolicyEpochVersion)
	if err != nil || applied {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `ALTER TABLE workspace_authz_epochs ADD COLUMN policy_epoch BIGINT NOT NULL DEFAULT 0`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `ALTER TABLE workspace_authz_epochs ADD COLUMN captured_epoch BIGINT NOT NULL DEFAULT 0`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE workspace_authz_epochs SET policy_epoch=epoch,captured_epoch=epoch`); err != nil {
		return err
	}
	if capturing {
		for _, spec := range recordJournalTriggerSpecs("sqlite") {
			if !strings.Contains(spec.body, "workspace_authz_epochs") {
				continue
			}
			if _, err := tx.ExecContext(ctx, `DROP TRIGGER IF EXISTS `+spec.name); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, sqliteRecordJournalTriggerSQL(spec, recordJournalTriggerTiming(spec))); err != nil {
				return err
			}
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations(version,name,applied_at) VALUES(?,?,?)`,
		sqliteRecordJournalPolicyEpochVersion, "SQLite workspace policy epochs", time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *SQLiteStore) reinstallSQLiteAuthorizationTriggers(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, spec := range recordJournalTriggerSpecs("sqlite") {
		if !strings.Contains(spec.body, "workspace_authz_epochs") {
			continue
		}
		if _, err := tx.ExecContext(ctx, `DROP TRIGGER IF EXISTS `+spec.name); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, sqliteRecordJournalTriggerSQL(spec, recordJournalTriggerTiming(spec))); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *SQLiteStore) dropRecordJournalTriggers(ctx context.Context, installed bool) error {
	for _, spec := range recordJournalTriggerSpecs(s.dialect) {
		names := []string{spec.name}
		if s.dialect == "mysql" {
			names = append(names, spec.name+mysqlJournalTriggerSwapSuffix)
		}
		for _, name := range names {
			if s.dialect == "mysql" && !installed {
				var count int
				if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM information_schema.triggers WHERE trigger_schema=DATABASE() AND trigger_name=?`, name).Scan(&count); err != nil {
					return err
				}
				if count == 0 {
					continue
				}
			}
			query := `DROP TRIGGER IF EXISTS ` + name
			if s.dialect == "postgres" {
				query += ` ON ` + spec.table
			}
			if _, err := s.db.ExecContext(ctx, query); err != nil {
				return err
			}
		}
	}
	return nil
}

type recordJournalTrigger struct {
	name, table, event, condition, body string
}

// Keep the registered tables explicit: the coverage test enumerates every
// writer of these tables, including dynamic erasure/purge/rename statements.
var recordJournalTables = map[string]bool{
	"workspace_metadata_records": true,
	"workspace_states":           true,
	"issue_records":              true,
	"issue_permission_records":   true,
	"workspace_content_records":  true,
	"workspace_memberships":      true,
	"team_memberships":           true,
	"auth_users":                 true,
	"auth_sessions":              true,
	"auth_session_security":      true,
	"application_installations":  true,
	"domain_events":              true,
}

func recordJournalTriggerSpecs(dialect string) []recordJournalTrigger {
	token := `(SELECT tx_id FROM record_journal_context WHERE id=1)`
	if dialect == "mysql" {
		token = `COALESCE(CAST(@flow_record_tx AS BINARY),'')`
	} else if dialect == "postgres" {
		token = `COALESCE(current_setting('flow.record_tx',true),'')`
	}
	upsert := func(table, columns, values, conflict, update string) string {
		q := `INSERT INTO ` + table + `(` + columns + `) VALUES(` + values + `) ON CONFLICT(` + conflict + `) DO UPDATE SET ` + update
		return rewriteSQL(q, dialect) + ";"
	}
	epoch := func(workspaceID string) string {
		if dialect == "sqlite" {
			return sqliteRecordJournalEpochSQL(workspaceID, "1", ` WHERE `+workspaceID+`<>''`)
		}
		return rewriteSQL(`INSERT INTO workspace_authz_epochs(workspace_id,epoch) SELECT `+workspaceID+`,1 WHERE `+workspaceID+`<>'' ON CONFLICT(workspace_id) DO UPDATE SET epoch=workspace_authz_epochs.epoch+1`, dialect) + ";"
	}
	dirty := func(workspace, field, id, source string) string {
		if dialect == "sqlite" {
			return recordJournalInlineDirtySQL(token, workspace, field, id, source)
		}
		return upsert("record_journal_dirty", "tx_id,workspace_key,field,record_key,source", token+","+workspace+","+field+","+id+",'"+source+"'", "tx_id,workspace_key,field,record_key", "source=excluded.source")
	}
	version := func(workspace, field, id, deleted string) string {
		return upsert("record_versions", "workspace_key,field,record_key,version,deleted", workspace+","+field+","+id+",1,"+deleted, "workspace_key,field,record_key", "version=record_versions.version+1,deleted=excluded.deleted")
	}
	workspaceID := func(workspace string) string {
		// Canonical records can precede the root on workspace creation.
		// The root trigger supplies that epoch once the ID exists.
		return `COALESCE((SELECT workspace_id FROM workspace_states WHERE workspace_key=` + workspace + `),'')`
	}
	join := func(a, b string) string {
		return recordJournalContentKeySQL(dialect, a, b)
	}
	var specs []recordJournalTrigger
	for _, table := range []string{"workspace_metadata_records", "workspace_states", "issue_records", "issue_permission_records", "workspace_content_records", "workspace_memberships", "team_memberships", "auth_users", "auth_sessions", "auth_session_security", "application_installations", "domain_events"} {
		for _, event := range []string{"INSERT", "UPDATE", "DELETE"} {
			row, deleted := "NEW", "0"
			if event == "DELETE" {
				row, deleted = "OLD", "1"
			}
			spec := recordJournalTrigger{name: "flow_rj_" + table + "_" + strings.ToLower(event), table: table, event: event}
			workspace, field, id := row+".workspace_key", "", ""
			// tail is where the second PostgreSQL trigger takes over the body.
			tail := 0
			switch table {
			case "domain_events":
				if event != "INSERT" {
					continue
				}
				spec.condition = `NEW.workspace_id IS NOT NULL AND NEW.workspace_id<>''`
				spec.body = upsert("record_journal_event_pending", "tx_id,event_id,workspace_id", token+",NEW.id,NEW.workspace_id", "event_id", "tx_id=excluded.tx_id")
				if dialect == "sqlite" {
					spec.body = recordJournalInlineEventSQL(token)
				}
			case "auth_users", "auth_sessions", "auth_session_security":
				if table == "auth_users" && event == "INSERT" {
					continue
				}
				userID := func(row string) string {
					switch table {
					case "auth_sessions":
						return row + ".user_id"
					case "auth_session_security":
						return `(SELECT user_id FROM auth_sessions WHERE token_hash=` + row + `.token_hash)`
					default:
						return row + ".id"
					}
				}
				match := `user_id=` + userID(row)
				if event == "UPDATE" {
					spec.condition = journalColumnsChanged(dialect, journalAuthorizationColumns[table]...)
					match = `user_id IN (` + userID("NEW") + `,` + userID("OLD") + `)`
				}
				// Foreign-key cascades do not fire child triggers in MySQL.
				// A BEFORE trigger captures the memberships before deletion.
				q := `INSERT INTO workspace_authz_epochs(workspace_id,epoch) SELECT DISTINCT workspace_id,1 FROM workspace_memberships WHERE ` + match + ` ON CONFLICT(workspace_id) DO UPDATE SET epoch=workspace_authz_epochs.epoch+1`
				if dialect == "postgres" {
					// Match the byte order of the application writer across workspaces.
					q = `INSERT INTO workspace_authz_epochs(workspace_id,epoch) SELECT workspace_id,1 FROM (SELECT DISTINCT workspace_id FROM workspace_memberships WHERE ` + match + `) AS affected ORDER BY workspace_id COLLATE "C" ON CONFLICT(workspace_id) DO UPDATE SET epoch=workspace_authz_epochs.epoch+1`
				}
				spec.body = rewriteSQL(q, dialect) + ";"
				if dialect == "sqlite" {
					spec.body = sqliteRecordJournalEpochSQL("workspace_id", "1", ` FROM workspace_memberships WHERE `+match+` GROUP BY workspace_id`)
				}
				q = `INSERT INTO record_journal_dirty(tx_id,workspace_key,field,record_key,source) SELECT ` + token + `,w.workspace_key,'@authz',m.user_id,'` + table + `' FROM workspace_states w JOIN workspace_memberships m ON m.workspace_id=w.workspace_id WHERE m.` + match + ` ON CONFLICT(tx_id,workspace_key,field,record_key) DO UPDATE SET source=excluded.source`
				spec.body += rewriteSQL(q, dialect) + ";"
			case "workspace_memberships", "team_memberships":
				workspace = `COALESCE((SELECT workspace_key FROM workspace_states WHERE workspace_id=` + row + `.workspace_id),'')`
				if event == "UPDATE" {
					spec.condition = journalColumnsChanged(dialect, journalAuthorizationColumns[table]...)
				}
				spec.body = epoch(row+".workspace_id") + dirty(workspace, "'@authz'", row+".user_id", table)
				if event == "UPDATE" {
					spec.body += journalEpochWhen(dialect, "OLD.workspace_id<>NEW.workspace_id", "OLD.workspace_id", epoch)
				}
			case "issue_permission_records", "application_installations":
				id = row + ".issue_id"
				if table == "application_installations" {
					id = row + ".user_id"
				}
				if event == "UPDATE" {
					spec.condition = journalColumnsChanged(dialect, journalAuthorizationColumns[table]...)
					if table == "application_installations" {
						spec.condition += ` OR ` + journalPolicyDistinct(dialect, journalPolicyJSON(dialect, "NEW.data", journalApplicationPolicyPaths...), journalPolicyJSON(dialect, "OLD.data", journalApplicationPolicyPaths...))
					}
				}
				spec.body = epoch(workspaceID(workspace)) + dirty(workspace, "'@authz'", id, table)
				if event == "UPDATE" {
					spec.body += journalEpochWhen(dialect, "OLD.workspace_key<>NEW.workspace_key", workspaceID("OLD.workspace_key"), epoch)
				}
			default:
				switch table {
				case "workspace_metadata_records":
					field, id = row+".field", row+".record_key"
				case "workspace_states":
					field, id = "'@core'", "'root'"
				case "issue_records":
					field, id = "'issues'", row+".id"
				case "workspace_content_records":
					field = recordJournalContentFieldSQL(row + ".kind")
					id = row + ".id"
					// A content ID is scoped by its parent in canonical SQL.
					id = join(row+".resource_id", id)
				}
				if event == "UPDATE" {
					spec.condition = `NEW.data<>OLD.data`
					if table == "workspace_metadata_records" {
						spec.condition += ` OR NEW.collection_order<>OLD.collection_order OR ` + journalColumnsChanged(dialect, "workspace_key", "field", "record_key")
					} else if table == "issue_records" {
						spec.condition += ` OR NEW.collection_order<>OLD.collection_order OR ` + journalColumnsChanged(dialect, journalAuthorizationColumns[table]...)
					} else if table == "workspace_content_records" {
						spec.condition += ` OR NEW.status<>OLD.status OR NEW.next_attempt_at<>OLD.next_attempt_at OR NEW.owner_id<>OLD.owner_id OR NEW.record_version<>OLD.record_version OR NEW.workspace_key<>OLD.workspace_key`
					} else if table == "workspace_states" {
						spec.condition += ` OR ` + journalColumnsChanged(dialect, "workspace_key", "workspace_id")
					}
				}
				spec.body = version(workspace, field, id, deleted) + dirty(workspace, field, id, table)
				if table == "workspace_metadata_records" {
					tail = len(spec.body)
					spec.body += metadataFieldVersionTrigger(dialect, event, row)
				} else if table == "workspace_states" && event != "DELETE" {
					tail = len(spec.body)
					spec.body += metadataRootVersionTrigger(dialect, event)
				}
				if table == "workspace_metadata_records" || table == "workspace_states" || table == "issue_records" || table == "workspace_content_records" {
					// Old/direct writers do not queue cache revisions. Without
					// this, a new epoch could be paired with stale installed policy.
					untracked := token + `=''`
					if dialect == "mysql" {
						// Session variables survive a canceled/rolled-back pooled
						// transaction. Only a transactional marker proves that
						// its token belongs to an active application writer.
						untracked += ` OR NOT EXISTS (SELECT 1 FROM record_journal_active WHERE tx_id=` + token + `)`
					}
					kind := "metadata"
					if table == "issue_records" || table == "workspace_content_records" {
						kind = "issues"
					}
					bump := rewriteSQL(`INSERT INTO workspace_cache_revisions(workspace_key,kind,shard,revision) SELECT `+workspace+`,'`+kind+`',0,1 WHERE `+untracked+` ON CONFLICT(workspace_key,kind,shard) DO UPDATE SET revision=workspace_cache_revisions.revision+1`, dialect) + ";"
					spec.body += bump
				}
				if table == "issue_records" && event == "UPDATE" {
					// Moving an issue changes team visibility or its inherited grants.
					spec.body += journalEpochWhen(dialect, journalColumnsChanged(dialect, journalAuthorizationColumns[table]...), workspaceID(workspace), epoch)
					spec.body += journalEpochWhen(dialect, "OLD.workspace_key<>NEW.workspace_key", workspaceID("OLD.workspace_key"), epoch)
				} else if table == "workspace_states" {
					if event == "UPDATE" {
						condition := journalColumnsChanged(dialect, "workspace_key", "workspace_id") + ` OR ` + journalPolicyDistinct(dialect, journalRootPolicySQL(dialect, "NEW.data"), journalRootPolicySQL(dialect, "OLD.data"))
						if dialect == "sqlite" {
							condition += ` OR ` + sqliteRecordJournalRootShapeEpochSQL()
						}
						spec.body += journalEpochWhen(dialect, condition, row+".workspace_id", epoch)
						spec.body += journalEpochWhen(dialect, "OLD.workspace_id<>NEW.workspace_id", "OLD.workspace_id", epoch)
					} else if event == "INSERT" {
						spec.body += epoch(row + ".workspace_id")
					}
					if event == "DELETE" {
						// The ID owns the epoch across a rename. Do not recreate
						// a version under the retired URL key after it was moved.
						spec.body = epoch(row+".workspace_id") + dirty(workspace, "'@authz'", "'root'", table)
					}
				} else if table == "workspace_metadata_records" {
					policy := func(row string) string {
						return journalMetadataPolicySQL(dialect, row+".field", row+".record_key", row+".data")
					}
					isPolicy := func(row string) string { return journalMetadataPolicyRowSQL(row+".field", row+".record_key") }
					condition := isPolicy(row)
					if event == "INSERT" {
						// A new document has no existing readers to revoke. A reinsert
						// or a legacy inline collection may still change authorization.
						condition += ` AND (` + field + `<>'documents' OR NOT EXISTS (SELECT 1 FROM record_versions v
							JOIN workspace_states w ON w.workspace_key=v.workspace_key WHERE v.workspace_key=` + workspace +
							` AND v.field='documents' AND v.record_key=` + id + ` AND v.version=1 AND (` + journalNoInlineDocumentsSQL(dialect, "w.data") + `)))`
					}
					if event == "UPDATE" {
						condition = `(` + journalPolicyDistinct(dialect, policy("NEW"), policy("OLD")) + `) OR ((` + isPolicy("NEW") + ` OR ` + isPolicy("OLD") + `) AND (` + journalColumnsChanged(dialect, "workspace_key", "field", "record_key") + `))`
						spec.body += journalEpochWhen(dialect, isPolicy("OLD")+` AND OLD.workspace_key<>NEW.workspace_key`, workspaceID("OLD.workspace_key"), epoch)
					}
					if dialect == "sqlite" {
						policy := row + `.field NOT IN ('apiKeys','oauthAuthorizations')`
						if event == "UPDATE" {
							policy = `(` + policy + ` OR NEW.field<>OLD.field OR NEW.workspace_key<>OLD.workspace_key)`
						}
						spec.body += sqliteRecordJournalEpochSQL(workspaceID(workspace), policy, ` WHERE `+condition)
					} else {
						spec.body += `IF ` + condition + ` THEN ` + epoch(workspaceID(workspace)) + ` END IF;`
					}
				}
			}
			if event == "DELETE" && table != "auth_users" && table != "auth_sessions" && table != "auth_session_security" && table != "workspace_states" {
				condition := `EXISTS (SELECT 1 FROM workspace_states WHERE workspace_key=` + workspace + `)`
				if table == "workspace_metadata_records" || table == "issue_records" || table == "workspace_content_records" {
					// A rename moves versions before canonical rows and writes
					// its new root last. Deletions in that interval still need
					// tombstones. A purge has already removed these versions.
					condition = `(` + condition + ` OR EXISTS (SELECT 1 FROM record_versions WHERE workspace_key=` + workspace + ` AND field=` + field + ` AND record_key=` + id + `))`
				}
				if spec.condition != "" {
					condition += " AND (" + spec.condition + ")"
				}
				spec.condition = condition
			}
			if dialect == "postgres" && tail != 0 {
				// Every start replaces the PostgreSQL trigger functions, and an
				// older replica would restore bodies without field versions. A
				// name it does not know keeps them counting beside its triggers.
				// PostgreSQL fires triggers in name order: this one runs second
				// and takes everything that follows the field versions, so the
				// epoch is still locked last. It is installed first, so that no
				// change in between misses the epoch.
				second := spec
				second.name = "flow_rjf_" + table + "_" + strings.ToLower(event)
				spec.body, second.body = spec.body[:tail], spec.body[tail:]
				specs = append(specs, second)
			}
			specs = append(specs, spec)
		}
	}
	return specs
}

func sqliteRecordJournalEpochSQL(workspaceID, policyChange, where string) string {
	return `INSERT INTO workspace_authz_epochs(workspace_id,epoch,captured_epoch,policy_epoch) SELECT ` + workspaceID + `,1,1,` + policyChange + where +
		` ON CONFLICT(workspace_id) DO UPDATE SET epoch=epoch+1,captured_epoch=epoch+1,
		 policy_epoch=CASE WHEN excluded.policy_epoch<>0 THEN epoch+1 WHEN captured_epoch<>epoch THEN epoch ELSE policy_epoch END;`
}

func journalEpochWhen(dialect, condition, workspaceID string, epoch func(string) string) string {
	if dialect == "sqlite" {
		return sqliteRecordJournalEpochSQL(workspaceID, "1", ` WHERE `+workspaceID+`<>'' AND (`+condition+`)`)
	}
	return `IF ` + condition + ` THEN ` + epoch(workspaceID) + ` END IF;`
}

func sqliteRecordJournalRootShapeEpochSQL() string {
	return `CASE
		WHEN NOT json_valid(CAST(OLD.data AS TEXT)) OR NOT json_valid(CAST(NEW.data AS TEXT)) THEN 1
		WHEN COALESCE(json_type(CAST(OLD.data AS TEXT),'$._flowCollections'),'object')<>'object' THEN 1
		WHEN COALESCE(json_type(CAST(NEW.data AS TEXT),'$._flowCollections'),'object')<>'object' THEN 1
		ELSE EXISTS (
			SELECT key,value FROM json_each(CAST(OLD.data AS TEXT),'$._flowCollections') WHERE ` + journalPolicyCollectionsSQL("key", true) + `
			EXCEPT SELECT key,value FROM json_each(CAST(NEW.data AS TEXT),'$._flowCollections') WHERE ` + journalPolicyCollectionsSQL("key", true) + `
		) OR EXISTS (
			SELECT 1 FROM (
				SELECT key,value FROM json_each(CAST(NEW.data AS TEXT),'$._flowCollections') WHERE ` + journalPolicyCollectionsSQL("key", true) + `
				EXCEPT SELECT key,value FROM json_each(CAST(OLD.data AS TEXT),'$._flowCollections') WHERE ` + journalPolicyCollectionsSQL("key", true) + `
			) AS new_shape LEFT JOIN json_each(CAST(NEW.data AS TEXT)) AS member ON member.key=new_shape.key
			WHERE new_shape.value IS NULL OR new_shape.value NOT IN ('array','map')
				OR (member.type<>'null' AND (member.type NOT IN ('object','array') OR member.value NOT IN ('{}','[]')))
				OR EXISTS (SELECT 1 FROM workspace_metadata_records
					WHERE workspace_key=NEW.workspace_key AND field=new_shape.key)
		) END`
}

func sqliteRecordJournalTriggerSQL(spec recordJournalTrigger, timing string) string {
	when := ""
	if spec.condition != "" {
		when = " WHEN " + spec.condition
	}
	return `CREATE TRIGGER IF NOT EXISTS ` + spec.name + ` ` + timing + ` ` + spec.event + ` ON ` + spec.table + when + ` BEGIN ` + spec.body + ` END`
}

func recordJournalTriggerTiming(spec recordJournalTrigger) string {
	if spec.table == "auth_users" && spec.event == "DELETE" {
		return "BEFORE"
	}
	return "AFTER"
}

const mysqlJournalTriggerSwapSuffix = "_swap"

func mysqlRecordJournalTriggerBody(spec recordJournalTrigger) string {
	body := spec.body
	if spec.condition != "" {
		body = "IF " + spec.condition + " THEN " + body + " END IF;"
	}
	return "BEGIN " + body + " END"
}

func (s *SQLiteStore) ensureMySQLRecordJournalTrigger(ctx context.Context, spec recordJournalTrigger, replace bool) error {
	swap := spec.name + mysqlJournalTriggerSwapSuffix
	timing, body := recordJournalTriggerTiming(spec), mysqlRecordJournalTriggerBody(spec)
	var current, temporary sql.NullString
	if err := s.db.QueryRowContext(ctx, `SELECT
		MAX(CASE WHEN trigger_name=? THEN action_statement END),
		MAX(CASE WHEN trigger_name=? THEN action_statement END)
		FROM information_schema.triggers
		WHERE trigger_schema=DATABASE() AND trigger_name IN (?,?)
		AND event_object_table=? AND action_timing=? AND event_manipulation=?`,
		spec.name, swap, spec.name, swap, spec.table, timing, spec.event).Scan(&current, &temporary); err != nil {
		return err
	}
	create := func(name string) error {
		_, err := s.db.ExecContext(ctx, `CREATE TRIGGER `+name+` `+timing+` `+spec.event+` ON `+spec.table+` FOR EACH ROW `+body)
		return err
	}
	drop := func(name string) error {
		_, err := s.db.ExecContext(ctx, `DROP TRIGGER `+name)
		return err
	}
	if current.Valid && replace && current.String != body {
		// Each MySQL DDL statement commits separately. Keep at least one
		// trigger through the swap and across interruption. Overlapping
		// triggers upsert the same keys and may advance monotonic counters
		// twice. Keeping the original name supports older replicas.
		if temporary.Valid && temporary.String != body {
			if err := drop(swap); err != nil {
				return err
			}
			temporary.Valid = false
		}
		if !temporary.Valid {
			if err := create(swap); err != nil {
				return err
			}
			temporary.Valid = true
		}
		if err := drop(spec.name); err != nil {
			return err
		}
		current.Valid = false
	}
	if !current.Valid {
		if err := create(spec.name); err != nil {
			return err
		}
	}
	if temporary.Valid {
		return drop(swap)
	}
	return nil
}

func (s *SQLiteStore) installRecordJournalTrigger(ctx context.Context, spec recordJournalTrigger) error {
	timing := recordJournalTriggerTiming(spec)
	var query string
	switch s.dialect {
	case "sqlite":
		query = sqliteRecordJournalTriggerSQL(spec, timing)
	case "mysql":
		return s.ensureMySQLRecordJournalTrigger(ctx, spec, false)
	case "postgres":
		body := spec.body
		if spec.condition != "" {
			body = "IF " + spec.condition + " THEN " + body + " END IF;"
		}
		returned := "NULL"
		if timing == "BEFORE" {
			returned = "OLD"
		}
		if _, err := s.db.ExecContext(ctx, `CREATE OR REPLACE FUNCTION `+spec.name+`() RETURNS TRIGGER AS $$ BEGIN `+body+` RETURN `+returned+`; END; $$ LANGUAGE plpgsql`); err != nil {
			return err
		}
		query = `CREATE OR REPLACE TRIGGER ` + spec.name + ` ` + timing + ` ` + spec.event + ` ON ` + spec.table + ` FOR EACH ROW EXECUTE FUNCTION ` + spec.name + `()`
	}
	_, err := s.db.ExecContext(ctx, query)
	return err
}
