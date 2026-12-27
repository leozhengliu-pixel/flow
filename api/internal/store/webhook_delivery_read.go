package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"sync"

	"flow/api/internal/domain"
)

// WebhookTeamsArePublic checks canonical team and ancestor privacy in one
// snapshot. A retry can run on a server that has not seen a privacy change yet.
func (s *SQLiteStore) WebhookTeamsArePublic(ctx context.Context, workspace string, ids []string) (bool, error) {
	reason, err := s.WebhookTeamScopeRejection(ctx, workspace, ids, nil)
	return reason == "" && err == nil, err
}

const webhookUnknownTeamScope = "Could not determine the event's team scope"

// WebhookTeamScopeRejection allows private teams only by explicit selection.
func (s *SQLiteStore) WebhookTeamScopeRejection(ctx context.Context, workspace string, ids, selected []string) (string, error) {
	if ids == nil {
		return webhookUnknownTeamScope, nil
	}
	if len(ids) == 0 {
		return "", nil
	}
	if workspace == "" {
		s.mu.RLock()
		workspace = s.lastWorkspaceKey
		s.mu.RUnlock()
	}
	query := `SELECT ` + s.jsonText("t.data", "private") + `,` + s.jsonText("p.data", "access") + `,` + s.jsonText("p.data", "parentTeamId") + `
		FROM workspace_metadata_records t LEFT JOIN workspace_metadata_records p
		ON p.workspace_key=t.workspace_key AND p.field='teamSettings' AND p.record_key=t.record_key
		WHERE t.workspace_key=? AND t.field='teams' AND ` + s.metadataRecordKeyEquals("t.record_key", "?")
	// For a single root team the join answers the whole question. Keep
	// only that bounded read on the short pool, never an ancestor walk.
	if len(ids) == 1 && ids[0] != "" && len(selected) == 0 && !workspaceReadPinned(ctx) {
		parent, reason, err := s.webhookTeamBoundary(s.db.withCriticalReads(ctx), s.db, query, workspace, ids[0], false)
		if err != nil || parent == "" {
			return reason, err
		}
		// The child might have moved. Discard the probe and start from
		// the child again so the entire chain comes from one snapshot.
	}
	tx, err := s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	for _, id := range ids {
		if id == "" {
			return webhookUnknownTeamScope, nil
		}
		explicit := slices.Contains(selected, id)
		seen := map[string]bool{}
		for id != "" {
			if seen[id] {
				return webhookUnknownTeamScope, nil
			}
			seen[id] = true
			parent, reason, err := s.webhookTeamBoundary(ctx, tx, query, workspace, id, explicit)
			if err != nil || reason != "" {
				return reason, err
			}
			id = parent
		}
	}
	return "", nil
}

func (s *SQLiteStore) webhookTeamBoundary(ctx context.Context, reader metadataRowReader, query, workspace, id string, explicit bool) (string, string, error) {
	var private, access, parent sql.NullString
	filter, args := s.deliveryOwnerFilter(ctx, workspace, []any{workspace, id})
	err := reader.QueryRowContext(ctx, query+filter, args...).Scan(&private, &access, &parent)
	if errors.Is(err, sql.ErrNoRows) {
		return "", webhookUnknownTeamScope, nil
	}
	if err != nil || explicit {
		return "", "", err
	}
	team := domain.Team{Private: private.String == "1" || private.String == "true"}
	if privateTeamBoundary(team, domain.TeamSettings{Access: access.String, ParentTeamID: parent.String}) {
		return parent.String, "Event involves a private team outside this webhook's scope", nil
	}
	return parent.String, "", nil
}

// WebhookForDelivery reads current routing and enablement for a queued attempt.
func (s *SQLiteStore) WebhookForDelivery(ctx context.Context, workspace, id string) (domain.Webhook, error) {
	return s.WebhookForAttempt(ctx, &domain.WebhookDelivery{WorkspaceKey: workspace, WebhookID: id})
}

// WebhookForAttempt reads the hook and the claim's current workspace key together.
func (s *SQLiteStore) WebhookForAttempt(ctx context.Context, delivery *domain.WebhookDelivery) (domain.Webhook, error) {
	id := delivery.WebhookID
	var hook domain.Webhook
	ctx, release, err := s.admitMetadataWork(ctx, 2<<20)
	if err != nil {
		return hook, err
	}
	defer release()
	var raw []byte
	kind := "TEXT"
	if s.dialect == "mysql" {
		kind = "CHAR"
	}
	var appUserID sql.NullString
	var owner sql.NullString
	key, args := "?", []any{delivery.WorkspaceKey}
	if delivery.LeaseUntil != 0 {
		key = `(SELECT workspace_key FROM webhook_deliveries WHERE id=? AND status='delivering' AND lease_until=? AND attempt=?)`
		args = []any{delivery.ID, delivery.LeaseUntil, delivery.Attempt}
	}
	err = s.db.QueryRowContext(ctx, `SELECT workspace_key,(SELECT workspace_id FROM workspace_states WHERE workspace_key=workspace_metadata_records.workspace_key),`+s.residentRecordBodyColumn()+`,(SELECT MIN(i.user_id) FROM application_installations i
			WHERE i.workspace_key=workspace_metadata_records.workspace_key AND i.client_id=`+s.jsonText("workspace_metadata_records.data", "applicationClientId")+`
			AND CAST(`+s.jsonText("i.data", "active")+` AS `+kind+`) IN ('true','1'))
		FROM workspace_metadata_records WHERE workspace_key=`+key+` AND field='webhooks' AND `+s.metadataRecordKeyEquals("record_key", "?"), append(args, id)...).Scan(&delivery.WorkspaceKey, &owner, &raw, &appUserID)
	if err != nil {
		return hook, err
	}
	if deliveryWorkspaceChanged(ctx, owner.String) {
		return hook, sql.ErrNoRows
	}
	if err := s.validateResidentRecordBody(raw); err != nil {
		return hook, err
	}
	if err := json.Unmarshal(raw, &hook); err != nil {
		return hook, err
	}
	hook.AppUserID = appUserID.String
	if hook.ID != id {
		return hook, ErrMetadataRecordQuery
	}
	return hook, nil
}

// WebhookDeliveryEventReference finds the aggregate behind a queued envelope.
// Version 1 envelopes often contain only the mutation input in data.
func (s *SQLiteStore) WebhookDeliveryEventReference(ctx context.Context, workspace, id string) (eventType, aggregateID string, err error) {
	filter, args := s.deliveryOwnerFilter(ctx, workspace, []any{id, workspace})
	err = s.db.QueryRowContext(ctx, `SELECT e.event_type,e.aggregate_id FROM domain_events e
		JOIN workspace_states w ON w.workspace_id=e.workspace_id WHERE e.id=? AND w.workspace_key=?`+filter, args...).Scan(&eventType, &aggregateID)
	return eventType, aggregateID, err
}

func (s *SQLiteStore) WebhookDeliveryIssueTeam(ctx context.Context, workspace, id string) (string, error) {
	var team string
	filter, args := s.deliveryOwnerFilter(ctx, workspace, []any{workspace, id})
	err := s.db.QueryRowContext(ctx, `SELECT team_id FROM issue_records WHERE workspace_key=? AND id=?`+filter, args...).Scan(&team)
	if errors.Is(err, sql.ErrNoRows) {
		err = s.db.QueryRowContext(ctx, `SELECT team_id FROM issue_records WHERE workspace_key=? AND identifier=?`+filter, args...).Scan(&team)
	}
	if errors.Is(err, sql.ErrNoRows) {
		args[1] = strings.ToUpper(id)
		err = s.db.QueryRowContext(ctx, `SELECT i.team_id FROM issue_identifier_aliases a
			JOIN issue_records i ON i.workspace_key=a.workspace_key AND i.id=a.issue_id
			WHERE a.workspace_key=? AND a.identifier=?`+filter+` LIMIT 1`, args...).Scan(&team)
	}
	return team, err
}

func (s *SQLiteStore) WebhookDeliveryCommentParent(ctx context.Context, workspace, id string) (string, error) {
	var resource string
	filter, args := s.deliveryOwnerFilter(ctx, workspace, []any{workspace, id})
	err := s.db.QueryRowContext(ctx, `SELECT resource_id FROM workspace_content_records WHERE workspace_key=? AND kind='comment' AND id=?`+filter, args...).Scan(&resource)
	return resource, err
}

// WebhookDeliveryScopeFields reads only ownership fields from the current
// record, even if it has a large body or the worker's workspace copy is stale.
func (s *SQLiteStore) WebhookDeliveryScopeFields(ctx context.Context, workspace string, key RecordKey) (map[string]any, error) {
	var fields []string
	switch key.Kind {
	case "projects":
		fields = []string{"teamIds"}
	case "documents":
		fields = []string{"teamIds", "issueTeamId", "inheritedTeamIds"}
	case "initiatives":
		fields = []string{"leadTeamId", "contributingTeamIds"}
	case "cycles":
		fields = []string{"teamId"}
	case "labels":
		fields = []string{"scope"}
	case "releases":
		fields = []string{"pipelineId"}
	case "customerRequests":
		fields = []string{"issueId", "projectId"}
	default:
		return nil, ErrMetadataRecordQuery
	}
	values := make([]sql.NullString, len(fields))
	columns, destinations := make([]string, len(fields)), make([]any, len(fields))
	for i, field := range fields {
		columns[i], destinations[i] = s.jsonText("data", field), &values[i]
	}
	query := `SELECT ` + strings.Join(columns, ",") + ` FROM workspace_metadata_records
		WHERE workspace_key=? AND field=? AND ` + s.metadataRecordKeyEquals("record_key", "?")
	filter, args := s.deliveryOwnerFilter(ctx, workspace, []any{workspace, key.Kind, key.ID})
	err := s.db.QueryRowContext(ctx, query+filter, args...).Scan(destinations...)
	if errors.Is(err, sql.ErrNoRows) && key.Kind == "documents" {
		// Older document events may name the route's slug as their aggregate.
		var id string
		_, lookup := s.deliveryOwnerFilter(ctx, workspace, []any{workspace, metadataFingerprint([]byte(key.ID))})
		err = s.db.QueryRowContext(ctx, `SELECT r.record_key FROM metadata_catalog_relations r
			JOIN metadata_catalog c ON c.workspace_key=r.workspace_key AND c.field=r.field AND c.record_key=r.record_key
			WHERE r.workspace_key=? AND r.field='documents' AND r.relation IN ('slugId','previousSlugIds') AND r.value_hash=?`+filter+`
			ORDER BY CASE r.relation WHEN 'slugId' THEN 0 ELSE 1 END, c.collection_order LIMIT 1`,
			lookup...).Scan(&id)
		if err == nil {
			args[2] = id
			err = s.db.QueryRowContext(ctx, query+filter, args...).Scan(destinations...)
		}
	}
	if err != nil {
		return nil, err
	}
	result := make(map[string]any, len(fields))
	for i, field := range fields {
		value := values[i]
		if strings.HasSuffix(field, "Ids") {
			var ids []any
			if value.Valid {
				if err := json.Unmarshal([]byte(value.String), &ids); err != nil {
					return nil, err
				}
			}
			result[field] = ids
		} else {
			result[field] = value.String
		}
	}
	return result, nil
}

func TeamIsPublic(data *domain.Bootstrap, id string) bool {
	if id == "" {
		return false
	}
	seen := map[string]bool{}
	for ; id != ""; id = data.TeamSettings[id].ParentTeamID {
		index := slices.IndexFunc(data.Teams, func(team domain.Team) bool { return team.ID == id })
		if index < 0 || seen[id] || privateTeamBoundary(data.Teams[index], data.TeamSettings[id]) {
			return false
		}
		seen[id] = true
	}
	return true
}

// WebhookDeliveryRead owns the installed identity, routing and actor values
// used by one original accessor. Keep actor/routing reads open through enqueue.
type WebhookDeliveryRead struct {
	Data      domain.Bootstrap
	source    *metadataLogicalSource
	store     *SQLiteStore
	workspace string // Empty for a read pinned to an earlier generation.
	release   []func()
	once      sync.Once
}

func (r *WebhookDeliveryRead) Close() {
	if r != nil {
		r.once.Do(func() {
			r.Data = domain.Bootstrap{}
			if r.source != nil {
				r.source.Release()
				r.source = nil
			}
			for _, release := range r.release {
				release()
			}
			r.release = nil
		})
	}
}

// BeginWebhookDeliveryRead preserves the physical/default installed registry.
// Routing omits hooks the original routing/enqueue predicates always reject.
func (s *SQLiteStore) BeginWebhookDeliveryRead(ctx context.Context, workspace string, routing bool) (_ *WebhookDeliveryRead, found bool, err error) {
	if !s.BoundedMetadataEnabled() {
		return nil, false, ErrBoundedMetadataCoverage
	}
	ctx = context.WithValue(ctx, metadataWorkLeaseKey{}, nil)
	owner, found, err := s.BeginInstalledMetadataRead(ctx, workspace)
	if err != nil || !found {
		return nil, found, err
	}
	defer owner.Close()
	source, err := owner.retainSource(ctx, owner.workspace)
	if err != nil {
		return nil, true, err
	}
	r := &WebhookDeliveryRead{source: source, store: s}
	if !owner.pinned {
		r.workspace = owner.workspace
	}
	defer func() {
		if err != nil {
			r.Close()
		}
	}()
	if err := r.reserve(ctx, 64<<10); err != nil {
		return nil, true, err
	}
	if err := r.project(ctx, r.field("workspace"), reflect.ValueOf(&r.Data.Workspace).Elem(), strings.Fields("ID URLKey")); err != nil {
		return nil, true, err
	}
	if deliveryWorkspaceChanged(ctx, r.Data.Workspace.ID) {
		return nil, true, ErrResourceAccessChanged
	}
	if !routing {
		return r, true, nil
	}
	receivers, err := s.eventReceivers(ctx, owner, "webhooks")
	if err != nil {
		return nil, true, err
	}
	r.release = append(r.release, receivers.Release)
	if err := r.loadRoutingHooks(ctx, receivers); err != nil {
		return nil, true, err
	}
	return r, true, nil
}

func (r *WebhookDeliveryRead) loadRoutingHooks(ctx context.Context, receivers *metadataLogicalSource) error {
	index, _, _ := metadataLogicalField("webhooks")
	return receivers.fields[index].Children(ctx, func(_ reflect.Value, record metadataLogicalNode) error {
		var enabled, audit bool
		var emptyURL bool
		if err := record.Children(ctx, func(key reflect.Value, node metadataLogicalNode) error {
			switch key.String() {
			case "Enabled", "AuditLog":
				value, err := node.Value(ctx, 4096)
				if err != nil {
					return err
				}
				if key.String() == "Enabled" {
					enabled = value.Bool()
				} else {
					audit = value.Bool()
				}
			case "URL":
				var err error
				emptyURL, err = node.StringEqual(ctx, "")
				return err
			}
			return nil
		}); err != nil {
			return err
		}
		if !enabled || audit || emptyURL {
			return nil
		}
		var hook domain.Webhook
		if err := r.project(ctx, record, reflect.ValueOf(&hook).Elem(),
			strings.Fields("ID URL ResourceTypes TeamIDs TeamRestriction Enabled AuditLog PayloadVersion ManagedBy ApplicationClientID")); err != nil {
			return err
		}
		r.Data.Webhooks = append(r.Data.Webhooks, hook)
		return nil
	})
}

func (r *WebhookDeliveryRead) reserve(ctx context.Context, cost uint64) error {
	if cost > uint64(metadataWorkBytes()) {
		return ErrMetadataWorkBudget
	}
	_, release, err := r.store.tryAdmitAdditionalMetadataWork(ctx, int(cost))
	if err == nil {
		r.release = append(r.release, release)
	}
	return err
}

func (r *WebhookDeliveryRead) field(name string) metadataLogicalNode {
	index, _, _ := metadataLogicalField(name)
	return r.source.fields[index]
}

func (r *WebhookDeliveryRead) project(ctx context.Context, record metadataLogicalNode, target reflect.Value, fields []string) error {
	cost := uint64(4096)
	if err := record.Children(ctx, func(key reflect.Value, node metadataLogicalNode) error {
		if slices.Contains(fields, key.String()) {
			if node.cost > (uint64(metadataWorkBytes())-cost)/8 {
				return ErrMetadataWorkBudget
			}
			cost += node.cost * 8
		}
		return nil
	}); err != nil {
		return err
	}
	if err := r.reserve(ctx, cost); err != nil {
		return err
	}
	return record.Children(ctx, func(key reflect.Value, node metadataLogicalNode) error {
		if !slices.Contains(fields, key.String()) {
			return nil
		}
		value, err := node.Value(ctx, int(node.cost))
		if err != nil {
			return err
		}
		target.FieldByName(key.String()).Set(value)
		return nil
	})
}

// LoadUsers retains first-match actor fields. A workspace-member subject needs
// the complete user's JSON, including fields that are not actor properties.
func (r *WebhookDeliveryRead) LoadUsers(ctx context.Context, actorID, subjectID string, fullSubject bool) error {
	if r.source == nil {
		return errMetadataLogicalClosed
	}
	wanted := map[string]bool{}
	if actorID != "" {
		wanted[actorID] = false
	}
	if fullSubject {
		wanted[subjectID] = true
	}
	if len(wanted) == 0 {
		return ctx.Err()
	}
	loaded := map[string]bool{}
	if err := r.loadCurrentUsers(ctx, wanted, loaded); err != nil || len(loaded) == len(wanted) {
		return err
	}
	return r.field("users").Children(ctx, func(_ reflect.Value, record metadataLogicalNode) error {
		var matchID string
		matched := false
		if err := record.Children(ctx, func(key reflect.Value, node metadataLogicalNode) error {
			if key.String() != "ID" {
				return nil
			}
			for id := range wanted {
				if loaded[id] {
					continue
				}
				equal, err := node.StringEqual(ctx, id)
				if err != nil {
					return err
				}
				if equal {
					matchID, matched = id, true
					return nil
				}
			}
			return nil
		}); err != nil || !matched {
			return err
		}
		var user domain.User
		if wanted[matchID] {
			if record.cost > (uint64(metadataWorkBytes())-4096)/8 {
				return ErrMetadataWorkBudget
			}
			if err := r.reserve(ctx, record.cost*8+4096); err != nil {
				return err
			}
			value, err := record.WireValue(ctx, int(record.cost))
			if err != nil {
				return err
			}
			user = value.Interface().(domain.User)
		} else if err := r.project(ctx, record, reflect.ValueOf(&user).Elem(),
			strings.Fields("ID App Name DisplayName Email Username")); err != nil {
			return err
		}
		loaded[matchID] = true
		r.Data.Users = append(r.Data.Users, user)
		return nil
	})
}
