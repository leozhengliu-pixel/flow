package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/jsonwire"
	"flow/api/internal/store"
)

const presenceTTL = 45 * time.Second

func diagnoseRealtimeResync(reason string) {
	if os.Getenv("FLOW_LOADRIG_DIAGNOSE_REALTIME") == "1" {
		slog.Warn("loadrig realtime resync", "reason", reason)
	}
}

type realtimeHub struct {
	background  atomic.Pointer[serverBackground]
	mu          sync.Mutex
	budget      *realtimeBudget
	nextID      uint64
	subscribers map[string]map[uint64]*realtimeSubscriber
	// history keeps a short per-workspace replay window for reconnecting SSE
	// clients. It is intentionally bounded: clients that fall outside the
	// window receive workspace.resync_required and fetch a fresh snapshot.
	workspaceIDs   map[string]string
	history        map[string][]domain.RealtimeEvent
	historyBytes   map[string]int
	historyTotal   int
	presence       map[string]map[string]domain.Presence
	sockets        map[string]map[uint64]*realtimeSocketClient
	editorRefresh  map[uint64]string
	refreshOrder   []uint64
	refreshTimer   *serverTimer
	databaseHealth realtimeDatabaseHealth
	credentials    streamCredentials
	// node tags this instance's stream ids when several instances share
	// events (Redis coordination). Each instance has its own replay window, in
	// its own arrival order, so a cursor from another instance cannot be
	// resumed here: its ids are unknown and the client resyncs.
	node string
	// ordered delivers change-log events (Seq > 0) in Seq order. Several
	// instances commit to one workspace and a peer's event reaches this one
	// later than its own: without ordering a subscriber here could apply a
	// newer change first and keep the older state.
	ordered bool
	order   map[string]*realtimeSeqOrder
	// payloads shares per-viewer entity projections between streams (realtime_entity_payloads.go).
	payloads realtimePayloadCache
	// rules shares the project/initiative visibility index between streams (realtime_rules_cache.go).
	rules pulseRulesCache
	// rosters shares the latest presence event's decoded roster between streams.
	rosters presenceRosterCache
	// presenceSignatures is the roster each workspace's streams last got (presenceSignature).
	presenceSignatures map[string]string
	// presenceMu guards the per-workspace roster broadcast and cleanup schedule
	// (broadcastPresence, presenceCleanupDue). presenceInterval overrides
	// presenceBroadcastInterval (tests; negative sends every roster at once).
	presenceMu         sync.Mutex
	presenceBroadcasts map[string]*presenceBroadcastState
	presenceCleanups   map[string]time.Time
	presenceInterval   time.Duration
}

// presenceSignature identifies a roster by who is where, not when they last
// checked in: a heartbeat that changes nothing else must not go to every
// stream (with N open clients, N heartbeats per interval each fanned out to N
// streams).
func presenceSignature(presence []domain.Presence) string {
	entries := make([]string, 0, len(presence))
	for _, item := range presence {
		entries = append(entries, strings.Join([]string{item.ClientID, item.User.ID, item.User.Name, item.User.DisplayName, item.User.AvatarURL, item.IssueID, item.DocumentID, item.Route}, "\x1f"))
	}
	slices.Sort(entries)
	return strings.Join(entries, "\x1e")
}

// presenceUnchanged reports whether the roster is the one this workspace's
// streams already have.
func (h *realtimeHub) presenceUnchanged(workspace string, presence []domain.Presence) bool {
	if h == nil {
		return false
	}
	signature := presenceSignature(presence)
	h.mu.Lock()
	defer h.mu.Unlock()
	last, ok := h.presenceSignatures[workspace]
	return ok && last == signature
}

// realtimeSeqOrder is one workspace's delivery position in the change log.
type realtimeSeqOrder struct {
	last         int64
	pending      map[int64]domain.RealtimeEvent
	pendingBytes int64
	timer        *serverTimer
	peerReplay   bool
}

// realtimeReorderWait bounds how long a change waits for an earlier one still
// on its way from a peer. A change that never comes (logged but not pushed)
// delays the next push by at most this; one that comes after a later change
// was delivered is replaced by a resync.
const realtimeReorderWait = 200 * time.Millisecond

func newRealtimeHub() *realtimeHub {
	return &realtimeHub{budget: newRealtimeBudget(), workspaceIDs: map[string]string{}, subscribers: map[string]map[uint64]*realtimeSubscriber{}, history: map[string][]domain.RealtimeEvent{}, presence: map[string]map[string]domain.Presence{}, sockets: map[string]map[uint64]*realtimeSocketClient{}}
}

// realtimeSubscriberQueueBytes bounds what one stream may have waiting: a
// subscriber that reads too slowly to keep under it (a stalled connection, a
// client on a slow link while large documents are edited) gets a resync
// instead of the backlog, so open streams never pin an unbounded set of
// payloads.
const realtimeSubscriberQueueBytes = 1 << 20

func (h *realtimeHub) subscribe(workspace string) (<-chan domain.RealtimeEvent, func()) {
	subscriber, stop := h.subscribeLockedMode(workspace, "", "", "", false, false, h.budget.acquire)
	return subscriber.channel, stop
}

// subscribeSince subscribes to live events and replays events published after
// sinceID while holding the same lock used by publish. This closes the small
// reconnect race between registering a listener and receiving the first live
// event. A missing cursor means the replay window has rolled over, so callers
// can safely fall back to a full bootstrap.
func (h *realtimeHub) subscribeSince(workspace, sinceID string) (<-chan domain.RealtimeEvent, func()) {
	subscriber, stop := h.subscribeLockedMode(workspace, "", sinceID, "", false, false, h.budget.acquire)
	return subscriber.channel, stop
}

func (h *realtimeHub) subscribeLockedMode(workspace, workspaceID, sinceID, userID string, managed, handshaking bool, acquire func(int64) bool) (*realtimeSubscriber, func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	previous := h.workspaceIDs[workspace]
	replaced := workspaceID != "" && previous != "" && previous != workspaceID
	h.nextID++
	id := h.nextID
	history := h.history[workspace]
	index := -1
	if sinceID != "" && !replaced {
		// A numeric cursor is a change-log seq (RealtimeEvent.Seq); anything
		// else is the event id older clients remember.
		seq, _ := strconv.ParseInt(sinceID, 10, 64)
		index = slices.IndexFunc(history, func(event domain.RealtimeEvent) bool {
			if seq > 0 {
				return event.Seq == seq
			}
			return event.ID == sinceID
		})
	}
	var replay []domain.RealtimeEvent
	if index >= 0 {
		replay = history[index+1:]
	}
	// Room for the whole replay plus the live headroom: the stream drains the
	// channel only after this returns, so a buffer smaller than the replay
	// window would turn every longer replay into a resync.
	capacity := 64 + len(replay)
	base := subscriberBaseBytes(capacity)
	if !acquire(base) {
		channel := make(chan domain.RealtimeEvent)
		close(channel)
		return &realtimeSubscriber{channel: channel, closed: true}, func() {}
	}
	if replaced {
		h.clearReplayLocked(workspace)
	}
	if workspaceID != "" {
		h.workspaceIDs[workspace] = workspaceID
	}
	channel := make(chan domain.RealtimeEvent, capacity)
	subscriber := &realtimeSubscriber{channel: channel, userID: userID, budget: h.budget, base: base, managed: managed, handshaking: handshaking}
	if h.subscribers[workspace] == nil {
		h.subscribers[workspace] = map[uint64]*realtimeSubscriber{}
	}
	h.subscribers[workspace][id] = subscriber
	if sinceID != "" && index < 0 {
		marker := domain.RealtimeEvent{ID: idgen.New("resync_"), Type: "workspace.resync_required", CreatedAt: time.Now().UTC()}
		if !subscriber.pushFrom(marker, acquire) {
			subscriber.collapseFrom(marker, acquire)
		}
	}
	for _, event := range replay {
		if !domain.RoutineCredentialEvent(event.Type) && !foreignNotification(event)(userID) {
			if !subscriber.pushFrom(event, acquire) {
				subscriber.collapseFrom(event, acquire)
				break
			}
		}
	}
	return subscriber, func() {
		h.mu.Lock()
		if subscribers := h.subscribers[workspace]; subscribers != nil {
			delete(subscribers, id)
			if len(subscribers) == 0 {
				delete(h.subscribers, workspace)
				if h.order[workspace] == nil && len(h.history[workspace]) == 0 {
					delete(h.workspaceIDs, workspace)
				}
			}
		}
		subscriber.close()
		h.mu.Unlock()
	}
}

func (h *realtimeHub) publish(workspace string, event domain.RealtimeEvent) {
	if domain.RoutineCredentialEvent(event.Type) {
		return
	}
	signature := ""
	if event.Type == "presence.updated" {
		var payload struct {
			Presence []domain.Presence `json:"presence"`
		}
		_ = json.Unmarshal(event.Payload, &payload)
		signature = presenceSignature(payload.Presence)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if event.Type == "presence.updated" {
		if h.presenceSignatures == nil {
			h.presenceSignatures = map[string]string{}
		}
		h.presenceSignatures[workspace] = signature
	}
	if h.ordered && event.Seq > 0 {
		h.publishInOrderLocked(workspace, event)
		return
	}
	h.deliverLocked(workspace, event)
}

// publishInOrderLocked delivers a change-log event after every earlier one.
// Seqs are gap-free per workspace, so a gap means an earlier change is still
// on its way from a peer (or is logged but never pushed): later changes wait
// for it up to realtimeReorderWait. A change that arrives after a later one
// was delivered cannot be put back in order, so subscribers resync instead.
func (h *realtimeHub) publishInOrderLocked(workspace string, event domain.RealtimeEvent) {
	if h.order == nil {
		h.order = map[string]*realtimeSeqOrder{}
	}
	order := h.order[workspace]
	if order == nil {
		order = &realtimeSeqOrder{pending: map[int64]domain.RealtimeEvent{}}
		h.order[workspace] = order
	}
	switch {
	case order.last == 0 && !order.peerReplay || event.Seq == order.last+1:
		order.last = event.Seq
		h.deliverLocked(workspace, event)
		h.releaseInOrderLocked(workspace, order, false)
	case event.Seq <= order.last:
		diagnoseRealtimeResync("late-sequence")
		h.deliverLocked(workspace, domain.RealtimeEvent{ID: idgen.New("resync_"), Type: "workspace.resync_required", CreatedAt: event.CreatedAt})
	default:
		if previous, exists := order.pending[event.Seq]; exists {
			size := int64(realtimeEventBytes(previous))
			order.pendingBytes -= size
			h.budget.release(size)
		}
		size := int64(realtimeEventBytes(event))
		if !h.budget.acquire(size) {
			delete(order.pending, event.Seq)
			diagnoseRealtimeResync("reorder-budget")
			h.deliverLocked(workspace, domain.RealtimeEvent{ID: idgen.New("resync_"), Type: "workspace.resync_required", CreatedAt: event.CreatedAt})
			return
		}
		order.pending[event.Seq] = event
		order.pendingBytes += size
		if order.timer == nil && !order.peerReplay {
			h.awaitGapLocked(workspace, order)
		}
	}
}

// awaitGapLocked gives the oldest gap realtimeReorderWait to fill before the
// events behind it go out without it.
func (h *realtimeHub) awaitGapLocked(workspace string, order *realtimeSeqOrder) {
	// The callback takes h.mu, held here, so timer is set before it reads it.
	var timer *serverTimer
	timer = h.background.Load().afterFunc(realtimeReorderWait, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		if order.timer != timer {
			return // stopped after it fired: the gap was filled
		}
		order.timer = nil
		h.releaseInOrderLocked(workspace, order, true)
	})
	order.timer = timer
}

// releaseInOrderLocked delivers the waiting events that are next in line;
// skipGap first gives up on the oldest gap. A gap still open behind them gets
// a full wait of its own.
func (h *realtimeHub) releaseInOrderLocked(workspace string, order *realtimeSeqOrder, skipGap bool) {
	progressed := false
	for len(order.pending) > 0 {
		next, ok := order.pending[order.last+1]
		if !ok {
			if !skipGap {
				break
			}
			skipGap = false
			lowest := int64(0)
			for seq := range order.pending {
				if lowest == 0 || seq < lowest {
					lowest = seq
				}
			}
			next = order.pending[lowest]
		}
		delete(order.pending, next.Seq)
		size := int64(realtimeEventBytes(next))
		order.pendingBytes -= size
		h.budget.release(size)
		order.last = next.Seq
		h.deliverLocked(workspace, next)
		progressed = true
	}
	if order.timer != nil && (progressed || len(order.pending) == 0) {
		order.timer.Stop()
		order.timer = nil
	}
	if len(order.pending) > 0 && order.timer == nil && !order.peerReplay {
		h.awaitGapLocked(workspace, order)
	}
}

// In peer mode SQL replay decides when a gap is recoverable. The legacy
// reorder timer is shorter than the SQL poll interval.
func (h *realtimeHub) followPeerReplay(workspace string, cursor int64) {
	if !h.ordered {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.order == nil {
		h.order = map[string]*realtimeSeqOrder{}
	}
	order := h.order[workspace]
	if order == nil {
		h.order[workspace] = &realtimeSeqOrder{
			last: cursor, pending: map[int64]domain.RealtimeEvent{}, peerReplay: true,
		}
		return
	}
	order.peerReplay = true
	if order.timer != nil {
		order.timer.Stop()
		order.timer = nil
	}
	h.advancePeerReplayLocked(workspace, cursor)
}

// A restored or replaced workspace starts a new replay window. Its old
// sequence numbers cannot certify delivery in the new generation.
func (h *realtimeHub) resetPeerReplay(workspace string, cursor int64) {
	if !h.ordered {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.clearReplayLocked(workspace)
	if h.order == nil {
		h.order = map[string]*realtimeSeqOrder{}
	}
	h.order[workspace] = &realtimeSeqOrder{last: cursor, pending: map[int64]domain.RealtimeEvent{}, peerReplay: true}
}

func (h *realtimeHub) clearReplayLocked(workspace string) {
	if order := h.order[workspace]; order != nil {
		if order.timer != nil {
			order.timer.Stop()
			order.timer = nil
		}
		h.budget.release(order.pendingBytes)
	}
	delete(h.order, workspace)
	delete(h.workspaceIDs, workspace)
	h.historyTotal -= h.historyBytes[workspace]
	delete(h.history, workspace)
	delete(h.historyBytes, workspace)
}

// Replay has classified these sequences as silent or unavailable. Deliver
// any locally buffered events in this range before releasing later ones.
func (h *realtimeHub) advancePeerReplay(workspace string, cursor int64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.advancePeerReplayLocked(workspace, cursor)
}

func (h *realtimeHub) advancePeerReplayLocked(workspace string, cursor int64) {
	order := h.order[workspace]
	if order == nil || !order.peerReplay || cursor <= order.last {
		return
	}
	var buffered []int64
	for seq := range order.pending {
		if seq <= cursor {
			buffered = append(buffered, seq)
		}
	}
	slices.Sort(buffered)
	for _, seq := range buffered {
		event := order.pending[seq]
		delete(order.pending, seq)
		size := int64(realtimeEventBytes(event))
		order.pendingBytes -= size
		h.budget.release(size)
		h.deliverLocked(workspace, event)
	}
	order.last = cursor
	h.releaseInOrderLocked(workspace, order, false)
}

// resyncAll asks active and reconnecting subscribers to reload after a Redis
// disconnect. Legacy delivery flushes its pending events and starts over.
// Peer replay retains its pending durable events for SQL to order.
func (h *realtimeHub) resyncAll() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.queueEditorRefreshLocked()
	workspaces := map[string]bool{}
	for workspace := range h.history {
		workspaces[workspace] = true
	}
	for workspace := range h.subscribers {
		workspaces[workspace] = true
	}
	for workspace, order := range h.order {
		if order.peerReplay {
			continue // SQL will fill durable gaps after the reconnect.
		}
		for len(order.pending) > 0 {
			h.releaseInOrderLocked(workspace, order, true)
		}
		if order.timer != nil {
			order.timer.Stop()
			order.timer = nil
		}
		delete(h.order, workspace)
		if len(h.history[workspace]) == 0 && len(h.subscribers[workspace]) == 0 {
			delete(h.workspaceIDs, workspace)
		}
	}
	now := time.Now().UTC()
	for workspace := range workspaces {
		diagnoseRealtimeResync("redis-reconnect")
		h.deliverLocked(workspace, domain.RealtimeEvent{ID: idgen.New("resync_"), Type: "workspace.resync_required", CreatedAt: now})
	}
}

func notificationSignalRecipient(event domain.RealtimeEvent) string {
	var hint struct{ ID, RecipientID string }
	if event.Type == "notification.created" && len(event.Payload) <= domain.MaxRealtimeLivePayloadBytes &&
		json.Unmarshal(event.Payload, &hint) == nil && strings.TrimSpace(hint.RecipientID) != "" &&
		(hint.ID == "" || event.AggregateID == "" || hint.ID == event.AggregateID) {
		return hint.RecipientID
	}
	return ""
}

func foreignNotification(event domain.RealtimeEvent) func(string) bool {
	pending, recipient := event.Type == "notification.created", event.ResyncRecipientID
	return func(userID string) bool {
		if pending && userID != "" {
			pending, recipient = false, notificationSignalRecipient(event)
		}
		return recipient != "" && userID != "" && userID != recipient
	}
}

// deliverLocked appends an event to the replay window and fans it out.
func (h *realtimeHub) deliverLocked(workspace string, event domain.RealtimeEvent) {
	if len(event.Payload) > domain.MaxRealtimeLivePayloadBytes {
		diagnoseRealtimeResync("oversized-live")
		event = domain.RealtimeEvent{ID: event.ID, Type: "workspace.resync_required", ClientID: event.ClientID, ActorID: event.ActorID, CreatedAt: event.CreatedAt}
	}
	history := append(h.history[workspace], event)
	if h.historyBytes == nil {
		h.historyBytes = map[string]int{}
	}
	previousBytes := h.historyBytes[workspace]
	bytes := previousBytes + realtimeEventBytes(event)
	for len(history) > 256 || bytes > 8<<20 {
		bytes -= realtimeEventBytes(history[0])
		history[0] = domain.RealtimeEvent{}
		history = history[1:]
	}
	h.history[workspace] = history
	h.historyBytes[workspace] = bytes
	h.historyTotal += bytes - previousBytes
	for h.historyTotal > realtimeHistoryBytes {
		oldest := ""
		var date time.Time
		for key, items := range h.history {
			if len(items) > 0 && (oldest == "" || items[len(items)-1].CreatedAt.Before(date)) {
				oldest = key
				date = items[len(items)-1].CreatedAt
			}
		}
		if oldest == "" {
			break
		}
		h.historyTotal -= h.historyBytes[oldest]
		delete(h.history, oldest)
		delete(h.historyBytes, oldest)
		if h.order[oldest] == nil && len(h.subscribers[oldest]) == 0 {
			delete(h.workspaceIDs, oldest)
		}
	}
	foreign := foreignNotification(event)
	for _, subscriber := range h.subscribers[workspace] {
		// A stream behind by more than its byte budget (or by a full queue) skips the backlog and resyncs.
		if foreign(subscriber.userID) || subscriber.push(event) {
			continue
		}
		diagnoseRealtimeResync("subscriber-overflow")
		subscriber.collapse(event)
	}
}

func (h *realtimeHub) updatePresence(workspace, clientID string, user domain.User, issueID, route string) []domain.Presence {
	return h.updatePresenceWithDocument(workspace, clientID, user, issueID, "", route)
}

func (h *realtimeHub) updatePresenceWithDocument(workspace, clientID string, user domain.User, issueID, documentID, route string) []domain.Presence {
	h.mu.Lock()
	if h.presence[workspace] == nil {
		h.presence[workspace] = map[string]domain.Presence{}
	}
	h.presence[workspace][clientID] = domain.Presence{ClientID: clientID, User: user, IssueID: issueID, DocumentID: documentID, Route: route, LastSeenAt: time.Now().UTC()}
	presence := h.presenceLocked(workspace, time.Now())
	h.mu.Unlock()
	h.publishPresence(workspace, presence)
	return presence
}

func (h *realtimeHub) removePresence(workspace, clientID string) []domain.Presence {
	h.mu.Lock()
	delete(h.presence[workspace], clientID)
	presence := h.presenceLocked(workspace, time.Now())
	h.mu.Unlock()
	h.publishPresence(workspace, presence)
	return presence
}

func (h *realtimeHub) snapshotPresence(workspace string) []domain.Presence {
	h.mu.Lock()
	before := len(h.presence[workspace])
	presence := h.presenceLocked(workspace, time.Now())
	changed := before != len(presence)
	h.mu.Unlock()
	if changed {
		h.publishPresence(workspace, presence)
	}
	return presence
}

func (h *realtimeHub) presenceLocked(workspace string, now time.Time) []domain.Presence {
	for clientID, item := range h.presence[workspace] {
		if now.Sub(item.LastSeenAt) > presenceTTL {
			delete(h.presence[workspace], clientID)
			delete(h.presenceSignatures, workspace)
		}
	}
	result := make([]domain.Presence, 0, len(h.presence[workspace]))
	for _, item := range h.presence[workspace] {
		result = append(result, item)
	}
	slices.SortFunc(result, func(left, right domain.Presence) int { return left.LastSeenAt.Compare(right.LastSeenAt) })
	return result
}

func (h *realtimeHub) publishPresence(workspace string, presence []domain.Presence) {
	h.broadcastPresence(workspace, func() { h.sendPresence(workspace, presence) }, func() { h.sendPresence(workspace, h.snapshotPresence(workspace)) })
}

func (h *realtimeHub) sendPresence(workspace string, presence []domain.Presence) {
	if h.presenceUnchanged(workspace, presence) {
		return
	}
	payload, _ := json.Marshal(map[string]any{"presence": presence})
	h.publish(workspace, domain.RealtimeEvent{ID: idgen.New("presence_"), Type: "presence.updated", Payload: payload, CreatedAt: time.Now().UTC()})
}

// presenceBroadcastInterval is the least time between two roster events of
// a workspace on one server: a ramp of N people opening the app (or N tabs
// navigating) sends one roster per interval to every stream instead of N.
const presenceBroadcastInterval = time.Second

type presenceBroadcastState struct {
	last     time.Time
	timer    *serverTimer
	deferred func()
}

// broadcastPresence runs immediate when the workspace's last roster went out
// more than an interval ago; otherwise it runs deferred once at the end of
// the interval, and later calls within it only replace deferred (it publishes
// the roster as it is then, so the latest wins).
func (h *realtimeHub) broadcastPresence(workspace string, immediate, deferred func()) {
	interval := h.presenceInterval
	if interval == 0 {
		interval = presenceBroadcastInterval
	}
	if interval < 0 {
		immediate()
		return
	}
	h.presenceMu.Lock()
	if h.presenceBroadcasts == nil {
		h.presenceBroadcasts = map[string]*presenceBroadcastState{}
	}
	state := h.presenceBroadcasts[workspace]
	if state == nil {
		state = &presenceBroadcastState{}
		h.presenceBroadcasts[workspace] = state
	}
	now := time.Now()
	if state.timer != nil {
		state.deferred = deferred
		h.presenceMu.Unlock()
		return
	}
	if wait := state.last.Add(interval).Sub(now); wait > 0 {
		state.deferred = deferred
		state.timer = h.background.Load().afterFunc(wait, func() {
			h.presenceMu.Lock()
			run := state.deferred
			state.deferred, state.timer, state.last = nil, nil, time.Now()
			h.presenceMu.Unlock()
			if run != nil {
				run()
			}
		})
		if state.timer == nil {
			state.deferred = nil
		}
		h.presenceMu.Unlock()
		return
	}
	state.last = now
	h.presenceMu.Unlock()
	immediate()
}

// presenceCleanupDue reports whether this server should expire the
// workspace's presence entries now: at most once per interval, whichever of
// its streams' tickers asks first.
func (h *realtimeHub) presenceCleanupDue(workspace string, interval time.Duration) bool {
	h.presenceMu.Lock()
	defer h.presenceMu.Unlock()
	if h.presenceCleanups == nil {
		h.presenceCleanups = map[string]time.Time{}
	}
	now := time.Now()
	if last, ok := h.presenceCleanups[workspace]; ok && now.Sub(last) < interval-time.Second {
		return false
	}
	h.presenceCleanups[workspace] = now
	return true
}

// Register before sampling the head. A commit published after the read
// must wake even the first connection, which has no cursor to replay.
// subscribeLockedMode releases the hub mutex before we enter SQL.
func (h *realtimeHub) subscribeWithHead(workspace, workspaceID, since, userID string, durable, summary bool, acquire func(int64) bool, readHead func() (int64, error)) (*realtimeSubscriber, func(), int64, error) {
	if durable {
		since = ""
	}
	subscriber, unsubscribe := h.subscribeLockedMode(workspace, workspaceID, since, userID, true, true, acquire)
	if summary {
		subscriber.setSyncV2QueueLimit()
	}
	available := func() bool {
		subscriber.mu.Lock()
		defer subscriber.mu.Unlock()
		return !subscriber.closed
	}
	if !available() {
		unsubscribe()
		return nil, nil, 0, store.ErrEventSourceBudget
	}
	head, err := readHead()
	if err != nil || !available() {
		unsubscribe()
		if err == nil {
			err = store.ErrEventSourceBudget
		}
		return nil, nil, 0, err
	}
	return subscriber, unsubscribe, head, nil
}

func (s *server) matchStreamWorkspace(w http.ResponseWriter, r *http.Request, key, expected string) bool {
	id, err := s.store.WorkspaceIDForKey(r.Context(), key)
	if err != nil && !errors.Is(err, store.ErrAuthForbidden) {
		setRetryAfter(w, busyDeadlineRetryAfter)
		writeError(w, http.StatusServiceUnavailable, "Workspace is temporarily unavailable")
		return false
	}
	if id == "" || id != expected {
		writeError(w, http.StatusNotFound, "workspace not found")
		return false
	}
	return true
}

func (s *server) realtimeEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusNotImplemented, "Streaming is unavailable")
		return
	}
	serving := s.backgroundWork().serving
	ctx, cancel := bindLifetime(r.Context(), serving)
	defer cancel()
	r = r.WithContext(ctx)
	const openingShare = 4 << 20
	session, _ := r.Context().Value(realtimeSessionKey{}).(*realtimeSession)
	if session == nil || r.Context().Err() != nil || !s.realtime.budget.acquire(openingShare) {
		// A stream already holding transport space may need policy work.
		// Drop ours before queuing and authorize again after admission.
		if session != nil {
			session.release()
		}
		if err := s.realtime.budget.wait(r.Context(), openingShare); err != nil {
			setRetryAfter(w, busyDeadlineRetryAfter)
			writeError(w, http.StatusServiceUnavailable, "Realtime is temporarily unavailable")
			return
		}
	}
	boundedWriter := &realtimeBudgetWriter{ResponseWriter: w, budget: s.realtime.budget, telemetry: s.telemetry, share: openingShare}
	defer boundedWriter.releaseShare()
	defer boundedWriter.releaseFrames()
	w = boundedWriter
	// The request can still accept a response when the server stops serving.
	// Check the lifetime directly because cancellation propagates asynchronously.
	stopped := func() bool {
		if serving.Err() == nil {
			return false
		}
		setRetryAfter(w, busyDeadlineRetryAfter)
		writeError(w, http.StatusServiceUnavailable, "Realtime is temporarily unavailable")
		return true
	}
	workspace := workspaceKey(r)
	if session != nil && session.read == nil {
		if !s.authorizeWorkspaceRequest(w, r, authUser(r)) {
			return
		}
		fresh, _ := r.Context().Value(realtimeSessionKey{}).(*realtimeSession)
		if fresh == nil || fresh.read == nil || fresh.workspaceID != session.workspaceID {
			writeError(w, http.StatusNotFound, "workspace not found")
			return
		}
		session = fresh
	}
	var metadata domain.Bootstrap
	if session != nil {
		defer session.release()
		metadata.Workspace = session.metadata.Workspace
	} else {
		var err error
		metadata, _, err = s.pagedRealtimeMetadata(r)
		if stopped() {
			return
		}
		if err != nil {
			if !writeStoreReadUnavailable(w, err) {
				issueRecordsError(w, err)
			}
			return
		}
	}
	if workspace == "" {
		workspace = metadata.Workspace.URLKey
		r = r.WithContext(context.WithValue(r.Context(), workspaceKeyContextKey{}, workspace))
	}
	r = r.WithContext(store.WithStreamWorkspace(r.Context(), workspace, metadata.Workspace.ID))
	since := strings.TrimSpace(r.Header.Get("Last-Event-ID"))
	if since == "" {
		since = strings.TrimSpace(r.URL.Query().Get("since"))
	}
	// The handshake marker is not part of the replay ring. Treat it as an
	// initial connection rather than forcing a needless resync on reload.
	if strings.HasPrefix(since, "connected_") {
		since = ""
	}
	since = s.realtime.localCursor(since)
	// A numeric cursor is a change-log seq: replay from the durable log, which
	// outlives the in-memory ring (restarts, eviction). Subscribe first so
	// nothing committed during the replay is missed; live copies at or below
	// the replayed cursor are dropped as duplicates.
	replaySeq, numeric := strconv.ParseInt(since, 10, 64)
	durable := numeric == nil && replaySeq >= 0
	negotiated := s.negotiatedSummaryRequest(r)
	if r.URL.Query().Has("workspaceId") && r.URL.Query().Get("workspaceId") != metadata.Workspace.ID {
		writeError(w, http.StatusNotFound, "workspace not found")
		return
	}
	if !s.matchStreamWorkspace(w, r, workspace, metadata.Workspace.ID) {
		return
	}
	r, releaseCredential := s.trackStreamCredential(r, metadata.Workspace, cancel)
	defer releaseCredential()
	// Check the credential at the first write, including failures while
	// preparing the opening. Ending the credential also cancels presence reads.
	refused := sync.OnceValue(func() bool {
		if err := s.streamCredentialError(r.Context()); err != nil {
			writeStreamCredentialError(w, err)
			return true
		}
		return stopped()
	})
	var window store.RealtimeReplayWindow
	admitted, _ := r.Context().Value(authenticatedCredentialKey{}).(authenticatedCredential)
	subscriber, unsubscribe, head, err := s.realtime.subscribeWithHead(workspace, metadata.Workspace.ID, since, admitted.userID, durable, negotiated, boundedWriter.acquire, func() (int64, error) {
		if !negotiated {
			if session != nil && durable {
				// Sample the replay boundary after registration and before the
				// session recheck. The same subscriber buffers everything newer.
				var err error
				window, err = s.store.OpenRealtimeReplay(r.Context(), metadata.Workspace.ID, replaySeq)
				return window.Head, err
			}
			if session != nil {
				return s.store.RealtimeSubscriptionHead(r.Context(), metadata.Workspace.ID)
			}
			return s.store.WorkspaceChangeHeadByID(r.Context(), metadata.Workspace.ID)
		}
		journalHead, err := s.store.RecordJournalHead(r.Context(), metadata.Workspace.ID)
		if err != nil {
			return 0, err
		}
		return strconv.ParseInt(journalHead, 10, 64)
	})
	if err != nil {
		if refused() {
			return
		}
		if !writeStoreReadUnavailable(w, err) {
			setRetryAfter(w, busyDeadlineRetryAfter)
			writeError(w, http.StatusServiceUnavailable, "Realtime is temporarily unavailable")
		}
		return
	}
	defer unsubscribe()
	if stopped() {
		return
	}
	presence, err := s.snapshotPresence(r.Context(), workspace)
	if err != nil {
		if refused() {
			return
		}
		setRetryAfter(w, busyDeadlineRetryAfter)
		writeError(w, http.StatusServiceUnavailable, "Presence is temporarily unavailable")
		return
	}
	if negotiated {
		cursor := head
		if durable {
			cursor = replaySeq
		}
		r = s.attachSyncStream(r, metadata.Workspace.ID, cursor)
	}
	channel := subscriber.channel
	presence, ok = s.admitRealtimePresence(w, r, session, presence, stopped, refused)
	if !ok {
		return
	}
	// Commit stream headers only after the opening frame is ready to write.
	boundedWriter.startStream = func() bool {
		if refused() {
			return false
		}
		w.Header().Set("Cache-Control", "no-cache, no-transform")
		if r.ProtoMajor == 1 {
			w.Header().Set("Connection", "keep-alive")
		}
		w.Header().Set("X-Accel-Buffering", "no")
		if negotiated {
			w.Header().Set("X-Flow-Sync", "summary")
		}
		return true
	}
	// cursor is the workspace's change-log head when the stream opened. A
	// client advances its own cursor only from event.seq of events it applied.
	initialPayload := map[string]any{"presence": presence, "cursor": head}
	if negotiated {
		initialPayload["cursor"] = strconv.FormatInt(head, 10)
		initialPayload["schema"] = 2
	}
	initial, _ := json.Marshal(initialPayload)
	if !writeSSE(w, domain.RealtimeEvent{ID: idgen.New("connected_"), Type: "connected", Payload: initial, CreatedAt: time.Now().UTC()}, "") {
		if !boundedWriter.wrote && !refused() {
			w.Header().Set("Retry-After", "1")
			writeError(w, http.StatusServiceUnavailable, "Realtime is temporarily unavailable")
		}
		return
	}
	if !flushRealtime(w) {
		return
	}
	if traceSSEExits && boundedWriter.exit.start() {
		defer boundedWriter.exit.report()
	}
	presence, initial = nil, nil
	boundedWriter.releaseShare()
	if negotiated && since != "" && !durable {
		// The opening flush may have blocked before this cursor refusal.
		if id, err := s.store.WorkspaceIDForKey(r.Context(), workspace); err != nil || id != metadata.Workspace.ID ||
			r.Context().Err() != nil || s.freshStreamCredentialError(r.Context()) != nil {
			return
		}
		writeSSE(w, domain.RealtimeEvent{ID: idgen.New("resync_"), Type: "workspace.resync_required", CreatedAt: time.Now().UTC()}, s.realtime.node)
		flushRealtime(w)
		noteSSEExit(w, "resync", "workspace.resync_required", nil, false)
		return
	}
	if durable {
		var cursor int64
		if session != nil && !negotiated {
			cursor, ok = s.replayBudgetedWindow(w, r, window, replaySeq)
		} else {
			cursor, ok = s.replayChanges(w, r, metadata.Workspace.ID, replaySeq, flusher)
		}
		// After a restore, let every tab reconnect from its refreshed
		// snapshot before delivering changes with lower sequence numbers.
		if !ok || cursor < replaySeq {
			noteSSEExit(w, "replay", "", nil, false)
			return
		}
		replaySeq = cursor
	}
	subscriber.beginLiveDelivery()
	var heartbeat <-chan time.Time
	c, _ := r.Context().Value(streamCredentialKey{}).(*streamCredential)
	if c != nil {
		heartbeat = c.heartbeat
	} else {
		ticker := time.NewTicker(15 * time.Second)
		defer ticker.Stop()
		heartbeat = ticker.C
	}
	for {
		select {
		case <-r.Context().Done():
			if traceSSEExits {
				noteSSEExit(w, "context", "", r.Context().Err(), false)
			}
			return
		case event, open := <-channel:
			if r.Context().Err() != nil || s.authDisabled && s.store.MustWorkspaceID(workspace) != metadata.Workspace.ID {
				noteSSEExit(w, "channel", "", nil, false)
				return
			}
			if !open {
				// The queue found no room even for a resync. Ask for a
				// reconnect: the client continues from its cursor.
				noteSSEExit(w, "channel", "", nil, false)
				requestRealtimeRetry(w)
				return
			}
			// Take what else is waiting: a presence roster superseded by a later one in the batch is skipped
			// (each carries the whole roster). The writer consumes the batch.
			batch := append(make([]domain.RealtimeEvent, 0, 8), event)
		take:
			for len(batch) < 64 {
				select {
				case next, open := <-channel:
					if !open {
						break take
					}
					batch = append(batch, next)
				default:
					break take
				}
			}
			if !s.writeRealtimeBatch(w, r, subscriber, batch, durable, replaySeq) {
				noteSSEExit(w, "batch", "", nil, false)
				return
			}
		case tick := <-heartbeat:
			if r.Context().Err() != nil || s.authDisabled && s.store.MustWorkspaceID(workspace) != metadata.Workspace.ID {
				return
			}
			if tick.IsZero() {
				requestRealtimeRetry(w)
				return
			}
			if c == nil {
				if err := s.realtimeDatabaseError(); writeRealtimeRetry(w, err) {
					noteSSEExit(w, "heartbeat", "", err, true)
					return
				}
			}
			// One cleanup per workspace per interval on this server, not one per open stream (each read the
			// whole roster from Redis).
			if s.realtime.presenceCleanupDue(workspace, 15*time.Second) {
				_, _ = s.snapshotPresence(r.Context(), workspace)
			}
			// A named event (not a comment): browsers expose it to the page,
			// which reconnects a stream that stops sending it (a proxy can keep
			// a dead upstream's connection open). It has no id, so it never
			// moves the resume cursor, and onmessage ignores it.
			_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(realtimeWriteTimeout))
			n, err := fmt.Fprint(w, "event: keepalive\ndata: {}\n\n")
			if err != nil {
				noteSSEExit(w, "heartbeat_write", "", nil, false)
				return
			}
			boundedWriter.recordFrame("sse", "keepalive", n)
			if !flushRealtime(w) {
				noteSSEExit(w, "heartbeat_flush", "", nil, false)
				return
			}
		}
	}
}

func (s *server) documentPresenceAllowed(r *http.Request, documentID string) bool {
	data, _, err := s.pagedRealtimeMetadata(r)
	if err != nil {
		return false
	}
	document, ok := s.store.DocumentByID(workspaceKey(r), documentID)
	if !ok {
		return false
	}
	return s.requestDocumentRole(r.Context(), data, document) != "none" && !apiKeyDocumentOutsideScope(r, data, document)
}

func (s *server) presenceDocumentPermission(r *http.Request, documentID string) (bool, error) {
	if !s.store.BoundedMetadataEnabled() {
		return s.documentPresenceAllowed(r, documentID), nil
	}
	data, _, err := s.pagedRealtimeMetadata(r)
	if err != nil {
		if contextErr := r.Context().Err(); contextErr != nil {
			return false, contextErr
		}
		if !errors.Is(err, store.ErrAuthForbidden) && !errors.Is(err, store.ErrIssueQuery) {
			return false, err
		}
		return false, nil
	}
	read, found, err := s.store.BeginPresenceDocumentRead(r.Context(), workspaceKey(r), documentID)
	if err != nil || !found {
		return false, err
	}
	defer read.Close()
	return read.Found && s.requestDocumentRole(r.Context(), data, read.Document) != "none" && !apiKeyDocumentOutsideScope(r, data, read.Document), nil
}

func filterPresenceForViewer(data domain.Bootstrap, values []domain.Presence) []domain.Presence {
	return slices.DeleteFunc(slices.Clone(values), func(item domain.Presence) bool {
		if item.IssueID != "" && !slices.ContainsFunc(data.Issues, func(issue domain.Issue) bool { return issue.ID == item.IssueID }) {
			return true
		}
		if item.DocumentID != "" && len(data.Documents) > 0 && !slices.ContainsFunc(data.Documents, func(document domain.Document) bool {
			return document.ID == item.DocumentID || document.SlugID == item.DocumentID
		}) {
			return true
		}
		return false
	})
}

func realtimeEventVisible(data domain.Bootstrap, event domain.RealtimeEvent) bool {
	if domain.RoutineCredentialEvent(event.Type) {
		return false
	}
	if strings.HasPrefix(event.Type, "agent.") {
		return event.ActorID != "" && event.ActorID == data.Viewer.ID
	}
	if event.Type == "user_settings.updated" {
		return event.AggregateID == data.Viewer.ID && data.Viewer.ID != ""
	}
	if event.Type == "integration.job_updated" {
		return event.ActorID != "" && event.ActorID == data.Viewer.ID
	}
	if event.Type == "application_policy.updated" {
		if workspaceAdminRole(data.ViewerRole) || event.ActorID != "" && event.ActorID == data.Viewer.ID {
			return true
		}
		for _, policy := range applicationPolicies(&data) {
			if policy.ID == event.AggregateID {
				return policy.Shared || policy.OwnerID == data.Viewer.ID
			}
		}
		return false
	}
	if event.Type == "connected" || event.Type == "presence.updated" || strings.HasPrefix(event.Type, "workspace.") {
		return true
	}
	id := event.AggregateID
	if id == "" {
		return true
	}
	if event.Type == "agent_task.replied" {
		// An agent replied in an issue thread (its Inbox notifications changed).
		return slices.ContainsFunc(data.Issues, func(issue domain.Issue) bool { return issue.ID == id })
	}
	if strings.HasPrefix(event.Type, "issue.") || strings.HasPrefix(event.Type, "comment.") || strings.HasPrefix(event.Type, "attachment.") {
		visible := slices.ContainsFunc(data.Issues, func(issue domain.Issue) bool { return issue.ID == id }) || slices.ContainsFunc(data.Documents, func(document domain.Document) bool { return document.ID == id })
		return visible || strings.HasSuffix(event.Type, ".created") && realtimeEntityVisible(data, event)
	}
	if strings.HasPrefix(event.Type, "project.") || strings.HasPrefix(event.Type, "project_update.") || strings.HasPrefix(event.Type, "release.") {
		visible := slices.ContainsFunc(data.Projects, func(project domain.Project) bool { return project.ID == id }) || slices.ContainsFunc(data.Releases, func(release domain.Release) bool { return release.ID == id })
		return visible || strings.HasSuffix(event.Type, ".created") && realtimeEntityVisible(data, event)
	}
	if strings.HasPrefix(event.Type, "initiative.") || strings.HasPrefix(event.Type, "initiative_update.") {
		return slices.ContainsFunc(data.Initiatives, func(initiative domain.Initiative) bool { return initiative.ID == id })
	}
	if strings.HasPrefix(event.Type, "document.") {
		return slices.ContainsFunc(data.Documents, func(document domain.Document) bool { return document.ID == id || document.SlugID == id })
	}
	if strings.HasPrefix(event.Type, "cycle.") {
		return slices.ContainsFunc(data.Cycles, func(cycle domain.Cycle) bool { return cycle.ID == id })
	}
	if strings.HasPrefix(event.Type, "customer_request.") {
		return slices.ContainsFunc(data.CustomerRequests, func(item domain.CustomerRequest) bool { return item.ID == id })
	}
	if strings.HasPrefix(event.Type, "ask.") {
		return slices.ContainsFunc(data.Asks, func(item domain.Ask) bool { return item.ID == id })
	}
	return true
}

// realtimeEntityVisible authorizes create events whose aggregate is not in the
// viewer's snapshot yet. The entity is supplied only on the transient realtime
// envelope, so this does not alter persisted event payloads.
func realtimeEntityVisible(data domain.Bootstrap, event domain.RealtimeEvent) bool {
	var payload struct {
		Entity struct {
			Team struct {
				ID string `json:"id"`
			} `json:"team"`
			TeamID  string   `json:"teamId"`
			TeamIDs []string `json:"teamIds"`
		} `json:"entity"`
	}
	if json.Unmarshal(event.Payload, &payload) != nil {
		return false
	}
	teamIDs := append([]string{}, payload.Entity.TeamIDs...)
	if payload.Entity.Team.ID != "" {
		teamIDs = append(teamIDs, payload.Entity.Team.ID)
	}
	if payload.Entity.TeamID != "" {
		teamIDs = append(teamIDs, payload.Entity.TeamID)
	}
	if len(teamIDs) == 0 {
		return false
	}
	return slices.ContainsFunc(teamIDs, func(id string) bool { return teamContentVisible(data, id) })
}

// writeSSE writes one event. With a node tag (several instances), the stream
// id is "<event id>~<node>": clients resume with it, and only this instance
// can resume it (see realtimeHub.node).
func writeSSE(w http.ResponseWriter, event domain.RealtimeEvent, node string) bool {
	return writeRealtimeSSE(w, event, node, false)
}

func writeRealtimeSSE(w http.ResponseWriter, event domain.RealtimeEvent, node string, noCursor bool) bool {
	controller := http.NewResponseController(w)
	_ = controller.SetWriteDeadline(time.Now().Add(realtimeWriteTimeout))
	payload := event.Payload
	event.Payload = nil
	if bounded, ok := w.(*realtimeBudgetWriter); ok {
		// The envelope, the validator's nesting stack and the frame entry
		// have separate lifetimes. Keep only the input lease through Flush.
		headWork, err := store.MetadataJSONEncodingWork(context.Background(), event)
		scanner := min(len(payload), 10000)*64 + 512
		scratch := int64(headWork + scanner + (len(event.ID)+len(node))*4 + 256)
		if err != nil || !bounded.acquire(scratch) {
			if traceSSEExits {
				if err == nil {
					noteSSEExit(w, "frame_budget", event.Type, errRealtimeBudget, false)
				} else {
					noteSSEExit(w, "encoding", event.Type, err, false)
				}
			}
			return false
		}
		defer bounded.budget.release(scratch)
		leased := event
		leased.Payload = payload
		if !bounded.retainFrame(leased) {
			noteSSEExit(w, "frame_budget", event.Type, errRealtimeBudget, false)
			return false
		}
	}
	id, transport := event.ID, "sse"
	if noCursor {
		id = ""
		transport = "sync"
	} else if node != "" && !strings.HasPrefix(id, "connected_") {
		id += "~" + node
	}
	head, err := json.Marshal(event)
	if err != nil {
		noteSSEExit(w, "encoding", event.Type, err, false)
		return false
	}
	if len(payload) == 0 {
		return writeSSEParts(w, id, noCursor, transport, event.Type, head)
	}
	if !json.Valid(payload) {
		noteSSEExit(w, "encoding", event.Type, nil, false)
		return false
	}
	if noCursor || bytes.ContainsAny(payload, "\r\n") {
		// These paths used Marshal's compacted RawMessage before. Keep the
		// same spelling and member order with one pre-sized payload copy.
		size, _ := jsonwire.Compact(nil, payload)
		if bounded, ok := w.(*realtimeBudgetWriter); ok {
			cost := int64((size + 8191) &^ 8191)
			if !bounded.acquire(cost) {
				noteSSEExit(w, "frame_budget", event.Type, errRealtimeBudget, false)
				return false
			}
			defer bounded.budget.release(cost)
		}
		_, payload = jsonwire.Compact(make([]byte, 0, size), payload)
		at := bytes.LastIndex(head, []byte(`,"createdAt":`))
		if at < 0 {
			noteSSEExit(w, "encoding", event.Type, nil, false)
			return false
		}
		return writeSSEParts(w, id, noCursor, transport, event.Type, head[:at], []byte(`,"payload":`), payload, head[at:])
	}
	return writeSSEParts(w, id, noCursor, transport, event.Type, head[:len(head)-1], []byte(`,"payload":`), payload, []byte("}"))
}

func writeSSEParts(w http.ResponseWriter, id string, noCursor bool, transport, kind string, data ...[]byte) bool {
	prefix := "data: "
	if !noCursor {
		if strings.ContainsAny(id, "\r\n\x00") {
			noteSSEExit(w, "encoding", kind, nil, false)
			return false
		}
		prefix = "id: " + id + "\ndata: "
	}
	bounded, _ := w.(*realtimeBudgetWriter)
	if bounded != nil {
		if bounded.startStream != nil {
			if !bounded.startStream() {
				return false
			}
			bounded.startStream = nil
		}
		bounded.wrote = true
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if _, err := w.Write([]byte(prefix)); err != nil {
		noteSSEExit(w, "write", kind, nil, false)
		return false
	}
	for _, part := range data {
		if _, err := w.Write(part); err != nil {
			noteSSEExit(w, "write", kind, nil, false)
			return false
		}
	}
	if _, err := w.Write([]byte("\n\n")); err != nil {
		noteSSEExit(w, "write", kind, nil, false)
		return false
	}
	if bounded != nil && bounded.telemetry != nil {
		written := len(prefix) + 2
		for _, part := range data {
			written += len(part)
		}
		bounded.recordFrame(transport, kind, written)
	}
	return true
}

// localCursor returns the event id of a stream cursor this instance wrote. A
// cursor tagged by another instance, or by any instance when this one does
// not tag, is returned unchanged: no event has that id, so the stream answers
// with a resync.
func (h *realtimeHub) localCursor(since string) string {
	id, node, tagged := strings.Cut(since, "~")
	if tagged && h.node != "" && node == h.node {
		return id
	}
	return since
}

func (s *server) updatePresence(w http.ResponseWriter, r *http.Request) {
	var input struct {
		ClientID   string `json:"clientId"`
		IssueID    string `json:"issueId"`
		DocumentID string `json:"documentId"`
		Route      string `json:"route"`
		Active     *bool  `json:"active"`
	}
	if !decodeJSON(w, r, &input) {
		return
	}
	input.ClientID, input.IssueID, input.DocumentID, input.Route = strings.TrimSpace(input.ClientID), strings.TrimSpace(input.IssueID), strings.TrimSpace(input.DocumentID), strings.TrimSpace(input.Route)
	if input.ClientID == "" || len(input.ClientID) > 128 || len(input.Route) > 500 {
		writeError(w, http.StatusBadRequest, "clientId is required")
		return
	}
	active := input.Active == nil || *input.Active
	minimal := minimalPresenceRequest(r)
	var point *store.PointAuthorization
	if s.pointRoute(r) && presencePointRequest(r) && (writeAdmissionFrom(r.Context()) != nil || !r.URL.Query().Has("issues")) && (!minimal || active && (input.IssueID != "" || input.DocumentID != "")) {
		issueID, documentID := input.IssueID, input.DocumentID
		if !active {
			issueID, documentID = "", ""
		}
		var err error
		point, err = s.presencePointAuthority(r, issueID, documentID)
		if s.restartWrite(r, err) {
			return
		}
		if err != nil {
			writePresenceAuthorizationError(w, err)
			return
		}
		defer point.Close()
	}
	respond := func(presence []domain.Presence) {
		if point == nil {
			s.writePresenceResponse(w, r, presence)
			return
		}
		filtered, err := s.pointPresenceRoster(r, point, slices.Clone(presence))
		if err != nil {
			writePresenceAuthorizationError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, filtered)
	}
	if !active {
		if minimal {
			s.touchMinimalPresence(w, r, domain.Presence{ClientID: input.ClientID}, false)
			return
		}
		workspace := workspaceKey(r)
		if s.coordinator != nil {
			presence, err := s.coordinator.RemovePresence(r.Context(), workspace, input.ClientID, presenceTTL)
			if err != nil {
				writeError(w, http.StatusServiceUnavailable, "Presence is temporarily unavailable")
				return
			}
			s.publishPresence(workspace, presence)
			respond(presence)
			return
		}
		respond(s.realtime.removePresence(workspace, input.ClientID))
		return
	}
	if point == nil && input.IssueID != "" {
		visible := false
		if s.store.BoundedMetadataEnabled() || pagedRealtimeRequest(r) {
			var err error
			if visible, err = s.readPagedIssueVisibility(r, input.IssueID); accessReadFailed(err) {
				writeError(w, http.StatusServiceUnavailable, "Presence is temporarily unavailable")
				return
			}
		} else {
			data := s.workspaceData(r)
			visible = slices.ContainsFunc(data.Issues, func(issue domain.Issue) bool { return issue.ID == input.IssueID })
		}
		if !visible {
			writeError(w, http.StatusForbidden, "Issue is outside your teams")
			return
		}
	}
	if point == nil && input.DocumentID != "" {
		allowed, err := s.presenceDocumentPermission(r, input.DocumentID)
		if err != nil {
			writeError(w, http.StatusServiceUnavailable, "Presence is temporarily unavailable")
			return
		}
		if !allowed {
			writeError(w, http.StatusForbidden, "Document is outside your permissions")
			return
		}
	}
	workspace := workspaceKey(r)
	actor := requestActor(s, r)
	if minimal {
		s.touchMinimalPresence(w, r, domain.Presence{ClientID: input.ClientID, User: actor, IssueID: input.IssueID, DocumentID: input.DocumentID, Route: input.Route, LastSeenAt: time.Now().UTC()}, true)
		return
	}
	if s.coordinator != nil {
		presence, err := s.coordinator.UpdatePresence(r.Context(), workspace, input.ClientID, domain.Presence{ClientID: input.ClientID, User: actor, IssueID: input.IssueID, DocumentID: input.DocumentID, Route: input.Route, LastSeenAt: time.Now().UTC()}, presenceTTL)
		if err != nil {
			writeError(w, http.StatusServiceUnavailable, "Presence is temporarily unavailable")
			return
		}
		s.publishPresence(workspace, presence)
		respond(presence)
		return
	}
	respond(s.realtime.updatePresenceWithDocument(workspace, input.ClientID, actor, input.IssueID, input.DocumentID, input.Route))
}

func (s *server) listPresence(w http.ResponseWriter, r *http.Request) {
	workspace := workspaceKey(r)
	presence, err := s.snapshotPresence(r.Context(), workspace)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "Presence is temporarily unavailable")
		return
	}
	issueID := strings.TrimSpace(r.URL.Query().Get("issueId"))
	documentID := strings.TrimSpace(r.URL.Query().Get("documentId"))
	route := strings.TrimSpace(r.URL.Query().Get("route"))
	if issueID != "" {
		visible := false
		if s.store.BoundedMetadataEnabled() || pagedRealtimeRequest(r) {
			var err error
			if visible, err = s.readPagedIssueVisibility(r, issueID); accessReadFailed(err) {
				writeError(w, http.StatusServiceUnavailable, "Presence is temporarily unavailable")
				return
			}
		} else {
			data := s.workspaceData(r)
			visible = slices.ContainsFunc(data.Issues, func(issue domain.Issue) bool { return issue.ID == issueID })
		}
		if !visible {
			writeError(w, http.StatusForbidden, "Issue is outside your teams")
			return
		}
	}
	if documentID != "" {
		allowed, err := s.presenceDocumentPermission(r, documentID)
		if err != nil {
			writeError(w, http.StatusServiceUnavailable, "Presence is temporarily unavailable")
			return
		}
		if !allowed {
			writeError(w, http.StatusForbidden, "Document is outside your permissions")
			return
		}
	}
	if issueID != "" || documentID != "" || route != "" {
		presence = slices.DeleteFunc(presence, func(item domain.Presence) bool {
			return issueID != "" && item.IssueID != issueID || documentID != "" && item.DocumentID != documentID || route != "" && item.Route != route
		})
	}
	s.writePresenceResponse(w, r, presence)
}

func (s *server) snapshotPresence(ctx context.Context, workspace string) ([]domain.Presence, error) {
	if s.coordinator != nil {
		roster, changed, err := s.coordinator.CleanupPresence(ctx, workspace, presenceTTL)
		if err == nil && changed {
			// A peer can have seen a client that this server never saw.
			s.realtime.mu.Lock()
			delete(s.realtime.presenceSignatures, workspace)
			s.realtime.mu.Unlock()
			s.publishPresence(workspace, roster)
		}
		return roster, err
	}
	return s.realtime.snapshotPresence(workspace), nil
}

// publishPresence sends the roster to every stream (and the peers), at most
// once per workspace per presenceBroadcastInterval: within an interval the
// roster read from the shared store when it ends goes out instead.
func (s *server) publishPresence(workspace string, presence []domain.Presence) {
	s.realtime.broadcastPresence(workspace, func() { s.sendPresence(workspace, presence) }, func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		current, err := s.snapshotPresence(ctx, workspace)
		if err != nil {
			current = presence
		}
		s.sendPresence(workspace, current)
	})
}

func (s *server) sendPresence(workspace string, presence []domain.Presence) {
	if s.realtime.presenceUnchanged(workspace, presence) {
		// A heartbeat: the roster is what every stream here (and, through the shared roster, on the peers) has.
		return
	}
	payload, _ := json.Marshal(map[string]any{"presence": presence})
	s.publishRealtime(workspace, domain.RealtimeEvent{ID: idgen.New("presence_"), Type: "presence.updated", Payload: payload, CreatedAt: time.Now().UTC()})
}
