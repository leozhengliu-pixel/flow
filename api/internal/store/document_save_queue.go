package store

import (
	"container/list"
	"context"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/semaphore"
)

// Tests can suspend one editor while its SQL transaction owns the target row.
type documentSaveLockedHookKey struct{}

// A refresh can make room for one extra editor, but never a third
// concurrent preparation.
const documentSavePreparations = 2

type documentSaveQueues struct {
	mu      sync.Mutex
	locks   map[documentSaveKey]*documentSaveLock
	windows map[string]*documentSaveWindow
}

type documentSaveKey struct {
	workspace, id string
}

type documentSaveLock struct {
	slot    *semaphore.Weighted
	waiters int
}

type documentSaveWindow struct {
	history [documentProjectJournalLimit]atomic.Pointer[documentSaveAdvance]
	users   int // protected by documentSaveQueues.mu

	mu      sync.Mutex
	waiters list.List // *documentSaveWaiter
	active  int       // preparation slots in use; an unresolved alias takes both
	paused  int       // editors refreshing or waiting to resume
}

type documentSaveWaiter struct {
	slots  int
	resume bool
	ready  chan struct{}
}

type documentSaveAdmission struct {
	summary   documentSummaryProbe
	id        string
	window    *documentSaveWindow
	remaining time.Duration
	held      int // zero while paused
	release   func()
}

// Called with w.mu held. New editors share a FIFO. An unresolved alias
// could name any paused editor, so it must wait for the entire window.
func (w *documentSaveWindow) start(slots int, resume bool) bool {
	if w.active+slots > documentSavePreparations {
		return false
	}
	switch {
	case resume:
		w.paused--
	case slots == documentSavePreparations && w.paused != 0:
		return false
	case w.active+w.paused >= documentSavePreparations+1:
		return false
	}
	w.active += slots
	return true
}

func (w *documentSaveWindow) dispatch() {
	for w.waiters.Len() != 0 {
		front := w.waiters.Front()
		next := front.Value.(*documentSaveWaiter)
		if !w.start(next.slots, next.resume) {
			return
		}
		w.waiters.Remove(front)
		close(next.ready)
	}
}

func (w *documentSaveWindow) enter(ctx context.Context, slots int, resume bool) error {
	w.mu.Lock()
	if err := ctx.Err(); err != nil {
		w.mu.Unlock()
		return err
	}
	if (resume || w.waiters.Len() == 0) && w.start(slots, resume) {
		w.mu.Unlock()
		return nil
	}
	next := &documentSaveWaiter{slots: slots, resume: resume, ready: make(chan struct{})}
	var elem *list.Element
	if resume {
		// A blocked resume implies two active editors and one paused,
		// so there can never be a second blocked resume to overtake.
		elem = w.waiters.PushFront(next)
	} else {
		elem = w.waiters.PushBack(next)
	}
	w.mu.Unlock()

	select {
	case <-next.ready:
	case <-ctx.Done():
	}
	if err := ctx.Err(); err != nil {
		w.mu.Lock()
		select {
		case <-next.ready:
			// Undo a concurrent grant. On a failed resume the caller's
			// deferred release still owns a paused place.
			w.active -= slots
			if resume {
				w.paused++
			}
		default:
			w.waiters.Remove(elem)
		}
		w.dispatch()
		w.mu.Unlock()
		return err
	}
	return nil
}

// Only use an existing index. Never hold a generation or read the spool
// while queueing. Callers without a unique target need both preparation
// slots, so even an alias absent from this generation cannot bypass its ID.
func (s *SQLiteStore) documentSaveID(ctx context.Context, workspace, ref string) string {
	source, err := s.retainMetadataLogicalSource(ctx, workspace)
	if err != nil {
		return ""
	}
	defer source.Release()
	field, _, _ := metadataLogicalField("documents")
	index := source.fields[field].documentPointIndex()
	if index == nil {
		return ""
	}
	ordinal, matches := index.resolve(ref)
	if ordinal < 0 || len(matches) != 1 || !validMetadataKey(RecordKey{"documents", index.rows[ordinal].id}) {
		return ""
	}
	return index.rows[ordinal].id
}

func (q *documentSaveQueues) acquire(ctx context.Context, workspace, id string, limit time.Duration) (*documentSaveAdmission, error) {
	started := time.Now()
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	q.mu.Lock()
	if q.windows == nil {
		q.windows = make(map[string]*documentSaveWindow)
		q.locks = make(map[documentSaveKey]*documentSaveLock)
	}
	window := q.windows[workspace]
	if window == nil {
		window = &documentSaveWindow{}
		q.windows[workspace] = window
	}
	window.users++
	key := documentSaveKey{workspace, id}
	// Every unresolved alias must join the FIFO directly. A separate
	// empty-key lock would hide the next exclusive waiter from new IDs.
	var lock *documentSaveLock
	if id != "" {
		lock = q.locks[key]
		if lock == nil {
			lock = &documentSaveLock{slot: semaphore.NewWeighted(1)}
			q.locks[key] = lock
		}
		lock.waiters++
	}
	q.mu.Unlock()
	leave := func() {
		q.mu.Lock()
		if lock != nil {
			lock.waiters--
			if lock.waiters == 0 {
				delete(q.locks, key)
			}
		}
		window.users--
		if window.users == 0 {
			delete(q.windows, workspace)
		}
		q.mu.Unlock()
	}
	// Waiters on a hot document must not consume the other preparation slot.
	weight := documentSavePreparations
	if lock != nil {
		if err := lock.slot.Acquire(ctx, 1); err != nil {
			leave()
			return nil, err
		}
		weight = 1
	}
	unlock := func() {
		if lock != nil {
			lock.slot.Release(1)
		}
		leave()
	}
	if err := window.enter(ctx, weight, false); err != nil {
		unlock()
		return nil, err
	}
	a := &documentSaveAdmission{id: id, window: window, remaining: limit - time.Since(started), held: weight}
	a.release = func() {
		window.mu.Lock()
		if a.held == 0 {
			window.paused--
		} else {
			window.active -= a.held
		}
		window.dispatch()
		window.mu.Unlock()
		unlock()
	}
	return a, nil
}

// The previous attempt released all inputs and its transaction. Retain
// the document's place and the window history while waiting for a reload.
func (a *documentSaveAdmission) duringRefresh(ctx context.Context, refresh func() bool) (bool, error) {
	if a.id == "" || a.remaining <= 0 {
		return refresh(), nil
	}
	w := a.window
	w.mu.Lock()
	w.active--
	w.paused++
	a.held = 0
	w.dispatch()
	w.mu.Unlock()

	refreshed := refresh()
	// The refresh has released the build slot. Charge re-entry against
	// the original queue allowance, including any prior re-entry.
	started := time.Now()
	wait, cancel := context.WithTimeout(ctx, a.remaining)
	defer cancel()
	err := w.enter(wait, 1, true)
	a.remaining -= time.Since(started)
	if err == nil {
		a.held = 1
	}
	traceMark(ctx, "save_resume")
	return refreshed, err
}
