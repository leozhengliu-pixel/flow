package store

import (
	"testing"

	"flow/api/internal/domain"
)

func TestDocumentSaveProjectQuery(t *testing.T) {
	s := openPreparationDatabase(t, preparationDatabase(t))
	defer s.Close()
	tx, err := s.db.BeginTx(t.Context(), s.writeSnapshotOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	e := saveLinksEdit(s, "w", domain.Document{ID: "doc"}, copyStamp{})
	defer e.owner.Close()
	var q string
	ctx := WithSQLStatementObserver(t.Context(), func(query string) { q = query })
	if _, err := e.reverseProjects(ctx, tx); err != nil {
		t.Fatal(err)
	}
	if tx.metadataWrites != 0 || tx.mayDirtyDocuments {
		t.Fatal("reverse project lookup counted as a write")
	}
	const start = "SELECT p.record_key FROM workspace_metadata_records p WHERE p.workspace_key=? AND p.field='projects' AND CASE WHEN "
	const end = " ELSE FALSE END ORDER BY p.record_key"
	var predicate string
	switch s.dialect {
	case "sqlite":
		predicate = "instr(CAST(p.data AS BLOB),CAST(? AS BLOB))>0 OR instr(CAST(p.data AS BLOB),x'5c')>0 THEN EXISTS (SELECT 1 FROM json_each(p.data,'$.resources') r WHERE json_extract(r.value,'$.id')=?)"
	case "mysql":
		predicate = "LOCATE(?,p.data)>0 OR LOCATE(CHAR(92),p.data)>0 THEN JSON_CONTAINS(NULLIF(JSON_UNQUOTE(JSON_EXTRACT(CONVERT(p.data USING utf8mb4), '$.resources')), 'null'),JSON_OBJECT('id',?))"
	case "postgres":
		if q == "" || q != s.db.projectLinkQuery {
			t.Fatalf("unexpected project query: %s", q)
		}
		tx.countMetadataWrite(q + "; DELETE FROM workspace_metadata_records")
		if tx.metadataWrites != 1 || !tx.mayDirtyDocuments {
			t.Fatal("additional statement counted as a read")
		}
		return
	}
	if q != start+predicate+end {
		t.Fatalf("unexpected project query: %s", q)
	}
}
