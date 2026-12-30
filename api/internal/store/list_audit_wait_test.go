package store

import (
	"context"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

func TestListAuditPoolCancellation(t *testing.T) {
	f := journalScaleDatabase(t)
	pool := f.db.DB
	old := pool.Stats().MaxOpenConnections
	pool.SetMaxOpenConns(1)
	defer pool.SetMaxOpenConns(old)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	held, err := pool.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	before := pool.Stats().WaitCount
	go func() {
		defer close(done)
		done <- f.AppendListAuditEntries(ctx, f.data.Workspace.ID, domain.AuditLogEntry{
			ID: idgen.New("audit_"), Action: "signal", ResourceType: "list_read", ResourceID: "session", CreatedAt: time.Now().UTC(),
		})
	}()
	defer func() {
		cancel()
		_ = held.Close()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Error("audit did not finish after pool release")
		}
	}()
	timeout := time.NewTimer(3 * time.Second)
	defer timeout.Stop()
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for pool.Stats().WaitCount == before {
		select {
		case <-tick.C:
		case <-timeout.C:
			t.Fatal("audit did not reach the write pool")
		}
	}
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Error("unexpected success with the pool occupied")
		}
	case <-time.After(time.Second):
		t.Error("list audit still waiting for SQL after worker cancellation")
	}
}
