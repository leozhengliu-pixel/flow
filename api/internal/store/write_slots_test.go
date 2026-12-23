package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func writeSlotTotals() (taken, released int64) {
	for name, value := range SaveCounts() {
		if strings.HasPrefix(name, "save.writeSlots.") && strings.HasSuffix(name, ".taken") {
			taken += value
		} else if strings.HasPrefix(name, "save.writeSlots.") && strings.HasSuffix(name, ".released") {
			released += value
		}
	}
	return taken, released
}

func (s *writeSlots) state() (held, waiting int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.held, s.waiting.Len()
}

func awaitWriteSlotWaiters(t *testing.T, s *writeSlots, want int) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
		if _, waiting := s.state(); waiting == want {
			return
		} else if time.Now().After(deadline) {
			t.Fatalf("%d transactions wait, want %d", waiting, want)
		}
	}
}

func TestWriteSlotsServeWaitersInOrder(t *testing.T) {
	var slots writeSlots
	heldBefore, waitingBefore, _ := WriteSlotsNow()
	takenBefore, releasedBefore := writeSlotTotals()
	gaveUpBefore := SaveCounts()["save.writeSlots.order.gaveUp"]
	var open []*writeSlot
	for range writeSlotLimit {
		slot, err := slots.acquire(t.Context(), "order")
		if err != nil {
			t.Fatal(err)
		}
		open = append(open, slot)
	}
	const waiters, cancelled = 5, 1
	type arrival struct {
		index int
		slot  *writeSlot
		err   error
	}
	arrivals := make(chan arrival, waiters)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	for i := range waiters {
		wait := t.Context()
		if i == cancelled {
			wait = ctx
		}
		go func() {
			slot, err := slots.acquire(wait, "order")
			arrivals <- arrival{i, slot, err}
		}()
		awaitWriteSlotWaiters(t, &slots, i+1)
	}
	if _, waiting, _ := WriteSlotsNow(); waiting-waitingBefore != waiters {
		t.Errorf("gauge shows %d waiting, want %d", waiting-waitingBefore, waiters)
	}
	cancel()
	if got := <-arrivals; got.index != cancelled || !errors.Is(got.err, context.Canceled) || got.slot != nil {
		t.Fatalf("cancelled waiter: %+v", got)
	}
	awaitWriteSlotWaiters(t, &slots, waiters-1)
	for _, want := range []int{0, 2, 3, 4} {
		open[0].release()
		open[0].release() // a rollback after the commit
		got := <-arrivals
		if got.err != nil || got.index != want {
			t.Fatalf("waiter %d arrived, want %d (%v)", got.index, want, got.err)
		}
		if held, _ := slots.state(); held != writeSlotLimit {
			t.Fatalf("%d slots in use, want %d", held, writeSlotLimit)
		}
		open = append(open[1:], got.slot)
	}
	for _, slot := range open {
		slot.release()
	}
	if held, waiting := slots.state(); held != 0 || waiting != 0 {
		t.Errorf("%d in use and %d waiting at the end", held, waiting)
	}
	if held, waiting, _ := WriteSlotsNow(); held != heldBefore || waiting != waitingBefore {
		t.Errorf("gauges ended at %d in use and %d waiting, began at %d and %d", held, waiting, heldBefore, waitingBefore)
	}
	taken, released := writeSlotTotals()
	if want := int64(writeSlotLimit + waiters - 1); taken-takenBefore != want || released-releasedBefore != want {
		t.Errorf("%d taken and %d released, want %d each", taken-takenBefore, released-releasedBefore, want)
	}
	if got := SaveCounts()["save.writeSlots.order.gaveUp"] - gaveUpBefore; got != 1 {
		t.Errorf("%d gave up, want 1", got)
	}
}

func TestWriteSlotsComeBackAfterEveryEnd(t *testing.T) {
	f := journalScaleDatabase(t)
	if f.dialect == "sqlite" {
		t.Skip("SQLite has a single writer")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	free := func(after string) {
		t.Helper()
		if held, waiting := f.db.writeSlots.state(); held != 0 || waiting != 0 {
			t.Fatalf("after %s: %d in use and %d waiting", after, held, waiting)
		}
	}
	begin := func() *sqlTx {
		t.Helper()
		tx, err := f.db.BeginTx(ctx, f.recordTxOptions())
		if err != nil {
			t.Fatal(err)
		}
		return tx
	}
	free("the fixture")
	tx := begin()
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	free("commit")
	_ = tx.Rollback()
	free("commit and rollback")
	if err := begin().Rollback(); err != nil {
		t.Fatal(err)
	}
	free("rollback")
	if _, err := f.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelLinearizable}); err == nil {
		t.Fatal("the driver accepted an isolation level it does not have")
	}
	free("failed BEGIN")

	var open, most atomic.Int64
	var group sync.WaitGroup
	for range 4 * writeSlotLimit {
		group.Go(func() {
			for range 5 {
				tx, err := f.db.BeginTx(ctx, f.recordTxOptions())
				if err != nil {
					t.Error(err)
					return
				}
				now := open.Add(1)
				for seen := most.Load(); now > seen && !most.CompareAndSwap(seen, now); seen = most.Load() {
				}
				time.Sleep(2 * time.Millisecond)
				open.Add(-1)
				if err := tx.Commit(); err != nil {
					t.Error(err)
				}
			}
		})
	}
	group.Wait()
	if most.Load() != writeSlotLimit {
		t.Errorf("at most %d write transactions were open, want %d", most.Load(), writeSlotLimit)
	}
	free("the load")

	for range writeSlotLimit {
		defer begin().Rollback()
	}
	// Reads need no slot, and a writer that begins under the store lock does
	// not wait for transactions that may need that lock.
	read, err := f.db.BeginTx(ctx, metadataReadOptions(f.dialect))
	if err != nil {
		t.Fatal(err)
	}
	_ = read.Rollback()
	renamed := f.data.Workspace
	renamed.Name += " renamed"
	if _, err := f.UpdateWorkspace(ctx, renamed.URLKey, renamed); err != nil {
		t.Fatalf("rename while every slot is taken: %v", err)
	}
	short, stop := context.WithTimeout(ctx, 20*time.Millisecond)
	defer stop()
	if _, err := f.db.BeginTx(short, f.recordTxOptions()); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("one more write transaction: %v", err)
	}
	if held, waiting := f.db.writeSlots.state(); held != writeSlotLimit || waiting != 0 {
		t.Fatalf("%d in use and %d waiting after a waiter gave up", held, waiting)
	}
}

// Every slot is taken by others, before the transaction of the save or right
// after it has committed.
func TestDocumentSaveWithEveryWriteSlotTaken(t *testing.T) {
	for _, mode := range []string{"before the transaction", "after the commit"} {
		t.Run(mode, func(t *testing.T) {
			f := journalScaleDatabase(t)
			if f.dialect == "sqlite" {
				t.Skip("SQLite has a single writer")
			}
			workspace, ref := f.data.Workspace.URLKey, "document_point_00"
			seedDocumentPointDocuments(t, f, time.Now().UTC())
			view := documentPointView(t, f)
			view.metadataResidency.requireCoverage = true
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			var others []*sqlTx
			take := func() {
				for range writeSlotLimit {
					tx, err := f.db.BeginTx(ctx, f.recordTxOptions())
					if err != nil {
						t.Error(err)
						return
					}
					others = append(others, tx)
				}
			}
			giveBack := func() {
				for _, tx := range others {
					_ = tx.Rollback()
				}
				others = nil
			}
			defer giveBack()
			attempts := 0
			f.db.commitHooks.Store(&commitHooks{
				beforeCommit: func(tx *sqlTx) {
					if tx.metadataCommitStamps[workspace] != nil {
						attempts++
					}
				},
				afterCommit: func(tx *sqlTx) {
					if mode == "after the commit" && tx.metadataCommitStamps[workspace] != nil {
						take()
					}
				},
			})
			defer f.db.commitHooks.Store(nil)
			before := SaveCounts()
			if mode == "before the transaction" {
				take()
			}
			outcome := &residentWriteOutcome{}
			var handled bool
			var err error
			done := make(chan struct{})
			go func() {
				defer close(done)
				save := WithWriteSlotKind(withMutationAggregateID(ctx, ref), "PATCH", "/api/documents/"+ref)
				save = WithMetadataOutputOwner(save, func(close func()) bool { t.Cleanup(close); return true })
				profile := &documentUpdateImageProfile{request: DocumentUpdateWriteRequest{Ref: ref, EditorSave: true}}
				handled, err = view.writeResidentDocument(save, workspace, "document.updated", nil, profile, func(data *domain.Bootstrap) (string, error) {
					data.Documents[0].Title = "Saved " + mode
					return ref, nil
				}, false, outcome)
			}()
			if mode == "before the transaction" {
				awaitWriteSlotWaiters(t, &f.db.writeSlots, 1)
				time.Sleep(mysqlDocumentSaveCommitLimit + 100*time.Millisecond)
				giveBack()
			}
			<-done
			if !handled || !outcome.written || err != nil || attempts != 1 {
				t.Fatalf("handled=%v written=%v attempts=%d err=%v", handled, outcome.written, attempts, err)
			}
			if taken := SaveCounts()["save.writeSlots.document.update.taken"] - before["save.writeSlots.document.update.taken"]; taken != 1 {
				t.Errorf("the save took %d slots", taken)
			}
			var number sql.NullInt64
			if err := f.db.QueryRowContext(ctx, `SELECT seq FROM domain_events WHERE event_type='document.updated' AND aggregate_id=?`, eventAggregateKey(ref)).Scan(&number); err != nil || !number.Valid {
				t.Errorf("event number %v, %v", number, err)
			}
			giveBack()
			if held, waiting := f.db.writeSlots.state(); held != 0 || waiting != 0 {
				t.Errorf("%d in use and %d waiting at the end", held, waiting)
			}
		})
	}
}

func TestWriteSlotKinds(t *testing.T) {
	for _, tc := range []struct{ method, path, want string }{
		{"PATCH", "/api/documents/d1", "document.update"},
		{"PATCH", "/api/issue-records/i1", "issue.update"},
		{"POST", "/api/issue-records/i1/comments", "issue.comment"},
		{"PATCH", "/api/projects/p1", "project.update"},
		{"POST", "/api/issue-records", "other"},
		{"DELETE", "/api/documents/d1", "other"},
	} {
		if got := WithWriteSlotKind(t.Context(), tc.method, tc.path).Value(writeSlotKindKey{}); got != tc.want {
			t.Errorf("%s %s is %v, want %s", tc.method, tc.path, got, tc.want)
		}
	}
}
