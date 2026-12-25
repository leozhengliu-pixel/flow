package store

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/telemetry"
)

type APIKeyAuthentication struct {
	Workspace domain.Workspace
	Key       domain.APIKey
	User      domain.User
	Role      string
}

// Read the live credential row on every request: the hash index is only a
// locator, never a cache of authorization or revocation decisions.
func (s *SQLiteStore) AuthenticateAPIKeyRecord(ctx context.Context, workspaceHint, hash string, approved func(*domain.Bootstrap, string, []string) bool) (APIKeyAuthentication, error) {
	result := APIKeyAuthentication{}
	where, args := "locator.secret_hash=?", []any{hash}
	if workspaceHint != "" {
		where += " AND locator.workspace_key=?"
		args = append(args, workspaceHint)
	}
	var raw []byte
	var workspace string
	err := s.db.scanCredentialRow(ctx, `SELECT locator.workspace_key,record.data FROM api_key_lookup locator JOIN workspace_metadata_records record ON record.workspace_key=locator.workspace_key AND record.field='apiKeys' AND `+s.metadataRecordKeyEquals("record.record_key", "locator.key_id")+` WHERE `+where+` LIMIT 1`, args, &workspace, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return result, ErrAuthForbidden
	}
	if err != nil {
		return result, err
	}
	if err := json.Unmarshal(raw, &result.Key); err != nil {
		return result, err
	}
	if ctx.Value(pollingCredentialKey{}) == true {
		defer telemetry.Begin(ctx, telemetry.CredentialPolicy).End()
	}
	return s.checkLiveKeyRecord(ctx, result, workspace, hash, approved, nil)
}

// APIKeyAuthenticationByID is AuthenticateAPIKeyRecord for a caller that holds
// the key's identifier instead of its secret (a file link signed for the key):
// the same live checks, including revocation, expiry, the owner's membership,
// application and authorization state.
func (s *SQLiteStore) APIKeyAuthenticationByID(ctx context.Context, workspace, keyID string, approved func(*domain.Bootstrap, string, []string) bool) (APIKeyAuthentication, error) {
	return s.apiKeyAuthenticationByID(ctx, workspace, keyID, approved, nil)
}

// bindHome runs before reading registration policy. Writers can bind a
// foreign registration to their transaction without a second credential read.
func (s *SQLiteStore) apiKeyAuthenticationByID(ctx context.Context, workspace, keyID string, approved func(*domain.Bootstrap, string, []string) bool, bindHome func(string, string) error) (APIKeyAuthentication, error) {
	result := APIKeyAuthentication{}
	if workspace == "" || keyID == "" {
		return result, ErrAuthForbidden
	}
	var raw []byte
	err := s.db.QueryRowContext(ctx, `SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='apiKeys' AND record_key=?`, workspace, keyID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return result, ErrAuthForbidden
	}
	if err != nil {
		return result, err
	}
	if err := json.Unmarshal(raw, &result.Key); err != nil {
		return result, err
	}
	if result.Key.ID != keyID || result.Key.SecretHash == "" {
		return result, ErrAuthForbidden
	}
	return s.checkLiveKeyRecord(ctx, result, workspace, result.Key.SecretHash, approved, bindHome)
}

func (s *SQLiteStore) checkLiveKeyRecord(ctx context.Context, result APIKeyAuthentication, workspace, hash string, approved func(*domain.Bootstrap, string, []string) bool, bindHome func(string, string) error) (APIKeyAuthentication, error) {
	var raw []byte
	key := result.Key
	if key.GrantType == "" && key.AuthorizationID == "" && strings.HasPrefix(key.OAuthClientID, "flow_client_") {
		return result, ErrAuthForbidden
	}
	if subtle.ConstantTimeCompare([]byte(key.SecretHash), []byte(hash)) != 1 || key.RevokedAt != nil || key.ExpiresAt != nil && !key.ExpiresAt.After(time.Now().UTC()) {
		return result, ErrAuthForbidden
	}
	if err := s.readLiveKeyPrincipal(ctx, workspace, key.SubjectID(), &result); err != nil {
		return result, err
	}
	principalID := result.User.ID
	ctx = applicationPolicyContext(ctx, principalID, result.Workspace.ID)
	app, err := s.resolveAppUser(ctx, &result.User)
	if err != nil {
		return result, err
	}
	if !result.User.Active {
		return result, ErrAuthForbidden
	}
	if result.User.App {
		// A legacy installation can name a different JSON user than its
		// lookup column. Preserve the policy check on that distinct user.
		if result.User.ID != principalID {
			app, err = s.ApplicationByUser(ctx, result.User.ID)
			if err != nil {
				return result, err
			}
		}
		result.Key, err = applicationTokenKey(key, app, workspace)
		if err != nil {
			return result, err
		}
	}
	if key.GrantType == "client_credentials" || key.GrantType == "developer_token" || strings.HasPrefix(key.OAuthClientID, "flow_client_") {
		home, ok, err := s.LookupOAuthApplicationHome(ctx, key.OAuthClientID)
		if err != nil {
			return result, err
		}
		if !ok {
			return result, ErrAuthForbidden
		}
		if bindHome != nil && home != workspace {
			if err := bindHome(home, key.OAuthClientID); err != nil {
				return result, err
			}
		}
		client, err := s.workspaceOAuthApplication(ctx, home, key.OAuthClientID)
		if err != nil {
			return result, err
		}
		if slices.ContainsFunc(key.Scopes, func(scope string) bool { return !slices.Contains(client.Scopes, scope) }) {
			return result, ErrAuthForbidden
		}
		if key.GrantType == "client_credentials" && (!client.SupportsClientCredentials || key.ClientSecretHash == "" || subtle.ConstantTimeCompare([]byte(key.ClientSecretHash), []byte(tokenHash(client.ClientSecret))) != 1) {
			return result, ErrAuthForbidden
		}
	}
	if key.AuthorizationID != "" {
		var authorization domain.OAuthAuthorization
		if err := s.db.QueryRowContext(ctx, `SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='oauthAuthorizations' AND record_key=?`, workspace, key.AuthorizationID).Scan(&raw); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return result, ErrAuthForbidden
			}
			return result, err
		}
		if err := json.Unmarshal(raw, &authorization); err != nil {
			return result, err
		}
		if authorization.RevokedAt != nil || authorization.UserID != key.SubjectID() || authorization.ClientID != key.OAuthClientID || key.Scopes == nil && authorization.Scopes != nil || slices.ContainsFunc(key.Scopes, func(scope string) bool { return !slices.Contains(authorization.Scopes, scope) }) {
			return result, ErrAuthForbidden
		}
	}
	if key.OAuthClientID != "" {
		policy, err := s.oauthCredentialPolicy(ctx, workspace, key.OAuthClientID)
		if err != nil {
			return result, err
		}
		policy.Workspace = result.Workspace
		if approved != nil && !approved(&policy, key.OAuthClientID, key.Scopes) {
			return result, ErrAuthForbidden
		}
	}
	return result, nil
}

// applicationTokenKey is the key an application's token stands for: it acts as
// the application, in the teams the installation can access now.
func applicationTokenKey(key domain.APIKey, app domain.ApplicationInstallation, workspace string) (domain.APIKey, error) {
	if !app.Active || app.WorkspaceKey != workspace || key.OAuthClientID != app.ClientID || !slices.Contains(app.Scopes, "read") {
		return key, ErrAuthForbidden
	}
	if key.Scopes == nil || slices.ContainsFunc(key.Scopes, func(scope string) bool { return !slices.Contains(app.Scopes, scope) }) {
		return key, ErrAuthForbidden
	}
	teams := slices.Clone(app.AccessTeamIDs())
	if key.TeamRestriction == "selected" || key.TeamRestriction == "" && len(key.TeamIDs) > 0 {
		teams = slices.DeleteFunc(teams, func(id string) bool { return !slices.Contains(key.TeamIDs, id) })
	}
	key.Actor, key.TeamRestriction, key.TeamIDs = "app", "selected", teams
	return key, nil
}

// The workspace identity, membership and account come from one statement.
func (s *SQLiteStore) readLiveKeyPrincipal(ctx context.Context, workspace, subject string, result *APIKeyAuthentication) error {
	var raw []byte
	var workspaceID, status string
	var email, verified, deleted sql.NullString
	var active int
	user := &result.User
	err := s.db.scanCredentialRow(ctx, `SELECT `+s.jsonText("w.data", "workspace")+`,w.workspace_id,m.role,m.status,
		u.id,u.email,u.name,u.display_name,u.avatar_url,u.email_verified_at,u.active,u.deleted_at
		FROM workspace_states w JOIN workspace_memberships m ON m.workspace_id=w.workspace_id
		JOIN auth_users u ON u.id=m.user_id WHERE w.workspace_key=? AND m.user_id=?`, []any{workspace, subject},
		&raw, &workspaceID, &result.Role, &status, &user.ID, &email, &user.Name, &user.DisplayName, &user.AvatarURL, &verified, &active, &deleted)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrAuthForbidden
	}
	if err != nil {
		return err
	}
	if err := json.Unmarshal(raw, &result.Workspace); err != nil {
		return err
	}
	if result.Workspace.ID != workspaceID || status != "active" {
		return ErrAuthForbidden
	}
	user.Email, user.EmailVerified, user.Active, user.Deleted = email.String, verified.Valid, active == 1, deleted.Valid
	return nil
}

type apiKeyUse struct {
	workspace, keyID, authorizationID string
	at                                time.Time
	// target is the store the use is recorded in: the store that served the
	// request, or the live store behind a COLD facade. The owning store's
	// queue and worker only carry it.
	target *SQLiteStore
}

// Usage is telemetry, not an authentication dependency. A bounded worker queue
// coalesces bursts; database predicates also throttle competing instances.
func (s *SQLiteStore) RecordAPIKeyUse(ctx context.Context, workspace, keyID, authorizationID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	// A COLD facade records in the live store behind it. Facades and test
	// views share the owning store's queue and worker (its shutdown joins
	// them), but each store keeps its own uses: a test view records in itself.
	target := s
	for target.coldParent != nil {
		target = target.coldParent
	}
	s = s.workerOwner()
	s.workerMu.Lock()
	defer s.workerMu.Unlock()
	if s.workersClosed {
		return context.Canceled
	}
	s.apiKeyUseMu.Lock()
	defer s.apiKeyUseMu.Unlock()
	if s.apiKeyUseQueue == nil {
		s.apiKeyUseQueue = make(chan credentialActivity[apiKeyUse], 256)
		s.apiKeyUseTimes = map[string]time.Time{}
		s.workers.Add(1)
		go s.runAPIKeyUses()
	}
	now := time.Now().UTC()
	identity := fmt.Sprintf("%p:%s:%s", target, workspace, keyID)
	if at, ok := s.apiKeyUseTimes[identity]; ok && now.Sub(at) < time.Minute {
		return nil
	}
	if len(s.apiKeyUseTimes) >= 4096 {
		for key, at := range s.apiKeyUseTimes {
			if now.Sub(at) >= time.Minute {
				delete(s.apiKeyUseTimes, key)
			}
		}
		if len(s.apiKeyUseTimes) >= 4096 {
			return nil
		}
	}
	select {
	case s.apiKeyUseQueue <- credentialActivity[apiKeyUse]{work: apiKeyUse{workspace, keyID, authorizationID, now, target}}:
		s.apiKeyUseTimes[identity] = now
	default:
	}
	return nil
}

func (s *SQLiteStore) runAPIKeyUses() {
	defer s.workers.Done()
	ctx := s.WorkerContext()
	for {
		select {
		case <-ctx.Done():
			return
		case activity := <-s.apiKeyUseQueue:
			if activity.drained != nil {
				close(activity.drained)
				continue
			}
			use := activity.work
			pass, cancel := context.WithTimeout(ctx, 2*time.Second)
			err := use.target.writeAPIKeyUse(pass, use)
			cancel()
			if err != nil {
				s.apiKeyUseMu.Lock()
				delete(s.apiKeyUseTimes, fmt.Sprintf("%p:%s:%s", use.target, use.workspace, use.keyID))
				s.apiKeyUseMu.Unlock()
			}
		}
	}
}

func (s *SQLiteStore) writeAPIKeyUse(ctx context.Context, use apiKeyUse) error {
	tx, err := s.db.BeginTx(ctx, s.recordTxOptions())
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var base copyStamp
	if s.metadataResidency != nil && s.metadataResidency.requireCoverage {
		base, err = readMetadataStamp(ctx, tx, use.workspace)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
	}
	written, err := s.writeAPIKeyUseRows(ctx, tx, use)
	if err != nil {
		return err
	}
	var capture *metadataCommitStamp
	if base.workspaceID != "" && len(written) > 0 {
		capture = tx.captureMetadataCommitStamp(use.workspace)
		capture.saveCatchUp = s
		capture.keyUseWorkspaceID = base.workspaceID
	}
	committed := false
	err = tx.commit(func() error {
		committed = true
		if s.metadataResidency != nil {
			// The logical generation holds the credentials for bounded stores.
			var final copyStamp
			if capture != nil {
				final, _ = capture.result()
			}
			return s.publishBoundedAPIKeyUse(ctx, use, written, base, final, capture != nil && capture.behind, capture != nil && capture.confirmed)
		}
		return nil
	})
	if !committed {
		return err
	}
	// The transaction has finished numbering its events. Cache invalidation
	// has its own deadline even when the usage pass has expired.
	drop, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	s.dropMetadataCache(drop, use.workspace)
	if s.metadataResidency == nil {
		if err := s.lockWorkspaceWritesContext(ctx); err != nil {
			return err
		}
		defer s.unlockWorkspaceWrites()
		if data, ok := s.workspaces[use.workspace]; ok {
			s.setWorkspaceLocked(use.workspace, apiKeyUseMirror(data, use))
		}
	}
	return err
}

// apiKeyUseMirror stamps the use on the copy's key and grant, as the rows'
// update does except for its once-a-minute predicate.
func apiKeyUseMirror(data domain.Bootstrap, use apiKeyUse) domain.Bootstrap {
	if index := slices.IndexFunc(data.APIKeys, func(key domain.APIKey) bool { return key.ID == use.keyID }); index >= 0 && data.APIKeys[index].RevokedAt == nil {
		data.APIKeys = slices.Clone(data.APIKeys)
		at := use.at
		data.APIKeys[index].LastUsedAt = &at
	}
	if index := slices.IndexFunc(data.OAuthAuthorizations, func(item domain.OAuthAuthorization) bool { return item.ID == use.authorizationID }); index >= 0 && data.OAuthAuthorizations[index].RevokedAt == nil {
		data.OAuthAuthorizations = slices.Clone(data.OAuthAuthorizations)
		at := use.at
		data.OAuthAuthorizations[index].LastUsedAt = &at
	}
	return data
}

func (s *SQLiteStore) writeAPIKeyUseRows(ctx context.Context, tx *sqlTx, use apiKeyUse) (map[string]bool, error) {
	expression := "CAST(json_set(data,'$.lastUsedAt',?) AS BLOB)"
	if s.dialect == "mysql" {
		expression = "JSON_SET(CONVERT(data USING utf8mb4),'$.lastUsedAt',?)"
	}
	if s.dialect == "postgres" {
		expression = "convert_to(jsonb_set(flow_utf8(data)::jsonb,'{lastUsedAt}',to_jsonb(?::text))::text,'UTF8')"
	}
	lastUsed := s.jsonText("data", "lastUsedAt")
	written := map[string]bool{}
	for _, record := range []struct{ field, id string }{{"apiKeys", use.keyID}, {"oauthAuthorizations", use.authorizationID}} {
		if record.id == "" {
			continue
		}
		result, err := tx.ExecContext(ctx, "UPDATE workspace_metadata_records SET data="+expression+" WHERE workspace_key=? AND field=? AND record_key=? AND "+s.jsonText("data", "revokedAt")+" IS NULL AND ("+lastUsed+" IS NULL OR "+s.timestampTextKey(lastUsed)+"<?)", use.at.Format(time.RFC3339Nano), use.workspace, record.field, record.id, formatStoredTime(use.at.Add(-time.Minute)))
		if err != nil {
			return nil, err
		}
		count, err := result.RowsAffected()
		if err != nil {
			return nil, err
		}
		if count != 0 {
			written[record.field] = true
		}
	}
	return written, nil
}
