//go:build loadtest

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
)

func TestLoadRigProjectSplitTarget(t *testing.T) {
	login := "flow:" + strings.Repeat("a", 32) + "@127.0.0.1:47633/"
	pg := "postgres://" + login + "flow_run?sslmode=disable"
	my := "mysql://" + login + "flow_run"
	for _, tc := range []struct {
		driver, url string
		ok          bool
	}{
		{"postgres", pg, true},
		{"mysql", my, true},
		{"postgres", my, false},
		{"sqlite", pg, false},
		{"mysql", my + "?database=flow_seed", false},
		{"postgres", pg + "&host=elsewhere", false},
		{"postgres", strings.Replace(pg, "flow_run", "flow_seed", 1), false},
		{"mysql", strings.Replace(my, "flow_run", "snapshot", 1), false},
		{"postgres", strings.Replace(pg, "127.0.0.1", "example.test", 1), false},
	} {
		if validSplitRigDatabase(DatabaseConfig{Driver: tc.driver, URL: tc.url}) != tc.ok {
			t.Fatalf("unexpected %s validation for %s", tc.driver, tc.url)
		}
	}
	run := LoadRigProjectRun{WorkspaceID: "w", ProjectID: "p"}
	if err := run.PrepareProjectSplit(t.Context(), DatabaseConfig{Driver: "postgres", URL: pg}, 5); !errors.Is(err, ErrMetadataRecordQuery) {
		t.Fatalf("missing marker: %v", err)
	}
	run.Marker = strings.Repeat("a", 32)
	for _, target := range []int{0, 3, 6} {
		if err := run.PrepareProjectSplit(t.Context(), DatabaseConfig{Driver: "postgres", URL: pg}, target); !errors.Is(err, ErrMetadataRecordQuery) {
			t.Fatalf("invalid phase %d: %v", target, err)
		}
	}
}

func TestLoadRigProjectSplitSequence(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, w := t.Context(), f.data.Workspace
	tx := projectSplitTx(t, f)
	p := domain.Project{ID: "rig", TeamIDs: []string{"team"}, Comments: []domain.Comment{{ID: "c", Body: "body"}}}
	journalScalePut(t, tx, w.URLKey, "projects", p.ID, p)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := advanceRigProjects(ctx, f.SQLiteStore, w.URLKey, w.ID, "absent", 4); err == nil {
		t.Fatal("missing project accepted")
	}
	initial, err := f.ProjectSplitStatus(ctx, w.URLKey, w.ID)
	if err != nil || initial != (ProjectSplitStatus{}) {
		t.Fatalf("advanced before fixture check: %+v, %v", initial, err)
	}
	if err := advanceRigProjects(ctx, f.SQLiteStore, w.URLKey, w.ID, p.ID, 4); err != nil {
		t.Fatal(err)
	}
	checkProjectCompactState(t, f, "")
	where, args := projectChildRowFilter(f.dialect, w.URLKey, projectCommentKind, p.ID, []string{"c"})
	var count int
	if err := f.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM workspace_content_records WHERE "+where, args...).Scan(&count); err != nil || count != 1 {
		t.Fatalf("backfilled comments=%d: %v", count, err)
	}
	if err := verifyRigProjects(ctx, f.SQLiteStore, w.URLKey, w.ID, p.ID, 5); err == nil {
		t.Fatal("mixed state certified for a phase 5 run")
	}
	if err := advanceRigProjects(ctx, f.SQLiteStore, w.URLKey, w.ID, p.ID, 5); err == nil {
		t.Fatal("reused clone accepted")
	}
}

func TestLoadRigProjectSplitFinal(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, w := t.Context(), f.data.Workspace
	tx := projectSplitTx(t, f)
	user := domain.User{ID: "rig-lead", DisplayName: "Project Lead"}
	journalScalePut(t, tx, w.URLKey, "users", user.ID, user)
	// Each compact batch consumes one parent. Force a second pass and
	// require the last parent to restore its display from the user directory.
	for i := range 17 {
		p := domain.Project{ID: fmt.Sprintf("rig-%02d", i), TeamIDs: []string{"team"}}
		if i == 16 {
			p.Lead, p.Creator = &user, &user
			p.Comments = []domain.Comment{{ID: "c", Body: "keep"}}
		}
		journalScalePut(t, tx, w.URLKey, "projects", p.ID, p)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	const id = "rig-16"
	if err := advanceRigProjects(ctx, f.SQLiteStore, w.URLKey, w.ID, id, 5); err != nil {
		t.Fatal(err)
	}
	status, err := f.ProjectSplitStatus(ctx, w.URLKey, w.ID)
	if err != nil || status != (ProjectSplitStatus{Phase: 5}) {
		t.Fatalf("final state %+v: %v", status, err)
	}
	raw := projectCompactData(t, f, id)
	if !bytes.Contains(raw, []byte("v2:")) || bytes.Contains(raw, []byte(user.DisplayName)) {
		t.Fatal("final parent still embeds display roles")
	}
	query := ProjectRecordQuery{Workspace: w.URLKey, Admin: true, Filters: []ProjectDirectoryFilter{{Field: "lead", Values: []string{user.ID}}}}
	page, err := f.ReadMetadataCatalogProjectPage(ctx, query, PageRequest{Limit: 1})
	if err != nil || len(page.Items) != 1 || page.Items[0].Key.ID != id {
		t.Fatalf("expected one catalog result for the lead: %v", err)
	}
	var restored domain.Project
	if err := json.Unmarshal(page.Items[0].Data, &restored); err != nil ||
		restored.Lead == nil || restored.Lead.DisplayName != user.DisplayName ||
		restored.Creator == nil || restored.Creator.DisplayName != user.DisplayName {
		t.Fatalf("display roles missing from final catalog: %v", err)
	}
}

func TestLoadRigProjectSplitInterruptedCompact(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, w := t.Context(), f.data.Workspace
	tx := projectSplitTx(t, f)
	p := domain.Project{ID: "interrupted"}
	journalScalePut(t, tx, w.URLKey, "projects", p.ID, p)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	stopping, cancel := context.WithCancel(ctx)
	defer cancel()
	probe := WithSQLStatementObserver(stopping, func(q string) {
		if strings.HasPrefix(q, "UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field=? AND record_key=?") {
			cancel()
		}
	})
	if err := advanceRigProjects(probe, f.SQLiteStore, w.URLKey, w.ID, p.ID, 5); err == nil || stopping.Err() == nil {
		t.Fatalf("interrupted compact pass must fail preparation: %v", err)
	}
	checkProjectCompactState(t, f, "")
	if err := verifyRigProjects(ctx, f.SQLiteStore, w.URLKey, w.ID, p.ID, 5); err == nil {
		t.Fatal("interrupted compact pass certified as final")
	}
}
