package store

import (
	"database/sql"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The SQLite UPDATE body installed by migration 53.
func sqliteRootVersions53() string {
	var body strings.Builder
	for _, field := range fenceableFields {
		changed := journalPolicyDistinct("sqlite", metadataRootFieldSQL("sqlite", "OLD.data", field), metadataRootFieldSQL("sqlite", "NEW.data", field))
		body.WriteString("INSERT INTO metadata_field_versions(workspace_key,field,version) SELECT NEW.workspace_key,'" + field + "',1 WHERE " + changed + " ON CONFLICT(workspace_key,field) DO UPDATE SET version=metadata_field_versions.version+1;")
	}
	return body.String()
}

func TestSQLiteRootVersionDifferential(t *testing.T) {
	current := metadataRootVersionTrigger("sqlite", "UPDATE")
	if n := strings.Count(current, "INSERT INTO metadata_field_versions"); n != 1 {
		t.Errorf("root version statements = %d, want one", n)
	}
	values := []any{
		"", "{bad", []byte("{bad"), "{other", "{teams:[]}", `{"teams":[],}`,
		[]byte("{}\x00a"), []byte("{}\x00b"), []byte{0xff}, "{}",
		"null", "[]", `{"teams":null,"_flowCollections":"bad"}`, `{"teams":null}`,
		`{"teams":true}`, `{"teams":1}`, `{"teams":[]}`, []byte(`{"teams":[]}`), `{"teams":"[]"}`,
		`{"teams":[1],"teams":[2]}`, `{"teams":[2]}`, `{"\u0074eams":[1]}`,
		`{"labels":[1],"labels":[2],"integrationDeliveries":[]}`, `{"integrationDeliveries":[],"labels":[2]}`,
		`{"_flowCollections":{"teams":"array"}}`, `{"_flowCollections":{"teams":"array","teams":"map"}}`,
		`{"_flowCollections":{},"_flowCollections":{"teams":"array"}}`, `{"_flowCollections":[]}`,
		[]byte("{\"integrationDeliveries\":[\"\xff\"]}"), "{\"teams\":\"\xff\"}",
		`{"users":[],"states":[1],"labels":{},"workspaceSettings":{},"teamSettings":[],"projectStatuses":[]}`,
	}
	type row struct {
		key, field string
		version    int
	}
	run := func(body string) func(any, any) []row {
		db, err := sql.Open("sqlite", ":memory:")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		db.SetMaxOpenConns(1)
		exec := func(q string, args ...any) {
			t.Helper()
			if _, err := db.Exec(q, args...); err != nil {
				t.Fatal(err)
			}
		}
		exec("CREATE TABLE workspace_states(workspace_key TEXT, data BLOB)")
		exec(metadataFieldVersionSchema("TEXT"))
		exec("CREATE TRIGGER capture AFTER UPDATE ON workspace_states BEGIN " + body + " END")
		return func(before, after any) []row {
			exec("DELETE FROM metadata_field_versions")
			exec("DELETE FROM workspace_states")
			// Two identical transitions exercise both insert and conflict paths.
			exec("INSERT INTO workspace_states VALUES ('ws',?),('ws',?)", before, before)
			exec("UPDATE workspace_states SET data=?", after)
			rows, err := db.Query("SELECT workspace_key,field,version FROM metadata_field_versions ORDER BY rowid")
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
			return result
		}
	}
	old, next := run(sqliteRootVersions53()), run(current)
	for _, before := range values {
		for _, after := range values {
			if want, got := old(before, after), next(before, after); !slices.Equal(want, got) {
				t.Fatalf("%T %q -> %T %q: versions %v, want %v", before, before, after, after, got, want)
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
	trigger := func(s *SQLiteStore) string {
		var ddl string
		if err := s.db.DB.QueryRow("SELECT sql FROM sqlite_schema WHERE name='flow_rj_workspace_states_update'").Scan(&ddl); err != nil {
			t.Fatal(err)
		}
		return ddl
	}
	s := open()
	fresh := trigger(s)
	body := metadataRootVersionTrigger("sqlite", "UPDATE")
	if pos := strings.Index(fresh, body); pos < 0 || pos >= strings.Index(fresh, "INSERT INTO workspace_authz_epochs") {
		t.Fatal("expected root versions before the epoch")
	}
	for _, q := range []string{
		"DELETE FROM schema_migrations WHERE version=58",
		"DROP TRIGGER flow_rj_workspace_states_update",
		strings.Replace(fresh, body, sqliteRootVersions53(), 1),
	} {
		if _, err := s.db.DB.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	upgraded := open()
	if done, err := upgraded.migrationApplied(t.Context(), 58); err != nil || !done || trigger(upgraded) != fresh {
		t.Fatalf("root trigger upgrade: applied=%t, err=%v", done, err)
	}
}
