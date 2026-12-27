package store

import (
	"cmp"
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"flow/api/internal/domain"
)

var ErrOAuthGrantDisabled = errors.New("client credentials are disabled")
var ErrOAuthTokenLimit = errors.New("application token limit reached")

func (s *SQLiteStore) readWorkspaceOAuthApplication(ctx context.Context, reader metadataReader, workspace, clientID, lock string) (domain.OAuthApplication, error) {
	table, match, args := s.oauthClientLookup(s.jsonText("data", "clientId"), clientID)
	order := ""
	if s.dialect == "mysql" {
		// The digest index can return legacy and indexed rows out of key order.
		order = " ORDER BY record_key"
	}
	rows, err := reader.QueryContext(ctx, `SELECT data FROM `+table+` WHERE workspace_key=? AND field='oauthApplications' AND `+match+order+` LIMIT 1`+lock, append([]any{workspace}, args...)...)
	if err != nil {
		return domain.OAuthApplication{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var raw []byte
		var app domain.OAuthApplication
		if err := rows.Scan(&raw); err != nil {
			return app, err
		}
		if err := json.Unmarshal(raw, &app); err != nil {
			return app, err
		}
		if app.ClientID == clientID {
			return app, nil
		}
	}
	if err := rows.Err(); err != nil {
		return domain.OAuthApplication{}, err
	}
	return domain.OAuthApplication{}, ErrAuthForbidden
}

func (s *SQLiteStore) workspaceOAuthApplication(ctx context.Context, workspace, clientID string) (domain.OAuthApplication, error) {
	return s.readWorkspaceOAuthApplication(ctx, s.db, workspace, clientID, "")
}

// A wider grant updates the app account and checks the issuer. Lock the
// account, both memberships and the app's teams before OAuth metadata. The caller checks
// the planned identities against the locked application and installation.
func lockCredentialMembers(ctx context.Context, tx *sqlTx, workspace, workspaceID, clientID, issuerID string) (string, error) {
	var userID string
	err := tx.QueryRowContext(ctx, `SELECT user_id FROM application_installations WHERE workspace_key=? AND client_id=?`, workspace, clientID).Scan(&userID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	locked := userID
	if locked == "" {
		// An app installed again keeps its account.
		_, locked = applicationPrincipal(workspace, clientID)
	}
	if err := lockMembershipAccount(ctx, tx, locked); err != nil {
		return "", err
	}
	if err := lockWorkspaceMembershipRows(ctx, tx, workspaceID, []string{locked, issuerID}); err != nil {
		return "", err
	}
	err = lockMemberTeams(ctx, tx, workspaceID, locked)
	return userID, err
}

// A confidential client may only mint app-actor credentials in its home workspace.
// Interactive developer issuance is separately authorized against the live role.
func (s *SQLiteStore) IssueApplicationCredential(ctx context.Context, workspace, clientID, clientSecret, issuerID, actor string, requested []string, key domain.APIKey, approved func(*domain.Bootstrap, string, []string) bool) (domain.APIKey, error) {
	input, issuer, subject, scopesIn := key, issuerID, actor, requested
	var event domain.DomainEvent
	err := s.oauthMetadataTransaction(ctx, workspace, func(tx *sqlTx, lock string, current domain.Bootstrap) (domain.Bootstrap, error) {
		key, issuerID, actor, requested = input, issuer, subject, scopesIn
		var plannedUser, plannedIssuer string
		clientGrant := key.GrantType == "client_credentials"
		if clientGrant && lock != "" {
			plan, err := s.readWorkspaceOAuthApplication(ctx, tx, workspace, clientID, "")
			if err != nil {
				return current, err
			}
			if clientSecret == "" || subtle.ConstantTimeCompare([]byte(clientSecret), []byte(plan.ClientSecret)) != 1 {
				return current, ErrAuthForbidden
			}
			plannedIssuer = cmp.Or(plan.CredentialsAuthorizedBy, plan.CreatorID)
			plannedUser, err = lockCredentialMembers(ctx, tx, workspace, current.Workspace.ID, clientID, plannedIssuer)
			if err != nil {
				return current, err
			}
		}
		app, err := s.readWorkspaceOAuthApplication(ctx, tx, workspace, clientID, lock)
		if err != nil {
			return current, err
		}
		if clientGrant {
			if clientSecret == "" || subtle.ConstantTimeCompare([]byte(clientSecret), []byte(app.ClientSecret)) != 1 {
				return current, ErrAuthForbidden
			}
			if !app.SupportsClientCredentials {
				return current, ErrOAuthGrantDisabled
			}
			actor = "app"
			issuerID = cmp.Or(app.CredentialsAuthorizedBy, app.CreatorID)
			if lock != "" && issuerID != plannedIssuer {
				return current, errOAuthCredentialPlan
			}
			key.ClientSecretHash = tokenHash(app.ClientSecret)
		} else {
			var role, status string
			err := tx.QueryRowContext(ctx, `SELECT role,status FROM workspace_memberships WHERE workspace_id=? AND user_id=?`+lock, current.Workspace.ID, issuerID).Scan(&role, &status)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return current, err
			}
			if status != "active" || !isWorkspaceAdminRole(role) {
				return current, ErrAuthForbidden
			}
		}
		if actor != "app" && actor != "user" {
			return current, ErrAuthForbidden
		}
		wanted := requested
		if wanted == nil {
			// admin / timeSchedule:write are user-actor scopes; an app's
			// default token carries only the scopes an app actor can hold.
			wanted = slices.DeleteFunc(slices.Clone(app.Scopes), domain.UserOnlyOAuthScope)
		}
		scopes, err := domain.NormalizeApplicationScopes(wanted)
		if err != nil || slices.ContainsFunc(scopes, func(scope string) bool { return !slices.Contains(app.Scopes, scope) }) {
			return current, ErrAuthForbidden
		}
		policy, err := oauthPolicyMetadata(ctx, tx, workspace, lock)
		if err != nil {
			return current, err
		}
		var installation domain.ApplicationInstallation
		var installed bool
		if actor == "app" {
			// Decoding an installation may reuse its scope slice. Keep the token scopes separate.
			installation = domain.ApplicationInstallation{ClientID: clientID, Name: app.Name, AvatarURL: app.LogoURL, InstalledBy: issuerID, AllPublicTeams: true, Scopes: slices.Clone(scopes), Active: true}
			var raw []byte
			installationLock := lock
			if clientGrant && lock != "" {
				// Uninstall holds the installation before retiring its account.
				installationLock += " NOWAIT"
			}
			err := tx.QueryRowContext(ctx, `SELECT data FROM application_installations WHERE workspace_key=? AND client_id=?`+installationLock, workspace, clientID).Scan(&raw)
			switch {
			case err == nil:
				installed = true
				if err := json.Unmarshal(raw, &installation); err != nil {
					return current, err
				}
				if clientGrant && lock != "" && installation.UserID != plannedUser {
					return current, errOAuthCredentialPlan
				}
				if !installation.Active {
					return current, ErrAuthForbidden
				}
				if clientGrant {
					if err := oauthActiveMembership(ctx, tx, current.Workspace.ID, installation.UserID, lock); err != nil {
						return current, err
					}
				}
			case IsOAuthNotFound(err):
				if plannedUser != "" {
					return current, errOAuthCredentialPlan
				}
			case clientGrant && (databaseLockWait(err) || DatabaseErrorCode(err) == "mysql_3572"):
				return current, errOAuthCredentialPlan
			default:
				return current, err
			}
		}
		if approved != nil && !approved(&policy, clientID, scopes) {
			return current, ErrAuthForbidden
		}
		key.SubjectUserID, key.CreatorID, key.IssuedByUserID = issuerID, issuerID, issuerID
		key.Actor, key.OAuthClientID, key.Scopes = actor, clientID, scopes
		if actor == "app" {
			if installed {
				if slices.ContainsFunc(scopes, func(scope string) bool { return !slices.Contains(installation.Scopes, scope) }) {
					installation.Scopes = slices.Clone(installation.Scopes)
					for _, scope := range scopes {
						if !slices.Contains(installation.Scopes, scope) {
							installation.Scopes = append(installation.Scopes, scope)
						}
					}
					installation.InstalledBy = issuerID
					current, installation, err = s.installApplicationTx(ctx, tx, lock, current, installation, "")
					if err != nil {
						return current, err
					}
				}
			} else {
				current, installation, err = s.installApplicationTx(ctx, tx, lock, current, installation, "")
				if err != nil {
					return current, err
				}
			}
			key.SubjectUserID, key.CreatorID = installation.UserID, installation.UserID
			key.TeamRestriction = "application"
		} else if slices.ContainsFunc(scopes, func(scope string) bool {
			return !slices.Contains([]string{"read", "write", "create_issues", "create_comments"}, scope)
		}) {
			return current, ErrAuthForbidden
		}
		if err := oauthMetadataSelect(ctx, tx, &current, "apiKeys", []string{"OAuthClientID"}, clientID); err != nil {
			return current, err
		}
		keys := slices.Clone(current.APIKeys)
		activeTokens := 0
		now := time.Now().UTC()
		for index := range keys {
			old := &keys[index]
			if old.OAuthClientID != clientID || old.SubjectID() != key.SubjectID() || old.RevokedAt != nil || old.ExpiresAt != nil && !old.ExpiresAt.After(now) {
				continue
			}
			if actor == "app" && key.GrantType == "client_credentials" && !sameOAuthStringSet(old.Scopes, scopes) {
				old.RevokedAt = &now
				raw, err := json.Marshal(old)
				if err != nil {
					return current, err
				}
				if _, err := tx.ExecContext(ctx, `UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field='apiKeys' AND record_key=?`, raw, workspace, old.ID); err != nil {
					return current, err
				}
			} else {
				activeTokens++
			}
		}
		if activeTokens >= 1000 {
			return current, ErrOAuthTokenLimit
		}
		raw, err := json.Marshal(key)
		if err != nil {
			return current, err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO workspace_metadata_records(workspace_key,field,record_key,collection_order,data) VALUES(?,'apiKeys',?,?,?)`, workspace, key.ID, -key.CreatedAt.UnixMicro(), raw); err != nil {
			return current, err
		}
		if err := upsertAPIKeyLookup(ctx, tx, workspace, key.ID, key.SecretHash); err != nil {
			return current, err
		}
		if err := ensureOAuthMetadataShape(ctx, tx, workspace, "apiKeys", "array", lock); err != nil {
			return current, err
		}
		event, err = oauthRecordEvent(ctx, tx, current.Workspace.ID, "oauth_token.created", key.ID, map[string]string{"subjectUserId": key.SubjectID(), "issuedByUserId": key.IssuedByUserID, "actor": key.Actor, "grantType": key.GrantType, "clientId": clientID})
		if err != nil {
			return current, err
		}
		current.APIKeys = append([]domain.APIKey{key}, keys...)
		return current, nil
	})
	if err == nil {
		s.publishOAuthRecordEvent(workspace, event)
	}
	return key, err
}

func (s *SQLiteStore) OAuthApplicationHome(clientID string) (string, bool) {
	if s.metadataResidency != nil {
		value, found, release := s.residentOAuthIdentityValue("", clientID, residentOAuthHome)
		defer release()
		return value, found
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for workspace, data := range s.workspaces {
		if slices.ContainsFunc(data.OAuthApplications, func(app domain.OAuthApplication) bool { return app.ClientID == clientID }) {
			return workspace, true
		}
	}
	return "", false
}

// LookupOAuthApplicationHome resolves the home workspace and preserves SQL
// failures. The legacy workspace copy retains its original identity rules.
func (s *SQLiteStore) LookupOAuthApplicationHome(ctx context.Context, clientID string) (string, bool, error) {
	if s.metadataResidency == nil {
		if err := s.CheckDatabaseConnection(ctx); err != nil {
			return "", false, err
		}
		workspace, found := s.OAuthApplicationHome(clientID)
		return workspace, found, nil
	}
	workspace, found, release, err := s.readOAuthIdentityValue(ctx, "", clientID, residentOAuthHome)
	defer release()
	return workspace, found, err
}

// An application's app user holds one developer token at a time (the reference app's
// "Create & copy token › App" copies the existing token instead of minting
// another). The token itself is kept, sealed like webhook signing secrets,
// so the settings page can copy it again; the API key record decides
// whether it is still active.
func applicationDeveloperTokenRef(workspace, clientID string) string {
	return "devtoken:" + workspace + ":" + clientID
}

// SetApplicationDeveloperToken remembers the app developer token issued as
// API key keyID.
func (s *SQLiteStore) SetApplicationDeveloperToken(ctx context.Context, workspace, clientID, keyID, token string) error {
	if keyID == "" || token == "" || strings.ContainsRune(keyID, ' ') {
		return ErrIssueQuery
	}
	return s.SetWebhookSigningSecret(ctx, applicationDeveloperTokenRef(workspace, clientID), workspace, keyID+" "+token)
}

// ApplicationDeveloperToken returns the remembered app developer token and
// its API key ID, if one was issued.
func (s *SQLiteStore) ApplicationDeveloperToken(ctx context.Context, workspace, clientID string) (string, string, bool, error) {
	stored, ok, err := s.WebhookSigningSecret(ctx, applicationDeveloperTokenRef(workspace, clientID))
	if errors.Is(err, errSecretUnreadable) || errors.Is(err, ErrSecretKeyMissing) {
		return "", "", false, nil
	}
	if err != nil || !ok {
		return "", "", false, err
	}
	keyID, token, found := strings.Cut(stored, " ")
	if !found || keyID == "" || token == "" {
		return "", "", false, nil
	}
	return keyID, token, true, nil
}

// DeleteApplicationDeveloperToken forgets the remembered app developer token.
func (s *SQLiteStore) DeleteApplicationDeveloperToken(ctx context.Context, workspace, clientID string) error {
	return s.DeleteWebhookSigningSecret(ctx, applicationDeveloperTokenRef(workspace, clientID))
}
