package store

import (
	"testing"
	"testing/synctest"
	"time"
)

func TestToolRequestColdWait(t *testing.T) {
	for _, engine := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(engine, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) { testToolRequestWait(t, engine) })
		})
	}
}

func testToolRequestWait(t *testing.T, engine string) {
	s := &SQLiteStore{dialect: engine, db: &sqlDatabase{}}
	ctx, request := WithInteractiveWrite(t.Context(), time.Now().Add(-time.Minute), s)
	request.noteWorkWait(InteractiveWriteAdmissionBudget())
	ctx, refused, end := WithLegacyViewBusyRecorder(ctx)
	defer end()
	r := &metadataResidency{}
	lane := make(chan struct{}, 1)
	lane <- struct{}{}
	time.AfterFunc(30*time.Millisecond, func() { <-lane })
	if err := r.waitLegacyViewLane(WithColdTool(ctx), lane, "tool"); err != nil || refused() {
		t.Fatalf("view lane: %v", err)
	}
	<-lane
	q := &coldSlotQueue{slot: make(chan struct{}, 1)}
	q.limit.Store(1)
	q.timeout.Store(int64(time.Second))
	if err := q.acquire(ctx); err != nil {
		t.Fatal(err)
	}
	time.AfterFunc(30*time.Millisecond, q.release)
	if err := q.acquire(WithColdTool(ctx)); err != nil || refused() {
		t.Fatalf("tool COLD slot: %v", err)
	}
	defer q.release()
	if engine == "sqlite" {
		tool := WithColdTool(ctx)
		if writeLockClassFrom(tool) != writeLockInteractive {
			t.Fatal("tool lost write priority")
		}
		s.writeMu.Lock()
		time.AfterFunc(time.Second, s.writeMu.Unlock)
		if err := s.writeMu.LockContext(tool); err != nil {
			t.Fatal(err)
		}
		s.writeMu.Unlock()
		remaining := InteractiveWriteAdmissionBudget() - time.Second
		time.Sleep(time.Minute)
		started := time.Now()
		if err := q.acquire(tool); err != ErrColdMetadataBusy || time.Since(started) != min(remaining, time.Second) {
			t.Fatal("tool queue did not keep its own limit", err)
		}
		if got := time.Until(WriteAdmissionFrom(tool).Deadline()); got != remaining-time.Second {
			t.Fatalf("remaining after lock and slot waits: %v", got)
		}
		if got := time.Until(WriteAdmissionFrom(WithColdTool(ctx)).Deadline()); got != InteractiveWriteAdmissionBudget() {
			t.Fatalf("next tool inherited a wait: %v", got)
		}
	}
	if err := q.acquire(ctx); err != ErrColdMetadataBusy {
		t.Fatalf("ordinary write should keep its admission deadline: %v", err)
	}
}

func TestCoordinatedSQLiteToolWait(t *testing.T) {
	s := &SQLiteStore{dialect: "sqlite", db: &sqlDatabase{}}
	s.db.sqliteCoordinated.Store(true)
	ctx, request := WithInteractiveWrite(t.Context(), time.Now().Add(-time.Minute), s)
	ctx, _, end := WithLegacyViewBusyRecorder(ctx)
	defer end()
	tool := WithColdTool(WithToolWriteOutcome(ctx))
	if WriteAdmissionFrom(tool) != request || time.Until(request.Deadline()) > 0 {
		t.Fatal("changed coordinated deadline")
	}
	defer request.beginLockRetry()()
	if request.lockDeadline() != request.Deadline() {
		t.Fatal("changed coordinated lock wait")
	}
	lane := make(chan struct{}, 1)
	lane <- struct{}{}
	r := &metadataResidency{}
	if err := r.waitLegacyViewLane(tool, lane, "tool"); err != ErrColdMetadataBusy {
		t.Fatal(err)
	}
}
