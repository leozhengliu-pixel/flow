package store

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestSQLiteWriterAdmission(t *testing.T) {
	s, err := OpenSQLite(filepath.Join(t.TempDir(), "admission.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	held, err := s.db.BeginTx(WithColdWork(ctx, "worker"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Rollback()
	edit, admission := WithInteractiveWrite(ctx, time.Now().Add(20*time.Millisecond))
	if tx, err := s.db.BeginTx(edit, nil); err == nil {
		tx.Rollback()
		t.Fatal("second writer admitted")
	} else if !errors.Is(err, ErrWriteLockBusy) || ctx.Err() != nil {
		t.Fatalf("writer admission: %v", err)
	}
	if stage, reason := admission.Refusal(); stage != "write.lock_wait" || reason != "write_lock_busy" {
		t.Fatalf("writer refusal: %q/%q", stage, reason)
	}
}

func TestSQLiteWriterPoolDeadline(t *testing.T) {
	s, err := OpenSQLite(filepath.Join(t.TempDir(), "deadline.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	// A standalone statement or connection can be ahead of the transaction.
	conn, err := s.db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	for _, requestFirst := range []bool{true, false} {
		timeout, budget := 20*time.Millisecond, 2*time.Second
		if !requestFirst {
			timeout, budget = budget, timeout
		}
		ctx, cancel := context.WithTimeout(t.Context(), timeout)
		edit, admission := WithInteractiveWrite(ctx, time.Now().Add(budget))
		tx, err := s.db.BeginTx(edit, nil)
		cancel()
		if tx != nil {
			tx.Rollback()
		}
		if admission.queueWait.Load() <= 0 {
			t.Error("pool wait was not charged")
		}
		if requestFirst && !errors.Is(err, ErrDatabaseUnavailable) || !requestFirst && !errors.Is(err, ErrWriteLockBusy) {
			t.Errorf("request deadline first=%v: %v", requestFirst, err)
		}
	}
}

func TestSQLiteWriterPriority(t *testing.T) {
	s, err := OpenSQLite(filepath.Join(t.TempDir(), "priority.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	held, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Rollback()
	order := make(chan string, 2)
	enqueue := func(ctx context.Context, name string, front int) {
		t.Helper()
		go func() {
			tx, err := s.db.BeginTx(ctx, nil)
			if err != nil {
				order <- err.Error()
				return
			}
			order <- name
			tx.Rollback()
		}()
		for {
			if f, b := s.db.sqliteWriter.waitersForTesting(); f == front && b == 1 {
				return
			}
			select {
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			case <-time.After(time.Millisecond):
			}
		}
	}
	enqueue(WithColdWork(ctx, "worker"), "job", 0)
	edit, _ := WithInteractiveWrite(ctx, time.Time{})
	enqueue(edit, "edit", 1)
	if err := held.Commit(); err != nil {
		t.Fatal(err)
	}
	if first, second := <-order, <-order; first != "edit" || second != "job" {
		t.Fatalf("writer order: %s, %s", first, second)
	}
}

func TestSQLiteProgressRenewalWaitsForWriter(t *testing.T) {
	s, err := OpenSQLite(filepath.Join(t.TempDir(), "progress.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	held, err := s.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Rollback()
	waits := s.db.Stats().WaitCount
	ctx, cancel := context.WithTimeout(WithColdWork(t.Context(), "project progress"), 30*time.Millisecond)
	defer cancel()
	err = s.renewProgressClaim(ctx, PostCommitJob{Kind: PostCommitProjectProgress}, time.Now())
	if !errors.Is(err, context.DeadlineExceeded) || s.db.Stats().WaitCount != waits {
		t.Fatalf("renewal reached the pool ahead of admission: %v", err)
	}
}

func TestSQLiteUncontendedLateWrite(t *testing.T) {
	s, err := OpenSQLite(filepath.Join(t.TempDir(), "late.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	// Transferring a file may take longer than the write admission window.
	ctx, _ := WithInteractiveWrite(t.Context(), time.Now().Add(-time.Second))
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func TestSQLiteWriterLateAdmission(t *testing.T) {
	s, err := OpenDatabase(DatabaseConfig{Driver: "sqlite", Path: filepath.Join(t.TempDir(), "late.db"), MaxOpenConns: 2})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	held, err := s.db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()

	// The admission window has closed, but the second connection is free.
	waits := s.db.Stats().WaitCount
	edit, _ := WithInteractiveWrite(ctx, time.Now())
	tx, err := s.db.BeginTx(edit, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	full, _ := WithInteractiveWrite(ctx, time.Now())
	if extra, err := s.db.BeginTx(full, nil); err == nil {
		extra.Rollback()
		t.Fatal("admitted a third transaction")
	} else if !errors.Is(err, ErrWriteLockBusy) || ctx.Err() != nil || s.db.Stats().WaitCount != waits {
		t.Fatalf("full pool admission: %v, request error: %v, waits: %d", err, ctx.Err(), s.db.Stats().WaitCount-waits)
	}
}

func TestSQLiteWriterAfterUpload(t *testing.T) {
	s, err := OpenSQLite(filepath.Join(t.TempDir(), "upload.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	// Storage can take a minute even when the body was already buffered.
	edit, admission := WithInteractiveWrite(ctx, time.Now().Add(-time.Minute), s)
	held, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Rollback()
	done := make(chan error, 1)
	go func() {
		tx, err := s.db.BeginTx(edit, nil)
		if err == nil {
			err = tx.Commit()
		}
		done <- err
	}()
	for {
		if front, _ := s.db.sqliteWriter.waitersForTesting(); front == 1 {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("edit did not queue: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(time.Millisecond):
		}
	}
	if err := held.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, waits := admission.LockWait(); waits != 1 {
		t.Fatalf("writer waited %d times", waits)
	}
}

func TestSQLiteWriterSharedDeadline(t *testing.T) {
	s, err := OpenSQLite(filepath.Join(t.TempDir(), "shared.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	edit, admission := WithInteractiveWrite(ctx, time.Time{}, s)
	first, err := s.db.BeginTx(edit, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := first.Commit(); err != nil {
		t.Fatal(err)
	}
	// The earlier queues consumed the ordinary request's full allowance.
	admission.noteWorkWait(InteractiveWriteAdmissionBudget() / 2)
	admission.noteLockWait(InteractiveWriteAdmissionBudget() / 2)
	for _, stage := range []string{"view", "slot"} {
		live, refused, end := WithLegacyViewBusyRecorder(edit)
		lane := make(chan struct{}, 1)
		lane <- struct{}{}
		if stage == "view" {
			err = s.metadataResidency.waitLegacyViewLane(live, lane, "edit")
		} else {
			queue := s.metadataResidency.coldQueue()
			for range cap(queue.slot) {
				queue.slot <- struct{}{}
			}
			err = queue.acquire(live)
			for range cap(queue.slot) {
				<-queue.slot
			}
		}
		end()
		if !errors.Is(err, ErrColdMetadataBusy) || !refused() || ctx.Err() != nil {
			t.Fatalf("%s: %v, request: %v", stage, err, ctx.Err())
		}
	}
	s.writeMu.Lock()
	err = s.writeMu.LockContext(edit)
	s.writeMu.Unlock()
	if !errors.Is(err, ErrWriteLockBusy) || ctx.Err() != nil {
		t.Fatalf("store retry: %v, request: %v", err, ctx.Err())
	}
	held, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	release := sync.OnceFunc(func() { _ = held.Rollback() })
	defer release()
	if tx, err := s.db.BeginTx(edit, nil); err == nil {
		tx.Rollback()
		t.Fatal("admitted second transaction")
	} else if !errors.Is(err, ErrWriteLockBusy) || ctx.Err() != nil {
		t.Fatalf("writer retry: %v, request: %v", err, ctx.Err())
	}

	// A conflict retry shares a fresh, bounded lock window with its refresh.
	defer admission.beginLockRetry()()
	time.AfterFunc(30*time.Millisecond, release)
	retry, err := s.db.BeginTx(edit, nil)
	if err != nil {
		t.Fatal("retry", err)
	}
	retry.Rollback()
}
