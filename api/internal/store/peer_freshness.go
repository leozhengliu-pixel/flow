package store

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"flow/api/internal/domain"
)

// With several servers on one database (a WorkspaceCoordinator is set), each
// server's in-memory copy of a workspace learns of another server's change
// from its peer event, asynchronously. These helpers read the database for
// callers that must not act on a copy that is missing or behind.

// SetAccountAccessSink registers a callback for account-level access changes
// (sessions revoked, an account deactivated): open realtime connections
// authenticated by them must be re-checked.
func (s *SQLiteStore) SetAccountAccessSink(sink func(userID string)) {
	if sink == nil {
		s.accountSink.Store(nil)
		return
	}
	s.accountSink.Store(&sink)
}

func (s *SQLiteStore) accountAccessChanged(userID string) {
	if sink := s.accountSink.Load(); sink != nil && userID != "" {
		(*sink)(userID)
	}
}

// SessionValid reports, without touching it, whether a session token is
// still signed in as userID (not revoked or expired, the account active).
func (s *SQLiteStore) SessionValid(ctx context.Context, token, userID string) (bool, error) {
	var owner, expiresRaw string
	var active int
	err := s.db.QueryRowContext(s.db.withCriticalReads(ctx), `SELECT s.user_id,s.expires_at,u.active FROM auth_sessions s JOIN auth_users u ON u.id=s.user_id WHERE s.token_hash=?`, tokenHash(token)).Scan(&owner, &expiresRaw, &active)
	if errors.Is(err, sql.ErrNoRows) || err == nil && owner != userID {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	expires, err := time.Parse(time.RFC3339Nano, expiresRaw)
	if err != nil || time.Now().After(expires) {
		return false, nil
	}
	user := domain.User{ID: owner, Active: active == 1}
	err = s.decorateAppUser(ctx, &user)
	return err == nil && user.Active, err
}

// HasWorkspace reports whether this instance holds the workspace in memory.
func (s *SQLiteStore) HasWorkspace(workspaceKey string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	_, ok := s.workspaces[workspaceKey]
	return ok
}

// LoadMissingWorkspaces loads every workspace another server created that
// this instance has not loaded yet.
func (s *SQLiteStore) LoadMissingWorkspaces(ctx context.Context) error {
	if s.coordinator == nil {
		return nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT workspace_key FROM workspace_states`)
	if err != nil {
		return err
	}
	var missing []string
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			rows.Close()
			return err
		}
		if !s.HasWorkspace(key) {
			missing = append(missing, key)
		}
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, key := range missing {
		if err := s.ReloadWorkspace(ctx, key); err != nil {
			return err
		}
	}
	return nil
}

// currentWorkspaceByID is workspaceByID read from the database when servers
// share it, for flows that name a workspace only by id (an invitation token):
// the workspace may be new, or its teams changed, on another server.
func (s *SQLiteStore) currentWorkspaceByID(ctx context.Context, id string) (domain.Bootstrap, string, bool) {
	if s.coordinator != nil && id != "" {
		var key string
		if err := s.db.QueryRowContext(ctx, `SELECT workspace_key FROM workspace_states WHERE workspace_id=?`, id).Scan(&key); err == nil {
			_ = s.ReloadWorkspace(ctx, key)
			if data, ok := s.storedWorkspace(key); ok && data.Workspace.ID == id {
				return data, key, true
			}
		}
	}
	return s.workspaceByID(id)
}

// MarkSubscriptionGap makes the first reader of each resident workspace
// settle a fresh mark against SQL. An earlier refresh can only retire its
// own mark. A gap alone starts no background builds.
func (s *SQLiteStore) MarkSubscriptionGap() {
	r := s.metadataResidency
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for workspace := range r.logical {
		r.markUnpublishedLocked(workspace, unpublishedWrite{priority: readerRepair})
	}
}

// Match only reader marks that predate this statement. Close the cursor
// before checking installed sources or loading a replacement.
func (s *SQLiteStore) RefreshWorkspaceCatalog(ctx context.Context) error {
	if workspaceReadPinned(ctx) {
		return ErrPeerSnapshotRequired
	}
	keys := s.WorkspaceKeys()
	r := s.metadataResidency
	if r == nil {
		return ErrBoundedMetadataCoverage
	}
	r.mu.Lock()
	before := r.markSequence
	r.mu.Unlock()
	limit := metadataLogicalDescriptorCap() / metadataLogicalDescriptorBytes
	pending := s.recordJournalWorkspaceMarkersSQL()
	if s.dialect == "sqlite" {
		pending += ` OR EXISTS(SELECT 1 FROM record_journal_context WHERE id=1 AND (json_array_length(keys)>0 OR json_array_length(events)>0))`
	}
	rows, err := s.db.QueryContext(ctx, `SELECT workspace_key,workspace_id,
 (SELECT COALESCE(SUM(c.revision),0) FROM workspace_cache_revisions c WHERE c.workspace_key=w.workspace_key AND c.kind=?),
 COALESCE((SELECT epoch FROM workspace_authz_epochs a WHERE a.workspace_id=`+recordJournalIdentitySQL(s.dialect, "w.workspace_id")+`),0),
 COALESCE((SELECT generation FROM record_journal_mode WHERE id=1 AND enabled=1 AND capturing=1),''),
 (EXISTS(SELECT 1 FROM record_journal_coverage c WHERE c.workspace_key=w.workspace_key)
 OR EXISTS(SELECT 1 FROM record_journal_dirty d WHERE d.workspace_key=w.workspace_key) OR `+pending+`)
 FROM workspace_states w`, cacheKindMetadata)
	if err != nil {
		return err
	}
	defer rows.Close()
	type owner struct {
		stamp      copyStamp
		epoch      int64
		generation string
		pending    bool
	}
	owners := make(map[string]owner, len(keys))
	for rows.Next() {
		var key string
		var o owner
		if err := rows.Scan(&key, &o.stamp.workspaceID, &o.stamp.revision, &o.epoch, &o.generation, &o.pending); err != nil {
			return err
		}
		if int64(len(owners)) >= limit {
			return ErrMetadataWorkBudget
		}
		owners[key] = o
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, key := range keys {
		if _, ok := owners[key]; !ok {
			if err := s.dropMissingWorkspace(ctx, key); err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
	}
	for key, o := range owners {
		if s.MustWorkspaceID(key) != o.stamp.workspaceID {
			if err := s.ReloadPeerWorkspace(WithPeerInstall(ctx), key); err != nil {
				return err
			}
			continue
		}
		r.mu.Lock()
		m, src := r.pending(key), r.logical[key]
		if m != nil && m.sequence <= before && m.priority == readerRepair && !m.open && !m.rebuild && !o.pending && src != nil && !src.behind.Load() && src.Stamp() == o.stamp {
			if state := src.fenceState.Load(); state != nil && state.generation == o.generation && o.generation != "" && state.journal != nil && state.journal.epoch == o.epoch {
				r.unpublished.CompareAndDelete(key, m)
			}
		}
		r.mu.Unlock()
	}
	return nil
}
