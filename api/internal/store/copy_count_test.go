package store

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestStreamCopyRelation(t *testing.T) {
	at := func(revision int64) copyStamp { return copyStamp{workspaceID: "id", revision: revision} }
	source := func(revision int64, behind bool) *metadataLogicalSource {
		copy := &metadataLogicalSource{stamp: at(revision)}
		copy.behind.Store(behind)
		return copy
	}
	for name, c := range map[string]struct {
		policy  *copyStamp
		logical *metadataLogicalSource
		want    copyRelation
	}{
		"none":             {nil, nil, copyUnknown},
		"other workspace":  {&copyStamp{workspaceID: "other", revision: 5}, nil, copyUnknown},
		"unknown revision": {&copyStamp{workspaceID: "id", revision: -1}, nil, copyUnknown},
		"older":            {nil, source(4, false), copyOlder},
		"exact":            {nil, source(5, false), copyExact},
		"newer":            {nil, source(6, false), copyNewer},
		"marked":           {nil, source(6, true), copyMarked},
		"marked and older": {nil, source(4, true), copyOlder},
		"policy is ahead":  {&copyStamp{workspaceID: "id", revision: 5}, source(4, false), copyExact},
	} {
		s := &SQLiteStore{metadataResidency: newMetadataResidency()}
		if c.policy != nil {
			s.metadataResidency.stamps["w"] = *c.policy
		}
		if c.logical != nil {
			s.metadataResidency.logical = map[string]*metadataLogicalSource{"w": c.logical}
		}
		if got := s.copyRelation("w", at(5)); got != c.want {
			t.Errorf("%s: %s, want %s", name, got, c.want)
		}
	}
}

func TestStreamCopyLagFollowsOneRevision(t *testing.T) {
	var lags copyLags
	before := SaveCounts()
	start := time.Now()
	note := func(revision int64, behind bool, after time.Duration) {
		lags.note(copyLagKey{nil, "w"}, copyStamp{workspaceID: "id", revision: revision}, behind, start.Add(after))
	}
	note(5, false, 0) // Nothing is behind yet.
	note(6, true, 10*time.Millisecond)
	note(5, false, 20*time.Millisecond) // An old snapshot says nothing about revision 6.
	note(6, true, 1500*time.Millisecond)
	note(6, false, 1600*time.Millisecond) // Seen behind for 1.49 s, then unseen for 0.1 s.
	note(7, true, 2000*time.Millisecond)
	note(7, true, 2300*time.Millisecond)
	note(8, true, 2900*time.Millisecond)  // A write ended the stretch, seen for 0.3 s.
	note(8, false, 5000*time.Millisecond) // Seen once; nobody looked for 2.1 s.
	got := SaveCounts()
	for name, want := range map[string]int64{"caught": 2, "caught.over1s": 1, "caught.over1sWithGap": 2, "caught.nanos": int64(1490 * time.Millisecond),
		"written": 1, "written.over1s": 0, "written.nanos": int64(300 * time.Millisecond),
		"each|" + start.Add(10*time.Millisecond).UTC().Format("15:04:05.000") + "|caught|revision 6|seen behind for 1490 ms|then unseen for 100 ms": 1} {
		if n := got["save.copyLag."+name] - before["save.copyLag."+name]; n != want {
			t.Errorf("%s = %d, want %d", name, n, want)
		}
	}
	if len(lags.open) != 0 {
		t.Errorf("%d stretches open, want none", len(lags.open))
	}
}

func TestStreamRefreshCountsItsStatements(t *testing.T) {
	before := SaveCounts()
	ctx, done := CountRefresh(WithRefreshOrigin(t.Context(), "catchup"))
	observeSQLStatement(ctx, "SELECT  a\n\tFROM b WHERE c=?", "value")
	observeSQLStatement(context.Background(), "SELECT 1")
	done(errors.New("lost"))
	CountRefreshAsk("catchup", true)
	CountRefreshAsk("catchup", false)
	got := SaveCounts()
	for _, name := range []string{"run", "failed", "joined", "started", "sql|SELECT a FROM b WHERE c=?"} {
		if n := got["save.refresh.catchup."+name] - before["save.refresh.catchup."+name]; n != 1 {
			t.Errorf("%s = %d, want 1", name, n)
		}
	}
}
