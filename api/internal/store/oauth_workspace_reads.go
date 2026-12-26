package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"flow/api/internal/domain"
)

// OAuth consent needs an identity and authentication/application policy, not
// issue counts, team membership projections, or the workspace entity catalog.
func (s *SQLiteStore) OAuthWorkspaceAccess(ctx context.Context, workspace, userID string) (domain.Bootstrap, error) {
	data := domain.Bootstrap{Settings: map[string]any{}}
	if workspace == "" {
		account, err := s.OAuthAccountForUser(ctx, userID)
		if err != nil {
			return data, err
		}
		workspace = account.LastWorkspaceKey
	}
	var raw []byte
	err := s.db.QueryRowContext(ctx, `SELECT `+s.jsonText("s.data", "workspace")+`,m.role FROM workspace_states s JOIN workspace_memberships m ON m.workspace_id=s.workspace_id WHERE s.workspace_key=? AND m.user_id=? AND m.status='active'`, workspace, userID).Scan(&raw, &data.ViewerRole)
	if errors.Is(err, sql.ErrNoRows) {
		return data, ErrAuthForbidden
	}
	if err != nil {
		return data, err
	}
	if err = json.Unmarshal(raw, &data.Workspace); err != nil {
		return data, err
	}
	err = s.readSignInPolicy(ctx, workspace, &data)
	return data, err
}

// SignInPolicy reads the workspace's sign-in rules from the database, so they
// are as recent as an access epoch read before them.
func (s *SQLiteStore) SignInPolicy(ctx context.Context, workspace string) (domain.Bootstrap, error) {
	data := domain.Bootstrap{Settings: map[string]any{}}
	err := s.readSignInPolicy(s.db.withCriticalReads(ctx), workspace, &data)
	return data, err
}

func (s *SQLiteStore) readSignInPolicy(ctx context.Context, workspace string, data *domain.Bootstrap) error {
	fields := []string{"reviewThirdPartyApplications", "requireTwoFactor", "disableAdminBypass", "emailAuthEnabled", "googleAuthEnabled", "sessionDurationDays"}
	clause, args := bindList("record_key", fields)
	args = append([]any{workspace}, args...)
	rows, err := s.db.QueryContext(ctx, `SELECT field,record_key,data FROM workspace_metadata_records WHERE workspace_key=? AND ((field='workspaceSettings' AND `+clause+`) OR field='identityProviders' OR (field='settings' AND record_key='applicationPolicies'))`, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	settings := map[string]json.RawMessage{}
	for rows.Next() {
		var field, id string
		var value []byte
		if err := rows.Scan(&field, &id, &value); err != nil {
			return err
		}
		switch field {
		case "workspaceSettings":
			settings[id] = value
		case "identityProviders":
			var provider domain.IdentityProvider
			if err := json.Unmarshal(value, &provider); err != nil {
				return err
			}
			data.IdentityProviders = append(data.IdentityProviders, provider)
		case "settings":
			var policies any
			if err := json.Unmarshal(value, &policies); err != nil {
				return err
			}
			data.Settings[id] = policies
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	encoded, err := json.Marshal(settings)
	if err != nil {
		return err
	}
	return json.Unmarshal(encoded, &data.WorkspaceSettings)
}

func (s *SQLiteStore) DocumentByID(workspace, id string) (domain.Document, bool) {
	if view, release, handled := s.coldAccessorView(context.Background(), "DocumentByID", workspace, []string{"documents"}); handled {
		// Bounded: the image holds no documents.
		defer release()
		if view == nil {
			return domain.Document{}, false
		}
		return view.DocumentByID(view.lastWorkspaceKey, id)
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if workspace == "" {
		workspace = s.lastWorkspaceKey
	}
	data, ok := s.workspaces[workspace]
	if !ok {
		return domain.Document{}, false
	}
	for _, document := range data.Documents {
		if document.ID == id || document.SlugID == id {
			return document, true
		}
	}
	return domain.Document{}, false
}

func (s *SQLiteStore) TeamSettingsFor(workspace, teamID string) (domain.TeamSettings, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if workspace == "" {
		workspace = s.lastWorkspaceKey
	}
	data, ok := s.workspaces[workspace]
	if !ok || data.TeamSettings == nil {
		return domain.TeamSettings{}, false
	}
	settings, found := data.TeamSettings[teamID]
	return settings, found
}

// ResolveTeamID maps a team route's {id} segment, which may be the team key
// ("ENG", any case), to the team's id. Unknown values come back unchanged.
func (s *SQLiteStore) ResolveTeamID(workspace, idOrKey string) string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if workspace == "" {
		workspace = s.lastWorkspaceKey
	}
	data, ok := s.workspaces[workspace]
	if !ok || idOrKey == "" {
		return idOrKey
	}
	for _, team := range data.Teams {
		if team.ID == idOrKey {
			return idOrKey
		}
	}
	for _, team := range data.Teams {
		if strings.EqualFold(team.Key, idOrKey) {
			return team.ID
		}
	}
	return idOrKey
}

func (s *SQLiteStore) TrashSnapshot(workspace string) []domain.TrashEntry {
	if view, release, handled := s.coldAccessorView(context.Background(), "TrashSnapshot", workspace, []string{"trash"}); handled {
		// Bounded: the image holds no trash, so an agent's restore found
		// nothing to restore.
		defer release()
		if view == nil {
			return nil
		}
		return view.TrashSnapshot(view.lastWorkspaceKey)
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if workspace == "" {
		workspace = s.lastWorkspaceKey
	}
	data, ok := s.workspaces[workspace]
	if !ok || len(data.Trash) == 0 {
		return nil
	}
	return append([]domain.TrashEntry(nil), data.Trash...)
}

// WorkspaceKeyForID resolves the current key and refreshes a missing or outdated local entry.
func (s *SQLiteStore) WorkspaceKeyForID(ctx context.Context, workspaceID string) (string, error) {
	return s.memberWorkspaceKey(ctx, workspaceID)
}

func (s *SQLiteStore) WorkspaceIDForKey(ctx context.Context, workspace string) (string, error) {
	if workspace == "" {
		s.mu.RLock()
		workspace = s.lastWorkspaceKey
		s.mu.RUnlock()
	}
	var id string
	err := s.db.QueryRowContext(ctx, `SELECT workspace_id FROM workspace_states WHERE `+s.metadataRecordKeyEquals("workspace_key", "?"), workspace).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrAuthForbidden
	}
	return id, err
}

// AccountCollections copies only the signed-in user's passkeys and settings.
// Login and account-security handlers must not clone teams or workflow states.
func (s *SQLiteStore) AccountCollections(workspace, userID string) (passkeys []domain.Passkey, settings domain.UserSettings, ok bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if workspace == "" {
		workspace = s.lastWorkspaceKey
	}
	data, found := s.workspaces[workspace]
	if !found {
		return nil, domain.UserSettings{}, false
	}
	for _, item := range data.Passkeys {
		if item.UserID == userID {
			passkeys = append(passkeys, item)
		}
	}
	if data.UserSettings != nil {
		settings = data.UserSettings[userID]
	}
	return passkeys, settings, true
}

// AccountSettings reads the user's legacy settings entry without walking passkeys.
// Bounded callers use BeginAccountCollectionRead.
func (s *SQLiteStore) AccountSettings(workspace, userID string) (domain.UserSettings, bool) {
	if s.BoundedMetadataEnabled() {
		return domain.UserSettings{}, false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if workspace == "" {
		workspace = s.lastWorkspaceKey
	}
	data, found := s.workspaces[workspace]
	return data.UserSettings[userID], found
}

// LastActiveWorkspace follows the preference and membership order of
// OAuthAccountForUser. It returns only the ID and key, both empty when
// the account has no active membership.
func (s *SQLiteStore) LastActiveWorkspace(ctx context.Context, userID string) (domain.Workspace, error) {
	// Account state can use a different collation. Bind its user ID directly
	// and compare the preferred workspace key exactly in Go.
	rows, err := s.db.QueryContext(ctx, `SELECT s.workspace_id,s.workspace_key,a.last_workspace_key
		FROM workspace_memberships m JOIN workspace_states s ON s.workspace_id=m.workspace_id
		LEFT JOIN auth_account_state a ON a.user_id=?
		WHERE m.user_id=? AND m.status='active'
		ORDER BY m.joined_at,s.workspace_key`, userID, userID)
	if err != nil {
		return domain.Workspace{}, err
	}
	defer rows.Close()
	var first domain.Workspace
	for rows.Next() {
		var workspace domain.Workspace
		var preferred sql.NullString
		if err := rows.Scan(&workspace.ID, &workspace.URLKey, &preferred); err != nil {
			return domain.Workspace{}, err
		}
		if preferred.Valid && workspace.URLKey == preferred.String {
			return workspace, nil
		}
		if first.URLKey == "" {
			first = workspace
		}
	}
	return first, rows.Err()
}

func (s *SQLiteStore) OAuthAccountForUser(ctx context.Context, userID string) (domain.AccountBootstrap, error) {
	result := domain.AccountBootstrap{Workspaces: []domain.WorkspaceMembership{}}
	user, err := s.authUserByID(ctx, userID)
	if err != nil {
		return result, err
	}
	result.Viewer = user
	rows, err := s.db.QueryContext(ctx, `SELECT `+s.jsonText("s.data", "workspace")+`,m.role,m.joined_at FROM workspace_memberships m JOIN workspace_states s ON s.workspace_id=m.workspace_id WHERE m.user_id=? AND m.status='active' ORDER BY m.joined_at,s.workspace_key`, userID)
	if err != nil {
		return result, err
	}
	for rows.Next() {
		var raw []byte
		var role, joined string
		if err = rows.Scan(&raw, &role, &joined); err != nil {
			rows.Close()
			return result, err
		}
		var workspace domain.Workspace
		if err = json.Unmarshal(raw, &workspace); err != nil {
			rows.Close()
			return result, err
		}
		at, _ := time.Parse(time.RFC3339Nano, joined)
		result.Workspaces = append(result.Workspaces, domain.WorkspaceMembership{Workspace: workspace, Role: titleRole(role), JoinedAt: at})
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return result, err
	}
	if len(result.Workspaces) > 0 {
		result.LastWorkspaceKey = result.Workspaces[0].Workspace.URLKey
	}
	var preferred string
	if s.db.QueryRowContext(ctx, `SELECT last_workspace_key FROM auth_account_state WHERE user_id=?`, userID).Scan(&preferred) == nil {
		for _, membership := range result.Workspaces {
			if membership.Workspace.URLKey == preferred {
				result.LastWorkspaceKey = preferred
				break
			}
		}
	}
	return result, nil
}
