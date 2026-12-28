package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"slices"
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
	// How long a shutdown lets events wait for work room.
	waitingEventsDrain = 3 * time.Second
)

// A completed pass leaves only the stable delivery IDs that need another insert.
type webhookPassKey struct{}
type webhookPass struct{ only, retry map[string]bool }

// routedEvent is one committed event on its way to its receivers. It
// remembers what is done, so that another attempt serves nobody twice. A step
// refused part-way runs again from its start: a webhook delivery is stored
// once per webhook and event, Slack posts start after the step's last read,
// and each loop is remembered here.
type routedEvent struct {
	bulk        []domain.DomainEvent
	bulkBytes   int
	bulkLocale  string
	bulkChoices sync.Map // Initial destinations by issue and key, summary decisions by channel.
	bulkRetry   []waitingLoopStart
	workspace   string
	workspaceID string
	event       domain.DomainEvent
	// The retry window covers consecutive failed reads of one queued step.
	retryUntil time.Time
	readyAt    time.Time
	failures   int
	stopping   bool
	demand     *store.MetadataReadDemand
	pending    map[string]bool
	step       int               // The first unfinished step of routeEvent.
	prepared   bool              // Application webhooks know of the event.
	loops      map[string]bool   // Loops this event started or was refused by.
	start      *waitingLoopStart // Only this matched start remains.
	failed     error             // Steps that gave up on the event.
	copied     error             // Why the installed copy stood in for SQL.
}

func (e *routedEvent) finalRead() bool {
	return e.stopping || e.failures >= 5 || !e.retryUntil.IsZero() && !time.Now().Before(e.retryUntil)
}

func (e *routedEvent) size() int {
	if e.start != nil {
		t := e.start.trigger
		return len(e.workspace) + len(e.workspaceID) + len(e.event.ID) + len(e.start.loopID) +
			len(t.Kind) + len(t.EventType) + len(t.ActorID) + len(t.EntityType) + len(t.EntityID) +
			len(t.SourceKey) + len(t.Label) + len(t.Reason.Code) + len(t.Reason.Value) + len(t.Occurrence) + len(t.bulkRunID)
	}
	retry := cap(e.bulkRetry) * int(reflect.TypeFor[waitingLoopStart]().Size())
	for _, start := range e.bulkRetry[:cap(e.bulkRetry)] {
		retry += (&routedEvent{start: &start}).size()
	}
	// Include the delivery ID and its map entry in the queue budget.
	return retry + e.bulkBytes + len(e.event.Payload) + len(e.event.PreviousValues) + len(e.event.Snapshot) + 96*len(e.pending)
}

func (e *routedEvent) entity() string { return e.workspace + "\x00" + e.event.AggregateID }

// Events and deferred loop starts share both bounds, including work in
// progress. Each has one worker so a refresh never occupies the router.
type waitingEvents struct {
	mu sync.Mutex
	eventQueue
	starts   eventQueue
	bytes    int
	joined   int // Deferred matches waiting on a cooldown decision.
	entities map[string]int
}

type eventQueue struct {
	events  []*routedEvent
	running bool
	wake    chan struct{}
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
// needs another attempt and this is not the last one. Once the event is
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
		Slack:    e.step <= 2 && (len(e.bulk) > 0 || teamSlackEvent(e.event)),
		Loops:    loopEventCandidate(e.event),
	}, last, e.event)
	defer func() {
		e.copied = errors.Join(e.copied, done())
		if e.step == len(steps) {
			s.reportEventRouting(e)
		}
	}()
	pass := &webhookPass{}
	ctx = context.WithValue(ctx, webhookPassKey{}, pass)
	for ; e.step < len(steps); e.step++ {
		final := e.finalRead()
		*pass = webhookPass{only: e.pending}
		err := steps[e.step].run(ctx, e)
		if err == nil && len(pass.retry) != 0 {
			e.pending, err = pass.retry, store.ErrEventReceiversUnavailable
		}
		if !last && (store.MetadataWorkContended(err) || !final && errors.Is(err, store.ErrEventReceiversUnavailable)) {
			return err
		}
		e.pending = nil
		e.retryUntil = time.Time{}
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
	count := len(q.events) + len(q.starts.events) + q.joined
	bytes := q.bytes + e.size()
	queue, run := &q.eventQueue, s.routeWaitingEvents
	var first *waitingLoopStart
	if e.start != nil {
		queue, run = &q.starts, s.routeWaitingStarts
		for _, pending := range queue.events {
			if pending.workspace == e.workspace && pending.workspaceID == e.workspaceID && pending.start.covers(e.start) {
				if e.event.ID != "" && pending.event.ID == e.event.ID {
					return true
				}
				first = pending.start
				if first.joined != nil {
					count--
					bytes -= first.joined.size()
				}
				break
			}
		}
	}
	// A single oversized event can wait alone, as before deferred starts.
	if count >= maxWaitingEvents || (count != 0 || e.start != nil || len(e.pending) != 0) && bytes > maxWaitingEventBytes {
		return false
	}
	if first != nil {
		if first.joined == nil {
			q.joined++
		}
		// The latest match covers the match it replaces.
		first.joined = e
		q.bytes = bytes
		return true
	}
	if !queue.running && !s.goBackground(run) {
		return false
	}
	queue.running = true
	if q.entities == nil {
		q.entities = map[string]int{}
	}
	if queue.wake == nil {
		queue.wake = make(chan struct{}, 1)
	}
	select {
	case queue.wake <- struct{}{}:
	default:
	}
	queue.events = append(queue.events, e)
	q.bytes = bytes
	// A deferred start has already been routed. Later events can still
	// reach other receivers and match this pending start.
	if e.start == nil {
		q.entities[e.entity()]++
	}
	return true
}

func (s *server) routeWaitingEvents(lifetime context.Context) {
	s.drainEvents(lifetime, &s.waitingEvents.eventQueue, s.routeEvent)
}

func (s *server) routeWaitingStarts(lifetime context.Context) {
	s.drainEvents(lifetime, &s.waitingEvents.starts, s.routeLoopStart)
}

// Only the first waiting event for each entity can run. While one waits
// for room or a receiver retry, other entities can use the same worker.
func (s *server) drainEvents(lifetime context.Context, queue *eventQueue, route func(context.Context, *routedEvent, bool) error) {
	s.drainEventsWithClock(lifetime, queue, route, time.Now)
}

func (s *server) drainEventsWithClock(lifetime context.Context, queue *eventQueue, route func(context.Context, *routedEvent, bool) error, now func() time.Time) {
	waiting, stop := context.WithCancel(context.WithoutCancel(lifetime))
	defer stop()
	defer context.AfterFunc(lifetime, func() { time.AfterFunc(waitingEventsDrain, stop) })()
	q := &s.waitingEvents
	for {
		q.mu.Lock()
		if len(queue.events) == 0 {
			queue.events, queue.running = nil, false
			q.mu.Unlock()
			return
		}
		shutdown := lifetime.Done()
		if lifetime.Err() != nil {
			shutdown = nil
		}
		index, last, changed, next := s.nextEventLocked(queue, lifetime.Err() != nil, waiting.Err() != nil, now())
		if index < 0 {
			wake := queue.wake
			q.mu.Unlock()
			var ready <-chan time.Time
			if !next.IsZero() {
				ready = time.After(next.Sub(now()))
			}
			select {
			case <-wake:
			case <-changed:
			case <-ready:
			case <-shutdown:
			case <-waiting.Done():
			}
			continue
		}
		e := queue.events[index]
		q.mu.Unlock()
		e.stopping = lifetime.Err() != nil
		// The receiver read has its own deadline. Only shutdown limits
		// work already in progress, including writes for later receivers.
		ctx, demand := s.store.WithMetadataReadDemand(waiting)
		size := e.size()
		err := route(ctx, e, last)
		if after := e.size(); err != nil && after != size {
			q.mu.Lock()
			if q.bytes-size+after <= maxWaitingEventBytes {
				q.bytes += after - size
				size = after
			}
			q.mu.Unlock()
			if size != after {
				err = route(ctx, e, true)
			}
		}
		if !last && store.MetadataWorkContended(err) {
			e.retryUntil = time.Time{}
			e.demand = nil
			if demand.Contended() {
				e.demand = demand
			}
			e.readyAt = now().Add(10 * time.Millisecond)
			continue
		}
		if !last && errors.Is(err, store.ErrEventReceiversUnavailable) {
			if e.retryUntil.IsZero() {
				e.retryUntil = now().Add(store.MetadataReadWait())
			}
			e.demand = nil
			e.readyAt = now().Add(100 * time.Millisecond << e.failures)
			if e.readyAt.After(e.retryUntil) {
				e.readyAt = e.retryUntil
			}
			e.failures++
			continue
		}
		q.mu.Lock()
		q.bytes -= size
		queue.events = slices.Delete(queue.events, index, index+1)
		if e.start != nil && e.start.joined != nil {
			q.joined--
			if e.failed != nil {
				queue.events = append(queue.events, e.start.joined)
			} else {
				q.bytes -= e.start.joined.size()
			}
		}
		if e.start == nil {
			if q.entities[e.entity()]--; q.entities[e.entity()] == 0 {
				delete(q.entities, e.entity())
			}
		}
		q.mu.Unlock()
	}
}

func (s *server) nextEventLocked(queue *eventQueue, stopping, expired bool, now time.Time) (int, bool, <-chan struct{}, time.Time) {
	seen := make(map[string]bool)
	var changed <-chan struct{}
	var next time.Time
	for i, e := range queue.events {
		if e.start == nil {
			key := e.entity()
			if seen[key] {
				continue
			}
			seen[key] = true
		}
		if expired || stopping && e.start != nil {
			return i, true, nil, time.Time{}
		}
		if e.demand != nil {
			room, possible := s.store.MetadataReadRoom(e.demand)
			if !possible {
				return i, true, nil, time.Time{}
			}
			if room != nil {
				// All demands share one budget. Keep its earliest
				// notification so a release during this scan wakes us.
				if changed == nil {
					changed = room
				}
				continue
			}
		}
		if !e.readyAt.After(now) || stopping && e.demand == nil {
			return i, false, nil, time.Time{}
		}
		if next.IsZero() || e.readyAt.Before(next) {
			next = e.readyAt
		}
	}
	return -1, false, changed, next
}
