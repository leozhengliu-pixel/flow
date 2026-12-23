package store

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

// Observe the blocking admission select directly. Cancel the inner query
// there so a regression never has to wait for the work timeout.
type bootstrapPolicyWaitProbe struct {
	context.Context
	work   *metadataWorkBudget
	cancel context.CancelFunc
	waited atomic.Bool
}

func (p *bootstrapPolicyWaitProbe) Done() <-chan struct{} {
	p.work.mu.Lock()
	waiting := p.work.waiting
	p.work.mu.Unlock()
	if waiting != 0 {
		p.waited.Store(true)
		p.cancel()
	}
	return p.Context.Done()
}

func TestBootstrapPolicyWorkWhileProjected(t *testing.T) {
	f, view, workspace := coldIncrementalFixture(t)
	pool := view.db
	limit := pool.Stats().MaxOpenConnections
	pool.SetMaxOpenConns(1)
	defer pool.SetMaxOpenConns(limit)
	start := view.MetadataWorkUsedForTesting()
	for _, mode := range []string{"occupied", "available", "nested", "undersized", "released"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			ctx, _ = withMetadataWorkDemand(ctx)
			var called, waited bool
			read, err := view.beginIssueBootstrapRead(WithResidentBootstrap(ctx), workspace, f.data.Viewer.ID, nil, func(snapshot context.Context, _ *IssueBootstrapRead) error {
				called = true
				held, ok := snapshot.Value(workspaceReadKey{}).(workspaceRead)
				if !ok || held.database != pool || held.reader == nil || pool.Stats().InUse != 1 {
					t.Fatal("projection did not own the only connection")
				}
				if mode == "nested" || mode == "undersized" || mode == "released" {
					size := 2 << 20
					if mode == "undersized" {
						size--
					}
					parent, release, err := view.tryAdmitAdditionalMetadataWork(snapshot, size)
					if err != nil {
						t.Fatal(err)
					}
					snapshot = parent
					if mode == "released" {
						release()
					} else {
						defer release()
					}
				}
				if mode == "occupied" || mode == "nested" {
					release, err := view.HoldMetadataWorkForTesting(view.MetadataWorkLimitForTesting() - view.MetadataWorkUsedForTesting())
					if err != nil {
						t.Fatal(err)
					}
					defer release()
				}
				before := view.MetadataWorkUsedForTesting()
				query, stop := context.WithCancel(snapshot)
				defer stop()
				probe := &bootstrapPolicyWaitProbe{Context: query, cancel: stop, work: view.metadataResidency.work}
				_, _, err := view.AuthenticationProviderPolicy(probe, workspace, SessionAuthentication{})
				waited = probe.waited.Load()
				if used := view.MetadataWorkUsedForTesting(); used != before {
					t.Errorf("policy changed existing charge from %d to %d", before, used)
				}
				return err
			})
			if read != nil {
				read.Close()
			}
			valid := err == nil
			switch mode {
			case "occupied":
				valid = MetadataWorkContended(err)
			case "undersized", "released":
				valid = errors.Is(err, ErrMetadataWorkBudget)
			}
			if !called || waited || !valid {
				t.Errorf("callback=%t queuedWithConnection=%t err=%v", called, waited, err)
			}
			if used, busy := view.MetadataWorkUsedForTesting(), pool.Stats().InUse; used != start || busy != 0 {
				t.Errorf("after projection work=%d want=%d SQL in use=%d", used, start, busy)
			}
		})
	}
}

func TestBootstrapPolicyWorkRetry(t *testing.T) {
	f, view, workspace := coldIncrementalFixture(t)
	pool := view.db
	limit := pool.Stats().MaxOpenConnections
	pool.SetMaxOpenConns(1)
	defer pool.SetMaxOpenConns(limit)
	start := view.MetadataWorkUsedForTesting()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	attempts := 0
	var peer chan error
	read, err := view.BeginIssueBootstrapRead(WithResidentBootstrap(ctx), workspace, f.data.Viewer.ID, nil, func(snapshot context.Context, _ *IssueBootstrapRead) error {
		attempts++
		if attempts == 1 {
			if pool.Stats().InUse != 1 {
				t.Fatal("expected projection to own the connection")
			}
			release, err := view.HoldMetadataWorkForTesting(view.MetadataWorkLimitForTesting() - view.MetadataWorkUsedForTesting())
			if err != nil {
				t.Fatal(err)
			}
			// The peer cannot return its allowance before this transaction ends.
			peer = make(chan error, 1)
			go func() {
				err := pool.PingContext(ctx)
				release()
				peer <- err
			}()
		}
		_, _, err := view.AuthenticationProviderPolicy(snapshot, workspace, SessionAuthentication{})
		return err
	})
	if read != nil {
		read.Close()
	}
	if peer != nil {
		if err := <-peer; err != nil {
			t.Errorf("peer failed to acquire the released connection: %v", err)
		}
	}
	if attempts != 2 || err != nil || read == nil {
		t.Errorf("attempts=%d err=%v", attempts, err)
	}
	if used, busy := view.MetadataWorkUsedForTesting(), pool.Stats().InUse; used != start || busy != 0 {
		t.Errorf("after retry work=%d want=%d SQL in use=%d", used, start, busy)
	}
}
