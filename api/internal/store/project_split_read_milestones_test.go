package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

func TestProjectSplitReadMilestones(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, w := t.Context(), f.data.Workspace.URLKey
	other, err := f.CreateWorkspace(ContextWithActor(ctx, f.data.Viewer), "Other", idgen.New("s3-ms-"), "us")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := f.DeleteWorkspace(context.Background(), other.Workspace.URLKey); err != nil {
			t.Error(err)
		}
	})
	p := domain.Project{ID: "中:<"}
	for i := range MetadataRecordBatchMaxKeys + 2 {
		id := fmt.Sprintf("key-%03d", 100-i)
		m := domain.ProjectMilestone{ID: id, Name: fmt.Sprint(i)}
		if i%2 == 0 {
			m.ID = strings.Repeat("&", 180) + id
			m.ProjectID = p.ID
			m.DescriptionRevisions = []domain.ProjectDescriptionRevision{{ID: "r", Description: "old", Author: domain.User{ID: "user"}}}
		}
		p.Milestones = append(p.Milestones, m)
	}
	if projectMilestoneKey(p.ID, p.Milestones[0].ID).ID[0] != 'h' || projectMilestoneKey(p.ID, p.Milestones[1].ID).ID[0] == 'h' {
		t.Fatal("fixture must mix both key ranges")
	}
	tx := milestoneRowsTx(t, f)
	defer tx.Rollback()
	if err := f.writeProjectMilestoneRows(ctx, tx, w, nil, &p); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ workspace, project string }{{other.Workspace.URLKey, p.ID}, {w, "中:>"}} {
		unrelated := domain.Project{ID: tc.project, Milestones: []domain.ProjectMilestone{{ID: p.Milestones[0].ID, Name: "foreign"}, {ID: p.Milestones[1].ID, Name: "foreign"}}}
		if err := f.writeProjectMilestoneRows(ctx, tx, tc.workspace, nil, &unrelated); err != nil {
			t.Fatal(err)
		}
	}
	view := scaleResidentProbe(f.SQLiteStore)
	read := &ResourceRead{store: view}
	defer read.Close()
	queries := 0
	probe := WithSQLStatementObserver(ctx, func(q string) {
		queries++
		if !strings.HasPrefix(q, "SELECT ") || !strings.Contains(q, " FROM workspace_metadata_records WHERE ") || strings.Contains(q, "FOR UPDATE") || strings.Contains(q, "FOR SHARE") {
			t.Errorf("unexpected query %s", q)
		}
	})
	got, err := read.readProjectSplitMilestones(probe, tx, w, p.ID, len(p.Milestones), false)
	if err != nil || queries != 3 {
		t.Fatalf("expected one header and two body queries, got %d: %v", queries, err)
	}
	wire, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	want, err := json.Marshal(p.Milestones)
	if err != nil || !bytes.Equal(wire, want) {
		t.Fatalf("order, legacy empty project IDs or details changed: %v", err)
	}
	if view.metadataResidency.work.used == 0 {
		t.Fatal("output not charged")
	}
	read.Close()
	if view.metadataResidency.work.used != 0 {
		t.Fatal("output charge leaked")
	}
}

func TestProjectSplitReadMilestonesShape(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, w := t.Context(), f.data.Workspace.URLKey
	tx := milestoneRowsTx(t, f)
	defer tx.Rollback()
	owner := &ResourceRead{store: scaleResidentProbe(f.SQLiteStore)}
	defer owner.Close()
	for _, null := range []bool{false, true} {
		m, err := owner.readProjectSplitMilestones(ctx, tx, w, "empty", 0, null)
		if err != nil || (m == nil) != null || len(m) != 0 {
			t.Fatalf("empty shape %t: %v", null, err)
		}
	}
	for _, count := range []int{-1, 1, metadataWorkBytes()} {
		if got, err := owner.readProjectSplitMilestones(ctx, tx, w, "empty", count, false); err == nil || got != nil {
			t.Fatalf("accepted count %d", count)
		}
	}
	if got, err := owner.readProjectSplitMilestones(ctx, tx, w, "empty", 1, true); err == nil || got != nil {
		t.Fatal("accepted null with count")
	}
	snap := context.WithValue(ctx, workspaceReadKey{}, workspaceRead{database: f.db, reader: tx, workspace: "different"})
	if _, err := owner.readProjectSplitMilestones(snap, tx, w, "empty", 0, true); !errors.Is(err, ErrResourceAccessChanged) {
		t.Fatal("changed workspace accepted", err)
	}
}

func TestProjectSplitReadMilestonesCorruption(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, w := t.Context(), f.data.Workspace.URLKey
	long := strings.Repeat("x", 190)
	p := domain.Project{ID: "p", Milestones: []domain.ProjectMilestone{{ID: long}, {ID: "short"}}}
	key := projectMilestoneKey(p.ID, long)
	view := scaleResidentProbe(f.SQLiteStore)
	for _, tc := range []struct {
		name        string
		order       int
		row         projectMilestoneRow
		count       int
		headersOnly bool
	}{
		{"wrong parent", 0, projectMilestoneRow{"other", p.Milestones[0]}, 2, true},
		{"wrong child", 0, projectMilestoneRow{p.ID, domain.ProjectMilestone{ID: long + "z"}}, 2, true},
		{"wrong public ID", 0, projectMilestoneRow{p.ID, domain.ProjectMilestone{ID: long, ProjectID: "other"}}, 2, true},
		{"duplicate ordinal", 1, projectMilestoneRow{}, 2, true},
		{"past end", 2, projectMilestoneRow{}, 2, true},
		{"negative ordinal", -1, projectMilestoneRow{}, 2, true},
		{"missing tail", 0, projectMilestoneRow{}, 3, true},
		{"extra", 0, projectMilestoneRow{}, 1, true},
		{"empty with rows", 0, projectMilestoneRow{}, 0, true},
		{"short key mismatch", 0, projectMilestoneRow{}, 2, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tx := milestoneRowsTx(t, f)
			defer tx.Rollback()
			if err := f.writeProjectMilestoneRows(ctx, tx, w, nil, &p); err != nil {
				t.Fatal(err)
			}
			switch {
			case tc.row.ParentID != "":
				journalScalePut(t, tx, w, key.Kind, key.ID, tc.row)
			case tc.order != 0:
				if _, err := tx.ExecContext(ctx, "UPDATE workspace_metadata_records SET collection_order=? WHERE workspace_key=? AND field=? AND record_key=?", tc.order, w, key.Kind, key.ID); err != nil {
					t.Fatal(err)
				}
			case !tc.headersOnly:
				short := projectMilestoneKey(p.ID, "short")
				raw, err := json.Marshal(projectMilestoneRow{p.ID, domain.ProjectMilestone{ID: "different"}})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := tx.ExecContext(ctx, "UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field=? AND record_key=?", raw, w, short.Kind, short.ID); err != nil {
					t.Fatal(err)
				}
			}
			queries := 0
			probe := WithSQLStatementObserver(ctx, func(string) { queries++ })
			read := &ResourceRead{store: view}
			defer read.Close()
			got, err := read.readProjectSplitMilestones(probe, tx, w, p.ID, tc.count, tc.count == 0)
			if !errors.Is(err, errProjectMilestoneRow) || got != nil || view.metadataResidency.work.used != 0 || queries != 1 && tc.headersOnly || queries != 2 && !tc.headersOnly {
				t.Fatalf("expected atomic refusal: %d queries %v", queries, err)
			}
		})
	}
}

func TestProjectSplitReadMilestonesCancellation(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, w := t.Context(), f.data.Workspace.URLKey
	tx := milestoneRowsTx(t, f)
	defer tx.Rollback()
	p := domain.Project{ID: "p"}
	for i := range MetadataRecordBatchMaxKeys + 1 {
		p.Milestones = append(p.Milestones, domain.ProjectMilestone{ID: fmt.Sprint(i)})
	}
	if err := f.writeProjectMilestoneRows(ctx, tx, w, nil, &p); err != nil {
		t.Fatal(err)
	}
	view := scaleResidentProbe(f.SQLiteStore)
	read := &ResourceRead{store: view}
	defer read.Close()
	stopped, cancel := context.WithCancel(ctx)
	defer cancel()
	queries := 0
	probe := WithSQLStatementObserver(stopped, func(string) {
		queries++
		if queries == 3 {
			cancel()
		}
	})
	limit := view.metadataResidency.work.limit
	view.metadataResidency.work.limit = 1
	_, err := read.readProjectSplitMilestones(probe, tx, w, p.ID, len(p.Milestones), false)
	view.metadataResidency.work.limit = limit
	if !errors.Is(err, ErrMetadataWorkBudget) || queries != 0 {
		t.Fatal("admission failed after SQL", err)
	}
	got, err := read.readProjectSplitMilestones(probe, tx, w, p.ID, len(p.Milestones), false)
	if err == nil || stopped.Err() == nil || got != nil || view.metadataResidency.work.used != 0 {
		t.Fatal("partial output or leaked work", err)
	}
}

func TestProjectSplitReadMilestonesSnapshot(t *testing.T) {
	old := domain.Project{ID: "p", Milestones: []domain.ProjectMilestone{{ID: "one", Name: "old"}, {ID: "two", Name: "old"}}}
	next := domain.Project{ID: "p", Milestones: []domain.ProjectMilestone{{ID: "two", Name: "new"}, {ID: "one", Name: "new"}}}
	f := verifiedProjectFixture(t, old)
	ctx, w := t.Context(), f.data.Workspace.URLKey
	changed := false
	during := WithSQLStatementObserver(ctx, func(q string) {
		if changed || !strings.HasPrefix(q, "SELECT record_key,data ") {
			return
		}
		changed = true
		write := milestoneRowsTx(t, f)
		journalScalePut(t, write, w, "projects", next.ID, next)
		if err := f.writeProjectMilestoneRows(ctx, write, w, &old, &next); err != nil {
			t.Fatal(err)
		}
		if err := write.Commit(); err != nil {
			t.Fatal(err)
		}
	})
	check := func(scope context.Context, want domain.Project) {
		t.Helper()
		tx, err := f.db.BeginTx(ctx, metadataReadOptions(f.dialect))
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		read := &ResourceRead{store: f.SQLiteStore}
		defer read.Close()
		scope = context.WithValue(scope, workspaceReadKey{}, workspaceRead{database: f.db, reader: tx, workspace: w})
		got, err := read.readProjectSplitMilestones(scope, tx, w, want.ID, len(want.Milestones), false)
		if err != nil || len(got) != 2 {
			t.Fatalf("milestone snapshot: %v", err)
		}
		for i, m := range got {
			if m.ID != want.Milestones[i].ID || m.Name != want.Milestones[i].Name {
				t.Fatal("mixed old order and new values")
			}
		}
	}
	check(during, old)
	if !changed {
		t.Fatal("peer did not commit")
	}
	check(ctx, next)
}

func TestProjectSplitReadMilestonesSQLiteStorage(t *testing.T) {
	if journalScaleDatabaseConfig(t).Driver != "sqlite" {
		t.Skip("SQLite storage classes")
	}
	p := domain.Project{ID: "p", Milestones: []domain.ProjectMilestone{{ID: "first"}}}
	f := verifiedProjectFixture(t, p)
	ctx, w := t.Context(), f.data.Workspace.URLKey
	// Model preexisting mixed storage classes in a private copy. Never
	// send these malformed physical keys through the journal writer.
	for _, column := range []string{"workspace_key", "field", "record_key", "collection_order"} {
		t.Run(column, func(t *testing.T) {
			tx := milestoneRowsTx(t, f)
			defer tx.Rollback()
			if _, err := tx.ExecContext(ctx, "CREATE TEMP TABLE workspace_metadata_records AS SELECT * FROM main.workspace_metadata_records WHERE workspace_key=? AND field=?", w, projectMilestoneField); err != nil {
				t.Fatal(err)
			}
			expr := "CAST(" + column + " AS BLOB)"
			if column == "collection_order" {
				expr = "zeroblob(65536)"
			}
			res, err := tx.ExecContext(ctx, "UPDATE temp.workspace_metadata_records SET "+column+"="+expr)
			if err != nil {
				t.Fatal(err)
			}
			if n, err := res.RowsAffected(); err != nil || n != 1 {
				t.Fatal("malformed row missing", n, err)
			}
			owner := &ResourceRead{store: f.SQLiteStore}
			defer owner.Close()
			for _, count := range []int{0, 1} {
				got, err := owner.readProjectSplitMilestones(ctx, tx, w, p.ID, count, false)
				if got != nil || !errors.Is(err, errProjectMilestoneRow) {
					t.Fatalf("accepted BLOB with count %d: %v", count, err)
				}
			}
		})
	}
}
