package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
	"flow/api/internal/telemetry"
)

// Outbound webhooks follow the contract of the reference app's webhooks: every delivery
// is a signed POST (hex HMAC-SHA256 of the raw body in Flow-Signature, the
// send time in Flow-Timestamp and in the body's webhookTimestamp), the
// receiver has 5 seconds to answer with a 2xx status, and a failed delivery
// is retried after 1 minute, 1 hour and 6 hours. Deliveries are rows in the
// webhook_deliveries table (see store/webhook_deliveries.go), so retries
// survive restarts and any instance can deliver them.

const (
	webhookFailureRetention = 50
	webhookDeliveryTimeout  = 5 * time.Second
	webhookDeliveryLease    = time.Minute
	// A webhook whose deliveries keep failing for this long (with no
	// successful delivery in between) is disabled when another delivery
	// exhausts its retries.
	webhookDisableAfter    = 24 * time.Hour
	webhookDeliveryHistory = 30 * 24 * time.Hour
	webhookUserAgent       = "Flow-Webhook"
)

func webhookMaxAttempts() int { return len(domain.WebhookRetrySchedule) + 1 }

// Immediate first attempts run on a bounded pool; deliveries that do not get
// a slot are picked up by the delivery scheduler a few seconds later.
var (
	webhookDeliverySlots = make(chan struct{}, 16)
	webhookLastPrune     atomic.Int64
)

// webhookResourceTypes are the resource types a webhook can subscribe to,
// with the payload type name each one delivers.
var webhookResourceTypes = []struct{ ID, Type string }{
	{"issues", "Issue"},
	{"comments", "Comment"},
	{"attachments", "Attachment"},
	{"labels", "IssueLabel"},
	{"reactions", "Reaction"},
	{"projects", "Project"},
	{"project_updates", "ProjectUpdate"},
	{"milestones", "ProjectMilestone"},
	{"documents", "Document"},
	{"initiatives", "Initiative"},
	{"initiative_updates", "InitiativeUpdate"},
	{"cycles", "Cycle"},
	{"customers", "Customer"},
	{"customer_requests", "CustomerNeed"},
	{"users", "User"},
	{"issue_sla", "IssueSLA"},
	{"releases", "Release"},
	{"release_notes", "ReleaseNote"},
	{"relations", "IssueRelation"},
	// Application lifecycle and agent events (application webhooks).
	{"oauth_app", "OAuthApp"},
	{"permission_changes", "PermissionChange"},
	{"app_user_notifications", "AppUserNotification"},
	{"agent_session_events", "AgentSessionEvent"},
}

// workspaceWebhookResourceTypes are accepted on workspace webhooks; the
// application-only types are accepted on application webhooks.
var applicationOnlyWebhookResourceTypes = []string{"oauth_app", "permission_changes", "app_user_notifications", "agent_session_events"}

func webhookTypeName(resource string) string {
	for _, item := range webhookResourceTypes {
		if item.ID == resource {
			return item.Type
		}
	}
	return ""
}

// canonicalWebhookResourceType accepts Flow ids ("issues") and payload type
// names ("Issue", "IssueLabel"), as the reference app's webhookCreate does.
func canonicalWebhookResourceType(value string) (string, bool) {
	value = strings.TrimSpace(value)
	for _, item := range webhookResourceTypes {
		if strings.EqualFold(item.ID, value) || strings.EqualFold(item.Type, value) {
			return item.ID, true
		}
	}
	switch strings.ToLower(value) {
	case "customerneed", "customer_needs", "customerrequest":
		return "customer_requests", true
	case "projectmilestone", "project_milestones":
		return "milestones", true
	case "agentsession", "agent_sessions":
		return "agent_session_events", true
	case "inbox", "inbox_notifications":
		return "app_user_notifications", true
	case "oauthauthorization", "oauth_authorization", "oauthapprevoked":
		return "oauth_app", true
	}
	return "", false
}

type webhookActor struct {
	ID    string `json:"id"`
	Type  string `json:"type"`
	Name  string `json:"name"`
	Email string `json:"email,omitempty"`
	URL   string `json:"url,omitempty"`
}

// legacyWebhookEnvelope is the version 1 body, kept for webhooks created
// before signing; the actor, url, updatedFrom, organizationId, webhookId and
// eventType fields were added without changing existing ones.
type legacyWebhookEnvelope struct {
	ID             string          `json:"id"`
	Type           string          `json:"type"`
	Action         string          `json:"action"`
	Data           json.RawMessage `json:"data"`
	PreviousValues json.RawMessage `json:"previousValues,omitempty"`
	CreatedAt      string          `json:"createdAt"`
	Actor          *webhookActor   `json:"actor"`
	URL            string          `json:"url,omitempty"`
	UpdatedFrom    json.RawMessage `json:"updatedFrom,omitempty"`
	OrganizationID string          `json:"organizationId"`
	WebhookID      string          `json:"webhookId"`
	EventType      string          `json:"eventType"`
}

// flowWebhookEnvelope is the minimal envelope used by failure records.
type flowWebhookEnvelope struct {
	OrganizationID string `json:"organizationId"`
	ID             string `json:"id"`
	Type           string `json:"type"`
	Action         string `json:"action"`
}

// webhookEvent is a classified domain event ready to be delivered.
type webhookEvent struct {
	resource      string // Flow resource type ("issues")
	legacy        string // version 1 resource type
	action        string // create | update | remove, or an event-specific action
	eventType     string // Flow domain event ("issue.updated")
	eventID       string
	createdAt     time.Time
	actor         *webhookActor
	data          json.RawMessage
	url           string
	updated       json.RawMessage
	teamIDs       []string
	publicTeamIDs []string
	extra         map[string]any
	payload       json.RawMessage // raw mutation input (version 1 data)
	previous      json.RawMessage
	// version1Only marks an event whose subject cannot be described by the
	// current envelope (a reordering of milestones); only legacy webhooks get it.
	version1Only bool
	// version2Only marks events that legacy webhooks never receive.
	version2Only bool
	// noVersion1URL keeps `url` out of version 1 bodies of nested entity
	// events, which never carried one.
	noVersion1URL bool
	metadataErr   error
}

type webhookDeliveryReadKey struct{}

type webhookDeliveryReadOwner struct {
	reads []*store.WebhookDeliveryRead
}

func (owner *webhookDeliveryReadOwner) Close() {
	for _, read := range owner.reads {
		read.Close()
	}
	owner.reads = nil
}

// classifyWebhookEvent maps a Flow domain event to the webhook resource type
// and the normalised action. Internal events (collaboration sync, drafts,
// suggestions, reminders) return "".
func classifyWebhookEvent(eventType string) (string, string) {
	index := strings.IndexByte(eventType, '.')
	if index < 0 {
		return "", ""
	}
	prefix, verb := eventType[:index], eventType[index+1:]
	if strings.HasSuffix(verb, "reaction_toggled") {
		return "reactions", "create"
	}
	if strings.Contains(verb, "thread_subscription") || strings.Contains(verb, "reminder_created") || strings.HasPrefix(verb, "draft_") ||
		strings.HasPrefix(verb, "suggestion") || slices.Contains([]string{"awareness", "join", "sync", "update", "conflict", "readonly", "preview_ready", "calendar_token_requested", "batch_updated"}, verb) {
		return "", ""
	}
	normal := func(verb string) string {
		switch {
		case verb == "created" || verb == "imported" || verb == "created_from_ask" || verb == "posted" || verb == "added" || verb == "commented":
			return "create"
		case verb == "deleted" || verb == "removed" || verb == "purged":
			return "remove"
		default:
			return "update"
		}
	}
	switch prefix {
	case "workspace_member":
		if verb == "suspended" || verb == "resumed" || verb == "removed" {
			return "users", normal(verb)
		}
		return "", ""
	case "issue":
		switch verb {
		case "relation_added":
			return "relations", "create"
		case "relation_removed":
			return "relations", "remove"
		case "sla_breached":
			return "", ""
		}
		return "issues", normal(verb)
	case "comment":
		return "comments", normal(verb)
	case "attachment":
		return "attachments", normal(verb)
	case "document":
		if after, ok := strings.CutPrefix(verb, "comment_"); ok {
			return "comments", normal(after)
		}
		if strings.HasPrefix(verb, "permission") || strings.HasPrefix(verb, "subscriber") || strings.HasPrefix(verb, "attachment") || verb == "restored" || verb == "revision_restored" || verb == "revision_imported" {
			return "documents", "update"
		}
		return "documents", normal(verb)
	case "project":
		switch {
		case strings.HasPrefix(verb, "update_"):
			after := strings.TrimPrefix(verb, "update_")
			if after == "commented" {
				return "comments", "create"
			}
			if strings.HasPrefix(after, "attachment") {
				return "project_updates", "update"
			}
			return "project_updates", normal(after)
		case strings.HasPrefix(verb, "milestone_"):
			return "milestones", normal(strings.TrimPrefix(verb, "milestone_"))
		case verb == "milestones_reordered":
			return "milestones", "update"
		case verb == "commented":
			return "comments", "create"
		case strings.HasPrefix(verb, "comment_"):
			after := strings.TrimPrefix(verb, "comment_")
			if strings.HasPrefix(after, "attachment") {
				return "comments", "update"
			}
			return "comments", normal(after)
		case verb == "created" || verb == "deleted":
			return "projects", normal(verb)
		}
		return "projects", "update"
	case "initiative":
		switch {
		case strings.HasPrefix(verb, "update_"):
			after := strings.TrimPrefix(verb, "update_")
			if after == "commented" {
				return "comments", "create"
			}
			if strings.HasPrefix(after, "attachment") {
				return "initiative_updates", "update"
			}
			return "initiative_updates", normal(after)
		case verb == "commented":
			return "comments", "create"
		case strings.HasPrefix(verb, "comment_"):
			return "comments", normal(strings.TrimPrefix(verb, "comment_"))
		case verb == "created" || verb == "deleted":
			return "initiatives", normal(verb)
		}
		return "initiatives", "update"
	case "cycle":
		if verb == "created" {
			return "cycles", "create"
		}
		if verb == "deleted" || verb == "team_cycles_deleted" {
			return "cycles", "remove"
		}
		return "cycles", "update"
	case "label":
		if verb == "merged" || verb == "moved_to_teams" {
			return "labels", "update"
		}
		return "labels", normal(verb)
	case "user", "member":
		return "users", normal(verb)
	case "customer":
		if verb == "merged" {
			return "customers", "update"
		}
		return "customers", normal(verb)
	case "customer_request":
		if strings.HasPrefix(verb, "attachment") {
			return "customer_requests", "update"
		}
		return "customer_requests", normal(verb)
	case "release":
		if after, ok := strings.CutPrefix(verb, "note_"); ok {
			return "release_notes", normal(after)
		}
		if strings.HasPrefix(verb, "ci_") {
			return "releases", "update"
		}
		return "releases", normal(verb)
	case "milestone":
		return "milestones", normal(verb)
	case "relation":
		return "relations", normal(verb)
	}
	return "", ""
}

// legacyWebhookResourceType is the version 1 mapping: by event prefix.
func legacyWebhookResourceType(eventType string) string {
	switch {
	case strings.HasPrefix(eventType, "issue."):
		return "issues"
	case strings.HasPrefix(eventType, "comment."):
		return "comments"
	case strings.HasPrefix(eventType, "attachment."):
		return "attachments"
	case strings.HasPrefix(eventType, "document."):
		return "documents"
	case strings.HasPrefix(eventType, "project.update_"):
		return "project_updates"
	case strings.HasPrefix(eventType, "project."):
		return "projects"
	case strings.HasPrefix(eventType, "cycle."):
		return "cycles"
	case strings.HasPrefix(eventType, "label."):
		return "labels"
	case strings.HasPrefix(eventType, "user."), strings.HasPrefix(eventType, "member."):
		return "users"
	case strings.HasPrefix(eventType, "initiative."):
		return "initiatives"
	case strings.HasPrefix(eventType, "customer_request."):
		return "customer_requests"
	case strings.HasPrefix(eventType, "customer."):
		return "customers"
	case strings.HasPrefix(eventType, "release."):
		return "releases"
	case strings.HasPrefix(eventType, "milestone."):
		return "milestones"
	case strings.HasPrefix(eventType, "relation."):
		return "relations"
	default:
		return ""
	}
}

// webhookResourceType is kept for callers that only need the version 1 type.
func webhookResourceType(eventType string) string { return legacyWebhookResourceType(eventType) }

func webhookAction(eventType string) string {
	if index := strings.IndexByte(eventType, '.'); index >= 0 && index+1 < len(eventType) {
		return eventType[index+1:]
	}
	return eventType
}

func webhookPayloadVersion(webhook domain.Webhook) int {
	if webhook.PayloadVersion <= 1 {
		return 1
	}
	return webhook.PayloadVersion
}

func webhookResourceTypeAllowed(webhook domain.Webhook, resourceType string) bool {
	if resourceType == "" {
		return false
	}
	if len(webhook.ResourceTypes) == 0 {
		return !slices.Contains(applicationOnlyWebhookResourceTypes, resourceType)
	}
	return containsString(webhook.ResourceTypes, resourceType)
}

// webhookMatches reports whether a webhook subscribes to the event.
func webhookMatches(webhook domain.Webhook, event webhookEvent) bool {
	if webhookPayloadVersion(webhook) == 1 {
		// Version 1 keeps its subscriptions by event prefix, and receives the
		// event types it could not receive before (reactions, SLAs).
		if event.legacy != "" && event.resource != "reactions" {
			return webhookResourceTypeAllowed(webhook, event.legacy)
		}
	}
	return webhookResourceTypeAllowed(webhook, event.resource)
}

func (s *server) appBaseURL() string {
	origin := strings.TrimSpace(s.allowedOrigin)
	if origin == "*" {
		origin = ""
	}
	return strings.TrimRight(firstNonEmpty(origin, os.Getenv("FLOW_APP_URL")), "/")
}

// dispatchAssignmentEvent tells applications of issues they gain or lose.
func (s *server) dispatchAssignmentEvent(ctx context.Context, e *routedEvent) error {
	if !strings.HasPrefix(e.event.Type, "issue.") || len(e.event.PreviousValues) == 0 {
		return nil
	}
	return s.dispatchAppAssignmentNotifications(ctx, e.workspace, e.event, snapshotEntity(e.event))
}

func (s *server) dispatchWebhookEvent(ctx context.Context, e *routedEvent) error {
	workspace, event := e.workspace, e.event
	if !e.prepared {
		e.prepared = true
		if changes, members := applicationWebhookLifecycleEvent(event.Type); changes {
			s.queueApplicationWebhookReconcile(workspace, members)
		}
	}
	resource, action := classifyWebhookEvent(event.Type)
	legacy := legacyWebhookResourceType(event.Type)
	if resource == "" && legacy == "" {
		return nil
	}
	// The first attempt runs before the mutation is answered: check the
	// (small) webhook list before reading anything else.
	var hooks domain.Bootstrap
	var ok bool
	if s.store.BoundedMetadataEnabled() {
		owner := &webhookDeliveryReadOwner{}
		defer owner.Close()
		ctx = context.WithValue(ctx, webhookDeliveryReadKey{}, owner)
		var closeOutputs func()
		ctx, closeOutputs = beginMetadataOutputReads(ctx)
		defer closeOutputs()
		read, found, err := s.store.BeginWebhookDeliveryRead(ctx, workspace, true)
		if err != nil {
			return fmt.Errorf("routing: %w", err)
		}
		ok = found
		if found {
			owner.reads = append(owner.reads, read)
			hooks = read.Data
		}
	} else {
		hooks, ok = s.store.WorkspaceMetadataFields(workspace, "webhooks")
	}
	if !ok || !slices.ContainsFunc(hooks.Webhooks, func(webhook domain.Webhook) bool {
		return !webhook.AuditLog && webhook.Enabled && webhook.URL != "" && webhookMatches(webhook, webhookEvent{resource: resource, legacy: legacy})
	}) {
		return nil
	}
	classified := s.describeWebhookEvent(ctx, workspace, event, resource, action, legacy)
	if err := s.enqueueWebhookEvent(ctx, workspace, hooks.Webhooks, classified); err != nil {
		return err
	}
	if event.Type == "project.milestones_reordered" {
		if parent := snapshotEntity(event); parent != nil {
			var metadata domain.Bootstrap
			var read *store.WebhookDeliveryRead
			if s.store.BoundedMetadataEnabled() {
				var err error
				read, ok, err = s.store.BeginWebhookDeliveryRead(ctx, workspace, false)
				if err != nil {
					return fmt.Errorf("milestone identity: %w", err)
				}
				if ok {
					metadata = read.Data
				}
			} else {
				metadata, _ = s.store.WorkspaceMetadataFields(workspace, "users")
			}
			root := s.appBaseURL() + "/" + url.PathEscape(metadata.Workspace.URLKey)
			if read != nil {
				read.Close()
			}
			if s.appBaseURL() == "" {
				root = ""
			}
			for _, moved := range s.describeMilestoneReorder(event, classified, parent, root) {
				if err := s.enqueueWebhookEvent(ctx, workspace, hooks.Webhooks, moved); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// enqueueWebhookEvent queues the event for every matching webhook and starts
// the first attempts.
func (s *server) enqueueWebhookEvent(ctx context.Context, workspace string, hooks []domain.Webhook, event webhookEvent) error {
	if event.metadataErr != nil {
		return fmt.Errorf("event metadata: %w", event.metadataErr)
	}
	var full *domain.Bootstrap
	var aggregate *store.WebhookAggregateRead
	aggregateLoaded := false
	var metadata domain.Bootstrap
	if s.store.BoundedMetadataEnabled() {
		read, found, err := s.store.BeginWebhookDeliveryRead(ctx, workspace, false)
		if err != nil {
			return fmt.Errorf("organization identity: %w", err)
		}
		if found {
			defer read.Close()
			metadata = read.Data
		}
	} else {
		metadata, _ = s.store.WorkspaceMetadataFields(workspace, "users")
	}
	organizationID := metadata.Workspace.ID
	for _, webhook := range hooks {
		if webhook.AuditLog || !webhook.Enabled || webhook.URL == "" || !webhookMatches(webhook, event) {
			continue
		}
		if event.version1Only && webhookPayloadVersion(webhook) != 1 || event.version2Only && webhookPayloadVersion(webhook) == 1 {
			continue
		}
		if webhook.TeamScoped() {
			allowed := false
			if len(event.teamIDs) > 0 {
				allowed = slices.ContainsFunc(event.teamIDs, func(id string) bool { return containsString(webhook.TeamIDs, id) })
			} else {
				if s.store.BoundedMetadataEnabled() {
					if !aggregateLoaded {
						var err error
						aggregate, _, err = s.store.BeginWebhookAggregateRead(ctx, workspace)
						if err != nil {
							return fmt.Errorf("team routing: %w", err)
						}
						aggregateLoaded = true
						if aggregate != nil {
							defer aggregate.Close()
						}
					}
					var err error
					allowed, err = boundedWebhookTeamAllowed(ctx, webhook, event.payload, aggregate, event.eventID)
					if err != nil {
						return fmt.Errorf("team routing: %w", err)
					}
				} else {
					if full == nil {
						data, _ := s.store.WorkspaceMetadata(workspace)
						full = &data
					}
					allowed = webhookTeamAllowed(webhook, event.payload, *full, event.eventID)
				}
			}
			if !allowed {
				continue
			}
		}
		body, err := webhookEnvelopeBody(webhook, organizationID, event)
		if err != nil {
			log.Printf("Flow webhook envelope id=%s event=%s: %v", webhook.ID, event.eventType, err)
			continue
		}
		teams := event.publicTeamIDs
		if webhook.ManagedBy == "application" && len(event.teamIDs) > 0 {
			// The teams that admitted the event above, for the check of each attempt.
			teams = event.teamIDs
		}
		if err := s.queueWebhookDelivery(ctx, workspace, webhook, domain.WebhookDelivery{
			ID: webhookDeliveryID(webhook.ID, event.eventID), Kind: domain.WebhookDeliveryKindEvent, EventID: event.eventID,
			EventType: webhookTypeName(event.resource), Action: event.action, Payload: body, PublicTeamIDs: teams,
		}); err != nil {
			return err
		}
	}
	return nil
}

func boundedWebhookTeamAllowed(ctx context.Context, webhook domain.Webhook, payload json.RawMessage, read *store.WebhookAggregateRead, eventID string) (bool, error) {
	if !webhook.TeamScoped() {
		return true, nil
	}
	if len(webhook.TeamIDs) == 0 {
		return false, nil
	}
	var value map[string]any
	if json.Unmarshal(payload, &value) == nil {
		if teamID, ok := value["teamId"].(string); ok {
			return containsString(webhook.TeamIDs, teamID), nil
		}
		if teamIDs, ok := value["teamIds"].([]any); ok {
			for _, value := range teamIDs {
				if id, ok := value.(string); ok && containsString(webhook.TeamIDs, id) {
					return true, nil
				}
			}
		}
	}
	if read == nil || eventID == "" {
		return false, nil
	}
	return read.TeamsAllowed(ctx, eventID, webhook.TeamIDs)
}

func retryWebhookDelivery(ctx context.Context, id string) {
	if pass, _ := ctx.Value(webhookPassKey{}).(*webhookPass); pass != nil && (pass.only == nil || pass.only[id]) {
		if pass.retry == nil {
			pass.retry = make(map[string]bool)
		}
		pass.retry[id] = true
	}
}

// queueWebhookDelivery fills the delivery from the webhook, stores it and
// starts its first attempt. Return work contention to the event router.
func (s *server) queueWebhookDelivery(ctx context.Context, workspace string, webhook domain.Webhook, delivery domain.WebhookDelivery) error {
	pass, _ := ctx.Value(webhookPassKey{}).(*webhookPass)
	if pass != nil && pass.only != nil && !pass.only[delivery.ID] {
		return nil
	}
	if delivery.Kind == domain.WebhookDeliveryKindEvent {
		if webhook.PublicTeamsOnly() {
			public, err := s.store.WebhookTeamsArePublic(ctx, workspace, delivery.PublicTeamIDs)
			if err != nil {
				retryWebhookDelivery(ctx, delivery.ID)
				return nil
			}
			if !public {
				return nil
			}
		} else if webhook.AuditLog {
			delivery.PublicTeamIDs = nil
		}
	}
	delivery.WorkspaceKey, delivery.WebhookID, delivery.URL = workspace, webhook.ID, webhook.URL
	if kind, _ := canonicalWebhookResourceType(delivery.EventType); kind == "cycles" {
		if err := s.projectWebhookDelivery(ctx, &delivery); err != nil {
			if store.MetadataWorkContended(err) {
				return err
			}
			retryWebhookDelivery(ctx, delivery.ID)
			return nil
		}
	}
	if delivery.SecretRef == "" {
		delivery.SecretRef = webhookSecretRef(webhook)
	}
	if delivery.MaxAttempts == 0 {
		delivery.MaxAttempts = webhookMaxAttempts()
	}
	inserted, err := s.store.EnqueueWebhookDelivery(ctx, delivery)
	if err != nil {
		log.Printf("Flow webhook enqueue id=%s event=%s: %v", webhook.ID, delivery.EventID, err)
		// Finish the other receivers before returning the refused IDs to the router.
		if pass != nil && (storeReadRetryAfter(err) > 0 || store.IsDatabaseLockConflict(err) ||
			errors.Is(err, store.ErrConcurrentWrite) || store.MayHaveCommitted(err)) {
			retryWebhookDelivery(ctx, delivery.ID)
		}
		return nil
	}
	if inserted {
		s.kickWebhookDelivery(delivery.ID)
	}
	return nil
}

func webhookSecretRef(webhook domain.Webhook) string {
	if webhook.ManagedBy == "application" && webhook.ApplicationClientID != "" {
		return store.ApplicationWebhookSecretRef(webhook.ApplicationClientID)
	}
	return store.WebhookSecretRef(webhook.ID)
}

// webhookDeliveryID is stable per webhook and event, which makes enqueueing
// idempotent across instances and repeated sweeps.
func webhookDeliveryID(webhookID, eventKey string) string {
	sum := sha256.Sum256([]byte(webhookID + "\x00" + eventKey))
	return "whd_" + hex.EncodeToString(sum[:16])
}

func legacyEventURL(event webhookEvent) string {
	if event.noVersion1URL {
		return ""
	}
	return event.url
}

func webhookEnvelopeBody(webhook domain.Webhook, organizationID string, event webhookEvent) (json.RawMessage, error) {
	createdAt := event.createdAt.UTC().Format("2006-01-02T15:04:05.000Z07:00")
	if webhookPayloadVersion(webhook) == 1 && event.legacy != "" && event.resource != "reactions" {
		data := event.payload
		if len(data) == 0 {
			data = json.RawMessage(`null`)
		}
		return json.Marshal(legacyWebhookEnvelope{
			ID: event.eventID, Type: event.legacy, Action: webhookAction(event.eventType), Data: data, PreviousValues: event.previous,
			CreatedAt: event.createdAt.UTC().Format("2006-01-02T15:04:05.999999999Z07:00"), Actor: event.actor, URL: legacyEventURL(event),
			UpdatedFrom: event.updated, OrganizationID: organizationID, WebhookID: webhook.ID, EventType: event.eventType,
		})
	}
	data := event.data
	if len(data) == 0 {
		data = json.RawMessage(`null`)
	}
	body := map[string]any{
		"action": event.action, "type": webhookTypeName(event.resource), "actor": event.actor, "createdAt": createdAt, "data": data,
		"organizationId": organizationID, "webhookId": webhook.ID, "eventId": event.eventID,
	}
	if event.eventType != "" {
		body["eventType"] = event.eventType
	}
	if event.url != "" {
		body["url"] = event.url
	}
	if len(event.updated) > 0 && event.action == "update" {
		body["updatedFrom"] = event.updated
	}
	for key, value := range event.extra {
		body[key] = value
	}
	return json.Marshal(body)
}

// describeWebhookEvent builds the subject entity, URL, actor and teams.
func (s *server) describeWebhookEvent(ctx context.Context, workspace string, event domain.DomainEvent, resource, action, legacy string) webhookEvent {
	// Snapshots and previous values name offloaded bodies (older document
	// versions, long agent replies); deliveries carry them whole.
	if loaded, err := s.store.LoadOffloadedJSON(ctx, workspace, event.Snapshot); err == nil {
		event.Snapshot = loaded
	} else {
		return webhookEvent{metadataErr: errors.Join(store.ErrEventReceiversUnavailable, err)}
	}
	if loaded, err := s.store.LoadOffloadedJSON(ctx, workspace, event.PreviousValues); err == nil {
		event.PreviousValues = loaded
	} else {
		return webhookEvent{metadataErr: errors.Join(store.ErrEventReceiversUnavailable, err)}
	}
	result := webhookEvent{resource: resource, legacy: legacy, action: action, eventType: event.Type, eventID: event.ID, createdAt: event.CreatedAt, payload: withoutRealtimeOnlyFields(event.Type, event.Payload), previous: event.PreviousValues, updated: event.PreviousValues}
	if result.createdAt.IsZero() {
		result.createdAt = time.Now().UTC()
	}
	var metadata domain.Bootstrap
	if s.store.BoundedMetadataEnabled() {
		owner, _ := ctx.Value(webhookDeliveryReadKey{}).(*webhookDeliveryReadOwner)
		if owner == nil {
			result.metadataErr = store.ErrBoundedMetadataCoverage
			return result
		}
		read, found, err := s.store.BeginWebhookDeliveryRead(ctx, workspace, false)
		if err != nil {
			result.metadataErr = err
			return result
		}
		if found {
			fullSubject := strings.HasPrefix(event.Type, "workspace_member.") && resource == "users"
			if err := read.LoadUsers(ctx, event.ActorID, event.AggregateID, fullSubject); err != nil {
				read.Close()
				result.metadataErr = err
				return result
			}
			owner.reads = append(owner.reads, read)
			metadata = read.Data
		}
	} else {
		metadata, _ = s.store.WorkspaceMetadataFields(workspace, "users")
	}
	base := s.appBaseURL()
	root := base + "/" + url.PathEscape(metadata.Workspace.URLKey)
	result.actor = webhookActorFor(metadata.Users, event.ActorID, root)
	var input map[string]any
	_ = json.Unmarshal(event.Payload, &input)
	delete(input, "deletedScope")
	delete(input, "deletedLabelScopes")
	var entity map[string]any
	deleted := false
	if len(event.Snapshot) > 0 {
		var snapshot struct {
			Entity  json.RawMessage `json:"entity"`
			Deleted bool            `json:"deleted"`
		}
		if json.Unmarshal(event.Snapshot, &snapshot) == nil {
			_ = json.Unmarshal(snapshot.Entity, &entity)
			deleted = snapshot.Deleted
		}
	}
	if entity == nil && len(event.PreviousValues) > 0 && action == "remove" {
		_ = json.Unmarshal(event.PreviousValues, &entity)
	}
	var issue *domain.Issue
	loadIssue := func(id string) *domain.Issue {
		if issue != nil || id == "" {
			return issue
		}
		if record, err := s.store.IssueRecord(ctx, workspace, id); err == nil {
			issue = &record
		} else if !errors.Is(err, sql.ErrNoRows) {
			result.metadataErr = errors.Join(store.ErrEventReceiversUnavailable, err)
		}
		return issue
	}
	issueURL := func(item *domain.Issue) string {
		if item == nil || base == "" {
			return ""
		}
		return root + "/issue/" + url.PathEscape(item.Identifier) + "/" + url.PathEscape(routeSlug(item.Title))
	}
	activityValue := func(issueID, key string) string {
		activities, err := s.store.RecentResourceActivities(ctx, workspace, issueID, 10)
		if err != nil {
			result.metadataErr = errors.Join(store.ErrEventReceiversUnavailable, err)
			return ""
		}
		for _, activity := range activities {
			if activity.Type == event.Type && activity.Metadata[key] != "" {
				return activity.Metadata[key]
			}
		}
		return ""
	}
	setData := func(value any) {
		if raw, err := json.Marshal(value); err == nil {
			result.data = raw
		}
	}
	switch {
	case strings.HasPrefix(event.Type, "workspace_member.") && resource == "users":
		member := map[string]any{"id": event.AggregateID}
		for _, user := range metadata.Users {
			if user.ID == event.AggregateID {
				raw, _ := json.Marshal(user)
				_ = json.Unmarshal(raw, &member)
				break
			}
		}
		member["userId"], member["status"] = event.AggregateID, input["status"]
		member["active"] = input["status"] == "active"
		setData(member)
		result.url = webhookEntityURL(root, resource, member)
	case resource == "reactions":
		emoji, _ := input["emoji"].(string)
		data := map[string]any{"emoji": emoji, "userId": event.ActorID}
		owner := strings.TrimSuffix(strings.TrimSuffix(event.Type, "reaction_toggled"), "_")
		switch owner {
		case "issue":
			data["issueId"] = event.AggregateID
		case "comment":
			data["issueId"] = event.AggregateID
			if id, _ := input["commentId"].(string); id != "" {
				data["commentId"] = id
			}
		case "project.update":
			data["projectUpdateId"], data["projectId"] = input["updateId"], event.AggregateID
		case "initiative.update":
			data["initiativeUpdateId"], data["initiativeId"] = input["updateId"], event.AggregateID
		default:
			data["parentType"], data["parentId"] = owner, event.AggregateID
			if id, _ := input["commentId"].(string); id != "" {
				data["commentId"] = id
			}
		}
		key := event.AggregateID
		if id, _ := data["commentId"].(string); id != "" {
			key = id
		}
		data["id"] = key + ":" + emoji + ":" + event.ActorID
		if added, ok := input["added"].(bool); ok && !added {
			result.action = "remove"
		}
		if strings.HasPrefix(event.Type, "issue.") || strings.HasPrefix(event.Type, "comment.") {
			if item := loadIssue(event.AggregateID); item != nil {
				result.teamIDs, result.url = []string{item.Team.ID}, issueURL(item)
			}
		}
		setData(data)
	case resource == "issues" || strings.HasPrefix(event.Type, "issue.") && resource != "reactions" && resource != "relations":
		if entity != nil && entity["identifier"] != nil {
			if _, err := s.projectWebhookIssueLabels(ctx, workspace, entity); err != nil {
				result.metadataErr = err
				return result
			}
			setData(entity)
			if team, ok := entity["team"].(map[string]any); ok {
				if id, _ := team["id"].(string); id != "" {
					result.teamIDs = []string{id}
				}
			}
			if identifier, _ := entity["identifier"].(string); identifier != "" && base != "" {
				title, _ := entity["title"].(string)
				result.url = root + "/issue/" + url.PathEscape(identifier) + "/" + url.PathEscape(routeSlug(title))
			}
		} else if item := loadIssue(event.AggregateID); item != nil {
			setData(item)
			result.teamIDs, result.url = []string{item.Team.ID}, issueURL(item)
		}
	case strings.HasPrefix(event.Type, "comment."):
		item := loadIssue(event.AggregateID)
		commentID, _ := input["commentId"].(string)
		if commentID == "" {
			commentID = activityValue(event.AggregateID, "commentId")
		}
		data := map[string]any{"id": commentID, "issueId": event.AggregateID}
		if commentID != "" && action != "remove" {
			if comment, err := s.store.ResourceComment(ctx, workspace, event.AggregateID, commentID); err == nil {
				if raw, err := json.Marshal(comment); err == nil {
					_ = json.Unmarshal(raw, &data)
				}
				data["issueId"], data["userId"] = event.AggregateID, comment.User.ID
			} else if !errors.Is(err, sql.ErrNoRows) {
				result.metadataErr = errors.Join(store.ErrEventReceiversUnavailable, err)
			}
		}
		setData(data)
		if item != nil {
			result.teamIDs = []string{item.Team.ID}
			if result.url = issueURL(item); result.url != "" && commentID != "" {
				result.url += "#comment-" + commentID
			}
		}
	case strings.HasPrefix(event.Type, "attachment."):
		item := loadIssue(event.AggregateID)
		attachmentID, _ := input["attachmentId"].(string)
		if attachmentID == "" {
			attachmentID = activityValue(event.AggregateID, "attachmentId")
		}
		data := map[string]any{"id": attachmentID, "issueId": event.AggregateID}
		if item != nil {
			for _, attachment := range item.Attachments {
				if attachment.ID == attachmentID {
					if raw, err := json.Marshal(attachment); err == nil {
						_ = json.Unmarshal(raw, &data)
					}
					data["issueId"] = event.AggregateID
				}
			}
			result.teamIDs, result.url = []string{item.Team.ID}, issueURL(item)
		}
		setData(data)
	case resource == "relations":
		data := map[string]any{}
		for key, value := range input {
			data[key] = value
		}
		if strings.HasPrefix(event.Type, "issue.") {
			data["issueId"] = event.AggregateID
			if item := loadIssue(event.AggregateID); item != nil {
				result.teamIDs, result.url = []string{item.Team.ID}, issueURL(item)
			}
		}
		setData(data)
	case resource == "project_updates" || resource == "milestones" || resource == "initiative_updates":
		// The nested entity is the subject; its project or initiative gives
		// the teams and the page.
		if entity != nil {
			result.teamIDs = webhookEntityTeams(entity)
		} else {
			result.teamIDs = webhookEntityTeams(input)
		}
		result.noVersion1URL = true
		child, found, stripped := webhookChildOf(event.Payload)
		result.payload = stripped
		var childEntity map[string]any
		if found && entity != nil {
			var err error
			childEntity, result.url, err = s.webhookChildEntity(ctx, workspace, event, resource, child, entity, root)
			if err != nil {
				result.metadataErr = err
				return result
			}
		}
		if childEntity == nil {
			result.version1Only = true
		} else {
			setData(childEntity)
		}
		if base == "" {
			result.url = ""
		}
	default:
		if entity != nil {
			setData(entity)
			result.teamIDs = webhookEntityTeams(entity)
			result.url = webhookEntityURL(root, resource, entity)
		} else {
			setData(input)
			result.teamIDs = webhookEntityTeams(input)
		}
		if base == "" {
			result.url = ""
		}
	}
	if deleted && result.action == "update" {
		result.action = "remove"
	}
	var err error
	if result.publicTeamIDs, err = s.webhookEventTeamScope(ctx, workspace, event, result.teamIDs, input, entity); err != nil {
		result.metadataErr = errors.Join(store.ErrEventReceiversUnavailable, err)
	}
	return result
}

func (s *server) projectWebhookIssueLabels(ctx context.Context, workspace string, entity map[string]any) (bool, error) {
	var refs struct {
		Labels            []domain.IssueLabel `json:"labels"`
		LabelIDs          []string            `json:"labelIds"`
		SuggestedLabelIDs []string            `json:"suggestedLabelIds"`
	}
	if entity["labels"] == nil && entity["labelIds"] == nil && entity["suggestedLabelIds"] == nil {
		return false, nil
	}
	raw, err := json.Marshal(map[string]any{"labels": entity["labels"], "labelIds": entity["labelIds"], "suggestedLabelIds": entity["suggestedLabelIds"]})
	if err != nil {
		return false, err
	}
	if err := json.Unmarshal(raw, &refs); err != nil {
		return false, err
	}
	issues := []domain.Issue{{Labels: refs.Labels, SuggestedLabelIDs: refs.SuggestedLabelIDs}, {SuggestedLabelIDs: refs.LabelIDs}}
	if err := s.store.HideDeletedIssueLabels(ctx, workspace, issues); err != nil {
		return false, err
	}
	changed := false
	if len(issues[0].Labels) != len(refs.Labels) || slices.ContainsFunc(issues[0].Labels, func(label domain.IssueLabel) bool { return label.IssueCount != 0 }) {
		for i := range issues[0].Labels {
			issues[0].Labels[i].IssueCount = 0
		}
		entity["labels"] = issues[0].Labels
		changed = true
	}
	if len(issues[0].SuggestedLabelIDs) != len(refs.SuggestedLabelIDs) {
		entity["suggestedLabelIds"] = issues[0].SuggestedLabelIDs
		changed = true
	}
	if len(issues[1].SuggestedLabelIDs) != len(refs.LabelIDs) {
		entity["labelIds"] = issues[1].SuggestedLabelIDs
		changed = true
	}
	return changed, nil
}

// A workspace webhook has no personal or team membership grants.
func (s *server) webhookCycleDocument(ctx context.Context, workspace, id string) (bool, error) {
	if id == "" {
		return false, nil
	}
	read, err := s.store.BeginDocumentRead(ctx, workspace, "", nil, store.DocumentReadRequest{
		Ref: id, ReadOnly: true, AuthorizationOnly: true, SkipProjects: true,
	})
	if err != nil {
		return false, err
	}
	defer read.Close()
	data := read.Data
	if id := store.DeliveryWorkspaceID(ctx); id != "" && id != data.Workspace.ID {
		return false, store.ErrResourceAccessChanged
	}
	doc, err := documentByID(&data, id)
	if err != nil || len(store.NewDocumentLinkScope(data.Teams, data.TeamSettings).ClosedTeams(*doc)) != 0 {
		return false, nil
	}
	if len(doc.Permissions) == 0 {
		return !doc.Restricted && len(doc.TeamIDs) == 0, nil
	}
	return slices.ContainsFunc(doc.Permissions, func(p domain.DocumentPermission) bool {
		return p.SubjectType == "workspace" && documentRoleRank(p.Role) > 0 &&
			(p.SubjectID == "" || p.SubjectID == data.Workspace.ID || p.SubjectID == data.Workspace.URLKey)
	}), nil
}

func (s *server) projectWebhookDelivery(ctx context.Context, delivery *domain.WebhookDelivery) error {
	kind, _ := canonicalWebhookResourceType(delivery.EventType)
	if (kind != "issues" && kind != "issue_sla" && kind != "cycles") || len(delivery.Payload) == 0 {
		return nil
	}
	// Retries and redeliveries check the current access to old snapshots.
	var envelope map[string]any
	decoder := json.NewDecoder(bytes.NewReader(delivery.Payload))
	decoder.UseNumber()
	if err := decoder.Decode(&envelope); err != nil {
		return err
	}
	changed := false
	allowed := make(map[string]bool)
	var readErr error
	readable := func(id string) bool {
		if _, ok := allowed[id]; !ok && readErr == nil {
			allowed[id], readErr = s.webhookCycleDocument(ctx, delivery.WorkspaceKey, id)
		}
		return allowed[id]
	}
	for _, key := range []string{"data", "previousValues", "updatedFrom", "issueData"} {
		entity, _ := envelope[key].(map[string]any)
		if kind == "cycles" {
			if resources, ok := entity["resources"].([]any); ok {
				var cycle domain.Cycle
				if err := jsonClone(resources, &cycle.Resources); err != nil {
					return err
				}
				cycle = filterCycleDocuments(cycle, readable)
				if len(cycle.Resources) != len(resources) {
					entity["resources"] = cycle.Resources
					changed = true
				}
			}
			// The original resource input is the data of a version one event.
			if entity["type"] == "document" {
				id, _ := entity["documentId"].(string)
				if !readable(id) {
					delete(entity, "title")
					delete(entity, "url")
					delete(entity, "documentId")
					changed = true
				}
			}
			if readErr != nil {
				return readErr
			}
			continue
		}
		if kind == "issue_sla" && key == "issueData" {
			owner, _ := envelope["organizationId"].(string)
			owner = firstNonEmpty(owner, store.DeliveryWorkspaceID(ctx))
			checked := map[string]bool{}
			for _, field := range []string{"creator", "assignee"} {
				id := webhookScopeText(objectArg(entity, field), "id")
				if id == "" {
					continue
				}
				erased, ok := checked[id]
				if !ok {
					var err error
					erased, err = s.store.ErasedFromWorkspace(ctx, owner, id)
					if err == nil && !erased {
						erased, err = s.store.WorkspaceErasureStarted(ctx, owner, id)
					}
					if err != nil {
						return err
					}
					checked[id] = erased
				}
				if erased {
					entity[field] = domain.DeletedUserIdentity(id)
					changed = true
				}
			}
		}
		// Version one comment actions carry the issue inside the event data.
		if nested, ok := entity["issue"].(map[string]any); ok && kind == "issues" && key == "data" {
			updated, err := s.projectWebhookIssueLabels(ctx, delivery.WorkspaceKey, nested)
			if err != nil {
				return err
			}
			changed = changed || updated
		}
		updated, err := s.projectWebhookIssueLabels(ctx, delivery.WorkspaceKey, entity)
		if err != nil {
			return err
		}
		changed = changed || updated
	}
	if changed {
		payload, err := json.Marshal(envelope)
		if err != nil {
			return err
		}
		delivery.Payload = payload
	}
	return nil
}

// snapshotEntity decodes the post-mutation entity carried by the event.
func snapshotEntity(event domain.DomainEvent) map[string]any {
	var snapshot struct {
		Entity map[string]any `json:"entity"`
	}
	if len(event.Snapshot) == 0 || json.Unmarshal(event.Snapshot, &snapshot) != nil {
		return nil
	}
	return snapshot.Entity
}

func webhookActorFor(users []domain.User, id, root string) *webhookActor {
	if id == "" {
		return nil
	}
	for _, user := range users {
		if user.ID != id {
			continue
		}
		actor := &webhookActor{ID: user.ID, Type: "user", Name: firstNonEmpty(user.DisplayName, user.Name), Email: user.Email}
		if user.App {
			actor.Type, actor.Email = "application", ""
		}
		if user.Username != "" && !strings.HasPrefix(root, "/") {
			actor.URL = root + "/profiles/" + url.PathEscape(user.Username)
		}
		return actor
	}
	return &webhookActor{ID: id, Type: "user"}
}

func webhookEntityTeams(entity map[string]any) []string {
	if id, ok := entity["teamId"].(string); ok && id != "" {
		return []string{id}
	}
	if team, ok := entity["team"].(map[string]any); ok {
		if id, _ := team["id"].(string); id != "" {
			return []string{id}
		}
	}
	ids := []string{}
	if values, ok := entity["teamIds"].([]any); ok {
		for _, value := range values {
			if id, ok := value.(string); ok && id != "" {
				ids = append(ids, id)
			}
		}
	}
	return ids
}

func webhookEntityURL(root, resource string, entity map[string]any) string {
	text := func(key string) string { value, _ := entity[key].(string); return value }
	switch resource {
	case "projects":
		if slug := text("slugId"); slug != "" {
			return root + "/project/" + url.PathEscape(slug) + "/overview"
		}
	case "documents":
		if slug := text("slugId"); slug != "" {
			return root + "/document/" + url.PathEscape(slug)
		}
	case "initiatives":
		if slug := text("slugId"); slug != "" {
			return root + "/initiative/" + url.PathEscape(slug) + "/overview"
		}
	case "customers":
		if id := text("id"); id != "" && len(id) >= 12 {
			return root + "/customer/" + url.PathEscape(routeSlug(text("name"))) + "-" + id[len(id)-12:]
		}
	case "users":
		if username := text("username"); username != "" {
			return root + "/profiles/" + url.PathEscape(username)
		}
	}
	return ""
}

// webhookTeamAllowed is the fallback team check for events whose subject
// does not name a team directly: it finds the aggregate in the workspace.
func webhookTeamAllowed(webhook domain.Webhook, payload json.RawMessage, data domain.Bootstrap, aggregateID string) bool {
	if !webhook.TeamScoped() {
		return true
	}
	if len(webhook.TeamIDs) == 0 {
		return false
	}
	var value map[string]any
	if json.Unmarshal(payload, &value) == nil {
		if teamID, ok := value["teamId"].(string); ok {
			return containsString(webhook.TeamIDs, teamID)
		}
		if teamIDs, ok := value["teamIds"].([]any); ok {
			for _, value := range teamIDs {
				if id, ok := value.(string); ok && containsString(webhook.TeamIDs, id) {
					return true
				}
			}
		}
	}
	if aggregateID != "" {
		if raw, err := json.Marshal(data); err == nil {
			var root any
			if json.Unmarshal(raw, &root) == nil {
				if resource, ok := webhookObjectByID(root, aggregateID); ok {
					for _, id := range webhookEntityTeams(resource) {
						if containsString(webhook.TeamIDs, id) {
							return true
						}
					}
				}
			}
		}
	}
	return false
}

func webhookObjectByID(value any, id string) (map[string]any, bool) {
	switch item := value.(type) {
	case map[string]any:
		if candidate, ok := item["id"].(string); ok && candidate == id {
			return item, true
		}
		for _, child := range item {
			if found, ok := webhookObjectByID(child, id); ok {
				return found, true
			}
		}
	case []any:
		for _, child := range item {
			if found, ok := webhookObjectByID(child, id); ok {
				return found, true
			}
		}
	}
	return nil, false
}

// kickWebhookDelivery makes the first attempt right away when a slot is free.
func (s *server) kickWebhookDelivery(id string) {
	select {
	case webhookDeliverySlots <- struct{}{}:
	default:
		return
	}
	if !s.goBackground(func(context.Context) {
		defer func() { <-webhookDeliverySlots }()
		ctx, cancel := context.WithTimeout(s.workerContext(), webhookDeliveryLease)
		defer cancel()
		s.runWebhookDelivery(ctx, id, time.Now().UTC())
	}) {
		<-webhookDeliverySlots
	}
}

// processDueWebhookDeliveries delivers queued and retrying deliveries. It runs
// on every delivery scheduler tick.
func (s *server) processDueWebhookDeliveries(ctx context.Context, now time.Time) {
	started := time.Now()
	ids, err := s.store.DueWebhookDeliveries(ctx, now, 50)
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("Webhook deliveries: %v", err)
		}
		return
	}
	ctx = context.WithValue(ctx, applicationGrantScansKey{}, applicationGrantScans{})
	for _, id := range ids {
		if ctx.Err() != nil {
			return
		}
		s.runWebhookDelivery(ctx, id, now.Add(time.Since(started)))
	}
	if last := webhookLastPrune.Load(); now.Unix()-last >= 3600 && webhookLastPrune.CompareAndSwap(last, now.Unix()) {
		if _, err := s.store.PruneWebhookDeliveries(ctx, now.Add(-webhookDeliveryHistory)); err != nil {
			log.Printf("Webhook delivery prune: %v", err)
		}
	}
}

// runWebhookDelivery claims a delivery and makes one attempt.
func (s *server) runWebhookDelivery(ctx context.Context, id string, now time.Time) (domain.WebhookDelivery, bool) {
	delivery, claimed, err := s.store.ClaimWebhookDelivery(ctx, id, now, webhookDeliveryLease)
	if err != nil || !claimed {
		return delivery, false
	}
	completed, err := s.attemptWebhookDelivery(ctx, delivery, now)
	if err != nil && ctx.Err() == nil {
		log.Printf("Flow webhook delivery id=%s: %v", id, err)
	}
	return completed, true
}

// attemptWebhookDelivery sends a claimed delivery once and records the result.
func (s *server) attemptWebhookDelivery(ctx context.Context, delivery domain.WebhookDelivery, now time.Time) (domain.WebhookDelivery, error) {
	return s.sendWebhookAttempt(ctx, delivery, now, s.store.CompleteWebhookDeliveryAttempt)
}

func (s *server) sendWebhookAttempt(ctx context.Context, delivery domain.WebhookDelivery, now time.Time, record func(context.Context, domain.WebhookDelivery, store.WebhookDeliveryOutcome) (domain.WebhookDelivery, error)) (domain.WebhookDelivery, error) {
	ctx, timing := s.telemetry.BeginJob(ctx, "webhook")
	defer timing.End()
	owner := store.WebhookDeliveryWorkspace(delivery)
	if owner == "" {
		owner = s.store.MustWorkspaceID(delivery.WorkspaceKey)
	}
	ctx = store.WithDeliveryWorkspace(ctx, owner)
	var webhook *domain.Webhook
	if delivery.Kind != domain.WebhookDeliveryKindLifecycle {
		item, err := s.store.WebhookForAttempt(ctx, &delivery)
		if errors.Is(err, sql.ErrNoRows) {
			return record(ctx, delivery, store.WebhookDeliveryOutcome{Canceled: true, At: now})
		}
		if err != nil {
			return delivery, err
		}
		if !item.Enabled && delivery.Kind != domain.WebhookDeliveryKindTest {
			return record(ctx, delivery, store.WebhookDeliveryOutcome{Canceled: true, At: now})
		}
		reason, err := s.webhookDeliveryRejection(ctx, item, delivery)
		if err != nil {
			return delivery, err
		}
		if reason != "" {
			return record(ctx, delivery, store.WebhookDeliveryOutcome{Canceled: true, At: now, Error: reason})
		}
		webhook = &item
		// A webhook's URL can change while a retry waits.
		delivery.URL = item.URL
	}
	if err := s.projectWebhookDelivery(ctx, &delivery); err != nil {
		return delivery, err
	}
	started := time.Now()
	status, body, sendErr := s.sendWebhookRequest(ctx, &delivery, now)
	outcome := store.WebhookDeliveryOutcome{Succeeded: sendErr == nil, ResponseStatus: status, ResponseBody: body, Duration: time.Since(started), At: now}
	if sendErr != nil {
		outcome.Error = sendErr.Error()
		if delivery.Attempt+1 < delivery.MaxAttempts {
			index := min(delivery.Attempt, len(domain.WebhookRetrySchedule)-1)
			next := now.Add(domain.WebhookRetrySchedule[index])
			outcome.NextAttemptAt = &next
		}
	}
	completed, err := record(ctx, delivery, outcome)
	if err != nil {
		return completed, err
	}
	if webhook != nil && delivery.Kind == domain.WebhookDeliveryKindEvent {
		s.recordWebhookHealthFor(owner, delivery.WorkspaceKey, *webhook, completed, now)
	}
	return completed, nil
}

// sendWebhookRequest posts the delivery with a fresh timestamp and signature.
func (s *server) sendWebhookRequest(ctx context.Context, delivery *domain.WebhookDelivery, now time.Time) (int, string, error) {
	timestamp := now.UnixMilli()
	body := webhookBodyWithTimestamp(delivery.Payload, timestamp)
	if err := integrationEndpointError(ctx, delivery.URL, s.authDisabled, outboundTrustedPrivate); err != nil {
		delivery.SendResult = domain.WebhookDeliveryFailed
		return 0, "", errors.New("endpoint not allowed: " + err.Error())
	}
	secret, _, err := s.store.WebhookSigningSecret(ctx, delivery.SecretRef)
	if err != nil {
		return 0, "", fmt.Errorf("signing secret unavailable: %w", err)
	}
	delivery.SendResult = domain.WebhookDeliveryFailed
	ctx, cancel := context.WithTimeout(ctx, webhookDeliveryTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, delivery.URL, bytes.NewReader(body))
	if err != nil {
		return 0, "", err
	}
	setWebhookHeaders(request.Header, *delivery, timestamp, secret, body)
	client := secureOutboundClient(webhookDeliveryTimeout, outboundTrustedPrivate)
	if s.authDisabled && safeLocalDevelopmentURL(delivery.URL) {
		client = &http.Client{Timeout: webhookDeliveryTimeout}
	}
	if telemetry.Enabled() {
		defer telemetry.BeginExternal(ctx, "webhook", request.URL.Hostname()).End()
	}
	response, err := client.Do(request)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || strings.Contains(err.Error(), "Client.Timeout") {
			return 0, "", fmt.Errorf("timed out after %s", webhookDeliveryTimeout)
		}
		return 0, "", err
	}
	defer response.Body.Close()
	payload, _ := io.ReadAll(io.LimitReader(response.Body, domain.WebhookDeliveryBodyLimit))
	text := strings.TrimSpace(string(payload))
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return response.StatusCode, text, fmt.Errorf("HTTP %d", response.StatusCode)
	}
	delivery.SendResult = domain.WebhookDeliverySucceeded
	return response.StatusCode, text, nil
}

// setWebhookHeaders writes Flow's webhook headers. The X-Flow-* names are the
// headers sent before signing was added and stay for existing receivers.
func setWebhookHeaders(header http.Header, delivery domain.WebhookDelivery, timestamp int64, secret string, body []byte) {
	header.Set("Content-Type", "application/json; charset=utf-8")
	header.Set("Accept-Charset", "utf-8")
	header.Set("User-Agent", webhookUserAgent)
	header.Set("Flow-Delivery", delivery.ID)
	header.Set("Flow-Event", delivery.EventType)
	header.Set("Flow-Timestamp", strconv.FormatInt(timestamp, 10))
	header.Set("Flow-Attempt", strconv.Itoa(delivery.Attempt+1))
	header.Set("X-Flow-Delivery", delivery.ID)
	header.Set("X-Flow-Event", delivery.EventType)
	if secret == "" {
		header.Set("Flow-Signature-Status", "unsigned")
		return
	}
	signature := webhookSignature(secret, body)
	header.Set("Flow-Signature", signature)
	header.Set("X-Flow-Signature", signature)
}

// webhookSignature is the hex HMAC-SHA256 of the raw body.
func webhookSignature(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(body)
	return hex.EncodeToString(mac.Sum(nil))
}

// verifyWebhookSignature checks a signature and the signed webhookTimestamp
// (within tolerance of now), as receivers should.
func verifyWebhookSignature(secret string, body []byte, signature string, now time.Time, tolerance time.Duration) bool {
	expected, err := hex.DecodeString(webhookSignature(secret, body))
	if err != nil {
		return false
	}
	given, err := hex.DecodeString(strings.TrimSpace(signature))
	if err != nil || !hmac.Equal(expected, given) {
		return false
	}
	var envelope struct {
		WebhookTimestamp int64 `json:"webhookTimestamp"`
	}
	if json.Unmarshal(body, &envelope) != nil || envelope.WebhookTimestamp == 0 {
		return false
	}
	delta := now.Sub(time.UnixMilli(envelope.WebhookTimestamp))
	return delta <= tolerance && delta >= -tolerance
}

// webhookBodyWithTimestamp appends webhookTimestamp to the stored body.
func webhookBodyWithTimestamp(payload json.RawMessage, timestamp int64) []byte {
	trimmed := bytes.TrimSpace(payload)
	if len(trimmed) < 2 || trimmed[0] != '{' || trimmed[len(trimmed)-1] != '}' {
		return payload
	}
	trimmed = bytes.TrimSpace(trimmed[:len(trimmed)-1])
	body := append([]byte(nil), trimmed...)
	if len(trimmed) > 1 {
		body = append(body, ',')
	}
	body = append(body, `"webhookTimestamp":`...)
	body = strconv.AppendInt(body, timestamp, 10)
	return append(body, '}')
}

// recordWebhookHealth tracks a webhook's failing period and disables it when
// deliveries keep failing. It only writes when the state changes.
func (s *server) recordWebhookHealth(workspace string, webhook domain.Webhook, delivery domain.WebhookDelivery, now time.Time) {
	s.recordWebhookHealthFor(store.WebhookDeliveryWorkspace(delivery), workspace, webhook, delivery, now)
}

func (s *server) recordWebhookHealthFor(owner, workspace string, webhook domain.Webhook, delivery domain.WebhookDelivery, now time.Time) {
	var since *time.Time
	switch {
	case delivery.Status == domain.WebhookDeliverySucceeded && webhook.FailingSince != nil:
	case (delivery.Status == domain.WebhookDeliveryRetrying || delivery.Status == domain.WebhookDeliveryFailed) && webhook.FailingSince == nil:
		since = &now
	default:
		if delivery.Status == domain.WebhookDeliveryFailed && webhook.FailingSince != nil && now.Sub(*webhook.FailingSince) >= webhookDisableAfter {
			s.disableFailingWebhook(owner, workspace, webhook, now)
		}
		return
	}
	if handled, err := s.store.TryWebhookHealth(store.WithDeliveryWorkspace(context.Background(), owner), workspace, webhook.ID, since); handled {
		if err != nil {
			log.Printf("Flow webhook health workspace=%s id=%s: %v", workspace, webhook.ID, err)
		}
		return
	}
	s.updateWebhookHealth(owner, workspace, webhook.ID, func(item *domain.Webhook) bool {
		if (item.FailingSince == nil) == (since == nil) {
			return false
		}
		item.FailingSince = since
		return true
	})
}

func (s *server) updateWebhookHealth(owner, workspace, webhookID string, apply func(*domain.Webhook) bool) {
	ctx := store.WithMetadataFields(context.Background(), "webhooks")
	err := s.store.MutateWorkspaceScoped(ctx, workspace, "webhook.updated", webhookID, map[string]any{"health": true}, store.MetadataRecordScope{Write: []store.RecordKey{{Kind: "webhooks", ID: webhookID}}}, func(data *domain.Bootstrap) error {
		if owner != "" && data.Workspace.ID != owner {
			return store.ErrNoMutation
		}
		index := slices.IndexFunc(data.Webhooks, func(item domain.Webhook) bool { return item.ID == webhookID })
		if index < 0 || !apply(&data.Webhooks[index]) {
			return store.ErrNoMutation
		}
		return nil
	})
	if err != nil {
		log.Printf("Flow webhook health workspace=%s id=%s: %v", workspace, webhookID, err)
	}
}

// disableFailingWebhook turns a webhook off after sustained failures and
// tells its creator in the inbox (with the usual email/desktop deliveries).
func (s *server) disableFailingWebhook(owner, workspace string, sent domain.Webhook, now time.Time) {
	webhookID := sent.ID
	scope := store.WithMutationScope(store.WithDeliveryWorkspace(context.Background(), owner), store.MutationScope{Resources: []string{webhookID}})
	var disabled bool
	mutate := func(data *domain.Bootstrap) error {
		disabled = false
		if owner != "" && data.Workspace.ID != owner {
			return store.ErrNoMutation
		}
		index := slices.IndexFunc(data.Webhooks, func(item domain.Webhook) bool { return item.ID == webhookID })
		if index < 0 || !data.Webhooks[index].Enabled {
			return store.ErrNoMutation
		}
		item := &data.Webhooks[index]
		// A delayed failure belongs to the endpoint and failure period observed
		// before sending. Recovery or a new period invalidates this decision.
		if sent.FailingSince == nil || item.FailingSince == nil || !item.FailingSince.Equal(*sent.FailingSince) ||
			now.Sub(*item.FailingSince) < webhookDisableAfter || item.URL != sent.URL || !item.CreatedAt.Equal(sent.CreatedAt) {
			return store.ErrNoMutation
		}
		item.Enabled, item.DisabledReason, item.DisabledAt, item.UpdatedAt = false, "deliveryFailures", &now, now
		appendAudit(data, "disabled", "webhook", item.ID, map[string]any{"reason": "deliveryFailures", "failingSince": item.FailingSince})
		recipient := userByID(data, item.CreatorID)
		if recipient != nil && recipient.Active {
			notification := domain.Notification{
				// The webhook's Enabled check above is what keeps one
				// disable from notifying twice; the id only has to be
				// unique (a webhook re-enabled and disabled again within
				// a second used to reuse it and replace the first notice).
				ID: "notification_webhook_disabled_" + item.ID + "_" + idgen.Stamp(), RecipientID: recipient.ID, Type: "integration",
				SourceType: "webhook", SourceID: item.ID, Actor: *recipient, Category: "integrations", GroupKey: "webhook:" + item.ID,
				OccurrenceCount: 1, LatestActorIDs: []string{recipient.ID},
				Title:     "Webhook disabled: " + item.Name,
				Text:      "Deliveries to " + item.URL + " kept failing, so the webhook was disabled. Fix the endpoint, then re-enable it in Settings › API › Webhooks.",
				CreatedAt: now, UpdatedAt: now,
			}
			data.Notifications = append(data.Notifications, notification)
			preferences, ok := data.NotificationPreferences[recipient.ID]
			if !ok {
				preferences = defaultPreferences(recipient.ID)
			}
			enqueueNotificationDeliveries(data, notification, preferences)
		}
		disabled = true
		return nil
	}
	var err error
	if s.store.BoundedMetadataEnabled() {
		err = s.store.MutateFailingWebhookDisable(scope, workspace, webhookID, mutate)
	} else {
		err = s.store.MutateWorkspace(scope, workspace, "webhook.auto_disabled", webhookID, map[string]any{"reason": "deliveryFailures"}, mutate)
	}
	if err != nil {
		log.Printf("Flow webhook disable workspace=%s id=%s: %v", workspace, webhookID, err)
		return
	}
	if disabled {
		_ = s.store.CancelWebhookDeliveries(scope, workspace, webhookID)
		s.dispatchNotificationEmails(context.Background(), workspace)
	}
}

// recordWebhookFailure stores a failure of the audit log stream.
func (s *server) recordWebhookFailure(workspace string, webhook domain.Webhook, envelope flowWebhookEnvelope, httpStatus int, responseOrError string) {
	if strings.TrimSpace(responseOrError) == "" {
		responseOrError = "delivery failed"
	}
	var statusPtr *int
	if httpStatus > 0 {
		status := httpStatus
		statusPtr = &status
	}
	now := time.Now().UTC()
	failure := domain.WebhookFailureEvent{
		ID:              idgen.New("whfail_"),
		WebhookID:       webhook.ID,
		ExecutionID:     envelope.ID,
		URL:             webhook.URL,
		HTTPStatus:      statusPtr,
		ResponseOrError: store.DeliveryErrorText(responseOrError, 4096),
		CreatedAt:       now,
	}
	if s.store.BoundedMetadataEnabled() {
		if err := s.store.RecordWebhookDeliveryFailure(store.WithDeliveryWorkspace(context.Background(), envelope.OrganizationID), workspace, failure, httpStatus); err != nil {
			log.Printf("Flow webhook failure persist id=%s: %v", webhook.ID, err)
		}
		return
	}
	if err := s.store.MutateWorkspace(context.Background(), workspace, "webhook.delivery_failed", webhook.ID, map[string]any{
		"executionId": failure.ExecutionID,
		"httpStatus":  httpStatus,
	}, func(data *domain.Bootstrap) error {
		if envelope.OrganizationID != "" && data.Workspace.ID != envelope.OrganizationID {
			return store.ErrNoMutation
		}
		if !slices.ContainsFunc(data.Webhooks, func(item domain.Webhook) bool { return item.ID == webhook.ID }) {
			return nil
		}
		data.WebhookFailureEvents = append(data.WebhookFailureEvents, failure)
		data.WebhookFailureEvents = trimWebhookFailures(data.WebhookFailureEvents, webhook.ID, webhookFailureRetention)
		return nil
	}); err != nil {
		log.Printf("Flow webhook failure persist id=%s: %v", webhook.ID, err)
	}
}

func trimWebhookFailures(events []domain.WebhookFailureEvent, webhookID string, limit int) []domain.WebhookFailureEvent {
	if limit <= 0 || len(events) == 0 {
		return events
	}
	kept := make([]domain.WebhookFailureEvent, 0, len(events))
	count := 0
	for i := len(events) - 1; i >= 0; i-- {
		item := events[i]
		if item.WebhookID == webhookID {
			if count >= limit {
				continue
			}
			count++
		}
		kept = append(kept, item)
	}
	slices.Reverse(kept)
	return kept
}

func containsString(values []string, needle string) bool {
	for _, value := range values {
		if value == needle {
			return true
		}
	}
	return false
}

// withoutRealtimeOnlyFields keeps deletion-time access information out of webhooks.
func withoutRealtimeOnlyFields(eventType string, payload json.RawMessage) json.RawMessage {
	var names []string
	switch eventType {
	case "issue.deleted":
		names = []string{"issueAccess", "issueIds"}
	case "issue.batch_updated", "issue.permissions_updated", "issue.permission_updated", "issue.permission_deleted", "issue.shared", "issue.unshared":
		names = []string{"issueAccess"}
	case "label.deleted", "issue_label.deleted", "label_group.deleted":
		names = []string{"deletedScope", "deletedLabelScopes"}
	default:
		return payload
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(payload, &fields) != nil {
		return payload
	}
	changed := false
	for _, name := range names {
		if _, ok := fields[name]; ok {
			delete(fields, name)
			changed = true
		}
	}
	if !changed {
		return payload
	}
	if len(fields) == 0 && (eventType == "issue.shared" || eventType == "issue.unshared") {
		// These events have no input of their own.
		return json.RawMessage(`null`)
	}
	stripped, err := json.Marshal(fields)
	if err != nil {
		return payload
	}
	return stripped
}
