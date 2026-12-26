package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"flow/api/internal/domain"
)

// Member displays and installation projections keep their original native
// directory semantics. Only principal checks opt into live authorization.
type applicationPolicyKey struct{}

// WithLiveApplicationPolicy resolves team and registration grants in the
// installation's SQL snapshot for work without a request principal.
func WithLiveApplicationPolicy(ctx context.Context) context.Context {
	if _, bound := ctx.Value(applicationPolicyKey{}).(string); bound {
		return ctx
	}
	return context.WithValue(ctx, applicationPolicyKey{}, "")
}

func applicationPolicyContext(ctx context.Context, userID, workspaceID string) context.Context {
	if !strings.HasPrefix(userID, "app_") {
		return ctx
	}
	return context.WithValue(ctx, applicationPolicyKey{}, workspaceID)
}

// A client can have several registrations, even in different workspaces.
// Intersect all of them in the transaction that read the installation.
func (r *ApplicationAccessRead) snapshotPolicy(ctx context.Context, tx *sqlTx, workspaceID string, pinned bool, policy domain.Bootstrap) (bool, error) {
	s := r.store
	home := r.Installation.WorkspaceKey
	if s.dialect == "postgres" && strings.IndexByte(home, '\x00') >= 0 {
		return false, ErrAuthForbidden
	}
	if !pinned {
		installed, err := s.exactInstalledPolicy(ctx, tx, home)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return false, ErrAuthForbidden
			}
			return false, err
		}
		if installed != nil {
			defer installed.Release()
			if workspaceID != "" && installed.Stamp().workspaceID != workspaceID {
				return false, ErrAuthForbidden
			}
			if err := r.teams(ctx, installed); err != nil {
				return false, err
			}
			return r.snapshotRegistry(ctx, tx, pinned, installed.Stamp().workspaceID)
		}
		work := &ResourceRead{store: s}
		defer work.Close()
		policy, _, _, err = s.readResidentWorkspacePolicy(ctx, tx, home, func(n uint64) error { return work.reserve(ctx, n) }, true, "teams", "teamSettings")
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return false, ErrAuthForbidden
			}
			return false, err
		}
	}
	if workspaceID != "" && policy.Workspace.ID != workspaceID {
		return false, ErrAuthForbidden
	}
	// Granted IDs share the policy's strings. Own their retained bytes even
	// after the snapshot or the temporary team projection has been released.
	for _, team := range policy.Teams {
		if err := r.charge(ctx, 1024+int64(len(team.ID))); err != nil {
			return false, err
		}
	}
	r.Installation.ResolveTeamAccess(policy.Teams, policy.TeamSettings)
	return r.snapshotRegistry(ctx, tx, pinned, policy.Workspace.ID)
}

// exactInstalledPolicy returns the installed directory only if this
// transaction proves it exact, with complete journal coverage. A replica
// that is behind gets nil and must read the policy rows from SQL.
func (s *SQLiteStore) exactInstalledPolicy(ctx context.Context, tx *sqlTx, workspace string) (*metadataLogicalSource, error) {
	stamp, err := readMetadataStampWithCoverage(ctx, tx, workspace)
	if errors.Is(err, ErrRecordJournalCoverage) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return s.retainInstalledSourceAt(ctx, workspace, stamp)
}

type registryCandidate struct {
	key       string
	uncertain bool
	found     bool
}

// A rename can put the installed directory on either side of the SQL
// snapshot. Sample immutable IDs together before SQL and let the snapshot
// name each workspace. Even without an installed home, the policy lookup
// by key above has already established its ID in this transaction.
func (r *ApplicationAccessRead) registryCandidates(ctx context.Context, homeID string) (map[string]registryCandidate, error) {
	type sample struct {
		id, key string
		source  *metadataLogicalSource
	}
	var sources []sample
	defer func() {
		for _, entry := range sources {
			if entry.source != nil {
				entry.source.Release()
			}
		}
	}()
	s := r.store
	err := func() error {
		s.mu.RLock()
		defer s.mu.RUnlock()
		resident := s.metadataResidency
		resident.mu.Lock()
		defer resident.mu.Unlock()
		if err := r.charge(ctx, int64(len(s.workspaces))*256); err != nil {
			return err
		}
		sources = make([]sample, 0, len(s.workspaces))
		for key := range s.workspaces {
			source := resident.logical[key]
			var id string
			if source != nil {
				id = source.Stamp().workspaceID
			} else {
				id = s.workspaces[key].Workspace.ID
			}
			if id == "" {
				return ErrBoundedMetadataCoverage
			}
			if id == homeID {
				continue
			}
			// Key activity and a subscription gap alone say nothing about
			// local registration writes. A local miss still needs the SQL filter.
			if source != nil {
				missing := source.behind.Load()
				if value, ok := resident.unpublished.Load(key); ok {
					mark := value.(*unpublishedWrite)
					missing = missing || mark.local || mark.unknown
				}
				if missing {
					source = nil
				} else if err := source.Retain(); err != nil {
					return err
				}
			}
			sources = append(sources, sample{id, key, source})
		}
		return nil
	}()
	if err != nil {
		return nil, err
	}
	// A direct match takes precedence over a filtered lookup of the same ID.
	candidates := map[string]registryCandidate{homeID: {key: r.Installation.WorkspaceKey}}
	for _, entry := range sources {
		if entry.source == nil {
			if _, found := candidates[entry.id]; !found {
				candidates[entry.id] = registryCandidate{uncertain: true}
			}
			continue
		}
		err := visitApplicationRegistrations(ctx, applicationAccessField(entry.source, "oauthApplications"), r.Installation.ClientID, func(metadataLogicalNode) error {
			candidates[entry.id] = registryCandidate{key: entry.key}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return candidates, ctx.Err()
}

func (r *ApplicationAccessRead) snapshotRegistry(ctx context.Context, tx *sqlTx, pinned bool, homeID string) (bool, error) {
	candidates, err := r.registryCandidates(ctx, homeID)
	if err != nil {
		return false, err
	}
	ids := sortedKeys(candidates)
	if r.store.dialect == "postgres" {
		for _, id := range ids {
			if strings.IndexByte(id, '\x00') >= 0 {
				return false, ErrMetadataRecordQuery
			}
		}
	}
	// Collect the stamps first and close each cursor before reusing the connection.
	type directory struct {
		key   string
		stamp copyStamp
	}
	var dirs []directory
	collect := func(from string, args []any) error {
		rows, err := tx.QueryContext(ctx, `SELECT w.workspace_key,w.workspace_id,
			(SELECT COALESCE(SUM(c.revision),0) FROM workspace_cache_revisions c WHERE c.workspace_key=w.workspace_key AND c.kind=?)
			FROM `+from, append([]any{cacheKindMetadata}, args...)...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var d directory
			if err := rows.Scan(&d.key, &d.stamp.workspaceID, &d.stamp.revision); err != nil {
				return err
			}
			candidate := candidates[d.stamp.workspaceID]
			if candidate.found {
				continue
			}
			candidate.found = true
			candidates[d.stamp.workspaceID] = candidate
			if err := r.charge(ctx, int64(len(d.key)+len(d.stamp.workspaceID))*2+512); err != nil {
				return err
			}
			dirs = append(dirs, d)
		}
		return errors.Join(rows.Err(), rows.Close())
	}
	for batch := range slices.Chunk(ids, recordFenceBatch) {
		if err := collect(r.registryFrom(batch, candidates)); err != nil {
			return false, err
		}
	}
	// Only a missing direct ID can need a successor lookup. A rename has
	// already matched by ID. If the key is gone too, this snapshot has
	// no registration there and the old installed grants cannot apply.
	var missing []string
	var keyWork int64
	for _, id := range ids {
		candidate := candidates[id]
		if id == homeID || candidate.uncertain || candidate.found {
			continue
		}
		if r.store.dialect == "postgres" && strings.IndexByte(candidate.key, '\x00') >= 0 {
			continue
		}
		keyWork += 16*int64(len(candidate.key)) + 64
		missing = append(missing, candidate.key)
	}
	if len(missing) != 0 {
		// One bound array covers missing keys from every ID batch without
		// exceeding a driver's parameter limit.
		if err := r.charge(ctx, keyWork); err != nil {
			return false, err
		}
		raw, err := json.Marshal(missing)
		if err != nil {
			return false, err
		}
		from := "json_each(?) k CROSS JOIN workspace_states w WHERE w.workspace_key=k.value"
		switch r.store.dialect {
		case "mysql":
			from = `JSON_TABLE(CONVERT(? USING utf8mb4), '$[*]' COLUMNS(k LONGTEXT PATH '$')) AS keys_found
				STRAIGHT_JOIN workspace_states w FORCE INDEX (PRIMARY) ON w.workspace_key=CAST(keys_found.k AS BINARY)`
		case "postgres":
			from = `jsonb_array_elements_text(?::jsonb) k(value)
				CROSS JOIN LATERAL (SELECT workspace_key,workspace_id FROM workspace_states WHERE workspace_key=k.value LIMIT 1) w`
		}
		if err := collect(from, []any{string(raw)}); err != nil {
			return false, err
		}
	}
	// Use the snapshot keys in byte order across all batches and collations.
	slices.SortFunc(dirs, func(a, b directory) int { return strings.Compare(b.key, a.key) })
	home := r.Installation.WorkspaceKey
	found := false
	for _, d := range dirs {
		match, err := r.registryAt(ctx, tx, d.key, d.stamp, !pinned || d.key == home, !found)
		if err != nil {
			return false, err
		}
		found = found || match
	}
	return found, nil
}

func (r *ApplicationAccessRead) registryFrom(ids []string, candidates map[string]registryCandidate) (string, []any) {
	dialect := r.store.dialect
	var direct []string
	for _, id := range ids {
		if !candidates[id].uncertain {
			direct = append(direct, id)
		}
	}
	var args []any
	from := "workspace_states w WHERE "
	where := ""
	switch {
	case len(ids) == 1:
		where = indexedIdentityBind(dialect, "w.workspace_id", ids[0], &args)
	case dialect == "postgres":
		// Keep a point lookup per ID even when a cold batch covers a
		// large fraction of the table.
		values := strings.TrimSuffix(strings.Repeat("(?),", len(ids)), ",")
		from = "(VALUES " + values + ") k(id) CROSS JOIN LATERAL (SELECT workspace_key,workspace_id FROM workspace_states w WHERE "
		where = "w.workspace_id=k.id"
		for _, id := range ids {
			args = append(args, id)
		}
	default:
		where, args = bindList("w.workspace_id", ids)
		if dialect == "mysql" {
			from = "workspace_states w FORCE INDEX (workspace_id) WHERE "
			exact, values := bindList("CAST(w.workspace_id AS BINARY)", ids)
			where += " AND " + exact
			args = append(args, values...)
		}
	}
	if len(direct) != len(ids) {
		filter, inputs := r.registryFilter()
		if len(direct) > 0 {
			column := "w.workspace_id"
			if dialect == "mysql" {
				column = "CAST(w.workspace_id AS BINARY)"
			}
			known, values := bindList(column, direct)
			filter = "CASE WHEN " + known + " THEN TRUE ELSE (" + filter + ") END"
			args = append(args, values...)
		}
		where += " AND (" + filter + ")"
		args = append(args, inputs...)
	}
	if dialect == "postgres" && len(ids) > 1 {
		where += " LIMIT 1) w"
	}
	return from + where, args
}

// Split rows can be addressed by the workspace/field index. A legacy root
// may have duplicate, escaped or case-folded field names. Only skip it when
// the ASCII client value is absent and no JSON escape could encode it.
// The typed reader below still decides every match.
func (r *ApplicationAccessRead) registryFilter() (string, []any) {
	client := r.Installation.ClientID
	if client == "" || len(client) > 191 || strings.IndexFunc(client, func(c rune) bool { return c < 32 || c > 126 }) >= 0 {
		return "1=1", nil
	}
	split := `SELECT 1 FROM workspace_metadata_records m WHERE m.workspace_key=w.workspace_key AND m.field='oauthApplications'`
	inline := `INSTR(w.data,?)>0 OR INSTR(w.data,?)>0`
	if r.store.dialect == "postgres" {
		// Keep the split check correlated to the selected root.
		split += " OFFSET 0"
		inline = `POSITION(? IN w.data)>0 OR POSITION(? IN w.data)>0`
	}
	return "EXISTS(" + split + ") OR " + inline, []any{[]byte(client), []byte{'\\'}}
}

func (r *ApplicationAccessRead) registryAt(ctx context.Context, tx *sqlTx, key string, stamp copyStamp, allowInstalled, display bool) (bool, error) {
	s := r.store
	read := &ResourceRead{store: s}
	defer read.Close()
	if allowInstalled {
		var err error
		read.source, err = s.retainInstalledSourceAt(ctx, key, stamp)
		if err != nil {
			return false, err
		}
	}
	if read.source == nil {
		parser, release, err := s.tryAdmitAdditionalMetadataWork(ctx, 2<<20)
		if err != nil {
			return false, err
		}
		defer release()
		if s.metadataResidency.requireCoverage {
			if err := s.checkAuthorizationJournal(ctx, tx, key); err != nil {
				return false, err
			}
		}
		parser = context.WithValue(parser, authorizationSnapshotKey{}, authorizationSnapshotScope{})
		if err := read.readDirectorySource(parser, tx, key, []string{"workspace", "oauthApplications"}, false, nil); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return false, ErrConcurrentWrite
			}
			return false, err
		}
	}
	return r.registrationScopes(ctx, []*metadataLogicalSource{read.source}, display)
}
