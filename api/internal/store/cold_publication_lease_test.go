package store

import (
	"context"
	"runtime"
	"sync"
	"testing"
	"time"
)

// The normalizer can wait for work held by a reader which needs the same
// pool. An owned snapshot has no more SQL to run at that point. A borrowed
// one must remain available to its caller.
func TestColdPublicationLease(t *testing.T) {
	f, view, ws := coldIncrementalFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	if _, err := f.db.ExecContext(ctx, `UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field='apiKeys' AND record_key='ci-key-1'`,
		[]byte(`{"id":"ci-key-1","name":"Peer","prefix":"flw_1","scopes":["read"],"teamIds":[]}`), ws); err != nil {
		t.Fatal(err)
	}
	pool := view.db.DB
	if view.db.snapshots != nil && view.db.useSQLiteSnapshots {
		pool = view.db.snapshots
	}
	defer pool.SetMaxOpenConns(pool.Stats().MaxOpenConnections)
	pool.SetMaxOpenConns(1)
	initial := view.MetadataWorkUsedForTesting()
	checkDirectory := func(t *testing.T, installed bool) {
		read, release, err := view.admitMetadataWork(ctx, 2<<20)
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		tx, err := view.db.BeginTx(read, metadataReadOptions(view.dialect))
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		stamp, err := readMetadataStamp(read, tx, ws)
		if err != nil {
			t.Fatal(err)
		}
		known, ok := knownColdPublication(coldLabelCacheKey{view.metadataResidency, ws})
		if !ok {
			t.Fatal("missing known publication")
		}
		defer known.source.Release()
		owner := &ResourceRead{store: view}
		defer owner.Close()
		key := snapshotRecoveryKey{workspace: ws, stamp: stamp, normalize: true}
		before := snapshotRecoveryDerived.Load()
		if err := owner.recoverDirectorySourceAlone(read, tx, []string{"workspace"}, key); err != nil {
			t.Fatal(err)
		}
		want := int64(1)
		if installed {
			want = 0
		}
		if got := snapshotRecoveryDerived.Load() - before; got != want || owner.source.snapshotDerived == installed {
			t.Fatalf("derived count=%d want=%d, installed=%t", got, want, installed)
		}
		if owner.source.Stamp() != stamp || (owner.source == known.source) != installed {
			t.Fatalf("unexpected directory source, installed=%t", installed)
		}
		if (owner.source.fenceState.Load() != nil) != installed || known.source.fenceState.Load() == nil {
			t.Fatalf("unexpected directory fence retention, installed=%t", installed)
		}
	}
	t.Run("private directory", func(t *testing.T) { checkDirectory(t, false) })
	t.Run("borrowed", func(t *testing.T) {
		read, release, err := view.admitMetadataWork(ctx, 2<<20)
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		tx, err := view.db.BeginTx(read, metadataReadOptions(view.dialect))
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		stamp, err := readMetadataStamp(read, tx, ws)
		if err != nil {
			t.Fatal(err)
		}
		owner := &ResourceRead{store: view}
		defer owner.Close()
		calls := 0
		check := func() {
			calls++
			if got := pool.Stats().InUse; got != 1 {
				t.Errorf("borrowed snapshot uses %d connections", got)
			}
		}
		coldBeforeNormalize.Store(&check)
		defer coldBeforeNormalize.Store(nil)
		source, ok, err := view.snapshotSourceFromKnown(read, tx, snapshotRecoveryKey{workspace: ws, stamp: stamp}, owner)
		if source != nil {
			defer source.Release()
		}
		if err != nil || !ok || source == nil || source.Stamp() != stamp || calls != 1 {
			t.Fatalf("borrowed derivation ok=%t normalizations=%d err=%v", ok, calls, err)
		}
		if after, err := readMetadataStamp(read, tx, ws); err != nil || after != stamp {
			t.Fatalf("caller lost its snapshot: %v", err)
		}
	})
	t.Run("owned", func(t *testing.T) {
		ctx, cancel := context.WithCancel(ctx)
		ready, resume := make(chan struct{}), make(chan struct{})
		var once sync.Once
		pause := func() {
			once.Do(func() {
				close(ready)
				select {
				case <-resume:
				case <-ctx.Done():
				}
			})
		}
		coldBeforeNormalize.Store(&pause)
		defer coldBeforeNormalize.Store(nil)
		var trace WorkspaceReloadTrace
		done := make(chan struct{})
		var reloadErr error
		go func() {
			defer close(done)
			reloadErr = view.ReloadWorkspace(WithWorkspaceReloadTrace(ctx, &trace), ws)
		}()
		defer func() { cancel(); <-done }()
		select {
		case <-ready:
		case <-done:
			t.Fatalf("reload skipped normalization: %v", reloadErr)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		release, err := view.HoldMetadataWorkForTesting(view.MetadataWorkLimitForTesting() - view.MetadataWorkUsedForTesting())
		if err != nil {
			t.Fatal(err)
		}
		release = sync.OnceFunc(release)
		defer release()
		close(resume)
		work := view.metadataResidency.work
		for {
			work.mu.Lock()
			waiting := work.waiting
			work.mu.Unlock()
			if waiting > 0 {
				break
			}
			select {
			case <-done:
				t.Fatalf("reload skipped admission wait: %v", reloadErr)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			default:
				runtime.Gosched()
			}
		}
		// Avoid waiting for a timeout to detect the old resource cycle.
		if got := pool.Stats().InUse; got != 0 {
			t.Fatalf("normalizer waits for the reader's allowance while holding %d of 1 connections", got)
		}
		var n int
		if err := pool.QueryRowContext(ctx, "SELECT 1").Scan(&n); err != nil || n != 1 {
			t.Fatalf("independent point read: n=%d err=%v", n, err)
		}
		release()
		<-done
		if reloadErr != nil || trace.DeltaAttempts != 1 || trace.FullAttempts != 0 {
			t.Fatalf("reload trace=%+v err=%v", trace, reloadErr)
		}
		if got := view.MetadataWorkUsedForTesting(); got != initial {
			t.Fatalf("work after reload=%d want=%d", got, initial)
		}
	})
	t.Run("installed directory", func(t *testing.T) { checkDirectory(t, true) })
	if !t.Failed() {
		coldIncrementalAssertExact(t, f, view, ws, "released read connection")
	}
}
