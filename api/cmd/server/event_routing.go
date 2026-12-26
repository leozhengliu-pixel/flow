package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// Events waiting for receiver reads or work room are kept in memory, so both limits bound
// what a server holds during retries.
const (
	maxWaitingEvents     = 256
	maxWaitingEventBytes = 8 << 20
	// How long a shutdown lets them wait before each gets its last attempt.
	waitingEventsDrain = 3 * time.Second
)

// routedEvent is one committed event on its way to its receivers. It
// remembers what is done, so that another attempt serves nobody twice. A step
// refused part-way runs again from its start: a webhook delivery is stored
// once per webhook and event, Slack posts start after the step's last read,
// and each loop is remembered here.
type routedEvent struct {
	workspace   string
	workspaceID string
	event       domain.DomainEvent
	retryUntil  time.Time
	step        int             // The first unfinished step of routeEvent.
	prepared    bool            // Application webhooks know of the event.
	loops       map[string]bool // Loops this event started or was refused by.
	failed      error           // Steps that gave up on the event.
	copied      error           // Why the installed copy stood in for SQL.
}

func (e *routedEvent) size() int {
	return len(e.event.Payload) + len(e.event.PreviousValues) + len(e.event.Snapshot)
}

func (e *routedEvent) entity() string { return e.workspace + "\x00" + e.event.AggregateID }

// waitingEvents holds the events that need another routing attempt, in the
// order they arrived. One worker routes them.
type waitingEvents struct {
	mu       sync.Mutex
	events   []*routedEvent
	bytes    int
	entities map[string]int
	running  bool
}

// dispatchDomainEvent fans a committed domain event out to every outbound
// channel: HTTP webhooks, team Slack channels and loops. The store calls it
// before it publishes the realtime event and answers the request, so it never
// waits for work room: an event refused for want of it is routed in the
// background, and so are later events of the same entity until then.
//
// Once the queue is full, an event has its last attempt here. It can then
// overtake events of its entity that still wait: keeping the order would need
// more memory or a wait on the request path.
func (s *server) dispatchDomainEvent(workspace string, event domain.DomainEvent) {
	routed := &routedEvent{workspace: workspace, workspaceID: s.store.MustWorkspaceID(workspace), event: event}
	if s.waitWithEntity(routed) {
		return
	}
	ctx, _ := s.store.WithMetadataReadDemand(context.Background())
	if err := s.routeEvent(ctx, routed, false); err == nil || s.waitForRoom(routed) {
		return
	}
	_ = s.routeEvent(context.Background(), routed, true)
}

// routeEvent runs the unfinished steps of an event. It fails only when a step
// needs another read and this is not the last attempt. Once the event is
// done, one log line and a counter tell of receivers it may have missed.
func (s *server) routeEvent(ctx context.Context, e *routedEvent, last bool) error {
	if e.workspaceID == "" {
		e.workspaceID = s.store.MustWorkspaceID(e.workspace)
	}
	ctx = store.WithDeliveryWorkspace(ctx, e.workspaceID)
	steps := []struct {
		name string
		run  func(context.Context, *routedEvent) error
	}{{"assignments", s.dispatchAssignmentEvent}, {"webhooks", s.dispatchWebhookEvent}, {"team Slack", s.dispatchTeamSlackEvent}, {"loops", s.dispatchLoopTriggers}}
	resource, _ := classifyWebhookEvent(e.event.Type)
	ctx, done := s.store.WithEventReceivers(ctx, store.EventReach{
		Webhooks: e.step <= 1 && (resource != "" || legacyWebhookResourceType(e.event.Type) != ""),
		Slack:    e.step <= 2 && teamSlackEvent(e.event),
		Loops:    loopEventCandidate(e.event),
	}, last)
	defer func() {
		e.copied = errors.Join(e.copied, done())
		if e.step == len(steps) {
			s.reportEventRouting(e)
		}
	}()
	for ; e.step < len(steps); e.step++ {
		err := steps[e.step].run(ctx, e)
		if !last && (store.MetadataWorkContended(err) || errors.Is(err, store.ErrEventReceiversUnavailable)) {
			return err
		}
		if err != nil {
			e.failed = errors.Join(e.failed, fmt.Errorf("%s: %w", steps[e.step].name, err))
		}
	}
	return nil
}

func (s *server) reportEventRouting(e *routedEvent) {
	outcome := "dropped"
	if e.failed == nil {
		if outcome = "installed_copy"; e.copied == nil {
			return
		}
	}
	slog.Warn("event routing incomplete", "outcome", outcome, "workspace", e.workspace, "type", e.event.Type, "event", e.event.ID, "error", errors.Join(e.failed, e.copied))
	s.telemetry.RecordIncompleteEventRouting(outcome)
}

// waitWithEntity queues the event behind an earlier one of its entity.
func (s *server) waitWithEntity(e *routedEvent) bool {
	q := &s.waitingEvents
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.entities[e.entity()] != 0 && s.queueEventLocked(e)
}

func (s *server) waitForRoom(e *routedEvent) bool {
	q := &s.waitingEvents
	q.mu.Lock()
	defer q.mu.Unlock()
	return s.queueEventLocked(e)
}

func (s *server) queueEventLocked(e *routedEvent) bool {
	q := &s.waitingEvents
	if len(q.events) >= maxWaitingEvents || len(q.events) != 0 && q.bytes+e.size() > maxWaitingEventBytes {
		return false
	}
	// The worker counts as background work: a shutdown waits for it.
	if !q.running && !s.goBackground(s.routeWaitingEvents) {
		return false
	}
	q.running = true
	if q.entities == nil {
		q.entities = map[string]int{}
	}
	e.retryUntil = time.Now().Add(store.MetadataReadWait())
	q.events = append(q.events, e)
	q.bytes += e.size()
	q.entities[e.entity()]++
	return true
}

func (s *server) routeWaitingEvents(lifetime context.Context) {
	waiting, stop := context.WithCancel(context.WithoutCancel(lifetime))
	defer stop()
	defer context.AfterFunc(lifetime, func() { time.AfterFunc(waitingEventsDrain, stop) })()
	q := &s.waitingEvents
	for {
		q.mu.Lock()
		if len(q.events) == 0 {
			q.events, q.running = nil, false
			q.mu.Unlock()
			return
		}
		e := q.events[0]
		q.mu.Unlock()
		retry, cancel := context.WithDeadline(waiting, e.retryUntil)
		_ = s.retryForWorkRoom(retry, func(ctx context.Context, last bool) error {
			return s.routeEvent(ctx, e, last)
		})
		cancel()
		// The event leaves only now: until it is routed, later events of the
		// entity must not overtake it.
		q.mu.Lock()
		q.events[0] = nil
		q.events, q.bytes = q.events[1:], q.bytes-e.size()
		if q.entities[e.entity()]--; q.entities[e.entity()] == 0 {
			delete(q.entities, e.entity())
		}
		q.mu.Unlock()
	}
}

// retryForWorkRoom repeats attempt while other work leaves it no room, and
// waits for that room in between. The attempt is the last one when lifetime
// ends or when no amount of released work would make room.
func (s *server) retryForWorkRoom(lifetime context.Context, attempt func(ctx context.Context, last bool) error) error {
	ctx := context.WithoutCancel(lifetime)
	for failures := 0; lifetime.Err() == nil; {
		attemptCtx, demand := s.store.WithMetadataReadDemand(ctx)
		err := attempt(attemptCtx, false)
		if errors.Is(err, store.ErrEventReceiversUnavailable) {
			// SQL failures have no work release to wait for. Limit retries
			// even when the database refuses a read immediately.
			failures++
			if failures == 3 {
				break
			}
			select {
			case <-lifetime.Done():
			case <-time.After(time.Duration(failures) * 100 * time.Millisecond):
			}
			continue
		}
		if !store.MetadataWorkContended(err) {
			return err
		}
		deadline := time.Now().Add(store.MetadataReadWait())
		for !s.store.AwaitMetadataRead(lifetime, demand, deadline) {
			if lifetime.Err() != nil || time.Now().Before(deadline) {
				return attempt(ctx, true)
			}
			deadline = time.Now().Add(store.MetadataReadWait())
		}
		// Others can take the room first. Do not spin on their work.
		select {
		case <-lifetime.Done():
		case <-time.After(10 * time.Millisecond):
		}
	}
	return attempt(ctx, true)
}
