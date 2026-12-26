package store

import (
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"
)

func TestToolRequestColdWait(t *testing.T) {
	for _, engine := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(engine, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				testToolRequestWait(t, &SQLiteStore{dialect: engine, db: &sqlDatabase{}})
			})
		})
	}
}

func TestCoordinatedSQLiteToolWait(t *testing.T) {
	s, err := OpenSQLite(filepath.Join(t.TempDir(), "tools.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	s.SetWorkspaceCoordinator(deletionCoordinator{})
	synctest.Test(t, func(t *testing.T) { testToolRequestWait(t, s) })
}

func testToolRequestWait(t *testing.T, s *SQLiteStore) {
	ctx, request := WithInteractiveWrite(t.Context(), time.Time{}, s)
	request.noteWorkWait(InteractiveWriteAdmissionBudget())
	ctx, refused, end := WithLegacyViewBusyRecorder(ctx)
	defer end()
	time.Sleep(time.Minute)
	if s.coordinator != nil {
		ctx = WithToolWriteOutcome(ctx)
		if WriteAdmissionFrom(WithColdTool(ctx)) != request || time.Until(request.Deadline()) > 0 {
			t.Fatal("changed coordinated deadline")
		}
	}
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
	if s.coordinator != nil {
		restore := request.beginLockRetry()
		if left := time.Until(request.lockDeadline()); left != InteractiveWriteAdmissionBudget() {
			t.Fatalf("conflict retry window: %v", left)
		}
		s.writeMu.Lock()
		time.AfterFunc(time.Second, s.writeMu.Unlock)
		if err := s.writeMu.LockContext(ctx); err != nil {
			t.Fatal(err)
		}
		s.writeMu.Unlock()
		restore()
		if request.lockDeadline() != request.Deadline() {
			t.Fatal("retry window outlived the retry")
		}
	} else if s.dialect == "sqlite" {
		tool := WithColdTool(ctx)
		if writeCommitMark(tool) != writeCommitMark(ctx) {
			t.Fatal("tool without an outcome lost the request commit mark")
		}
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
