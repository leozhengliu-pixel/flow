package store

import (
	"database/sql"
	"errors"
	"testing"

	"flow/api/internal/domain"
)

// A folding resource_id collation must not make one project's singleton
// overwrite, block, or delete another. Check the physical mirrors and the
// journal separately so a correct read filter cannot hide a wrong delta.
func TestProjectSplitProgressCaseIsolation(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, w := t.Context(), f.data.Workspace
	upper := domain.Project{ID: "A", ProgressHistory: []domain.ProjectProgressHistoryPoint{{Value: 1}}}
	lower := domain.Project{ID: "a", ProgressHistory: []domain.ProjectProgressHistoryPoint{{Value: 2}}, ProgressHistoryCompact: true}
	a, b := projectSplitProgressKey(upper.ID), projectSplitProgressKey(lower.ID)
	if a == b {
		t.Fatal("different parents share a progress journal key")
	}
	delta := func(key RecordKey, deleted bool) RecordDelta {
		t.Helper()
		version, gone, err := f.RecordVersion(ctx, w.URLKey, key)
		if err != nil || gone != deleted || version == "" || version == "0" {
			t.Fatalf("unexpected version for %v: %q deleted=%t err=%v", key, version, gone, err)
		}
		return RecordDelta{Key: key, Version: version, Deleted: gone}
	}
	checkJournal := func(head string, want ...RecordDelta) {
		t.Helper()
		page, err := f.ReadCommittedChanges(ctx, w.ID, head, 10, MetadataRecordPageMaxBytes)
		if err != nil || page.HasMore || page.ResyncRequired || len(page.Transactions) != 1 {
			t.Fatalf("expected one complete progress transaction: %v", err)
		}
		change := page.Transactions[0]
		if len(change.Invalidations) != 0 || len(change.Records) != len(want) {
			t.Fatalf("unexpected progress change %+v", change)
		}
		pending := make(map[RecordKey]RecordDelta, len(want))
		for _, d := range want {
			pending[d.Key] = d
		}
		for _, d := range change.Records {
			if expected, ok := pending[d.Key]; !ok || expected != d {
				t.Fatalf("unexpected progress delta %+v", d)
			}
			delete(pending, d.Key)
		}
	}

	head := scaleHead(t, f)
	tx := projectSplitTx(t, f)
	for _, p := range []*domain.Project{&upper, &lower} {
		if err := f.writeProjectSplitProgress(ctx, tx, w.URLKey, nil, p); err != nil {
			t.Fatalf("insert %q: %v", p.ID, err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	checkProjectSplitProgress(t, f, upper)
	checkProjectSplitProgress(t, f, lower)
	current, untouched := delta(a, false), delta(b, false)
	checkJournal(head, current, untouched)

	next := domain.Project{ID: upper.ID, ProgressHistory: []domain.ProjectProgressHistoryPoint{{Value: 3}}}
	for _, after := range []*domain.Project{&next, nil} {
		head = scaleHead(t, f)
		tx = projectSplitTx(t, f)
		if err := f.writeProjectSplitProgress(ctx, tx, w.URLKey, &upper, after); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		changed := delta(a, after == nil)
		if changed.Version == current.Version || delta(b, false) != untouched {
			t.Fatal("mutation did not advance exactly the intended version")
		}
		checkJournal(head, changed)
		checkProjectSplitProgress(t, f, lower)
		if after != nil {
			current, upper = changed, *after
			checkProjectSplitProgress(t, f, upper)
		}
	}

	tx = projectSplitTx(t, f)
	defer tx.Rollback()
	owner := &ResourceRead{store: f.SQLiteStore}
	defer owner.Close()
	if got, err := f.readProjectSplitProgress(ctx, tx, owner, w.URLKey, upper.ID); got != nil || !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("deleted project resolved another history: %v", err)
	}
}
