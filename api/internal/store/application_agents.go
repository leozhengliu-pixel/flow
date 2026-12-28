package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"flow/api/internal/domain"
)

func (s *SQLiteStore) ensureApplicationAgents(ctx context.Context) error {
	blob := "BLOB"
	if s.dialect == "mysql" {
		blob = "LONGBLOB"
	}
	if s.dialect == "postgres" {
		blob = "BYTEA"
	}
	for _, statement := range []string{
		`CREATE TABLE IF NOT EXISTS application_installations (id VARCHAR(191) PRIMARY KEY,workspace_key VARCHAR(191) NOT NULL,client_id VARCHAR(191) NOT NULL,user_id VARCHAR(191) NOT NULL UNIQUE,data ` + blob + ` NOT NULL,webhook_secret TEXT NOT NULL,UNIQUE(workspace_key,client_id))`,
		`CREATE TABLE IF NOT EXISTS application_agent_tasks (id VARCHAR(191) PRIMARY KEY,workspace_key VARCHAR(191) NOT NULL,issue_id VARCHAR(191) NOT NULL,app_user_id VARCHAR(191) NOT NULL,status VARCHAR(32) NOT NULL,version BIGINT NOT NULL,data ` + blob + ` NOT NULL,lease_until VARCHAR(64) NOT NULL DEFAULT '',next_attempt VARCHAR(64) NOT NULL DEFAULT '',attempts INTEGER NOT NULL DEFAULT 0)`,
		`CREATE TABLE IF NOT EXISTS application_agent_activities (session_id VARCHAR(191) NOT NULL,id VARCHAR(191) NOT NULL,data ` + blob + ` NOT NULL,created_at VARCHAR(64) NOT NULL,PRIMARY KEY(session_id,id))`,
	} {
		if _, err := s.db.ExecContext(ctx, statement); err != nil {
			return err
		}
	}
	// merged_at records when a pull request linked to the session's issue was
	// merged (the reference app's "Merged" agent session state); stale_at is when a pending
	// or active session goes stale without agent activity (agentTaskStaleAt).
	// archived_at/archived_by record who archived the whole session and when
	// (ArchiveAgentTask); session lists leave archived sessions out.
	for _, column := range []string{"created_at VARCHAR(64)", "merged_at VARCHAR(64)", "stale_at VARCHAR(64)", "archived_at VARCHAR(64)", "archived_by VARCHAR(191)"} {
		if _, err := s.db.ExecContext(ctx, `ALTER TABLE application_agent_tasks ADD COLUMN `+column+` NOT NULL DEFAULT ''`); err != nil && !strings.Contains(strings.ToLower(err.Error()), "duplicate column") && !strings.Contains(strings.ToLower(err.Error()), "already exists") {
			return err
		}
	}
	for _, statement := range []string{
		`CREATE INDEX IF NOT EXISTS application_agent_issue ON application_agent_tasks(workspace_key,issue_id)`,
		`CREATE INDEX IF NOT EXISTS application_agent_pending ON application_agent_tasks(status,next_attempt)`,
		`CREATE INDEX IF NOT EXISTS application_agent_resource_created ON application_agent_tasks(workspace_key,issue_id,created_at)`,
		`CREATE INDEX IF NOT EXISTS application_agent_owner_created ON application_agent_tasks(workspace_key,app_user_id,created_at)`,
	} {
		if s.dialect == "mysql" {
			statement = strings.Replace(statement, "CREATE INDEX IF NOT EXISTS", "CREATE INDEX", 1)
		}
		if _, err := s.db.ExecContext(ctx, statement); err != nil && !(s.dialect == "mysql" && isDuplicateIndex(err)) {
			return err
		}
	}
	return nil
}

func (s *SQLiteStore) ApplicationByUser(ctx context.Context, id string) (domain.ApplicationInstallation, error) {
	if s.BoundedMetadataEnabled() {
		read, err := s.BeginApplicationAccessRead(ctx, id, "full")
		if err != nil {
			return domain.ApplicationInstallation{}, recordMetadataOutputError(ctx, err)
		}
		if !registerMetadataOutputClose(ctx, read.Close) {
			read.Close()
			return domain.ApplicationInstallation{}, recordMetadataOutputError(ctx, ErrBoundedMetadataCoverage)
		}
		return read.Installation, nil
	}
	var a domain.ApplicationInstallation
	var raw []byte
	err := s.db.QueryRowContext(ctx, `SELECT data FROM application_installations WHERE user_id=?`, id).Scan(&raw)
	if err == nil {
		err = json.Unmarshal(raw, &a)
		if err == nil {
			s.resolveApplicationAccess(&a)
		}
	}
	return a, err
}

func (s *SQLiteStore) ListApplications(ctx context.Context, workspace string) ([]domain.ApplicationInstallation, error) {
	if s.BoundedMetadataEnabled() {
		read, err := s.BeginApplicationListRead(ctx, workspace)
		if err != nil {
			return nil, recordMetadataOutputError(ctx, err)
		}
		if !registerMetadataOutputClose(ctx, read.Close) {
			read.Close()
			return nil, recordMetadataOutputError(ctx, ErrBoundedMetadataCoverage)
		}
		return read.Applications, nil
	}
	out, err := s.listApplicationInstallations(ctx, workspace)
	for index := range out {
		s.resolveApplicationAccess(&out[index])
	}
	return out, err
}

func (s *SQLiteStore) listApplicationInstallations(ctx context.Context, workspace string) ([]domain.ApplicationInstallation, error) {
	filter, args := s.deliveryOwnerFilter(ctx, workspace, []any{workspace})
	rows, err := s.db.QueryContext(ctx, `SELECT data FROM application_installations WHERE workspace_key=?`+filter+` ORDER BY id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.ApplicationInstallation{}
	for rows.Next() {
		var raw []byte
		var a domain.ApplicationInstallation
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(raw, &a); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func (s *SQLiteStore) resolveApplicationAccess(a *domain.ApplicationInstallation) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	data := s.workspaces[a.WorkspaceKey]
	a.ResolveTeamAccess(data.Teams, data.TeamSettings)
	found := false
	for _, data := range s.workspaces {
		for _, app := range data.OAuthApplications {
			if app.ClientID != a.ClientID {
				continue
			}
			found = true
			a.Name, a.AvatarURL = app.Name, app.LogoURL
			a.Scopes = slices.DeleteFunc(slices.Clone(a.Scopes), func(scope string) bool { return !slices.Contains(app.Scopes, scope) })
		}
	}
	if !found && strings.HasPrefix(a.ClientID, "flow_client_") {
		a.Active = false
	}
}

// Installation creates a non-login principal and its memberships in the same
// transaction. Public-team access is an explicit grant, not team membership.
func (s *SQLiteStore) installApplicationTx(ctx context.Context, tx *sqlTx, lock string, current domain.Bootstrap, a domain.ApplicationInstallation, secret string) (domain.Bootstrap, domain.ApplicationInstallation, error) {
	if err := activeWorkspaceAdminTx(ctx, tx, lock, current.Workspace.ID, a.InstalledBy); err != nil {
		return current, a, err
	}
	return s.writeApplicationInstallationTx(ctx, tx, lock, current, a, secret)
}

// activeWorkspaceAdminTx requires userID to be an active workspace admin.
func activeWorkspaceAdminTx(ctx context.Context, tx *sqlTx, lock, workspaceID, userID string) error {
	var role, status string
	err := tx.QueryRowContext(ctx, `SELECT role,status FROM workspace_memberships WHERE workspace_id=? AND user_id=?`+lock, workspaceID, userID).Scan(&role, &status)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return PreWriteDatabaseError(err)
	}
	if err != nil || status != "active" || !isWorkspaceAdminRole(role) {
		return ErrAuthForbidden
	}
	return nil
}

// applicationPrincipal names a new installation and its app account.
func applicationPrincipal(workspace, clientID string) (installation, user string) {
	hash := fmt.Sprintf("%x", sha256.Sum256([]byte(workspace+":"+clientID)))[:32]
	return "installation_" + hash, "app_" + hash
}

// writeApplicationInstallationTx persists an installation and its principal,
// workspace membership, team memberships and user record. Callers authorize.
func (s *SQLiteStore) writeApplicationInstallationTx(ctx context.Context, tx *sqlTx, lock string, current domain.Bootstrap, a domain.ApplicationInstallation, secret string) (domain.Bootstrap, domain.ApplicationInstallation, error) {
	a.WorkspaceKey = current.Workspace.URLKey
	if a.ClientID == "" || a.Name == "" || len(a.Name) > 200 || a.Builtin && !a.AllPublicTeams && !a.AllTeams && len(a.TeamIDs) == 0 {
		return current, a, ErrIssueQuery
	}
	// This check requires only existence. ResolveTeamAccess still uses the
	// same policy below, including its archive and retirement rules.
	for page := range slices.Chunk(a.TeamIDs, 500) {
		if len(page) > 1 && ctx.Value(individualMembershipSQLKey{}) == nil && !slices.ContainsFunc(page, func(id string) bool {
			return !validMetadataKey(RecordKey{Kind: "teams", ID: id}) || !utf8.ValidString(id)
		}) {
			keys := slices.Compact(slices.Sorted(slices.Values(page)))
			clause, args := bindList("record_key", keys)
			found, err := queryStrings(ctx, tx, "SELECT record_key FROM workspace_metadata_records WHERE workspace_key=? AND field='teams' AND "+clause, append([]any{a.WorkspaceKey}, args...)...)
			if err != nil {
				return current, a, PreWriteDatabaseError(err)
			}
			if len(found) != len(keys) {
				return current, a, ErrAuthForbidden
			}
			continue
		}
		for _, id := range page {
			var raw []byte
			if err := tx.QueryRowContext(ctx, `SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='teams' AND record_key=?`, a.WorkspaceKey, id).Scan(&raw); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return current, a, ErrAuthForbidden
				}
				return current, a, PreWriteDatabaseError(err)
			}
		}
	}
	var raw []byte
	err := tx.QueryRowContext(ctx, `SELECT data FROM application_installations WHERE workspace_key=? AND client_id=?`+lock, a.WorkspaceKey, a.ClientID).Scan(&raw)
	now := time.Now().UTC()
	a.UpdatedAt = now
	if err == nil {
		var old domain.ApplicationInstallation
		if err := json.Unmarshal(raw, &old); err != nil {
			return current, a, err
		}
		a.ID, a.UserID, a.CreatedAt = old.ID, old.UserID, old.CreatedAt
		if secret == "" {
			if err := tx.QueryRowContext(ctx, `SELECT webhook_secret FROM application_installations WHERE id=?`, a.ID).Scan(&secret); err != nil {
				return current, a, err
			}
		}
	} else if errors.Is(err, sql.ErrNoRows) {
		a.ID, a.UserID = applicationPrincipal(a.WorkspaceKey, a.ClientID)
		a.CreatedAt = now
		// An application installed again after being uninstalled reuses its
		// app user (kept so history still names it).
		_, err = tx.ExecContext(ctx, `INSERT INTO auth_users(id,email,name,display_name,avatar_url,password_hash,active,created_at,updated_at) VALUES(?,?,?,?,?,'',1,?,?) ON CONFLICT(id) DO NOTHING`, a.UserID, nil, a.Name, a.Name, a.AvatarURL, formatStoredTime(now), formatStoredTime(now))
		if err != nil {
			return current, a, err
		}
	} else {
		return current, a, err
	}
	if err := lockMemberRows(ctx, tx, current.Workspace.ID, true, a.UserID); err != nil {
		return current, a, err
	}
	tx.oauthArrays = append(tx.oauthArrays, "users")
	if err := lockApplicationRows(ctx, tx, a); err != nil {
		return current, a, err
	}
	a.TeamIDs = slices.Compact(slices.Sorted(slices.Values(a.TeamIDs)))
	a.Scopes = slices.Compact(slices.Sorted(slices.Values(a.Scopes)))
	if _, err := domain.NormalizeApplicationScopes(a.Scopes); err != nil {
		return current, a, ErrAuthForbidden
	}
	a.ResolveTeamAccess(current.Teams, current.TeamSettings)
	raw, err = json.Marshal(a)
	if err != nil {
		return current, a, err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO application_installations(id,workspace_key,client_id,user_id,data,webhook_secret) VALUES(?,?,?,?,?,?) ON CONFLICT(id) DO UPDATE SET data=excluded.data,webhook_secret=excluded.webhook_secret`, a.ID, a.WorkspaceKey, a.ClientID, a.UserID, raw, secret); err != nil {
		return current, a, err
	}
	memberStatus := "active"
	active := 1
	if !a.Active {
		memberStatus = "suspended"
		active = 0
	}
	if _, err = tx.ExecContext(ctx, `UPDATE auth_users SET name=?,display_name=?,avatar_url=?,active=?,updated_at=? WHERE id=?`, a.Name, a.Name, a.AvatarURL, active, formatStoredTime(now), a.UserID); err != nil {
		return current, a, err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO workspace_memberships(workspace_id,user_id,role,status,joined_at,last_seen_at) VALUES(?,?,'app',?,?,?) ON CONFLICT(workspace_id,user_id) DO UPDATE SET role='app',status=excluded.status`, current.Workspace.ID, a.UserID, memberStatus, formatStoredTime(a.CreatedAt), formatStoredTime(now)); err != nil {
		return current, a, err
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM team_memberships WHERE workspace_id=? AND user_id=?`, current.Workspace.ID, a.UserID); err != nil {
		return current, a, err
	}
	if a.Active {
		for _, team := range a.TeamIDs {
			if _, err = tx.ExecContext(ctx, `INSERT INTO team_memberships(workspace_id,team_id,user_id,role,joined_at) VALUES(?,?,?,'member',?)`, current.Workspace.ID, team, a.UserID, formatStoredTime(now)); err != nil {
				return current, a, err
			}
		}
	}
	user := a.User()
	userRaw, _ := json.Marshal(user)
	if _, err = tx.ExecContext(ctx, `INSERT INTO workspace_metadata_records(workspace_key,field,record_key,collection_order,data) VALUES(?,'users',?,0,?) ON CONFLICT(workspace_key,field,record_key) DO UPDATE SET data=excluded.data`, a.WorkspaceKey, a.UserID, userRaw); err != nil {
		return current, a, err
	}
	if err = ensureOAuthMetadataShape(ctx, tx, a.WorkspaceKey, "users", "array", lock); err != nil {
		return current, a, err
	}
	if err = oauthMetadataSelect(ctx, tx, &current, "users", []string{"ID"}, user.ID); err != nil {
		return current, a, err
	}
	current.Users = slices.Clone(current.Users)
	idx := slices.IndexFunc(current.Users, func(u domain.User) bool { return u.ID == user.ID })
	if idx < 0 {
		current.Users = append(current.Users, user)
	} else {
		current.Users[idx] = user
	}
	return current, a, nil
}

func (s *SQLiteStore) InstallApplication(ctx context.Context, workspace string, a domain.ApplicationInstallation, secret string) (domain.ApplicationInstallation, error) {
	input := a
	var event domain.DomainEvent
	err := s.oauthMetadataTransaction(ctx, workspace, func(tx *sqlTx, lock string, current domain.Bootstrap) (domain.Bootstrap, error) {
		next, installed, err := s.installApplicationTx(ctx, tx, lock, current, input, secret)
		if err != nil {
			return current, err
		}
		a = installed
		if !a.Active {
			next, err = revokeApplicationCredentialsTx(ctx, tx, workspace, a.UserID, next)
			if err != nil {
				return next, err
			}
		}
		event, err = oauthRecordEvent(ctx, tx, current.Workspace.ID, "application.updated", a.ID)
		return next, err
	})
	if err == nil {
		s.publishOAuthRecordEvent(workspace, event)
	}
	return a, err
}

func revokeApplicationCredentialsTx(ctx context.Context, tx *sqlTx, workspace, userID string, data domain.Bootstrap) (domain.Bootstrap, error) {
	// SubjectID is SubjectUserID, else CreatorID: select either match.
	if err := oauthMetadataSelect(ctx, tx, &data, "apiKeys", []string{"SubjectUserID", "CreatorID"}, userID); err != nil {
		return data, err
	}
	if err := oauthMetadataSelect(ctx, tx, &data, "oauthAuthorizations", []string{"UserID"}, userID); err != nil {
		return data, err
	}
	now := time.Now().UTC()
	data.APIKeys = slices.Clone(data.APIKeys)
	for index := range data.APIKeys {
		key := &data.APIKeys[index]
		if key.SubjectID() != userID || key.RevokedAt != nil {
			continue
		}
		key.RevokedAt = &now
		raw, err := json.Marshal(key)
		if err != nil {
			return data, err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field='apiKeys' AND record_key=?`, raw, workspace, key.ID); err != nil {
			return data, err
		}
	}
	data.OAuthAuthorizations = slices.Clone(data.OAuthAuthorizations)
	for index := range data.OAuthAuthorizations {
		grant := &data.OAuthAuthorizations[index]
		if grant.UserID != userID || grant.RevokedAt != nil {
			continue
		}
		grant.RevokedAt = &now
		raw, err := json.Marshal(grant)
		if err != nil {
			return data, err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field='oauthAuthorizations' AND record_key=?`, raw, workspace, grant.ID); err != nil {
			return data, err
		}
	}
	return data, nil
}

func isApplicationUserID(id string) bool {
	return strings.HasPrefix(id, "app_")
}

func (s *SQLiteStore) decorateAppUser(ctx context.Context, u *domain.User) error {
	_, err := s.resolveAppUser(ctx, u)
	return err
}

// Return the same installation that supplied the user so credential policy
// can check its workspace, scopes and grants without a second projection.
func (s *SQLiteStore) resolveAppUser(ctx context.Context, u *domain.User) (domain.ApplicationInstallation, error) {
	if !isApplicationUserID(u.ID) {
		return domain.ApplicationInstallation{}, nil
	}
	if s.BoundedMetadataEnabled() {
		read, err := s.BeginApplicationAccessRead(ctx, u.ID, "user")
		if err != nil {
			return domain.ApplicationInstallation{}, recordMetadataOutputError(ctx, err)
		}
		if !registerMetadataOutputClose(ctx, read.Close) {
			read.Close()
			return domain.ApplicationInstallation{}, recordMetadataOutputError(ctx, ErrBoundedMetadataCoverage)
		}
		*u = read.User
		return read.Installation, nil
	}
	a, err := s.ApplicationByUser(ctx, u.ID)
	if err == nil {
		*u = a.User()
	}
	return a, err
}

func (s *SQLiteStore) oauthClientInTransaction(ctx context.Context, tx *sqlTx, id string) (domain.OAuthClient, error) {
	var client domain.OAuthClient
	var raw []byte
	err := tx.QueryRowContext(ctx, `SELECT data FROM oauth_clients WHERE client_id=?`, id).Scan(&raw)
	if err == nil {
		err = json.Unmarshal(raw, &client)
		return client, err
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return client, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT workspace_key,data FROM workspace_metadata_records WHERE field='oauthApplications'`)
	if err != nil {
		return client, err
	}
	defer rows.Close()
	for rows.Next() {
		var a domain.OAuthApplication
		var home string
		if err := rows.Scan(&home, &raw); err != nil {
			return client, err
		}
		if err := json.Unmarshal(raw, &a); err != nil {
			return client, err
		}
		if a.ClientID == id {
			return domain.OAuthClient{ClientID: id, ClientName: a.Name, LogoURI: a.LogoURL, RedirectURIs: a.RedirectURIs, AllowedScopes: a.Scopes, HomeWorkspaceKey: home, PublicEnabled: a.PublicEnabled}, nil
		}
	}
	return client, ErrAuthForbidden
}

// BuiltinApplicationClientID is the reserved client of the built-in Flow agent.
const BuiltinApplicationClientID = "builtin-flow-agent"

// EnsureBuiltinApplication keeps the built-in "Flow" agent member in step with
// the server's agent configuration's always-present agent: when
// the agent is enabled the member exists, is active and can be delegated to
// in every team; when it is disabled a server-managed member is suspended (not
// deleted) so it leaves pickers but keeps its history. An administrator's own
// choice to deactivate it is respected. It is idempotent.
func (s *SQLiteStore) EnsureBuiltinApplication(ctx context.Context, workspace string, enabled bool) (bool, error) {
	changed := false
	var event domain.DomainEvent
	err := s.oauthMetadataTransaction(ctx, workspace, func(tx *sqlTx, lock string, current domain.Bootstrap) (domain.Bootstrap, error) {
		var raw []byte
		changed = false
		var existing *domain.ApplicationInstallation
		err := tx.QueryRowContext(ctx, `SELECT data FROM application_installations WHERE workspace_key=? AND client_id=?`+lock, current.Workspace.URLKey, BuiltinApplicationClientID).Scan(&raw)
		if err == nil {
			var old domain.ApplicationInstallation
			if err := json.Unmarshal(raw, &old); err != nil {
				return current, err
			}
			existing = &old
		} else if !errors.Is(err, sql.ErrNoRows) {
			return current, err
		}
		teams, err := builtinApplicationTeams(ctx, tx, current.Workspace.URLKey)
		if err != nil {
			return current, err
		}
		var next domain.ApplicationInstallation
		switch {
		case !enabled && (existing == nil || !existing.Active):
			return current, nil
		case !enabled:
			next = *existing
			next.Active, next.ServerSuspended = false, true
		case existing == nil:
			var installer string
			err := tx.QueryRowContext(ctx, `SELECT user_id FROM workspace_memberships WHERE workspace_id=? AND status='active' AND role IN ('owner','admin') ORDER BY joined_at,user_id LIMIT 1`, current.Workspace.ID).Scan(&installer)
			if errors.Is(err, sql.ErrNoRows) || len(teams) == 0 {
				return current, nil
			}
			if err != nil {
				return current, err
			}
			next = domain.ApplicationInstallation{ClientID: BuiltinApplicationClientID, Name: "Flow", AvatarURL: "/favicon.svg", InstalledBy: installer, Builtin: true, Active: true, AllTeams: true}
		case !existing.Active && !existing.ServerSuspended:
			return current, nil
		default:
			next = *existing
			next.Active, next.ServerSuspended = true, false
		}
		next.Scopes = slices.Sorted(slices.Values(domain.ApplicationScopes()))
		if next.AllTeams || len(next.TeamIDs) == 0 {
			next.AllTeams = true
			next.TeamIDs = teams
		}
		if existing != nil && existing.Active == next.Active && existing.ServerSuspended == next.ServerSuspended && slices.Equal(existing.TeamIDs, next.TeamIDs) && slices.Equal(existing.Scopes, next.Scopes) {
			return current, nil
		}
		if len(next.TeamIDs) == 0 {
			return current, nil
		}
		secret := ""
		if existing == nil {
			buffer := make([]byte, 24)
			if _, err := rand.Read(buffer); err != nil {
				return current, err
			}
			secret = "flow_webhook_" + hex.EncodeToString(buffer)
		}
		updated, installed, err := s.writeApplicationInstallationTx(ctx, tx, lock, current, next, secret)
		if err != nil {
			return current, err
		}
		event, err = oauthRecordEvent(ctx, tx, current.Workspace.ID, "application.updated", installed.ID)
		changed = err == nil
		return updated, err
	})
	if err == nil && changed {
		s.publishOAuthRecordEvent(workspace, event)
	}
	return changed, err
}

// builtinApplicationTeams lists the workspace's non-archived teams in id order.
func builtinApplicationTeams(ctx context.Context, tx *sqlTx, workspace string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT record_key,data FROM workspace_metadata_records WHERE workspace_key=? AND field='teams' ORDER BY record_key`, workspace)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := []string{}
	for rows.Next() {
		var id string
		var raw []byte
		if err := rows.Scan(&id, &raw); err != nil {
			return nil, err
		}
		var team struct {
			ArchivedAt *time.Time `json:"archivedAt"`
		}
		if json.Unmarshal(raw, &team) == nil && team.ArchivedAt == nil {
			ids = append(ids, id)
		}
	}
	return ids, rows.Err()
}
