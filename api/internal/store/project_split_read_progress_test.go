package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func splitWindowOwner(t *testing.T, f scaleFixture) *ResourceRead {
	t.Helper()
	owner := &ResourceRead{store: scaleResidentProbe(f.SQLiteStore)}
	t.Cleanup(owner.Close)
	if err := owner.reserve(t.Context(), 2<<20); err != nil {
		t.Fatal(err)
	}
	return owner
}

func TestProjectSplitReadProgress(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, w := t.Context(), f.data.Workspace.URLKey
	start := time.Date(2021, 1, 1, 0, 0, 0, 0, time.UTC)
	points := make([]domain.ProjectProgressHistoryPoint, 14)
	for i := range points {
		points[i] = domain.ProjectProgressHistoryPoint{Date: start.AddDate(0, 0, 7*i), Value: float64(i), ScopeCount: i + 5, StartedIssueCount: i}
	}
	projects := []domain.Project{
		{ID: "a", IssueCountHistory: points[:10], ScopeHistory: []domain.ProjectProgressHistoryPoint{}, InProgressScopeHistory: points[8:], ProgressHistory: points},
		{ID: "A", IssueCountHistory: points[:2], ProgressHistory: []domain.ProjectProgressHistoryPoint{points[0], points[8], points[13]}, ProgressHistoryCompact: true},
		{ID: strings.Repeat("<", 191)},
	}
	for _, p := range projects {
		tx := projectSplitTx(t, f)
		if err := f.writeProjectSplitProgress(ctx, tx, w, nil, &p); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	tx, err := f.db.BeginTx(ctx, metadataReadOptions(f.dialect))
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	owner := splitWindowOwner(t, f)
	for _, p := range projects {
		raw, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		for _, window := range []ProjectProgressWindow{{Limit: 3}, {From: points[3].Date, Before: points[11].Date, To: points[10].Date, Limit: 2}, {Limit: ProjectProgressMaxPage}} {
			want, got := newProgressWindowPage(window), newProgressWindowPage(window)
			if err := want.readJSON(ctx, bytes.NewReader(raw), int64(len(raw))); err != nil {
				t.Fatal(err)
			}
			queries := 0
			probe := WithSQLStatementObserver(ctx, func(q string) {
				queries++
				if !strings.Contains(q, " FROM workspace_content_records WHERE ") || strings.Contains(q, "FOR UPDATE") || strings.Contains(q, "FOR SHARE") {
					t.Errorf("unexpected query %s", q)
				}
			})
			if err := owner.readProjectSplitWindow(probe, tx, w, p.ID, got); err != nil || queries != 1 || !reflect.DeepEqual(got.history(), want.history()) {
				t.Fatalf("project %q, queries %d: %v", p.ID, queries, err)
			}
		}
	}
}

func TestProjectSplitReadProgressCorruption(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, w := t.Context(), f.data.Workspace.URLKey
	p := domain.Project{ID: "p", ProgressHistory: []domain.ProjectProgressHistoryPoint{{Value: 7}}, ProgressHistoryCompact: true}
	raw, err := json.Marshal(projectSplitProgressImage(&p))
	if err != nil {
		t.Fatal(err)
	}
	change := func(old, next string) []byte {
		if !strings.Contains(string(raw), old) {
			t.Fatalf("missing marker %s", old)
		}
		return bytes.Replace(raw, []byte(old), []byte(next), 1)
	}
	for _, tc := range []struct {
		name string
		data []byte
	}{
		{"missing", nil}, {"extra", nil}, {"version", nil}, {"index", nil},
		{"id", change(projectProgressRowID(p.ID), "other")},
		{"project", change(`"projectId":"p"`, `"projectId":"q"`)},
		{"missing series", change(`"scopeHistory":null,`, "")},
		{"duplicate", change(`"scopeHistory":null`, `"scopeHistory":null,"scopeHistory":[]`)},
		{"unknown", change(`"scopeHistory":null`, `"scopeHistory":null,"other":[]`)},
		{"missing flag", change(`,"_flowProgressCompact":true`, "")},
		{"null flag", change(`"_flowProgressCompact":true`, `"_flowProgressCompact":null`)},
		{"wrong shape", change(`"scopeHistory":null`, `"scopeHistory":{}`)},
		{"ignored compact point", change(`"scopeHistory":null`, `"scopeHistory":[null]`)},
		{"missing value", change(`,"value":7`, "")},
		{"empty compact", change(`"progressHistory":[{"date":"0001-01-01T00:00:00Z","value":7}]`, `"progressHistory":[]`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tx := projectSplitTx(t, f)
			defer tx.Rollback()
			if tc.name != "missing" {
				if err := f.writeProjectSplitProgress(ctx, tx, w, nil, &p); err != nil {
					t.Fatal(err)
				}
			}
			where, args := projectSplitProgressFilter(tx, w, p.ID)
			var err error
			switch tc.name {
			case "missing":
				journalScalePut(t, tx, w, "projects", p.ID, p)
			case "extra":
				row := projectSplitProgressImage(&p)
				row.ID = "other"
				err = writeContentRecord(ctx, tx, w, projectProgressKind, p.ID, row)
			case "version":
				_, err = tx.ExecContext(ctx, "UPDATE workspace_content_records SET record_version=0 WHERE "+where, args...)
			case "index":
				_, err = tx.ExecContext(ctx, "UPDATE workspace_content_records SET owner_id='wrong' WHERE "+where, args...)
			default:
				_, err = tx.ExecContext(ctx, "UPDATE workspace_content_records SET data=? WHERE "+where, append([]any{tc.data}, args...)...)
			}
			if err != nil {
				t.Fatal(err)
			}
			owner := splitWindowOwner(t, f)
			page := newProgressWindowPage(ProjectProgressWindow{Limit: 1})
			if err := owner.readProjectSplitWindow(ctx, tx, w, p.ID, page); !errors.Is(err, errProjectSplitProgress) || !reflect.DeepEqual(page, newProgressWindowPage(page.window)) {
				t.Fatalf("corruption escaped: %v", err)
			}
		})
	}
}

func TestProjectSplitReadProgressChunks(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, w := t.Context(), f.data.Workspace.URLKey
	p := domain.Project{ID: "large", ProgressHistory: make([]domain.ProjectProgressHistoryPoint, 7000)}
	start := time.Date(1990, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := range p.ProgressHistory {
		p.ProgressHistory[i] = domain.ProjectProgressHistoryPoint{Date: start.AddDate(0, 0, i), Value: float64(i)}
	}
	raw, err := json.Marshal(projectSplitProgressImage(&p))
	if err != nil || len(raw) <= MetadataRecordPageMaxBytes {
		t.Fatalf("expected a chunked row: %v", err)
	}
	seed := projectSplitTx(t, f)
	if err := f.writeProjectSplitProgress(ctx, seed, w, nil, &p); err != nil {
		t.Fatal(err)
	}
	if err := seed.Commit(); err != nil {
		t.Fatal(err)
	}
	window := ProjectProgressWindow{Limit: 3}
	for _, cancelAt := range []int{2, 0} {
		tx, err := f.db.BeginTx(ctx, metadataReadOptions(f.dialect))
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		owner := splitWindowOwner(t, f)
		disk := metadataLogicalDiskUsed.Load()
		chunks := 0
		scoped, cancel := context.WithCancel(ctx)
		defer cancel()
		probe := WithSQLStatementObserver(scoped, func(q string) {
			if strings.HasPrefix(q, "SELECT SUBSTR(") {
				chunks++
				if chunks == cancelAt {
					cancel()
				}
			}
		})
		page := newProgressWindowPage(window)
		err = owner.readProjectSplitWindow(probe, tx, w, p.ID, page)
		if cancelAt > 0 {
			if err == nil || scoped.Err() == nil || !reflect.DeepEqual(page, newProgressWindowPage(window)) {
				t.Fatalf("cancellation returned partial data: %v", err)
			}
		} else {
			want := newProgressWindowPage(window)
			for _, pt := range p.ProgressHistory {
				want.append(4, pt)
			}
			if err != nil || chunks != canonicalMetadataReadQueries(int64(len(raw))) || !reflect.DeepEqual(page.history(), want.history()) {
				t.Fatalf("large window mismatch %d: %v", chunks, err)
			}
		}
		if owner.store.MetadataWorkPeakForTesting() > 5<<20 || owner.store.MetadataWorkUsedForTesting() != 2<<20 || metadataLogicalDiskUsed.Load() != disk {
			t.Fatal("unexpected progress work or leaked temporary file")
		}
		owner.Close()
		_ = tx.Rollback()
	}
}

// An equal-length replacement after the first piece cannot be detected by
// checking sizes. The pinned snapshot must protect all subsequent chunks.
func TestProjectSplitReadProgressSnapshot(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, w := t.Context(), f.data.Workspace.URLKey
	makeProject := func(value float64) domain.Project {
		p := domain.Project{ID: "p", ProgressHistory: make([]domain.ProjectProgressHistoryPoint, 6500)}
		for i := range p.ProgressHistory {
			p.ProgressHistory[i] = domain.ProjectProgressHistoryPoint{Value: value}
		}
		return p
	}
	old, next := makeProject(3), makeProject(5)
	seed := projectSplitTx(t, f)
	if err := f.writeProjectSplitProgress(ctx, seed, w, nil, &old); err != nil {
		t.Fatal(err)
	}
	if err := seed.Commit(); err != nil {
		t.Fatal(err)
	}
	chunks := 0
	during := WithSQLStatementObserver(ctx, func(q string) {
		if !strings.HasPrefix(q, "SELECT SUBSTR(") {
			return
		}
		chunks++
		if chunks != 2 {
			return
		}
		tx := projectSplitTx(t, f)
		if err := f.writeProjectSplitProgress(ctx, tx, w, &old, &next); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	})
	check := func(scope context.Context, want float64) {
		t.Helper()
		tx, err := f.db.BeginTx(ctx, metadataReadOptions(f.dialect))
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		owner := splitWindowOwner(t, f)
		defer owner.Close()
		scope = context.WithValue(scope, workspaceReadKey{}, workspaceRead{database: f.db, workspace: w, reader: tx})
		page := newProgressWindowPage(ProjectProgressWindow{Limit: 1})
		if err := owner.readProjectSplitWindow(scope, tx, "other", old.ID, page); !errors.Is(err, ErrResourceAccessChanged) {
			t.Fatal("wrong scope accepted", err)
		}
		if err := owner.readProjectSplitWindow(scope, tx, w, old.ID, page); err != nil {
			t.Fatal(err)
		}
		history := page.history().ProgressHistory
		if len(history) != 1 || history[0].Value != want {
			t.Fatalf("mixed snapshot, expected %v", want)
		}
	}
	check(during, 3)
	if chunks < 2 {
		t.Fatal("did not replace history in flight")
	}
	check(ctx, 5)
}
