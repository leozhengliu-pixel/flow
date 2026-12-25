package store

import (
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5/pgconn"
)

// Reference body from before the root checks shared a statement.
func separateRootVersions(dialect string) string {
	var body strings.Builder
	for _, field := range fenceableFields {
		changed := journalPolicyDistinct(dialect, metadataRootFieldSQL(dialect, "OLD.data", field), metadataRootFieldSQL(dialect, "NEW.data", field))
		body.WriteString(rewriteSQL("INSERT INTO metadata_field_versions(workspace_key,field,version) SELECT NEW.workspace_key,'"+field+"',1 WHERE "+changed+" ON CONFLICT(workspace_key,field) DO UPDATE SET version=metadata_field_versions.version+1", dialect) + ";")
	}
	return body.String()
}

func TestSQLiteRootVersionDifferential(t *testing.T) {
	checkRootVersions(t, "sqlite")
}

func TestMySQLRootVersionDifferential(t *testing.T) {
	checkRootVersions(t, "mysql")
}

func TestPostgresRootVersionDifferential(t *testing.T) {
	driver := strings.ToLower(os.Getenv("FLOW_TEST_DATABASE_DRIVER"))
	if driver != "postgres" && driver != "postgresql" {
		t.Skip("PostgreSQL root version trigger")
	}
	current := metadataRootVersionTrigger("postgres", "UPDATE")
	if n := strings.Count(current, "INSERT INTO metadata_field_versions"); n != 1 {
		t.Errorf("root version statements = %d, want one", n)
	}
	if n := strings.Count(current, "flow_utf8("); n != 2 {
		t.Errorf("flow_utf8 calls = %d, want two", n)
	}
	ctx := t.Context()
	repo, err := OpenDatabaseContext(ctx, preparationDatabase(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })

	values := rootVersionTestValues()
	type row struct {
		key, field string
		version    int
	}
	raw := func(value any) []byte {
		if b, ok := value.([]byte); ok {
			return b
		}
		return []byte(value.(string))
	}
	setupSchema := func(schema, body string) {
		t.Helper()
		conn, err := repo.db.DB.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			_, _ = conn.ExecContext(context.Background(), "SET search_path TO DEFAULT")
			_ = conn.Close()
		}()
		exec := func(q string) {
			t.Helper()
			if _, err := conn.ExecContext(ctx, q); err != nil {
				t.Fatal(err)
			}
		}
		exec("CREATE SCHEMA " + schema)
		exec("SET search_path TO " + schema + ", public")
		exec("CREATE TABLE workspace_states(workspace_key TEXT, data BYTEA)")
		exec(metadataFieldVersionSchema("VARCHAR(191)"))
		exec("ALTER TABLE metadata_field_versions ADD seq BIGSERIAL")
		exec("CREATE FUNCTION capture_fn() RETURNS TRIGGER AS $$ BEGIN " + body + " RETURN NULL; END; $$ LANGUAGE plpgsql")
		exec("CREATE TRIGGER capture AFTER UPDATE ON workspace_states FOR EACH ROW EXECUTE FUNCTION capture_fn()")
	}
	setupSchema("root_old", separateRootVersions("postgres"))
	setupSchema("root_new", current)

	openRunner := func(schema string) (func(any, any) ([]row, string), func()) {
		conn, err := repo.db.DB.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		exec := func(q string, args ...any) {
			t.Helper()
			if _, err := conn.ExecContext(ctx, q, args...); err != nil {
				t.Fatal(err)
			}
		}
		exec("SET search_path TO " + schema + ", public")
		exec("BEGIN")
		closeFn := func() {
			_, _ = conn.ExecContext(context.Background(), "ROLLBACK")
			_, _ = conn.ExecContext(context.Background(), "SET search_path TO DEFAULT")
			_ = conn.Close()
		}
		run := func(before, after any) ([]row, string) {
			exec("DELETE FROM metadata_field_versions")
			exec("DELETE FROM workspace_states")
			// Two identical transitions exercise both insert and conflict paths.
			a, b := raw(before), raw(after)
			exec("INSERT INTO workspace_states VALUES ('ws',$1),('ws',$2)", a, a)
			exec("SAVEPOINT step")
			var code string
			if _, err := conn.ExecContext(ctx, "UPDATE workspace_states SET data=$1", b); err != nil {
				exec("ROLLBACK TO SAVEPOINT step")
				var pgErr *pgconn.PgError
				if !errors.As(err, &pgErr) || (pgErr.Code != "22P02" && pgErr.Code != "22021") {
					t.Fatalf("%q -> %q: %v", before, after, err)
				}
				code = pgErr.Code
			}
			exec("RELEASE SAVEPOINT step")
			rows, err := conn.QueryContext(ctx, "SELECT workspace_key,field,version FROM metadata_field_versions ORDER BY seq")
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			var result []row
			for rows.Next() {
				var r row
				if err := rows.Scan(&r.key, &r.field, &r.version); err != nil {
					t.Fatal(err)
				}
				result = append(result, r)
			}
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
			return result, code
		}
		return run, closeFn
	}

	// Before repair mode, invalid UTF-8 fails identically in both triggers.
	oldPre, closeOldPre := openRunner("root_old")
	newPre, closeNewPre := openRunner("root_new")
	for _, invalid := range []any{[]byte("{\"teams\":\"\xff\"}"), []byte("{\"integrationDeliveries\":[\"\xff\"]}")} {
		for _, pair := range [][2]any{{invalid, "{}"}, {"{}", invalid}} {
			want, oldErr := oldPre(pair[0], pair[1])
			got, newErr := newPre(pair[0], pair[1])
			if oldErr != "22021" || newErr != oldErr || !slices.Equal(want, got) {
				t.Fatalf("pre-repair %q -> %q: versions %v err %q, want %v err %q", pair[0], pair[1], got, newErr, want, oldErr)
			}
		}
	}
	closeOldPre()
	closeNewPre()

	// Enable flow_utf8 repair so malformed UTF-8 inside valid JSON strings
	// exercises the trigger path as well as malformed JSON errors.
	if _, err := repo.db.DB.ExecContext(ctx, "SELECT flow_utf8_enable_repair()"); err != nil {
		t.Fatal(err)
	}
	old, closeOld := openRunner("root_old")
	defer closeOld()
	next, closeNext := openRunner("root_new")
	defer closeNext()
	for _, before := range values {
		for _, after := range values {
			want, oldErr := old(before, after)
			got, newErr := next(before, after)
			// The old body used declaration order. Check the new trigger's
			// actual insertion sequence against lockFieldVersions byte order.
			slices.SortFunc(want, func(a, b row) int { return strings.Compare(a.field, b.field) })
			if oldErr != newErr || !slices.Equal(want, got) {
				t.Fatalf("%T %q -> %T %q: versions %v error %q, want %v error %q", before, before, after, after, got, newErr, want, oldErr)
			}
		}
	}
}

func rootVersionTestValues() []any {
	return []any{
		"", "{bad", []byte("{bad"), "{other", "{teams:[]}", `{"teams":[],}`,
		[]byte("{}\x00a"), []byte("{}\x00b"), []byte{0xff}, "{}",
		`{"teams":[1.0]}`, `{"teams":[1]}`, `{"teams":"雪"}`, `{"teams":"\u96ea"}`,
		`{"_flowCollections":{"teams":true},"teams":{}}`, `{"_flowCollections":{"teams":1},"teams":{}}`,
		"null", "[]", `{"teams":null,"_flowCollections":"bad"}`, `{"teams":null}`,
		`{"teams":true}`, `{"teams":1}`, `{"teams":[]}`, []byte(`{"teams":[]}`), `{"teams":"[]"}`,
		`{"teams":[1],"teams":[2]}`, `{"teams":[2]}`, `{"\u0074eams":[1]}`,
		`{"labels":[1],"labels":[2],"integrationDeliveries":[]}`, `{"integrationDeliveries":[],"labels":[2]}`,
		`{"_flowCollections":{"teams":"array"}}`, `{"_flowCollections":{"teams":"array","teams":"map"}}`,
		`{"_flowCollections":{},"_flowCollections":{"teams":"array"}}`, `{"_flowCollections":[]}`,
		[]byte("{\"integrationDeliveries\":[\"\xff\"]}"), "{\"teams\":\"\xff\"}",
		`{"users":[],"states":[1],"labels":{},"workspaceSettings":{},"teamSettings":[],"projectStatuses":[]}`,
	}
}

func checkRootVersions(t *testing.T, dialect string) {
	current := metadataRootVersionTrigger(dialect, "UPDATE")
	if n := strings.Count(current, "INSERT INTO metadata_field_versions"); n != 1 {
		t.Errorf("root version statements = %d, want one", n)
	}
	if dialect == "mysql" && (strings.Count(current, "CONVERT(") != 2 || strings.Count(current, "JSON_VALID(") != 2) {
		t.Error("expected one conversion and validation per root")
	}
	values := rootVersionTestValues()
	if dialect == "mysql" {
		// Valid text with an unrelated key too large for binary JSON.
		values = append(values, `{"`+strings.Repeat("k", 65536)+`":0,"teams":[1]}`)
	}
	type row struct {
		key, field string
		version    int
	}
	raw := func(value any) []byte {
		if b, ok := value.([]byte); ok {
			return b
		}
		return []byte(value.(string))
	}
	isMySQL := dialect == "mysql"
	run := func(body string) func(any, any) ([]row, uint16) {
		ctx := t.Context()
		var db *sql.DB
		var schema string
		if isMySQL {
			scratch := newCaptureSchema(t, false)
			db, schema = scratch.admin, scratch.name
		} else {
			var err error
			db, err = sql.Open("sqlite", ":memory:")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { db.Close() })
		}
		conn, err := db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		exec := func(q string, args ...any) {
			t.Helper()
			if _, err := conn.ExecContext(ctx, q, args...); err != nil {
				t.Fatal(err)
			}
		}
		key, blob, order, bind := "TEXT", "BLOB", "rowid", "?"
		if isMySQL {
			exec("USE " + schema)
			exec("SET SESSION sql_mode='STRICT_ALL_TABLES'")
			key, blob, order, bind = "VARCHAR(191)", "LONGBLOB", "seq", "UNHEX(?)"
		}
		exec("CREATE TABLE workspace_states(workspace_key " + key + ",data " + blob + ")")
		exec(metadataFieldVersionSchema(key))
		if isMySQL {
			exec("ALTER TABLE metadata_field_versions ADD seq BIGINT AUTO_INCREMENT UNIQUE")
		}
		exec("CREATE TRIGGER capture AFTER UPDATE ON workspace_states FOR EACH ROW BEGIN " + body + " END")
		exec("BEGIN")
		t.Cleanup(func() { conn.ExecContext(context.Background(), "ROLLBACK") })
		return func(before, after any) ([]row, uint16) {
			exec("DELETE FROM metadata_field_versions")
			exec("DELETE FROM workspace_states")
			// Two identical transitions exercise both insert and conflict paths.
			a, b := before, after
			if isMySQL {
				// Keep malformed UTF-8 out of the connection character set.
				a, b = hex.EncodeToString(raw(a)), hex.EncodeToString(raw(b))
			}
			exec("INSERT INTO workspace_states VALUES ('ws',"+bind+"),('ws',"+bind+")", a, a)
			var code uint16
			if _, err := conn.ExecContext(ctx, "UPDATE workspace_states SET data="+bind, b); err != nil {
				var e *mysql.MySQLError
				if !isMySQL || (utf8.Valid(raw(before)) && utf8.Valid(raw(after))) || !errors.As(err, &e) || (e.Number != 1300 && e.Number != 1366 && e.Number != 3854) {
					t.Fatalf("%q -> %q: %v", before, after, err)
				}
				code = e.Number
			}
			rows, err := conn.QueryContext(ctx, "SELECT workspace_key,field,version FROM metadata_field_versions ORDER BY "+order)
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			var result []row
			for rows.Next() {
				var r row
				if err := rows.Scan(&r.key, &r.field, &r.version); err != nil {
					t.Fatal(err)
				}
				result = append(result, r)
			}
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
			return result, code
		}
	}
	old, next := run(separateRootVersions(dialect)), run(current)
	for _, before := range values {
		for _, after := range values {
			want, oldErr := old(before, after)
			got, newErr := next(before, after)
			// Keep the observed rowid or sequence order of the new trigger.
			slices.SortFunc(want, func(a, b row) int { return strings.Compare(a.field, b.field) })
			if oldErr != newErr || !slices.Equal(want, got) {
				t.Fatalf("%T %q -> %T %q: versions %v error %d, want %v error %d", before, before, after, after, got, newErr, want, oldErr)
			}
		}
	}
}

func TestSQLiteRootVersionMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "root.db")
	open := func() *SQLiteStore {
		s, err := OpenSQLite(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close() })
		return s
	}
	checkRootVersionMigration(t, open)
}

func TestMySQLRootVersionMigration(t *testing.T) {
	config := newCaptureSchema(t, false).privileged
	checkRootVersionMigration(t, func() *SQLiteStore {
		s := openCaptureStore(t, config, RecordJournalCaptureTriggers)
		t.Cleanup(func() { s.Close() })
		return s
	})
}

// Restore the version 52 triggers and close the store before the next startup.
func restoreVersion52Triggers(t *testing.T, s *SQLiteStore) (map[string]string, func(*SQLiteStore, string) string) {
	t.Helper()
	query := "SELECT sql FROM sqlite_schema WHERE name=?"
	if s.dialect == "mysql" {
		query = "SELECT action_statement FROM information_schema.triggers WHERE trigger_schema=DATABASE() AND trigger_name=?"
	}
	trigger := func(db *SQLiteStore, name string) string {
		t.Helper()
		var ddl string
		if err := db.db.DB.QueryRow(query, name).Scan(&ddl); err != nil {
			t.Fatal(err)
		}
		return ddl
	}
	fresh := map[string]string{}
	for _, spec := range recordJournalTriggerSpecs(s.dialect) {
		var body string
		switch spec.table {
		case "workspace_states":
			if spec.event == "DELETE" {
				continue
			}
			body = metadataRootVersionTrigger(s.dialect, spec.event)
		case "workspace_metadata_records":
			row := "NEW"
			if spec.event == "DELETE" {
				row = "OLD"
			}
			body = metadataFieldVersionTrigger(s.dialect, spec.event, row)
		default:
			continue
		}
		ddl := trigger(s, spec.name)
		fresh[spec.name] = ddl
		if strings.Count(ddl, body) != 1 {
			t.Fatalf("%s missing field capture", spec.name)
		}
		if spec.table == "workspace_states" && spec.event == "UPDATE" && strings.Index(ddl, body) >= strings.Index(ddl, "INSERT INTO workspace_authz_epochs") {
			t.Fatal("expected root versions before the epoch")
		}
		if _, err := s.db.DB.Exec("DROP TRIGGER " + spec.name); err != nil {
			t.Fatal(err)
		}
		spec.body = strings.Replace(spec.body, body, "", 1)
		if err := s.installRecordJournalTrigger(t.Context(), spec); err != nil {
			t.Fatal(err)
		}
	}
	for _, q := range []string{"DROP TABLE metadata_field_versions", "DELETE FROM schema_migrations WHERE version=53"} {
		if _, err := s.db.DB.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	return fresh, trigger
}

func checkRootVersionMigration(t *testing.T, open func() *SQLiteStore) {
	fresh, trigger := restoreVersion52Triggers(t, open())
	upgraded := open()
	if done, err := upgraded.migrationApplied(t.Context(), 53); err != nil || !done {
		t.Fatalf("root trigger upgrade: applied=%t, err=%v", done, err)
	}
	for name, want := range fresh {
		if trigger(upgraded, name) != want {
			t.Errorf("%s differs after upgrade", name)
		}
	}
	var count int
	if err := upgraded.db.DB.QueryRow("SELECT COUNT(*) FROM metadata_field_versions").Scan(&count); err != nil {
		t.Fatal(err)
	}
}
