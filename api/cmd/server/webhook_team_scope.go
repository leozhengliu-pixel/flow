package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// webhookDeliveryRejection applies the current subscription before a queued
// send or a redelivery from history.
func (s *server) webhookDeliveryRejection(ctx context.Context, webhook domain.Webhook, delivery domain.WebhookDelivery) (string, error) {
	if delivery.Kind != domain.WebhookDeliveryKindEvent || webhook.AuditLog {
		return "", nil
	}
	if webhook.ManagedBy == "application" {
		return s.applicationDeliveryRejection(ctx, webhook, delivery)
	}
	ids := delivery.PublicTeamIDs
	if ids == nil {
		var err error
		ids, err = s.recoverWebhookDeliveryTeams(ctx, delivery)
		if err != nil {
			return "", err
		}
	}
	var selected []string
	if webhook.TeamScoped() {
		selected = webhook.TeamIDs
	}
	return s.store.WebhookTeamScopeRejection(ctx, delivery.WorkspaceKey, ids, selected)
}

// applicationDeliveryRejection checks a delivery against the teams the
// application may read now: an installed application's own, otherwise those of
// the people who authorized it.
func (s *server) applicationDeliveryRejection(ctx context.Context, webhook domain.Webhook, delivery domain.WebhookDelivery) (string, error) {
	const denied = "The application no longer has access to the event's team"
	if webhook.AppUserID == "" && (delivery.EventType == "AgentSessionEvent" || delivery.EventType == "AppUserNotification") {
		return denied, nil
	}
	ids := delivery.PublicTeamIDs
	enough := 1
	if ids == nil {
		// Queued before the teams were recorded: the recovered set may be wider
		// than the event's own teams. The application must read all of them.
		var err error
		if ids, err = s.recoverApplicationDeliveryTeams(ctx, delivery); err != nil {
			return "", err
		}
		if ids == nil {
			return "Could not determine the event's team scope", nil
		}
		ids = slices.Compact(slices.Sorted(slices.Values(ids)))
		enough = len(ids)
	}
	if len(ids) == 0 {
		return "", nil
	}
	granted := webhook.TeamIDs
	if webhook.AppUserID != "" {
		// The managed webhook lists the teams as of the last reconcile.
		app, close, err := s.applicationAccessRead(ctx, webhook.AppUserID, store.ApplicationAccessTeams)
		defer close()
		if errors.Is(err, sql.ErrNoRows) || err == nil && !app.Active {
			return denied, nil
		}
		if err != nil {
			return "", err
		}
		granted = app.AccessTeamIDs()
	}
	teams := slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return !slices.Contains(granted, id) })
	if len(teams) >= enough && webhook.AppUserID == "" && !s.authDisabled {
		// People authorized it for themselves: only teams one of them reads now.
		var err error
		if teams, err = s.personalApplicationTeams(ctx, delivery.WorkspaceKey, webhook.ApplicationClientID, teams, enough); err != nil {
			return "", err
		}
	}
	if len(teams) < enough {
		return denied, nil
	}
	if delivery.EventType == "AgentSessionEvent" {
		readable, err := s.agentSessionResourceReadable(ctx, delivery, granted)
		if err != nil {
			return "", err
		}
		if !readable {
			return denied, nil
		}
	}
	return "", nil
}

// agentSessionResourceReadable judges the issue, document or project a session
// event carries as the API does for a credential of the application: it can
// have moved away from the session's own team.
func (s *server) agentSessionResourceReadable(ctx context.Context, delivery domain.WebhookDelivery, granted []string) (bool, error) {
	var body struct {
		AgentSession struct {
			Issue    *domain.Issue    `json:"issue"`
			Project  *domain.Project  `json:"project"`
			Document *domain.Document `json:"document"`
		} `json:"agentSession"`
	}
	if err := json.Unmarshal(delivery.Payload, &body); err != nil {
		return false, nil
	}
	allowed := map[string]bool{}
	for _, id := range granted {
		allowed[id] = true
	}
	outside := func(id string) bool { return !allowed[id] }
	if issue := body.AgentSession.Issue; issue != nil && outside(issue.Team.ID) {
		return false, nil
	}
	if project := body.AgentSession.Project; project != nil && len(project.TeamIDs) > 0 && !slices.ContainsFunc(project.TeamIDs, func(id string) bool { return allowed[id] }) {
		return false, nil
	}
	document := body.AgentSession.Document
	if document == nil {
		return true, nil
	}
	var data domain.Bootstrap
	if len(document.TeamIDs) == 0 && slices.ContainsFunc(document.InheritedTeamIDs, outside) {
		// Which of its teams close the document depends on the team graph.
		scope := store.MetadataRecordScope{}
		for _, id := range granted {
			scope.Read = append(scope.Read, store.RecordKey{Kind: "teams", ID: id}, store.RecordKey{Kind: "teamSettings", ID: id})
		}
		if s.store.BoundedMetadataEnabled() {
			read, found, err := s.store.BeginInstalledMetadataRead(ctx, delivery.WorkspaceKey)
			if err != nil || !found {
				return false, err
			}
			defer read.Close()
			release, err := s.store.RetainDocumentSnapshot(ctx, len(granted)*8192)
			if err != nil {
				return false, err
			}
			defer release()
			data.TeamSettings = map[string]domain.TeamSettings{}
			err = store.VisitMetadataBatches(scope.Read, 2, func(batch []store.RecordKey) error {
				part, err := read.Select(ctx, store.MetadataRecordScope{Read: batch})
				if err != nil {
					return err
				}
				for _, team := range part.Data.Teams {
					data.Teams = append(data.Teams, domain.Team{ID: strings.Clone(team.ID), Private: team.Private})
					policy := part.Data.TeamSettings[team.ID]
					data.TeamSettings[strings.Clone(team.ID)] = domain.TeamSettings{Access: strings.Clone(policy.Access), MembershipRestriction: strings.Clone(policy.MembershipRestriction), ParentTeamID: strings.Clone(policy.ParentTeamID)}
				}
				part.Close()
				return nil
			})
			if err != nil {
				return false, err
			}
		} else {
			data, _ = s.store.WorkspaceMetadataFields(delivery.WorkspaceKey, "teams", "teamSettings")
		}
	}
	return !apiKeyDocumentOutOfTeams(domain.APIKey{Actor: "app"}, allowed, apiKeyDocumentLinkScope(data, allowed), *document), nil
}

// recoverApplicationDeliveryTeams reads the deliveries only applications get
// from their own bodies, the others like recoverWebhookDeliveryTeams.
func (s *server) recoverApplicationDeliveryTeams(ctx context.Context, delivery domain.WebhookDelivery) ([]string, error) {
	var body struct {
		Notification struct {
			IssueID string `json:"issueId"`
			Issue   struct {
				TeamID string `json:"teamId"`
			} `json:"issue"`
		} `json:"notification"`
		AgentSession struct {
			TeamID string `json:"teamId"`
		} `json:"agentSession"`
	}
	_ = json.Unmarshal(delivery.Payload, &body)
	team := ""
	switch delivery.EventType {
	case "PermissionChange":
		return []string{}, nil
	case "AppUserNotification":
		if body.Notification.IssueID == "" {
			return []string{}, nil
		}
		if team = body.Notification.Issue.TeamID; team == "" {
			// The issue could not be read for the notification.
			var err error
			if team, err = s.store.WebhookDeliveryIssueTeam(ctx, delivery.WorkspaceKey, body.Notification.IssueID); err != nil && !errors.Is(err, sql.ErrNoRows) {
				return nil, err
			}
		}
	case "AgentSessionEvent":
		team = body.AgentSession.TeamID
	default:
		return s.recoverWebhookDeliveryTeams(ctx, delivery)
	}
	if team == "" {
		return nil, nil
	}
	return []string{team}, nil
}

// recoverWebhookDeliveryTeams resolves an old delivery on each attempt. A
// retry may run after the subject has moved, so keep both the live scope and
// any historical teams named by the queued body.
func (s *server) recoverWebhookDeliveryTeams(ctx context.Context, delivery domain.WebhookDelivery) ([]string, error) {
	var body struct {
		ID             string          `json:"id"`
		EventID        string          `json:"eventId"`
		Type           string          `json:"type"`
		EventType      string          `json:"eventType"`
		Data           json.RawMessage `json:"data"`
		PreviousValues json.RawMessage `json:"previousValues"`
		UpdatedFrom    json.RawMessage `json:"updatedFrom"`
	}
	if json.Unmarshal(delivery.Payload, &body) != nil {
		return nil, nil
	}
	var input map[string]any
	_ = json.Unmarshal(body.Data, &input)
	field := func(key string) string { return webhookScopeText(input, key) }
	workspace := delivery.WorkspaceKey
	eventType, aggregateID := body.EventType, ""
	eventID := firstNonEmpty(delivery.EventID, body.EventID, body.ID)
	if eventType == "project.milestone_reordered" {
		// Each reordered milestone has its own delivery for the same event.
		eventID, _, _ = strings.Cut(eventID, ":")
	}
	if eventID != "" {
		typ, id, err := s.store.WebhookDeliveryEventReference(ctx, workspace, eventID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		if err == nil {
			eventType, aggregateID = typ, id
		}
	}
	resource := firstNonEmpty(delivery.EventType, body.Type)
	if eventType == "" {
		eventType = webhookDeliveryEventFamily(resource, field)
	}
	prefix, _, _ := strings.Cut(eventType, ".")
	if prefix == "" {
		return nil, nil
	}
	previous := body.PreviousValues
	if len(previous) == 0 {
		previous = body.UpdatedFrom
	}
	var teams []string
	var entity map[string]any
	if prefix == "issue" || prefix == "comment" || prefix == "attachment" || prefix == "relation" {
		id := firstNonEmpty(aggregateID, field("issueId"))
		if prefix == "issue" {
			// The legacy update payload wraps the issue and its changes.
			entity, _ = input["issue"].(map[string]any)
			changes, _ := input["changes"].(map[string]any)
			teams = append(teams, webhookEntityTeams(changes)...)
			if resourceType, _ := canonicalWebhookResourceType(resource); resourceType != "issue_sla" {
				id = firstNonEmpty(id, webhookScopeText(entity, "id"), field("id"), webhookScopeText(entity, "identifier"), field("identifier"))
			}
		}
		if id == "" && prefix == "comment" {
			if commentID := firstNonEmpty(field("commentId"), field("id")); commentID != "" {
				var err error
				id, err = s.store.WebhookDeliveryCommentParent(ctx, workspace, commentID)
				if err != nil && !errors.Is(err, sql.ErrNoRows) {
					return nil, err
				}
			}
		}
		if id != "" {
			team, err := s.store.WebhookDeliveryIssueTeam(ctx, workspace, id)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return nil, err
			}
			if team != "" {
				teams = append(teams, team)
			}
		}
	} else {
		kind, id := webhookDeliveryMetadataOwner(prefix, aggregateID, field)
		if eventType == "document.draft_published" && field("documentId") != "" {
			id = field("documentId")
		}
		if kind != "" && id != "" {
			var err error
			entity, err = s.store.WebhookDeliveryScopeFields(ctx, workspace, store.RecordKey{Kind: kind, ID: id})
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return nil, err
			}
			if entity == nil && body.EventID != "" && field("id") == id {
				entity = input
			}
		}
	}
	event := domain.DomainEvent{Type: eventType, PreviousValues: previous}
	return s.webhookEventTeamScope(ctx, workspace, event, teams, input, entity)
}

func webhookScopeText(fields map[string]any, key string) string {
	value, _ := fields[key].(string)
	return value
}

func webhookDeliveryMetadataOwner(prefix, aggregateID string, field func(string) string) (string, string) {
	switch prefix {
	case "project", "milestone":
		return "projects", firstNonEmpty(aggregateID, field("projectId"), field("id"))
	case "document":
		return "documents", firstNonEmpty(aggregateID, field("documentId"), field("id"))
	case "initiative":
		return "initiatives", firstNonEmpty(aggregateID, field("initiativeId"), field("id"))
	case "release":
		return "releases", firstNonEmpty(aggregateID, field("releaseId"), field("id"))
	case "customer_request":
		return "customerRequests", firstNonEmpty(aggregateID, field("id"))
	case "cycle", "label":
		return prefix + "s", firstNonEmpty(aggregateID, field("id"))
	default:
		return "", ""
	}
}

// Some synthetic events and early envelopes only name the resource type.
func webhookDeliveryEventFamily(eventType string, field func(string) string) string {
	resource, _ := canonicalWebhookResourceType(eventType)
	switch resource {
	case "issue_sla":
		return "issue"
	case "comments", "reactions":
		switch {
		case field("projectId") != "":
			return "project"
		case field("documentId") != "":
			return "document"
		case field("initiativeId") != "":
			return "initiative"
		case field("issueId") != "":
			return "comment"
		}
	case "project_updates", "milestones":
		return "project"
	case "initiative_updates":
		return "initiative"
	case "release_notes":
		return "release"
	}
	return strings.TrimSuffix(resource, "s")
}

// webhookEventTeamScope collects the teams named by the subject and the
// mutation. Moves must account for the previous team as well as the new one.
// An empty set is workspace-wide. Nil means the scope could not be established;
// with an error the caller can try again.
func (s *server) webhookEventTeamScope(ctx context.Context, workspace string, event domain.DomainEvent, teams []string, input, entity map[string]any) ([]string, error) {
	prefix, _, _ := strings.Cut(event.Type, ".")
	ids := append([]string{}, teams...)
	var previous map[string]any
	_ = json.Unmarshal(event.PreviousValues, &previous)
	known := len(ids) > 0 || prefix == "user" || prefix == "member" || prefix == "workspace_member" || prefix == "customer"
	addIssue := func(id string) (bool, error) {
		team, err := s.store.WebhookDeliveryIssueTeam(ctx, workspace, id)
		if errors.Is(err, sql.ErrNoRows) || err == nil && team == "" {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		ids = append(ids, team)
		return true, nil
	}
	if prefix == "relation" || event.Type == "issue.relation_added" || event.Type == "issue.relation_removed" {
		target, _ := input["relatedIssueId"].(string)
		if found, err := addIssue(target); err != nil || !found {
			return nil, err
		}
	}
	for _, fields := range []map[string]any{entity, previous, input} {
		ids = append(ids, webhookEntityTeams(fields)...)
		add := func(key string) {
			if id, ok := fields[key].(string); ok && id != "" {
				ids = append(ids, id)
			}
		}
		addList := func(key string) {
			if values, ok := fields[key].([]any); ok {
				for _, value := range values {
					if id, ok := value.(string); ok {
						ids = append(ids, id)
					}
				}
			}
		}
		switch prefix {
		case "label":
			if scope, _ := fields["scope"].(string); !workspaceScope(scope) {
				ids = append(ids, scope)
			}
		case "document":
			add("issueTeamId")
			addList("inheritedTeamIds")
		case "initiative":
			add("leadTeamId")
			addList("contributingTeamIds")
		case "release":
			if id, _ := fields["pipelineId"].(string); id != "" {
				data, _, err := s.store.WorkspaceMetadataFieldsScoped(ctx, workspace, store.MetadataRecordScope{Read: []store.RecordKey{{Kind: "releasePipelines", ID: id}}}, "releasePipelines")
				index := slices.IndexFunc(data.ReleasePipelines, func(pipeline domain.ReleasePipeline) bool { return pipeline.ID == id })
				if err != nil || index < 0 {
					return nil, err
				}
				ids = append(ids, data.ReleasePipelines[index].TeamIDs...)
			}
		case "customer_request":
			if id, _ := fields["issueId"].(string); id != "" {
				if found, err := addIssue(id); err != nil || !found {
					return nil, err
				}
			}
			if id, _ := fields["projectId"].(string); id != "" {
				data, _, err := s.store.WorkspaceMetadataFieldsScoped(ctx, workspace, store.MetadataRecordScope{Read: []store.RecordKey{{Kind: "projects", ID: id}}}, "projects")
				index := slices.IndexFunc(data.Projects, func(project domain.Project) bool { return project.ID == id })
				if err != nil || index < 0 {
					return nil, err
				}
				ids = append(ids, data.Projects[index].TeamIDs...)
			}
		}
	}
	if event.Type == "issue.deleted" {
		if records, ok := input["issueAccess"].([]any); ok {
			for _, record := range records {
				fields, _ := record.(map[string]any)
				id, _ := fields["teamId"].(string)
				ids = append(ids, id)
			}
		}
	}
	if entity == nil && strings.HasSuffix(event.Type, ".deleted") {
		entity = previous
	}
	if entity != nil {
		switch prefix {
		case "label", "customer_request", "release":
			known = true
		case "project", "document":
			_, known = entity["teamIds"]
		case "initiative":
			_, known = entity["contributingTeamIds"]
		}
	}
	if !known && len(ids) == 0 {
		return nil, nil
	}
	slices.Sort(ids)
	return slices.Compact(ids), nil
}
