package store

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"

	"flow/api/internal/domain"
)

// metadataAggregateImage describes the legacy event image, independently of
// the callback's partial Bootstrap. The caller owns Source and admission for
// the returned JSON and its decoded representation until publication ends.
// Selected overlays complete fields and declared points on that exact source
// generation. ExcludedFields describes collections the legacy writer omitted.
type metadataAggregateImage struct {
	Source         *metadataLogicalSource
	Selected       *domain.Bootstrap
	Scope          MetadataRecordScope
	ExcludedFields []string
	// transient overlays the callback's owned issue and content collections.
	transient *domain.Bootstrap
}

type metadataAggregateNode interface {
	nodeType() reflect.Type
	nodeValue(context.Context, int) (reflect.Value, error)
	nodeChildren(context.Context, func(reflect.Value, metadataAggregateNode) error) error
}

// Map keys are irrelevant when descending to children. Keep their framed
// source nodes so a giant unrelated property name never needs decoding.
type metadataAggregateMapNode interface {
	mapValue(context.Context, string) (metadataAggregateNode, error)
	mapValues(context.Context, func(metadataAggregateNode) error) error
}

type metadataAggregateStoredNode struct{ value metadataLogicalNode }

func (n metadataAggregateStoredNode) nodeType() reflect.Type { return n.value.Type() }
func (n metadataAggregateStoredNode) nodeValue(ctx context.Context, limit int) (reflect.Value, error) {
	return n.value.Value(ctx, limit)
}
func (n metadataAggregateStoredNode) nodeChildren(ctx context.Context, visit func(reflect.Value, metadataAggregateNode) error) error {
	return n.value.Children(ctx, func(key reflect.Value, value metadataLogicalNode) error {
		return visit(key, metadataAggregateStoredNode{value})
	})
}

func (n metadataAggregateStoredNode) mapValue(ctx context.Context, want string) (metadataAggregateNode, error) {
	var found metadataAggregateNode
	err := n.value.MapEntries(ctx, func(key, value metadataLogicalNode) error {
		match, err := key.StringEqual(ctx, want)
		if err != nil {
			return err
		}
		if match {
			found = metadataAggregateStoredNode{value}
			return errMetadataAggregateStop
		}
		return nil
	})
	if errors.Is(err, errMetadataAggregateStop) {
		err = nil
	}
	return found, err
}

func (n metadataAggregateStoredNode) mapValues(ctx context.Context, visit func(metadataAggregateNode) error) error {
	if n.value.generic {
		return n.value.genericMapValues(ctx, visit)
	}
	return n.value.MapEntries(ctx, func(_, value metadataLogicalNode) error {
		return visit(metadataAggregateStoredNode{value})
	})
}

type metadataAggregateNativeNode struct{ value reflect.Value }

func (n metadataAggregateNativeNode) nodeType() reflect.Type { return n.value.Type() }
func (n metadataAggregateNativeNode) nodeValue(ctx context.Context, limit int) (reflect.Value, error) {
	cost, err := metadataAggregateNativeCost(ctx, n.value, 0)
	if err != nil {
		return reflect.Value{}, err
	}
	if limit < 0 || cost > uint64(limit) {
		return reflect.Value{}, ErrMetadataWorkBudget
	}
	return n.value, nil
}
func (n metadataAggregateNativeNode) nodeChildren(ctx context.Context, visit func(reflect.Value, metadataAggregateNode) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	value := n.value
	switch value.Kind() {
	case reflect.Interface, reflect.Pointer:
		if !value.IsNil() {
			return visit(reflect.Value{}, metadataAggregateNativeNode{value.Elem()})
		}
	case reflect.Struct:
		for i := 0; i < value.NumField(); i++ {
			field := value.Type().Field(i)
			if field.PkgPath == "" {
				if err := visit(reflect.ValueOf(field.Name), metadataAggregateNativeNode{value.Field(i)}); err != nil {
					return err
				}
			}
		}
	case reflect.Map:
		iter := value.MapRange()
		for iter.Next() {
			if err := visit(iter.Key(), metadataAggregateNativeNode{iter.Value()}); err != nil {
				return err
			}
		}
	case reflect.Slice, reflect.Array:
		for i := 0; i < value.Len(); i++ {
			if err := visit(reflect.ValueOf(i), metadataAggregateNativeNode{value.Index(i)}); err != nil {
				return err
			}
		}
	}
	return nil
}

var errMetadataAggregateStop = errors.New("metadata aggregate found")

func metadataAggregateChild(ctx context.Context, node metadataAggregateNode, name string) (metadataAggregateNode, error) {
	var found metadataAggregateNode
	err := node.nodeChildren(ctx, func(key reflect.Value, child metadataAggregateNode) error {
		if key.IsValid() && key.Kind() == reflect.String && key.String() == name {
			found = child
			return errMetadataAggregateStop
		}
		return nil
	})
	if errors.Is(err, errMetadataAggregateStop) {
		err = nil
	}
	return found, err
}

// Searches usually skip child bodies. Read their headers without a read-ahead window.
func metadataAggregateSparse(node metadataAggregateNode) metadataAggregateNode {
	if stored, ok := node.(metadataAggregateStoredNode); ok && stored.value.size > metadataLogicalWindowBytes {
		stored.value.sparse = true
		return stored
	}
	return node
}

func metadataAggregateUnwrap(ctx context.Context, node metadataAggregateNode, pointers bool) (metadataAggregateNode, error) {
	for node != nil && (node.nodeType().Kind() == reflect.Interface || pointers && node.nodeType().Kind() == reflect.Pointer) {
		var child metadataAggregateNode
		err := node.nodeChildren(ctx, func(_ reflect.Value, value metadataAggregateNode) error {
			child = value
			return errMetadataAggregateStop
		})
		if err != nil && !errors.Is(err, errMetadataAggregateStop) {
			return nil, err
		}
		node = child
	}
	return node, nil
}

func metadataAggregateIDNode(ctx context.Context, node metadataAggregateNode, path []int) (metadataAggregateNode, error) {
	for _, index := range path {
		var err error
		node, err = metadataAggregateUnwrap(ctx, node, true)
		if err != nil || node == nil {
			return nil, err
		}
		node, err = metadataAggregateChild(ctx, metadataAggregateSparse(node), node.nodeType().Field(index).Name)
		if err != nil || node == nil {
			return nil, err
		}
	}
	return node, nil
}

func metadataAggregateStringEqual(ctx context.Context, node metadataAggregateNode, id string) (bool, error) {
	if node == nil || node.nodeType().Kind() != reflect.String {
		return false, nil
	}
	if stored, ok := node.(metadataAggregateStoredNode); ok {
		return stored.value.StringEqual(ctx, id)
	}
	if native, ok := node.(metadataAggregateNativeNode); ok {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		return native.value.String() == id, nil
	}
	value, err := node.nodeValue(ctx, len(id)*2+1024)
	if err != nil {
		return false, err
	}
	return value.String() == id, nil
}

func metadataAggregateFind(ctx context.Context, node metadataAggregateNode, id string) (metadataAggregateNode, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var err error
	node, err = metadataAggregateUnwrap(ctx, node, true)
	if err != nil || node == nil || id == "" {
		return nil, err
	}
	kind := node.nodeType()
	plan := aggregateSearchPlanFor(kind, map[reflect.Type]bool{})
	if !plan.mayContain {
		return nil, nil
	}
	switch kind.Kind() {
	case reflect.Struct:
		if plan.idIndex != nil {
			countAggregateRecords(1)
			idNode, err := metadataAggregateIDNode(ctx, node, plan.idIndex)
			if err != nil {
				return nil, err
			}
			match, err := metadataAggregateStringEqual(ctx, idNode, id)
			if err != nil || match {
				if match {
					return node, nil
				}
				return nil, err
			}
		}
		if stored, ok := node.(metadataAggregateStoredNode); ok && !stored.value.generic && len(plan.fields) > 1 {
			return metadataAggregateFindStoredFields(ctx, stored.value, plan.fields, id)
		}
		for _, index := range plan.fields {
			child, err := metadataAggregateChild(ctx, metadataAggregateSparse(node), kind.Field(index).Name)
			if err != nil {
				return nil, err
			}
			found, err := metadataAggregateFind(ctx, child, id)
			if err != nil || found != nil {
				return found, err
			}
		}
		return nil, nil
	case reflect.Map:
		if kind.Key().Kind() == reflect.String {
			countAggregateRecords(1)
			var idNode metadataAggregateNode
			var err error
			if lazy, ok := node.(metadataAggregateMapNode); ok {
				idNode, err = lazy.mapValue(ctx, "id")
			} else {
				idNode, err = metadataAggregateChild(ctx, node, "id")
			}
			if err != nil {
				return nil, err
			}
			idNode, err = metadataAggregateUnwrap(ctx, idNode, false)
			if err != nil {
				return nil, err
			}
			match, err := metadataAggregateStringEqual(ctx, idNode, id)
			if err != nil || match {
				if match {
					return node, nil
				}
				return nil, err
			}
		}
		if !aggregateSearchPlanFor(kind.Elem(), map[reflect.Type]bool{}).mayContain {
			return nil, nil
		}
	}
	var found metadataAggregateNode
	visit := func(child metadataAggregateNode) error {
		var err error
		found, err = metadataAggregateFind(ctx, child, id)
		if err != nil {
			return err
		}
		if found != nil {
			return errMetadataAggregateStop
		}
		return nil
	}
	scan := metadataAggregateSparse(node)
	if lazy, ok := scan.(metadataAggregateMapNode); ok && kind.Kind() == reflect.Map {
		err = lazy.mapValues(ctx, visit)
	} else {
		err = scan.nodeChildren(ctx, func(_ reflect.Value, child metadataAggregateNode) error {
			return visit(child)
		})
	}
	if errors.Is(err, errMetadataAggregateStop) {
		err = nil
	}
	return found, err
}

// Struct fields appear in declaration order in the spool. After the outer
// ID check, walk that order once instead of rereading the preceding headers
// for each field that can contain an ID.
func metadataAggregateFindStoredFields(ctx context.Context, node metadataLogicalNode, fields []int, id string) (metadataAggregateNode, error) {
	var found metadataAggregateNode
	// Offsets skip fields that cannot match, including large histories.
	node.sparse = true
	index := 0
	err := node.Children(ctx, func(_ reflect.Value, child metadataLogicalNode) error {
		current := index
		index++
		if current != fields[0] {
			return nil
		}
		var err error
		found, err = metadataAggregateFind(ctx, metadataAggregateStoredNode{child}, id)
		if err != nil {
			return err
		}
		fields = fields[1:]
		if found != nil || len(fields) == 0 {
			return errMetadataAggregateStop
		}
		return nil
	})
	if errors.Is(err, errMetadataAggregateStop) {
		err = nil
	}
	return found, err
}

func (image metadataAggregateImage) visit(ctx context.Context, visit func(string, metadataAggregateNode) error) error {
	if image.Source == nil {
		return ErrBoundedMetadataCoverage
	}
	points := metadataRecordFields(image.Scope)
	return image.Source.VisitFields(ctx, func(name string, stored metadataLogicalNode) error {
		if name == "-" || slices.Contains(image.ExcludedFields, name) {
			return nil
		}
		var node metadataAggregateNode = metadataAggregateStoredNode{stored}
		if image.transient != nil {
			switch name {
			case "issues", "comments", "activities", "notifications", "notificationDeliveries":
				index, _, _ := metadataLogicalField(name)
				return visit(name, metadataAggregateNativeNode{reflect.ValueOf(image.transient).Elem().Field(index)})
			}
		}
		if image.Selected != nil {
			field, ok := metadataFieldByName(name)
			if ok {
				selected := reflect.ValueOf(image.Selected).Elem().Field(field.index)
				if name == "workspace" || name == "viewer" || name == "viewerRole" || slices.Contains(image.Scope.Fields, name) {
					node = metadataAggregateNativeNode{selected}
				} else if slices.Contains(points, name) {
					node = metadataAggregateOverlayNode{base: node, selected: selected, field: name, scope: image.Scope}
				}
			}
		}
		if name == "importJobs" || name == "migrationJobs" {
			node = metadataAggregateCompactCollection{base: node, field: name}
		}
		return visit(name, node)
	})
}

// More specific prefixes precede the collections they overlap. Only team
// overview resources have terminal misses. Other IDs can name nested values.
var metadataAggregatePrefixes = []struct{ prefix, field string }{
	{"team_resource_section_", "teamResourceSections"},
	{"team_resource_", "teamPinnedResources"},
	{"team_", "teams"}, {"state_", "states"}, {"usr_", "users"}, {"user_", "users"},
	{"label_group_", "labelGroups"}, {"label_", "labels"},
	{"issue_suggestion_", "issueSuggestions"}, {"issue_sla_", "issueSlas"}, {"issue_", "issues"},
	{"template_", "issueTemplates"}, {"cycle_", "cycles"},
	{"project_template_", "projectTemplates"}, {"project_status_", "projectStatuses"},
	{"project_relation_", "projectRelations"}, {"project_", "projects"},
	{"initiative_relation_", "initiativeRelations"}, {"initiative_", "initiatives"},
	{"document_template_", "documentTemplates"}, {"document_draft_", "documentContentDrafts"},
	{"document_", "documents"}, {"draft_", "drafts"}, {"view_", "savedViews"},
	{"customer_request_", "customerRequests"}, {"customer_status_", "customerStatuses"},
	{"customer_tier_", "customerTiers"}, {"customer_", "customers"},
	{"release_pipeline_", "releasePipelines"}, {"release_note_", "releaseNotes"},
	{"release_history_", "releaseHistory"}, {"release_", "releases"},
	{"custom_emoji_", "customEmojis"}, {"ask_", "asks"},
	{"loop_run_", "loopRuns"}, {"loop_attachment_", "loopAttachments"}, {"loop_", "loops"},
	{"sla_rule_", "slaRules"}, {"sla_event_", "slaEvents"},
	{"favorite_folder_", "favoriteFolders"}, {"favorite_", "favorites"},
	{"subscription_", "subscriptions"}, {"thread_subscription_", "threadSubscriptions"},
	{"audit_", "auditLog"}, {"trash_", "trash"}, {"import_", "importJobs"},
	{"export_", "exportJobs"}, {"migration_", "migrationJobs"},
	{"agent_session_", "agentSessions"}, {"agent_activity_", "agentActivities"},
	{"agent_skill_", "agentSkills"}, {"ai_conversation_", "aiConversations"},
	{"ai_progress_", "aiPromptProgress"}, {"comment_action_", "commentActions"},
	{"notification_", "notifications"}, {"delivery_", "notificationDeliveries"},
	{"push_subscription_", "pushSubscriptions"}, {"triage_resp_", "triageResponsibilities"},
	{"triage_rule_", "triageRoutingRules"}, {"triage_assignment_", "triageAssignments"},
	{"workflow_run_", "workflowRuns"}, {"workflow_", "workflowDefinitions"},
	{"email_intake_", "emailIntakeAddresses"}, {"email_message_", "emailIntakeMessages"},
	{"api_key_", "apiKeys"}, {"oauth_token_", "apiKeys"},
	{"passkey_reg_", "passkeyRegistrationChallenges"}, {"passkey_mfa_", "passkeyRegistrationChallenges"},
	{"passkey_", "passkeys"}, {"oauth_app_", "oauthApplications"},
	{"oauth_authorization_", "oauthAuthorizations"}, {"webhook_", "webhooks"},
	{"whfail_", "webhookFailureEvents"}, {"integration_delivery_", "integrationDeliveries"},
	{"integration_", "integrationConnections"}, {"jira_link_", "jiraLinks"},
	{"idp_", "identityProviders"}, {"git_automation_", "gitAutomationStates"},
	{"target_branch_", "targetBranches"}, {"review_", "reviews"}, {"invite_", "invitations"},
}

func metadataAggregatePrefixField(id string) (string, bool) {
	for _, entry := range metadataAggregatePrefixes {
		if strings.HasPrefix(id, entry.prefix) {
			return entry.field, entry.prefix == "team_resource_section_" || entry.prefix == "team_resource_"
		}
	}
	return "", false
}

func metadataAggregateResolve(ctx context.Context, image metadataAggregateImage, id string) (metadataAggregateNode, error) {
	if err := validateMetadataRecordScope(image.Scope); err != nil {
		return nil, err
	}
	if id == "" {
		return nil, ctx.Err()
	}
	field, terminal := metadataAggregatePrefixField(id)
	if field == "projects" && scopedSelectionWrite(ctx) && image.Source != nil && image.Selected != nil &&
		!slices.Contains(image.Scope.Fields, field) && metadataRecordSelected(image.Scope, field, id, true) {
		// The project prefix prefers an exact top-level project ID. The
		// installed index proves the selected row is its only occurrence.
		index, _, _ := metadataLogicalField(field)
		if projects := image.Source.fields[index].documentProjectIndex(); projects != nil && len(projects.projects[id]) == 1 {
			for i := range image.Selected.Projects {
				countAggregateRecords(1)
				if image.Selected.Projects[i].ID == id {
					return metadataAggregateNativeNode{reflect.ValueOf(&image.Selected.Projects[i]).Elem()}, ctx.Err()
				}
			}
		}
	}
	var found metadataAggregateNode
	if field != "" {
		err := image.visit(ctx, func(name string, node metadataAggregateNode) error {
			if name != field {
				return nil
			}
			if name == agentSessionField {
				var err error
				if found, err = indexedSessionAggregate(ctx, node, id, true); err != nil {
					return err
				}
			}
			return metadataAggregateSparse(node).nodeChildren(ctx, func(_ reflect.Value, child metadataAggregateNode) error {
				path, ok := child.nodeType().FieldByName("ID")
				if !ok || path.Type.Kind() != reflect.String {
					return nil
				}
				countAggregateRecords(1)
				idNode, err := metadataAggregateIDNode(ctx, child, path.Index)
				if err != nil {
					return err
				}
				match, err := metadataAggregateStringEqual(ctx, idNode, id)
				if match {
					found = child
					return errMetadataAggregateStop
				}
				return err
			})
		})
		if errors.Is(err, errMetadataAggregateStop) {
			err = nil
		}
		if err != nil || found != nil || terminal {
			return found, err
		}
	}
	countAggregateImageSearch()
	err := image.visit(ctx, func(name string, node metadataAggregateNode) error {
		var err error
		if name == agentSessionField {
			if found, err = indexedSessionAggregate(ctx, node, id, false); err != nil {
				return err
			}
		}
		found, err = metadataAggregateFind(ctx, node, id)
		if err != nil {
			return err
		}
		if found != nil {
			return errMetadataAggregateStop
		}
		return nil
	})
	if errors.Is(err, errMetadataAggregateStop) {
		err = nil
	}
	return found, err
}

// metadataAggregateJSONValue retains the legacy typed-search then JSON
// normalization contract. Search traverses source descriptors, so rejected
// large records are not decoded. A winning subtree alone is materialized.
func metadataAggregateJSONValue(ctx context.Context, image metadataAggregateImage, id string, maxBytes int) (any, error) {
	node, err := metadataAggregateResolve(ctx, image, id)
	if err != nil || node == nil {
		return nil, err
	}
	return metadataAggregateJSONNode(ctx, node, maxBytes)
}

func metadataAggregateJSONNode(ctx context.Context, node metadataAggregateNode, maxBytes int) (any, error) {
	if node == nil {
		return nil, ctx.Err()
	}
	value, err := node.nodeValue(ctx, maxBytes)
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(value.Interface())
	if cancelErr := ctx.Err(); cancelErr != nil {
		return nil, cancelErr
	}
	if err != nil {
		// The original aggregate accessor treats unencodable entities as
		// absent; a successful mutation does not become an encoding error.
		return nil, nil
	}
	if len(raw) > maxBytes {
		return nil, ErrMetadataWorkBudget
	}
	var result any
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return result, nil
}

func metadataAggregatePreviousValues(ctx context.Context, before, after metadataAggregateImage, id string, maxBytes int) (json.RawMessage, error) {
	if strings.TrimSpace(id) == "" {
		return nil, nil
	}
	oldValue, err := metadataAggregateJSONValue(ctx, before, id, maxBytes)
	if err != nil || oldValue == nil {
		return nil, err
	}
	nextValue, err := metadataAggregateJSONValue(ctx, after, id, maxBytes)
	if err != nil {
		return nil, err
	}
	return metadataAggregateDiffValues(oldValue, nextValue), nil
}

func metadataAggregateDiffValues(oldValue, nextValue any) json.RawMessage {
	if oldValue == nil {
		return nil
	}
	if nextValue == nil {
		raw, _ := json.Marshal(oldValue)
		return raw
	}
	oldMap, oldOK := oldValue.(map[string]any)
	nextMap, nextOK := nextValue.(map[string]any)
	if !oldOK || !nextOK {
		raw, _ := json.Marshal(oldValue)
		return raw
	}
	diff := map[string]any{}
	for key, value := range oldMap {
		if next, ok := nextMap[key]; !ok || !reflect.DeepEqual(value, next) {
			diff[key] = value
		}
	}
	if len(diff) == 0 {
		return nil
	}
	raw, _ := json.Marshal(diff)
	return raw
}
