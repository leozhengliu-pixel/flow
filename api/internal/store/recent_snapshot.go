package store

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"

	"flow/api/internal/domain"
	"flow/api/internal/telemetry"
)

// BeginRecentAuthorization evaluates the whole reference chain before releasing
// the snapshot. Validate the decision against live authority before the upsert.
func (s *SQLiteStore) BeginRecentAuthorization(ctx context.Context, workspace, principal string, key *domain.APIKey, kind, id string) (*PointAuthorization, bool, error) {
	if principal == "" {
		return nil, false, ErrAuthForbidden
	}
	request := &pointRecovery{recent: &RecordKey{Kind: kind, ID: id}}
	point, err := s.beginPointAuthorization(ctx, workspace, principal, key, 128<<10, request)
	if err != nil {
		return nil, false, err
	}
	return point, point.owner.Allowed, nil
}

// Only live during the stale decision. The team predicates used by the
// installed reader return bool, so propagate any lookup failure at the boundary.
type recentSnapshot struct {
	ctx   context.Context
	teams projectDetailTeamPolicy
	err   error
}

func (r *PointAuthorization) startRecentSnapshot(ctx context.Context, tx *sqlTx) error {
	s, workspace := r.owner.store, r.policy.workspace
	var rootID string
	query := "SELECT " + s.jsonText("data", "workspace.id") + " FROM workspace_states WHERE workspace_key=?"
	if err := s.db.scanAuthorizationRow(ctx, tx, telemetry.AuthorizationMetadataRoot, telemetry.SQL, query, []any{workspace}, &rootID); err != nil {
		return err
	}
	if rootID == "" || rootID != r.Workspace.ID {
		return ErrMetadataRecordQuery
	}
	if s.metadataResidency.requireCoverage {
		if err := s.checkAuthorizationJournal(ctx, tx, workspace); err != nil {
			return err
		}
	}
	fields := []string{"teams", "teamSettings", "projects", "initiatives", "documents", "releases", "releasePipelines", "savedViews", "customers"}
	inline, err := s.authorizationInlineFields(ctx, tx, workspace, fields)
	if err != nil {
		return err
	}
	r.recent = &recentSnapshot{ctx: ctx, teams: projectDetailTeamPolicy{
		owner: r.owner, principal: r.policy.metadata, inline: inline, point: true, rows: map[string]projectDetailTeamRow{}, snapshot: tx,
	}}
	return nil
}

func (s *recentSnapshot) teamPolicy(ids []string) domain.Bootstrap {
	if s.err != nil {
		return domain.Bootstrap{}
	}
	var data domain.Bootstrap
	data, s.err = s.teams.load(s.ctx, ids...)
	return data
}

func (s *recentSnapshot) record(ctx context.Context, kind, id string, fields []string) (reflect.Value, error) {
	p := &s.teams
	_, field, ok := metadataLogicalField(kind)
	if !ok || field.Type.Kind() != reflect.Slice {
		return reflect.Value{}, ErrMetadataRecordQuery
	}
	typ := field.Type.Elem()
	if kind == "documents" {
		// The newest version in a stored row can name the document's own text
		// as its body, which domain.Document cannot hold.
		typ = reflect.TypeFor[documentSaveHeader]()
	}
	var result reflect.Value
	err := p.owner.visitAuthorizationReference(ctx, p.snapshot, p.principal.Workspace.URLKey, kind, id, p.inline, typ, append(fields, "ID"), func(value reflect.Value) {
		if !result.IsValid() && value.FieldByName("ID").String() == id {
			result = value
		}
	})
	if err == nil && kind == "documents" && result.IsValid() {
		h := result.Interface().(documentSaveHeader)
		document := domain.Document{ID: h.ID, Creator: h.Creator, Permissions: h.Permissions, Restricted: h.Restricted,
			TeamIDs: h.TeamIDs, InheritedTeamIDs: h.InheritedTeamIDs, ArchivedAt: h.ArchivedAt}
		normalizeDocumentPermissions(&document)
		result = reflect.ValueOf(document)
	}
	return result, err
}

// Legacy embedded documents have no standalone record or parent pointer.
// Filter the resource arrays in SQL and authorize only matching parent headers.
func (r *PointAuthorization) recentSnapshotParents(ctx context.Context, kind, id string) (bool, error) {
	p := &r.recent.teams
	s := r.owner.store
	workspace := r.policy.workspace
	from := " FROM workspace_metadata_records p"
	where := " WHERE p.workspace_key=? AND p.field=? AND "
	args := []any{workspace, kind}
	if slices.Contains(p.inline, kind) {
		from = s.inlineRecentParents(kind)
		where = " WHERE "
		args = []any{workspace}
	}
	links, resourceID, documentID, resourceType := "json_each(p.data,'$.resources') link", "link.value->>'$.id'", "link.value->>'$.documentId'", "link.value->>'$.type'"
	switch s.dialect {
	case "mysql":
		links = "JSON_TABLE(CONVERT(p.data USING utf8mb4),'$.resources[*]' COLUMNS(body JSON PATH '$')) link"
		resourceID, documentID, resourceType = "link.body->>'$.id'", "link.body->>'$.documentId'", "link.body->>'$.type'"
	case "postgres":
		links = "json_array_elements(NULLIF((flow_utf8(p.data)::json->'resources')::text,'null')::json) link(body)"
		resourceID, documentID, resourceType = "link.body->>'id'", "link.body->>'documentId'", "link.body->>'type'"
	}
	if kind == "initiatives" {
		resourceID = "COALESCE(NULLIF(" + documentID + ",'')," + resourceID + ")"
	}
	match := s.metadataRecordKeyEquals(resourceType, "'document'") + " AND " + s.metadataRecordKeyEquals(resourceID, "?")
	if s.dialect == "mysql" {
		// Keep JSON_TABLE lateral to the parent row. MySQL can evaluate a
		// correlated EXISTS before its outer JSON input is available.
		from += " JOIN " + links + where + match
	} else {
		from += where + "EXISTS (SELECT 1 FROM " + links + " WHERE " + match + ")"
	}
	args = append(args, id)
	// Check each matching occurrence, including duplicate IDs in older
	// inline arrays. Finish the cursor before loading its team policy.
	var projects []domain.Project
	var initiatives []domain.Initiative
	projection := s.projectDetailHeader("teamIds")
	if kind == "initiatives" {
		projection = s.projectDetailHeader("leadTeamId", "contributingTeamIds", "projectIds")
	}
	err := r.owner.visitProjectRouteHeaders(ctx, p.snapshot, telemetry.AuthorizationMetadataRows, projection, from, args, func(raw []byte) error {
		if kind == "projects" {
			var project domain.Project
			if err := json.Unmarshal(raw, &project); err != nil {
				return err
			}
			projects = append(projects, project)
		} else {
			var initiative domain.Initiative
			if err := json.Unmarshal(raw, &initiative); err != nil {
				return err
			}
			initiatives = append(initiatives, initiative)
		}
		return nil
	})
	if err != nil {
		return false, err
	}
	for _, project := range projects {
		if r.policy.projectVisible(project) && (!r.policy.selected() || slices.ContainsFunc(project.TeamIDs, r.policy.teamAllowed)) {
			return true, nil
		}
	}
	for _, initiative := range initiatives {
		if visible, err := r.recentInitiativeVisible(ctx, initiative); err != nil || visible {
			return visible, err
		}
	}
	return false, nil
}

func (s *SQLiteStore) inlineRecentParents(field string) string {
	switch s.dialect {
	case "mysql":
		return ` FROM (SELECT CAST(item.body AS BINARY) AS data FROM workspace_states w
			JOIN JSON_TABLE(CONVERT(w.data USING utf8mb4),'$.` + field + `[*]' COLUMNS(body JSON PATH '$')) item
			WHERE w.workspace_key=?) p`
	case "postgres":
		return ` FROM (SELECT convert_to(item.body::text,'UTF8') AS data FROM workspace_states w,
			json_array_elements(flow_utf8(w.data)::json->'` + field + `') item(body) WHERE w.workspace_key=?) p`
	default:
		return ` FROM (SELECT item.value AS data FROM workspace_states w,json_each(w.data,'$.` + field + `') item
			WHERE w.workspace_key=?) p`
	}
}
