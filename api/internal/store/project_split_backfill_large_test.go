package store

import (
	"context"
	"errors"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

func TestProjectSplitBackfillLargeResume(t *testing.T) {
	// The description history alone exceeds the regular parent limit.
	// Its insertion order is the reverse of its physical array order.
	body := strings.Repeat("x", projectSplitBatchBytes/2)
	p := domain.Project{ID: "large", Comments: []domain.Comment{{ID: "c", Body: "before"}},
		DescriptionRevisions: []domain.ProjectDescriptionRevision{{ID: "new", Description: body}, {ID: "old", Description: body}},
		Milestones:           []domain.ProjectMilestone{{ID: "m", ProjectID: "large", Name: "after"}},
		ProgressHistory:      []domain.ProjectProgressHistoryPoint{{Value: 8}}, ProgressHistoryCompact: true}
	f := projectBackfillFixture(t, p)
	ctx, w := t.Context(), f.data.Workspace
	// Prepare before a peer partially fills this project. Its first two
	// children must not be written twice, even with the cursor unchanged.
	peer, err := f.prepareLargeProjectBackfill(ctx, w.URLKey, w.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer peer.close()
	chunks := 0
	observed := WithSQLStatementObserver(ctx, func(q string) {
		if strings.HasPrefix(q, "SELECT SUBSTR(") && strings.Contains(q, " FROM workspace_metadata_records WHERE workspace_key=") {
			chunks++
		}
		if strings.HasPrefix(q, "SELECT data FROM workspace_metadata_records WHERE workspace_key=") && strings.Contains(q, "field='projects'") {
			t.Error("large parent fetched whole")
		}
	})
	page, err := f.backfillLargeProjectSplit(observed, w.URLKey, w.ID)
	if err != nil || page.completed != 0 || page.written != 2 || page.checkpoint != "" || page.parentBytes <= projectSplitBatchBytes || chunks != canonicalMetadataReadQueries(int64(page.parentBytes)) {
		t.Fatalf("partial result %+v chunks=%d err=%v", page, chunks, err)
	}
	checkProjectChildRows(t, f, domain.Project{ID: p.ID, Comments: p.Comments, DescriptionRevisions: p.DescriptionRevisions[1:]})
	page, err = f.applyProjectSplitBatch(ctx, w.URLKey, w.ID, 1, peer)
	if err != nil || page.completed != 1 || page.written != 3 || page.checkpoint != p.ID {
		t.Fatalf("resumed result %+v err=%v", page, err)
	}
	checkProjectChildRows(t, f, p)
	assertMilestoneRows(t, f, p)
	checkProjectSplitProgress(t, f, p)
}

func TestProjectSplitBackfillLargeRevalidate(t *testing.T) {
	p := domain.Project{ID: "large", Description: strings.Repeat("x", projectSplitBatchBytes), Comments: []domain.Comment{{ID: "same", Body: "old"}}}
	f := projectBackfillFixture(t, p)
	ctx, w := t.Context(), f.data.Workspace
	large, err := f.prepareLargeProjectBackfill(ctx, w.URLKey, w.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer large.close()
	// A generation mismatch alone forbids reuse of the copied body.
	generation := large.generation
	large.generation += "-obsolete"
	if _, err := f.applyProjectSplitBatch(ctx, w.URLKey, w.ID, 1, large); !errors.Is(err, ErrConcurrentWrite) {
		t.Fatalf("stale generation accepted: %v", err)
	}
	large.generation = generation
	p.Comments[0].Body = "new"
	tx := projectSplitTx(t, f)
	journalScalePut(t, tx, w.URLKey, "projects", p.ID, p)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	head := scaleHead(t, f)
	if _, err := f.applyProjectSplitBatch(ctx, w.URLKey, w.ID, 1, large); !errors.Is(err, ErrConcurrentWrite) {
		t.Fatalf("same-size replacement accepted: %v", err)
	}
	checkProjectChildRows(t, f, domain.Project{ID: p.ID})
	if state, err := readProjectSplitState(ctx, f.db, w.ID); err != nil || state.checkpoint != "" || head != scaleHead(t, f) {
		t.Fatalf("unexpected progress %+v err=%v", state, err)
	}
	page, err := f.backfillLargeProjectSplit(ctx, w.URLKey, w.ID)
	if err != nil || page.completed != 1 || page.written != 2 || page.checkpoint != p.ID {
		t.Fatalf("fresh attempt %+v err=%v", page, err)
	}
	checkProjectChildRows(t, f, p)
}

func TestProjectSplitBackfillLargeInterrupted(t *testing.T) {
	p := domain.Project{ID: "large", Comments: []domain.Comment{{ID: "huge", Body: strings.Repeat("x", projectSplitBatchBytes)}}}
	f := projectBackfillFixture(t, p, domain.Project{ID: "next"})
	ctx, w := t.Context(), f.data.Workspace
	head := scaleHead(t, f)
	stopped, cancel := context.WithCancel(ctx)
	defer cancel()
	observed := WithSQLStatementObserver(stopped, func(q string) {
		if strings.HasPrefix(q, "SELECT SUBSTR(") && strings.Contains(q, " FROM workspace_metadata_records WHERE workspace_key=") {
			cancel()
		}
	})
	if _, err := f.backfillLargeProjectSplit(observed, w.URLKey, w.ID); err == nil || stopped.Err() == nil {
		t.Fatalf("failed to interrupt snapshot: %v", err)
	}
	if _, err := f.backfillLargeProjectSplit(ctx, w.URLKey, w.ID); !errors.Is(err, ErrMetadataWorkBudget) || !strings.Contains(err.Error(), projectCommentKind) {
		t.Fatalf("missing child diagnostic: %v", err)
	}
	checkProjectChildRows(t, f, domain.Project{ID: p.ID})
	if state, err := readProjectSplitState(ctx, f.db, w.ID); err != nil || state.checkpoint != "" || head != scaleHead(t, f) {
		t.Fatalf("advanced past blocker %+v err=%v", state, err)
	}
}

func TestProjectSplitBackfillLargeIndexBounds(t *testing.T) {
	part := func(raw string) legacySessionJSONPart {
		return legacySessionJSONPart{input: strings.NewReader(raw), size: int64(len(raw))}
	}
	ctx := t.Context()
	// A store with no process-wide work pool still has a per-index bound.
	l := &largeProjectBackfill{owner: &ResourceRead{store: &SQLiteStore{}}}
	defer l.close()
	const slot = 256
	remaining := uint64(2 * (slot + 768 + 128))
	if _, err := l.indexParts(ctx, part("[{},{},{}]"), slot, &remaining); !errors.Is(err, ErrMetadataWorkBudget) || remaining != 0 {
		t.Fatalf("index limit ignored: remaining=%d err=%v", remaining, err)
	}
	remaining = uint64((slot + 768 + 128) * 256)
	if parts, err := l.indexParts(ctx, part("[{}]"), slot, &remaining); err != nil || len(parts) != 1 {
		t.Fatalf("first array: %v", err)
	}
	if _, err := l.indexParts(ctx, part("[{}]"), slot, &remaining); !errors.Is(err, ErrMetadataWorkBudget) {
		t.Fatalf("forgot prior reservations: %v", err)
	}
	if parts, err := l.indexParts(ctx, part("null"), slot, &remaining); err != nil || parts != nil {
		t.Fatalf("null array: %v", err)
	}
	names := strings.Repeat("x", 512)
	raw := "{\"" + names + "\":false,\"id\":\"" + strings.Repeat("\\u0061", 191) + "\"}"
	fields, err := projectBackfillFields(ctx, part(raw), "id")
	if err != nil || len(fields) != 1 {
		t.Fatalf("unexpected retained fields: %d err=%v", len(fields), err)
	}
	if id, err := projectBackfillID(fields["id"]); err != nil || id != strings.Repeat("a", 191) {
		t.Fatalf("escaped ID: %v", err)
	}
	if _, err := projectBackfillFields(ctx, part(`{"id":"one","ID":"two"}`), "id"); !errors.Is(err, errProjectChildRows) {
		t.Fatalf("duplicate identity: %v", err)
	}
	if _, err := projectBackfillID(part(strings.Repeat("x", 191*6+3))); !errors.Is(err, errProjectChildRows) {
		t.Fatalf("oversized identity: %v", err)
	}
}
