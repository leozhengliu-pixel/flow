package store

import (
	"context"
	"errors"
	"path/filepath"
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
		edit, _ := WithInteractiveWrite(ctx, time.Now().Add(budget))
		tx, err := s.db.BeginTx(edit, nil)
		cancel()
		if tx != nil {
			tx.Rollback()
		}
		if requestFirst && !errors.Is(err, ErrDatabaseUnavailable) || !requestFirst && !errors.Is(err, ErrWriteLockBusy) {
			t.Errorf("request deadline first=%v: %v", requestFirst, err)
		}
	}
}
