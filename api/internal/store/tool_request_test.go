package store

import (
	"testing"
	"time"
)

func TestToolRequestColdWait(t *testing.T) {
	ctx, _ := WithInteractiveWrite(t.Context(), time.Now().Add(-time.Minute))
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
	if err := q.acquire(ctx); err != ErrColdMetadataBusy {
		t.Fatalf("ordinary write should keep its admission deadline: %v", err)
	}
}
