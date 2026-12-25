package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// Isolate cross-project invalidation from SQL lock contention. Each callback
// has released its preparation snapshot. Hold it until all current attempts
// have the same epoch, then let exactly one new directory member commit.
func TestProjectSummaryLatencyDirectory(t *testing.T) {
	for _, ready := range []bool{false, true} {
		t.Run(fmt.Sprintf("registered=%t", ready), func(t *testing.T) {
			f, _, ws := coldIncrementalFixture(t)
			const n = 4
			var actors [n]domain.User
			var tokens [n]string
			for i := range actors {
				actors[i], tokens[i] = rotationMember(t, f, ready)
			}
			before := readSummaryRotation(t, f, actors[0], ready, false)
			views := []*SQLiteStore{coldIncrementalReloadedView(t, f, ws), coldIncrementalReloadedView(t, f, ws)}
			ids := [n]string{summaryProjectID, "ci-project-08", "ci-project-02", "ci-project-11"}
			type counts struct{ sql, headers, callbacks, stale, retries, rootWrites, appendTail, fenced int }
			type writer struct {
				arrived, resume chan struct{}
				done            chan error
				counts
			}
			var workers [n]writer
			var mu sync.Mutex
			var events []domain.RealtimeEvent
			for _, view := range views {
				view.SetRealtimeSink(func(workspace string, e domain.RealtimeEvent) {
					mu.Lock()
					defer mu.Unlock()
					if workspace != ws || e.Type != "project.updated" {
						t.Error("unexpected publication")
					}
					events = append(events, e)
				})
			}
			ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
			var group sync.WaitGroup
			defer func() { cancel(); group.Wait() }()
			wait := func(i int, expectCallback bool) {
				t.Helper()
				w := &workers[i]
				select {
				case <-w.arrived:
					if !expectCallback {
						t.Fatalf("writer %d retried without a new peer", i)
					}
				case err := <-w.done:
					if err != nil || expectCallback {
						t.Fatalf("writer %d returned, expected callback=%t err=%v counts=%+v", i, expectCallback, err, w.counts)
					}
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
			}
			release := func(i int) {
				t.Helper()
				select {
				case workers[i].resume <- struct{}{}:
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
			}
			for i, id := range ids {
				w := &workers[i]
				w.arrived, w.resume, w.done = make(chan struct{}), make(chan struct{}), make(chan error, 1)
				group.Go(func() {
					actor := actors[i]
					write := WithProjectResourceSession(summaryEditContext(ctx, actor), tokens[i], allowProjectFixtureMethod)
					write = WithAuditRequest(write, AuditRequest{UserID: actor.ID, ActorID: actor.ID, ActorType: AuditActorUser})
					write, trace := startMutationTrace(write)
					write = WithSQLStatementObserver(write, func(q string) {
						w.sql++
						switch {
						case strings.HasPrefix(q, "SELECT m.generation,b.version,e.epoch,"):
							w.headers++
						case strings.HasPrefix(q, "UPDATE workspace_states SET") || strings.HasPrefix(q, "INSERT INTO workspace_states"):
							w.rootWrites++
						case strings.HasPrefix(q, "SELECT MAX(collection_order) FROM workspace_metadata_records WHERE workspace_key=? AND field='users'"):
							w.appendTail++
						}
					})
					scope := MetadataRecordScope{Write: []RecordKey{{"projects", id}}}
					summary := "isolated " + id
					handled, err := views[i%2].TryProjectSummary(write, ws, f.data.Workspace.ID, id, domain.ProjectMutationInput{Summary: &summary}, scope, func(b *domain.Bootstrap) error {
						w.callbacks++
						if b.Viewer.ID != actor.ID || b.ViewerRole != "member" || len(b.Projects) != 1 || b.Projects[0].ID != id {
							return errors.New("wrong project or actor")
						}
						select {
						case w.arrived <- struct{}{}:
						case <-ctx.Done():
							return ctx.Err()
						}
						select {
						case <-w.resume:
						case <-ctx.Done():
							return ctx.Err()
						}
						b.Projects[0].Summary = summary
						b.Projects[0].UpdatedAt = time.Now().UTC()
						return nil
					})
					if err == nil && !handled {
						err = errors.New("summary not handled")
					}
					for _, stage := range trace.stages {
						switch stage.name {
						case "summary-stale-epoch":
							w.stale++
						case "retry":
							w.retries++
						case "summary-fenced":
							w.fenced++
						}
					}
					w.done <- err
				})
				wait(i, true)
			}
			for i := range ids {
				release(i)
				wait(i, false)
				if !ready {
					for j := i + 1; j < n; j++ {
						release(j)
						wait(j, true)
					}
				}
			}
			group.Wait()
			if len(events) != n {
				t.Fatalf("events=%d", len(events))
			}
			totalSQL, calls := 0, 0
			for i, id := range ids {
				c := workers[i].counts
				totalSQL += c.sql
				calls += c.callbacks
				t.Logf("writer %d %+v", i, c)
				retries, tail := 0, 0
				if !ready {
					retries, tail = i, 1
				}
				if c.stale != retries || c.retries != retries || c.headers != retries+1 || c.callbacks != retries+1 || c.fenced != 1 || c.rootWrites != 0 || c.appendTail != tail {
					t.Errorf("writer %d unexpected amplification %+v", i, c)
				}
				e := events[i]
				if e.AggregateID != id || e.ActorID != actors[i].ID || e.ID == "" || f.DomainEventSeq(t.Context(), e.ID) <= 0 {
					t.Fatalf("writer %d missing numbered publication", i)
				}
				if documentPointStoredProject(t, f, id).Summary != "isolated "+id {
					t.Fatalf("writer %d summary missing", i)
				}
				var count int
				if err := f.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND event_type='project.updated' AND aggregate_id=?", f.data.Workspace.ID, id).Scan(&count); err != nil || count != 1 {
					t.Fatalf("writer %d events=%d err=%v", i, count, err)
				}
			}
			after := readSummaryRotation(t, f, actors[0], true, false)
			var added int64
			if !ready {
				added = n
			}
			t.Logf("registered=%t callbacks=%d observedSQL=%d rootDelta=%d epochDelta=%d usersDelta=%d", ready, calls, totalSQL, after.root-before.root, after.epoch-before.epoch, after.usersField-before.usersField)
			if after.root != before.root || after.epoch-before.epoch != added || after.usersField-before.usersField != added || !resourceWireEqual(after.viewer, before.viewer) || !resourceWireEqual(after.account, before.account) {
				t.Fatal("unexpected default, root, epoch or directory transition")
			}
		})
	}
}

// Probe the caller's return boundary, not a wall-clock latency threshold.
// On network databases the first numbering SQL runs after local installation.
// A stalled sink can delay the return even when a numbered event already exists.
func TestProjectSummaryLatencyDelivery(t *testing.T) {
	f, _, ws := coldIncrementalFixture(t)
	actor, token := rotationMember(t, f, true)
	view := coldIncrementalReloadedView(t, f, ws)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	var group sync.WaitGroup
	phases := make(chan string)
	resume := make(chan struct{})
	done := make(chan error, 1)
	stop := func(stage string) {
		select {
		case phases <- stage:
		case <-ctx.Done():
			return
		}
		select {
		case <-resume:
		case <-ctx.Done():
		}
	}
	var committed, numbering, sequenced, delivered bool
	var event domain.RealtimeEvent
	f.db.commitHooks.Store(&commitHooks{
		beforeCommit: func(tx *sqlTx) {
			if tx.metadataCommitStamps[ws] != nil {
				stop("committing")
			}
		},
		afterCommit: func(tx *sqlTx) {
			if tx.metadataCommitStamps[ws] != nil {
				committed = true
				stop("committed")
			}
		},
		afterSequence: func(tx *sqlTx) {
			if tx.metadataCommitStamps[ws] != nil {
				sequenced = true
				stop("sequenced")
			}
		},
	})
	defer func() { cancel(); group.Wait(); f.db.commitHooks.Store(nil) }()
	view.SetRealtimeSink(func(workspace string, e domain.RealtimeEvent) {
		if workspace != ws || !sequenced || delivered {
			t.Error("incorrect sink ordering")
		}
		event = e
		delivered = true
		stop("sink")
	})
	write := WithProjectResourceSession(summaryEditContext(ctx, actor), token, allowProjectFixtureMethod)
	write = WithSQLStatementObserver(write, func(q string) {
		if committed && !sequenced && !numbering && (strings.Contains(q, "SELECT COUNT(*) FROM domain_events WHERE seq IS NULL AND") || strings.HasPrefix(q, "SELECT pg_advisory_xact_lock(")) {
			numbering = true
			stop("numbering")
		}
	})
	group.Go(func() { done <- editSummary(write, view, ws, "latency stages", nil) })
	want := []string{"committing", "committed"}
	if f.dialect != "sqlite" {
		want = append(want, "numbering")
	}
	want = append(want, "sequenced", "sink")
	for _, stage := range want {
		select {
		case got := <-phases:
			if got != stage {
				t.Fatalf("got %s before %s", got, stage)
			}
		case err := <-done:
			t.Fatalf("returned before %s: %v", stage, err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		if !view.writeMu.TryLock() {
			t.Fatalf("write lock held at %s", stage)
		}
		view.writeMu.Unlock()
		if stage == "sink" {
			if event.ActorID != actor.ID || event.AggregateID != summaryProjectID || event.Type != "project.updated" || event.ID == "" || f.DomainEventSeq(ctx, event.ID) <= 0 {
				t.Fatal("sink lacks a durable numbered event")
			}
			if documentPointStoredProject(t, f, summaryProjectID).Summary != "latency stages" {
				t.Fatal("sink precedes durable edit")
			}
		}
		select {
		case err := <-done:
			t.Fatalf("returned while %s remained blocked: %v", stage, err)
		case resume <- struct{}{}:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case stage := <-phases:
		t.Fatalf("unexpected repeated stage %s", stage)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	t.Logf("return waited for %v, write lock available at each boundary", want)
}
