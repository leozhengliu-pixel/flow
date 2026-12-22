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

func TestProjectSplitExactSnapshot(t *testing.T) {
	p := domain.Project{
		ID:                   "p",
		Comments:             []domain.Comment{{ID: "comment"}},
		DescriptionRevisions: []domain.ProjectDescriptionRevision{{ID: "revision"}},
		Milestones:           []domain.ProjectMilestone{{ID: "milestone"}},
		ProgressHistory:      []domain.ProjectProgressHistoryPoint{{Value: 7}},
	}
	f := verifiedProjectFixture(t, p)
	ctx, w := t.Context(), f.data.Workspace
	view := scaleResidentProbe(f.SQLiteStore)
	check := func(t *testing.T, ctx context.Context, want error) {
		t.Helper()
		head := scaleHead(t, f)
		err := view.verifyProjectSplitExact(ctx, w.URLKey, w.ID, p.ID)
		if !errors.Is(err, want) || view.MetadataWorkUsedForTesting() != 0 || scaleHead(t, f) != head {
			t.Fatalf("want=%v err=%v held=%d", want, err, view.MetadataWorkUsedForTesting())
		}
	}
	check(t, ctx, nil)
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	check(t, canceled, context.Canceled)
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	put := func(t *testing.T, data []byte) {
		t.Helper()
		tx := projectSplitTx(t, f)
		journalScalePut(t, tx, w.URLKey, "projects", p.ID, json.RawMessage(data))
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	for _, key := range []string{"comments", "descriptionRevisions", "milestones", "progressHistory"} {
		t.Run(key, func(t *testing.T) {
			prefix := []byte(`"` + key + `":[{`)
			if bytes.Count(raw, prefix) != 1 {
				t.Fatal("fixture missing collection")
			}
			put(t, bytes.Replace(raw, prefix, append(bytes.Clone(prefix), []byte(`"future":null,`)...), 1))
			if err := f.verifyProjectSplitSnapshot(ctx, w.URLKey, w.ID, p.ID, true); err != nil {
				t.Fatalf("typed control: %v", err)
			}
			check(t, ctx, errProjectSplitMismatch)
		})
	}
	put(t, raw)
	check(t, ctx, nil)
	tx := projectSplitTx(t, f)
	if _, err := tx.ExecContext(ctx, "UPDATE workspace_content_records SET owner_id=? WHERE workspace_key=? AND kind=? AND resource_id=? AND id=?", "other", w.URLKey, projectCommentKind, p.ID, "comment"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	check(t, ctx, errProjectSplitMismatch)
}

// Commit a parent-only change while the first proof is comparing children.
// Both versions decode identically. Only the second snapshot may reject it.
func TestProjectSplitExactSnapshotRace(t *testing.T) {
	if journalScaleDatabaseConfig(t).Driver == "sqlite" {
		t.Skip("requires independent database connections")
	}
	p := domain.Project{ID: "p", Comments: []domain.Comment{{ID: "one"}}}
	f := verifiedProjectFixture(t, p)
	ctx, w := t.Context(), f.data.Workspace
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	old := []byte(`"comments":[{`)
	changed := false
	probe := WithSQLStatementObserver(ctx, func(q string) {
		if changed || !strings.HasPrefix(q, "SELECT COUNT(*) FROM (SELECT 1 FROM workspace_content_records") {
			return
		}
		changed = true
		next := bytes.Replace(raw, old, []byte(`"comments":[{"future":true,`), 1)
		tx := projectSplitTx(t, f)
		journalScalePut(t, tx, w.URLKey, "projects", p.ID, json.RawMessage(next))
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	})
	if err := f.verifyProjectSplitExact(probe, w.URLKey, w.ID, p.ID); err != nil || !changed {
		t.Fatalf("mixed snapshots changed=%v err=%v", changed, err)
	}
	if err := f.verifyProjectSplitExact(ctx, w.URLKey, w.ID, p.ID); !errors.Is(err, errProjectSplitMismatch) {
		t.Fatalf("missed next snapshot: %v", err)
	}
}

func TestProjectSplitExactHeaderSnapshot(t *testing.T) {
	ctx := t.Context()
	p := domain.Project{ID: "p", Comments: []domain.Comment{}, Milestones: []domain.ProjectMilestone{{ID: "first"}}}
	f := verifiedProjectFixture(t, p)
	w := f.data.Workspace
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	view := scaleResidentProbe(f.SQLiteStore)
	var escaped strings.Builder
	for _, r := range "inProgressScopeHistory" {
		fmt.Fprintf(&escaped, "\\u%04x", r)
	}
	for _, extra := range []string{"", `"summary":"extra",`, `"unknownHeader":true,`, `"` + escaped.String() + `":null,`} {
		tx := projectSplitTx(t, f)
		journalScalePut(t, tx, w.URLKey, "projects", p.ID, json.RawMessage(append([]byte("{"+extra), raw[1:]...)))
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		head := scaleHead(t, f)
		err := view.verifyProjectSplitExact(ctx, w.URLKey, w.ID, p.ID)
		if extra == "" && err != nil || extra != "" && !errors.Is(err, errProjectSplitMismatch) || view.MetadataWorkUsedForTesting() != 0 || scaleHead(t, f) != head {
			t.Errorf("extra=%q err=%v held=%d", extra, err, view.MetadataWorkUsedForTesting())
		}
	}
}
