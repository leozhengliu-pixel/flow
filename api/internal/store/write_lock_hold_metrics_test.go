package store

import (
	"context"
	"testing"
	"time"

	"flow/api/internal/coordination"
)

// Every write-lock hold lands in one histogram bucket whose bound is at
// most 19% above the hold.
func TestWriteLockHoldHistogramBuckets(t *testing.T) {
	for _, limit := range []time.Duration{250 * time.Millisecond, time.Second} {
		if WriteLockHoldBucketBoundNanos(writeLockHoldBucket(limit.Nanoseconds())) != limit.Nanoseconds() {
			t.Fatalf("gate threshold %v needs an exact bucket", limit)
		}
	}
	for i := range WriteLockHoldBuckets {
		bound := WriteLockHoldBucketBoundNanos(i)
		if got := writeLockHoldBucket(bound); got != i {
			t.Fatalf("hold of bucket %d's bound (%v) lands in bucket %d", i, time.Duration(bound), got)
		}
		if i > 0 {
			if got := writeLockHoldBucket(WriteLockHoldBucketBoundNanos(i-1) + 1); got != i {
				t.Fatalf("hold just past bucket %d's bound lands in bucket %d", i-1, got)
			}
			if ratio := float64(bound) / float64(WriteLockHoldBucketBoundNanos(i-1)); ratio > 1.19 {
				t.Fatalf("bucket %d is %.2f times wider than the previous one", i, ratio)
			}
		}
	}
	if writeLockHoldBucket(0) != 0 || writeLockHoldBucket(1<<62) != WriteLockHoldBuckets-1 {
		t.Fatal("holds outside the range must land in the end buckets")
	}
	total := func() int64 {
		var n int64
		for i := range writeLockHoldBuckets {
			n += writeLockHoldBuckets[i].Load()
		}
		return n
	}
	before := total()
	var holder writeLockHolder
	noteWriteLockHold(&holder, time.Now())
	if total() != before+1 {
		t.Fatal("a hold must be counted exactly once")
	}
}

// A full reload a writer runs while it holds writeMu counts as built under
// the lock; an optimistic reload (ReloadWorkspace with nothing known to
// derive from) builds first and holds the lock only to install.
func TestFullReloadsCountedByLockPlacement(t *testing.T) {
	f, view, workspace := coldIncrementalFixture(t)
	counts := func() [3]int64 {
		return [3]int64{residentReloadFulls.Load(), lockedFullReloads.Load(), installOnlyFullReloads.Load()}
	}
	peer := func(key string) {
		t.Helper()
		if _, err := f.db.ExecContext(t.Context(), `UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field='apiKeys' AND record_key=?`,
			[]byte(`{"id":"`+key+`","name":"Peer","prefix":"flw_p","scopes":["read"],"teamIds":[]}`), workspace, key); err != nil {
			t.Fatal(err)
		}
	}

	forgetColdPublications(view.metadataResidency, workspace)
	peer("ci-key-1")
	before := counts()
	if err := view.ReloadWorkspace(t.Context(), workspace); err != nil {
		t.Fatal(err)
	}
	if got := counts(); got != [3]int64{before[0] + 1, before[1], before[2] + 1} {
		t.Fatalf("optimistic reload: (full, locked, install-only) moved by %v, want (1, 0, 1)", [3]int64{got[0] - before[0], got[1] - before[1], got[2] - before[2]})
	}

	// The first reload published again; without publications the peer
	// change can only be taken by a full reload.
	forgetColdPublications(view.metadataResidency, workspace)
	peer("ci-key-2")
	before = counts()
	if err := view.writeMu.LockContext(t.Context()); err != nil {
		t.Fatal(err)
	}
	err := view.reloadResidentWorkspace(context.WithValue(t.Context(), metadataWorkLeaseKey{}, nil), workspace)
	view.writeMu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if got := counts(); got != [3]int64{before[0] + 1, before[1] + 1, before[2]} {
		t.Fatalf("reload under writeMu: (full, locked, install-only) moved by %v, want (1, 1, 0)", [3]int64{got[0] - before[0], got[1] - before[1], got[2] - before[2]})
	}
	// A known publication can be refreshed under the lock without
	// doing another full build.
	peer("ci-key-3")
	before = counts()
	incremental := residentReloadIncrementals.Load()
	view.writeMu.Lock()
	err = view.reloadResidentWorkspace(t.Context(), workspace)
	view.writeMu.Unlock()
	if err != nil || counts() != before || residentReloadIncrementals.Load() != incremental+1 {
		t.Fatalf("incremental refresh: %v, full counters %v -> %v", err, before, counts())
	}
	snapshot := ColdMetricsSnapshot()
	if snapshot["reloadFullsLocked"] != lockedFullReloads.Load() || snapshot["reloadFullsInstallOnly"] != installOnlyFullReloads.Load() {
		t.Fatal("the metrics snapshot does not report the reloads by lock placement")
	}
}

// Issue reads pinned to a SQL snapshot count by route and by where their
// access policy came from: the installed copy when current, SQL when the
// copy is behind the database.
func TestIssueReadSnapshotsCountedByRoute(t *testing.T) {
	f, view, workspace := coldIncrementalFixture(t)
	const route = "GET /api/issue-records/{id}"
	read := func() map[string]int64 {
		t.Helper()
		snapshot, err := view.BeginIssueReadSnapshot(coordination.WithRoute(t.Context(), route), workspace)
		if err != nil {
			t.Fatal(err)
		}
		snapshot.Close()
		return issueReadSnapshotCounters()
	}
	installedKey, sqlKey := IssueReadSnapshotCounterPrefix+route+" installedPolicy", IssueReadSnapshotCounterPrefix+route+" sqlPolicy"
	before := issueReadSnapshotCounters()
	after := read()
	if after[installedKey]-before[installedKey] != 1 || after[sqlKey] != before[sqlKey] {
		t.Fatalf("current copy: installed %d, sql %d; want 1, 0", after[installedKey]-before[installedKey], after[sqlKey]-before[sqlKey])
	}
	if _, err := f.db.ExecContext(t.Context(), `UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field='apiKeys' AND record_key='ci-key-3'`,
		[]byte(`{"id":"ci-key-3","name":"Peer","prefix":"flw_p","scopes":["read"],"teamIds":[]}`), workspace); err != nil {
		t.Fatal(err)
	}
	before = after
	after = read()
	if after[sqlKey]-before[sqlKey] != 1 || after[installedKey] != before[installedKey] {
		t.Fatalf("copy behind: installed %d, sql %d; want 0, 1", after[installedKey]-before[installedKey], after[sqlKey]-before[sqlKey])
	}
	if ColdMetricsSnapshot()[sqlKey] != after[sqlKey] {
		t.Fatal("the metrics snapshot does not report snapshot reads by route")
	}
}

// A failed attempt must not disappear from the cost breakdown. Both successful
// paths open a SQL snapshot, even when the access policy is already installed.
func TestIssueReadSnapshotCost(t *testing.T) {
	_, view, workspace := coldIncrementalFixture(t)
	const route = "GET /api/issue-records/{id}/history"
	prefix := IssueReadSnapshotCounterPrefix + route + " "
	ctx := coordination.WithRoute(t.Context(), route)
	before := issueReadSnapshotCounters()
	read, err := view.BeginIssueReadSnapshot(ctx, workspace)
	if err != nil {
		t.Fatal(err)
	}
	read.Close()
	if missing, err := view.BeginIssueReadSnapshot(ctx, "missing-snapshot-workspace"); err == nil {
		missing.Close()
		t.Fatal("missing workspace unexpectedly opened")
	}
	after := issueReadSnapshotCounters()
	for name, want := range map[string]int64{"installedPolicy": 1, "sqlPolicy": 0, "openErrors": 1} {
		if got := after[prefix+name] - before[prefix+name]; got != want {
			t.Errorf("%s = %d, want %d", name, got, want)
		}
	}
	for _, key := range []string{"installedOpenNanos", "sqlOpenNanos", "errorOpenNanos"} {
		if _, ok := after[prefix+key]; !ok {
			t.Errorf("missing %s", key)
		}
	}
}
