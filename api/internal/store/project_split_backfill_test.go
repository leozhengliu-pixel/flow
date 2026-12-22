package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

// Populate old parent rows directly. A dual-writing fixture would hide a
// missing backfill by already having all the keys when the batch starts.
func projectBackfillFixture(t *testing.T, projects ...domain.Project) scaleFixture {
	t.Helper()
	f := journalScaleDatabase(t)
	tx := projectSplitTx(t, f)
	ctx, w := t.Context(), f.data.Workspace
	for _, p := range projects {
		journalScalePut(t, tx, w.URLKey, "projects", p.ID, p)
	}
	dual := projectSplitState{phase: projectSplitDualWrite}
	if err := tx.advanceProjectSplitState(ctx, w.ID, projectSplitState{}, dual); err != nil {
		t.Fatal(err)
	}
	if err := tx.advanceProjectSplitState(ctx, w.ID, dual, projectSplitState{phase: projectSplitBackfill}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return f
}

func TestProjectSplitBackfillResume(t *testing.T) {
	// One child key shared by all three kinds is legal. Timestamps cannot
	// determine the order. A sparse, previously written suffix already exists.
	a := domain.Project{ID: "A", Comments: []domain.Comment{{ID: "one"}, {ID: "two"}, {ID: "three"}},
		DescriptionRevisions: []domain.ProjectDescriptionRevision{{ID: "one"}, {ID: "two"}},
		Milestones:           []domain.ProjectMilestone{{ID: "one"}, {ID: "two", ProjectID: "A"}}}
	b := domain.Project{ID: "a", Comments: []domain.Comment{{ID: "other"}}}
	c := domain.Project{ID: "中"}
	f := projectBackfillFixture(t, c, b, a)
	ctx, w := t.Context(), f.data.Workspace
	tx := projectSplitTx(t, f)
	before := domain.Project{ID: a.ID}
	part := domain.Project{ID: a.ID, Comments: a.Comments[2:]}
	if err := f.writeProjectChildSpan(ctx, tx, w.URLKey, &before, &part, "two", ""); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	head := scaleHead(t, f)
	first, err := f.backfillProjectSplit(ctx, w.URLKey, w.ID, 1)
	if err != nil || first.checkpoint != "A" || first.completed != 1 || first.written != 7 || first.exhausted {
		t.Fatalf("first batch %+v err=%v", first, err)
	}
	checkProjectChildRows(t, f, a)
	checkProjectSplitProgress(t, f, a)
	assertMilestoneRows(t, f, a)
	checkProjectChildRows(t, f, domain.Project{ID: b.ID})
	page, err := f.ReadCommittedChanges(ctx, w.ID, head, 10, MetadataRecordPageMaxBytes)
	if err != nil || page.ResyncRequired || len(page.Transactions) != 1 || len(page.Transactions[0].Records) != 7 {
		t.Fatalf("lost or rewrote keys: %v", err)
	}
	second, err := f.backfillProjectSplit(ctx, w.URLKey, w.ID, 2)
	if err != nil || second.checkpoint != c.ID || second.completed != 2 || second.written != 3 {
		t.Fatalf("second batch %+v err=%v", second, err)
	}
	checkProjectChildRows(t, f, b)
	checkProjectSplitProgress(t, f, b)
	checkProjectSplitProgress(t, f, c)
	head = scaleHead(t, f)
	for range 2 {
		done, err := f.backfillProjectSplit(ctx, w.URLKey, w.ID, 1)
		if err != nil || !done.exhausted || done.checkpoint != c.ID || done.written != 0 || scaleHead(t, f) != head {
			t.Fatalf("repeated scan %+v err=%v", done, err)
		}
	}
	if state, err := readProjectSplitState(ctx, f.db, w.ID); err != nil || state != (projectSplitState{projectSplitBackfill, c.ID}) {
		t.Fatalf("unexpected phase or checkpoint %+v err=%v", state, err)
	}
}

func TestProjectSplitBackfillJournalSlices(t *testing.T) {
	// The HTML escapes grow again when the journal embeds the JSON pair.
	// These fit the row cap but not the byte cap.
	p := domain.Project{ID: "slice"}
	for i := range 90 {
		id := fmt.Sprintf("%03d%s", i, strings.Repeat("<", 158))
		p.Comments = append(p.Comments, domain.Comment{ID: id})
		p.DescriptionRevisions = append(p.DescriptionRevisions, domain.ProjectDescriptionRevision{ID: id})
	}
	f := projectBackfillFixture(t, p)
	ctx, w := t.Context(), f.data.Workspace
	total := 0
	for attempt := range 12 {
		head := scaleHead(t, f)
		page, err := f.backfillProjectSplit(ctx, w.URLKey, w.ID, 1)
		if err != nil || page.written == 0 || page.journalBytes > recordJournalMaxBytes-1024 {
			t.Fatalf("batch %d %+v err=%v", attempt, page, err)
		}
		total += page.written
		log, err := f.ReadCommittedChanges(ctx, w.ID, head, 10, MetadataRecordPageMaxBytes)
		if err != nil || log.ResyncRequired || log.HasMore || len(log.Transactions) != 1 || len(log.Transactions[0].Invalidations) != 0 || len(log.Transactions[0].Records) != page.written || committedChangeJSONBytes(log.Transactions[0]) > recordJournalMaxBytes {
			t.Fatalf("missing or oversized journal at batch %d: %v", attempt, err)
		}
		if page.completed != 0 {
			if attempt == 0 || total != 181 || page.checkpoint != p.ID {
				t.Fatalf("premature checkpoint or duplicate writes at batch %d total %d", attempt, total)
			}
			checkProjectChildRows(t, f, p)
			return
		}
		if page.checkpoint != "" || total >= 181 {
			t.Fatal("advanced past incomplete project")
		}
	}
	t.Fatal("failed to finish bounded slices")
}

func TestProjectSplitBackfillRollback(t *testing.T) {
	a := domain.Project{ID: "a", Comments: []domain.Comment{{ID: "child"}}}
	b := domain.Project{ID: "b", Comments: []domain.Comment{{ID: "dup"}, {ID: "dup"}}}
	f := projectBackfillFixture(t, a, b)
	ctx, w := t.Context(), f.data.Workspace
	head := scaleHead(t, f)
	if _, err := f.backfillProjectSplit(ctx, w.URLKey, w.ID, 2); !errors.Is(err, errProjectChildRows) {
		t.Fatalf("invalid child accepted: %v", err)
	}
	checkProjectChildRows(t, f, domain.Project{ID: a.ID})
	if _, err := f.backfillProjectSplit(ctx, w.URLKey, w.ID+"-reused", 1); !errors.Is(err, ErrConcurrentWrite) {
		t.Fatalf("reused workspace key: %v", err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	defer cancel()
	observed := WithSQLStatementObserver(cancelled, func(q string) {
		if strings.HasPrefix(q, "UPDATE project_split_state SET") {
			cancel()
		}
	})
	if _, err := f.backfillProjectSplit(observed, w.URLKey, w.ID, 1); err == nil || cancelled.Err() == nil {
		t.Fatalf("did not cancel at checkpoint: %v", err)
	}
	checkProjectChildRows(t, f, domain.Project{ID: a.ID})
	if state, err := readProjectSplitState(ctx, f.db, w.ID); err != nil || state.checkpoint != "" || scaleHead(t, f) != head {
		t.Fatalf("rolled back progress %+v err=%v", state, err)
	}
	if _, err := f.backfillProjectSplit(ctx, w.URLKey, w.ID, 1); err != nil {
		t.Fatal(err)
	}
	checkProjectChildRows(t, f, a)
}

func TestProjectSplitBackfillParentLimit(t *testing.T) {
	a := domain.Project{ID: "a", Comments: []domain.Comment{{ID: "small"}}}
	b := domain.Project{ID: "b", Description: strings.Repeat("x", projectSplitBatchBytes)}
	f := projectBackfillFixture(t, a, b)
	ctx, w := t.Context(), f.data.Workspace
	page, err := f.backfillProjectSplit(ctx, w.URLKey, w.ID, 2)
	if err != nil || page.completed != 1 || page.checkpoint != "a" || page.parentBytes >= projectSplitBatchBytes {
		t.Fatalf("failed to stop before oversized row %+v err=%v", page, err)
	}
	if _, err = f.backfillProjectSplit(ctx, w.URLKey, w.ID, 2); !errors.Is(err, ErrMetadataWorkBudget) {
		t.Fatalf("oversized row error %v", err)
	}
	if state, err := readProjectSplitState(ctx, f.db, w.ID); err != nil || state.checkpoint != "a" {
		t.Fatalf("advanced past oversized row %+v err=%v", state, err)
	}
}

func TestProjectSplitBackfillConcurrentParent(t *testing.T) {
	if journalScaleDatabaseConfig(t).Driver == "sqlite" {
		t.Skip("requires independent row locks")
	}
	p := domain.Project{ID: "p", Comments: []domain.Comment{{ID: "old"}}}
	f := projectBackfillFixture(t, p)
	ctx, w := t.Context(), f.data.Workspace
	peer := projectSplitTx(t, f)
	var key string
	if err := peer.QueryRowContext(ctx, "SELECT record_key FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND record_key=? FOR UPDATE", w.URLKey, p.ID).Scan(&key); err != nil {
		t.Fatal(err)
	}
	if _, err := f.backfillProjectSplit(ctx, w.URLKey, w.ID, 1); !errors.Is(err, ErrConcurrentWrite) {
		t.Fatalf("locked parent skipped or copied: %v", err)
	}
	if err := peer.Rollback(); err != nil {
		t.Fatal(err)
	}
	// Recreate between candidate selection and acquiring the parent fence.
	recreated := domain.Project{ID: p.ID, Comments: []domain.Comment{{ID: "new"}}}
	replaced := false
	probe := WithSQLStatementObserver(ctx, func(query string) {
		if !replaced && strings.HasPrefix(query, "SELECT LENGTH(data) FROM workspace_metadata_records WHERE workspace_key=? AND field='projects'") {
			replaced = true
			tx := projectSplitTx(t, f)
			if _, err := tx.ExecContext(ctx, "DELETE FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND record_key=?", w.URLKey, p.ID); err != nil {
				t.Fatal(err)
			}
			journalScalePut(t, tx, w.URLKey, "projects", p.ID, recreated)
			if err := f.writeProjectSplitProgress(ctx, tx, w.URLKey, nil, &recreated); err != nil {
				t.Fatal(err)
			}
			if err := f.writeProjectChildRows(ctx, tx, w.URLKey, nil, &recreated); err != nil {
				t.Fatal(err)
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
		}
	})
	batch, err := f.backfillProjectSplit(probe, w.URLKey, w.ID, 1)
	if !replaced || err != nil || batch.written != 0 || batch.checkpoint != p.ID {
		t.Fatalf("recreated=%v batch %+v err=%v", replaced, batch, err)
	}
	checkProjectChildRows(t, f, recreated)
}

func TestProjectSplitBackfillPartialPhaseChange(t *testing.T) {
	if journalScaleDatabaseConfig(t).Driver == "sqlite" {
		t.Skip("requires independent row locks")
	}
	p := domain.Project{ID: "p"}
	for i := range projectSplitBatchRows + 1 {
		p.Comments = append(p.Comments, domain.Comment{ID: fmt.Sprint(i)})
	}
	f := projectBackfillFixture(t, p)
	ctx, w := t.Context(), f.data.Workspace
	switched := false
	probe := WithSQLStatementObserver(ctx, func(query string) {
		if !switched && strings.HasPrefix(query, "INSERT INTO workspace_content_records") {
			switched = true
			tx := projectSplitTx(t, f)
			if err := tx.advanceProjectSplitState(ctx, w.ID, projectSplitState{phase: projectSplitBackfill}, projectSplitState{phase: projectSplitReadRows}); err != nil {
				t.Fatal(err)
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
		}
	})
	head := scaleHead(t, f)
	if _, err := f.backfillProjectSplit(probe, w.URLKey, w.ID, 1); !switched || !errors.Is(err, ErrConcurrentWrite) {
		t.Fatalf("switched=%v err=%v", switched, err)
	}
	checkProjectChildRows(t, f, domain.Project{ID: p.ID})
	if head != scaleHead(t, f) {
		t.Fatal("partial page committed after phase changed")
	}
}

func TestProjectSplitBackfillMilestonePages(t *testing.T) {
	p := domain.Project{ID: "m"}
	for i := range MetadataRecordBatchMaxKeys + 2 {
		p.Milestones = append(p.Milestones, domain.ProjectMilestone{ID: fmt.Sprint(i)})
	}
	p.Milestones[3].ID = strings.Repeat("中", 63)
	f := projectBackfillFixture(t, p)
	w := f.data.Workspace
	tx := projectSplitTx(t, f)
	if err := f.writeProjectSplitProgress(t.Context(), tx, w.URLKey, nil, &p); err != nil {
		t.Fatal(err)
	}
	if err := f.writeProjectMilestoneRows(t.Context(), tx, w.URLKey, nil, &p); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	head := scaleHead(t, f)
	reads := 0
	ctx := WithSQLStatementObserver(t.Context(), func(q string) {
		if strings.Contains(q, "FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND record_key") {
			reads++
		}
	})
	batch, err := f.backfillProjectSplit(ctx, w.URLKey, w.ID, 1)
	if err != nil || reads != 2 || batch.written != 0 || batch.completed != 1 || head != scaleHead(t, f) {
		t.Fatalf("milestone pages %d batch %+v err=%v", reads, batch, err)
	}
}

func TestProjectSplitBackfillMilestoneCollision(t *testing.T) {
	p := domain.Project{ID: "long-project", Milestones: []domain.ProjectMilestone{{ID: strings.Repeat("x", 190)}}}
	f := projectBackfillFixture(t, p)
	w := f.data.Workspace
	key := projectMilestoneKey(p.ID, p.Milestones[0].ID)
	tx := projectSplitTx(t, f)
	journalScalePut(t, tx, w.URLKey, key.Kind, key.ID, projectMilestoneRow{"different", p.Milestones[0]})
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := f.backfillProjectSplit(t.Context(), w.URLKey, w.ID, 1); !errors.Is(err, errProjectMilestoneRow) {
		t.Fatalf("long milestone collision: %v", err)
	}
}
