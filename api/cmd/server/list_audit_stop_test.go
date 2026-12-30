package main

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestListAuditStop(t *testing.T) {
	logs := captureServerLogs(t)
	s := &server{}
	b := s.backgroundWork()
	started := make(chan struct{})
	s.queueListAudit(1, func(ctx context.Context) {
		if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > time.Second {
			t.Error("missing short list audit deadline")
		}
		close(started)
		<-ctx.Done()
	})
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		b.stop()
		t.Fatal("worker did not start")
	}
	var ran int
	job := func(context.Context) { ran++ }
	for range 31 {
		s.queueListAudit(2, job)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := s.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	if ran != 0 {
		t.Errorf("started %d queued batches after cancellation", ran)
	}
	if !strings.Contains(logs.String(), `msg="list audit entries dropped" count=62`) {
		t.Error("missing dropped entry count on shutdown")
	}
	s.queueListAudit(1, job)
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.listAudits) != 0 || b.running != 0 {
		t.Errorf("stopped server retained %d batches with %d workers", len(b.listAudits), b.running)
	}
}
