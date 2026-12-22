package store

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

func scanColdOwners(t *testing.T, f scaleFixture, opts *sql.TxOptions, observe func(string)) error {
	t.Helper()
	view := scaleResidentProbe(f.SQLiteStore)
	ctx, release, err := view.admitMetadataWork(t.Context(), 2<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	tx, err := f.db.BeginTx(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	r := metadataLogicalRecovery{store: view, tx: tx, workspace: f.data.Workspace.URLKey, ctx: WithSQLStatementObserver(ctx, observe)}
	defer r.releaseWork()
	return r.checkColdProjectOwners()
}

func TestProjectSplitColdOwnerOrder(t *testing.T) {
	// A/a and A/B can reverse byte order under a folding collation. The
	// other parents can compare equal to A, so their children use distinct IDs.
	p := domain.Project{ID: "A", Comments: []domain.Comment{{ID: "B"}, {ID: "a"}}}
	for i := 0; i < MetadataRecordBatchMaxKeys; i++ {
		id := fmt.Sprintf("%03d", i)
		p.Comments = append(p.Comments, domain.Comment{ID: id})
		p.Milestones = append(p.Milestones, domain.ProjectMilestone{ID: id})
	}
	long := strings.Repeat("m", 191)
	p.Milestones = append(p.Milestones, domain.ProjectMilestone{ID: long})
	// The backfill fixture verifies one parent after each page in byte order.
	f := verifiedProjectFixture(t, p, domain.Project{ID: "a", Comments: []domain.Comment{{ID: long}}},
		domain.Project{ID: "a ", Comments: []domain.Comment{{ID: "e"}}},
		domain.Project{ID: "á", Comments: []domain.Comment{{ID: "c"}}})
	for _, tc := range []struct {
		name string
		opts *sql.TxOptions
	}{
		{"snapshot", metadataReadOptions(f.dialect)},
		{"writer", f.recordTxOptions()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pages, childSeek, milestoneSeek := 0, 0, 0
			err := scanColdOwners(t, f, tc.opts, func(q string) {
				if !strings.Contains(q, "SUBSTR(") || !strings.Contains(q, " ORDER BY ") {
					return
				}
				pages++
				if f.dialect != "mysql" {
					return
				}
				field, parent, key := "kind", "resource_id", "id"
				if strings.Contains(q, "FROM workspace_metadata_records") {
					field, parent, key = "field", "", "record_key"
				}
				if !strings.Contains(q, "CAST(workspace_key AS BINARY)=? AND CAST("+field+" AS BINARY)=?") {
					t.Fatal("lost exact prefix")
				}
				if tc.name == "writer" {
					key = "CAST(" + key + " AS BINARY)"
					if parent != "" {
						parent = "CAST(" + parent + " AS BINARY)"
					}
				}
				order := key
				if parent != "" {
					order = parent + "," + key
					if strings.Contains(q, "("+parent+">? OR ("+parent+"=? AND "+key+">?))") {
						childSeek++
					}
				} else if strings.Contains(q, "AND "+key+">?") {
					milestoneSeek++
				}
				if !strings.Contains(q, "ORDER BY "+order+" LIMIT ") {
					t.Errorf("unexpected page order, want %s", order)
				}
			})
			if err != nil || pages != projectOrphanEnd+2 || f.dialect == "mysql" && (childSeek != 1 || milestoneSeek != 1) {
				t.Fatalf("pages=%d content seeks=%d milestone seeks=%d err=%v", pages, childSeek, milestoneSeek, err)
			}
		})
	}
}

func TestProjectSplitColdOwnerBoundary(t *testing.T) {
	p := domain.Project{ID: "A"}
	for i := 0; i < MetadataRecordBatchMaxKeys; i++ {
		p.Comments = append(p.Comments, domain.Comment{ID: fmt.Sprintf("%03d", i)})
	}
	f := verifiedProjectFixture(t, p)
	ctx, ws := t.Context(), f.data.Workspace.URLKey
	check := func(want error) {
		t.Helper()
		err := scanColdOwners(t, f, metadataReadOptions(f.dialect), nil)
		if !errors.Is(err, want) {
			t.Fatalf("reverse coverage: got %v, want %v", err, want)
		}
	}
	check(nil)
	// The same physical parent without its live version must fail as well.
	setDeleted := func(deleted int) {
		t.Helper()
		if _, err := f.db.ExecContext(ctx, "UPDATE record_versions SET deleted=? WHERE workspace_key=? AND field='projects' AND record_key=?", deleted, ws, p.ID); err != nil {
			t.Fatal(err)
		}
	}
	setDeleted(1)
	check(errProjectSplitMismatch)
	setDeleted(0)
	check(nil)
	// On a folding MySQL table the only way to reach this row is through
	// resource_id = 'A' AND id > last. The owner check must still require
	// a project whose exact key is 'a'.
	tx := projectSplitTx(t, f)
	orphan := domain.Project{ID: "a", Comments: []domain.Comment{{ID: "zz"}}}
	if err := f.writeProjectChildRows(ctx, tx, ws, nil, &orphan); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	check(errProjectSplitMismatch)
}
