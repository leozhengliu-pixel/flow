package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
	"flow/api/internal/telemetry"

	"github.com/coder/websocket"
)

const (
	// Together with the 16 MiB replay ring and 32 MiB payload cache this
	// leaves 16 MiB of the 128 MiB envelope for indexes and allocator overhead.
	realtimeTransportBytes = 64 << 20
	realtimeHistoryBytes   = 16 << 20
	realtimeWorkBytes      = 32 << 20
	realtimeWriteTimeout   = 5 * time.Second
)

type realtimeBudget struct {
	limit    int64
	used     atomic.Int64
	peak     atomic.Int64
	mu       sync.Mutex
	changed  chan struct{}
	waiters  atomic.Int32
	eventsMu sync.Mutex
	events   map[realtimeEventKey]*realtimeEventLease
}

type realtimeEventKey struct {
	id, kind string
	payload  unsafe.Pointer
	capacity int
}
type realtimeEventLease struct {
	event domain.RealtimeEvent
	bytes int64
	refs  int
}
type realtimePendingEvent struct {
	key  realtimeEventKey
	size int
}

func eventKey(event domain.RealtimeEvent) realtimeEventKey {
	return realtimeEventKey{event.ID, event.Type, unsafe.Pointer(unsafe.SliceData(event.Payload)), cap(event.Payload)}
}

// retainEventWithReservation transfers an owned work reservation to the frame.
// On failure it leaves the reservation intact and returns the required bytes.
func (b *realtimeBudget) retainEventWithReservation(event domain.RealtimeEvent, reserved int64) int64 {
	return b.retainEventFrom(event, reserved, b.acquire)
}

// retainEventFrom takes what the reservation does not cover from acquire.
func (b *realtimeBudget) retainEventFrom(event domain.RealtimeEvent, reserved int64, acquire func(int64) bool) int64 {
	if b == nil {
		return 0
	}
	b.eventsMu.Lock()
	defer b.eventsMu.Unlock()
	key := eventKey(event)
	entry := b.events[key]
	size := int64(256)
	if entry == nil {
		size += int64(realtimeEventBytes(event)) + 512
	}
	delta := size - reserved
	if delta > 0 && !acquire(delta) {
		return size
	}
	if entry == nil {
		if b.events == nil {
			b.events = map[realtimeEventKey]*realtimeEventLease{}
		}
		entry = &realtimeEventLease{event: event, bytes: size - 256}
		b.events[key] = entry
	}
	entry.refs++
	if delta < 0 {
		b.release(-delta)
	}
	return 0
}
func (b *realtimeBudget) releaseEvent(key realtimeEventKey) {
	if b == nil {
		return
	}
	b.eventsMu.Lock()
	defer b.eventsMu.Unlock()
	entry := b.events[key]
	if entry == nil {
		return
	}
	entry.refs--
	size := int64(256)
	if entry.refs == 0 {
		size += entry.bytes
		delete(b.events, key)
		if len(b.events) == 0 {
			b.events = nil
		}
	}
	b.release(size)
}

func newRealtimeBudget() *realtimeBudget {
	limit := int64(realtimeTransportBytes)
	// A rollback may reduce this bound, never disable it or increase it past
	// the process envelope. Invalid/zero values keep the safe default.
	if configured, err := strconv.ParseInt(os.Getenv("FLOW_REALTIME_BUDGET_BYTES"), 10, 64); err == nil && configured >= 48<<20 && configured < limit {
		limit = configured
	}
	return &realtimeBudget{limit: limit}
}

func (b *realtimeBudget) acquire(size int64) bool {
	if b == nil {
		return true
	}
	for {
		used := b.used.Load()
		if size < 0 || size > b.limit-used {
			return false
		}
		if b.used.CompareAndSwap(used, used+size) {
			for peak := b.peak.Load(); used+size > peak && !b.peak.CompareAndSwap(peak, used+size); peak = b.peak.Load() {
			}
			return true
		}
	}
}

func (b *realtimeBudget) release(size int64) {
	if b != nil {
		b.used.Add(-size)
		if b.waiters.Load() == 0 {
			return
		}
		b.mu.Lock()
		if b.changed != nil {
			close(b.changed)
			b.changed = nil
		}
		b.mu.Unlock()
	}
}

func (b *realtimeBudget) wait(ctx context.Context, size int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if b.acquire(size) {
		return nil
	}
	// Both source reads and frame projection can run inside a sync
	// snapshot. Invalidate the transaction before queuing for memory
	// held by a publisher that may need this connection.
	if pinnedSyncChanges(ctx) {
		return store.ErrEventSourceBudget
	}
	b.waiters.Add(1)
	defer b.waiters.Add(-1)
	ctx, cancel := context.WithTimeout(ctx, realtimeWriteTimeout)
	defer cancel()
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		b.mu.Lock()
		if b.acquire(size) {
			b.mu.Unlock()
			return nil
		}
		if b.changed == nil {
			b.changed = make(chan struct{})
		}
		changed := b.changed
		b.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-changed:
		}
	}
}

// One subscriber contributes at most once to an event's live reader
// estimate, even if several queue entries share the same payload.
type subscriberEventHold struct {
	count    int
	departed *atomic.Int32
}

func (hold subscriberEventHold) leave() {
	if hold.departed != nil {
		hold.departed.Add(1)
	}
}

type realtimeSubscriber struct {
	userID      string
	mu          sync.Mutex
	channel     chan domain.RealtimeEvent
	budget      *realtimeBudget
	base        int64
	retained    int64
	managed     bool
	handshaking bool // buffer immediately, join live projection after replay
	installing  atomic.Bool
	closed      bool
	// Only unmanaged callers receive directly without acknowledging a batch.
	pending  []realtimePendingEvent
	held     map[realtimeEventKey]subscriberEventHold
	maxBytes int64
	syncV2   bool
}

func realtimeEventBytes(event domain.RealtimeEvent) int {
	return cap(event.Payload) + len(event.ID) + len(event.Type) + len(event.AggregateID) + len(event.ActorID) + len(event.ClientID) + len(event.ResyncRecipientID) + 256
}

func (s *realtimeSubscriber) reconcileLocked() {
	if s.managed {
		return
	}
	consumed := max(0, len(s.pending)-len(s.channel))
	for _, item := range s.pending[:consumed] {
		s.releaseLocked(item.key, item.size)
	}
	s.pending = s.pending[consumed:]
}

func (s *realtimeSubscriber) releaseLocked(key realtimeEventKey, size int) {
	hold, ok := s.held[key]
	if !ok {
		return
	}
	hold.count--
	if hold.count == 0 {
		hold.leave()
		delete(s.held, key)
	} else {
		s.held[key] = hold
	}
	s.retained -= int64(size)
	s.budget.releaseEvent(key)
}

func (s *realtimeSubscriber) push(event domain.RealtimeEvent) bool {
	return s.pushFrom(event, s.budget.acquire)
}

// pushFrom queues an event and pays for it with acquire. An opening stream
// uses its own share: the openings can hold the whole budget between them.
func (s *realtimeSubscriber) pushFrom(event domain.RealtimeEvent, acquire func(int64) bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reconcileLocked()
	size := int64(realtimeEventBytes(event))
	limit := int64(realtimeSubscriberQueueBytes)
	if s.maxBytes > 0 {
		limit = s.maxBytes
	}
	if s.closed || s.retained+size > limit || s.budget.retainEventFrom(event, 0, acquire) != 0 {
		return false
	}
	select {
	case s.channel <- event:
		s.retained += size
		key := eventKey(event)
		if s.held == nil {
			s.held = map[realtimeEventKey]subscriberEventHold{}
		}
		hold := s.held[key]
		hold.count++
		s.held[key] = hold
		if !s.managed {
			s.pending = append(s.pending, realtimePendingEvent{key, int(size)})
		}
		return true
	default:
		s.budget.releaseEvent(eventKey(event))
		return false
	}
}

func (s *realtimeSubscriber) releaseEvent(event domain.RealtimeEvent) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.releaseLocked(eventKey(event), realtimeEventBytes(event))
}

func (s *realtimeSubscriber) collapse(event domain.RealtimeEvent) {
	s.collapseFrom(event, s.budget.acquire)
}

func (s *realtimeSubscriber) collapseFrom(event domain.RealtimeEvent, acquire func(int64) bool) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.reconcileLocked()
drain:
	for {
		select {
		case queued := <-s.channel:
			s.releaseLocked(eventKey(queued), realtimeEventBytes(queued))
		default:
			break drain
		}
	}
	s.pending = nil
	s.mu.Unlock()
	if !s.pushFrom(domain.RealtimeEvent{ID: event.ID, Type: "workspace.resync_required", CreatedAt: event.CreatedAt}, acquire) {
		s.mu.Lock()
		if !s.closed {
			s.closed = true
			close(s.channel)
		}
		s.mu.Unlock()
	}
}

func (s *realtimeSubscriber) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.closed {
		s.closed = true
		close(s.channel)
	}
	for range s.channel {
	}
	for key, hold := range s.held {
		hold.leave()
		for range hold.count {
			s.budget.releaseEvent(key)
		}
	}
	s.budget.release(s.base)
	s.retained, s.base, s.pending, s.held = 0, 0, nil, nil
}

func (s *realtimeSubscriber) beginLiveDelivery() {
	s.mu.Lock()
	s.handshaking = false
	s.mu.Unlock()
}

func (h *realtimeHub) subscribeTransport(workspace, workspaceID, since string, durable bool, acquire func(int64) bool) (*realtimeSubscriber, func()) {
	if durable {
		since = ""
	}
	return h.subscribeLockedMode(workspace, workspaceID, since, "", true, false, acquire)
}

// A lease survives projection, Write and Flush. ResponseController unwraps
// middleware, so the deadline covers a blocked socket flush as well.
type realtimeBudgetWriter struct {
	exit sseExitTrace
	http.ResponseWriter
	budget      *realtimeBudget
	telemetry   *telemetry.Recorder
	frames      []realtimeEventKey
	frameBytes  int64
	share       int64 // held for the opening and not spent yet
	wrote       bool  // an event was started, so the status is sent
	startStream func() bool
}

// acquire pays from the share first. Openings that hold the whole budget
// between them can then still subscribe and send their first frame: nobody
// waits for more while holding a share, and the budget's use does not grow.
func (w *realtimeBudgetWriter) acquire(size int64) bool {
	own := min(size, w.share)
	if !w.budget.acquire(size - own) {
		return false
	}
	w.share -= own
	return true
}

// takeFrame holds all that one large frame needs, at once and without waiting:
// taken step by step, many of them would stop each other half way.
func (w *realtimeBudgetWriter) takeFrame(event domain.RealtimeEvent, copies int) bool {
	need := int64(realtimeEventBytes(event)*copies + 1<<20)
	if !w.budget.acquire(max(0, need-w.share)) {
		return false
	}
	w.share = max(need, w.share)
	return true
}

func (w *realtimeBudgetWriter) releaseShare() {
	w.budget.release(w.share)
	w.share = 0
}

func (w *realtimeBudgetWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func (w *realtimeBudgetWriter) recordFrame(transport, kind string, bytes int) {
	telemetry.RealtimeMessage(w.telemetry, transport, kind, bytes)
}

func (w *realtimeBudgetWriter) Flush() {
	_ = w.FlushError()
}

func (w *realtimeBudgetWriter) FlushError() error {
	defer w.releaseFrames()
	return http.NewResponseController(w.ResponseWriter).Flush()
}
func (w *realtimeBudgetWriter) releaseFrames() {
	for _, key := range w.frames {
		w.budget.releaseEvent(key)
	}
	w.frames = nil
	w.budget.release(w.frameBytes)
	w.frameBytes = 0
}

func (w *realtimeBudgetWriter) retainFrame(event domain.RealtimeEvent) bool {
	// Include the growth history of the slice of keys held through Flush.
	const entryWork = 384
	if !w.acquire(entryWork) {
		return false
	}
	reserved := int64(realtimeEventBytes(event)) + 768 // the most a frame's event takes
	reserved = min(reserved, w.share)
	w.share -= reserved
	if w.budget.retainEventWithReservation(event, reserved) != 0 {
		w.share += reserved
		w.budget.release(entryWork)
		return false
	}
	w.frameBytes += entryWork
	w.frames = append(w.frames, eventKey(event))
	return true
}

func flushRealtime(w http.ResponseWriter) bool {
	controller := http.NewResponseController(w)
	_ = controller.SetWriteDeadline(time.Now().Add(realtimeWriteTimeout))
	return controller.Flush() == nil
}

func (s *server) writeRealtimeBatch(w http.ResponseWriter, r *http.Request, subscriber *realtimeSubscriber, batch []domain.RealtimeEvent, durable bool, replaySeq int64) bool {
	// The caller hands off the batch. Keep only the unconsumed suffix
	// charged, including the current frame until its own flush returns.
	// A later projection must not wait for a reader that has left.
	releaseFirst := func() {
		event := batch[0]
		batch[0] = domain.RealtimeEvent{}
		batch = batch[1:]
		subscriber.releaseEvent(event)
	}
	defer func() {
		for len(batch) != 0 {
			releaseFirst()
		}
	}()
	if state, ok := r.Context().Value(syncV2StreamKey{}).(*syncV2Stream); ok {
		state.subscriber = subscriber
		return s.writeSyncV2Batch(w, r, state, batch)
	}
	for ; len(batch) != 0; releaseFirst() {
		event := batch[0]
		if durable && event.Seq > 0 && event.Seq <= replaySeq {
			continue
		}
		if event.Type == "presence.updated" {
			superseded := false
			for _, later := range batch[1:] {
				superseded = superseded || later.Type == event.Type
			}
			if superseded {
				continue
			}
		}
		if !s.writeProjectedRealtime(w, r, event) {
			return false
		}
	}
	ok := flushRealtime(w)
	if traceSSEExits && !ok {
		noteSSEExit(w, "flush", "", nil, false)
	}
	return ok
}

func (s *server) writeProjectedRealtime(w http.ResponseWriter, r *http.Request, event domain.RealtimeEvent) bool {
	defer telemetry.Begin(r.Context(), telemetry.Realtime).End()
	if handled, ok := s.writeSharedEventFrame(w, r, event); handled {
		return ok
	}
	release, err := acquireRealtimeWork(r.Context(), s.realtime.budget, 8<<10)
	if err != nil {
		retry := writeRealtimeRetry(w, err)
		noteSSEExit(w, "admission", event.Type, err, retry)
		return false
	}
	defer release()
	session, _ := r.Context().Value(realtimeSessionKey{}).(*realtimeSession)
	var projected domain.RealtimeEvent
	var visible bool
	if session == nil {
		projected, visible, err = s.pagedRealtimeEvent(r, event)
	} else if event.Type == "notification.created" && event.Seq == 0 && s.realtimeSessionRead(r, workspaceKey(r)) && !strings.HasPrefix(authUser(r).ID, "app_") {
		credential := r.Context().Value(authenticatedCredentialKey{}).(authenticatedCredential)
		projected = event
		var releasePayload func()
		projected.Payload, releasePayload, err = s.store.RealtimeNotificationPayload(r.Context(), workspaceKey(r), session.workspaceID, credential.sessionToken, credential.userID, event.AggregateID)
		if releasePayload != nil {
			defer releasePayload()
		}
		// Most streams are not the recipient's. Only the recipient's asks
		// whether it can still open what the notification is about.
		if visible = err == nil && len(projected.Payload) != 0; visible {
			visible, err = s.notificationReadable(r.Context(), workspaceKey(r), credential.userID, event.AggregateID)
		}
	} else {
		projected, visible, err = s.sessionEventFallback(r, session, event)
	}
	if err != nil {
		retry := writeRealtimeRetry(w, err)
		if traceSSEExits {
			stage := "paged"
			if session != nil {
				stage = "session"
			}
			noteSSEExit(w, stage, event.Type, err, retry)
		}
		return false
	}
	if !visible {
		return true
	}
	if !s.streamWritable(w, r) {
		return false
	}
	sidechannel, _ := r.Context().Value(syncV2SidechannelKey{}).(bool)
	room := realtimeEventBytes(projected) <= realtimeWorkBytes/2
	if bounded, ok := w.(*realtimeBudgetWriter); ok && room && len(projected.Payload) > domain.MaxRealtimeLivePayloadBytes {
		copies := 1
		if sidechannel || bytes.ContainsAny(projected.Payload, "\r\n") {
			copies = 2
		}
		room = bounded.takeFrame(projected, copies)
		defer bounded.releaseShare()
	}
	if !room {
		projected = domain.RealtimeEvent{ID: event.ID, Type: "workspace.resync_required", CreatedAt: time.Now().UTC()}
	}
	var ok bool
	if sidechannel {
		ok = writeSummaryFrame(r, projected.Type == "workspace.resync_required", func() bool {
			return writeRealtimeSSE(w, projected, s.realtime.node, true) && flushRealtime(w)
		})
	} else {
		ok = writeSSE(w, projected, s.realtime.node) && flushRealtime(w)
	}
	if traceSSEExits && !ok {
		noteSSEExit(w, "flush", event.Type, nil, false)
	}
	return ok
}

func (s *server) replayBudgetedChanges(w http.ResponseWriter, r *http.Request, workspaceID string, since int64) (int64, bool) {
	window, err := s.store.OpenRealtimeReplay(r.Context(), workspaceID, since)
	if err != nil {
		retry := writeRealtimeRetry(w, err)
		noteSSEExit(w, "replay", "", err, retry)
		return since, false
	}
	return s.replayBudgetedWindow(w, r, window, since)
}

func (s *server) replayBudgetedWindow(w http.ResponseWriter, r *http.Request, window store.RealtimeReplayWindow, since int64) (int64, bool) {
	cursor := since
	// The event sequencer numbers each workspace consecutively. Replay
	// requires every number through this fixed head, even for hidden events.
	const pageSize = 64
	const pages = (maxReplayChanges + pageSize - 1) / pageSize
	if window.ResyncRequired || window.Head-since > maxReplayChanges {
		return window.Head, s.writeReplayResync(w, window.Head, false)
	}
	for range pages {
		next, more, ok := s.replayBudgetedPage(w, r, window, cursor)
		cursor = next
		if !ok || !more {
			return cursor, ok
		}
	}
	return window.Head, s.writeReplayResync(w, window.Head, false)
}

func (s *server) writeReplayResync(w http.ResponseWriter, head int64, journal bool) bool {
	// Replay can reach a newer head than the greeting. Send the same
	// position used for the handoff to live delivery.
	position := map[string]any{"cursor": strconv.FormatInt(head, 10)}
	if journal {
		position["schema"] = 2
	}
	payload, _ := json.Marshal(position)
	return writeSSE(w, domain.RealtimeEvent{ID: idgen.New("resync_"), Type: "workspace.resync_required", Payload: payload, CreatedAt: time.Now().UTC()}, s.realtime.node) && flushRealtime(w)
}

func (s *server) replayBudgetedRecord(w http.ResponseWriter, r *http.Request, workspaceID string, cursor int64) (int64, bool, bool) {
	window, err := s.store.OpenRealtimeReplay(r.Context(), workspaceID, cursor)
	if err != nil {
		retry := writeRealtimeRetry(w, err)
		noteSSEExit(w, "replay", "", err, retry)
		return cursor, false, false
	}
	return s.replayBudgetedPage(w, r, window, cursor)
}

func (s *server) replayBudgetedPage(w http.ResponseWriter, r *http.Request, window store.RealtimeReplayWindow, cursor int64) (int64, bool, bool) {
	if s.syncV2RealtimeEnabled() {
		r = r.WithContext(context.WithValue(r.Context(), eventDeliverySuppressKey{}, true))
	}
	budget, held := s.realtime.budget, int64(9<<20)
	if err := budget.wait(r.Context(), held); err != nil {
		retry := writeRealtimeRetry(w, err)
		noteSSEExit(w, "admission", "", err, retry)
		return cursor, false, false
	}
	defer func() { budget.release(held) }()
	page, err := s.store.ReadRealtimeReplayPage(r.Context(), window, cursor, 1<<20)
	// Only the read needs room for the largest page. The projection waits for
	// the budget too and must find what the page does not occupy. A page with a
	// large change keeps room for its frame, but never all of the 9 MB.
	kept := min(replayPageBytes(page), held)
	if bounded, ok := w.(*realtimeBudgetWriter); ok && kept > domain.MaxRealtimeLivePayloadBytes {
		room := max(0, 6<<20-kept)
		bounded.share += room
		defer bounded.releaseShare()
		held -= room
	}
	budget.release(held - kept)
	held = kept
	if err != nil {
		retry := writeRealtimeRetry(w, err)
		noteSSEExit(w, "replay", "", err, retry)
		return cursor, false, false
	}
	if page.ResyncRequired {
		return page.Head, false, s.writeReplayResync(w, page.Head, false)
	}
	for _, record := range page.Records {
		cursor = record.Seq
		event := domain.RealtimeEvent{ID: record.Event.ID, Seq: record.Seq, Type: record.Event.Type, AggregateID: record.Event.AggregateID, ActorID: record.ActorID, Payload: record.Event.Payload, CreatedAt: record.Event.CreatedAt}
		if !s.writeProjectedRealtime(w, r, event) {
			return cursor, false, false
		}
	}
	return cursor, page.HasMore, true
}

// replayPageBytes is the memory of a page: its records with their payloads and
// strings, and what the event built from each needs beside them.
func replayPageBytes(page store.ChangePage) int64 {
	size := cap(page.Records) * int(unsafe.Sizeof(store.ChangeRecord{}))
	for _, record := range page.Records {
		event := record.Event
		size += cap(event.Payload) + len(event.ID) + len(event.Type) + len(event.AggregateID) + len(record.ActorID) + 256
	}
	return int64(size)
}

func (s *server) handleBudgetedCollaboration(ctx context.Context, r *http.Request, client *realtimeSocketClient, kind websocket.MessageType, message []byte) (err error) {
	// The socket carries the upgrade's request values. Charge admission,
	// access checks and persistence to the same per-frame deadline.
	ctx, cancel := context.WithTimeout(ctx, realtimeWriteTimeout)
	defer cancel()
	defer func() {
		// Drivers can report a different error when cancellation wins.
		if ctx.Err() == context.DeadlineExceeded {
			err = ctx.Err()
		}
	}()
	r = r.WithContext(ctx)
	workBytes := int64(len(message)*8 + 64<<10)
	if kind == websocket.MessageText {
		workBytes = int64(len(message)*2 + 4096)
	}
	release, err := acquireRealtimeWork(ctx, client.budget, workBytes)
	if err != nil {
		return fmt.Errorf("%w: %v", errRealtimeBudget, err)
	}
	defer release()
	switch kind {
	case websocket.MessageText:
		return s.handleCollaborationCommand(r, client, message)
	case websocket.MessageBinary:
		return s.handleCollaborationFrame(r, client, message)
	}
	return nil
}

type sharedSocketPayload struct {
	data     []byte
	budget   *realtimeBudget
	refs     atomic.Int64
	reserved int64
}

func (p *sharedSocketPayload) release() {
	if p != nil && p.refs.Add(-1) == 0 {
		p.budget.release(p.reserved)
	}
}

func (message realtimeSocketMessage) release(client *realtimeSocketClient) {
	client.queuedBytes.Add(-int64(len(message.data)))
	client.budget.release(message.reserved)
	message.shared.release()
}

func subscriberBaseBytes(capacity int) int64 {
	return int64(capacity)*int64(unsafe.Sizeof(domain.RealtimeEvent{})+8) + 2048
}

// Authorize after dequeue as well: a revocation can leave older frames in
// the send channel even after the socket has left the document.
func (s *server) socketMessageAccessError(client *realtimeSocketClient, message realtimeSocketMessage) error {
	if message.documentID == "" {
		return nil
	}
	h := s.realtime
	h.mu.Lock()
	_, joined := client.documents[message.documentID]
	issueID := client.issueDocuments[message.documentID]
	revoked := client.credentialRevoked
	bodyDelta := client.hasDocumentBodyAccess(message.documentID)
	h.mu.Unlock()
	if !joined || revoked {
		return store.ErrAuthForbidden
	}
	if bodyDelta && client.checkBodyAccess != nil {
		ctx, cancel := context.WithTimeout(client.lifetime, 3*time.Second)
		defer cancel()
		_, err := client.checkBodyAccess(ctx, message.documentID)
		// A denied or replaced document already has a notice queued.
		// Reconnect on other failed checks so the client can replay missing updates.
		if err != nil && !databaseReadUnavailable(err) && !errors.Is(err, store.ErrAuthForbidden) && !errors.Is(err, store.ErrDocumentBodyGeneration) {
			client.cancel()
		}
		return err
	}
	if client.checkCredential != nil {
		valid, err := client.checkCredential(client.lifetime)
		if databaseReadUnavailable(err) {
			return err
		}
		if !valid {
			return store.ErrAuthForbidden
		}
	}
	if issueID != "" && client.checkIssue != nil {
		allowed, err := s.recheckIssueDocument(client.lifetime, client, message.documentID, issueID)
		if err != nil {
			if !databaseReadUnavailable(err) {
				client.cancel()
			}
			return err
		}
		if !allowed {
			return store.ErrAuthForbidden
		}
		return nil
	}
	if client.checkDocument != nil {
		role, conflict, err := client.checkDocument(client.lifetime, message.documentID)
		if err != nil || conflict {
			if !databaseReadUnavailable(err) {
				client.cancel()
			}
			if err != nil {
				return err
			}
			return store.ErrAuthForbidden
		}
		if role == "none" {
			h.revokeDocument(client, message.documentID, "")
			return store.ErrAuthForbidden
		}
		h.setEditAccess(client, message.documentID, canEditDocument(role))
		if !h.joinedDocument(client, message.documentID) {
			return store.ErrAuthForbidden
		}
	}
	return nil
}

var errRealtimeBudget = errors.New("realtime transport budget exceeded")

type realtimeJSONEncoding struct {
	ctx    context.Context
	budget *realtimeBudget
	held   int64
}

func (e *realtimeJSONEncoding) marshal(value any) ([]byte, error) {
	if e.budget == nil {
		return json.Marshal(value)
	}
	work, err := store.MetadataJSONEncodingWork(e.ctx, value)
	if errors.Is(err, store.ErrMetadataWorkBudget) {
		return nil, store.ErrEventSourceBudget
	}
	if err != nil {
		return nil, err
	}
	if !e.budget.acquire(int64(work)) {
		return nil, store.ErrEventSourceBudget
	}
	raw, err := json.Marshal(value)
	retained := int64(cap(raw))
	e.held += retained
	e.budget.release(int64(work) - retained)
	return raw, err
}

func (e *realtimeJSONEncoding) close() {
	e.releaseTo(0)
}

func (e *realtimeJSONEncoding) releaseTo(retained int64) {
	if excess := e.held - retained; excess > 0 {
		e.held = retained
		e.budget.release(excess)
	}
}

func acquireRealtimeWork(ctx context.Context, budget *realtimeBudget, size int64) (func(), error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err := budget.wait(ctx, size); err != nil {
		return nil, err
	}
	var once sync.Once
	return func() { once.Do(func() { budget.release(size) }) }, nil
}

// Grow only after reserving the new allocation. Idle readers hold no full
// frame reservation; 2,000 open sockets must still be able to wait for edits.
func readBudgetedCollaboration(ctx context.Context, connection *websocket.Conn, budget *realtimeBudget) (websocket.MessageType, []byte, func(), error) {
	kind, reader, err := connection.Reader(ctx)
	if err != nil {
		return kind, nil, func() {}, err
	}
	var raw []byte
	var held int64
	release := func() { budget.release(held) }
	for {
		if len(raw) == cap(raw) {
			if len(raw) == maxCollaborationFrameSize {
				var extra [1]byte
				n, err := reader.Read(extra[:])
				if n == 0 && err == io.EOF {
					return kind, raw, release, nil
				}
				release()
				return kind, nil, func() {}, errors.New("collaboration frame exceeded")
			}
			capacity := min(maxCollaborationFrameSize, max(4096, cap(raw)*2))
			if !budget.acquire(int64(capacity)) {
				release()
				return kind, nil, func() {}, errRealtimeBudget
			}
			next := make([]byte, len(raw), capacity)
			copy(next, raw)
			budget.release(held)
			raw, held = next, int64(capacity)
		}
		n, err := reader.Read(raw[len(raw):cap(raw)])
		raw = raw[:len(raw)+n]
		if err == io.EOF {
			return kind, raw, release, nil
		}
		if err != nil {
			release()
			return kind, nil, func() {}, err
		}
	}
}
