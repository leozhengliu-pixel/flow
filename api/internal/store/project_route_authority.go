package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"

	"flow/api/internal/domain"
	"flow/api/internal/telemetry"
)

// BeginProjectRouteAuthorization opens authority for a project's updates or
// audit history. A stale installed revision needs only the matching project
// headers and their team policy in the current SQL snapshot.
func (s *SQLiteStore) BeginProjectRouteAuthorization(ctx context.Context, workspace, principal string, key *domain.APIKey, ref string, updates bool) (*PointAuthorization, bool, error) {
	if principal == "" {
		return nil, false, ErrAuthForbidden
	}
	point, err := s.beginPointAuthorization(ctx, workspace, principal, key, 128<<10, nil)
	if errors.Is(err, ErrPointAuthorizationSource) && s.RecordJournalReady() {
		purpose := projectHistorySnapshot
		if updates {
			purpose = projectUpdatesSnapshot
		}
		read, policy, readErr := s.readProjectSnapshot(ctx, workspace, principal, key, ref, true, purpose)
		if readErr != nil {
			return nil, false, readErr
		}
		data := policy.metadata
		point = &PointAuthorization{owner: read, policy: *policy, Workspace: data.Workspace, Viewer: data.Viewer, Role: data.ViewerRole}
		if updates && policy.selected() && read.Allowed {
			point.updateReferenceDecisions = make(map[RecordKey]bool)
		}
		return point, read.Allowed, nil
	}
	if errors.Is(err, ErrPointAuthorizationSource) {
		// A database without journal authority keeps the compatibility lookup.
		fields := []string{"projects"}
		if updates {
			fields = append(fields, "projectUpdates", "initiatives", "initiativeRelations", "users")
		}
		point, err = s.BeginPointAuthorization(ctx, workspace, principal, key, fields...)
	}
	if err != nil {
		return nil, false, err
	}
	allowed, err := point.ProjectAllowed(ctx, ref)
	if err != nil {
		point.Close()
		return nil, false, err
	}
	return point, allowed, err
}

func (s *SQLiteStore) projectRouteInlineFields(ctx context.Context, tx *sqlTx, workspace string) ([]string, error) {
	return s.authorizationInlineFields(ctx, tx, workspace, []string{"projects", "initiatives", "teams", "teamSettings"})
}

func (s *SQLiteStore) authorizationInlineFields(ctx context.Context, tx *sqlTx, workspace string, fields []string) ([]string, error) {
	columns := make([]string, 0, len(fields))
	inline := make([]int, len(fields))
	dest := make([]any, 0, len(fields))
	for i, field := range fields {
		columns = append(columns, "CASE WHEN "+s.jsonText("data", metadataCollectionsKey+"."+field)+" IS NULL AND "+s.jsonText("data", field)+" IS NOT NULL THEN 1 ELSE 0 END")
		dest = append(dest, &inline[i])
	}
	if err := s.db.scanAuthorizationRow(ctx, tx, telemetry.AuthorizationMetadataRoot, telemetry.SQL,
		"SELECT "+strings.Join(columns, ",")+" FROM workspace_states WHERE workspace_key=?", []any{workspace}, dest...); err != nil {
		return nil, err
	}
	var out []string
	for i, field := range fields {
		if inline[i] != 0 {
			out = append(out, field)
		}
	}
	return out, nil
}

func (r *ResourceRead) authorizeProjectRoute(ctx context.Context, tx *sqlTx, policy *resourceAccessPolicy, ref string, inline, updates bool) error {
	workspace := policy.workspace
	lookup := strings.TrimSpace(ref)
	if lookup == "" {
		return nil
	}
	var candidates []domain.Project
	var err error
	if !inline {
		candidates, err = r.projectAuthorizationCandidates(ctx, tx, workspace, lookup)
		if err != nil {
			return err
		}
		match := resourceSlugIndex(candidates, lookup, domain.ProjectSlugKey, policy.projectVisible)
		r.Allowed = match >= 0 && policy.projectAllowed(candidates[match])
		if !r.Allowed || !updates {
			return nil
		}
	}
	parser, release, err := r.store.tryAdmitAdditionalMetadataWork(ctx, 2<<20)
	if err != nil {
		return err
	}
	defer release()
	parser = context.WithValue(parser, authorizationSnapshotKey{}, authorizationSnapshotScope{})
	fields := []string{"workspace", "projects"}
	if inline {
		if err := r.readDirectorySource(parser, tx, workspace, fields, true, nil); err != nil {
			return err
		}
		r.Allowed, err = (&ResourceAuthorizationRead{owner: r}).installed(ctx, policy, "projects", lookup)
		if err != nil || !r.Allowed || !updates {
			return err
		}
	}
	// Keep the exact-ID Pulse lookup and its update data at the same revision
	// that authorized the route.
	scope := authorizationSnapshotScope{projectUpdateParent: &ref}
	if !inline {
		scope.projectHeaders = []domain.Project{}
		if index := slices.IndexFunc(candidates, func(project domain.Project) bool { return project.ID == ref }); index >= 0 {
			scope.projectHeaders = append(scope.projectHeaders, candidates[index])
		}
	}
	parser = context.WithValue(parser, authorizationSnapshotKey{}, scope)
	return r.readSharedProjectUpdateSource(parser, tx, workspace, append(fields, "projectUpdates", "users"), ref, scope)
}

// Seek current and previous slugs and suffixes out of the catalog, then apply
// the canonical row's visibility and collection order to the candidates.
func (r *ResourceRead) projectAuthorizationCandidates(ctx context.Context, tx *sqlTx, workspace, ref string) ([]domain.Project, error) {
	s := r.store
	from := " FROM workspace_metadata_records p WHERE workspace_key=? AND field='projects'"
	args := []any{workspace}
	stage := telemetry.AuthorizationProject
	var phase, omissions int
	err := s.db.scanAuthorizationRow(ctx, tx, telemetry.AuthorizationCatalog, telemetry.SQL, `SELECT phase,omissions
		FROM metadata_catalog_collections WHERE workspace_key=? AND field='projects'`, args, &phase, &omissions)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if phase == 2 && omissions == 0 {
		relations, join := "metadata_catalog_relations", " JOIN workspace_metadata_records p"
		if s.dialect == "mysql" {
			relations += " FORCE INDEX (metadata_catalog_relation_idx)"
			join = " STRAIGHT_JOIN workspace_metadata_records p FORCE INDEX (PRIMARY)"
		}
		keys := `SELECT record_key FROM ` + relations + ` WHERE workspace_key=? AND field='projects' AND
			((relation IN ('id','slugId','previousSlugIds') AND value_hash=?) OR (relation='slugSuffix' AND value_hash=?))`
		point, pointArgs := s.authorizationRecordKey("record_key", ref)
		byID := `SELECT record_key FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND ` + point
		from = " FROM (" + keys + " UNION " + byID + ") aliases" + join + " ON p.workspace_key=? AND p.field='projects' AND p.record_key=aliases.record_key"
		args = append([]any{workspace, metadataFingerprint([]byte(ref)), metadataFingerprint([]byte(domain.SlugSuffix(ref))), workspace}, pointArgs...)
		args, stage = append(args, workspace), telemetry.AuthorizationProjectAlias
	} else if s.dialect == "mysql" {
		// An incomplete catalog cannot answer alias misses. Read project
		// headers in collection order until backfill has finished.
		from = " FROM workspace_metadata_records p FORCE INDEX (workspace_metadata_order_idx) WHERE workspace_key=? AND field='projects'"
	}
	keys, err := r.authorizationRecordKeys(ctx, tx, stage, from, args)
	if err != nil {
		return nil, err
	}
	var projects []domain.Project
	for _, key := range keys {
		value, err := r.canonicalAuthorizationHeader(ctx, tx, workspace, "projects", key, telemetry.AuthorizationProject,
			reflect.TypeFor[domain.Project](), []string{"ID", "SlugID", "PreviousSlugIDs", "TeamIDs"})
		if err != nil {
			return nil, err
		}
		project := value.Interface().(domain.Project)
		if domain.MatchSlugRef(ref, project.ID, project.SlugID, project.PreviousSlugIDs) != domain.SlugNoMatch {
			projects = append(projects, project)
		}
	}
	return projects, nil
}

func (s *SQLiteStore) authorizationRecordKey(column, id string) (string, []any) {
	if s.dialect == "sqlite" {
		return column + " IN (?,?)", []any{id, []byte(id)}
	}
	return s.metadataRecordKeyEquals(column, "?"), []any{id}
}

func (r *ResourceRead) authorizationRecordKeys(ctx context.Context, tx *sqlTx, stage telemetry.Stage, from string, args []any) ([]metadataRecoveryRowKey, error) {
	blob := "0"
	if r.store.dialect == "sqlite" {
		blob = "CASE WHEN typeof(p.record_key)='blob' THEN 1 ELSE 0 END"
	}
	var keys []metadataRecoveryRowKey
	query := "SELECT p.record_key," + blob + from + " ORDER BY p.collection_order,p.record_key"
	err := r.store.db.visitAuthorizationRowsFrom(ctx, tx, stage, telemetry.SQL, query, args, func(rows *sql.Rows) error {
		var key metadataRecoveryRowKey
		if err := rows.Scan(&key.id, &key.blob); err != nil {
			return err
		}
		if err := r.reserve(ctx, uint64(len(key.id))*4+256); err != nil {
			return err
		}
		keys = append(keys, key)
		return nil
	})
	return keys, err
}

func (r *ResourceRead) visitProjectRouteHeaders(ctx context.Context, tx *sqlTx, stage telemetry.Stage, header, from string, args []any, visit func([]byte) error) error {
	length := r.byteLength(header)
	query := "SELECT CASE WHEN " + length + "<=? THEN " + header + " END" + from
	return r.store.db.visitAuthorizationRowsFrom(ctx, tx, stage, telemetry.SQL, query, append([]any{MetadataRecordPageMaxBytes}, args...), func(rows *sql.Rows) error {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return err
		}
		if raw == nil {
			return ErrMetadataPageBudget
		}
		if err := r.reserve(ctx, uint64(len(raw))*32+4096); err != nil {
			return err
		}
		return visit(raw)
	})
}

// A selected key may expose references to other records in an update diff.
// Read only those IDs and their team policy at the update's authorization epoch.
func (r *PointAuthorization) projectUpdateReference(ctx context.Context, kind, id string) (bool, error) {
	if id == "" {
		return false, nil
	}
	key := RecordKey{kind, id}
	if visible, found := r.updateReferenceDecisions[key]; found {
		return visible, nil
	}
	p := r.policy
	s := p.store
	tx, err := s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	ctx = context.WithValue(ctx, workspaceReadKey{}, workspaceRead{database: s.db, workspace: p.workspace, reader: tx})
	stamp, epoch, err := s.accessStampAndEpochFrom(ctx, tx, p.workspace)
	if err != nil {
		return false, err
	}
	if stamp.workspaceID != p.stamp.workspaceID || epoch != p.epoch {
		return false, errors.Join(ErrAuthForbidden, ErrResourceAccessChanged)
	}
	if err := s.checkAuthorizationJournal(ctx, tx, p.workspace); err != nil {
		return false, err
	}
	inline, err := s.projectRouteInlineFields(ctx, tx, p.workspace)
	if err != nil {
		return false, err
	}
	owner := &ResourceRead{store: s}
	defer owner.Close()
	teams := projectDetailTeamPolicy{owner: owner, principal: p.metadata, inline: inline, point: true, rows: map[string]projectDetailTeamRow{}, snapshot: tx}
	var teamErr error
	p.pointContent = func(id string) bool {
		if teamErr != nil {
			return false
		}
		data, err := teams.load(ctx, id)
		if err != nil {
			teamErr = err
			return false
		}
		visible := visibleTeamSet(&data, r.Viewer.ID, r.Role)
		return viewerTeamScope(data, visible, r.Viewer.ID, r.Role).Content[id]
	}
	projects := func(id string) ([]domain.Project, error) {
		var result []domain.Project
		err := owner.visitAuthorizationReference(ctx, tx, p.workspace, "projects", id, inline, reflect.TypeFor[domain.Project](),
			[]string{"ID", "TeamIDs"}, func(value reflect.Value) {
				item := value.Interface().(domain.Project)
				if item.ID == id {
					result = append(result, item)
				}
			})
		return result, err
	}
	var visible bool
	if kind == "project" {
		items, err := projects(id)
		if err != nil {
			return false, err
		}
		visible = len(items) != 0 && p.projectVisible(items[0]) && slices.ContainsFunc(items[0].TeamIDs, p.teamAllowed)
	} else {
		var item domain.Initiative
		if err := owner.visitAuthorizationReference(ctx, tx, p.workspace, "initiatives", id, inline, reflect.TypeFor[domain.Initiative](),
			[]string{"ID", "LeadTeamID", "ContributingTeamIDs", "ProjectIDs"}, func(value reflect.Value) {
				candidate := value.Interface().(domain.Initiative)
				if item.ID == "" && candidate.ID == id {
					item = candidate
				}
			}); err != nil {
			return false, err
		}
		if item.ID != "" {
			data := domain.Bootstrap{}
			for _, project := range item.ProjectIDs {
				items, err := projects(project)
				if err != nil {
					return false, err
				}
				data.Projects = append(data.Projects, items...)
			}
			visible = p.initiativeReadable(data, item)
		}
	}
	if teamErr != nil {
		return false, teamErr
	}
	if err := r.owner.reserve(ctx, 256+uint64(len(id))*4); err != nil {
		return false, err
	}
	r.updateReferenceDecisions[key] = visible
	return visible, nil
}

func (r *ResourceRead) visitAuthorizationReference(ctx context.Context, tx *sqlTx, workspace, field, id string, inline []string, typ reflect.Type, fields []string, visit func(reflect.Value)) error {
	s := r.store
	if slices.Contains(inline, field) {
		from, args := s.inlineAuthorizationRecords(workspace, field, id)
		return r.visitProjectRouteHeaders(ctx, tx, telemetry.AuthorizationMetadataRoot, "data", from, args, func(raw []byte) error {
			value := reflect.New(typ)
			if err := json.Unmarshal(raw, value.Interface()); err != nil {
				return err
			}
			visit(value.Elem())
			return nil
		})
	}
	return r.visitCanonicalAuthorizationRecord(ctx, tx, workspace, field, id, telemetry.AuthorizationMetadataRows, typ, fields, func(value reflect.Value) error {
		visit(value)
		return nil
	})
}

func (r *ResourceRead) visitCanonicalAuthorizationRecord(ctx context.Context, tx *sqlTx, workspace, field, id string, stage telemetry.Stage, typ reflect.Type, fields []string, visit func(reflect.Value) error) error {
	s := r.store
	predicate, keyArgs := s.authorizationRecordKey("p.record_key", id)
	from := " FROM workspace_metadata_records p WHERE workspace_key=? AND field=? AND " + predicate
	keys, err := r.authorizationRecordKeys(ctx, tx, stage, from, append([]any{workspace, field}, keyArgs...))
	if err != nil {
		return err
	}
	for _, key := range keys {
		value, err := r.canonicalAuthorizationHeader(ctx, tx, workspace, field, key, stage, typ, fields)
		if err != nil {
			return err
		}
		if err := visit(value); err != nil {
			return err
		}
	}
	return nil
}
