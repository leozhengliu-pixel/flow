package store

import (
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

func projectLinkDatabase(t *testing.T) DatabaseConfig {
	t.Helper()
	switch strings.ToLower(os.Getenv("FLOW_TEST_DATABASE_DRIVER")) {
	case "postgres", "postgresql":
	default:
		t.Skip("PostgreSQL project lookup")
	}
	return preparationDatabase(t)
}

// Use the record table on its own so even legacy bodies that predate
// the other projections can be tested byte for byte.
func projectLinkRecords(t *testing.T) *SQLiteStore {
	t.Helper()
	config := projectLinkDatabase(t)
	db, err := openDatabasePool("pgx", config.URL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	s := &SQLiteStore{dialect: "postgres", metadataResidency: newMetadataResidency(), db: &sqlDatabase{DB: db, dialect: "postgres"}}
	if _, err := db.ExecContext(t.Context(), postgresUTF8Fast); err != nil {
		t.Fatal(err)
	}
	if err := s.ensureWorkspaceMetadataRecords(t.Context()); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestPostgresProjectLinkLegacyNUL(t *testing.T) {
	s := projectLinkRecords(t)
	tx, err := s.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	journalScalePut(t, tx, "w", "projects", "linked", json.RawMessage(`{"name":"a\u0000b","resources":[{"id":"doc","type":"link"}]}`))
	journalScalePut(t, tx, "w", "projects", "other", json.RawMessage(`{"resources":[{"id":"doc\u0000"}]}`))
	for key, body := range map[string]string{
		"wrapped": `{"name":"\u0000","resources":"[{\"id\":\"doc\"}]"}`,
		"mixed":   `{"name":"\u0000","resources":[42,null,"doc",{"id":42},{"id":"doc"}],"RESOURCES":[]}`,
		"case":    `{"name":"\u0000","resources":[{"ID":"doc"}]}`,
		"last":    `{"name":"\u0000","resources":[{"id":"doc"}],"resources":[{"id":"doc","id":null}]}`,
		"object":  `{"name":"\u0000","resources":{"id":"doc"}}`,
		"literal": `{"name":"\\u0000","resources":[{"ID":"doc"}]}`,
	} {
		journalScalePut(t, tx, "w", "projects", key, json.RawMessage(body))
	}
	for _, id := range []string{"doc", "absent", "doc\x00"} {
		e := saveLinksEdit(s, "w", domain.Document{ID: id}, copyStamp{})
		defer e.owner.Close()
		got, err := e.reverseProjects(t.Context(), tx)
		var want []string
		if id == "doc" {
			want = []string{"linked", "mixed", "wrapped"}
		} else if id == "doc\x00" {
			want = []string{"other"}
		}
		if err != nil || !slices.Equal(got, want) {
			t.Fatalf("%q: got %q, want %q, error %v", id, got, want, err)
		}
	}
}
