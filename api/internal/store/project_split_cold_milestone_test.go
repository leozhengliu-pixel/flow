package store

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestProjectSplitColdMilestonePage(t *testing.T) {
	projects := make([]domain.Project, coldProgressPageKeys)
	keys := make([]string, len(projects))
	for i := range projects {
		id := fmt.Sprintf("p%02d", i)
		keys[len(keys)-1-i] = id
		projects[i] = domain.Project{ID: id, Milestones: []domain.ProjectMilestone{{ID: "same", Name: id}}}
	}
	f := projectCompactFixture(t, projects...)
	ctx, w := t.Context(), f.data.Workspace
	pass, err := f.runProjectCompactPass(ctx, w.URLKey, w.ID, len(keys)+1, time.Millisecond)
	if err != nil || pass.written != len(keys) {
		t.Fatalf("compact %+v err=%v", pass, err)
	}
	splitDetailCompactPhase(t, f, projectSplitComplete)
	view := scaleResidentProbe(f.SQLiteStore)
	run := func(batch bool, want error) ([]domain.Project, int) {
		t.Helper()
		tx, err := f.db.BeginTx(ctx, metadataReadOptions(f.dialect))
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		tx.repeatableRead = true
		calls := 0
		read := WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
			if !strings.Contains(q, " FROM workspace_metadata_records WHERE ") {
				return
			}
			for _, v := range args {
				if v == projectMilestoneField {
					calls++
					break
				}
			}
		})
		r := metadataLogicalRecovery{ctx: read, store: view, workspace: w.URLKey, tx: tx}
		var out []domain.Project
		appendProject := func(v reflect.Value) error {
			out = append(out, v.Interface().(domain.Project))
			return nil
		}
		if batch {
			err = r.coldProjectPage(projectSplitComplete, keys, appendProject)
		} else {
			for _, key := range keys {
				if err = r.coldProject(projectSplitComplete, key, nil, appendProject); err != nil {
					break
				}
			}
		}
		if !errors.Is(err, want) || view.MetadataWorkUsedForTesting() != 0 {
			t.Fatalf("batch=%t err=%v retained=%d", batch, err, view.MetadataWorkUsedForTesting())
		}
		return out, calls
	}
	before, points := run(false, nil)
	after, pages := run(true, nil)
	t.Logf("parents=%d milestone queries=%d -> %d", len(keys), points, pages)
	if len(before) != len(keys) || !reflect.DeepEqual(before, after) || points != 2*len(keys) || pages != 1 {
		t.Fatal("unexpected expansion or query count")
	}
	parent := keys[1]
	tx := projectSplitTx(t, f)
	if err := f.writeProjectMilestoneRow(ctx, tx, w.URLKey, parent, &domain.ProjectMilestone{ID: "extra"}, 1); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	before, _ = run(false, errProjectMilestoneRow)
	after, _ = run(true, errProjectMilestoneRow)
	if len(before) != 1 || !reflect.DeepEqual(before, after) {
		t.Fatal("overflow changed the prefix before refusal")
	}
}

func TestProjectSplitColdMilestoneExceptions(t *testing.T) {
	projects := []domain.Project{
		{ID: "digest", Milestones: []domain.ProjectMilestone{{ID: strings.Repeat("x", 191)}}},
		{ID: "empty", Milestones: []domain.ProjectMilestone{}},
		{ID: "large", Milestones: []domain.ProjectMilestone{{ID: "big", Name: strings.Repeat("z", 2000)}}},
		{ID: "none"},
		{ID: "one", Milestones: []domain.ProjectMilestone{{ID: "small"}}},
		{ID: "two", Milestones: []domain.ProjectMilestone{{ID: "second"}, {ID: "first"}}},
	}
	f := projectCompactFixture(t, projects...)
	ctx, w := t.Context(), f.data.Workspace
	pass, err := f.runProjectCompactPass(ctx, w.URLKey, w.ID, len(projects)+1, time.Millisecond)
	if err != nil || pass.written != len(projects) {
		t.Fatalf("compact %+v err=%v", pass, err)
	}
	splitDetailCompactPhase(t, f, projectSplitComplete)
	view := scaleResidentProbe(f.SQLiteStore)
	tx, err := f.db.BeginTx(ctx, metadataReadOptions(f.dialect))
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	tx.repeatableRead = true
	ids := make([]string, len(projects))
	for i := range projects {
		ids[i] = projects[i].ID
	}
	r := metadataLogicalRecovery{store: view, ctx: ctx, workspace: w.URLKey, tx: tx}
	page, err := r.coldProgressRows(projectSplitComplete, ids)
	if err != nil || page == nil {
		t.Fatal("progress page", err)
	}
	defer page.close()
	restore := view.SetMetadataWorkLimitForTesting(coldProgressPageWork + coldMilestoneWork - 1)
	err = page.loadMilestones(&r, ids)
	restore()
	if err != nil || page.milestones.entries != nil {
		t.Fatal("made an uncharged page", err)
	}
	if err := page.loadMilestones(&r, ids); err != nil {
		t.Fatal(err)
	}
	for _, p := range projects {
		_, hit := page.milestone(tx, w.URLKey, p.ID, len(p.Milestones))
		if hit != (p.ID == "none" || p.ID == "empty" || p.ID == "one") {
			t.Fatalf("project=%s hit=%t", p.ID, hit)
		}
		owner := &ResourceRead{store: view}
		got, err := owner.readProjectSplitMilestonePage(ctx, tx, w.URLKey, p.ID, len(p.Milestones), p.Milestones == nil, page)
		owner.Close()
		if err != nil || !reflect.DeepEqual(got, p.Milestones) {
			t.Fatalf("project=%s changed, err=%v", p.ID, err)
		}
	}
	for _, tc := range []struct {
		tx     *sqlTx
		ws, id string
		count  int
	}{
		{tx, w.URLKey, "one", 0},
		{tx, w.URLKey, "none", 1},
		{tx, "other", "one", 1},
		{&sqlTx{repeatableRead: true}, w.URLKey, "one", 1},
	} {
		if _, ok := page.milestone(tc.tx, tc.ws, tc.id, tc.count); ok {
			t.Fatal("accepted mismatched parent or transaction")
		}
	}
	page.close()
	if view.MetadataWorkUsedForTesting() != 0 || page.milestones.entries != nil {
		t.Fatal("retained milestone page")
	}
}
