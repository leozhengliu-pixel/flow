package store

import (
	"context"
	"database/sql"
	"errors"
	"slices"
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

// WorkspaceAbsent lets maintenance defer retirement while a writer holds the catalog.
func (s *SQLiteStore) WorkspaceAbsent(key string) bool {
	if !s.mu.TryRLock() {
		return false
	}
	defer s.mu.RUnlock()
	_, found := s.workspaces[key]
	return !found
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
		reloadErr := s.ReloadWorkspace(ctx, key)
		if err := s.catalogReloadResult(ctx, key, reloadErr); err != nil {
			return err
		}
	}
	return nil
}

// A workspace can disappear between the catalog scan and installation.
// Continue with the remaining keys only after confirming the removal.
func (s *SQLiteStore) catalogReloadResult(ctx context.Context, key string, err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		err = s.dropMissingWorkspace(ctx, key)
		if err == sql.ErrNoRows {
			return nil
		}
	}
	return err
}

// currentWorkspaceByID is workspaceByID read from the database when servers
// share it, for flows that name a workspace only by id (an invitation token):
// the workspace may be new, or its teams changed, on another server.
func (s *SQLiteStore) currentWorkspaceByID(ctx context.Context, id string) (domain.Bootstrap, string, bool, error) {
	if s.coordinator != nil && id != "" {
		var key string
		err := s.db.QueryRowContext(ctx, `SELECT workspace_key FROM workspace_states WHERE workspace_id=?`, id).Scan(&key)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return domain.Bootstrap{}, "", false, err
		}
		if err == nil {
			if err := s.ReloadWorkspace(ctx, key); IsDatabaseError(err) || errors.Is(err, ErrDatabaseUnavailable) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
				return domain.Bootstrap{}, "", false, err
			}
			if data, ok := s.storedWorkspace(key); ok && data.Workspace.ID == id {
				return data, key, true, nil
			}
		}
	}
	data, key, ok := s.workspaceByID(id)
	return data, key, ok, nil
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

type catalogWorkspace struct {
	stamp   copyStamp
	epoch   int64
	pending bool
}

func (m *unpublishedWrite) catalogCandidate(before uint64) bool {
	return m != nil && m.sequence <= before && m.priority == readerRepair && !m.open && !m.rebuild
}

// Read revisions first in a snapshot started after the marks. Epochs and
// generation describe that same point, even if pending rows are later cleared.
func (s *SQLiteStore) readWorkspaceCatalog(ctx context.Context, owners map[string]*catalogWorkspace, settle bool, before uint64) (string, error) {
	var reader metadataReader = s.db
	var tx *sqlTx
	query := "SELECT workspace_key,workspace_id"
	var args []any
	if settle {
		var err error
		tx, err = s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
		if err != nil {
			return "", err
		}
		defer tx.Rollback()
		reader = tx
		query += ", (SELECT COALESCE(SUM(c.revision),0) FROM workspace_cache_revisions c WHERE c.workspace_key=w.workspace_key AND c.kind=?)"
		args = []any{cacheKindMetadata}
	}
	scan := func(q string, visit func(*sql.Rows) error, inputs ...any) error {
		rows, err := reader.QueryContext(ctx, q, inputs...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			if err := visit(rows); err != nil {
				return err
			}
		}
		return rows.Err()
	}
	limit := metadataLogicalDescriptorCap() / metadataLogicalDescriptorBytes
	byID := make(map[string]*catalogWorkspace)
	err := scan(query+" FROM workspace_states w", func(rows *sql.Rows) error {
		if int64(len(owners)) >= limit {
			return ErrMetadataWorkBudget
		}
		var key string
		o := new(catalogWorkspace)
		dest := []any{&key, &o.stamp.workspaceID}
		if settle {
			dest = append(dest, &o.stamp.revision)
		}
		if err := rows.Scan(dest...); err != nil {
			return err
		}
		owners[key] = o
		if settle {
			byID[o.stamp.workspaceID] = o
		}
		return nil
	}, args...)
	if err != nil || !settle {
		return "", err
	}
	if err := scan("SELECT workspace_id,epoch FROM workspace_authz_epochs", func(rows *sql.Rows) error {
		var id string
		var epoch int64
		if err := rows.Scan(&id, &epoch); err != nil {
			return err
		}
		if o := byID[id]; o != nil {
			o.epoch = epoch
		}
		return nil
	}); err != nil {
		return "", err
	}
	mode := "SELECT generation FROM record_journal_mode WHERE id=1 AND enabled=1 AND capturing=1"
	if s.dialect == "sqlite" {
		mode += " AND NOT EXISTS(SELECT 1 FROM record_journal_context WHERE id=1 AND (json_array_length(keys)>0 OR json_array_length(events)>0))"
	}
	var generation string
	if err := tx.QueryRowContext(ctx, "SELECT COALESCE(("+mode+"),'')").Scan(&generation); err != nil {
		return "", err
	}
	for _, q := range []string{"SELECT workspace_key FROM record_journal_coverage", "SELECT workspace_key FROM record_journal_dirty"} {
		if err := scan(q, func(rows *sql.Rows) error {
			var key string
			if err := rows.Scan(&key); err != nil {
				return err
			}
			if o := owners[key]; o != nil {
				o.pending = true
			}
			return nil
		}); err != nil {
			return "", err
		}
	}
	pending := func(rows *sql.Rows) error {
		var id string
		if err := rows.Scan(&id); err != nil {
			return err
		}
		if o := byID[id]; o != nil {
			o.pending = true
		}
		return nil
	}
	if err := scan("SELECT workspace_id FROM record_journal_event_pending", pending); err != nil {
		return "", err
	}
	var ids []string
	for key, o := range owners {
		if !o.pending && s.metadataResidency.pending(key).catalogCandidate(before) {
			ids = append(ids, o.stamp.workspaceID)
		}
	}
	for batch := range slices.Chunk(ids, recordFenceBatch) {
		clause, args := bindList("workspace_id", batch)
		if err := scan("SELECT workspace_id FROM record_journal WHERE "+clause+" AND seq IS NULL", pending, args...); err != nil {
			return "", err
		}
	}
	return generation, nil
}

// Release the snapshot before taking store locks or reloading any workspace.
func (s *SQLiteStore) RefreshWorkspaceCatalog(ctx context.Context) error {
	if workspaceReadPinned(ctx) {
		return ErrPeerSnapshotRequired
	}
	r := s.metadataResidency
	if r == nil {
		return ErrBoundedMetadataCoverage
	}
	keys := s.WorkspaceKeys()
	r.mu.Lock()
	before := r.markSequence
	r.mu.Unlock()
	settle := false
	r.unpublished.Range(func(_, v any) bool {
		settle = v.(*unpublishedWrite).catalogCandidate(before)
		return !settle
	})
	owners := make(map[string]*catalogWorkspace)
	generation, err := s.readWorkspaceCatalog(ctx, owners, settle, before)
	if err != nil {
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
			reloadErr := s.ReloadPeerWorkspace(WithPeerInstall(ctx), key)
			if err := s.catalogReloadResult(ctx, key, reloadErr); err != nil {
				return err
			}
			continue
		}
		if generation == "" || o.pending {
			continue
		}
		r.mu.Lock()
		m, src := r.pending(key), r.logical[key]
		if m.catalogCandidate(before) && src != nil && !src.behind.Load() && src.Stamp() == o.stamp {
			if state := src.fenceState.Load(); state == nil || state.generation == generation && state.journal != nil && state.journal.epoch == o.epoch {
				r.unpublished.CompareAndDelete(key, m)
			}
		}
		r.mu.Unlock()
	}
	return nil
}
