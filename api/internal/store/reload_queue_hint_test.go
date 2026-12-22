package store

import (
	"context"
	"errors"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestReloadQueueHint(t *testing.T) {
	var builds residentImageBuilds
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	const ws = "test"
	first, release, err := builds.acquireReload(ctx, ws, "peer")
	if err != nil {
		t.Fatal(err)
	}
	if first.Value(queuedReloadKey{}) == true {
		release()
		t.Fatal("idle slot reported a predecessor")
	}
	canceled, stop := context.WithCancel(ctx)
	stop()
	if _, _, err := builds.acquireReload(canceled, ws, "peer"); !errors.Is(err, context.Canceled) {
		release()
		t.Fatalf("canceled waiter: %v", err)
	}
	got := make(chan context.Context, 1)
	go func() {
		next, unlock, err := builds.acquireReload(ctx, ws, "peer")
		if err != nil {
			got <- nil
			return
		}
		unlock()
		got <- next
	}()
	for {
		builds.mu.Lock()
		ready := builds.locks[ws].waiters == 2
		builds.mu.Unlock()
		if ready || ctx.Err() != nil {
			break
		}
		runtime.Gosched()
	}
	release()
	second := <-got
	if second == nil || second.Value(queuedReloadKey{}) != true {
		t.Fatal("missing queue hint")
	}
	third, done, err := builds.acquireReload(second, ws, "peer")
	if err != nil {
		t.Fatal(err)
	}
	done()
	if third.Value(queuedReloadKey{}) == true || len(builds.locks) != 0 {
		t.Fatal("inherited hint or leaked waiter")
	}
}

func TestProjectQueuedEvidence(t *testing.T) {
	_, _, peer, ws := completeProjectInsertFixture(t)
	ctx := t.Context()
	db := &sqlDatabase{DB: peer.db.DB, dialect: peer.dialect, critical: peer.db.DB}
	db.projectSplitReads.Store(true)
	db.journalReady.Store(true)
	view := &SQLiteStore{db: db, dialect: peer.dialect, metadataResidency: peer.metadataResidency}
	known, ok := knownColdPublication(coldLabelCacheKey{view.metadataResidency, ws})
	if !ok {
		t.Fatal("missing publication")
	}
	defer known.source.Release()
	b := &coldPublishBase{workspace: ws, source: known.source, state: known.state}
	k := b.source.projectBoundary.Load()
	if k == nil || k.journal == nil {
		t.Fatal("missing boundary")
	}
	head := k.journal.head
	if view.queuedProjectBoundary(ctx, b, k.stamp, head) != k {
		t.Fatal("fresh publication rejected")
	}
	for _, key := range []any{archiveCheckpointKey{}, documentCheckpointKey{}, authorizationSnapshotKey{},
		refreshWithoutWaitKey{}, metadataRecordScopeKey{}, workspaceReadKey{}, criticalReadKey{},
		sqliteSearchReadKey{}, authorizationStatementPrefixKey{}} {
		if view.queuedProjectBoundary(context.WithValue(ctx, key, true), b, k.stamp, head) != nil {
			t.Fatalf("accepted special context %T", key)
		}
	}
	defer b.source.projectBoundary.Store(k)
	advanced := k.projectBoundaryAt(head + 1)
	b.source.projectBoundary.Store(advanced)
	if view.queuedProjectBoundary(ctx, b, k.stamp, head+1) != nil {
		t.Fatal("writer skipped intervening entries")
	}
	b.peerPolicy = true
	if view.queuedProjectBoundary(ctx, b, k.stamp, head+1) != advanced ||
		view.queuedProjectBoundary(ctx, b, k.stamp, head) != nil {
		t.Fatal("peer cursor and applied head must agree")
	}
	b.source.projectBoundary.Store(k)
	var probes int
	queued := context.WithValue(WithPeerInstall(ctx), queuedReloadKey{}, true)
	queued = WithSQLStatementObserver(queued, func(q string) {
		if strings.Contains(q, projectBoundaryColumns) {
			probes++
			if probes == 1 {
				b.source.projectBoundary.Store(k.projectBoundaryAt(head))
			}
		}
	})
	if err := view.reloadPublicationInSlot(queued, ws, false, true); err != nil || probes != 2 {
		t.Fatalf("replaced during probe: checks=%d err=%v", probes, err)
	}
}
