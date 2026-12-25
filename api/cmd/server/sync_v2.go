package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

const (
	syncV2FrameBytes = 16 << 10
	syncV2DeltaBytes = 256 << 10
)

func (s *server) syncV2RealtimeEnabled() bool {
	return s.store.RealtimeEpochsReady()
}

type committedChangeReader interface {
	ReadCommittedChanges(ctx context.Context, workspaceID, after string, limit, maxBytes int) (store.CommittedPage, error)
}

func (s *server) syncV2Journal() (committedChangeReader, bool) {
	journal, ok := any(s.store).(committedChangeReader)
	return journal, ok && s.store.RecordJournalReady()
}

func (s *server) negotiatedSummaryRequest(r *http.Request) bool {
	_, ready := s.syncV2Journal()
	return ready && (r.Header.Get("X-Flow-Sync") == "summary" || r.URL.Query().Get("sync") == "2")
}

type syncV2Key struct {
	Kind string `json:"kind"`
	ID   string `json:"id"`
}

type syncV2Upsert struct {
	Key         syncV2Key       `json:"key"`
	Version     string          `json:"version"`
	Data        json.RawMessage `json:"data"`
	Projection  string          `json:"projection"`
	DetailStale bool            `json:"detailStale"`
}

type syncV2Removal struct {
	Key     syncV2Key `json:"key"`
	Version string    `json:"version"`
}

type syncV2Transaction struct {
	TxID          string          `json:"txId"`
	Seq           string          `json:"seq"`
	Upserts       []syncV2Upsert  `json:"upserts"`
	Removals      []syncV2Removal `json:"removals"`
	Invalidations []string        `json:"invalidations"`
}

type syncV2ChangesResponse struct {
	Next           string              `json:"next"`
	Head           string              `json:"head"`
	AuthzEpoch     string              `json:"authzEpoch"`
	Transactions   []syncV2Transaction `json:"transactions"`
	HasMore        bool                `json:"hasMore"`
	ResyncRequired bool                `json:"resyncRequired"`
}

func emptySyncTransaction(id, seq string) syncV2Transaction {
	return syncV2Transaction{TxID: id, Seq: seq, Upserts: []syncV2Upsert{}, Removals: []syncV2Removal{}, Invalidations: []string{}}
}

func syncCollection(eventType string) string {
	switch {
	case strings.HasPrefix(eventType, "issue."), strings.HasPrefix(eventType, "comment."), strings.HasPrefix(eventType, "attachment."):
		return "issues"
	case strings.HasPrefix(eventType, "document."):
		return "documents"
	case strings.HasPrefix(eventType, "project."), strings.HasPrefix(eventType, "project_update."):
		return "projects"
	case strings.HasPrefix(eventType, "initiative."), strings.HasPrefix(eventType, "initiative_update."):
		return "initiatives"
	}
	return "*"
}

// Summaries are explicit partial records. Body/history/comment/ACL fields are
// absent, so they can never clear a loaded detail when applied by a v2 client.
func syncRecordSummary(kind string, raw json.RawMessage, encode func(any) ([]byte, error)) (json.RawMessage, string, string, error) {
	var record map[string]json.RawMessage
	if err := json.Unmarshal(raw, &record); err != nil {
		return nil, "", "", err
	}
	var id string
	if json.Unmarshal(record["id"], &id) != nil || id == "" {
		return nil, "", "", errors.New("summary has no record identity")
	}
	fields := strings.Fields("id name title slugId previousSlugIds identifier number icon color priority priorityLabel sortOrder estimate dueDate createdAt updatedAt archivedAt team teamIds state status assignee delegate creator lead owner project projectIds issueId leadTeamId contributingTeamIds parentId parentInitiativeIds dependencyIds hasContent health progress startDate targetDate contentVersion")
	summary := map[string]json.RawMessage{}
	for _, field := range fields {
		if value, ok := record[field]; ok {
			summary[field] = value
		}
	}
	version := ""
	if value := record["version"]; len(value) > 0 {
		if json.Unmarshal(value, &version) != nil {
			var number json.Number
			if json.Unmarshal(value, &number) == nil {
				version = number.String()
			}
		}
		if version != "" {
			encoded, err := encode(version)
			if err != nil {
				return nil, "", "", err
			}
			summary["version"] = encoded
		}
	}
	if kind == "issues" {
		summary["isSummary"] = json.RawMessage("true")
	}
	if value := record["contentVersion"]; len(value) > 0 {
		var number json.Number
		if json.Unmarshal(value, &number) == nil {
			encoded, err := encode(number.String())
			if err != nil {
				return nil, "", "", err
			}
			summary["contentVersion"] = encoded
		}
	}
	encoded, err := encode(summary)
	return encoded, id, version, err
}

func summarizeEventFrame(ctx context.Context, budget *realtimeBudget, frame EventFrame, epoch string) (_ EventFrame, err error) {
	if !frame.visible {
		return frame, nil
	}
	event, err := frame.Event()
	if err != nil {
		return EventFrame{}, err
	}
	encoding := &realtimeJSONEncoding{ctx: ctx, budget: budget}
	defer func() {
		if err != nil {
			encoding.close()
		}
	}()
	kind := syncCollection(event.Type)
	tx := emptySyncTransaction(event.ID, frameSequence(event))
	var payload struct {
		Entity       json.RawMessage   `json:"entity"`
		Issues       []json.RawMessage `json:"issues"`
		IssueIDs     []string          `json:"issueIds"`
		Removed      []string          `json:"removedIssueIds"`
		Deleted      bool              `json:"deleted"`
		ScopeChanged bool              `json:"scopeChanged"`
	}
	_ = json.Unmarshal(event.Payload, &payload)
	entities := payload.Issues
	if len(payload.Entity) > 0 {
		entities = append(entities, payload.Entity)
	}
	invalidated := false
	invalidate := func() {
		tx.Upserts, tx.Removals, tx.Invalidations = []syncV2Upsert{}, []syncV2Removal{}, []string{kind}
		encoding.close()
		invalidated = true
	}
	for _, raw := range entities {
		data, id, version, err := syncRecordSummary(kind, raw, encoding.marshal)
		if errors.Is(err, store.ErrEventSourceBudget) {
			invalidate()
			break
		}
		if err != nil {
			return EventFrame{}, err
		}
		if version == "" {
			version = tx.Seq
		}
		tx.Upserts = append(tx.Upserts, syncV2Upsert{Key: syncV2Key{kind, id}, Version: version, Data: data, Projection: "summary", DetailStale: true})
	}
	if !invalidated {
		removed := payload.Removed
		if payload.Deleted {
			removed = append(slices.Clone(removed), payload.IssueIDs...)
		}
		for _, id := range removed {
			tx.Removals = append(tx.Removals, syncV2Removal{Key: syncV2Key{kind, id}, Version: tx.Seq})
		}
		if payload.ScopeChanged || len(tx.Upserts) == 0 && len(tx.Removals) == 0 {
			tx.Invalidations = []string{kind}
		}
	}
	encode := func() (json.RawMessage, error) {
		payload, err := encoding.marshal(struct {
			Schema      int               `json:"schema"`
			AuthzEpoch  string            `json:"authzEpoch"`
			Transaction syncV2Transaction `json:"transaction"`
		}{2, epoch, tx})
		if err != nil {
			return nil, err
		}
		// v2 sequences are strings in the negotiated payload, including values
		// larger than JavaScript's integer precision.
		return encoding.marshal(domain.RealtimeEvent{ID: event.ID, Type: "sync.delta", Payload: payload, CreatedAt: event.CreatedAt})
	}
	raw, err := encode()
	if !invalidated && (errors.Is(err, store.ErrEventSourceBudget) || err == nil && len(raw)+len(event.ID)+128 > syncV2FrameBytes) {
		raw = nil
		invalidate()
		raw, err = encode()
	}
	if err != nil {
		return EventFrame{}, err
	}
	if len(raw)+len(event.ID)+128 > syncV2FrameBytes {
		return EventFrame{}, store.ErrEventSourceBudget
	}
	return EventFrame{encoded: raw, id: event.ID, kind: event.Type, visible: true, release: encoding.close}, nil
}

// syncChanges is registered by the HTTP route owner. A mixed deployment with
// no complete journal returns 404, allowing clients to use legacy changes.
func (s *server) syncChanges(w http.ResponseWriter, r *http.Request) {
	if s.resourceReadsScaleChanges(w, r) {
		return
	}
	journal, ok := s.syncV2Journal()
	if !ok {
		http.NotFound(w, r)
		return
	}
	s.syncChangesWithJournal(w, r, journal)
}

func (s *server) syncChangesWithJournal(w http.ResponseWriter, r *http.Request, journal committedChangeReader) {
	after := r.URL.Query().Get("after")
	if _, err := strconv.ParseUint(after, 10, 64); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid change cursor")
		return
	}
	limit := defaultChangesLimit
	if value, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && value > 0 {
		limit = min(value, maxChangesLimit)
	}
	encoding := s.syncPageEncoding(r.Context())
	defer encoding.close()
	if pinnedSyncChanges(r.Context()) {
		var key *domain.APIKey
		if credential, ok := r.Context().Value(apiKeyContextKey{}).(domain.APIKey); ok {
			key = &credential
		}
		ctx, access, err := s.store.ResolveSyncChangesAccess(r.Context(), workspaceKey(r), authUser(r).ID, key)
		if errors.Is(err, store.ErrEventSourceBudget) {
			writeSyncChangesUnavailable(w, r, err)
			return
		}
		if err != nil {
			issueRecordsErrorFor(w, r, err)
			return
		}
		r.Context().Value(issueReadSnapshotKey{}).(*issueReadAttempt).moved = func(live context.Context) bool {
			r := r.WithContext(live)
			result, ok := s.syncChangesResyncAfterPolicyRace(r, access, journal, after, store.ErrResourceAccessChanged)
			if ok {
				s.writeSyncChangesPage(w, r, result, &encoding)
			}
			return ok
		}
		// Repeating a projection inside the same transaction cannot repair
		// it. A policy change at delivery reauthorizes the entire request.
		result, err := s.collectSyncChanges(r.WithContext(ctx), access, journal, after, limit, &encoding)
		if err != nil {
			writeSyncChangesUnavailable(w, r, err)
			return
		}
		s.writeSyncChangesPage(w, r, result, &encoding)
		return
	}
	var result syncV2ChangesResponse
	for attempt := 1; ; attempt++ {
		access, err := s.resolveSyncAccess(r)
		if errors.Is(err, store.ErrEventAccessStale) || errors.Is(err, store.ErrEventSourceBudget) {
			// resolveSyncAccess already re-resolved against current authority;
			// a stale source or policy budget refusal is not an internal 500 or auth denial.
			writeSyncChangesUnavailable(w, r, err)
			return
		}
		if err != nil {
			issueRecordsErrorFor(w, r, err)
			return
		}
		pageLimit := limit
		if attempt == syncChangesAttempts {
			// After two source races, narrow the projection window. The journal
			// keeps the next cursor and hasMore tied to the complete transaction.
			pageLimit = 1
		}
		result, err = s.collectSyncChanges(r, access, journal, after, pageLimit, &encoding)
		if err == nil {
			break
		}
		result = syncV2ChangesResponse{}
		encoding.close()
		if attempt == syncChangesAttempts {
			var ok bool
			result, ok = s.syncChangesResyncAfterRace(r, access, journal, after, err)
			if ok {
				break
			}
		}
		if attempt == syncChangesAttempts || !s.syncChangesRaced(r, access, err) {
			var ok bool
			result, ok = s.syncChangesResyncAfterPolicyRace(r, access, journal, after, err)
			if ok {
				break
			}
			if attempt < syncChangesAttempts && syncChangesRetryableRace(err) {
				// A policy write can retire the source and its epoch in the
				// same transaction. Resolve fresh access before treating a
				// transient stale projection as unavailable.
				continue
			}
			if attempt > 1 {
				slog.WarnContext(r.Context(), "sync changes projected again", "request_id", requestIDFrom(r.Context()), "attempts", attempt)
			}
			s.logSyncChangesFailureClass(r, access, err)
			writeSyncChangesUnavailable(w, r, err)
			return
		}
	}
	s.writeSyncChangesPage(w, r, result, &encoding)
}

func pinnedSyncChanges(ctx context.Context) bool {
	_, pinned := ctx.Value(issueReadSnapshotKey{}).(*issueReadAttempt)
	return pinned
}

func (s *server) writeSyncChangesPage(w http.ResponseWriter, r *http.Request, result syncV2ChangesResponse, encoding *realtimeJSONEncoding) {
	raw, release, err := s.marshalSyncJSON(r.Context(), result)
	closePage := func() {
		encoding.close()
		if release != nil {
			release()
			release = nil
		}
		raw = nil
	}
	defer closePage()
	if err != nil || len(raw) > syncV2DeltaBytes {
		writeError(w, http.StatusServiceUnavailable, "Changes are temporarily unavailable")
		return
	}
	if pinnedSyncChanges(r.Context()) && !s.validateIssueRead(w, r, closePage) {
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Flow-Sync", "delta")
	_, _ = w.Write(raw)
}

// syncChangesResyncAfterRace converts a verified source race on the final
// attempt into an empty reset page. No projected transaction is returned after
// its source proof has been lost; the client will rebuild from the current
// journal head instead.
func (s *server) syncChangesResyncAfterRace(r *http.Request, access store.EventAccess, journal committedChangeReader, after string, err error) (syncV2ChangesResponse, bool) {
	if !s.syncChangesResetAllowed(r, access, err) {
		return syncV2ChangesResponse{}, false
	}
	return s.syncChangesResetPage(r.Context(), access, journal, after, true)
}

func (s *server) syncChangesResyncAfterPolicyRace(r *http.Request, access store.EventAccess, journal committedChangeReader, after string, err error) (syncV2ChangesResponse, bool) {
	if !syncChangesPolicyRace(err) {
		return syncV2ChangesResponse{}, false
	}
	ctx, err := s.store.LiveEventContext(r.Context())
	if err != nil {
		return syncV2ChangesResponse{}, false
	}
	current, err := s.store.RefreshEventResetAccess(ctx, access)
	if err != nil {
		return syncV2ChangesResponse{}, false
	}
	return s.syncChangesResetPage(ctx, current, journal, after, false)
}

func syncChangesRetryableRace(err error) bool {
	return errors.Is(err, errRealtimeProjectionStale) ||
		errors.Is(err, store.ErrResourceAccessChanged)
}

func syncChangesPolicyRace(err error) bool {
	return errors.Is(err, store.ErrAuthForbidden) ||
		errors.Is(err, errRealtimeProjectionStale) ||
		errors.Is(err, store.ErrResourceAccessChanged)
}

func (s *server) syncChangesResetPage(ctx context.Context, access store.EventAccess, journal committedChangeReader, after string, allowCredentialChurn bool) (syncV2ChangesResponse, bool) {
	page, readErr := journal.ReadCommittedChanges(ctx, access.WorkspaceID, after, 1, syncV2DeltaBytes)
	// A concurrent writer can leave a short journal coverage gap even after
	// the head and authorization epoch are committed. The reset discards the
	// projected page and asks the client to rebuild from that authenticated
	// head, so a coverage error is safe to absorb; other read failures are not.
	if page.Head == "" || page.AuthzEpoch == "" || access.CheckCredential() != nil ||
		readErr != nil && !errors.Is(readErr, store.ErrRecordJournalCoverage) {
		return syncV2ChangesResponse{}, false
	}
	if page.AuthzEpoch != access.AuthzEpoch && (!allowCredentialChurn || s.store.SessionAccessEpoch(ctx, access.AccessContext) != page.AuthzEpoch) {
		return syncV2ChangesResponse{}, false
	}
	return syncV2ChangesResponse{
		Next:           after,
		Head:           page.Head,
		AuthzEpoch:     page.AuthzEpoch,
		Transactions:   []syncV2Transaction{},
		HasMore:        false,
		ResyncRequired: true,
	}, true
}

func (s *server) syncChangesResetAllowed(r *http.Request, access store.EventAccess, err error) bool {
	if s.syncChangesRaced(r, access, err) {
		return true
	}
	// A source-cache flight can report a live stale sentinel after its
	// authority has already settled back to the request's version. The
	// projection proof is still lost, but an empty reset is safe when the
	// caller's credential and authorization epoch remain current.
	if !errors.Is(err, errLiveEventSourceStale) || r.Context().Err() != nil || access.CheckCredential() != nil {
		return false
	}
	ctx, liveErr := s.store.LiveEventContext(r.Context())
	if liveErr != nil {
		return false
	}
	authority, liveErr := s.readSyncAuthority(ctx, workspaceKey(r))
	return liveErr == nil && s.syncChangesEpochCurrent(ctx, access, authority.epoch)
}

// syncChangesAttempts bounds how often one changes read is projected again
// after the workspace moved under it.
const syncChangesAttempts = 3

// syncChangesRaced reports that a page failed only because the workspace's
// source version moved while it was projected (any issue or metadata write):
// the principal's authorization is unchanged. The page is then projected
// again from fresh access, which is what the client's retry would read.
func (s *server) syncChangesRaced(r *http.Request, access store.EventAccess, err error) bool {
	if !errors.Is(err, errRealtimeProjectionStale) && !errors.Is(err, store.ErrResourceAccessChanged) || r.Context().Err() != nil || access.CheckCredential() != nil {
		return false
	}
	ctx, err := s.store.LiveEventContext(r.Context())
	if err != nil {
		return false
	}
	// Sync retries need the authority after this request's projection. The
	// realtime delivery cohort intentionally shares a short authority read,
	// which can otherwise return the pre-race value and suppress a safe retry.
	authority, err := s.readSyncAuthority(ctx, workspaceKey(r))
	return err == nil && authority.version != access.SourceVersion() && s.syncChangesEpochCurrent(ctx, access, authority.epoch)
}

// syncChangesProjectionError distinguishes a source moving underneath a
// projection from a real credential denial. Projection code historically
// returned bare ErrAuthForbidden for both cases; only attach the stale
// sentinel when a fresh authority read proves that the source moved while the
// caller's authorization epoch and credential remain valid.
func (s *server) syncChangesProjectionError(r *http.Request, access store.EventAccess, err error) error {
	if err == nil || pinnedSyncChanges(r.Context()) || !errors.Is(err, store.ErrAuthForbidden) || errors.Is(err, errRealtimeProjectionStale) ||
		r.Context().Err() != nil || access.CheckCredential() != nil {
		return err
	}
	ctx, liveErr := s.store.LiveEventContext(r.Context())
	if liveErr != nil {
		return err
	}
	authority, liveErr := s.readSyncAuthority(ctx, workspaceKey(r))
	if liveErr == nil && authority.version != access.SourceVersion() && s.syncChangesEpochCurrent(ctx, access, authority.epoch) {
		return errors.Join(err, errRealtimeProjectionStale)
	}
	return err
}

func (s *server) syncChangesEpochCurrent(ctx context.Context, access store.EventAccess, epoch string) bool {
	return epoch == access.AuthzEpoch || epoch != "" && s.store.SessionAccessEpoch(ctx, access.AccessContext) == epoch
}

func (s *server) readSyncAuthority(ctx context.Context, workspace string) (eventAuthority, error) {
	version, epoch, err := s.store.RealtimeSourceVersionAndEpoch(ctx, workspace)
	return eventAuthority{version: version, epoch: epoch}, err
}

// logSyncChangesFailureClass records the live authority split for a failed
// projection. A stale sentinel can mean either a source-only race or an
// authorization epoch change, so the sentinel alone is not safe reset proof.
func (s *server) logSyncChangesFailureClass(r *http.Request, access store.EventAccess, projectionErr error) {
	if !errors.Is(projectionErr, errRealtimeProjectionStale) && !errors.Is(projectionErr, store.ErrAuthForbidden) {
		return
	}
	ctx, err := s.store.LiveEventContext(r.Context())
	if err != nil {
		return
	}
	authority, err := s.readSyncAuthority(ctx, workspaceKey(r))
	if err != nil {
		slog.WarnContext(r.Context(), "sync changes failure authority unavailable", "request_id", requestIDFrom(r.Context()))
		return
	}
	slog.WarnContext(r.Context(), "sync changes failure classified",
		"request_id", requestIDFrom(r.Context()),
		"source_changed", authority.version != access.SourceVersion(),
		"authz_changed", authority.epoch != access.AuthzEpoch,
	)
}

// writeSyncChangesUnavailable answers a failed changes read: a retryable busy
// error keeps its own Retry-After, every other failure is the same 503 with a
// short one (a sync client re-polls).
func writeSyncChangesUnavailable(w http.ResponseWriter, r *http.Request, err error) {
	retryAfter, busy := retryableBusy(err)
	slog.WarnContext(r.Context(), "sync changes unavailable", "request_id", serverRequestIDFrom(r.Context()),
		"cause", requestErrorCode(err), "denied", errors.Is(err, store.ErrAuthForbidden), "stale", errors.Is(err, errRealtimeProjectionStale), "budget", errors.Is(err, store.ErrEventSourceBudget))
	if busy {
		(&metadataReadGate{}).busy(w, retryAfter)
		return
	}
	w.Header().Set("Retry-After", "2")
	if errors.Is(err, store.ErrEventSourceBudget) {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"error": "Sync policy budget exceeded",
			"code":  "event_source_budget",
		})
		return
	}
	writeError(w, http.StatusServiceUnavailable, "Changes are temporarily unavailable")
}

func (s *server) syncPageEncoding(ctx context.Context) realtimeJSONEncoding {
	encoding := realtimeJSONEncoding{ctx: ctx}
	if s.realtime != nil {
		encoding.budget = s.realtime.budget
	}
	return encoding
}

func (s *server) collectSyncChanges(r *http.Request, access store.EventAccess, journal committedChangeReader, after string, limit int, encoding *realtimeJSONEncoding) (syncV2ChangesResponse, error) {
	if !pinnedSyncChanges(r.Context()) {
		ctx, err := s.store.LiveEventContext(r.Context())
		if err != nil {
			return syncV2ChangesResponse{}, err
		}
		r = r.WithContext(ctx)
	}
	page, err := journal.ReadCommittedChanges(r.Context(), access.WorkspaceID, after, limit, syncV2DeltaBytes)
	if err != nil {
		return syncV2ChangesResponse{}, err
	}
	result := syncV2ChangesResponse{Next: after, Head: page.Head, AuthzEpoch: access.AuthzEpoch, Transactions: []syncV2Transaction{}, ResyncRequired: page.ResyncRequired}
	if requested := r.URL.Query().Get("authzEpoch"); requested != "" && requested != access.AuthzEpoch {
		result.ResyncRequired = true
		return result, nil
	}
	if page.ResyncRequired || page.AuthzEpoch != access.AuthzEpoch {
		result.ResyncRequired = true
		return result, nil
	}
	// The stream cursor stays at the start of this replay until the last
	// page. Check the first journal snapshot before projecting any changes.
	// Each number represents one workspace transaction, visible or hidden.
	if stream, ok := r.Context().Value(syncV2StreamKey{}).(*syncV2Stream); ok && after == strconv.FormatInt(stream.cursor, 10) {
		head, err := strconv.ParseInt(page.Head, 10, 64)
		if err != nil {
			return result, err
		}
		if head-stream.cursor > maxReplayChanges {
			result.Next, result.ResyncRequired = page.Head, true
			return result, nil
		}
	}
	// Query windows read history and the inbox separately. Filter before
	// computing the cache key, record limits and any fallback invalidations.
	switch r.URL.Query().Get("surface") {
	case "projects-page", "initiatives-page":
		page.Transactions = slices.Clone(page.Transactions)
		for i := range page.Transactions {
			change := &page.Transactions[i]
			change.Records = slices.DeleteFunc(slices.Clone(change.Records), func(record store.RecordDelta) bool {
				return localStoreIgnoresIssueKind(record.Key.Kind)
			})
			change.Invalidations = slices.DeleteFunc(slices.Clone(change.Invalidations), localStoreIgnoresIssueKind)
		}
	}
	project := func(ctx context.Context) (syncV2ChangesResponse, error) {
		return s.projectSyncPage(r.WithContext(ctx), access, page, result, encoding)
	}
	if journal == s.store && s.coordinator.SharedCacheSyncPageEnabled() && !s.authDisabled && cacheableSyncPage(page) {
		result, err := s.sharedSyncPage(r.Context(), access, page, after, limit, encoding, project)
		return result, s.syncChangesProjectionError(r, access, err)
	}
	result, err = project(r.Context())
	return result, s.syncChangesProjectionError(r, access, err)
}

func (s *server) validateSyncProjection(ctx context.Context, access store.EventAccess) error {
	if pinnedSyncChanges(ctx) {
		_, err := s.store.SyncChangesPolicy(ctx, access)
		return err
	}
	return s.store.ValidateEventAccess(ctx, access)
}

func (s *server) projectSyncPage(r *http.Request, access store.EventAccess, page store.CommittedPage, result syncV2ChangesResponse, encoding *realtimeJSONEncoding) (syncV2ChangesResponse, error) {
	header := result
	header.Next = page.Next
	headerSize, err := header.jsonBytes()
	if err != nil {
		return result, err
	}
	used := headerSize + 64
	for index, change := range page.Transactions {
		retained := encoding.held
		tx, err := s.projectCommittedChange(r, access, change, encoding)
		if err != nil {
			return result, err
		}
		visible := len(tx.Upserts) > 0 || len(tx.Removals) > 0 || len(tx.Invalidations) > 0
		if visible {
			size, err := tx.jsonBytes()
			if err == nil && size+headerSize+64 > syncV2DeltaBytes {
				tx = invalidateCommittedChange(change)
				size, err = tx.jsonBytes()
			}
			if err != nil {
				return result, err
			}
			if used+size+1 > syncV2DeltaBytes {
				encoding.releaseTo(retained)
				result.HasMore = true
				break
			}
			result.Transactions = append(result.Transactions, tx)
			used += size + 1
			for _, upsert := range tx.Upserts {
				retained += int64(cap(upsert.Data))
			}
		}
		// Keep summaries owned by the page through delivery, and release
		// intermediate encodings and summaries discarded by invalidation.
		encoding.releaseTo(retained)
		result.Next = change.Seq
		if index == len(page.Transactions)-1 {
			result.Next = page.Next
			result.HasMore = page.HasMore
		}
	}
	if len(page.Transactions) == 0 {
		result.Next = page.Next
		result.HasMore = page.HasMore
	}
	if err := s.validateSyncProjection(r.Context(), access); err != nil {
		return result, err
	}
	size, err := result.jsonBytes()
	if err != nil || size > syncV2DeltaBytes {
		return result, store.ErrEventSourceBudget
	}
	return result, nil
}

func invalidateCommittedChange(change store.CommittedChange) syncV2Transaction {
	tx := emptySyncTransaction(change.TxID, change.Seq)
	kinds := map[string]bool{}
	for _, record := range change.Records {
		if len(record.Key.Kind) > 191 || record.Key.Kind == "" {
			kinds["*"] = true
		} else {
			kinds[record.Key.Kind] = true
		}
		if len(kinds) > 32 {
			kinds = map[string]bool{"*": true}
			break
		}
	}
	for _, kind := range change.Invalidations {
		if len(kind) > 191 || kind == "" {
			kinds["*"] = true
		} else {
			kinds[kind] = true
		}
		if len(kinds) > 32 {
			kinds = map[string]bool{"*": true}
			break
		}
	}
	for kind := range kinds {
		tx.Invalidations = append(tx.Invalidations, kind)
	}
	if len(tx.Invalidations) == 0 {
		tx.Invalidations = []string{"*"}
	}
	slices.Sort(tx.Invalidations)
	return tx
}

func (s *server) projectCommittedChange(r *http.Request, access store.EventAccess, change store.CommittedChange, encoding *realtimeJSONEncoding) (syncV2Transaction, error) {
	tx := emptySyncTransaction(change.TxID, change.Seq)
	if len(change.Records) > 50 || len(change.Invalidations) > 32 {
		return invalidateCommittedChange(change), nil
	}
	tx.Invalidations = append(tx.Invalidations, change.Invalidations...)
	seq, err := strconv.ParseInt(change.Seq, 10, 64)
	if err != nil || seq < 0 {
		return tx, store.ErrIssueQuery
	}
	ids := []string{}
	hasDeleted := false
	for _, record := range change.Records {
		if record.Key.ID == "" || len(record.Key.ID) > 191 || record.Version == "" || len(record.Version) > 191 {
			return invalidateCommittedChange(change), nil
		}
		if record.Key.Kind != "issues" {
			if record.Deleted || syncMetadataEvent(record.Key.Kind) == "" {
				// Sync cannot deliver this record, so the client refetches the
				// whole change. Do not read its issues first.
				return invalidateCommittedChange(change), nil
			}
			continue
		}
		if record.Deleted {
			hasDeleted = true
		} else {
			ids = append(ids, record.Key.ID)
		}
	}
	var issueSource *store.RealtimeIssueSource
	entities := map[string]json.RawMessage{}
	if len(ids) > 0 {
		payload, err := encoding.marshal(map[string]any{"issueIds": ids})
		if errors.Is(err, store.ErrEventSourceBudget) {
			return invalidateCommittedChange(change), nil
		}
		if err != nil {
			return tx, err
		}
		event := domain.RealtimeEvent{ID: change.TxID, Seq: seq, Type: "issue.batch_updated", Payload: payload}
		source, closeSource, err := s.syncProjectionSource(r, access, event, ids, store.RecordKey{}, "")
		if closeSource != nil {
			defer closeSource()
		}
		if errors.Is(err, store.ErrEventSourceBudget) {
			return invalidateCommittedChange(change), nil
		}
		if err != nil {
			return tx, err
		}
		issueSource = source.issues
		frame, err := ProjectEvent(r.Context(), source, access)
		if errors.Is(err, store.ErrEventSourceBudget) {
			return invalidateCommittedChange(change), nil
		}
		if err != nil {
			return tx, err
		}
		defer frame.Close()
		projected, err := frame.Event()
		if err != nil {
			return tx, err
		}
		var payloadView struct {
			Issues []json.RawMessage `json:"issues"`
		}
		if err := json.Unmarshal(projected.Payload, &payloadView); err != nil {
			return tx, err
		}
		for _, raw := range payloadView.Issues {
			var identity struct {
				ID string `json:"id"`
			}
			if err := json.Unmarshal(raw, &identity); err != nil {
				return tx, err
			}
			entities[identity.ID] = raw
		}
	}
	deleted := map[string]bool{}
	if hasDeleted {
		source, err := s.committedDeletionSource(r, access, change, seq)
		if errors.Is(err, errEventSourceUnsupported) || errors.Is(err, store.ErrEventSourceBudget) {
			return invalidateCommittedChange(change), nil
		}
		if err != nil {
			return tx, err
		}
		query, err := access.RealtimeQuery()
		if err != nil {
			return tx, err
		}
		for _, id := range visibleDeletedIssueIDs(source.event, query) {
			deleted[id] = true
		}
	}
	for _, record := range change.Records {
		if record.Key.Kind != "issues" {
			if record.Key.Kind == "projects" && issueSource != nil && issueSource.ProjectHidden(access, record.Key.ID) {
				continue
			}
			upsert, visible, err := s.projectCommittedMetadata(r, access, change, record, encoding.marshal)
			if errors.Is(err, store.ErrEventSourceBudget) || errors.Is(err, errEventSourceUnsupported) {
				return invalidateCommittedChange(change), nil
			}
			if err != nil {
				return tx, err
			}
			if visible {
				tx.Upserts = append(tx.Upserts, upsert)
			}
			continue
		}
		if record.Deleted {
			if deleted[record.Key.ID] {
				tx.Removals = append(tx.Removals, syncV2Removal{Key: syncV2Key{record.Key.Kind, record.Key.ID}, Version: record.Version})
			}
			continue
		}
		raw, visible := entities[record.Key.ID]
		if !visible {
			continue
		}
		data, id, version, err := syncRecordSummary("issues", raw, encoding.marshal)
		if errors.Is(err, store.ErrEventSourceBudget) {
			return invalidateCommittedChange(change), nil
		}
		if err != nil {
			return tx, err
		}
		if s.store.RecordJournalReady() {
			if issueSource == nil {
				return invalidateCommittedChange(change), nil
			}
			version = issueSource.RecordVersion(record.Key.ID)
		}
		if version != record.Version {
			return invalidateCommittedChange(change), nil
		}
		tx.Upserts = append(tx.Upserts, syncV2Upsert{Key: syncV2Key{record.Key.Kind, id}, Version: version, Data: data, Projection: "summary", DetailStale: true})
	}
	return tx, nil
}

// syncMetadataEvent names the event prefix of a record kind that sync delivers
// as a summary besides issues, and "" for every other kind.
func syncMetadataEvent(kind string) string {
	switch kind {
	case "projects":
		return "project"
	case "initiatives":
		return "initiative"
	case "documents":
		return "document"
	}
	return ""
}

func (s *server) projectCommittedMetadata(r *http.Request, access store.EventAccess, change store.CommittedChange, record store.RecordDelta, encode func(any) ([]byte, error)) (syncV2Upsert, bool, error) {
	kind := syncMetadataEvent(record.Key.Kind)
	if kind == "" {
		return syncV2Upsert{}, false, errEventSourceUnsupported
	}
	seq, err := strconv.ParseInt(change.Seq, 10, 64)
	if err != nil {
		return syncV2Upsert{}, false, err
	}
	// A change whose record has moved on is invalidated whatever the source
	// holds (the same version check follows the build): check it first and
	// skip the build. A catch-up page over old history then builds no source
	// for the records changed again since.
	current, err := s.store.RealtimeMetadataVersion(r.Context(), workspaceKey(r), record.Key)
	if err != nil {
		return syncV2Upsert{}, false, err
	}
	if current == "" || current != record.Version {
		return syncV2Upsert{}, false, errEventSourceUnsupported
	}
	event := domain.RealtimeEvent{ID: change.TxID + "/" + record.Key.Kind + "/" + record.Key.ID, Seq: seq, Type: kind + ".updated", AggregateID: record.Key.ID, Payload: json.RawMessage(`{}`)}
	var source *EventSource
	if pinnedSyncChanges(r.Context()) {
		var closeSource func()
		source, closeSource, err = s.syncProjectionSource(r, access, event, nil, record.Key, current)
		if closeSource != nil {
			defer closeSource()
		}
	} else {
		source, err = s.committedMetadataSource(r, event, access, record)
	}
	if err != nil {
		return syncV2Upsert{}, false, err
	}
	frame, err := ProjectEvent(r.Context(), source, access)
	if err != nil {
		return syncV2Upsert{}, false, err
	}
	defer frame.Close()
	if !frame.Visible() {
		return syncV2Upsert{}, false, nil
	}
	projected, err := frame.Event()
	if err != nil {
		return syncV2Upsert{}, false, err
	}
	var payload struct {
		Entity json.RawMessage `json:"entity"`
	}
	if err := json.Unmarshal(projected.Payload, &payload); err != nil {
		return syncV2Upsert{}, false, err
	}
	if len(payload.Entity) == 0 {
		return syncV2Upsert{}, false, errEventSourceUnsupported
	}
	data, id, _, err := syncRecordSummary(record.Key.Kind, payload.Entity, encode)
	if err != nil {
		return syncV2Upsert{}, false, err
	}
	return syncV2Upsert{Key: syncV2Key{record.Key.Kind, id}, Version: record.Version, Data: data, Projection: "summary", DetailStale: true}, true, nil
}

func (s *server) committedDeletionSource(r *http.Request, access store.EventAccess, change store.CommittedChange, seq int64) (*EventSource, error) {
	legacy, journaled, err := s.store.RecordJournalEventSeqForType(r.Context(), access.WorkspaceID, change.TxID, "issue.deleted")
	if err != nil {
		return nil, err
	}
	if journaled {
		if legacy == 0 {
			return nil, errEventSourceUnsupported
		}
		seq = legacy
	}
	version := access.SourceVersion()
	key := fmt.Sprintf("p12:deleted:%s:%s:%d:%d:%s", access.WorkspaceID, change.Seq, version.Metadata, version.Issues, access.AuthzEpoch)
	build := func() (*EventSource, error) {
		page, err := s.store.ReadRealtimeReplayPage(r.Context(), store.RealtimeReplayWindow{WorkspaceID: access.WorkspaceID, Head: seq, MaxRecordBytes: syncV2DeltaBytes}, seq-1, syncV2DeltaBytes)
		if err != nil {
			return nil, err
		}
		if page.ResyncRequired || len(page.Records) != 1 || page.Records[0].Seq != seq || page.Records[0].Event.Type != "issue.deleted" {
			return nil, errEventSourceUnsupported
		}
		record := page.Records[0]
		event := domain.RealtimeEvent{ID: record.Event.ID, Seq: seq, Type: record.Event.Type, AggregateID: record.Event.AggregateID, ActorID: record.ActorID, Payload: record.Event.Payload, CreatedAt: record.Event.CreatedAt}
		if pinnedSyncChanges(r.Context()) {
			// The only input to visibleDeletedIssueIDs is this exact event.
			return &EventSource{event: event}, nil
		}
		ctx := context.WithValue(r.Context(), eventSourceBuildKey{}, eventSourceBuildInput{epoch: access.AuthzEpoch})
		return s.BuildEventSource(ctx, workspaceKey(r), event)
	}
	if s.realtime != nil && !pinnedSyncChanges(r.Context()) {
		return s.realtime.rules.sources.load(r.Context(), key, build)
	}
	return build()
}

// The regular stream can use an installed image under a different
// contract. Only share journal sources after checking their record proof.
func (s *server) committedMetadataSource(r *http.Request, event domain.RealtimeEvent, access store.EventAccess, record store.RecordDelta) (*EventSource, error) {
	version := access.SourceVersion()
	epoch := access.AuthzEpoch
	if !s.store.RealtimeEpochsReady() {
		epoch = ""
	}
	identity := &EventSource{event: event, version: version, authzEpoch: epoch}
	key := "journal/" + identity.cacheKey() + "/" + record.Version
	build := func() (*EventSource, error) {
		input := eventSourceBuildInput{epoch: epoch, expected: &version}
		ctx := context.WithValue(r.Context(), eventSourceBuildKey{}, input)
		source, err := s.BuildEventSource(ctx, workspaceKey(r), event)
		if err != nil {
			return nil, err
		}
		if source.recordVersion == "" || source.recordVersion != record.Version || source.documentMissing {
			return nil, errEventSourceUnsupported
		}
		if source.pulseBehind {
			if err := s.checkCommittedProject(r, source, record); err != nil {
				return nil, err
			}
		}
		source.cacheID = key
		return source, nil
	}
	if s.realtime == nil {
		return build()
	}
	return s.realtime.rules.sources.load(r.Context(), key, build)
}

// An installed patch can be exact for this project without certifying
// the whole workspace. Compare only the proposed summary before applying
// viewer filters. The SQL record itself is never sent to the client.
func (s *server) checkCommittedProject(r *http.Request, source *EventSource, record store.RecordDelta) error {
	if record.Key.Kind != "projects" || source.rules == nil {
		return errJournalProofMismatch
	}
	item := source.rules.projects[record.Key.ID]
	if item == nil {
		return errJournalProofMismatch
	}
	ctx := r.Context()
	encoding := s.syncPageEncoding(ctx)
	const work = 8 * store.MetadataRecordPageMaxBytes
	if !encoding.budget.acquire(work) {
		return store.ErrEventSourceBudget
	}
	defer encoding.budget.release(work)
	canonical, err := s.store.JournalProjectProof(ctx, workspaceKey(r), record)
	if err != nil {
		return err
	}
	if canonical == nil {
		return errJournalProofMismatch
	}
	defer encoding.close()
	raw, err := encoding.marshal(item)
	if err != nil {
		return err
	}
	actual, id, _, err := syncRecordSummary("projects", raw, encoding.marshal)
	if err != nil {
		return err
	}
	expected, key, _, err := syncRecordSummary("projects", canonical, encoding.marshal)
	if err != nil {
		return err
	}
	if id != record.Key.ID || key != id || !bytes.Equal(actual, expected) {
		return errJournalProofMismatch
	}
	return nil
}

// Realtime delivery builds against live authority and can use installed
// records. A sync page instead projects canonical rows from its own snapshot
// using the same ProjectEvent viewer filters, limits and encoding budget.
func (s *server) syncProjectionSource(r *http.Request, access store.EventAccess, event domain.RealtimeEvent, ids []string, key store.RecordKey, version string) (*EventSource, func(), error) {
	if !pinnedSyncChanges(r.Context()) {
		source, err := s.eventSourceForAuthority(r.Context(), workspaceKey(r), event, eventAuthority{access.SourceVersion(), access.AuthzEpoch})
		return source, nil, err
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	policy, err := s.store.SyncChangesPolicy(ctx, access)
	if err != nil {
		return nil, nil, err
	}
	source := &EventSource{event: event, version: access.SourceVersion(), authzEpoch: access.AuthzEpoch, policy: policy, recordVersion: version}
	source.bytes = len(event.Payload)*2 + policy.Bytes() + 1024
	if s.realtime != nil {
		source.budget = s.realtime.budget
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		// A pinned reader can invalidate the complete transaction
		// without waiting for a publisher that may need its connection.
		if !source.budget.acquire(2 << 20) {
			return nil, nil, store.ErrEventSourceBudget
		}
		defer source.budget.release(2 << 20)
	}
	if len(ids) > 0 {
		source.kind, source.issueIDs = "batch", ids
		source.issues, err = s.store.ReadRealtimeIssueSource(ctx, workspaceKey(r), ids, source.version)
		if err != nil {
			return nil, nil, err
		}
		source.bytes += source.issues.Bytes()
		if source.bytes > eventSourceCacheBytes {
			return nil, nil, store.ErrEventSourceBudget
		}
		return source, nil, nil
	}
	read, err := s.store.ReadSyncMetadataSource(ctx, access, key)
	if err != nil {
		return nil, nil, err
	}
	var input any
	if read.Document != nil {
		source.kind, source.document = "document", read.Document
		input = read.Document
	} else {
		// Keep the aggregate limit used by cloneRealtimeValue even though
		// this source already owns its SQL value.
		var root any
		if key.Kind == "projects" {
			root = read.Pulse.Projects[0]
		} else {
			root = read.Pulse.Initiatives[0]
		}
		if _, ok := realtimeValueBytes(reflect.ValueOf(root), 128<<10, 0); !ok {
			return nil, read.Close, store.ErrEventSourceBudget
		}
		source.kind, source.pulse, source.rules = "pulse", read.Pulse, newPulseRules(read.Pulse)
		input = source.rules
	}
	cost, ok := realtimeValueBytes(reflect.ValueOf(input), eventSourceCacheBytes-source.bytes, 0)
	if !ok {
		return nil, read.Close, store.ErrEventSourceBudget
	}
	source.bytes += cost
	return source, read.Close, nil
}
