package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

type syncV2StreamKey struct{}
type syncV2SidechannelKey struct{}
type syncV2Stream struct {
	subscriber  *realtimeSubscriber
	workspaceID string
	cursor      int64
	resetSent   bool
}

// Journal replay finishes before the live signals, so all resets in a
// batch refer to the same final cursor.
func writeSummaryFrame(r *http.Request, reset bool, write func() bool) bool {
	if reset {
		if stream, _ := r.Context().Value(syncV2StreamKey{}).(*syncV2Stream); stream != nil {
			if !stream.resetSent {
				stream.resetSent = write()
			}
			return stream.resetSent
		}
	}
	return write()
}

func syncResourceEvent(kind string) bool {
	if strings.HasPrefix(kind, "document.draft_") && kind != "document.draft_published" {
		return false
	}
	return syncCollection(kind) != "*"
}

func syncTransactionFrame(ctx context.Context, budget *realtimeBudget, tx syncV2Transaction, epoch string) (_ EventFrame, err error) {
	encoding := &realtimeJSONEncoding{ctx: ctx, budget: budget}
	defer func() {
		if err != nil {
			encoding.close()
		}
	}()
	encode := func() (json.RawMessage, error) {
		payload, err := encoding.marshal(struct {
			Schema      int               `json:"schema"`
			AuthzEpoch  string            `json:"authzEpoch"`
			Transaction syncV2Transaction `json:"transaction"`
		}{2, epoch, tx})
		if err != nil {
			return nil, err
		}
		return encoding.marshal(domain.RealtimeEvent{ID: tx.TxID, Type: "sync.delta", Payload: payload})
	}
	size, err := tx.jsonBytes()
	if err != nil {
		return EventFrame{}, err
	}
	var raw json.RawMessage
	if size <= syncV2FrameBytes {
		raw, err = encode()
		if err != nil && !errors.Is(err, store.ErrEventSourceBudget) {
			return EventFrame{}, err
		}
	}
	if raw == nil || len(raw)+len(tx.Seq)+128 > syncV2FrameBytes {
		raw = nil
		encoding.close()
		change := store.CommittedChange{TxID: tx.TxID, Seq: tx.Seq, Invalidations: tx.Invalidations}
		for _, item := range tx.Upserts {
			change.Records = append(change.Records, store.RecordDelta{Key: store.RecordKey{Kind: item.Key.Kind}})
		}
		for _, item := range tx.Removals {
			change.Records = append(change.Records, store.RecordDelta{Key: store.RecordKey{Kind: item.Key.Kind}})
		}
		tx = invalidateCommittedChange(change)
		raw, err = encode()
		if err != nil {
			return EventFrame{}, err
		}
	}
	if len(raw)+len(tx.Seq)+128 > syncV2FrameBytes {
		return EventFrame{}, store.ErrEventSourceBudget
	}
	return EventFrame{encoded: raw, id: tx.Seq, kind: "sync.delta", visible: true, durableCursor: true, release: encoding.close}, nil
}

func (s *server) writeSyncJournalPage(w http.ResponseWriter, r *http.Request, journal committedChangeReader, cursor int64, last bool) (int64, bool, bool) {
	release, err := acquireRealtimeWork(r.Context(), s.realtime.budget, 1<<20)
	if err != nil {
		return cursor, false, false
	}
	defer release()
	pageRequest := r
	var access store.EventAccess
	var read *store.IssueReadSnapshot
	if session, _ := r.Context().Value(realtimeSessionKey{}).(*realtimeSession); session != nil {
		// The installed project or initiative may still predate this page.
		// Read the journal and its summaries together, as for sync/changes.
		key := workspaceKey(r)
		if err = s.store.PrepareSyncChangesRead(r.Context(), key); err == nil {
			read, err = s.store.BeginIssueReadSnapshot(r.Context(), key, &store.WriteCollections{})
		}
		if err == nil {
			defer read.Close()
			var ctx context.Context
			ctx, access, err = s.store.ResolveSyncChangesAccess(read.Context(), key, authUser(r).ID, nil)
			pageRequest = r.WithContext(context.WithValue(ctx, issueReadSnapshotKey{}, &issueReadAttempt{IssueReadSnapshot: read}))
		}
	} else {
		access, err = s.resolveSyncAccess(r)
	}
	encoding := s.syncPageEncoding(r.Context())
	defer encoding.close()
	var page syncV2ChangesResponse
	if err == nil {
		if state, ok := r.Context().Value(syncV2StreamKey{}).(*syncV2Stream); ok && state.workspaceID != access.WorkspaceID {
			return cursor, false, false
		}
		page, err = s.collectSyncChanges(pageRequest, access, journal, strconv.FormatInt(cursor, 10), maxReplayPageSize, &encoding)
	}
	if read != nil {
		// Release the connection before any write, including a retry.
		_, endErr := read.End()
		err = errors.Join(err, endErr)
		if err == nil && (len(page.Transactions) == 0 || page.ResyncRequired || last && page.HasMore) {
			err = access.Validate(r.Context())
		}
	}
	if err != nil {
		writeRealtimeRetry(w, err)
		return cursor, false, false
	}
	// A reset starts a new stream position, even if the journal was
	// restored to an earlier head. Only ordinary pages must advance.
	if page.ResyncRequired || last && page.HasMore {
		head, err := strconv.ParseInt(page.Head, 10, 64)
		if err != nil || head < 0 || r.Context().Err() != nil || s.freshStreamCredentialError(r.Context()) != nil {
			return cursor, false, false
		}
		return head, false, writeSummaryFrame(r, true, func() bool { return s.writeReplayResync(w, head, true) })
	}
	next, err := strconv.ParseInt(page.Next, 10, 64)
	if err != nil || next < cursor || page.HasMore && next == cursor {
		return cursor, false, false
	}
	for _, tx := range page.Transactions {
		frame, err := syncTransactionFrame(r.Context(), s.realtime.budget, tx, page.AuthzEpoch)
		if err != nil {
			return cursor, false, false
		}
		frame.validate = access.Validate
		if !s.streamWritable(w, r) {
			frame.Close()
			return cursor, false, false
		}
		ok := frame.WriteSSE(w, s.realtime.node) && flushRealtime(w)
		frame.Close()
		if !ok {
			return cursor, false, false
		}
	}
	return next, page.HasMore, true
}

func (s *server) replaySyncJournal(w http.ResponseWriter, r *http.Request, journal committedChangeReader, cursor int64) (int64, bool) {
	for i := range maxReplayPages {
		next, more, ok := s.writeSyncJournalPage(w, r, journal, cursor, i == maxReplayPages-1)
		cursor = next
		if !ok || !more {
			return cursor, ok
		}
	}
	return cursor, false // The last page always finishes or resets.
}

func (s *server) writeSyncV2Batch(w http.ResponseWriter, r *http.Request, state *syncV2Stream, batch []domain.RealtimeEvent) (delivered bool) {
	journal, ok := s.syncV2Journal()
	if !ok {
		return false
	}
	state.resetSent = false
	hasChanges, signals := false, false
	sidechannelRequest := r.WithContext(context.WithValue(r.Context(), syncV2SidechannelKey{}, true))
	for _, event := range batch {
		if syncResourceEvent(event.Type) {
			hasChanges = true
		}
		signals = signals || event.Seq == 0 || !syncResourceEvent(event.Type)
	}
	if signals && r.Context().Value(realtimeSessionKey{}) != nil {
		// A reconnect cannot replay signals lost during replay or projection.
		defer func() {
			if !delivered && !state.resetSent && r.Context().Err() == nil && s.freshStreamCredentialError(r.Context()) == nil {
				s.writeReplayResync(w, state.cursor, true)
			}
		}()
	}
	if hasChanges {
		next, ok := s.replaySyncJournal(w, r, journal, state.cursor)
		if !ok {
			return false
		}
		state.cursor = next
	}
	for _, event := range batch {
		if event.Seq > 0 && syncResourceEvent(event.Type) {
			continue
		}
		event.Seq = 0
		if !s.writeProjectedRealtime(w, sidechannelRequest, event) {
			return false
		}
	}
	return flushRealtime(w)
}

func (s *realtimeSubscriber) setSyncV2QueueLimit() {
	s.mu.Lock()
	s.maxBytes = 32 << 10
	s.syncV2 = true
	overflow := s.retained > s.maxBytes
	s.mu.Unlock()
	if overflow {
		s.collapse(domain.RealtimeEvent{ID: idgen.New("resync_"), Type: "workspace.resync_required", CreatedAt: time.Now().UTC()})
	}
}

func (s *server) attachSyncStream(r *http.Request, workspaceID string, cursor int64) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), syncV2StreamKey{}, &syncV2Stream{workspaceID: workspaceID, cursor: cursor}))
}
