package store

import (
	"context"
	"database/sql"
	"errors"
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

func (r *ApplicationAccessRead) snapshotRegistry(ctx context.Context, tx *sqlTx, pinned bool) (bool, error) {
	home := r.Installation.WorkspaceKey
	// Close the registry cursor before reading any matching collections on
	// this same connection. Descending order puts the final display name
	// first, so subsequent directories only contribute scope restrictions.
	type directory struct {
		key   string
		stamp copyStamp
	}
	filter, args := r.registryFilter()
	rows, err := tx.QueryContext(ctx, `SELECT w.workspace_key,w.workspace_id,
		(SELECT COALESCE(SUM(c.revision),0) FROM workspace_cache_revisions c WHERE c.workspace_key=w.workspace_key AND c.kind=?)
		FROM workspace_states w WHERE `+filter+` ORDER BY w.workspace_key DESC`, append([]any{cacheKindMetadata}, args...)...)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	var dirs []directory
	for rows.Next() {
		var d directory
		if err := rows.Scan(&d.key, &d.stamp.workspaceID, &d.stamp.revision); err != nil {
			return false, err
		}
		if err := r.charge(ctx, int64(len(d.key)+len(d.stamp.workspaceID))*2+512); err != nil {
			return false, err
		}
		dirs = append(dirs, d)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return false, err
	}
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

// Split rows can be addressed by the workspace/field index. A legacy root
// may have duplicate, escaped or case-folded field names. Only skip it when
// the ASCII client value is absent and no JSON escape could encode it.
// The typed reader below still decides every match.
func (r *ApplicationAccessRead) registryFilter() (string, []any) {
	client := r.Installation.ClientID
	if client == "" || len(client) > 191 || strings.IndexFunc(client, func(c rune) bool { return c < 32 || c > 126 }) >= 0 {
		return "1=1", nil
	}
	inline := `INSTR(w.data,?)>0 OR INSTR(w.data,?)>0`
	if r.store.dialect == "postgres" {
		inline = `POSITION(? IN w.data)>0 OR POSITION(? IN w.data)>0`
	}
	return `EXISTS(SELECT 1 FROM workspace_metadata_records m WHERE m.workspace_key=w.workspace_key AND m.field='oauthApplications') OR ` + inline, []any{[]byte(client), []byte{'\\'}}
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
