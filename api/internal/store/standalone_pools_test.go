package store

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func (f standaloneFixture) holdSnapshot(t *testing.T, ctx context.Context) {
	t.Helper()
	tx, err := f.db.BeginTx(ctx, metadataReadOptions("sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback() })
	var n int
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM workspace_states").Scan(&n); err != nil {
		t.Fatal(err)
	}
}

func TestStandalonePreparationPools(t *testing.T) {
	f := newStandaloneFixture(t)
	db := f.db
	if f.dialect != "sqlite" {
		if f.view.preparationOptions() == sqlitePreparation {
			t.Fatal("unexpected SQLite preparation")
		}
		return
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	for readers := 0; readers <= 2; readers++ {
		if readers > 0 {
			f.holdSnapshot(t, ctx)
		}
		waits := db.snapshots.Stats().WaitCount
		tx, err := db.BeginTx(ctx, f.view.preparationOptions())
		if err != nil {
			t.Fatal(err)
		}
		if !tx.readOnly || db.Stats().InUse != 0 || db.snapshots.Stats().WaitCount != waits || db.snapshots.Stats().InUse != min(readers+1, 2) || db.sqliteReads.Stats().InUse != max(0, readers-1) {
			t.Errorf("unexpected routing with %d long readers", readers)
		}
		if err := tx.Rollback(); err != nil {
			t.Fatal(err)
		}
	}
	if err := editSummary(WithProjectResourceSession(summaryEditContext(ctx, f.data.Viewer), f.token, allowProjectFixtureMethod), f.view, f.ws, "while reading", nil); err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(2)
	if f.view.preparationOptions() != sqliteWriteSnapshot {
		t.Error("wide writer routing changed")
	}
	db.SetMaxOpenConns(1)
	db.snapshots.SetMaxOpenConns(3)
	if f.view.preparationOptions() != sqliteWriteSnapshot {
		t.Error("wide snapshot routing changed")
	}
	db.snapshots.SetMaxOpenConns(2)
	f.view.SetWorkspaceCoordinator(scaleColdWriteCoordinator(func(_ context.Context, _ string, apply func() error) error { return apply() }))
	defer f.view.SetWorkspaceCoordinator(nil)
	if opts := f.view.preparationOptions(); opts == sqliteWriteSnapshot || opts == sqlitePreparation || !opts.ReadOnly {
		t.Error("coordinated routing changed")
	}
}

func TestStandalonePreparationRetry(t *testing.T) {
	for _, change := range []string{"widen", "coordinate"} {
		t.Run(change, func(t *testing.T) {
			f := newStandaloneFixture(t)
			if f.dialect != "sqlite" {
				return
			}
			defer f.view.SetWorkspaceCoordinator(nil)
			defer f.db.SetMaxOpenConns(1)
			f.db.SetMaxIdleConns(0)
			defer f.db.SetMaxIdleConns(1)
			before := f.db.Stats().MaxIdleClosed
			calls := 0
			err := editSummary(summaryEditContext(f.actor(t), f.data.Viewer), f.view, f.ws, "retry", func(*domain.Bootstrap) error {
				calls++
				if calls == 1 {
					if change == "widen" {
						f.db.SetMaxOpenConns(2)
					} else {
						f.view.SetWorkspaceCoordinator(scaleColdWriteCoordinator(func(_ context.Context, _ string, apply func() error) error { return apply() }))
					}
					return ErrConcurrentWrite
				}
				if turns := f.db.Stats().MaxIdleClosed - before; turns != 1 {
					t.Fatalf("retry preparation writer checkouts=%d want 1", turns)
				}
				return nil
			})
			if err != nil || calls != 2 {
				t.Fatalf("calls=%d err=%v", calls, err)
			}
		})
	}
}

// At the last input of a private derivation the parser is already admitted.
// Fill the remaining allowance and require its holder to finish a point read
// before releasing it. Neither long search ends until the write is done.
func TestStandalonePreparationWork(t *testing.T) {
	for _, operation := range []string{"archive", "restore"} {
		t.Run(operation, func(t *testing.T) {
			f := newStandaloneFixture(t)
			if f.dialect != "sqlite" {
				return
			}
			var view *SQLiteStore
			var write func(context.Context) error
			if operation == "archive" {
				_, repo, ws, data, now := seedProjectArchive(t, f.scaleFixture, f.ws, 2)
				view = repo
				write = func(ctx context.Context) error { return repo.ArchiveStaleProjects(ctx, ws, data, now) }
			} else {
				_, repo, ws := seedRestoreFixture(t, f.scaleFixture, f.ws, false)
				view = repo
				write = func(ctx context.Context) error {
					return repo.RestorePortfolioDocument(ctx, ws, restorePeerEntryID, func(data *domain.Bootstrap, doc *domain.Document) error {
						doc.Version++
						data.Documents = []domain.Document{*doc}
						data.Trash = nil
						return nil
					})
				}
			}
			if err := f.MutateWorkspace(WithColdWork(t.Context(), "peer label"), f.ws, "label.updated", "", nil, func(data *domain.Bootstrap) error {
				data.Labels[0].Name = "Peer edit"
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			f.holdSnapshot(t, t.Context())
			f.holdSnapshot(t, t.Context())
			ctx, cancel := context.WithTimeout(f.actor(t), 2*time.Second)
			defer cancel()
			done := make(chan error, 1)
			calls := 0
			hold := func() {
				calls++
				if calls != 1 {
					return
				}
				if f.db.sqliteReads.Stats().InUse != 1 || f.db.snapshots.Stats().InUse != 2 {
					t.Fatal("expected a point reader and two long readers")
				}
				release, err := view.HoldMetadataWorkForTesting(view.MetadataWorkLimitForTesting() - view.MetadataWorkUsedForTesting())
				if err != nil {
					t.Fatal(err)
				}
				go func() {
					var n int
					err := view.db.QueryRowContext(ctx, "SELECT 1").Scan(&n)
					release()
					done <- err
				}()
			}
			coldBeforeNormalize.Store(&hold)
			defer coldBeforeNormalize.Store(nil)
			f.db.SetMaxIdleConns(0)
			defer f.db.SetMaxIdleConns(1)
			before := f.db.Stats().MaxIdleClosed
			err := write(ctx)
			if calls == 0 {
				t.Fatalf("no private derivation: %v", err)
			}
			readErr := <-done
			if turns := f.db.Stats().MaxIdleClosed - before; err != nil || readErr != nil || calls != 2 || turns != 1 {
				t.Fatalf("write=%v point read=%v normalizations=%d writer checkouts=%d", err, readErr, calls, turns)
			}
		})
	}
}

func TestStandalonePreparationWaitClass(t *testing.T) {
	f := newStandaloneFixture(t)
	if f.dialect != "sqlite" {
		return
	}
	view := f.view
	const parser = 2 << 20
	reserve := view.MetadataWriteReserveForTesting()
	if reserve/4 <= parser {
		t.Fatal("expected a separate write reserve")
	}
	t.Run("queued normalization", func(t *testing.T) {
		source, err := view.retainMetadataLogicalSource(t.Context(), f.ws)
		if err != nil {
			t.Fatal(err)
		}
		defer source.Release()
		queued, _ := interactiveWriteContext(t, time.Minute)
		reads, err := view.HoldMetadataReadWorkForTesting(view.MetadataWorkReadRoomForTesting())
		if err != nil {
			t.Fatal(err)
		}
		defer reads()
		// Leave the parser's share and the room reserved for a holder.
		_, writes, err := view.tryAdmitAdditionalMetadataWork(queued, reserve-reserve/4-parser)
		if err != nil {
			t.Fatal(err)
		}
		defer writes()
		wait := &waitingContext{Context: queued, waiting: make(chan struct{})}
		finished := make(chan struct{})
		defer close(finished)
		go func() {
			select {
			case <-wait.waiting:
				b := view.metadataResidency.work
				b.mu.Lock()
				claim := b.writeNeed
				b.mu.Unlock()
				if claim != 0 {
					t.Errorf("queued write claimed %d bytes", claim)
				}
				reads()
			case <-finished:
			}
		}()
		calls := 0
		err = view.retryMetadataWriteWork(wait, func(attempt context.Context, _ func()) error {
			calls++
			if calls > 1 {
				select {
				case <-wait.waiting:
				default:
					t.Fatal("retried normalization before waiting")
				}
			}
			// Only the retry wait should signal Done, not the SQL reader.
			ctx := context.WithValue(queued, metadataWorkDemandKey{}, metadataWorkDemandFrom(attempt))
			tx, err := f.db.BeginTx(ctx, view.preparationOptions())
			if err != nil {
				return err
			}
			defer tx.Rollback()
			_, release, err := view.tryAdmitAdditionalMetadataWork(ctx, parser)
			if err != nil {
				t.Fatalf("parser admission: %v", err)
			}
			defer release()
			_, _, done, err := view.newMetadataLogicalNormalizer(metadataLogicalSourceScratchContext(ctx, source), source, tx.preparation)
			if err == nil {
				done()
			}
			if calls == 1 && !MetadataWorkContended(err) {
				t.Fatalf("first normalization: %v", err)
			}
			return err
		})
		if err != nil || calls != 2 {
			t.Fatalf("normalizations=%d err=%v", calls, err)
		}
	})
	t.Run("read with parser", func(t *testing.T) {
		if view.MetadataWorkUsedForTesting() != 0 {
			t.Fatal("expected an idle work budget before taking the parser")
		}
		ctx, demand := withMetadataWorkDemand(t.Context())
		tx, err := f.db.BeginTx(ctx, view.preparationOptions())
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		_, release, err := view.tryAdmitAdditionalMetadataWork(ctx, parser)
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		if _, _, err := view.tryAdmitSnapshotWork(ctx, view.MetadataWorkLimitForTesting()-reserve, true); !MetadataWorkContended(err) {
			t.Fatalf("read with parser: %v", err)
		}
		release()
		if err := tx.Rollback(); err != nil {
			t.Fatal(err)
		}
		if changed, possible := view.MetadataReadRoom(&MetadataReadDemand{demand: demand}); changed != nil || possible {
			t.Fatalf("dispatcher offered a split read another attempt: changed=%v possible=%v", changed, possible)
		}
		if view.awaitMetadataWork(ctx, demand, time.Now().Add(25*time.Millisecond)) {
			t.Fatal("read with a parser qualified as a single allocation")
		}
	})
}

func TestStandalonePreparationAdmission(t *testing.T) {
	f := newStandaloneFixture(t)
	if f.dialect != "sqlite" {
		return
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	f.holdSnapshot(t, ctx)
	f.holdSnapshot(t, ctx)
	// Leave only the last 50 ms of the normal interactive allowance.
	const spent = 12*time.Second - 50*time.Millisecond
	check := func() {
		t.Helper()
		edit, admission := WithInteractiveWrite(ctx, time.Time{}, f.view)
		admission.queueWait.Store(int64(spent))
		tx, err := f.db.BeginTx(edit, sqlitePreparation)
		if tx != nil {
			tx.Rollback()
		}
		if !errors.Is(err, ErrWriteLockBusy) || ctx.Err() != nil || admission.queueWait.Load() <= int64(spent) {
			t.Fatalf("preparation wait %v, charged %v", err, time.Duration(admission.queueWait.Load()))
		}
	}
	conn, err := f.db.sqliteReads.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	check()
	conn.Close()
	held, err := f.db.BeginTx(ctx, sqlitePreparation)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Rollback()
	check()
}

func TestStandalonePreparationPriority(t *testing.T) {
	f := newStandaloneFixture(t)
	if f.dialect != "sqlite" {
		return
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	f.holdSnapshot(t, ctx)
	f.holdSnapshot(t, ctx)
	q := &f.db.sqlitePreparer
	for _, tc := range []struct {
		name               string
		edits, jobPosition int
	}{
		{"bypass limit", backgroundWriteBypassLimit + 1, backgroundWriteBypassLimit},
		{"starvation time", 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			held, err := f.db.BeginTx(ctx, sqlitePreparation)
			if err != nil {
				t.Fatal(err)
			}
			defer held.Rollback()
			order := make(chan string, tc.edits+1)
			var wg sync.WaitGroup
			start := func(ctx context.Context, name string) {
				wg.Go(func() {
					tx, err := f.db.BeginTx(ctx, sqlitePreparation)
					if err != nil {
						order <- err.Error()
						return
					}
					order <- name
					tx.Rollback()
				})
			}
			start(ctx, "job")
			waitForWriteLockWaiting(t, q, 1)
			for range tc.edits {
				edit, _ := WithInteractiveWrite(ctx, time.Time{}, f.view)
				start(edit, "edit")
			}
			waitForWriteLockWaiting(t, q, tc.edits+1)
			if tc.jobPosition == 0 {
				// Age the queued job without spending the starvation interval.
				q.mu.Lock()
				if len(q.back) != 1 {
					q.mu.Unlock()
					t.Fatal("expected one background preparation")
				}
				q.back[0].since = time.Now().Add(-backgroundWriteStarvation)
				q.mu.Unlock()
			}
			if err := held.Rollback(); err != nil {
				t.Fatal(err)
			}
			wg.Wait()
			for i := 0; i <= tc.edits; i++ {
				want := "edit"
				if i == tc.jobPosition {
					want = "job"
				}
				if got := <-order; got != want {
					t.Fatalf("preparation %d: got %s, want %s", i, got, want)
				}
			}
		})
	}
}
