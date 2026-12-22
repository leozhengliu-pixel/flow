package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

var errEventSourceUnsupported = errors.New("event uses its dedicated realtime channel")
var errJournalProofMismatch = fmt.Errorf("journal source does not match the record: %w", errEventSourceUnsupported)
var errRealtimeProjectionStale = errors.New("realtime projection authorization changed")
var errLiveEventSourceStale = fmt.Errorf("live realtime source revision changed: %w", errRealtimeProjectionStale)
var errRealtimeUnknownEvent = errors.New("unknown realtime event type")

type eventSourceBuildKey struct{}
type eventSourceBuildInput struct {
	projectPolicy *store.EventPolicySource
	liveIssue     bool
	epoch         string
	expected      *store.EventSourceVersion
}

// EventSource owns the viewer-independent records read for an event. A source
// is immutable after construction; its bounded encoding cache is synchronized.
type EventSource struct {
	event           domain.RealtimeEvent
	version         store.EventSourceVersion
	policy          *store.EventPolicySource
	issueIDs        []string
	labelCascade    bool
	issues          *store.RealtimeIssueSource
	document        *domain.Document
	documentMissing bool
	pulseBehind     bool
	projectProof    bool
	projectRefs     []store.ProjectEventDependency
	liveImage       bool
	liveResync      bool
	liveSnapshot    bool
	liveCacheKey    string
	comments        []domain.Comment
	pulse           *store.PulseFeedSnapshot
	rules           *pulseRules
	policyRecord    realtimeRecord
	policyFound     bool
	kind            string
	bytes           int
	frames          *realtimePayloadCache
	budget          *realtimeBudget
	cacheID         string
	recordVersion   string
	owner           *server
	authorization   string
	authzEpoch      string
}

// EventFrame contains one immutable, validated JSON envelope. Callers receive
// copies through Event; transport writes the shared encoding directly.
type EventFrame struct {
	encoded       json.RawMessage
	id, kind      string
	visible       bool
	release       func()
	validate      func(context.Context) error
	durableCursor bool
	noCursor      bool
	clearCursor   bool
}

func (frame EventFrame) Visible() bool { return frame.visible }
func (frame EventFrame) Size() int     { return len(frame.encoded) }
func (frame EventFrame) Close() {
	if frame.release != nil {
		frame.release()
	}
}
func (frame EventFrame) Validate(ctx context.Context) error {
	if frame.validate != nil {
		return frame.validate(ctx)
	}
	return nil
}
func (frame EventFrame) Event() (domain.RealtimeEvent, error) {
	var event domain.RealtimeEvent
	if !frame.visible {
		return event, nil
	}
	err := json.Unmarshal(frame.encoded, &event)
	return event, err
}

func (frame EventFrame) WriteSSE(w http.ResponseWriter, node string) bool {
	if !frame.visible {
		return true
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := frame.Validate(ctx); err != nil {
		retry := writeRealtimeRetry(w, err)
		noteSSEExit(w, "frame_validate", frame.kind, err, retry)
		return false
	}
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(realtimeWriteTimeout))
	if bounded, ok := w.(*realtimeBudgetWriter); ok {
		scratch := int64((len(frame.id)+len(node))*4 + 256)
		if !bounded.budget.acquire(scratch) {
			noteSSEExit(w, "frame_budget", frame.kind, errRealtimeBudget, false)
			return false
		}
		defer bounded.budget.release(scratch)
		lease := domain.RealtimeEvent{ID: frame.id, Type: "sync.frame", Payload: frame.encoded}
		if !bounded.retainFrame(lease) {
			noteSSEExit(w, "frame_budget", frame.kind, errRealtimeBudget, false)
			return false
		}
	}
	id := frame.id
	if frame.clearCursor && !frame.noCursor {
		id = ""
	} else if !frame.noCursor && node != "" && !frame.durableCursor && !strings.HasPrefix(id, "connected_") {
		id += "~" + node
	}
	transport := "sse"
	if frame.durableCursor || frame.noCursor {
		transport = "sync"
	}
	return writeSSEParts(w, id, frame.noCursor, transport, frame.kind, frame.encoded)
}

// BuildEventSource performs the source reads once. Delivery uses a versioned
// byte-bounded singleflight cache, so a distinct ACL does not add source SQL.
func (s *server) BuildEventSource(ctx context.Context, workspace string, event domain.RealtimeEvent) (*EventSource, error) {
	ctx, err := s.store.LiveEventContext(ctx)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if s.realtime != nil {
		release, err := acquireRealtimeWork(ctx, s.realtime.budget, 2<<20)
		if err != nil {
			return nil, err
		}
		defer release()
	}
	version, err := s.store.RealtimeSourceVersion(ctx, workspace)
	if err != nil {
		return nil, err
	}
	input, _ := ctx.Value(eventSourceBuildKey{}).(eventSourceBuildInput)
	advanced := input.expected != nil && version != *input.expected
	if advanced {
		// Either counter can advance independently. A live issue reads all
		// records at the new version. A project proves its dependencies.
		forward := input.epoch != "" && s.store.RealtimeEpochsReady() && s.store.BoundedMetadataEnabled() &&
			version.WorkspaceID == input.expected.WorkspaceID && version.Metadata >= input.expected.Metadata &&
			version.Issues >= input.expected.Issues && !durableEventReplay(ctx)
		if forward && input.projectPolicy != nil && event.Type == "project.updated" {
			return s.buildChangedProject(ctx, workspace, event, input)
		}
		if !forward || !input.liveIssue {
			if input.epoch != "" && s.store.RealtimeEpochsReady() {
				return nil, errLiveEventSourceStale
			}
			return nil, errRealtimeProjectionStale
		}
	}
	epoch := input.epoch
	if !s.store.RealtimeEpochsReady() {
		epoch = ""
	} else if epoch == "" {
		epoch, err = s.store.AuthzEpoch(ctx, version.WorkspaceID)
		if errors.Is(err, store.ErrRecordJournalUnavailable) {
			epoch = ""
		} else if err != nil {
			return nil, err
		}
	}
	source := &EventSource{event: event, version: version, owner: s, authzEpoch: epoch}
	source.policy, err = s.sharedEventPolicy(ctx, workspace, version)
	if err != nil {
		return nil, err
	}
	if len(event.Payload) > 256<<10 {
		return nil, store.ErrEventSourceBudget
	}
	source.event.Payload = slices.Clone(event.Payload)
	source.bytes = len(event.Payload)*2 + source.policy.Bytes() + 1024
	if s.realtime != nil {
		source.frames = &s.realtime.payloads
		source.budget = s.realtime.budget
	}
	switch {
	case domain.RoutineCredentialEvent(event.Type):
		source.kind = "hidden"
	case event.Type == "issue.deleted":
		source.kind = "deleted"
	case event.Type == "issue.batch_updated":
		source.kind = "batch"
		var input struct {
			IssueIDs     []string `json:"issueIds"`
			LabelCascade bool     `json:"labelCascade"`
		}
		if err := json.Unmarshal(event.Payload, &input); err != nil {
			return nil, err
		}
		source.issueIDs = input.IssueIDs
		source.labelCascade = input.LabelCascade
	case strings.HasPrefix(event.Type, "issue."), strings.HasPrefix(event.Type, "comment."), strings.HasPrefix(event.Type, "attachment."), event.Type == "agent_task.replied":
		source.kind = "issue"
		source.issueIDs = []string{event.AggregateID}
	case strings.HasPrefix(event.Type, "document."):
		source.kind = "document"
		id := event.AggregateID
		if event.Type == "document.draft_published" {
			var input struct {
				DocumentID string `json:"documentId"`
			}
			_ = json.Unmarshal(event.Payload, &input)
			id = input.DocumentID
		}
		if !strings.HasPrefix(event.Type, "document.draft_") || event.Type == "document.draft_published" && id != "" {
			var installed domain.Document
			var installedOK bool
			var installedRead *store.PresenceDocumentRead
			if s.store.BoundedMetadataEnabled() {
				read, found, err := s.store.BeginPresenceDocumentRead(ctx, workspace, id)
				if err != nil {
					return nil, err
				}
				if found {
					installedRead = read
					defer installedRead.Close()
					installed, installedOK = read.Document, read.Found
				}
			} else {
				installed, installedOK = s.store.DocumentByID(workspace, id)
			}
			if installedOK {
				id = installed.ID
			}
			batch, err := s.store.ReadCanonicalRecords(ctx, workspace, []store.RecordKey{{Kind: "documents", ID: id}}, "detail")
			if err != nil {
				return nil, err
			}
			if len(batch.Items) == 0 || batch.Items[0].Missing {
				source.documentMissing = true
			} else {
				if batch.Items[0].Omitted {
					return nil, store.ErrEventSourceBudget
				}
				document, err := store.DecodeRealtimeDocument(batch.Items[0].Data)
				if err != nil {
					return nil, err
				}
				if !installedOK {
					return nil, errEventSourceUnsupported
				}
				// The installed read model adds canonical owner grants and link
				// scopes. Keep the same read policy as DocumentByID.
				if installedRead != nil && len(document.Permissions) == 0 {
					permission, found, err := installedRead.FirstUserPermission(ctx, document.Creator.ID)
					if err != nil {
						return nil, err
					}
					if found {
						document.Permissions = append(document.Permissions, permission)
					}
				} else if len(document.Permissions) == 0 && slices.ContainsFunc(installed.Permissions, func(permission domain.DocumentPermission) bool {
					return permission.SubjectType == "user" && permission.SubjectID == document.Creator.ID
				}) {
					for _, permission := range installed.Permissions {
						if permission.SubjectType == "user" && permission.SubjectID == document.Creator.ID {
							document.Permissions = append(document.Permissions, permission)
							break
						}
					}
				}
				document.InheritedTeamIDs, document.IssueTeamID, err = s.store.RealtimeDocumentInheritedScope(ctx, workspace, document, source.policy)
				if err != nil {
					return nil, err
				}
				for _, permission := range document.Permissions {
					source.bytes += len(permission.ID) + len(permission.SubjectID) + len(permission.SubjectType) + len(permission.Role) + 256
				}
				source.document = &document
				source.bytes += len(batch.Items[0].Data) * 3
				if strings.HasPrefix(event.Type, "document.comment_") {
					comments, cost, err := s.store.ReadRealtimeDocumentComments(ctx, workspace, document.ID)
					if errors.Is(err, store.ErrEventSourceBudget) {
						return nil, err
					}
					if err == nil {
						source.comments = comments
						source.bytes += cost
					}
				}
			}
		}
	case strings.HasPrefix(event.Type, "project."), strings.HasPrefix(event.Type, "project_update."), strings.HasPrefix(event.Type, "initiative."), strings.HasPrefix(event.Type, "initiative_update."):
		source.kind = "pulse"
		if err := s.buildPulseEventSource(ctx, workspace, source); err != nil {
			return nil, err
		}
		if source.projectProof {
			return source.finishProjectProof()
		}
	default:
		if strings.HasPrefix(source.event.Type, "integration.") {
			source.event.Payload = redactIntegrationEvent(source.event.Payload)
		}
		if err := s.buildPolicyEventSource(ctx, workspace, source); err != nil {
			return nil, err
		}
	}
	if len(source.issueIDs) > 0 {
		if source.labelCascade {
			source.issues, err = s.store.ReadRealtimeIssueAccess(ctx, workspace, source.issueIDs, version)
		} else {
			source.issues, err = s.store.ReadRealtimeIssueSource(ctx, workspace, source.issueIDs, version)
		}
		if err != nil {
			return nil, err
		}
		source.bytes += source.issues.Bytes()
	}
	if source.kind == "pulse" || source.kind == "document" {
		kind := syncCollection(event.Type)
		id := event.AggregateID
		if source.document != nil {
			id = source.document.ID
		}
		source.recordVersion, err = s.store.RealtimeMetadataVersion(ctx, workspace, store.RecordKey{Kind: kind, ID: id})
		if err != nil {
			return nil, err
		}
	}
	var current store.EventSourceVersion
	if advanced {
		// Bind the rebuilt records and the original principal to one live
		// authority before publishing anything to the delivery cache.
		var liveEpoch string
		current, liveEpoch, err = s.store.RealtimeSourceVersionAndEpoch(ctx, workspace)
		if err == nil && (current != version || liveEpoch == "" || liveEpoch != input.epoch) {
			return nil, errLiveEventSourceStale
		}
	} else {
		current, err = s.store.RealtimeSourceVersion(ctx, workspace)
	}
	if err != nil {
		return nil, err
	}
	if input.projectPolicy != nil && source.pulseBehind {
		ok, err := s.loadLiveProject(ctx, workspace, source)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, errProjectImageMissing
		}
		source.projectProof = true
	} else if current != version {
		if input.projectPolicy == nil {
			return nil, store.ErrAuthForbidden
		}
		proof, err := s.liveProjectProof(ctx, workspace, source)
		if err != nil {
			return nil, err
		}
		if proof == "" {
			return nil, store.ErrAuthForbidden
		}
		source.recordVersion = proof
		source.projectProof = true
	}
	if source.bytes > eventSourceCacheBytes {
		return nil, store.ErrEventSourceBudget
	}
	// A later edit may race the projection even when the image was
	// current throughout construction. Retained frames keep this origin.
	if source.projectProof {
		return source.finishProjectProof()
	}
	source.liveImage = input.projectPolicy != nil && !durableEventReplay(ctx) && s.projectProofItem(source) != nil
	source.cacheID = source.cacheKey()
	source.authorization = source.authorizationFingerprint()
	return source, nil
}

// ProjectEvent performs no reads. Its access must be resolved for the current
// delivery batch and validated again before the frame is written.
func ProjectEvent(ctx context.Context, source *EventSource, access store.EventAccess) (EventFrame, error) {
	if source == nil || source.version != access.SourceVersion() || source.version.WorkspaceID != access.WorkspaceID || source.authzEpoch != "" && source.authzEpoch != access.AuthzEpoch {
		return EventFrame{}, store.ErrAuthForbidden
	}
	if source.budget == nil {
		return source.projectEvent(ctx, access, 0, 0)
	}
	work := int64(4 << 10)
	if source.policy != nil {
		work += int64(source.policy.Bytes())
		if source.kind == "document" || source.kind == "pulse" || source.kind == "policy" {
			work += int64(source.policy.Bytes() * 2)
		}
	}
	waitCtx, cancel := context.WithTimeout(ctx, realtimeWriteTimeout)
	defer cancel()
	reserved := work
	for {
		if reserved > source.budget.limit {
			return EventFrame{}, store.ErrEventSourceBudget
		}
		if err := source.budget.wait(waitCtx, reserved); err != nil {
			if err := ctx.Err(); err != nil {
				return EventFrame{}, err
			}
			return EventFrame{}, store.ErrEventSourceBudget
		}
		frame, err := source.projectEvent(ctx, access, work, reserved)
		shortfall, retry := err.(projectionBudgetShortfall)
		if !retry {
			return frame, err
		}
		// The attempt released its scratch before retrying. Waiting with
		// scratch held could leave the shared encoder without room to run.
		reserved = max(reserved, int64(shortfall))
	}
}

type projectionBudgetShortfall int64

func (projectionBudgetShortfall) Error() string { return store.ErrEventSourceBudget.Error() }

func (source *EventSource) projectEvent(ctx context.Context, access store.EventAccess, work, reserved int64) (EventFrame, error) {
	defer func() {
		if reserved != 0 {
			source.budget.release(reserved)
		}
	}()
	query, err := access.RealtimeQuery()
	if err != nil {
		return EventFrame{}, err
	}
	var data domain.Bootstrap
	if source.kind == "document" || source.kind == "pulse" || source.kind == "policy" {
		data, _, err = access.RealtimePolicy()
		if err != nil {
			return EventFrame{}, err
		}
	}
	event := source.event
	var projected domain.RealtimeEvent
	var buildErr error
	key := ""
	if source.issues != nil {
		key = source.issues.ProjectionKey(query)
	}
	if source.kind == "pulse" || source.kind == "policy" {
		key = source.metadataProjectionKey(data, query)
	}
	// The source id binds mutation-input shape as well as entity versions.
	cacheKey := source.cacheKey() + "|" + key
	admit := func(total int64) error {
		if source.budget == nil {
			return nil
		}
		if total > source.budget.limit {
			return store.ErrEventSourceBudget
		}
		// A cache builder never waits while its viewers hold scratch.
		if extra := total - reserved; extra > 0 {
			if !source.budget.acquire(extra) {
				return projectionBudgetShortfall(total)
			}
			reserved += extra
		}
		return nil
	}
	projectionWork := work + int64(source.bytes*4+16<<10)
	encodingWork := projectionWork
	marshal := func(value any) (raw json.RawMessage) {
		if buildErr != nil {
			return nil
		}
		if source.budget != nil {
			size, err := store.MetadataJSONEncodingWork(ctx, value)
			if errors.Is(err, store.ErrMetadataWorkBudget) {
				err = store.ErrEventSourceBudget
			}
			if err != nil {
				buildErr = err
				return nil
			}
			encodingWork += int64(size)
			if buildErr = admit(encodingWork); buildErr != nil {
				return nil
			}
		}
		raw, buildErr = json.Marshal(value)
		return raw
	}
	build := func() json.RawMessage {
		switch source.kind {
		case "policy":
			var visible bool
			projected, visible = source.policyProjection(data, query)
			if !visible {
				return nil
			}
		case "pulse":
			var visible bool
			projected, visible = source.pulseProjection(data, query, marshal)
			if !visible {
				return nil
			}
		case "hidden":
			return nil
		case "deleted":
			ids := visibleDeletedIssueIDs(event, query)
			if len(ids) == 0 {
				return nil
			}
			projected = event
			projected.Payload = marshal(pagedIssueIDsPayload(ids, nil, map[string]any{"deleted": true}))
		case "issue", "batch":
			shown, hidden := []string{}, []string{}
			for _, id := range source.issueIDs {
				if source.issues.Visible(query, id) {
					shown = append(shown, id)
				} else if !source.labelCascade {
					hidden = append(hidden, id)
				}
			}
			if source.kind == "batch" {
				if source.labelCascade && len(shown) == 0 {
					return nil
				}
				extra := map[string]any{}
				if !source.labelCascade && len(shown) > 0 && len(shown) <= maxBatchProjection {
					issues, err := source.issues.Project(query, shown)
					if err != nil {
						buildErr = err
						return nil
					}
					extra["issues"] = issues
				}
				projected = event
				projected.Payload = marshal(pagedIssueIDsPayload(shown, hidden, extra))
			} else if len(shown) == 0 {
				if !pagedIssuePermissionEvent(event.Type) {
					return nil
				}
				projected = event
				projected.Payload = marshal(pagedIssueIDsPayload(nil, source.issueIDs, nil))
			} else if event.Type == "agent_task.replied" {
				projected = event
			} else {
				issues, err := source.issues.Project(query, shown)
				if err != nil {
					buildErr = err
					return nil
				}
				if len(issues) != 1 {
					return nil
				}
				var payload map[string]any
				_ = json.Unmarshal(event.Payload, &payload)
				if payload == nil {
					payload = map[string]any{}
				}
				payload["entity"] = issues[0]
				if pagedIssuePermissionEvent(event.Type) {
					payload = map[string]any{"entity": issues[0], "issueIds": shown}
				}
				if _, ok := payload["issue"]; ok {
					payload["issue"] = issues[0]
				}
				projected = event
				projected.Payload = marshal(payload)
			}
		case "document":
			author := event.ActorID != "" && event.ActorID == data.Viewer.ID
			if strings.HasPrefix(event.Type, "document.draft_") && (event.Type != "document.draft_published" || source.document == nil && !source.documentMissing) {
				if !author {
					return nil
				}
				projected = event
				break
			}
			if source.documentMissing {
				projected = anonymousRealtimeEvent(event)
				break
			}
			if source.document == nil {
				return nil
			}
			if realtimeDocumentRole(&server{}, data, *source.document) == "none" || documentOutsideTeamList(data, query.AllowedTeamIDs, query.AllowedTeamsAppKey, *source.document) {
				if strings.Contains(event.Type, "permission") || realtimeScopeChanged(event) {
					projected = anonymousRealtimeEvent(event)
					break
				}
				return nil
			}
			if strings.Contains(event.Type, "permission") {
				projected = bareRealtimeEvent(event, nil)
				break
			}
			document, _ := redactRealtimeDocumentWith(func(teamID string) bool {
				return (query.Access == nil || query.Access.Admin || slices.Contains(query.Access.VisibleTeamIDs, teamID)) &&
					(query.AllowedTeamIDs == nil || slices.Contains(query.AllowedTeamIDs, teamID))
			}, *source.document)
			document.Favorite = false
			extra := map[string]any{"documentId": document.ID}
			if event.Type == "document.draft_published" {
				extra["draftId"] = event.AggregateID
			}
			if source.comments != nil {
				extra["comments"] = source.comments
			}
			projected = event
			projected.Payload = marshal(realtimeEntityPayloadValue(event, document, extra))
		default:
			return nil
		}
		if buildErr != nil {
			return nil
		}
		return marshal(projected)
	}
	// Deleted grants and document ACLs depend on principal identity, not just
	// the set of visible issue references.
	if source.kind == "deleted" || source.kind == "document" {
		cacheKey += "|" + access.AuthzEpoch + "|" + access.PrincipalID + "|" + access.CredentialScope + "|" + access.PermissionFingerprint()
	}
	var raw json.RawMessage
	encode := func() (json.RawMessage, error) {
		// Materializing the viewer-specific payload uses source-sized
		// scratch. Each Marshal also preflights its actual value above.
		if err := admit(projectionWork); err != nil {
			return nil, err
		}
		raw := build()
		return raw, buildErr
	}
	if source.frames != nil {
		raw, buildErr = source.frames.loadResult(cacheKey, encode)
	} else {
		raw, buildErr = encode()
	}
	if buildErr != nil {
		return EventFrame{}, buildErr
	}
	visible := len(raw) > 0
	var release func()
	if visible && source.budget != nil {
		lease := domain.RealtimeEvent{ID: event.ID, Type: "sync.frame", Payload: raw}
		if needed := source.budget.retainEventWithReservation(lease, reserved); needed != 0 {
			return EventFrame{}, projectionBudgetShortfall(needed)
		}
		reserved = 0
		var closed sync.Once
		release = func() { closed.Do(func() { source.budget.releaseEvent(eventKey(lease)) }) }
	}
	validate := access.Validate
	if source.owner != nil {
		validate = func(ctx context.Context) error { return source.owner.validateEventProjection(ctx, source, access) }
	}
	return EventFrame{encoded: raw, id: event.ID, kind: event.Type, visible: visible, release: release, validate: validate}, nil
}

func (source *EventSource) cacheKey() string {
	if source.cacheID != "" {
		return source.cacheID
	}
	hash := sha256.New()
	identity := source.event
	identity.Payload = nil
	raw, _ := json.Marshal(identity)
	_, _ = hash.Write(raw)
	// Persisted event IDs bind their immutable mutation input. Enriched live
	// envelopes and durable replay therefore share the same source. Personal
	// reply signals retain their distinct legacy payloads.
	if source.event.ID == "" || source.event.Type == "agent_task.replied" {
		_, _ = hash.Write(source.event.Payload)
	}
	_, _ = io.WriteString(hash, fmt.Sprintf("|%s|%d|%d|%s", source.version.WorkspaceID, source.version.Metadata, source.version.Issues, source.authzEpoch))
	return fmt.Sprintf("p12:%x", hash.Sum(nil))
}

const (
	eventSourceCacheEntries = 32
	eventSourceCacheBytes   = 4 << 20
	// Allow up to 8 distinct singleflight source builds in flight concurrently
	// (bounded by realtimeBudget's 32 MiB work limit and the 20-conn DB pool)
	// so bursts of distinct edits across 200 editors do not serialize behind 2 slots.
	eventSourceCacheBuilds = 8
)

type eventSourceCache struct {
	mu         sync.Mutex
	entries    map[string]*EventSource
	order      []string
	bytes      int
	building   map[string]*eventSourceFlight
	spaceReady chan struct{}
}

type eventSourceFlight struct {
	ready     chan struct{}
	sharedErr error
	advanced  *EventSource
}

func (cache *eventSourceCache) load(ctx context.Context, key string, build func() (*EventSource, error)) (*EventSource, error) {
	return cache.loadVersion(ctx, key, false, build)
}

// Live issue readers may accept a newer complete source. They share the
// original flight with strict readers, never a mismatched cache entry.
func (cache *eventSourceCache) loadVersion(ctx context.Context, key string, liveIssue bool, build func() (*EventSource, error)) (*EventSource, error) {
	for {
		cache.mu.Lock()
		if err := ctx.Err(); err != nil {
			cache.mu.Unlock()
			return nil, err
		}
		if source := cache.entries[key]; source != nil {
			cache.mu.Unlock()
			return source, nil
		}
		flight := cache.building[key]
		if flight == nil && len(cache.building) < eventSourceCacheBuilds {
			if cache.building == nil {
				cache.building = make(map[string]*eventSourceFlight, eventSourceCacheBuilds)
			}
			flight = &eventSourceFlight{ready: make(chan struct{})}
			cache.building[key] = flight
			cache.mu.Unlock()
			return cache.loadMiss(key, flight, liveIssue, build)
		}
		var ready chan struct{}
		if flight != nil {
			ready = flight.ready
		} else {
			if cache.spaceReady == nil {
				cache.spaceReady = make(chan struct{})
			}
			ready = cache.spaceReady
		}
		cache.mu.Unlock()
		select {
		case <-ready:
			if flight != nil && ctx.Err() == nil {
				if flight.sharedErr != nil {
					return nil, flight.sharedErr
				}
				if flight.advanced != nil {
					if !liveIssue {
						return nil, errLiveEventSourceStale
					}
					return flight.advanced, nil
				}
			}
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func (cache *eventSourceCache) loadMiss(requested string, flight *eventSourceFlight, liveIssue bool, build func() (*EventSource, error)) (_ *EventSource, err error) {
	// Builders may wait on SQL. The cache lock protects publication and
	// waiter state, so a slow build does not block existing entries.
	defer func() {
		cache.mu.Lock()
		// Only these failures invalidate the whole in-flight build.
		// Never retain them after the build or share a request failure.
		if err == errLiveEventSourceStale || err == errJournalProofMismatch || err == errProjectImageMissing {
			flight.sharedErr = err
		}
		close(flight.ready)
		delete(cache.building, requested)
		if cache.spaceReady != nil {
			close(cache.spaceReady)
			cache.spaceReady = nil
		}
		cache.mu.Unlock()
	}()
	source, err := build()
	if err != nil {
		return nil, err
	}
	if source.bytes > eventSourceCacheBytes {
		return nil, store.ErrEventSourceBudget
	}
	cache.mu.Lock()
	defer cache.mu.Unlock()
	key := requested
	if liveIssue {
		key = source.cacheID
	}
	// A build for the actual version can race a builder that caught
	// up to it. Publish one immutable value and charge it only once.
	existing := cache.entries[key]
	if existing != nil {
		source = existing
	}
	if key != requested {
		// Only waiters on the original flight read this after ready closes.
		flight.advanced = source
	}
	if existing != nil {
		return source, nil
	}
	if cache.entries == nil {
		cache.entries = map[string]*EventSource{}
	}
	for len(cache.order) >= eventSourceCacheEntries || cache.bytes+source.bytes > eventSourceCacheBytes {
		oldest := cache.order[0]
		cache.order = cache.order[1:]
		cache.bytes -= cache.entries[oldest].bytes
		delete(cache.entries, oldest)
	}
	cache.entries[key] = source
	cache.order = append(cache.order, key)
	cache.bytes += source.bytes
	return source, nil
}

func (cache *eventSourceCache) evict(key string, target *EventSource) {
	if key == "" || target == nil {
		return
	}
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if cache.entries[key] != target {
		return
	}
	delete(cache.entries, key)
	cache.bytes -= target.bytes
	cache.order = slices.DeleteFunc(cache.order, func(k string) bool { return k == key })
}

func (s *server) liveSQLEventDelivery(r *http.Request, summary bool) bool {
	return !summary &&
		s.store != nil && s.store.BoundedMetadataEnabled() && s.store.RealtimeEpochsReady() &&
		r.URL != nil && r.URL.Path == "/api/realtime/events" &&
		!durableEventReplay(r.Context())
}

func requestSessionToken(r *http.Request, key *domain.APIKey) string {
	if key != nil {
		return ""
	}
	if credential, ok := r.Context().Value(authenticatedCredentialKey{}).(authenticatedCredential); ok && credential.apiKey == nil {
		return credential.sessionToken
	}
	return ""
}

func isLostAuthorizationError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, store.ErrEventAccessStale) || errors.Is(err, errRealtimeProjectionStale) {
		return false
	}
	return errors.Is(err, store.ErrAuthForbidden)
}

func (s *server) sharedEventFrame(r *http.Request, event domain.RealtimeEvent) (EventFrame, bool, error) {
	return s.sharedEventFrameTraced(r, event, nil)
}

func (s *server) sharedEventFrameTraced(r *http.Request, event domain.RealtimeEvent, trace *sseExitTrace) (EventFrame, bool, error) {
	if s.authDisabled || !s.syncV2RealtimeEnabled() {
		return EventFrame{}, false, nil
	}
	summaryRequest := s.negotiatedSummaryRequest(r)
	if s.store.RealtimeEpochsReady() {
		ctx, err := s.store.LiveEventContext(r.Context())
		if err != nil {
			return EventFrame{}, true, err
		}
		r = r.WithContext(ctx)
		r = s.eventDeliveryRequest(r, event)
		if !s.liveSQLEventDelivery(r, summaryRequest) {
			if delivery, _ := r.Context().Value(eventDeliveryKey{}).(eventDelivery); delivery.viewers == 1 && !summaryRequest && r.Context().Value(realtimeSessionKey{}) == nil {
				return EventFrame{}, false, nil
			}
		}
	}
	if s.liveSQLEventDelivery(r, summaryRequest) {
		return s.sharedLiveEventFrameTraced(r, event, trace)
	}
	for attempt := range 8 {
		if traceSSEExits && trace != nil {
			trace.beginProjection(attempt+1, durableEventReplay(r.Context()))
		}
		frame, handled, err := s.sharedEventFrameOnceTraced(r, event, trace)
		if traceSSEExits && trace != nil && err != nil {
			trace.projectionFailed(err)
		}
		if handled && (errors.Is(err, errRealtimeProjectionStale) || errors.Is(err, store.ErrAuthForbidden)) && r.Context().Err() == nil {
			frame.Close()
			r = r.WithContext(context.WithValue(r.Context(), eventDeliveryKey{}, eventDelivery{}))
			r = r.WithContext(context.WithValue(r.Context(), eventAccessRefreshKey{}, true))
			continue
		}
		return frame, handled, err
	}
	return EventFrame{}, true, errRealtimeProjectionStale
}

// sharedLiveEventFrameTraced projects a live SSE event directly from one SQL
// snapshot per event and viewer access bound to authzEpoch, completely
// independent of the installed workspace image. It never breaks the stream
// because the workspace is behind or newer; only lost authorization, database
// unavailability, or context cancellation stops delivery.
func (s *server) sharedLiveEventFrameTraced(r *http.Request, event domain.RealtimeEvent, trace *sseExitTrace) (EventFrame, bool, error) {
	if domain.RoutineCredentialEvent(event.Type) {
		return EventFrame{}, true, nil
	}
	if strings.HasPrefix(event.Type, "document.draft_") && event.Type != "document.draft_published" {
		return EventFrame{}, false, nil
	}
	if !sharedEventType(event.Type) {
		return EventFrame{}, false, nil
	}
	for attempt := range 8 {
		if traceSSEExits && trace != nil {
			trace.beginProjection(attempt+1, false)
		}
		frame, handled, err := s.sharedLiveEventFrameOnce(r, event, trace)
		if traceSSEExits && trace != nil && err != nil {
			trace.projectionFailed(err)
		}
		if !handled || err == nil {
			return frame, handled, err
		}
		frame.Close()
		if r.Context().Err() != nil {
			return EventFrame{}, true, r.Context().Err()
		}
		if databaseReadUnavailable(err) {
			return EventFrame{}, true, err
		}
		if isLostAuthorizationError(err) {
			return EventFrame{}, true, err
		}
		if errors.Is(err, store.ErrEventSourceBudget) || errors.Is(err, store.ErrMetadataWorkBudget) || errors.Is(err, errProjectImageMissing) || errors.Is(err, store.ErrRecordJournalCoverage) || errors.Is(err, errRealtimeUnknownEvent) {
			return s.liveResyncFallbackFrame(r, event, trace)
		}
		if errors.Is(err, errRealtimeProjectionStale) || errors.Is(err, store.ErrEventAccessStale) {
			r = r.WithContext(context.WithValue(r.Context(), eventDeliveryKey{}, eventDelivery{}))
			r = r.WithContext(context.WithValue(r.Context(), eventAccessRefreshKey{}, true))
			continue
		}
		return EventFrame{}, true, err
	}
	// The workspace or record kept advancing across retries, not an auth loss.
	// Confirm live viewer authorization and emit a resync marker instead of
	// breaking the stream.
	return s.liveResyncFallbackFrame(r, event, trace)
}

func (s *server) resolveLiveViewerAccess(r *http.Request, trace *sseExitTrace, forceRefresh bool) (store.EventAccess, *store.EventPolicySource, string, string, error) {
	workspace := workspaceKey(r)
	principal := authUser(r).ID
	var key *domain.APIKey
	if credential, ok := r.Context().Value(apiKeyContextKey{}).(domain.APIKey); ok {
		key = &credential
	}
	sessionToken := requestSessionToken(r, key)
	session, _ := r.Context().Value(realtimeSessionKey{}).(*realtimeSession)
	refresh, _ := r.Context().Value(eventAccessRefreshKey{}).(bool)
	refresh = refresh || forceRefresh

	if !refresh && s.realtime != nil {
		if access, policy, ok := s.realtime.rules.accesses.warmLiveLookup(workspace, principal, key, sessionToken); ok {
			if session != nil && session.workspaceID != access.WorkspaceID {
				if traceSSEExits && trace != nil {
					trace.projectionStep("session")
				}
				return store.EventAccess{}, nil, "", "", store.ErrAuthForbidden
			}
			return access, policy, access.WorkspaceID, access.AuthzEpoch, nil
		}
	}
	if traceSSEExits && trace != nil {
		trace.projectionStep("authority")
	}
	phase := "live-epoch"
	if refresh {
		phase = "live-refresh"
	}
	authority, err := s.readLiveEventEpoch(r.Context(), workspace, phase)
	if err != nil {
		return store.EventAccess{}, nil, "", "", err
	}
	workspaceID, epoch := authority.version.WorkspaceID, authority.epoch
	if session != nil && session.workspaceID != workspaceID {
		if traceSSEExits && trace != nil {
			trace.projectionStep("session")
		}
		return store.EventAccess{}, nil, "", "", store.ErrAuthForbidden
	}
	// If this refresh was triggered by a record version change rather than an
	// authorization epoch change, reuse the already-verified access and policy
	// at this exact epoch instead of re-reading policy and principal rows.
	// Never skip re-resolution when foreign OAuth home epochs are bound.
	if refresh && s.realtime != nil {
		if access, policy, ok := s.realtime.rules.accesses.warmLiveLookup(workspace, principal, key, sessionToken); ok &&
			access.WorkspaceID == workspaceID && access.AuthzEpoch == epoch && len(access.ForeignEpochs()) == 0 {
			return access, policy, workspaceID, epoch, nil
		}
	}
	if traceSSEExits && trace != nil {
		trace.projectionStep("policy")
	}
	policy, err := s.sharedLiveEventPolicy(r.Context(), workspace, workspaceID, epoch)
	if err != nil {
		return store.EventAccess{}, nil, "", "", err
	}
	if traceSSEExits && trace != nil {
		trace.projectionStep("access")
	}
	_, chat := chatIdentityFromRequest(r)
	policyOpts := store.LiveEventAccessPolicy{
		ApplicationApproved: applicationApproved,
		CheckSession:        s.liveSessionPolicyCheck(workspace, chat),
	}
	access, err := s.cachedLiveEventAccess(r.Context(), workspace, policy, workspaceID, epoch, principal, key, sessionToken, policyOpts)
	if err != nil {
		return store.EventAccess{}, nil, "", "", err
	}
	return access, policy, workspaceID, epoch, nil
}

func (s *server) sharedLiveEventFrameOnce(r *http.Request, event domain.RealtimeEvent, trace *sseExitTrace) (EventFrame, bool, error) {
	access, policy, workspaceID, epoch, err := s.resolveLiveViewerAccess(r, trace, false)
	if err != nil {
		return EventFrame{}, true, err
	}
	workspace := workspaceKey(r)
	var source *EventSource
	if event.Type == "workspace.resync_required" && event.Seq == 0 && event.AggregateID == "" && event.ClientID == "" && event.ActorID == "" && len(event.Payload) == 0 {
		source = &EventSource{
			kind:         "policy",
			event:        event,
			policy:       policy,
			owner:        s,
			version:      policy.Version(),
			authzEpoch:   epoch,
			liveResync:   true,
			liveSnapshot: true,
		}
		if s.realtime != nil {
			source.budget = s.realtime.budget
		}
	} else {
		if traceSSEExits && trace != nil {
			trace.projectionStep("source")
		}
		source, err = s.liveEventSource(r.Context(), workspace, event, policy, workspaceID, epoch)
		if err != nil {
			if errors.Is(err, errEventSourceUnsupported) {
				return EventFrame{}, false, nil
			}
			return EventFrame{}, true, err
		}
	}
	if source.policy != nil && source.policy != access.PolicySource() {
		access, err = access.ForSource(source.policy, epoch)
		if err != nil {
			return EventFrame{}, true, err
		}
	}
	if traceSSEExits && trace != nil {
		trace.projectionStep("project")
	}
	frame, err := ProjectEvent(r.Context(), source, access)
	if err != nil {
		return EventFrame{}, true, err
	}
	if traceSSEExits && trace != nil {
		trace.projectionStep("validate")
	}
	if err := frame.Validate(r.Context()); err != nil {
		if s.realtime != nil && source.liveCacheKey != "" && errors.Is(err, errRealtimeProjectionStale) {
			s.realtime.rules.sources.evict(source.liveCacheKey, source)
		}
		frame.Close()
		return EventFrame{}, true, err
	}
	return frame, true, nil
}

func (s *server) liveResyncFallbackFrame(r *http.Request, event domain.RealtimeEvent, trace *sseExitTrace) (EventFrame, bool, error) {
	if traceSSEExits && trace != nil {
		trace.projectionStep("fallback")
	}
	for range 3 {
		access, _, workspaceID, epoch, err := s.resolveLiveViewerAccess(r, trace, true)
		if err != nil {
			if errors.Is(err, store.ErrEventAccessStale) && r.Context().Err() == nil {
				continue
			}
			return EventFrame{}, true, err
		}
		fallback := domain.RealtimeEvent{ID: idgen.New("resync_"), Type: "workspace.resync_required", CreatedAt: event.CreatedAt}
		raw, encodeErr := json.Marshal(fallback)
		if encodeErr != nil {
			return EventFrame{}, true, encodeErr
		}
		frame := EventFrame{
			encoded:  raw,
			id:       fallback.ID,
			kind:     fallback.Type,
			visible:  true,
			noCursor: true,
			validate: func(ctx context.Context) error {
				return s.validateLiveEpochAccess(ctx, access, workspaceID, epoch)
			},
		}
		if err := frame.Validate(r.Context()); err != nil {
			if errors.Is(err, errRealtimeProjectionStale) && r.Context().Err() == nil {
				continue
			}
			return EventFrame{}, true, err
		}
		return frame, true, nil
	}
	return EventFrame{}, true, errRealtimeProjectionStale
}

func (s *server) sharedLiveEventPolicy(ctx context.Context, workspace, workspaceID, epoch string) (*store.EventPolicySource, error) {
	key := fmt.Sprintf("live:policy:%s:%s", workspaceID, epoch)
	build := func() (*EventSource, error) {
		if s.realtime != nil {
			release, err := acquireRealtimeWork(ctx, s.realtime.budget, 1<<20)
			if err != nil {
				return nil, err
			}
			defer release()
		}
		policy, liveEpoch, err := s.store.ReadLiveEventPolicy(ctx, workspace)
		if err != nil {
			return nil, err
		}
		if policy.Version().WorkspaceID != workspaceID || liveEpoch != epoch {
			return nil, store.ErrEventAccessStale
		}
		return &EventSource{kind: "policy", version: policy.Version(), policy: policy, authzEpoch: epoch, bytes: policy.Bytes()}, nil
	}
	var source *EventSource
	var err error
	if s.realtime != nil {
		source, err = s.realtime.rules.policies.load(ctx, key, build)
	} else {
		source, err = build()
	}
	if err != nil {
		return nil, err
	}
	return source.policy, nil
}

func (s *server) liveEventSource(ctx context.Context, workspace string, event domain.RealtimeEvent, policy *store.EventPolicySource, workspaceID, epoch string) (*EventSource, error) {
	identity := &EventSource{event: event, version: store.EventSourceVersion{WorkspaceID: workspaceID}, authzEpoch: epoch}
	key := "live/" + identity.cacheKey()
	build := func() (*EventSource, error) {
		return s.buildLiveEventSource(ctx, workspace, event, policy, workspaceID, epoch, key)
	}
	if s.realtime != nil {
		return s.realtime.rules.sources.load(ctx, key, build)
	}
	return build()
}

func (s *server) buildLiveEventSource(ctx context.Context, workspace string, event domain.RealtimeEvent, policy *store.EventPolicySource, workspaceID, epoch, cacheKey string) (*EventSource, error) {
	ctx, err := s.store.LiveEventContext(ctx)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if s.realtime != nil {
		release, err := acquireRealtimeWork(ctx, s.realtime.budget, 2<<20)
		if err != nil {
			return nil, err
		}
		defer release()
	}
	if len(event.Payload) > 256<<10 {
		return nil, store.ErrEventSourceBudget
	}
	source := &EventSource{
		event:        event,
		version:      policy.Version(),
		policy:       policy,
		owner:        s,
		authzEpoch:   epoch,
		liveSnapshot: true,
		liveCacheKey: cacheKey,
	}
	source.event.Payload = slices.Clone(event.Payload)
	source.bytes = len(event.Payload)*2 + policy.Bytes() + 1024
	if s.realtime != nil {
		source.frames = &s.realtime.payloads
		source.budget = s.realtime.budget
	}
	switch {
	case domain.RoutineCredentialEvent(event.Type):
		source.kind = "hidden"
	case event.Type == "issue.deleted":
		source.kind = "deleted"
	case event.Type == "issue.batch_updated":
		source.kind = "batch"
		var input struct {
			IssueIDs     []string `json:"issueIds"`
			LabelCascade bool     `json:"labelCascade"`
		}
		if err := json.Unmarshal(event.Payload, &input); err != nil {
			return nil, err
		}
		source.issueIDs = input.IssueIDs
		source.labelCascade = input.LabelCascade
	case strings.HasPrefix(event.Type, "issue."), strings.HasPrefix(event.Type, "comment."), strings.HasPrefix(event.Type, "attachment."), event.Type == "agent_task.replied":
		source.kind = "issue"
		source.issueIDs = []string{event.AggregateID}
	case strings.HasPrefix(event.Type, "document."):
		source.kind = "document"
		id := event.AggregateID
		if event.Type == "document.draft_published" {
			var input struct {
				DocumentID string `json:"documentId"`
			}
			_ = json.Unmarshal(event.Payload, &input)
			id = input.DocumentID
		}
		if !strings.HasPrefix(event.Type, "document.draft_") || event.Type == "document.draft_published" && id != "" {
			allowSlug := event.Type != "document.deleted" && !strings.HasPrefix(id, "document_")
			doc, comments, cost, missing, err := s.store.ReadLiveRealtimeDocument(ctx, workspace, id, strings.HasPrefix(event.Type, "document.comment_"), allowSlug, policy)
			if err != nil {
				return nil, err
			}
			if missing {
				source.documentMissing = true
			} else {
				source.document = doc
				source.comments = comments
				source.bytes += cost
			}
		}
	case strings.HasPrefix(event.Type, "project."), strings.HasPrefix(event.Type, "project_update."), strings.HasPrefix(event.Type, "initiative."), strings.HasPrefix(event.Type, "initiative_update."):
		source.kind = "pulse"
		if err := s.buildLivePulseEventSource(ctx, workspace, workspaceID, epoch, source); err != nil {
			return nil, err
		}
		if source.projectProof {
			return source.finishProjectProof()
		}
	default:
		if strings.HasPrefix(source.event.Type, "integration.") {
			source.event.Payload = redactIntegrationEvent(source.event.Payload)
		}
		if err := s.buildLivePolicyEventSource(ctx, workspace, workspaceID, source); err != nil {
			return nil, err
		}
	}
	if len(source.issueIDs) > 0 {
		source.issues, err = s.store.ReadLiveRealtimeIssueSource(ctx, workspace, workspaceID, source.issueIDs, !source.labelCascade)
		if err != nil {
			return nil, err
		}
		source.bytes += source.issues.Bytes()
	}
	if source.bytes > eventSourceCacheBytes {
		return nil, store.ErrEventSourceBudget
	}
	source.cacheID = source.cacheKey()
	source.authorization = source.authorizationFingerprint()
	return source, nil
}

// liveSessionPolicyCheck delegates browser session authentication-method and
// MFA enforcement to the shared connect-path validator
// (workspaceAuthenticationFailure) inside ResolveLiveEventAccess's snapshot tx.
func (s *server) liveSessionPolicyCheck(workspace string, chat bool) func(context.Context, domain.WorkspaceSettings, string, store.SessionAuthentication) error {
	return func(ctx context.Context, settings domain.WorkspaceSettings, role string, auth store.SessionAuthentication) error {
		if s.authDisabled {
			return nil
		}
		data := domain.Bootstrap{
			Workspace:         domain.Workspace{URLKey: workspace},
			WorkspaceSettings: settings,
		}
		failure := s.workspaceAuthenticationFailure(ctx, workspace, data, role, policyPrincipal{auth: auth, chat: chat, found: true}, false)
		if failure == nil {
			return nil
		}
		if failure.cause != nil {
			return failure.cause
		}
		return store.ErrAuthForbidden
	}
}

func (s *server) validateForeignEpochsAndCredential(ctx context.Context, access store.EventAccess) error {
	for _, foreign := range access.ForeignEpochs() {
		authority, err := s.readLiveEventEpoch(ctx, foreign.WorkspaceKey, "live-validate-foreign")
		if err != nil {
			if s.realtime != nil && errors.Is(err, store.ErrAuthForbidden) {
				s.realtime.rules.accesses.evictLiveAccess(access)
			}
			return err
		}
		if authority.version.WorkspaceID != foreign.WorkspaceID || authority.epoch == "" || authority.epoch != foreign.AuthzEpoch {
			if s.realtime != nil {
				s.realtime.rules.accesses.evictLiveAccess(access)
			}
			return errRealtimeProjectionStale
		}
	}
	if err := access.CheckCredential(); err != nil {
		if s.realtime != nil {
			s.realtime.rules.accesses.evictLiveAccess(access)
		}
		return err
	}
	return nil
}

func (s *server) validateLiveEpochAccess(ctx context.Context, access store.EventAccess, workspaceID, epoch string) error {
	if epoch == "" || access.AuthzEpoch != epoch || access.WorkspaceID != workspaceID {
		return errRealtimeProjectionStale
	}
	authority, err := s.readLiveEventEpoch(ctx, access.WorkspaceKey(), "live-validate")
	if err != nil {
		return err
	}
	if authority.version.WorkspaceID != workspaceID || authority.epoch == "" || authority.epoch != epoch {
		return errRealtimeProjectionStale
	}
	return s.validateForeignEpochsAndCredential(ctx, access)
}

func (s *server) validateLiveSessionNotification(r *http.Request) error {
	forceRefresh := false
	for range 4 {
		access, _, workspaceID, epoch, err := s.resolveLiveViewerAccess(r, nil, forceRefresh)
		if err != nil {
			if errors.Is(err, store.ErrEventAccessStale) && r.Context().Err() == nil {
				forceRefresh = true
				continue
			}
			return err
		}
		err = s.validateLiveEpochAccess(r.Context(), access, workspaceID, epoch)
		if err == nil {
			return nil
		}
		if errors.Is(err, errRealtimeProjectionStale) && r.Context().Err() == nil {
			forceRefresh = true
			continue
		}
		return err
	}
	return errRealtimeProjectionStale
}

func (s *server) sharedEventFrameOnce(r *http.Request, event domain.RealtimeEvent) (EventFrame, bool, error) {
	return s.sharedEventFrameOnceTraced(r, event, nil)
}

func (s *server) sharedEventFrameOnceTraced(r *http.Request, event domain.RealtimeEvent, trace *sseExitTrace) (EventFrame, bool, error) {
	if domain.RoutineCredentialEvent(event.Type) {
		return EventFrame{}, true, nil
	}
	if strings.HasPrefix(event.Type, "document.draft_") && event.Type != "document.draft_published" {
		return EventFrame{}, false, nil
	}
	// Dedicated personal/progress channels keep their existing authorization.
	if !sharedEventType(event.Type) {
		return EventFrame{}, false, nil
	}
	var key *domain.APIKey
	if credential, ok := r.Context().Value(apiKeyContextKey{}).(domain.APIKey); ok {
		key = &credential
	}
	summaryRequest := s.negotiatedSummaryRequest(r)
	liveMarker := !summaryRequest && s.realtime != nil && liveResyncMarker(r, event)
	mode := strictEventAccess
	if s.store.BoundedMetadataEnabled() && s.store.RealtimeEpochsReady() {
		switch {
		case ordinaryProjectDelivery(r, event, summaryRequest) && !durableEventReplay(r.Context()):
			mode = liveProjectAccess
		case liveMarker:
			// No record to certify. Bind the principal to the sampled epoch,
			// then independently validate it again before emitting the marker.
			mode = liveResyncAccess
		}
	}
	readAuthority := s.readEventSourceVersion
	refresh, _ := r.Context().Value(eventAccessRefreshKey{}).(bool)
	if refresh || mode != strictEventAccess {
		readAuthority = s.readEventProjectionAuthority
	}
	if traceSSEExits && trace != nil {
		trace.projectionStep("authority")
	}
	authority, err := readAuthority(r.Context(), workspaceKey(r))
	if err != nil {
		return EventFrame{}, true, err
	}
	if session, _ := r.Context().Value(realtimeSessionKey{}).(*realtimeSession); session != nil && session.workspaceID != authority.version.WorkspaceID {
		if traceSSEExits && trace != nil {
			trace.projectionStep("session")
		}
		return EventFrame{}, true, store.ErrAuthForbidden
	}
	liveProject := mode == liveProjectAccess
	if liveProject && !refresh && s.realtime != nil && authority.epoch != "" {
		if traceSSEExits && trace != nil {
			trace.projectionStep("cached")
		}
		if frame, handled, err := s.cachedProjectFrame(r, event, authority, key); handled {
			return frame, true, err
		}
	}
	if traceSSEExits && trace != nil {
		trace.projectionStep("policy")
	}
	policy, err := s.sharedEventPolicy(r.Context(), workspaceKey(r), authority.version)
	if err != nil {
		if errors.Is(err, store.ErrEventSourceBudget) && !s.negotiatedSummaryRequest(r) {
			return EventFrame{}, false, nil
		}
		return EventFrame{}, true, err
	}
	// Resolve principal policy before reading source records. The final epoch
	// check then covers both this policy and every cached source built under it.
	if traceSSEExits && trace != nil {
		trace.projectionStep("access")
	}
	access, err := s.cachedDeliveryAccess(r.Context(), policy, authority, authUser(r).ID, key, mode)
	if err != nil {
		return EventFrame{}, true, err
	}
	if s.store.RealtimeEpochsReady() {
		authority.epoch = access.AuthzEpoch
	}
	var frame EventFrame
	var projectPolicy *store.EventPolicySource
	if authority.epoch != "" && ordinaryProjectDelivery(r, event, summaryRequest) {
		projectPolicy = policy
	}
	var source *EventSource
	if authority.epoch != "" && liveMarker {
		// This control frame contains no record data. Project it with the
		// subscriber's policy and keep live validation through the actual write.
		source = &EventSource{kind: "policy", event: event, policy: policy, owner: s,
			version: authority.version, authzEpoch: authority.epoch, liveResync: true,
			budget: s.realtime.budget}
	} else {
		if traceSSEExits && trace != nil {
			trace.projectionStep("source")
		}
		liveIssue := !summaryRequest && authority.epoch != "" && s.store.BoundedMetadataEnabled() &&
			r.URL != nil && r.URL.Path == "/api/realtime/events" && !durableEventReplay(r.Context()) &&
			event.ID != "" && event.AggregateID != "" && (event.Type == "issue.updated" || event.Type == "comment.created")
		source, err = s.deliverySource(r.Context(), workspaceKey(r), event, authority, projectPolicy, liveIssue)
		if err == nil && liveIssue && source.version != authority.version {
			// Keep this viewer's grants and charge at least the original policy.
			if source.policy.Bytes() < policy.Bytes() {
				return EventFrame{}, true, errLiveEventSourceStale
			}
			access, err = access.ForSource(source.policy, source.authzEpoch)
		}
	}
	if err == nil {
		if traceSSEExits && trace != nil {
			trace.projectionStep("project")
		}
		frame, err = ProjectEvent(r.Context(), source, access)
	}
	if err == errProjectImageMissing || errors.Is(err, store.ErrEventSourceBudget) && (summaryRequest || source != nil) {
		if traceSSEExits && trace != nil {
			trace.projectionStep("fallback")
		}
		fallback := anonymousRealtimeEvent(event)
		if !summaryRequest {
			// Keep the last delivered cursor until the client has resynced.
			fallback = domain.RealtimeEvent{ID: idgen.New("resync_"), Type: "workspace.resync_required", CreatedAt: event.CreatedAt}
		}
		raw, encodeErr := json.Marshal(fallback)
		if encodeErr != nil {
			return EventFrame{}, true, encodeErr
		}
		frame = EventFrame{encoded: raw, id: fallback.ID, kind: fallback.Type, visible: true, noCursor: !summaryRequest}
		if summaryRequest {
			frame, encodeErr = summarizeEventFrame(r.Context(), s.realtime.budget, frame, access.AuthzEpoch)
		}
		frame.validate = access.Validate
		if encodeErr == nil {
			encodeErr = access.Validate(r.Context())
		}
		return frame, true, encodeErr
	}
	if errors.Is(err, errEventSourceUnsupported) || errors.Is(err, store.ErrEventSourceBudget) {
		return EventFrame{}, false, nil
	}
	if err != nil {
		return EventFrame{}, true, err
	}
	if summaryRequest && frame.Visible() && event.Type != "agent_task.replied" && event.Type != "workspace.resync_required" && event.Type != "connected" {
		if traceSSEExits && trace != nil {
			trace.projectionStep("summary")
		}
		summary, summaryErr := summarizeEventFrame(r.Context(), s.realtime.budget, frame, access.AuthzEpoch)
		if summaryErr != nil {
			frame.Close()
			return EventFrame{}, true, summaryErr
		}
		releaseSummary := summary.release
		sourceFrame := frame
		summary.release = func() {
			releaseSummary()
			sourceFrame.Close()
		}
		summary.validate = frame.validate
		frame = summary
	}
	if err == nil {
		if traceSSEExits && trace != nil {
			trace.projectionStep("validate")
		}
		err = frame.Validate(r.Context())
	}
	if err != nil {
		frame.Close()
	}
	return frame, true, err
}

func (s *server) validateEventProjection(ctx context.Context, source *EventSource, access store.EventAccess) error {
	if source.projectProof {
		return s.validateLiveProject(ctx, source, access)
	}
	if source.liveSnapshot {
		return s.validateLiveEpochAccess(ctx, access, source.version.WorkspaceID, source.authzEpoch)
	}
	authority, err := s.readEventAuthority(ctx, access.WorkspaceKey())
	if err != nil {
		return err
	}
	if source.liveResync {
		if authority.epoch == "" || authority.epoch != access.AuthzEpoch || authority.epoch != source.authzEpoch ||
			access.WorkspaceID != source.version.WorkspaceID || authority.version.WorkspaceID != access.WorkspaceID ||
			authority.version.Metadata < source.version.Metadata || authority.version.Issues < source.version.Issues {
			return errRealtimeProjectionStale
		}
		return access.CheckCredential()
	}
	if authority.epoch == "" {
		// Without journal authority, retain the original per-delivery policy
		// checks, including queued frames whose source revision has changed.
		if authority.version == source.version {
			return access.Validate(ctx)
		}
	} else if authority.epoch != access.AuthzEpoch || source.authzEpoch != "" && source.authzEpoch != authority.epoch {
		return errRealtimeProjectionStale
	} else if authority.version == source.version {
		return access.CheckCredential()
	}
	if source.liveImage && authority.epoch != "" && !durableEventReplay(ctx) {
		if authority.version.WorkspaceID != source.version.WorkspaceID || authority.version.Metadata < source.version.Metadata ||
			authority.version.Issues < source.version.Issues || access.WorkspaceID != source.version.WorkspaceID {
			return errRealtimeProjectionStale
		}
		return s.validateChangedProject(ctx, source, access)
	}
	current, err := s.eventSourceForAuthority(ctx, access.WorkspaceKey(), source.event, authority)
	if err != nil {
		return err
	}
	var fresh store.EventAccess
	if authority.epoch == "" {
		fresh, err = s.store.RefreshEventAccess(ctx, current.policy, access)
	} else {
		fresh, err = access.ForSource(current.policy, authority.epoch)
	}
	if err != nil {
		return err
	}
	if source.authorization != current.authorization || access.PermissionFingerprint() != fresh.PermissionFingerprint() {
		return errRealtimeProjectionStale
	}
	return fresh.Validate(ctx)
}

func (s *server) writeSharedEventFrame(w http.ResponseWriter, r *http.Request, event domain.RealtimeEvent) (bool, bool) {
	frame, handled, err := s.sharedEventFrameTraced(r, event, sseProjectionTrace(w))
	if !handled {
		return false, false
	}
	if err != nil {
		frame.Close()
		retry := writeRealtimeRetry(w, err)
		noteSSEExit(w, "shared", event.Type, err, retry)
		if retry {
			return true, false
		}
		slog.Warn("realtime projection stopped", "event_type", event.Type, "error_type", fmt.Sprintf("%T", err), "denied", errors.Is(err, store.ErrAuthForbidden), "stale", errors.Is(err, errRealtimeProjectionStale), "budget", errors.Is(err, store.ErrEventSourceBudget), "missing", errors.Is(err, sql.ErrNoRows))
		var typed *json.UnmarshalTypeError
		if errors.As(err, &typed) {
			slog.Warn("realtime record field type", "field", typed.Field, "expected", typed.Type.String())
		}
		return true, false
	}
	// sharedEventFrame just validated this delivery. Retained EventFrames keep
	// their live validator; this immediate write consumes only this proof.
	frame.validate = nil
	if sidechannel, _ := r.Context().Value(syncV2SidechannelKey{}).(bool); sidechannel {
		frame.noCursor = true
	} else if clearCursor, _ := r.Context().Value(lateClearCursorKey{}).(bool); clearCursor && !frame.noCursor {
		frame.clearCursor = true
	}
	ok := frame.WriteSSE(w, s.realtime.node) && flushRealtime(w)
	frame.Close()
	if traceSSEExits && !ok {
		noteSSEExit(w, "flush", event.Type, nil, false)
	}
	return true, ok
}

func liveResyncMarker(r *http.Request, event domain.RealtimeEvent) bool {
	session, _ := r.Context().Value(realtimeSessionKey{}).(*realtimeSession)
	return event.Type == "workspace.resync_required" && event.Seq == 0 && event.AggregateID == "" &&
		event.ClientID == "" && event.ActorID == "" && len(event.Payload) == 0 && session != nil &&
		r.URL != nil && r.URL.Path == "/api/realtime/events" && !durableEventReplay(r.Context())
}

func ordinaryProjectDelivery(r *http.Request, event domain.RealtimeEvent, summary bool) bool {
	return !summary && event.Type == "project.updated" && r.URL != nil && r.URL.Path == "/api/realtime/events"
}

func durableEventReplay(ctx context.Context) bool {
	// replayBudgetedPage suppresses the live subscriber cohort on this URL.
	replay, _ := ctx.Value(eventDeliverySuppressKey{}).(bool)
	return replay
}

func (s *server) eventSourceForAuthority(ctx context.Context, workspace string, event domain.RealtimeEvent, authority eventAuthority) (*EventSource, error) {
	return s.eventSourceForDelivery(ctx, workspace, event, authority, nil)
}

func (s *server) eventSourceForDelivery(ctx context.Context, workspace string, event domain.RealtimeEvent, authority eventAuthority, projectPolicy *store.EventPolicySource) (*EventSource, error) {
	return s.deliverySource(ctx, workspace, event, authority, projectPolicy, false)
}

func (s *server) deliverySource(ctx context.Context, workspace string, event domain.RealtimeEvent, authority eventAuthority, projectPolicy *store.EventPolicySource, liveIssue bool) (*EventSource, error) {
	if !s.store.RealtimeEpochsReady() {
		authority.epoch = ""
	}
	identity := &EventSource{event: event, version: authority.version, authzEpoch: authority.epoch}
	build := func() (*EventSource, error) {
		input := eventSourceBuildInput{epoch: authority.epoch, expected: &authority.version, projectPolicy: projectPolicy, liveIssue: liveIssue}
		return s.BuildEventSource(context.WithValue(ctx, eventSourceBuildKey{}, input), workspace, event)
	}
	if s.realtime != nil {
		key := identity.cacheKey()
		if projectPolicy != nil {
			if durableEventReplay(ctx) {
				key = "replay-project/" + key
			} else {
				key = "live-project/" + key
			}
		}
		return s.realtime.rules.sources.loadVersion(ctx, key, liveIssue, build)
	}
	return build()
}

func (s *server) sharedEventPolicy(ctx context.Context, workspace string, version store.EventSourceVersion) (*store.EventPolicySource, error) {
	key := fmt.Sprintf("p12:policy:%s:%d:%d", version.WorkspaceID, version.Metadata, version.Issues)
	build := func() (*EventSource, error) {
		if s.realtime != nil {
			release, err := acquireRealtimeWork(ctx, s.realtime.budget, 1<<20)
			if err != nil {
				return nil, err
			}
			defer release()
		}
		policy, err := s.store.ReadEventPolicySource(ctx, workspace, version)
		if err != nil {
			return nil, err
		}
		return &EventSource{kind: "policy", version: version, policy: policy, bytes: policy.Bytes()}, nil
	}
	var source *EventSource
	var err error
	if s.realtime != nil {
		source, err = s.realtime.rules.policies.load(ctx, key, build)
	} else {
		source, err = build()
	}
	if err != nil {
		return nil, err
	}
	return source.policy, nil
}

// syncAccessAttempts bounds how often resolveSyncAccess selects a new policy
// source after a metadata write raced the previous one.
const syncAccessAttempts = 3

// syncAccessSourceSelectedHook, when set (tests only), runs after
// resolveSyncAccess selected a policy source and before it resolves the
// principal's access from that source.
var syncAccessSourceSelectedHook func(ctx context.Context, attempt int)

// resolveSyncAccess resolves the principal against the current policy source.
// An unrelated metadata write that commits between selecting the source and
// resolving from it (store.ErrEventAccessStale) is a race, not a denial: each
// attempt reads current authority again, so membership, credential scope and
// the authorization epoch are always checked live. After syncAccessAttempts
// the stale error is returned for callers to answer as retryable.
func (s *server) resolveSyncAccess(r *http.Request) (store.EventAccess, error) {
	ctx, err := s.store.LiveEventContext(r.Context())
	if err != nil {
		return store.EventAccess{}, err
	}
	r = r.WithContext(ctx)
	var key *domain.APIKey
	if credential, ok := r.Context().Value(apiKeyContextKey{}).(domain.APIKey); ok {
		key = &credential
	}
	for attempt := 1; ; attempt++ {
		authority, err := s.readEventAuthority(r.Context(), workspaceKey(r))
		if err != nil {
			return store.EventAccess{}, err
		}
		policy, err := s.sharedEventPolicy(r.Context(), workspaceKey(r), authority.version)
		if err != nil {
			return store.EventAccess{}, err
		}
		if syncAccessSourceSelectedHook != nil {
			syncAccessSourceSelectedHook(r.Context(), attempt)
		}
		access, err := s.cachedEventAccess(r.Context(), policy, authority, authUser(r).ID, key)
		if !errors.Is(err, store.ErrEventAccessStale) || attempt == syncAccessAttempts || r.Context().Err() != nil {
			return access, err
		}
	}
}

func frameSequence(event domain.RealtimeEvent) string { return strconv.FormatInt(event.Seq, 10) }

// Keep the policy selected for this delivery. The project read binds the
// current canonical row, its fence and that policy epoch in one snapshot.
// Every consumer must still verify the fence at delivery.
func (s *server) buildChangedProject(ctx context.Context, workspace string, event domain.RealtimeEvent, input eventSourceBuildInput) (*EventSource, error) {
	if len(event.Payload) > 256<<10 {
		return nil, store.ErrEventSourceBudget
	}
	src := &EventSource{owner: s, kind: "pulse", event: event, version: *input.expected, authzEpoch: input.epoch, policy: input.projectPolicy, projectProof: true}
	src.event.Payload = slices.Clone(event.Payload)
	src.bytes = len(event.Payload)*2 + src.policy.Bytes() + 1024
	if s.realtime != nil {
		src.frames = &s.realtime.payloads
		src.budget = s.realtime.budget
	}
	ok, err := s.loadLiveProject(ctx, workspace, src)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errLiveEventSourceStale
	}
	return src.finishProjectProof()
}

func (src *EventSource) finishProjectProof() (*EventSource, error) {
	if src.bytes > eventSourceCacheBytes {
		return nil, store.ErrEventSourceBudget
	}
	src.cacheID = "project-proof/" + src.cacheKey() + "/" + src.recordVersion + src.projectReferenceKey()
	src.authorization = src.authorizationFingerprint()
	return src, nil
}
