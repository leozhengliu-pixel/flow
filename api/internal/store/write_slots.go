package store

import (
	"container/list"
	"context"
	"database/sql"
	"fmt"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// writeSlotLimit is how many write transactions one server keeps open at the
// same time on MySQL and PostgreSQL. It is a constant of a measurement and
// not meant to be released.
const writeSlotLimit = 2

// writeSlots lets write transactions start in the order they arrived. A slot
// is taken before the transaction has a connection, and given back when the
// database has answered COMMIT or ROLLBACK: installing the committed records,
// numbering events and publishing need none.
//
// A transaction must not wait for what a waiter can hold, which is the write
// lock, the workspace lock and, in a few writers, the store lock. The first
// two are only ever taken before the transaction. Writers that begin under
// the store lock would close a circle with a transaction that reads an
// installed workspace, so they run without a slot (withoutWriteSlot).
type writeSlots struct {
	mu      sync.Mutex
	held    int
	waiting list.List // of *writeSlotWaiter, oldest first
}

type writeSlotWaiter struct {
	ready chan struct{}
	given bool
}

// writeSlot is one place in use. A nil slot belongs to no limit.
type writeSlot struct {
	owner   *writeSlots
	kind    string
	since   time.Time
	goroutine string
	claimed atomic.Bool // by the transaction it was reserved for
	once    sync.Once
}

var writeSlotsHeld, writeSlotsWaiting atomic.Int64

// WriteSlotsNow returns the slots in use, the transactions waiting for one,
// and the limit.
func WriteSlotsNow() (held, waiting, limit int64) {
	return writeSlotsHeld.Load(), writeSlotsWaiting.Load(), writeSlotLimit
}

func (s *writeSlots) acquire(ctx context.Context, kind string) (*writeSlot, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	name, start := "writeSlots."+kind, time.Now()
	s.mu.Lock()
	if s.held < writeSlotLimit {
		s.held++
		writeSlotsHeld.Add(1)
		s.mu.Unlock()
		return s.taken(name, start), nil
	}
	waiter := &writeSlotWaiter{ready: make(chan struct{})}
	place := s.waiting.PushBack(waiter)
	writeSlotsWaiting.Add(1)
	s.mu.Unlock()
	countSave(name+".waited", 1)
	select {
	case <-waiter.ready:
	case <-ctx.Done():
		s.mu.Lock()
		if !waiter.given {
			s.waiting.Remove(place)
			writeSlotsWaiting.Add(-1)
			s.mu.Unlock()
			countSave(name+".gaveUp", 1)
			countSave(name+".gaveUp.nanos", int64(time.Since(start)))
			return nil, ctx.Err()
		}
		// The slot arrived at the same moment. BEGIN refuses the ended
		// context, and the slot goes on to the next waiter.
		s.mu.Unlock()
	}
	return s.taken(name, start), nil
}

func (s *writeSlots) taken(name string, start time.Time) *writeSlot {
	slot := &writeSlot{owner: s, kind: name, since: time.Now()}
	countSave(name+".taken", 1)
	countWriteSlotTime(name+".wait", slot.since.Sub(start))
	return slot
}

// release gives the slot to the oldest waiter. Only the first call counts.
func (slot *writeSlot) release() {
	if slot == nil {
		return
	}
	slot.once.Do(func() {
		noteSlotReleased(slot)
		countWriteSlotTime(slot.kind+".hold", time.Since(slot.since))
		countSave(slot.kind+".released", 1)
		s := slot.owner
		s.mu.Lock()
		defer s.mu.Unlock()
		if first := s.waiting.Front(); first != nil {
			waiter := s.waiting.Remove(first).(*writeSlotWaiter)
			writeSlotsWaiting.Add(-1)
			waiter.given = true
			close(waiter.ready)
			return
		}
		s.held--
		writeSlotsHeld.Add(-1)
	})
}

// countWriteSlotTime uses the buckets of countCopyLag: half powers of two,
// in milliseconds.
func countWriteSlotTime(name string, d time.Duration) {
	bucket := 0
	if d > time.Millisecond {
		bucket = int(math.Ceil(2 * math.Log2(float64(d)/1e6)))
	}
	countSave(name+".nanos", int64(d))
	countSave(fmt.Sprintf("%s~%d", name, bucket), 1)
}

type (
	writeSlotKey       struct{}
	writeSlotBypassKey struct{}
	writeSlotKindKey   struct{}
)

// takeWriteSlot waits for the slot of the transaction options describe, or
// hands over the one ctx has reserved.
func (d *sqlDatabase) takeWriteSlot(ctx context.Context, options *sql.TxOptions) (*writeSlot, error) {
	if d.dialect != "mysql" && d.dialect != "postgres" || options != nil && options.ReadOnly {
		return nil, nil
	}
	if reason, ok := ctx.Value(writeSlotBypassKey{}).(string); ok {
		countSave("writeSlots.bypass."+reason, 1)
		return nil, nil
	}
	if slot, _ := ctx.Value(writeSlotKey{}).(*writeSlot); slot != nil && slot.owner == &d.writeSlots && slot.claimed.CompareAndSwap(false, true) {
		return slot, nil
	}
	kind, _ := ctx.Value(writeSlotKindKey{}).(string)
	if kind == "" {
		kind = "other"
	}
	id, at, fromTest := noteNestedSlot("begin")
	slot, err := d.writeSlots.acquire(ctx, kind)
	if err == nil {
		noteSlotTaken(slot, id, at, fromTest)
	}
	return slot, err
}

// reserveWriteSlot takes the slot of the next write transaction begun with
// the returned context, so that a time limit for the transaction can start
// after the wait. release gives it back if no transaction did.
func (d *sqlDatabase) reserveWriteSlot(ctx context.Context, options *sql.TxOptions) (context.Context, func(), error) {
	slot, err := d.takeWriteSlot(ctx, options)
	if err != nil || slot == nil {
		return ctx, func() {}, err
	}
	return context.WithValue(ctx, writeSlotKey{}, slot), slot.release, nil
}

// withoutWriteSlot lets ctx's write transactions begin at once.
func withoutWriteSlot(ctx context.Context, reason string) context.Context {
	return context.WithValue(ctx, writeSlotBypassKey{}, reason)
}

// WithWriteSlotKind names the kind of write a request makes, for the counters.
func WithWriteSlotKind(ctx context.Context, method, path string) context.Context {
	parts := strings.Split(strings.Trim(path, "/"), "/")
	kind := "other"
	switch {
	case len(parts) == 3 && method == "PATCH" && parts[1] == "documents":
		kind = "document.update"
	case len(parts) == 3 && method == "PATCH" && parts[1] == "issue-records":
		kind = "issue.update"
	case len(parts) == 4 && method == "POST" && parts[1] == "issue-records" && parts[3] == "comments":
		kind = "issue.comment"
	case len(parts) == 3 && method == "PATCH" && parts[1] == "projects":
		kind = "project.update"
	}
	return context.WithValue(ctx, writeSlotKindKey{}, kind)
}
