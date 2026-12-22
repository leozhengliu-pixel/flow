package main

import (
	"context"
	"errors"
	"log"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"flow/api/internal/coordination"
	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func (s *server) publishRealtime(workspace string, event domain.RealtimeEvent) {
	if domain.RoutineCredentialEvent(event.Type) {
		return
	}
	s.stampChangeCursor(&event)
	if s.liveSQLPeerDelivery() {
		s.realtime.mu.Lock()
		s.realtime.sqlSnapshotDelivery = true
		s.realtime.mu.Unlock()
	}
	mode := s.recordPeerSyncMode()
	if mode == "off" {
		s.realtime.publish(workspace, event)
		s.queueSocketAccessCheck(workspace, event)
	} else if s.publishPeerEvent(workspace, event) {
		s.queueSocketAccessCheck(workspace, event)
	}
	if s.coordinator == nil {
		return
	}
	if mode != "on" && !remoteEventKeepsState(event.Type) && !ephemeralRealtimeEvent(event.Type) {
		// Before the event (and the writer's response): a request on another
		// server then reloads the workspace instead of using its old copy.
		// Signals (agent streaming, notifications) change no workspace state.
		s.bumpWorkspaceVersion(workspace, event)
	}
	if event.Seq > 0 {
		// The change log can replay committed events. Redis transport is a
		// hint, after the legacy freshness barrier and local access check.
		event.Payload = slices.Clone(event.Payload)
		s.goBackground(func(ctx context.Context) { s.publishRedisRealtime(ctx, mode, workspace, event) })
		return
	}
	s.publishRedisRealtime(context.Background(), mode, workspace, event)
}

func (s *server) publishRedisRealtime(ctx context.Context, mode, workspace string, event domain.RealtimeEvent) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if mode == "on" && event.Seq > 0 {
		// A fleet using SQL replay publishes only the durable head hint.
		if raw, err := s.store.RecordJournalEventSeq(ctx, event.ID); err == nil {
			if head, err := strconv.ParseInt(raw, 10, 64); err == nil && head > 0 {
				event = domain.RealtimeEvent{ID: event.ID, Seq: head, Type: peerHeadEventType, ClientID: event.ClientID, CreatedAt: event.CreatedAt}
			}
		}
	}
	if err := s.coordinator.Publish(ctx, workspace, event); err != nil {
		log.Printf("Redis publish workspace=%s event=%s: %v", workspace, event.Type, err)
	}
}

func (s *server) startCoordination() {
	if s.coordinator == nil || !s.coordinationStarted.CompareAndSwap(false, true) {
		return
	}
	parent := s.coordinationContext
	if parent == nil {
		parent = context.Background()
	}
	listenCtx, stop := s.bindBackground(parent)
	if s.recordPeerSyncMode() != "off" {
		s.goWorker(func(ctx context.Context) {
			poll, stop := bindLifetime(listenCtx, ctx)
			defer stop()
			s.pollPeerChanges(poll)
		})
	}
	if !s.goBackground(func(context.Context) {
		defer stop()
		subscribedBefore := false
		for listenCtx.Err() == nil {
			err := s.coordinator.Listen(listenCtx, s.receiveRemoteEvent, func(resubscribed bool) {
				if s.recordPeerSyncMode() != "off" {
					for _, workspace := range s.store.WorkspaceKeys() {
						s.remoteEvents.wake(workspace, s.scheduleRemoteEvents)
					}
					if resubscribed || subscribedBefore {
						s.realtime.resyncAll()
						s.queueAllSocketAccessChecks()
					}
					subscribedBefore = true
					return
				}
				// The first subscription loads every workspace; after any
				// reconnect, events published while this instance was not
				// subscribed are gone, so reload and resync instead.
				missed := resubscribed || subscribedBefore
				subscribedBefore = true
				ctx, cancel := context.WithTimeout(store.WithColdWork(listenCtx, "worker"), 10*time.Second)
				err := s.store.ReloadAllWorkspaces(ctx)
				cancel()
				if err != nil && listenCtx.Err() == nil {
					log.Printf("Redis coordination refresh: %v", err)
				}
				if missed {
					log.Printf("Redis event subscription restored; resyncing realtime subscribers")
					s.realtime.resyncAll()
					// Access changes may be among the lost events.
					s.queueAllSocketAccessChecks()
				}
			})
			if err != nil && !errors.Is(err, context.Canceled) {
				log.Printf("Redis event subscriber: %v; reconnecting", err)
			}
			select {
			case <-listenCtx.Done():
				return
			case <-time.After(time.Second):
			}
		}
	}) {
		stop()
	}
}

// receiveRemoteEvent takes a peer's event off the Redis subscription. It must
// not block: the subscription buffers a limited number of messages.
func (s *server) receiveRemoteEvent(envelope coordination.EventEnvelope) {
	if domain.RoutineCredentialEvent(envelope.Event.Type) {
		return
	}
	if envelope.Event.Type == agentAnswerEventType {
		// An answer for a chat reply running here; never shown to browsers (agent_live_answer.go).
		s.goBackground(func(context.Context) { s.receiveForwardedAgentAnswer(envelope.Workspace, envelope.Event) })
		return
	}
	if s.receiveCollaborationEvent(envelope.Workspace, envelope.Event) {
		return
	}
	s.remoteEvents.push(envelope.Workspace, envelope.Event, s.recordPeerSyncMode() != "off", s.scheduleRemoteEvents)
}

type peerReloadRequest struct {
	all         bool
	one         bool
	projectOnly bool
	batch       []domain.RealtimeEvent
}

// remoteEventQueue batches legacy envelopes while off. Peer sync coalesces
// durable heads and bounds side-channel envelopes; SQL supplies their payloads.
type remoteEventQueue struct {
	mu            sync.Mutex
	pending       map[string][]domain.RealtimeEvent
	running       map[string]bool
	bytes         map[string]int
	heads         map[string]int64
	waking        map[string]bool
	overflow      map[string]bool
	consumers     map[string]*peerChangeConsumer
	clients       map[string]map[string]string
	clientBytes   map[string]int
	hintOverflow  map[string]bool
	reloadPending map[string]*peerReloadRequest
	reloadRunning map[string]bool
	reloadDone    map[string]chan struct{}
}

const remoteEventQueueMaxBytes = 256 << 10
const remoteEventQueueMaxEvents = 64
const peerHeadEventType = "__peer_head"
const peerClientHintMaxBytes = 64 << 10
const peerClientHintMaxEvents = 256

func (q *remoteEventQueue) wake(workspace string, apply func(string)) {
	q.push(workspace, domain.RealtimeEvent{Type: peerHeadEventType}, true, apply)
}

func (q *remoteEventQueue) push(workspace string, event domain.RealtimeEvent, peerSync bool, apply func(string)) {
	q.mu.Lock()
	if q.pending == nil {
		q.pending, q.running = map[string][]domain.RealtimeEvent{}, map[string]bool{}
	}
	if peerSync && q.bytes == nil {
		q.bytes, q.heads, q.waking, q.overflow = map[string]int{}, map[string]int64{}, map[string]bool{}, map[string]bool{}
	}
	if !peerSync {
		q.pending[workspace] = append(q.pending[workspace], event)
	} else if event.Type == peerHeadEventType || event.Seq > 0 {
		q.noteClientLocked(workspace, event)
		q.heads[workspace] = max(q.heads[workspace], event.Seq)
		q.waking[workspace] = true
	} else if !q.overflow[workspace] {
		size := realtimeEventBytes(event)
		if len(q.pending[workspace]) >= remoteEventQueueMaxEvents || size > remoteEventQueueMaxBytes-q.bytes[workspace] {
			diagnoseRealtimeResync("redis-sidechannel-overflow")
			q.pending[workspace] = []domain.RealtimeEvent{{ID: idgen.New("resync_"), Type: "workspace.resync_required", CreatedAt: time.Now().UTC()}}
			q.bytes[workspace] = realtimeEventBytes(q.pending[workspace][0])
			q.overflow[workspace] = true
		} else {
			q.pending[workspace] = append(q.pending[workspace], event)
			q.bytes[workspace] += size
		}
	}
	start := !q.running[workspace]
	q.running[workspace] = true
	q.mu.Unlock()
	if start {
		apply(workspace)
	}
}

func (s *server) scheduleRemoteEvents(workspace string) {
	if !s.goBackground(func(context.Context) { s.applyRemoteEvents(workspace) }) {
		s.remoteEvents.discard(workspace)
	}
}

func (q *remoteEventQueue) noteClientLocked(workspace string, event domain.RealtimeEvent) {
	if event.ID == "" {
		return
	}
	if q.clients == nil {
		q.clients, q.clientBytes, q.hintOverflow = map[string]map[string]string{}, map[string]int{}, map[string]bool{}
	}
	if q.hintOverflow[workspace] {
		return
	}
	if q.clients[workspace] == nil {
		q.clients[workspace] = map[string]string{}
	}
	old, exists := q.clients[workspace][event.ID]
	size := q.clientBytes[workspace] + len(event.ID) + len(event.ClientID)
	if exists {
		size -= len(event.ID) + len(old)
	}
	if size > peerClientHintMaxBytes || !exists && len(q.clients[workspace]) >= peerClientHintMaxEvents {
		delete(q.clients, workspace)
		delete(q.clientBytes, workspace)
		q.hintOverflow[workspace] = true
		return
	}
	q.clients[workspace][event.ID] = event.ClientID
	q.clientBytes[workspace] = size
}

func (q *remoteEventQueue) takeClient(workspace, id string) (string, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	client, exists := q.clients[workspace][id]
	if exists {
		delete(q.clients[workspace], id)
		q.clientBytes[workspace] -= len(id) + len(client)
		if len(q.clients[workspace]) == 0 {
			delete(q.clients, workspace)
			delete(q.clientBytes, workspace)
		}
	}
	return client, exists
}

func (q *remoteEventQueue) clearClients(workspace string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	delete(q.clients, workspace)
	delete(q.clientBytes, workspace)
	delete(q.hintOverflow, workspace)
}

func (q *remoteEventQueue) resetClientOverflow(workspace string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	delete(q.hintOverflow, workspace)
}

// take returns the workspace's waiting events, or none once its worker should
// stop.
func (q *remoteEventQueue) take(workspace string) []domain.RealtimeEvent {
	q.mu.Lock()
	defer q.mu.Unlock()
	batch := q.pending[workspace]
	if q.waking[workspace] {
		batch = append(batch, domain.RealtimeEvent{Type: peerHeadEventType, Seq: q.heads[workspace]})
	}
	q.clearPendingLocked(workspace)
	if len(batch) == 0 {
		delete(q.running, workspace)
	}
	return batch
}

func (q *remoteEventQueue) clearPendingLocked(workspace string) {
	delete(q.pending, workspace)
	delete(q.bytes, workspace)
	delete(q.heads, workspace)
	delete(q.waking, workspace)
	delete(q.overflow, workspace)
}

func (q *remoteEventQueue) discard(workspace string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.clearPendingLocked(workspace)
	delete(q.running, workspace)
	delete(q.clients, workspace)
	delete(q.clientBytes, workspace)
	delete(q.hintOverflow, workspace)
}

func isLegacyProjectBatch(batch []domain.RealtimeEvent) bool {
	if len(batch) == 0 || len(batch) > remoteEventQueueMaxEvents {
		return false
	}
	for _, event := range batch {
		if event.Type != "project.updated" || event.Seq <= 0 || event.ID == "" {
			return false
		}
	}
	return true
}

func (q *remoteEventQueue) queueReload(workspace string, all, one bool, batch []domain.RealtimeEvent, start func(string)) {
	if !all && !one {
		return
	}
	q.mu.Lock()
	if q.reloadPending == nil {
		q.reloadPending = map[string]*peerReloadRequest{}
		q.reloadRunning = map[string]bool{}
		q.reloadDone = map[string]chan struct{}{}
	}
	req := q.reloadPending[workspace]
	projectBatch := !all && isLegacyProjectBatch(batch)
	if req == nil {
		req = &peerReloadRequest{all: all, one: one, projectOnly: projectBatch}
		if projectBatch {
			req.batch = slices.Clone(batch)
		}
		q.reloadPending[workspace] = req
	} else {
		req.all = req.all || all
		req.one = req.one || one
		if req.all || !req.projectOnly || !projectBatch || len(req.batch)+len(batch) > remoteEventQueueMaxEvents {
			req.projectOnly = false
			req.batch = nil
		} else {
			req.batch = append(req.batch, batch...)
		}
	}
	launch := !q.reloadRunning[workspace]
	if launch {
		q.reloadRunning[workspace] = true
		q.reloadDone[workspace] = make(chan struct{})
	}
	q.mu.Unlock()
	if launch {
		start(workspace)
	}
}

func (q *remoteEventQueue) takeReload(workspace string) (peerReloadRequest, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	req := q.reloadPending[workspace]
	if req == nil || (!req.all && !req.one) {
		delete(q.reloadPending, workspace)
		delete(q.reloadRunning, workspace)
		if done := q.reloadDone[workspace]; done != nil {
			delete(q.reloadDone, workspace)
			close(done)
		}
		return peerReloadRequest{}, false
	}
	delete(q.reloadPending, workspace)
	return *req, true
}

func (q *remoteEventQueue) discardReload(workspace string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	delete(q.reloadPending, workspace)
	delete(q.reloadRunning, workspace)
	if done := q.reloadDone[workspace]; done != nil {
		delete(q.reloadDone, workspace)
		close(done)
	}
}

func (q *remoteEventQueue) waitReloadIdle(ctx context.Context, workspace string) error {
	for {
		q.mu.Lock()
		done := q.reloadDone[workspace]
		q.mu.Unlock()
		if done == nil {
			return nil
		}
		select {
		case <-done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (s *server) schedulePeerReload(workspace string) {
	if !s.goBackground(func(context.Context) { s.runPeerReload(workspace) }) {
		s.remoteEvents.discardReload(workspace)
	}
}

func (s *server) runPeerReload(workspace string) {
	lifetime := s.workerContext()
	defer func() {
		if lifetime.Err() != nil {
			s.remoteEvents.discardReload(workspace)
		}
	}()
	for lifetime.Err() == nil {
		req, ok := s.remoteEvents.takeReload(workspace)
		if !ok {
			return
		}
		ctx, cancel := context.WithTimeout(store.WithPeerInstall(lifetime), workspaceReloadTimeout)
		var err error
		version, versionErr := int64(0), error(nil)
		if s.coordinator != nil && (req.all || req.one) {
			version, versionErr = s.sharedWorkspaceVersion(ctx, workspace)
		}
		one := req.one
		if one && !req.all && versionErr == nil && version > 0 && s.workspaceVersions.current(workspace) >= version && s.store.HasWorkspace(workspace) {
			one = false
		}
		if req.all {
			err = s.store.ReloadAllWorkspaces(ctx)
		} else if one {
			if s.coordinator != nil && s.store.BoundedMetadataEnabled() && versionErr == nil && version > 0 {
				if !req.projectOnly || !s.installedLegacyProjectBatch(ctx, workspace, req.batch) {
					err = s.reloadWorkspaceTarget(ctx, workspace, version, false)
				}
			} else if s.coordinator != nil {
				err = s.reloadWorkspaceTarget(ctx, workspace, 0, false)
			} else {
				reload := s.store.ReloadWorkspace
				if s.reloadWorkspaceFn != nil {
					reload = s.reloadWorkspaceFn
				}
				err = reload(ctx, workspace)
			}
		}
		cancel()
		if lifetime.Err() != nil {
			return
		}
		if err == nil && versionErr == nil && version > 0 {
			s.workspaceVersions.record(workspace, version)
		}
		if err != nil {
			slog.Warn("background peer reload failed", "workspace", workspace, "all", req.all, "cause", requestErrorCode(err))
		}
	}
}

// applyRemoteEvents installs durable transactions before publishing their SQL
// events. Non-journal signals retain the compatibility reload path.
func (s *server) applyRemoteEvents(workspace string) {
	lifetime := s.workerContext()
	defer func() {
		if lifetime.Err() != nil {
			s.remoteEvents.discard(workspace)
		}
	}()
	if s.recordPeerSyncMode() == "off" {
		s.applyLegacyRemoteEvents(workspace)
		return
	}
	for lifetime.Err() == nil {
		batch := s.remoteEvents.take(workspace)
		if len(batch) == 0 {
			return
		}
		// Peer changes: their installs go ahead of local writers queued for
		// the write lock (store.WithPeerInstall).
		ctx, cancel := context.WithTimeout(store.WithPeerInstall(lifetime), workspaceReloadTimeout)
		err := s.syncPeerWorkspace(ctx, workspace)
		if err == nil {
			all, one := false, false
			for _, event := range batch {
				if event.Type == peerHeadEventType {
					continue
				}
				if s.liveSQLPeerDelivery() {
					s.realtime.publish(workspace, event)
					s.queueSocketAccessCheck(workspace, event)
					if event.Type == "workspace.resync_required" || strings.HasPrefix(event.Type, "workspace.") {
						all = true
					} else if !remoteEventKeepsState(event.Type) {
						one = true
					}
					continue
				}
				if event.Type == "workspace.resync_required" || strings.HasPrefix(event.Type, "workspace.") {
					err = s.store.ReloadAllWorkspaces(ctx)
				} else if !remoteEventKeepsState(event.Type) {
					err = s.store.ReloadWorkspace(ctx, workspace)
				}
				if err != nil {
					break
				}
				s.realtime.publish(workspace, event)
				s.queueSocketAccessCheck(workspace, event)
			}
			if s.liveSQLPeerDelivery() && (all || one) {
				s.remoteEvents.queueReload(workspace, all, one, nil, s.schedulePeerReload)
			}
		}
		cancel()
		if err != nil && lifetime.Err() == nil {
			slog.Warn("peer apply failed", "cause", requestErrorCode(err))
			s.peerResync(workspace, "peer-apply-failed")
		}
	}
}

func (s *server) liveSQLPeerDelivery() bool {
	return s.store != nil && s.store.BoundedMetadataEnabled() && s.store.RealtimeEpochsReady()
}

func sortSequencedEvents(batch []domain.RealtimeEvent) {
	var indices []int
	var sequenced []domain.RealtimeEvent
	for i, event := range batch {
		if event.Seq > 0 {
			indices = append(indices, i)
			sequenced = append(sequenced, event)
		}
	}
	if len(sequenced) < 2 {
		return
	}
	slices.SortStableFunc(sequenced, func(a, b domain.RealtimeEvent) int {
		if a.Seq < b.Seq {
			return -1
		}
		if a.Seq > b.Seq {
			return 1
		}
		return 0
	})
	for i, idx := range indices {
		batch[idx] = sequenced[i]
	}
}

func (s *server) applyLegacyRemoteEvents(workspace string) {
	lifetime := s.workerContext()
	for lifetime.Err() == nil {
		batch := s.remoteEvents.take(workspace)
		if len(batch) == 0 {
			return
		}
		if s.liveSQLPeerDelivery() {
			// Live SSE streams read each event and viewer access from SQL
			// snapshots, independent of the installed workspace image. Publish
			// immediately without waiting, then coalesce the background reload
			// so routes still reading the installed copy and the workspace
			// catalog stay current without blocking or dropping events.
			s.realtime.mu.Lock()
			s.realtime.sqlSnapshotDelivery = true
			s.realtime.mu.Unlock()
			sortSequencedEvents(batch)
			all, one := false, false
			for _, event := range batch {
				s.realtime.publish(workspace, event)
				s.queueSocketAccessCheck(workspace, event)
				switch {
				case slices.Contains([]string{"workspace.created", "workspace.updated", "workspace.deleted"}, event.Type):
					all = true
				case !remoteEventKeepsState(event.Type):
					one = true
				}
			}
			if all || one {
				s.remoteEvents.queueReload(workspace, all, one, batch, s.schedulePeerReload)
			}
			continue
		}
		all, one := false, false
		for _, event := range batch {
			switch {
			case slices.Contains([]string{"workspace.created", "workspace.updated", "workspace.deleted"}, event.Type):
				all = true
			case !remoteEventKeepsState(event.Type):
				one = true
			}
		}
		// The reload runs in the background, so it gets the reload budget, not a
		// request's: a large workspace can take longer than 5s to decode under
		// load, and a failed reload makes every client here resync (refetch
		// the bootstrap) at once, which adds the load that slowed it down. A
		// closed store (shutdown) ends it.
		ctx, cancel := context.WithTimeout(lifetime, workspaceReloadTimeout)
		var err error
		// Read before reloading: the reload includes every change it counts.
		version, versionErr := int64(0), error(nil)
		if all || one {
			version, versionErr = s.sharedWorkspaceVersion(ctx, workspace)
		}
		if one && !all && versionErr == nil && version > 0 && s.workspaceVersions.current(workspace) >= version && s.store.HasWorkspace(workspace) {
			// A request already reloaded past these changes (ensureCurrentWorkspace).
			one = false
		}
		if all {
			err = s.store.ReloadAllWorkspaces(ctx)
		} else if one {
			if s.store.BoundedMetadataEnabled() && versionErr == nil && version > 0 {
				if !s.installedLegacyProjectBatch(ctx, workspace, batch) {
					err = s.reloadWorkspaceTarget(ctx, workspace, version, false)
				}
			} else {
				err = s.store.ReloadWorkspace(ctx, workspace)
			}
		}
		cancel()
		if lifetime.Err() != nil {
			return
		}
		if err == nil && versionErr == nil && version > 0 {
			s.workspaceVersions.record(workspace, version)
		}
		if err != nil {
			// Publishing would let subscribers here fetch the stale copy as if
			// it had the change; the next applied batch reloads it, and the
			// resync makes them refetch then.
			slog.Warn("Redis reload failed", "events", len(batch), "cause", requestErrorCode(err))
			diagnoseRealtimeResync("legacy-reload-failed")
			s.realtime.publish(workspace, domain.RealtimeEvent{ID: idgen.New("resync_"), Type: "workspace.resync_required", CreatedAt: time.Now().UTC()})
			continue
		}
		var positions [64]int
		order := s.initialProjectOrder(lifetime, workspace, batch, positions[:])
		if lifetime.Err() != nil {
			return
		}
		if order != nil && s.realtime.startProjectBatch(workspace, batch[order[0]]) {
			s.queueSocketAccessCheck(workspace, batch[order[0]])
			for _, i := range order[1:] {
				s.realtime.publish(workspace, batch[i])
				s.queueSocketAccessCheck(workspace, batch[i])
			}
			continue
		}
		coalesce := len(batch) > 1 && !all && s.store != nil && s.store.BoundedMetadataEnabled()
		for len(batch) != 0 {
			n := 0
			if coalesce {
				n = s.realtime.publishLateRun(workspace, batch)
			}
			if n == 0 {
				s.realtime.publish(workspace, batch[0])
				n = 1
			}
			// Socket checks still need each original record and scope.
			for i, event := range batch[:n] {
				if i > 0 {
					diagnoseRealtimeResync("late-coalesced")
				}
				s.queueSocketAccessCheck(workspace, event)
			}
			batch = batch[n:]
		}
	}
}

// publishLateRun handles only consecutive updates from one completed
// reload. Each would emit an unsequenced resync without changing order.last.
// Decide and publish under the same lock so no subscription or live event
// can fall between those equivalent markers. Never reuse a prior marker.
func (h *realtimeHub) publishLateRun(workspace string, batch []domain.RealtimeEvent) int {
	if len(batch) < 2 || !lateUpdate(batch[0]) || !lateUpdate(batch[1]) {
		return 0
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	order := h.order[workspace]
	if !h.ordered || order == nil || order.peerReplay {
		return 0
	}
	n := 0
	var minSeq int64
	for _, event := range batch[:min(len(batch), remoteEventQueueMaxEvents)] {
		if event.Seq > order.last || !lateUpdate(event) {
			break
		}
		if minSeq == 0 || event.Seq < minSeq {
			minSeq = event.Seq
		}
		n++
	}
	if n < 2 {
		return 0
	}
	if minSeq > 0 {
		order.recordLate(minSeq, order.last)
	}
	h.publishInOrderLocked(workspace, batch[0])
	return n
}

func lateUpdate(event domain.RealtimeEvent) bool {
	switch event.Type {
	case "project.updated", "issue.updated", "document.updated", "team_member.updated":
		return event.ID != "" && event.Seq > 0
	}
	return false
}

// A local install may have beaten the Redis notification. Probe SQL only
// after sampling the version we will acknowledge, never before. Require
// every event in this batch to be covered by the same durable snapshot.
// The caller still delivers the original envelopes and checks socket access.
func (s *server) installedLegacyProjectBatch(ctx context.Context, workspace string, batch []domain.RealtimeEvent) bool {
	var last int64
	for _, event := range batch {
		if event.Type != "project.updated" || event.Seq <= 0 || event.ID == "" {
			return false
		}
		last = max(last, event.Seq)
	}
	if last == 0 || !s.store.HasWorkspace(workspace) {
		return false
	}
	return s.store.InstalledProjectEventsCover(ctx, workspace, last)
}

// remoteEventKeepsState reports peer events that change nothing this instance
// holds in memory, so they need no reload: loop run signals and presence (the
// roster lives in Redis and travels in the payload).
func remoteEventKeepsState(eventType string) bool {
	return strings.HasPrefix(eventType, "loop_run.") || eventType == "presence.updated"
}

// realtimeNodeTag is the short instance tag on stream ids (realtimeHub.node).
func realtimeNodeTag(instanceID string) string {
	if len(instanceID) > 12 {
		return instanceID[:12]
	}
	return instanceID
}

// The first sequence received sets the hub's starting cursor. Concurrent
// Redis publishes may finish in reverse commit order, even for one batch.
// Validate before changing that starting point. An established stream
// already has its own gap handling and never needs the extra query.
func (s *server) initialProjectOrder(ctx context.Context, workspace string, batch []domain.RealtimeEvent, positions []int) []int {
	order := projectBatchOrder(batch, positions)
	if order == nil || !s.realtime.awaitingFirstSequence(workspace) {
		return nil
	}
	probe, cancel := context.WithTimeout(ctx, realtimeReorderWait)
	defer cancel()
	if !s.store.ProjectEventOrderMatches(probe, workspace, batch, order) {
		return nil
	}
	return order
}

func (h *realtimeHub) awaitingFirstSequence(workspace string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.ordered && h.order[workspace] == nil
}

// Claim the initial cursor and enqueue its first event in one critical
// section. A local publish during the SQL check keeps its original cursor.
func (h *realtimeHub) startProjectBatch(workspace string, first domain.RealtimeEvent) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.ordered || h.order[workspace] != nil {
		return false
	}
	h.publishInOrderLocked(workspace, first)
	return true
}

// Each distinct positive sequence must occupy a different slot of the
// contiguous interval. Do not reorder mixed or incomplete batches.
func projectBatchOrder(batch []domain.RealtimeEvent, positions []int) []int {
	if len(batch) < 2 || len(batch) > len(positions) || len(batch) > 64 {
		return nil
	}
	first, sorted := batch[0].Seq, true
	for i, event := range batch {
		if event.Type != "project.updated" || event.ID == "" || event.Seq <= 0 {
			return nil
		}
		first = min(first, event.Seq)
		if i > 0 && batch[i-1].Seq > event.Seq {
			sorted = false
		}
	}
	if sorted {
		return nil
	}
	var seen uint64
	for i, event := range batch {
		offset := event.Seq - first
		if offset >= int64(len(batch)) || seen&(1<<offset) != 0 {
			return nil
		}
		seen |= 1 << offset
		positions[offset] = i
	}
	return positions[:len(batch)]
}
