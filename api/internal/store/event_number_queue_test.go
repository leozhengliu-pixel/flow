package store

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"flow/api/internal/idgen"
)

func TestCommittedNumberGroups(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var queue committedNumberQueue
		ctx := t.Context()
		started := make(chan []string, 5)
		release := make(chan struct{})
		run := func(ctx context.Context, ws string, ids []string) error {
			if ws != "w" || len(ids) == 0 || len(ids) == sequencingBatch {
				return nil
			}
			started <- slices.Clone(ids)
			<-release
			return nil
		}
		request := func(id string) <-chan error {
			result := make(chan error, 1)
			go func() { result <- queue.run(ctx, "w", []string{id}, run) }()
			synctest.Wait()
			return result
		}
		first := request("a")
		if ids := <-started; !slices.Equal(ids, []string{"a"}) {
			t.Fatal(ids)
		}
		second, third := request("b"), request("c")
		for _, c := range []struct {
			workspace string
			ids       []string
		}{{"peer", []string{"x"}}, {"w", nil}, {"w", make([]string, sequencingBatch)}} {
			if err := queue.run(ctx, c.workspace, c.ids, run); err != nil {
				t.Fatal(err)
			}
		}
		if len(started) != 0 || len(second) != 0 || len(third) != 0 {
			t.Fatal("late commit promoted before predecessor finished")
		}
		release <- struct{}{}
		if err := <-first; err != nil {
			t.Fatal(err)
		}
		if ids := <-started; !slices.Equal(ids, []string{"b", "c"}) {
			t.Fatal(ids)
		}
		last := request("d")
		release <- struct{}{}
		for _, done := range []<-chan error{second, third} {
			if err := <-done; err != nil {
				t.Fatal(err)
			}
		}
		if ids := <-started; !slices.Equal(ids, []string{"d"}) || len(last) != 0 {
			t.Fatal("late commit included in a sealed batch", ids)
		}
		release <- struct{}{}
		if err := <-last; err != nil || len(queue.active) != 0 {
			t.Fatal("retained group", err)
		}
	})
}

func TestCommittedNumberCancellation(t *testing.T) {
	for _, when := range []string{"waiting", "running", "follower"} {
		t.Run(when, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var queue committedNumberQueue
				ctx := t.Context()
				short, cancel := context.WithCancel(ctx)
				defer cancel()
				release := make(chan struct{})
				observed := make(chan []string, 5)
				run := func(ctx context.Context, ws string, ids []string) error {
					observed <- slices.Clone(ids)
					switch ids[0] {
					case "a":
						<-release
					case "b":
						if when == "running" {
							<-ctx.Done()
							return ctx.Err()
						}
					}
					return nil
				}
				request := func(ctx context.Context, id string) <-chan error {
					result := make(chan error, 1)
					go func() { result <- queue.run(ctx, "w", []string{id}, run) }()
					synctest.Wait()
					return result
				}
				a := request(ctx, "a")
				lead, follow := short, ctx
				if when == "follower" {
					lead, follow = ctx, short
				}
				b, c := request(lead, "b"), request(follow, "c")
				if when == "running" {
					close(release)
					synctest.Wait()
				}
				cancel()
				synctest.Wait()
				if when != "running" {
					close(release)
				}
				if err := <-a; err != nil {
					t.Fatal(err)
				}
				if when == "follower" {
					b, c = c, b
				}
				if err := <-b; !errors.Is(err, context.Canceled) {
					t.Fatal("lost cancellation", err)
				}
				if err := <-c; err != nil {
					t.Fatal("unrelated cancellation", err)
				}
				close(observed)
				var last []string
				for ids := range observed {
					last = ids
				}
				if when != "follower" && !slices.Equal(last, []string{"c"}) {
					t.Fatal("live waiter skipped independent check", last)
				}
				if len(queue.active) != 0 {
					t.Fatal("retained failed group")
				}
			})
		})
	}
}

// A missing row needs creation and a new locking read. Once present, the
// numbering transaction must use the head from its first exclusive read.
func TestSequencingLockedHead(t *testing.T) {
	f := journalScaleDatabase(t)
	if f.dialect != "mysql" {
		t.Skip("MySQL row lock")
	}
	ctx := t.Context()
	ws := idgen.New("numbering_")
	defer f.db.ExecContext(ctx, "DELETE FROM domain_event_sequencing WHERE workspace_id=?", ws)
	defer f.db.ExecContext(ctx, "DELETE FROM domain_events WHERE workspace_id=?", ws)
	defer f.db.ExecContext(ctx, "DELETE FROM workspace_event_seq WHERE workspace_id=?", ws)
	for i, mode := range []numberingMode{numberingTry, numberingTry, numberingWait} {
		id := idgen.New("evt_")
		if _, err := f.db.ExecContext(ctx, "INSERT INTO domain_events(id,event_type,aggregate_id,payload,created_at,workspace_id) VALUES(?,?,?,?,?,?)", id, "issue.updated", "counter", []byte("{}"), time.Now().UTC().Format(time.RFC3339Nano), ws); err != nil {
			t.Fatal(err)
		}
		if _, err := f.db.ExecContext(ctx, "INSERT INTO domain_event_sequencing(workspace_id,event_id,created_ms) VALUES(?,?,?)", ws, id, time.Now().UnixMilli()); err != nil {
			t.Fatal(err)
		}
		reads := 0
		probe := WithSQLStatementObserver(ctx, func(q string) {
			if strings.HasPrefix(q, "SELECT head FROM workspace_event_seq WHERE workspace_id=? FOR UPDATE") {
				reads++
			}
		})
		rows, covered, err := f.db.sequenceWorkspaceBatch(probe, ws, []string{id}, mode)
		if err != nil || covered || rows != 1 {
			t.Fatalf("batch %d rows=%d covered=%t err=%v", i, rows, covered, err)
		}
		got := f.DomainEventSeq(ctx, id)
		t.Logf("batch %d seq=%d exclusive reads=%d", i, got, reads)
		want := 1
		if i == 0 {
			want = 3 // skipped row, absent row, then newly created row
		}
		if got != int64(i+1) || reads != want {
			t.Errorf("want seq=%d and %d exclusive reads", i+1, want)
		}
	}
}

func TestCommittedNumberLeaderPanic(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var q committedNumberQueue
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		release := make(chan struct{})
		run := func(_ context.Context, _ string, ids []string) error {
			switch strings.Join(ids, ",") {
			case "first":
				<-release
			case "leader,follower":
				panic("number")
			case "follower", "next":
			default:
				t.Errorf("unexpected batch %v", ids)
			}
			return nil
		}
		start := func(id string) <-chan any {
			done := make(chan any, 1)
			go func() {
				defer func() {
					if value := recover(); value != nil {
						done <- value
					}
				}()
				done <- q.run(ctx, "w", []string{id}, run)
			}()
			synctest.Wait()
			return done
		}
		first, leader, follower := start("first"), start("leader"), start("follower")
		group := q.active["w"].next
		close(release)
		synctest.Wait()
		if <-first != nil || <-leader != "number" || group.err == nil || len(follower) != 1 || <-follower != nil || len(q.active) != 0 {
			t.Fatal("expected panic propagation, follower retry and group cleanup")
		}
		if err := <-start("next"); err != nil {
			t.Fatal(err)
		}
	})
}

func TestNumberingLeavesInteractiveAdmission(t *testing.T) {
	ctx, _ := WithInteractiveWrite(t.Context(), time.Now().Add(-time.Second))
	ctx, cancel := context.WithCancel(ctx)
	cancel()
	tx := &sqlTx{ctx: ctx, database: &sqlDatabase{}, sequencing: []pendingEventSequence{{workspaceID: "workspace", eventID: "event"}}}
	called := false
	tx.numberCommittedEvents(func(ctx context.Context, workspace string, ids []string) error {
		called = true
		if _, bounded := ctx.Deadline(); !bounded || ctx.Err() != nil || WriteAdmissionFrom(ctx) != nil {
			t.Error("numbering must have its own deadline and admission")
		}
		return nil
	})
	if !called {
		t.Fatal("event not numbered")
	}
}
