package store

import (
	"errors"
	"math"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

func TestProjectSplitProgressSignedZero(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, ws := t.Context(), f.data.Workspace.URLKey
	project := func(v float64) domain.Project {
		return domain.Project{ID: "sign", ProgressHistory: []domain.ProjectProgressHistoryPoint{{Value: v}}}
	}
	minus, plus := project(math.Copysign(0, -1)), project(0)
	var prior *domain.Project
	for _, current := range []*domain.Project{&minus, &plus, &minus, nil} {
		tx := projectSplitTx(t, f)
		if err := f.writeProjectSplitProgress(ctx, tx, ws, prior, current); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		if current != nil {
			checkProjectSplitProgress(t, f, *current)
		}
		prior = current
	}
}

func TestProjectSplitAbsentDelete(t *testing.T) {
	f := journalScaleDatabase(t)
	ws := f.data.Workspace.URLKey
	enableProjectSplitWrites(t, f)
	for _, mode := range []string{"record", "changes"} {
		t.Run(mode, func(t *testing.T) {
			tx := projectSplitTx(t, f)
			var deletes int
			ctx := WithSQLStatementObserver(t.Context(), func(sql string) {
				if strings.Contains(strings.ToLower(sql), "delete from metadata_search_documents") {
					deletes++
				}
			})
			var err error
			if mode == "record" {
				err = deleteMetadataRecordRow(ctx, tx, ws, metadataRecordKey{"projects", "absent"})
			} else {
				err = writeMetadataRecordChanges(ctx, tx, ws, issueReferences{}, []metadataRecordChange{{field: "projects", key: "absent", drop: true}})
			}
			if err != nil {
				t.Fatal(err)
			}
			if err = tx.Commit(); err != nil {
				t.Fatal(err)
			}
			if deletes != 0 {
				t.Fatalf("absent project issued %d search deletes", deletes)
			}
		})
	}
}

func TestProjectSplitBinaryParent(t *testing.T) {
	f := journalScaleDatabase(t)
	if f.dialect != "sqlite" {
		t.Skip("SQLite storage classes")
	}
	ctx, ws := t.Context(), f.data.Workspace.URLKey
	p := domain.Project{ID: "binary-parent"}
	tx := projectSplitTx(t, f)
	key := metadataRecordKey{"projects", p.ID}
	if err := writeMetadataRecordRow(ctx, tx, ws, key, splitWriteRecord(t, p), nil); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	enableProjectSplitWrites(t, f)
	// The journal trigger refuses new binary keys. Simulate an older
	// database in a connection-local copy, without modifying triggers.
	f.db.SetMaxOpenConns(1)
	if _, err := f.db.ExecContext(ctx, `CREATE TEMP TABLE workspace_metadata_records AS
	SELECT workspace_key,field,CAST(record_key AS BLOB) AS record_key,collection_order,data
	FROM main.workspace_metadata_records WHERE workspace_key=? AND field='projects' AND record_key=?`, ws, p.ID); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, err := f.db.ExecContext(ctx, "DROP TABLE temp.workspace_metadata_records"); err != nil {
			t.Error(err)
		}
	}()
	var n int
	if err := f.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM temp.workspace_metadata_records WHERE typeof(record_key)='blob'").Scan(&n); err != nil || n != 1 {
		t.Fatalf("legacy fixture count=%d err=%v", n, err)
	}
	for _, both := range []bool{false, true} {
		tx = projectSplitTx(t, f)
		if both {
			if _, err := tx.ExecContext(ctx, "INSERT INTO workspace_metadata_records (workspace_key,field,record_key,collection_order,data) SELECT workspace_key,field,CAST(record_key AS TEXT),collection_order,data FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND record_key=?", ws, []byte(p.ID)); err != nil {
				t.Fatal(err)
			}
		}
		_, _, release, err := tx.prepareProjectSplitRows(ctx, ws, p.ID)
		release()
		if !errors.Is(err, errProjectChildRows) {
			t.Errorf("expected binary key refusal, text alias=%v err=%v", both, err)
		}
		if err := tx.Rollback(); err != nil {
			t.Fatal(err)
		}
	}
}
