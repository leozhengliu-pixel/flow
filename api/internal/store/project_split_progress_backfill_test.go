package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

func TestProjectSplitProgressBackfillEmptySingleton(t *testing.T) {
	p := domain.Project{ID: "empty"}
	f := projectBackfillFixture(t, p)
	ctx, w := t.Context(), f.data.Workspace
	if err := f.verifyProjectSplit(ctx, w.URLKey, w.ID, p.ID); !errors.Is(err, errProjectSplitMismatch) || !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("empty parent accepted without history: %v", err)
	}
	head := scaleHead(t, f)
	batch, err := f.backfillProjectSplit(ctx, w.URLKey, w.ID, 1)
	key := projectSplitProgressKey(p.ID)
	var expected projectSplitBatch
	if !expected.take(key) || err != nil || batch.written != 1 || batch.journalBytes != expected.journalBytes || batch.completed != 1 || batch.checkpoint != p.ID {
		t.Fatalf("empty project %+v err=%v", batch, err)
	}
	log, err := f.ReadCommittedChanges(ctx, w.ID, head, 4, MetadataRecordPageMaxBytes)
	if err != nil || log.ResyncRequired || len(log.Transactions) != 1 || len(log.Transactions[0].Records) != 1 || log.Transactions[0].Records[0].Key != key || len(log.Transactions[0].Invalidations) != 0 {
		t.Fatalf("missing singleton delta: %v", err)
	}
	checkProjectSplitProgress(t, f, p)
	if err := f.verifyProjectSplit(ctx, w.URLKey, w.ID, p.ID); err != nil {
		t.Fatal(err)
	}
}

func TestProjectSplitProgressBackfillShapes(t *testing.T) {
	p := domain.Project{ID: "shapes",
		IssueCountHistory:      []domain.ProjectProgressHistoryPoint{{Value: 3}},
		ScopeHistory:           []domain.ProjectProgressHistoryPoint{},
		CompletedScopeHistory:  nil,
		InProgressScopeHistory: []domain.ProjectProgressHistoryPoint{{Value: 1}},
		ProgressHistory:        []domain.ProjectProgressHistoryPoint{{Value: 2}, {Value: 4}},
		ProgressHistoryCompact: true,
	}
	f := projectBackfillFixture(t, p)
	ctx, w := t.Context(), f.data.Workspace
	// domain.Project omits empty slices. Preserve explicit [] and null in
	// a real stored parent to distinguish them from absent properties.
	tx := projectSplitTx(t, f)
	journalScalePut(t, tx, w.URLKey, "projects", p.ID, struct {
		domain.Project
		Scope     []domain.ProjectProgressHistoryPoint `json:"scopeHistory"`
		Completed []domain.ProjectProgressHistoryPoint `json:"completedScopeHistory"`
	}{p, p.ScopeHistory, nil})
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	page, err := f.backfillProjectSplit(ctx, w.URLKey, w.ID, 1)
	if err != nil || page.written != 1 || page.completed != 1 {
		t.Fatalf("shapes %+v err=%v", page, err)
	}
	checkProjectSplitProgress(t, f, p)
	if err := f.verifyProjectSplit(ctx, w.URLKey, w.ID, p.ID); err != nil {
		t.Fatal(err)
	}
	tx = projectSplitTx(t, f)
	journalScalePut(t, tx, w.URLKey, "projects", p.ID, p)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := f.verifyProjectSplit(ctx, w.URLKey, w.ID, p.ID); !errors.Is(err, errProjectSplitProgress) || !errors.Is(err, errProjectSplitMismatch) {
		t.Fatalf("lost explicit empty array: %v", err)
	}
}

func TestProjectSplitProgressBackfillPageBoundary(t *testing.T) {
	p := domain.Project{ID: "boundary"}
	for i := range projectSplitBatchRows {
		p.Comments = append(p.Comments, domain.Comment{ID: fmt.Sprint(i)})
	}
	for _, exists := range []bool{false, true} {
		t.Run(fmt.Sprint(exists), func(t *testing.T) {
			f := projectBackfillFixture(t, p)
			ctx, w := t.Context(), f.data.Workspace
			if exists {
				tx := projectSplitTx(t, f)
				if err := f.writeProjectSplitProgress(ctx, tx, w.URLKey, nil, &p); err != nil {
					t.Fatal(err)
				}
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
			}
			head := scaleHead(t, f)
			page, err := f.backfillProjectSplit(ctx, w.URLKey, w.ID, 1)
			if err != nil || page.written != projectSplitBatchRows || page.journalBytes > recordJournalMaxBytes-1024 {
				t.Fatalf("row limit %+v err=%v", page, err)
			}
			log, err := f.ReadCommittedChanges(ctx, w.ID, head, 4, MetadataRecordPageMaxBytes)
			if err != nil || log.ResyncRequired || len(log.Transactions) != 1 || len(log.Transactions[0].Records) != projectSplitBatchRows || len(log.Transactions[0].Invalidations) != 0 {
				t.Fatalf("bad boundary journal: %v", err)
			}
			for _, change := range log.Transactions[0].Records {
				if change.Key.Kind != projectCommentKind {
					t.Fatal("history consumed an extra row")
				}
			}
			if !exists {
				if page.checkpoint != "" || page.completed != 0 {
					t.Fatalf("cursor crossed missing singleton %+v", page)
				}
				page, err = f.backfillProjectSplit(ctx, w.URLKey, w.ID, 1)
				if err != nil || page.written != 1 {
					t.Fatalf("resume %+v err=%v", page, err)
				}
			}
			if page.completed != 1 || page.checkpoint != p.ID {
				t.Fatalf("wrong checkpoint %+v", page)
			}
			checkProjectSplitProgress(t, f, p)
			if err := f.verifyProjectSplit(ctx, w.URLKey, w.ID, p.ID); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestProjectSplitProgressBackfillJournalBoundary(t *testing.T) {
	p := domain.Project{ID: strings.Repeat("<", 191)}
	f := projectBackfillFixture(t, p)
	ctx, w := t.Context(), f.data.Workspace
	tx := projectSplitTx(t, f)
	head := projectSplitBatch{written: 1, journalBytes: recordJournalMaxBytes - 1025}
	batch := head
	ok, err := f.fillProjectSplitRows(ctx, tx, w.URLKey, &p, &batch, nil)
	if err != nil || ok || batch != head {
		t.Fatalf("exceeded journal limit %+v ok=%t err=%v", batch, ok, err)
	}
	if err := f.verifyProjectSplitProgress(ctx, tx, w.URLKey, &p); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("unreserved write: %v", err)
	}
	if err := f.writeProjectSplitProgress(ctx, tx, w.URLKey, nil, &p); err != nil {
		t.Fatal(err)
	}
	ok, err = f.fillProjectSplitRows(ctx, tx, w.URLKey, &p, &batch, nil)
	if err != nil || !ok || batch != head {
		t.Fatalf("charged an existing singleton %+v ok=%t err=%v", batch, ok, err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
}

func TestProjectSplitProgressBackfillStaleAndOldCursor(t *testing.T) {
	p := domain.Project{ID: "p", Comments: []domain.Comment{{ID: "comment"}}, ProgressHistoryCompact: true}
	f := projectBackfillFixture(t, p)
	ctx, w := t.Context(), f.data.Workspace
	wrong := domain.Project{ID: p.ID}
	tx := projectSplitTx(t, f)
	if err := f.writeProjectSplitProgress(ctx, tx, w.URLKey, nil, &wrong); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	head := scaleHead(t, f)
	if _, err := f.backfillProjectSplit(ctx, w.URLKey, w.ID, 1); !errors.Is(err, errProjectSplitProgress) || !errors.Is(err, ErrConcurrentWrite) {
		t.Fatalf("overwrote stale singleton: %v", err)
	}
	checkProjectChildRows(t, f, domain.Project{ID: p.ID})
	checkProjectSplitProgress(t, f, wrong)
	if state, err := readProjectSplitState(ctx, f.db, w.ID); err != nil || state.checkpoint != "" || scaleHead(t, f) != head {
		t.Fatalf("failed rollback %+v err=%v", state, err)
	}
	// Old three-kind workers could complete a project without a singleton.
	tx = projectSplitTx(t, f)
	if err := f.writeProjectSplitProgress(ctx, tx, w.URLKey, &wrong, nil); err != nil {
		t.Fatal(err)
	}
	if err := f.writeProjectChildRows(ctx, tx, w.URLKey, nil, &p); err != nil {
		t.Fatal(err)
	}
	if err := tx.advanceProjectSplitState(ctx, w.ID, projectSplitState{phase: projectSplitBackfill}, projectSplitState{projectSplitBackfill, p.ID}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	page, err := f.backfillProjectSplit(ctx, w.URLKey, w.ID, 1)
	if err != nil || !page.exhausted {
		t.Fatalf("expected exhausted old cursor %+v err=%v", page, err)
	}
	if err := f.verifyProjectSplit(ctx, w.URLKey, w.ID, p.ID); !errors.Is(err, errProjectSplitMismatch) || !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("old cursor certified missing progress: %v", err)
	}
}

func TestProjectSplitProgressBackfillOrphan(t *testing.T) {
	f := projectBackfillFixture(t)
	ctx, w := t.Context(), f.data.Workspace
	tx := projectSplitTx(t, f)
	if err := f.writeProjectSplitProgress(ctx, tx, w.URLKey, nil, &domain.Project{ID: "gone"}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	var cursor projectOrphanCursor
	for range 3 {
		next, err := f.checkProjectSplitOrphans(ctx, w.URLKey, w.ID, cursor, 1)
		if err != nil {
			t.Fatal(err)
		}
		cursor = next
	}
	if _, err := f.checkProjectSplitOrphans(ctx, w.URLKey, w.ID, cursor, 1); !errors.Is(err, errProjectSplitMismatch) {
		t.Fatalf("missed orphan progress: %v", err)
	}
}

func TestProjectSplitProgressBackfillLargeSlice(t *testing.T) {
	// Exactly one revision fills the byte allowance, so even a tiny
	// nonempty progress singleton must wait for the next invocation.
	r := domain.ProjectDescriptionRevision{ID: "r"}
	raw, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	r.Description = strings.Repeat("x", projectSplitBatchBytes-len(raw))
	p := domain.Project{ID: "large", DescriptionRevisions: []domain.ProjectDescriptionRevision{r}, ProgressHistory: []domain.ProjectProgressHistoryPoint{{Value: 77}}, ProgressHistoryCompact: true}
	f := projectBackfillFixture(t, p)
	ctx, w := t.Context(), f.data.Workspace
	page, err := f.backfillLargeProjectSplit(ctx, w.URLKey, w.ID)
	if err != nil || page.written != 1 || page.completed != 0 || page.checkpoint != "" {
		t.Fatalf("large slice %+v err=%v", page, err)
	}
	page, err = f.backfillLargeProjectSplit(ctx, w.URLKey, w.ID)
	if err != nil || page.written != 1 || page.completed != 1 || page.checkpoint != p.ID {
		t.Fatalf("large resume %+v err=%v", page, err)
	}
	checkProjectSplitProgress(t, f, p)
	if err := f.verifyProjectSplit(ctx, w.URLKey, w.ID, p.ID); err != nil {
		t.Fatal(err)
	}
}
