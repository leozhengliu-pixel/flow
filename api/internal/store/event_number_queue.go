package store

import (
	"context"
	"errors"
	"sync"
)

// Coalesce only the post-commit checks that would otherwise queue behind
// a local numbering. The database still assigns every cursor and arbitrates
// with other replicas. Rescue calls bypass this queue.
type committedNumberQueue struct {
	// TryLock only. A competing batch uses the ordinary writer pool.
	short  sync.Mutex
	mu     sync.Mutex
	active map[string]*numberGroup
}

type numberGroup struct {
	ids  []string
	done chan struct{}
	err  error
	next *numberGroup
}

type numberCommitted func(context.Context, string, []string) error

var errNumberGroupIncomplete = errors.New("event numbering did not complete")

func (q *committedNumberQueue) run(ctx context.Context, workspace string, ids []string, number numberCommitted) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(ids) == 0 || len(ids) > sequencingBatch {
		return number(ctx, workspace, ids)
	}
	q.mu.Lock()
	current := q.active[workspace]
	if current == nil {
		if q.active == nil {
			q.active = make(map[string]*numberGroup)
		}
		group := &numberGroup{ids: ids, done: make(chan struct{})}
		q.active[workspace] = group
		q.mu.Unlock()
		return q.execute(ctx, workspace, group, number)
	}
	// Never add a later commit to an already running SQL check. The first
	// waiter leads the next group. Followers never retain a SQL connection.
	if g := current.next; g != nil {
		if len(g.ids)+len(ids) > sequencingBatch {
			q.mu.Unlock()
			return number(ctx, workspace, ids)
		}
		g.ids = append(g.ids, ids...)
		q.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-g.done:
			// The leader may have had less time left. A failed call proves
			// nothing about these IDs; use this caller's own remaining time.
			if g.err != nil && ctx.Err() == nil {
				return number(ctx, workspace, ids)
			}
			return g.err
		}
	}
	group := &numberGroup{ids: append([]string(nil), ids...), done: make(chan struct{})}
	current.next = group
	q.mu.Unlock()
	select {
	case <-current.done:
	case <-ctx.Done():
		// If the previous leader already handed off, execute owns cleanup.
		q.mu.Lock()
		if q.active[workspace] == current {
			current.next = nil
			group.err = ctx.Err()
			close(group.done)
			q.mu.Unlock()
			return group.err
		}
		q.mu.Unlock()
	}
	return q.execute(ctx, workspace, group, number)
}

func (q *committedNumberQueue) execute(ctx context.Context, workspace string, g *numberGroup, number numberCommitted) error {
	// Promotion and closing the predecessor happen under the same mutex.
	// This group's slice is sealed before the first database call.
	defer func() {
		q.mu.Lock()
		if g.next == nil {
			delete(q.active, workspace)
		} else {
			q.active[workspace] = g.next
		}
		close(g.done)
		q.mu.Unlock()
	}()
	g.err = ctx.Err()
	if g.err == nil {
		// Followers must check their own IDs unless the call returns.
		g.err = errNumberGroupIncomplete
		g.err = number(ctx, workspace, g.ids)
	}
	return g.err
}
