package store

import (
	"context"
	"database/sql"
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
			return r.snapshotRegistry(ctx, tx, pinned)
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
	return r.snapshotRegistry(ctx, tx, pinned)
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

// The installed directories select keys only. Sample them together before SQL
// so a registration already seen stays a candidate across a split/inline change.
// Only the live read at the returned stamp can supply grants or display fields.
// A true value requests the conservative SQL filter for an uncertain directory.
func (r *ApplicationAccessRead) registryCandidates(ctx context.Context) (map[string]bool, error) {
	home := r.Installation.WorkspaceKey
	candidates := map[string]bool{home: false}
	sources := make(map[string]*metadataLogicalSource)
	defer func() {
		for _, source := range sources {
			source.Release()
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
		for key := range s.workspaces {
			if key == home {
				continue
			}
			source := resident.logical[key]
			_, marked := resident.unpublished.Load(key)
			if source == nil || marked || source.behind.Load() {
				candidates[key] = true
				continue
			}
			if err := source.Retain(); err != nil {
				return err
			}
			sources[key] = source
		}
		return nil
	}()
	if err != nil {
		return nil, err
	}
	for key, source := range sources {
		err := visitApplicationRegistrations(ctx, applicationAccessField(source, "oauthApplications"), r.Installation.ClientID, func(metadataLogicalNode) error {
			candidates[key] = false
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return candidates, ctx.Err()
}

func (r *ApplicationAccessRead) snapshotRegistry(ctx context.Context, tx *sqlTx, pinned bool) (bool, error) {
	candidates, err := r.registryCandidates(ctx)
	if err != nil {
		return false, err
	}
	keys := sortedKeys(candidates)
	slices.Reverse(keys)
	// Close each cursor before using this connection again. Collect all stamps
	// first, with the final display name first even across cold-start batches.
	type directory struct {
		key   string
		stamp copyStamp
	}
	var dirs []directory
	collect := func(batch []string) error {
		from, args := r.registryFrom(batch, candidates)
		rows, err := tx.QueryContext(ctx, `SELECT w.workspace_key,w.workspace_id,
			(SELECT COALESCE(SUM(c.revision),0) FROM workspace_cache_revisions c WHERE c.workspace_key=w.workspace_key AND c.kind=?)
			FROM `+from+` ORDER BY w.workspace_key DESC`, append([]any{cacheKindMetadata}, args...)...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var d directory
			if err := rows.Scan(&d.key, &d.stamp.workspaceID, &d.stamp.revision); err != nil {
				return err
			}
			if err := r.charge(ctx, int64(len(d.key)+len(d.stamp.workspaceID))*2+512); err != nil {
				return err
			}
			dirs = append(dirs, d)
		}
		return errors.Join(rows.Err(), rows.Close())
	}
	for batch := range slices.Chunk(keys, recordFenceBatch) {
		if err := collect(batch); err != nil {
			return false, err
		}
	}
	if len(keys) > recordFenceBatch {
		// A database collation can order individual batches differently
		// from the byte order used to divide the keys.
		slices.SortFunc(dirs, func(a, b directory) int { return strings.Compare(b.key, a.key) })
	}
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

func (r *ApplicationAccessRead) registryFrom(keys []string, uncertain map[string]bool) (string, []any) {
	dialect := r.store.dialect
	var direct []string
	for _, key := range keys {
		if !uncertain[key] {
			direct = append(direct, key)
		}
	}
	var args []any
	from := "workspace_states w WHERE "
	where := ""
	switch {
	case len(keys) == 1:
		where = indexedIdentityBind(dialect, "w.workspace_key", keys[0], &args)
	case dialect == "postgres":
		// Keep a point lookup per key even when a cold batch covers a
		// large fraction of the table.
		values := strings.TrimSuffix(strings.Repeat("(?),", len(keys)), ",")
		from = "(VALUES " + values + ") k(key) CROSS JOIN LATERAL (SELECT workspace_key,workspace_id FROM workspace_states w WHERE "
		where = "w.workspace_key=k.key"
		for _, key := range keys {
			args = append(args, key)
		}
	default:
		where, args = bindList("w.workspace_key", keys)
		if dialect == "mysql" {
			from = "workspace_states w FORCE INDEX (PRIMARY) WHERE "
			exact, values := bindList("CAST(w.workspace_key AS BINARY)", keys)
			where += " AND " + exact
			args = append(args, values...)
		}
	}
	if len(direct) != len(keys) {
		filter, inputs := r.registryFilter()
		if len(direct) > 0 {
			known, values := bindList("w.workspace_key", direct)
			filter = "CASE WHEN " + known + " THEN TRUE ELSE (" + filter + ") END"
			args = append(args, values...)
		}
		where += " AND (" + filter + ")"
		args = append(args, inputs...)
	}
	if dialect == "postgres" && len(keys) > 1 {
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
