package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"flow/api/internal/domain"
	"flow/api/internal/telemetry"
)

// PrepareProjectRead selects the project and its policy in one SQL snapshot.
// The caller validates the returned access again before delivering the detail.
func (s *SQLiteStore) PrepareProjectRead(ctx context.Context, workspace, principal string, key *domain.APIKey, ref string) (*ResourceRead, AccessContext, error) {
	return s.prepareProjectRead(ctx, workspace, principal, key, ref, false)
}

func (s *SQLiteStore) prepareProjectRead(ctx context.Context, workspace, principal string, key *domain.APIKey, ref string, point bool) (*ResourceRead, AccessContext, error) {
	ref = strings.TrimSpace(ref)
	if workspace == "" || principal == "" || ref == "" {
		return nil, AccessContext{}, ErrAuthForbidden
	}
	read, policy, err := s.readProjectSnapshot(ctx, workspace, principal, key, ref, point, projectDetailSnapshot)
	var access AccessContext
	if errors.Is(err, errProjectDetailTeamIdentity) {
		// Use the resource policy's collection order and JSON identities
		// when a team reference cannot be resolved by its physical key.
		access, err = s.ResolveAccess(ctx, workspace, principal, key)
		if err != nil {
			return nil, AccessContext{}, err
		}
		read, err = s.BeginResourceRead(ctx, access, "projects", ref)
	} else if err == nil {
		access = AccessContext{WorkspaceID: policy.stamp.workspaceID, PrincipalID: principal, AuthzEpoch: policy.epoch, policy: policy}
	}
	if err != nil {
		return nil, AccessContext{}, err
	}
	if !read.Allowed && !issueRecordSQLSnapshot(ctx) {
		if err := s.ValidateAccess(ctx, access); err != nil {
			read.Close()
			return nil, AccessContext{}, err
		}
	}
	return read, access, nil
}

type projectSnapshotPurpose uint8

const (
	projectDetailSnapshot projectSnapshotPurpose = iota
	projectHistorySnapshot
	projectUpdatesSnapshot
)

func (s *SQLiteStore) readProjectSnapshot(ctx context.Context, workspace, principal string, key *domain.APIKey, ref string, point bool, purpose projectSnapshotPurpose) (_ *ResourceRead, _ *resourceAccessPolicy, err error) {
	authorityOnly := purpose != projectDetailSnapshot
	ctx = context.WithValue(ctx, metadataWorkLeaseKey{}, nil)
	read := &ResourceRead{store: s}
	defer func() {
		if err != nil {
			read.Close()
		}
	}()
	if err := read.reserve(ctx, 2<<20); err != nil {
		return nil, nil, err
	}
	var tx *sqlTx
	var stamp copyStamp
	var epoch string
	if snapshot, ok := ctx.Value(workspaceReadKey{}).(workspaceRead); ok && snapshot.database == s.db {
		if snapshot.workspace != workspace || snapshot.reader == nil {
			return nil, nil, ErrResourceAccessChanged
		}
		tx = snapshot.reader
		stamp, epoch, _ = s.pinnedSnapshotStamp(ctx, tx, workspace)
	} else {
		tx, err = s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
		if err != nil {
			return nil, nil, err
		}
		defer tx.Rollback()
		ctx = context.WithValue(ctx, workspaceReadKey{}, workspaceRead{database: s.db, workspace: workspace, reader: tx})
	}
	if epoch == "" {
		stamp, epoch, err = s.accessStampAndEpoch(ctx, workspace)
		if err != nil {
			return nil, nil, err
		}
	}
	var rootID string
	query := "SELECT " + s.jsonText("data", "workspace.id")
	dest := []any{&rootID}
	query += " FROM workspace_states WHERE workspace_key=?"
	if err := s.db.scanAuthorizationRow(ctx, tx, telemetry.AuthorizationMetadataRoot, telemetry.SQL, query, []any{workspace}, dest...); err != nil {
		return nil, nil, err
	}
	if rootID == "" || rootID != stamp.workspaceID {
		return nil, nil, ErrAuthForbidden
	}
	if authorityOnly || s.metadataResidency != nil && s.metadataResidency.requireCoverage {
		if err := s.checkAuthorizationJournal(ctx, tx, workspace); err != nil {
			return nil, nil, err
		}
	}
	data := domain.Bootstrap{Workspace: domain.Workspace{ID: stamp.workspaceID, URLKey: workspace}}
	data.Viewer, data.ViewerRole, _, err = s.readResourcePrincipal(read.metadataOutputContext(ctx), stamp.workspaceID, principal, false,
		func(bytes uint64) error { return read.reserve(ctx, bytes) })
	if err != nil {
		return nil, nil, err
	}
	var inline []string
	if authorityOnly {
		inline, err = s.projectRouteInlineFields(ctx, tx, workspace)
	} else {
		fields := append(slices.Clone(resourceReadCanonicalFields), "teams", "teamSettings")
		inline, err = s.inlineMetadataFields(ctx, tx, workspace, fields...)
	}
	if err != nil {
		return nil, nil, err
	}
	policy := &resourceAccessPolicy{
		store: s, workspace: workspace, principal: principal, stamp: stamp, epoch: epoch,
		key: resourceAccessCredential(key), metadata: data, projectRef: ref,
	}
	teams := projectDetailTeamPolicy{owner: read, principal: data, inline: inline, point: point && epoch != "", rows: map[string]projectDetailTeamRow{}}
	if authorityOnly || issueRecordSQLSnapshot(ctx) {
		teams.snapshot = tx
	}
	contents := map[string]bool{}
	var policyErr error
	policy.pointContent = func(id string) bool {
		if value, found := contents[id]; found {
			return value
		}
		if policyErr != nil {
			return false
		}
		teamPolicy, loadErr := teams.load(ctx, id)
		if loadErr != nil {
			policyErr = loadErr
			return false
		}
		visible := visibleTeamSet(&teamPolicy, data.Viewer.ID, data.ViewerRole)
		allowed := viewerTeamScope(teamPolicy, visible, data.Viewer.ID, data.ViewerRole).Content[id]
		contents[id] = allowed
		return allowed
	}
	if authorityOnly {
		if err = read.authorizeProjectRoute(ctx, tx, policy, ref, slices.Contains(inline, "projects"), purpose == projectUpdatesSnapshot); err != nil {
			return nil, nil, err
		}
	} else if slices.ContainsFunc(inline, func(field string) bool { return slices.Contains(resourceReadCanonicalFields, field) }) {
		fields := append(slices.Clone(resourceReadCanonicalFields), "workspace", "viewer", "states")
		parser, release, sourceErr := s.tryAdmitAdditionalMetadataWork(ctx, 2<<20)
		if sourceErr != nil {
			return nil, nil, sourceErr
		}
		sourceErr = read.readDirectorySource(parser, tx, workspace, fields, true, nil)
		release()
		if sourceErr != nil {
			return nil, nil, sourceErr
		}
		source, sourceErr := read.installed(ctx, policy, "projects", ref)
		if sourceErr != nil {
			return nil, nil, sourceErr
		}
		if policyErr == nil {
			read.Data, read.Allowed, err = resourceReadMetadata(policy, source, "projects", ref)
		}
	} else if readErr := read.readProjectRecords(ctx, tx, policy, ref); readErr != nil {
		return nil, nil, readErr
	}
	if policyErr != nil {
		return nil, nil, policyErr
	}
	if err != nil {
		return nil, nil, err
	}
	if authorityOnly {
		policy.pointContent = nil
		return read, policy, ctx.Err()
	}
	policyForDocument := func(document domain.Document) (domain.Bootstrap, error) {
		return teams.load(ctx, documentPolicyTeamIDs(document)...)
	}
	if err := read.filterRestrictedDocumentLinks(ctx, policy, &read.Data, policyForDocument); err != nil {
		return nil, nil, err
	}
	// The handoff retains only the proof. The policy closures belong to this
	// snapshot and cannot query after its transaction has ended.
	policy.pointContent = nil
	policy.metadata = domain.Bootstrap{Workspace: data.Workspace}
	if epoch == "" {
		raw, err := json.Marshal(struct {
			Role    string
			Teams   map[string]projectDetailTeamRow
			Allowed bool
			Detail  []domain.Project
		}{data.ViewerRole, teams.rows, read.Allowed, read.Data.Projects})
		if err != nil {
			return nil, nil, err
		}
		policy.epoch = "compat:" + metadataFingerprint(raw)
	}
	return read, policy, ctx.Err()
}

func (s *SQLiteStore) validateProjectRead(ctx context.Context, policy *resourceAccessPolicy) error {
	if !strings.HasPrefix(policy.epoch, "compat:") {
		return policy.validatePointRead(ctx)
	}
	if snapshot, ok := ctx.Value(workspaceReadKey{}).(workspaceRead); ok && snapshot.database == s.db {
		if s.db.Stats().MaxOpenConnections == 1 {
			return ErrRecordJournalUnavailable
		}
		ctx = context.WithValue(ctx, workspaceReadKey{}, workspaceRead{})
	}
	read, current, err := s.readProjectSnapshot(ctx, policy.workspace, policy.principal, policy.key, policy.projectRef, false, projectDetailSnapshot)
	if errors.Is(err, errProjectDetailTeamIdentity) {
		return errors.Join(ErrAuthForbidden, ErrResourceAccessChanged)
	}
	if err != nil {
		return err
	}
	read.Close()
	if current.stamp != policy.stamp || current.epoch != policy.epoch {
		return errors.Join(ErrAuthForbidden, ErrResourceAccessChanged)
	}
	return nil
}

func (r *ResourceRead) readProjectRecords(ctx context.Context, tx *sqlTx, policy *resourceAccessPolicy, ref string) error {
	pinned := issueRecordSQLSnapshot(ctx)
	var exact string
	if state := r.store.pinnedSnapshotState(ctx, policy.workspace, policy.stamp.workspaceID); pinned && state != nil && state.projectSource != nil {
		source := state.projectSource
		var live int
		if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM record_versions WHERE workspace_key=? AND field='projects' AND deleted=0", policy.workspace).Scan(&live); err != nil {
			return err
		}
		if lookup, _ := savedProjectIndex(source, nil, policy.stamp); lookup != nil && len(lookup.rows) == live && source.Retain() == nil {
			r.source = source
			if matches := lookup.exactMatches(ref); len(matches) == 1 {
				exact = lookup.rows[matches[0]].id
			}
		}
	}
	keys, candidates, err := r.projectCandidates(ctx, tx, policy.workspace, ref, policy.epoch != "", exact)
	if err != nil {
		return err
	}
	if exact != "" && (len(candidates) != 1 || !policy.projectAllowed(candidates[0]) || policy.selected() && len(candidates[0].TeamIDs) == 0) {
		keys, candidates, err = r.projectCandidates(ctx, tx, policy.workspace, ref, policy.epoch != "", "")
		if err != nil {
			return err
		}
	}
	index, allowed := selectResourceProject(policy, candidates, ref)
	r.Allowed = allowed
	if index < 0 {
		return nil
	}
	project, err := r.projectDetailRecord(ctx, policy.workspace, keys[index])
	if err != nil {
		return err
	}
	if candidate := candidates[index]; project.ID != candidate.ID || !slices.Equal(project.TeamIDs, candidate.TeamIDs) {
		return ErrMetadataRecordQuery
	}
	source := domain.Bootstrap{Projects: []domain.Project{project}}
	// Freshly written projects can contain values that load-time normalization
	// would change. Compare with the installed copy before applying defaults.
	if r.store.BoundedMetadataEnabled() {
		if !pinned {
			r.source, err = r.store.retainMetadataLogicalSource(metadataLogicalUnpinnedContext(ctx), policy.workspace)
			if err != nil && !errors.Is(err, ErrBoundedMetadataCoverage) {
				return err
			}
		}
		err = r.compatibility(ctx, policy, &source)
		if errors.Is(err, ErrBoundedMetadataCoverage) && r.source != nil {
			// A partial installation may have no comparable project body.
			r.source.Release()
			r.source = nil
			err = r.compatibility(ctx, policy, &source)
		}
	} else {
		err = r.store.resourceReadCompatibility(ctx, policy, &source)
	}
	if err != nil {
		return err
	}
	// Compatibility can return early when the stored project matches the
	// installed copy. This does not certify its embedded users.
	if len(source.Users) == 0 {
		indexed := false
		if r.source != nil && r.source.Stamp() == policy.stamp && !r.source.behind.Load() {
			_, indexed = r.installedProjectDisplayReady()
		}
		if indexed {
			err = r.overlayInstalledProjectDetail(ctx, source.Projects)
		} else {
			err = r.overlaySQLProjectDetail(ctx, tx, policy.workspace, &source.Projects[0])
		}
		if err != nil {
			return err
		}
	}
	if err := r.references(ctx, policy, &source); err != nil {
		return err
	}
	r.Data.Projects = []domain.Project{projectDetailProjection(policy, source, source.Projects[0])}
	return nil
}

func (r *ResourceRead) projectDetailRecord(ctx context.Context, workspace string, key any) (domain.Project, error) {
	s := r.store
	var project domain.Project
	body := projectRecordWithoutProgressSQL(s.dialect)
	where := " FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND " + s.metadataRecordKeyEquals("record_key", "?")
	var size int64
	if err := s.db.QueryRowContext(ctx, "SELECT "+r.byteLength(body)+where, workspace, key).Scan(&size); err != nil {
		return project, err
	}
	if size < 0 || size > int64(metadataWorkBytes())/16 {
		return project, ErrMetadataWorkBudget
	}
	// The SQL and decoder copies of the body are temporary. The separate
	// structural charge stays with the owned project through encoding.
	_, release, err := s.tryAdmitAdditionalMetadataWork(ctx, int(size)*4+4096)
	if err != nil {
		return project, err
	}
	defer release()
	var raw []byte
	if err := s.db.QueryRowContext(ctx, "SELECT "+body+where, workspace, key).Scan(&raw); err != nil {
		return project, err
	}
	work, err := metadataAggregatePayloadJSONWork(ctx, raw)
	if err != nil {
		return project, err
	}
	if err := r.reserve(ctx, work); err != nil {
		return project, err
	}
	err = json.Unmarshal(raw, &project)
	return project, err
}

func (r *ResourceRead) projectCandidates(ctx context.Context, tx *sqlTx, workspace, ref string, journal bool, exact string) ([]any, []domain.Project, error) {
	s := r.store
	from := " FROM workspace_metadata_records"
	where := "workspace_key=? AND field='projects'"
	args := []any{workspace}
	if exact != "" {
		point, values := s.authorizationRecordKey("record_key", exact)
		where += " AND " + point
		args = append(args, values...)
	} else if journal && tx.journalToken == "" && (!s.db.appCapture.Load() || s.db.captureTriggers.Load()) {
		var phase, omissions int
		err := tx.QueryRowContext(ctx, `SELECT phase,omissions FROM metadata_catalog_collections
			WHERE workspace_key=? AND field='projects'`, workspace).Scan(&phase, &omissions)
		missing := errors.Is(err, sql.ErrNoRows)
		if err != nil && !missing {
			return nil, nil, err
		}
		// A shadow backfill writes a checkpoint with its first rows. Without
		// one, existing summaries came from journal writes or repair.
		if missing || phase == 2 {
			err = checkRecordJournalCoverage(ctx, tx, workspace)
			if err == nil {
				// Seek matching aliases. Canonical rows verify matches and
				// determine precedence using their collection order.
				where += ` AND record_key IN (
					SELECT record_key FROM metadata_catalog_relations
					WHERE workspace_key=? AND field='projects' AND (
						(relation IN ('id','slugId','previousSlugIds') AND value_hash=?) OR
						(relation='slugSuffix' AND value_hash=?))`
				args = append(args, workspace, metadataFingerprint([]byte(ref)), metadataFingerprint([]byte(domain.SlugSuffix(ref))))
				if missing || omissions != 0 {
					if s.dialect == "postgres" {
						// A set difference avoids PostgreSQL comparing the two key
						// collections in a nested loop when its row estimates are low.
						where += ` UNION (
							SELECT record_key FROM workspace_metadata_records WHERE workspace_key=? AND field='projects'
							EXCEPT SELECT record_key FROM metadata_catalog WHERE workspace_key=? AND field='projects' AND omitted=0)`
					} else {
						where += ` UNION SELECT p.record_key FROM workspace_metadata_records p
							WHERE p.workspace_key=? AND p.field='projects' AND NOT EXISTS (
								SELECT 1 FROM metadata_catalog c WHERE c.workspace_key=? AND c.field='projects'
								AND c.record_key=p.record_key AND c.omitted=0)`
					}
					args = append(args, workspace, workspace)
				}
				where += ")"
			} else if !errors.Is(err, ErrRecordJournalCoverage) {
				return nil, nil, err
			}
		}
	}
	header := s.projectDetailHeader("id", "slugId", "previousSlugIds")
	release, err := r.transientRows(ctx, []string{"record_key", header}, where, args...)
	if err != nil {
		return nil, nil, err
	}
	defer release()
	rows, err := tx.QueryContext(ctx, "SELECT record_key,"+header+from+" WHERE "+where+" ORDER BY collection_order,record_key", args...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var keys []any
	var projects []domain.Project
	for rows.Next() {
		var key any
		var raw []byte
		if err := rows.Scan(&key, &raw); err != nil {
			return nil, nil, err
		}
		var item domain.Project
		if err := json.Unmarshal(raw, &item); err != nil {
			return nil, nil, err
		}
		if domain.MatchSlugRef(ref, item.ID, item.SlugID, item.PreviousSlugIDs) == domain.SlugNoMatch {
			continue
		}
		if err := r.reserve(ctx, uint64(len(captureString(key))+len(raw))*32+4096); err != nil {
			return nil, nil, err
		}
		keys, projects = append(keys, key), append(projects, item)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	rows.Close()
	teams := s.projectDetailHeader("teamIds")
	for start, width := 0, MetadataRecordBatchMaxKeys; start < len(keys); {
		page := keys[start:min(start+width, len(keys))]
		match := s.metadataRecordKeyEquals("record_key", "?")
		if len(page) > 1 {
			bind := recordJournalIdentitySQL(s.dialect, "?")
			match = "record_key IN (" + bind + strings.Repeat(","+bind, len(page)-1) + ")"
		}
		where := "workspace_key=? AND field='projects' AND " + match
		args := append([]any{workspace}, page...)
		admission := context.WithValue(ctx, optionalResourceWindowKey{}, len(page) > 1)
		if err := r.preflight(admission, []string{teams}, where, args...); err != nil {
			if len(page) > 1 && errors.Is(err, ErrMetadataWorkBudget) {
				width = 1
				continue
			}
			return nil, nil, err
		}
		// The same physical keys in the same snapshot and collection order.
		headers, err := queryStrings(ctx, tx, "SELECT "+teams+from+" WHERE "+where+" ORDER BY collection_order,record_key", args...)
		if err != nil {
			return nil, nil, err
		}
		if len(headers) != len(page) {
			return nil, nil, sql.ErrNoRows
		}
		for i, raw := range headers {
			if err := json.Unmarshal([]byte(raw), &projects[start+i]); err != nil {
				return nil, nil, err
			}
		}
		start += len(page)
	}
	return keys, projects, nil
}
