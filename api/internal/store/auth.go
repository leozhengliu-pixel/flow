package store

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"golang.org/x/crypto/bcrypt"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/telemetry"
)

var (
	ErrAuthInvalid  = errors.New("invalid email or password")
	ErrAuthExpired  = errors.New("token is invalid or expired")
	ErrAuthConflict = errors.New("account already exists")
	// ErrIdentityConflict is an external sign-in whose email belongs to an
	// existing account that the provider is not trusted to claim, or an
	// identity already linked to another account. The person signs in to the
	// account and links the provider from their account settings.
	ErrIdentityConflict         = errors.New("an account with this email already exists")
	ErrAuthForbidden            = errors.New("forbidden")
	ErrInvitationChanged        = errors.New("This invitation is no longer pending. Refresh the list.")
	ErrMemberStatusChanged      = errors.New("Member status changed. Refresh the list.")
	ErrLastAdmin                = errors.New("a workspace needs at least one admin")
	ErrLastTeamOwner            = errors.New("a team needs at least one owner")
	ErrManagedTeamMembership    = errors.New("team membership is managed by SCIM")
	ErrTeamHasSubteamMembership = errors.New("remove sub-team memberships before removing the parent team membership")
	// ErrWorkspaceKeyTaken is returned when a workspace is created or renamed to a
	// URL key another workspace already uses; the API reports it as a conflict.
	ErrWorkspaceKeyTaken = errors.New("workspace key already exists")
)

type actorContextKey struct{}
type realtimeClientContextKey struct{}

func ContextWithActor(ctx context.Context, user domain.User) context.Context {
	return context.WithValue(ctx, actorContextKey{}, user)
}

func ContextWithRealtimeClient(ctx context.Context, clientID string) context.Context {
	return context.WithValue(ctx, realtimeClientContextKey{}, strings.TrimSpace(clientID))
}

func realtimeClientFromContext(ctx context.Context) string {
	value, _ := ctx.Value(realtimeClientContextKey{}).(string)
	return value
}

func actorFromContext(ctx context.Context) (domain.User, bool) {
	user, ok := ctx.Value(actorContextKey{}).(domain.User)
	return user, ok && user.ID != ""
}

// Each isolated fixture uses the same test password. Keep its full-cost hash
// across database opens; real account creation still generates a fresh salt.
var testFixturePasswordHash = sync.OnceValues(func() ([]byte, error) {
	return bcrypt.GenerateFromPassword([]byte("test-password"), bcrypt.DefaultCost)
})

func (s *SQLiteStore) ensureAuthTestFixture(ctx context.Context) error {
	var count int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM auth_users`).Scan(&count); err != nil {
		return err
	}
	if count > 0 {
		return nil
	}
	password := s.fixturePassword
	if password == "" {
		return errors.New("test fixture password is required")
	}
	var hash []byte
	var err error
	if password == "test-password" {
		hash, err = testFixturePasswordHash()
	} else {
		hash, err = bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	}
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for key, data := range s.workspaces {
		insert := func(user domain.User) error {
			_, err := tx.ExecContext(ctx, `INSERT INTO auth_users(id,email,name,display_name,avatar_url,password_hash,email_verified_at,active,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?,?,?) ON CONFLICT DO NOTHING`,
				user.ID, normalizeEmail(user.Email), user.Name, user.DisplayName, user.AvatarURL, string(hash), formatStoredTime(now), boolInt(user.Active), formatStoredTime(now), formatStoredTime(now))
			if err != nil {
				return err
			}
			_, err = tx.ExecContext(ctx, `INSERT INTO workspace_memberships(workspace_id,user_id,role,status,joined_at,last_seen_at) VALUES(?,?,?,?,?,?) ON CONFLICT DO NOTHING`,
				data.Workspace.ID, user.ID, "admin", "active", formatStoredTime(now), formatStoredTime(now))
			if err != nil {
				return err
			}
			teamRole := "member"
			if user.ID == data.Viewer.ID {
				teamRole = "owner"
			}
			for _, team := range data.Teams {
				_, err = tx.ExecContext(ctx, `INSERT INTO team_memberships(workspace_id,team_id,user_id,role,joined_at) VALUES(?,?,?,?,?) ON CONFLICT DO NOTHING`, data.Workspace.ID, team.ID, user.ID, teamRole, formatStoredTime(now))
				if err != nil {
					return err
				}
			}
			return nil
		}
		if s.BoundedMetadataEnabled() {
			// The resident copy holds policy only (workspace, viewer, teams):
			// the users stream from their canonical records in order.
			if err := s.visitAuthTestFixtureUsers(ctx, key, insert); err != nil {
				return err
			}
			continue
		}
		for _, user := range data.Users {
			if err := insert(user); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

// ensureSeedWorkspaceOwners covers workspaces created from an empty install:
// SQL migrations run before the seed snapshot exists, so the first creator is
// promoted here after the workspace state has been loaded.
func (s *SQLiteStore) ensureSeedWorkspaceOwners(ctx context.Context) error {
	for _, data := range s.workspaces {
		var ownerCount int
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM workspace_memberships WHERE workspace_id=? AND role='owner'`, data.Workspace.ID).Scan(&ownerCount); err != nil {
			return err
		}
		if ownerCount > 0 {
			continue
		}
		var userID string
		if err := s.db.QueryRowContext(ctx, `SELECT user_id FROM workspace_memberships WHERE workspace_id=? AND role IN ('admin','member') AND status='active' ORDER BY joined_at,user_id LIMIT 1`, data.Workspace.ID).Scan(&userID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			return err
		}
		if _, err := s.db.ExecContext(ctx, `UPDATE workspace_memberships SET role='owner' WHERE workspace_id=? AND user_id=?`, data.Workspace.ID, userID); err != nil {
			return err
		}
	}
	return nil
}

func (s *SQLiteStore) Register(ctx context.Context, name, email, password string) (domain.User, string, error) {
	email = normalizeEmail(email)
	name = strings.TrimSpace(name)
	if name == "" || !strings.Contains(email, "@") || len(password) < 8 {
		return domain.User{}, "", fmt.Errorf("invalid registration")
	}
	if err := checkTextFields(textField{"name", name, domain.UserNameMaxLength}, textField{"email", email, domain.EmailMaxLength}); err != nil {
		return domain.User{}, "", err
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return domain.User{}, "", err
	}
	now := time.Now().UTC()
	user := domain.User{ID: idgen.New("usr_"), Name: name, DisplayName: name, Email: email, Active: true}
	_, err = s.db.ExecContext(ctx, `INSERT INTO auth_users(id,email,name,display_name,password_hash,active,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?)`,
		user.ID, user.Email, user.Name, user.DisplayName, string(hash), 1, formatStoredTime(now), formatStoredTime(now))
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "unique") {
			return domain.User{}, "", ErrAuthConflict
		}
		return domain.User{}, "", err
	}
	token, err := s.createAuthToken(ctx, user.ID, "verify", 24*time.Hour)
	return user, token, err
}

func (s *SQLiteStore) Login(ctx context.Context, email, password string) (domain.AuthSession, string, error) {
	user, hash, err := s.authUserByEmail(ctx, email)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return domain.AuthSession{}, "", err
	}
	if err != nil || bcrypt.CompareHashAndPassword([]byte(hash), []byte(password)) != nil || !user.Active {
		return domain.AuthSession{}, "", ErrAuthInvalid
	}
	if !user.EmailVerified {
		return domain.AuthSession{}, "", errors.New("email is not verified")
	}
	return s.startSession(ctx, user, hash, insertSessionTx)
}

func (s *SQLiteStore) LoginExternal(ctx context.Context, email, name, avatarURL string, autoProvision bool) (domain.AuthSession, string, error) {
	email = normalizeEmail(email)
	name = strings.TrimSpace(name)
	if email == "" || !strings.Contains(email, "@") {
		return domain.AuthSession{}, "", ErrAuthInvalid
	}
	if name == "" {
		name = strings.Split(email, "@")[0]
	}
	user, _, err := s.authUserByEmail(ctx, email)
	now := time.Now().UTC()
	newAccount := errors.Is(err, sql.ErrNoRows)
	if newAccount {
		if !autoProvision {
			return domain.AuthSession{}, "", ErrAuthInvalid
		}
		user = domain.User{ID: idgen.New("usr_"), Name: name, DisplayName: name, Email: email, AvatarURL: strings.TrimSpace(avatarURL), Active: true, EmailVerified: true}
		_, err = s.db.ExecContext(ctx, `INSERT INTO auth_users(id,email,name,display_name,avatar_url,password_hash,email_verified_at,active,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?,?,?)`, user.ID, user.Email, user.Name, user.DisplayName, user.AvatarURL, "", formatStoredTime(now), 1, formatStoredTime(now), formatStoredTime(now))
	} else if err == nil {
		if !user.Active {
			return domain.AuthSession{}, "", ErrAuthInvalid
		}
		_, err = s.db.ExecContext(ctx, `UPDATE auth_users SET name=?,display_name=?,avatar_url=?,email_verified_at=?,updated_at=? WHERE id=?`, name, name, strings.TrimSpace(avatarURL), formatStoredTime(now), formatStoredTime(now), user.ID)
		user.Name, user.DisplayName, user.AvatarURL, user.EmailVerified = name, name, strings.TrimSpace(avatarURL), true
	}
	if err != nil {
		return domain.AuthSession{}, "", err
	}
	if autoProvision {
		if err := s.provisionExternalMemberships(ctx, user.ID, now, nil); err != nil {
			return domain.AuthSession{}, "", err
		}
	}
	session, err := s.sessionForUser(ctx, user, false)
	if err != nil {
		return domain.AuthSession{}, "", err
	}
	return s.startPreparedSession(ctx, session, "", insertSessionTx)
}

// LoginExternalIdentity authenticates an IdP identity independently of email.
// Email remains the compatibility lookup used by LoginExternal, but is optional
// here so enterprise providers may identify users with an employee number.
// ExternalLinkPolicy says whether an unknown identity may be attached to the
// existing account that owns its email. The zero value never links: an email
// alone is not proof that the person owns the account.
type ExternalLinkPolicy struct {
	// SAML can use a different issuer for the session and the linked identity.
	SessionIssuer *string
	MFAVerified   bool
	// TrustedEmail: the provider vouches for the email (explicit
	// email_verified, domain allowed for the provider).
	TrustedEmail bool
	// UnverifiedEmail: the provider did not state the email is verified. It
	// never selects or creates an account by itself; an email that belongs to
	// an existing account is ErrIdentityConflict, any other is dropped.
	UnverifiedEmail bool
	// MembershipWorkspaceID, when set, also requires the account to be an
	// active member of that workspace (enterprise providers).
	MembershipWorkspaceID string
}

func (s *SQLiteStore) LoginExternalIdentity(ctx context.Context, provider, issuer, subject, username, email, name, avatarURL, claimsJSON string, autoProvision bool) (domain.AuthSession, string, error) {
	return s.LoginExternalIdentityWithPolicy(ctx, provider, issuer, subject, username, email, name, avatarURL, claimsJSON, autoProvision, ExternalLinkPolicy{})
}

func (s *SQLiteStore) LoginExternalIdentityWithPolicy(ctx context.Context, provider, issuer, subject, username, email, name, avatarURL, claimsJSON string, autoProvision bool, policy ExternalLinkPolicy) (domain.AuthSession, string, error) {
	resolve := func() (domain.AuthSession, string, error) {
		return s.resolveExternalIdentity(ctx, provider, issuer, subject, username, email, name, avatarURL, claimsJSON, autoProvision, policy, nil)
	}
	return s.resolveExternalIdentity(ctx, provider, issuer, subject, username, email, name, avatarURL, claimsJSON, autoProvision, policy, resolve)
}

func (s *SQLiteStore) resolveExternalIdentity(ctx context.Context, provider, issuer, subject, username, email, name, avatarURL, claimsJSON string, autoProvision bool, policy ExternalLinkPolicy, retry func() (domain.AuthSession, string, error)) (domain.AuthSession, string, error) {
	provider, issuer, subject = strings.TrimSpace(provider), strings.TrimSpace(issuer), strings.TrimSpace(subject)
	if provider == "" || issuer == "" || subject == "" {
		return domain.AuthSession{}, "", ErrAuthInvalid
	}
	sessionIssuer := issuer
	if policy.SessionIssuer != nil {
		sessionIssuer = *policy.SessionIssuer
	}
	email = normalizeEmail(email)
	name, username, avatarURL = strings.TrimSpace(name), strings.TrimSpace(username), strings.TrimSpace(avatarURL)
	// Identity provider claims fit their columns: the key fields or they are
	// refused, profile fields are cut (a long picture URL is dropped).
	if checkTextFields(textField{"subject", subject, domain.SCIMValueMaxLength}, textField{"issuer", issuer, 2048}, textField{"email", email, domain.EmailMaxLength}) != nil {
		return domain.AuthSession{}, "", ErrAuthInvalid
	}
	name, username = TruncateRunes(name, domain.UserNameMaxLength), TruncateRunes(username, domain.SCIMValueMaxLength)
	if utf8.RuneCountInString(avatarURL) > domain.AvatarURLMaxLength {
		avatarURL = ""
	}
	if strings.TrimSpace(claimsJSON) == "" {
		claimsJSON = "{}"
	}
	var user domain.User
	var identityID string
	var storedUsername string
	var verified sql.NullString
	var nullableEmail sql.NullString
	var active int
	err := s.db.QueryRowContext(ctx, `SELECT i.id,i.username,u.id,u.email,u.name,u.display_name,u.avatar_url,u.email_verified_at,u.active FROM auth_identities i JOIN auth_users u ON u.id=i.user_id WHERE i.identity_key=?`, externalIdentityKey(provider, issuer, subject)).Scan(&identityID, &storedUsername, &user.ID, &nullableEmail, &user.Name, &user.DisplayName, &user.AvatarURL, &verified, &active)
	if err == nil {
		if active == 0 {
			return domain.AuthSession{}, "", ErrAuthInvalid
		}
		user.Email, user.Active, user.EmailVerified = nullableEmail.String, true, verified.Valid
		session, err := s.sessionForUser(ctx, user, false)
		if err != nil {
			return domain.AuthSession{}, "", err
		}
		if name == "" {
			name = user.Name
		}
		if username == "" {
			username = storedUsername
		}
		if name != user.Name || (avatarURL != "" && avatarURL != user.AvatarURL) {
			if avatarURL == "" {
				avatarURL = user.AvatarURL
			}
			_, err = s.db.ExecContext(ctx, `UPDATE auth_users SET name=?,display_name=?,avatar_url=?,updated_at=? WHERE id=?`, name, name, avatarURL, formatStoredTime(time.Now()), user.ID)
			if err != nil {
				return domain.AuthSession{}, "", err
			}
			user.Name, user.DisplayName, user.AvatarURL = name, name, avatarURL
		}
		if email != "" && user.Email == "" && !policy.UnverifiedEmail {
			now := formatStoredTime(time.Now())
			_, err = s.db.ExecContext(ctx, `UPDATE auth_users SET email=?,email_verified_at=?,updated_at=? WHERE id=? AND (email IS NULL OR email='')`, email, now, now, user.ID)
			if err == nil {
				user.Email, user.EmailVerified = email, true
			}
		}
		if err == nil {
			_, err = s.db.ExecContext(ctx, `UPDATE auth_identities SET username=?,claims_json=?,last_login_at=? WHERE id=?`, username, claimsJSON, formatStoredTime(time.Now()), identityID)
		}
		if err != nil {
			return domain.AuthSession{}, "", err
		}
		// Global provisioning creates one initial membership. Session memberships
		// are active and ordered by join time, including on a later sign-in.
		if autoProvision && policy.MembershipWorkspaceID == "" && len(session.Memberships) > 0 {
			s.syncMemberDirectoryLogged(ctx, session.Memberships[0].Workspace.URLKey, user.ID)
		}
		session.User = user
		return s.createAuthenticatedSession(ctx, session, provider, sessionIssuer, policy.MFAVerified)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return domain.AuthSession{}, "", err
	}
	if email != "" && policy.UnverifiedEmail {
		if _, _, lookupErr := s.authUserByEmail(ctx, email); lookupErr == nil {
			return domain.AuthSession{}, "", ErrIdentityConflict
		} else if !errors.Is(lookupErr, sql.ErrNoRows) {
			return domain.AuthSession{}, "", lookupErr
		}
		email = ""
	}
	newAccount := false
	if email != "" {
		existing, _, lookupErr := s.authUserByEmail(ctx, email)
		if lookupErr != nil && !errors.Is(lookupErr, sql.ErrNoRows) {
			return domain.AuthSession{}, "", lookupErr
		}
		if lookupErr == nil {
			if !existing.Active {
				return domain.AuthSession{}, "", ErrAuthInvalid
			}
			if err := s.checkExternalEmailLink(ctx, existing.ID, policy); err != nil {
				return domain.AuthSession{}, "", err
			}
			conflict, conflictErr := s.hasConflictingProviderBinding(ctx, existing.ID, provider, issuer, subject)
			if conflictErr != nil {
				return domain.AuthSession{}, "", conflictErr
			}
			if conflict {
				return domain.AuthSession{}, "", ErrIdentityConflict
			}
			user = existing
			if !user.EmailVerified {
				now := formatStoredTime(time.Now())
				if _, err = s.db.ExecContext(ctx, `UPDATE auth_users SET email_verified_at=?,updated_at=? WHERE id=? AND email_verified_at IS NULL`, now, now, user.ID); err != nil {
					return domain.AuthSession{}, "", err
				}
				user.EmailVerified = true
			}
		} else {
			if !autoProvision {
				return domain.AuthSession{}, "", ErrAuthInvalid
			}
			if name == "" {
				name = strings.Split(email, "@")[0]
			}
			newAccount = true
		}
	} else {
		if !autoProvision || name == "" {
			return domain.AuthSession{}, "", ErrAuthInvalid
		}
		newAccount = true
	}
	now := time.Now().UTC()
	stamp := formatStoredTime(now)
	link := func(ctx context.Context, db *sqlTx) error {
		_, err := db.ExecContext(ctx, `INSERT INTO auth_identities(id,user_id,provider,issuer,subject,identity_key,username,claims_json,created_at,last_login_at) VALUES(?,?,?,?,?,?,?,?,?,?)`, idgen.New("identity_"), user.ID, provider, issuer, subject, externalIdentityKey(provider, issuer, subject), username, claimsJSON, stamp, stamp)
		return err
	}
	// A workspace provider grants membership only in its own callback.
	global := autoProvision && policy.MembershipWorkspaceID == ""
	if newAccount {
		user = domain.User{ID: idgen.New("usr_"), Name: name, DisplayName: name, Active: true}
		var address, verifiedAt any
		if email != "" {
			address, verifiedAt = email, stamp
			user.Email, user.EmailVerified, user.AvatarURL = email, true, avatarURL
		}
		duplicate := false
		create := func(ctx context.Context, tx *sqlTx) error {
			duplicate = false
			_, err := tx.ExecContext(ctx, `INSERT INTO auth_users(id,email,name,display_name,avatar_url,password_hash,email_verified_at,active,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?,?,?)`, user.ID, address, name, name, avatarURL, "", verifiedAt, 1, stamp, stamp)
			if err == nil {
				err = link(ctx, tx)
			}
			switch DatabaseErrorCode(err) {
			case "mysql_1062", "postgres_23505", "sqlite_1555", "sqlite_2067":
				duplicate = true
			}
			return err
		}
		if global {
			err = s.provisionExternalMemberships(ctx, user.ID, now, create)
		} else {
			err = s.membershipWrite(ctx, create)
		}
		if err != nil {
			// After a confirmed duplicate and rollback, resolve the original
			// claims once more, including the provider's email and membership checks.
			if duplicate && retry != nil && !MayHaveCommitted(err) {
				return retry()
			}
			return domain.AuthSession{}, "", err
		}
	} else if global {
		if err := s.provisionExternalMemberships(ctx, user.ID, now, nil); err != nil {
			return domain.AuthSession{}, "", err
		}
	}
	// Global providers need the provisioned memberships for role mapping.
	session, err := s.sessionForUser(ctx, user, newAccount && !global)
	if err != nil {
		return domain.AuthSession{}, "", err
	}
	if !newAccount {
		if err := s.membershipWrite(ctx, link); err != nil {
			return domain.AuthSession{}, "", err
		}
	}
	// The identity is already durable even if the session cannot be saved.
	session, token, err := s.createAuthenticatedSession(ctx, session, provider, sessionIssuer, policy.MFAVerified)
	if err != nil && !errors.Is(err, ErrAuthInvalid) && !errors.Is(err, ErrAuthForbidden) && !errors.Is(err, ErrAuthExpired) {
		err = afterCommitError(err)
	}
	return session, token, err
}

// hasConflictingProviderBinding reports whether the local account already has a
// different subject bound for the same provider and issuer. Silent email-only
// merging must never attach a second subject for the same provider+issuer.
func (s *SQLiteStore) hasConflictingProviderBinding(ctx context.Context, userID, provider, issuer, subject string) (bool, error) {
	var existingSubject string
	err := s.db.QueryRowContext(ctx, `SELECT subject FROM auth_identities WHERE user_id=? AND provider=? AND issuer=? AND subject<>? LIMIT 1`, userID, provider, issuer, subject).Scan(&existingSubject)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// A first sign-in by email requires trust and any workspace membership.
func (s *SQLiteStore) checkExternalEmailLink(ctx context.Context, userID string, policy ExternalLinkPolicy) error {
	if !policy.TrustedEmail {
		return ErrIdentityConflict
	}
	if policy.MembershipWorkspaceID == "" {
		return nil
	}
	_, status, err := s.WorkspaceRole(ctx, policy.MembershipWorkspaceID, userID)
	if err != nil && !errors.Is(err, ErrAuthForbidden) {
		return err
	}
	if err != nil || status != "active" {
		return ErrIdentityConflict
	}
	return nil
}

// LinkExternalIdentity attaches an identity to the signed-in account that
// proved ownership by completing the provider round trip in its own session.
// An identity already linked to another account is ErrIdentityConflict.
func (s *SQLiteStore) LinkExternalIdentity(ctx context.Context, userID, provider, issuer, subject, username, claimsJSON string) error {
	provider, issuer, subject, username = strings.TrimSpace(provider), strings.TrimSpace(issuer), strings.TrimSpace(subject), strings.TrimSpace(username)
	if userID == "" || provider == "" || issuer == "" || subject == "" || provider == "scim" {
		return ErrAuthInvalid
	}
	if checkTextFields(textField{"subject", subject, domain.SCIMValueMaxLength}, textField{"issuer", issuer, 2048}) != nil {
		return ErrAuthInvalid
	}
	username = TruncateRunes(username, domain.SCIMValueMaxLength)
	if strings.TrimSpace(claimsJSON) == "" {
		claimsJSON = "{}"
	}
	var active int
	err := s.db.QueryRowContext(ctx, `SELECT active FROM auth_users WHERE id=?`, userID).Scan(&active)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err != nil || active == 0 {
		return ErrAuthInvalid
	}
	now := formatStoredTime(time.Now())
	key := externalIdentityKey(provider, issuer, subject)
	var owner string
	err = s.db.QueryRowContext(ctx, `SELECT user_id FROM auth_identities WHERE identity_key=?`, key).Scan(&owner)
	switch {
	case err == nil && owner != userID:
		return ErrIdentityConflict
	case err == nil:
		_, err = s.db.execTransaction(ctx, `UPDATE auth_identities SET username=?,claims_json=?,last_login_at=? WHERE identity_key=? AND user_id=?`, username, claimsJSON, now, key, userID)
		return err
	case !errors.Is(err, sql.ErrNoRows):
		return err
	}
	_, err = s.db.execTransaction(ctx, `INSERT INTO auth_identities(id,user_id,provider,issuer,subject,identity_key,username,claims_json,created_at,last_login_at) VALUES(?,?,?,?,?,?,?,?,?,?)`, idgen.New("identity_"), userID, provider, issuer, subject, key, username, claimsJSON, now, now)
	return err
}

func externalIdentityKey(provider, issuer, subject string) string {
	digest := sha256.Sum256([]byte(provider + "\x00" + issuer + "\x00" + subject))
	return fmt.Sprintf("%x", digest[:])
}

func (s *SQLiteStore) provisionExternalMemberships(ctx context.Context, userID string, now time.Time, create func(context.Context, *sqlTx) error) error {
	s.mu.RLock()
	workspaceKey := s.lastWorkspaceKey
	if workspaceKey == "" {
		workspaceKey = firstWorkspaceKey(s.workspaces)
	}
	workspace := s.workspaces[workspaceKey]
	s.mu.RUnlock()
	if workspace.Workspace.ID == "" {
		if create != nil {
			return s.membershipWrite(ctx, create)
		}
		return nil
	}
	ws := workspace.Workspace.ID
	err := s.membershipWrite(ctx, func(ctx context.Context, tx *sqlTx) error {
		if create != nil {
			if err := create(ctx, tx); err != nil {
				return err
			}
		} else if err := lockLiveProviderAccount(ctx, tx, userID); err != nil {
			return err
		}
		if err := s.refuseErasedMember(ctx, tx, ws, userID); err != nil {
			return err
		}
		stamp := formatStoredTime(now)
		if _, err := tx.ExecContext(ctx, `INSERT INTO workspace_memberships(workspace_id,user_id,role,status,joined_at,last_seen_at) VALUES(?,?,?,?,?,?) ON CONFLICT DO NOTHING`, ws, userID, "member", "active", stamp, stamp); err != nil {
			return err
		}
		if len(workspace.Teams) == 0 {
			return nil
		}
		if err := oauthActiveMembership(ctx, tx, ws, userID, s.documentBodyReadLock()); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO team_memberships(workspace_id,team_id,user_id,role,joined_at) VALUES(?,?,?,?,?) ON CONFLICT DO NOTHING`, ws, workspace.Teams[0].ID, userID, "member", stamp)
		return err
	})
	// A global sign-in can still open the person's other workspaces.
	if create == nil && (errors.Is(err, ErrErasedFromWorkspace) || errors.Is(err, ErrAuthForbidden)) {
		return nil
	}
	if err == nil {
		s.syncMemberDirectoryLogged(ctx, workspaceKey, userID)
	}
	return err
}

func (s *SQLiteStore) createSession(ctx context.Context, user domain.User) (domain.AuthSession, string, error) {
	return s.startSession(ctx, user, "", insertSessionTx)
}

func (s *SQLiteStore) createAuthenticatedSession(ctx context.Context, session domain.AuthSession, provider, issuer string, mfa bool) (domain.AuthSession, string, error) {
	return s.startPreparedSession(ctx, session, "", func(ctx context.Context, tx *sqlTx, userID, token string) (time.Time, error) {
		return insertAuthenticatedSessionTx(ctx, tx, userID, token, provider, issuer, mfa)
	})
}

func (s *SQLiteStore) startSession(ctx context.Context, user domain.User, verifiedHash string, insert func(context.Context, *sqlTx, string, string) (time.Time, error)) (domain.AuthSession, string, error) {
	session, err := s.sessionForUser(ctx, user, false)
	if err != nil {
		return domain.AuthSession{}, "", err
	}
	return s.startPreparedSession(ctx, session, verifiedHash, insert)
}

func (s *SQLiteStore) startPreparedSession(ctx context.Context, session domain.AuthSession, verifiedHash string, insert func(context.Context, *sqlTx, string, string) (time.Time, error)) (domain.AuthSession, string, error) {
	user := session.User
	token, err := randomToken()
	if err != nil {
		return domain.AuthSession{}, "", err
	}
	var expires time.Time
	err = s.membershipWrite(ctx, func(ctx context.Context, tx *sqlTx) error {
		if verifiedHash == "" {
			if err := lockLiveProviderAccount(ctx, tx, user.ID); err != nil {
				return err
			}
		} else {
			// Keep the verified password stable until the session commits.
			if err := tx.lockSQLiteOAuthWriter(ctx); err != nil {
				return err
			}
			query := `SELECT password_hash FROM auth_users WHERE id=? AND active=1 AND deleted_at IS NULL` + fenceLock(tx, false)
			var current string
			err := tx.QueryRowContext(ctx, query, user.ID).Scan(&current)
			if errors.Is(err, sql.ErrNoRows) || (err == nil && current != verifiedHash) {
				return ErrAuthInvalid
			}
			if err != nil {
				return err
			}
		}
		expires, err = insert(ctx, tx, user.ID, token)
		return err
	})
	if err != nil {
		return domain.AuthSession{}, "", err
	}
	session.ExpiresAt = expires
	return session, token, nil
}

func insertSessionTx(ctx context.Context, tx *sqlTx, userID, token string) (time.Time, error) {
	return insertAuthenticatedSessionTx(ctx, tx, userID, token, "password", "", false)
}

// A single sign-in serves all active memberships. Keep the usual 30 days
// unless a workspace needs longer. Each workspace still checks its own age limit.
func initialSessionDays(ctx context.Context, tx *sqlTx, userID string) (int, error) {
	rows, err := tx.QueryContext(ctx, `SELECT r.data,CASE WHEN r.data IS NULL THEN `+journalPolicyExtract(tx.dialect, "w.data", "workspaceSettings.sessionDurationDays")+` END
		FROM workspace_memberships m JOIN workspace_states w ON w.workspace_id=m.workspace_id
		LEFT JOIN workspace_metadata_records r ON r.workspace_key=w.workspace_key
		AND r.field='workspaceSettings' AND r.record_key='sessionDurationDays'
		WHERE m.user_id=? AND m.status='active'`, userID)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	days := 30
	for rows.Next() {
		var split, inline sql.NullString
		if err := rows.Scan(&split, &inline); err != nil {
			return 0, err
		}
		if n, err := strconv.Atoi(cmp.Or(split.String, inline.String)); err == nil && n > days && n <= 365 {
			days = n
		}
	}
	return days, rows.Err()
}

func insertAuthenticatedSessionTx(ctx context.Context, tx *sqlTx, userID, token, provider, issuer string, mfa bool) (time.Time, error) {
	days, err := initialSessionDays(ctx, tx, userID)
	if err != nil {
		return time.Time{}, err
	}
	now := time.Now().UTC()
	expires := now.Add(time.Duration(days) * 24 * time.Hour)
	_, err = tx.ExecContext(ctx, `INSERT INTO auth_sessions(token_hash,user_id,expires_at,created_at,last_seen_at) VALUES(?,?,?,?,?)`, tokenHash(token), userID, formatStoredTime(expires), formatStoredTime(now), formatStoredTime(now))
	if err != nil {
		return time.Time{}, err
	}
	var verified any
	if mfa {
		verified = formatStoredTime(now)
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO auth_session_security(token_hash,provider,issuer,mfa_verified_at) VALUES(?,?,?,?)`, tokenHash(token), provider, issuer, verified); err != nil {
		return time.Time{}, err
	}
	return expires, nil
}

func (s *SQLiteStore) AuthenticateSession(ctx context.Context, token string) (domain.User, error) {
	user, _, err := s.authenticatedSession(ctx, token, nil)
	return user, err
}

// AuthenticateSessionDeferredActivity returns a function to enqueue the
// activity update once the authenticated operation finishes.
func (s *SQLiteStore) AuthenticateSessionDeferredActivity(ctx context.Context, token string) (domain.User, func(), error) {
	var activity sessionTouch
	user, _, err := s.authenticatedSession(ctx, token, &activity)
	if err != nil {
		return domain.User{}, nil, err
	}
	return user, func() { s.queueSessionTouch(activity.hash, activity.seen, activity.at) }, nil
}

// AuthenticatePollingSession reads the live credential and identity in one
// point query. Activity bookkeeping runs outside the authentication path.
func (s *SQLiteStore) AuthenticatePollingSession(ctx context.Context, token string) (domain.User, error) {
	ctx = s.PollingCredentialContext(ctx)
	hash := tokenHash(token)
	user, seen, err := s.readSessionIdentity(ctx, hash, nil)
	if err != nil {
		return domain.User{}, err
	}
	defer telemetry.Begin(ctx, telemetry.CredentialActivity).End()
	s.queueSessionTouch(hash, seen, time.Now().UTC())
	return user, nil
}

// AuthenticatePointReadSession joins the session and account reads. The
// caller queues activity after delivering the authorized record.
func (s *SQLiteStore) AuthenticatePointReadSession(ctx context.Context, token string) (domain.User, func(), error) {
	ctx = s.db.withCriticalReads(ctx)
	hash := tokenHash(token)
	user, seen, err := s.readSessionIdentity(ctx, hash, nil)
	if err != nil {
		if errors.Is(err, ErrAuthExpired) {
			_, _ = s.db.ExecContext(ctx, `DELETE FROM auth_sessions WHERE token_hash=?`, hash)
		}
		return domain.User{}, nil, err
	}
	now := time.Now().UTC()
	return user, func() { s.queueSessionTouch(hash, seen, now) }, nil
}

// Joined reads distinguish an absent profile from an empty account ID.
type accessProfile struct {
	id, email, name, display, avatar, verified, deleted sql.NullString
	active                                              sql.NullInt64
}

func (p *accessProfile) columns() []any {
	return []any{&p.id, &p.email, &p.name, &p.display, &p.avatar, &p.verified, &p.active, &p.deleted}
}

func (p accessProfile) user() domain.User {
	return domain.User{ID: p.id.String, Email: p.email.String, Name: p.name.String, DisplayName: p.display.String,
		AvatarURL: p.avatar.String, EmailVerified: p.verified.Valid, Active: p.active.Int64 == 1, Deleted: p.deleted.Valid}
}

// Session callers requesting the expiry check it before account existence.
// Point and polling reads require both rows before checking the deadline.
func (s *SQLiteStore) readSessionIdentity(ctx context.Context, hash string, expiry *time.Time) (domain.User, string, error) {
	return s.sessionIdentity(ctx, hash, expiry, s.dialect == "sqlite")
}

func (s *SQLiteStore) sessionIdentity(ctx context.Context, hash string, expiry *time.Time, sqlite bool) (domain.User, string, error) {
	var profile accessProfile
	separate := sqlite && expiry != nil
	var id, expires, seen string
	const columns = `SELECT u.id,u.email,u.name,u.display_name,u.avatar_url,u.email_verified_at,u.active,u.deleted_at,s.expires_at,s.last_seen_at
		FROM auth_sessions s `
	const account = "JOIN auth_users u ON u.id=s.user_id WHERE s.token_hash=?"
	const query = columns + "LEFT " + account
	var err error
	if separate {
		err = scanPresenceRow(ctx, s.db, telemetry.PresenceSession, `SELECT user_id,expires_at,last_seen_at FROM auth_sessions WHERE token_hash=?`, []any{hash}, &id, &expires, &seen)
	} else if sqlite {
		err = s.db.scanCredentialRow(ctx, columns+account, []any{hash}, &profile.id, &profile.email, &profile.name, &profile.display, &profile.avatar, &profile.verified, &profile.active, &profile.deleted, &expires, &seen)
	} else if expiry == nil {
		err = s.db.scanCredentialRow(ctx, query, []any{hash}, append(profile.columns(), &expires, &seen)...)
	} else {
		err = scanPresenceRow(ctx, s.db, telemetry.PresenceSession, query, []any{hash}, append(profile.columns(), &expires, &seen)...)
	}
	if errors.Is(err, sql.ErrNoRows) || err == nil && expiry == nil && !profile.id.Valid {
		return domain.User{}, "", ErrAuthInvalid
	}
	if err != nil {
		return domain.User{}, "", err
	}
	until, err := time.Parse(time.RFC3339Nano, expires)
	if err != nil || time.Now().After(until) {
		return domain.User{}, "", ErrAuthExpired
	}
	var user domain.User
	if separate {
		user, err = s.authUserByID(ctx, id)
	} else {
		user = profile.user()
		err = s.decorateAppUser(ctx, &user)
	}
	if err != nil && (expiry == nil || !errors.Is(err, sql.ErrNoRows)) {
		return domain.User{}, "", err
	}
	if err != nil || !user.Active {
		return domain.User{}, "", ErrAuthInvalid
	}
	if expiry != nil {
		*expiry = until
	}
	return user, seen, nil
}

func (s *SQLiteStore) authenticatedSession(ctx context.Context, token string, activity *sessionTouch) (domain.User, time.Time, error) {
	ctx = s.db.withCriticalReads(ctx)
	hash := tokenHash(token)
	var expires time.Time
	user, lastSeenRaw, err := s.readSessionIdentity(ctx, hash, &expires)
	if err != nil {
		if errors.Is(err, ErrAuthExpired) {
			_, _ = s.db.ExecContext(ctx, `DELETE FROM auth_sessions WHERE token_hash=?`, hash)
		}
		return domain.User{}, time.Time{}, err
	}
	now := time.Now().UTC()
	if activity != nil {
		*activity = sessionTouch{hash: hash, seen: lastSeenRaw, at: now}
	} else {
		s.touchSession(ctx, hash, lastSeenRaw, now)
	}
	return user, expires, nil
}

func sessionDurationEnd(createdRaw string, days int) time.Time {
	created, err := time.Parse(time.RFC3339Nano, createdRaw)
	if err != nil {
		return time.Time{}
	}
	return created.Add(time.Duration(days) * 24 * time.Hour)
}

// DocumentSaveCheck bounds reuse of the browser check by policy and time.
type DocumentSaveCheck struct {
	Epoch               string
	durationEnd         time.Time
	workspace, document string
	stamp               copyStamp
}

func (check DocumentSaveCheck) DurationExpired(ctx context.Context) bool {
	return sessionDurationNow(ctx).After(check.durationEnd)
}

// DocumentSaveSession checks the browser's age and the installed policy in
// one statement snapshot. A miss, including apparent expiry, goes through
// ordinary admission before EnforceSessionDuration can end the session.
// On network databases with trigger capture, return the epoch before
// the browser's role and sign-in checks. The writer must match and lock it.
func (s *SQLiteStore) DocumentSaveSession(ctx context.Context, workspace, id, actor, token string) (domain.Bootstrap, DocumentSaveCheck, bool) {
	if !s.DocumentPointSaveEnabled() || workspaceReadPinned(ctx) || issueRecordSQLSnapshot(ctx) || workspace == "" || actor == "" || token == "" || id == "" {
		return domain.Bootstrap{}, DocumentSaveCheck{}, false
	}
	coverage, args := recordJournalCoverageSQL(s.db, workspace)
	// A current slug may compete with an ID. Leave that resolution and
	// pending checkpoint folds to the full admission path.
	direct, values := documentIDProbe(workspace, id)
	// This first look only chooses the statement. The live stamp below
	// must still match the proof on the installed policy's generation.
	r := s.metadataResidency
	r.mu.Lock()
	installedID := r.stamps[workspace].workspaceID
	slim := s.RecordJournalCapture() == RecordJournalCaptureTriggers && r.logical[workspace].certifiesSplitSave(r.stamps[workspace])
	r.mu.Unlock()
	var created, generation string
	var stamp copyStamp
	var number int64
	dest := []any{&created, &stamp.workspaceID, &stamp.revision}
	query := `SELECT created_at,` + metadataStampColumns
	prefix := []any{workspace, cacheKindMetadata}
	if s.dialect != "sqlite" && s.RecordJournalCapture() == RecordJournalCaptureTriggers {
		match := "a.workspace_id=workspace_states.workspace_id"
		if s.dialect == "mysql" {
			// Seek with a constant in the index collation, then check bytes.
			// The installed copy can change during SQL, so also compare the
			// bound ID with the workspace returned by this same statement.
			if installedID == "" {
				return domain.Bootstrap{}, DocumentSaveCheck{}, false
			}
			match = "a.workspace_id=? AND a.workspace_id=CAST(? AS BINARY)"
			prefix = append(prefix, installedID, installedID)
		}
		query += `,COALESCE((SELECT epoch FROM workspace_authz_epochs a WHERE ` + match + `),0),
			(SELECT generation FROM record_journal_mode WHERE id=1 AND enabled=1)`
		dest = append(dest, &number, &generation)
	}
	query += ` FROM auth_sessions CROSS JOIN workspace_states
		WHERE token_hash=? AND user_id=? AND ` + s.metadataRecordKeyEquals("workspace_key", "?") + `
		AND (` + coverage + `)=0`
	if !slim {
		query += ` AND ` + s.jsonText("data", metadataCollectionsKey+".documents") + `='array'
		AND ` + journalNoInlineDocumentsSQL(s.dialect, "data") + `
		AND ` + journalNoInlineArraySQL(s.dialect, "data", "projects")
	}
	query += ` AND (` + direct + `)=1
		AND NOT EXISTS (SELECT 1 FROM document_checkpoints WHERE workspace_key=? AND document_id=?)`
	args = append(append(prefix, tokenHash(token), actor, workspace), args...)
	args = append(args, values...)
	if err := scanPresenceRow(s.db.withCriticalReads(ctx), s.db, telemetry.PresenceSessionDuration, query, append(args, workspace, id), dest...); err != nil {
		return domain.Bootstrap{}, DocumentSaveCheck{}, false
	}
	if s.dialect == "mysql" && generation != "" && stamp.workspaceID != installedID {
		return domain.Bootstrap{}, DocumentSaveCheck{}, false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	data, ok := s.workspaces[workspace]
	r.mu.Lock()
	installed, known := r.stamps[workspace]
	source := r.logical[workspace]
	current := known && installed == stamp && source != nil && source.Stamp() == stamp && !source.behind.Load()
	if slim {
		current = current && source.certifiesSplitSave(stamp)
	}
	r.mu.Unlock()
	if !ok || !current ||
		stamp.workspaceID == "" || data.Workspace.ID != stamp.workspaceID || data.Workspace.URLKey != workspace {
		return domain.Bootstrap{}, DocumentSaveCheck{}, false
	}
	days := data.WorkspaceSettings.SessionDurationDays
	if days < 1 {
		days = 30
	}
	end := sessionDurationEnd(created, days)
	if sessionDurationNow(ctx).After(end) {
		return domain.Bootstrap{}, DocumentSaveCheck{}, false
	}
	epoch := ""
	if generation != "" {
		epoch = generation + ":" + strconv.FormatInt(number, 10)
	}
	return cloneBootstrap(domain.Bootstrap{Workspace: data.Workspace, WorkspaceSettings: data.WorkspaceSettings}), DocumentSaveCheck{Epoch: epoch, durationEnd: end, workspace: workspace, document: id, stamp: stamp}, true
}

// EnforceSessionDuration ends a session that is older than days.
func (s *SQLiteStore) EnforceSessionDuration(ctx context.Context, token string, days int) error {
	return s.enforceSessionAge(ctx, token, s.CheckSessionDuration(ctx, token, days))
}

func (s *SQLiteStore) enforceSessionAge(ctx context.Context, token string, err error) error {
	if errors.Is(err, ErrAuthExpired) {
		_, _ = s.db.ExecContext(ctx, `DELETE FROM auth_sessions WHERE token_hash=?`, tokenHash(token))
	}
	return err
}

// CheckSessionDuration returns ErrAuthExpired for a session that is older than
// days, and leaves it as it is.
func (s *SQLiteStore) CheckSessionDuration(ctx context.Context, token string, days int) error {
	if token == "" || days < 1 {
		return ErrAuthInvalid
	}
	hash := tokenHash(token)
	binding, _ := ctx.Value(issueRecordSQLSnapshotKey{}).(issueReadBinding)
	state := s.pinnedSnapshotState(ctx, binding.workspace, binding.stamp.workspaceID)
	query := "SELECT created_at FROM auth_sessions WHERE token_hash=?"
	var createdRaw, expires, userID string
	dest := []any{&createdRaw}
	if state != nil && state.matchesBrowserToken(hash) {
		query = "SELECT created_at,expires_at,user_id FROM auth_sessions WHERE token_hash=?"
		dest = append(dest, &expires, &userID)
	}
	if err := scanPresenceRow(s.db.withCriticalReads(ctx), s.db, telemetry.PresenceSessionDuration, query, []any{hash}, dest...); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrAuthInvalid
		}
		return err
	}
	if sessionDurationNow(ctx).After(sessionDurationEnd(createdRaw, days)) {
		return ErrAuthExpired
	}
	if userID != "" {
		state.rememberSession(hash, userID, createdRaw, expires)
	}
	return nil
}

func (s *SQLiteStore) Session(ctx context.Context, token string) (domain.AuthSession, error) {
	user, expires, err := s.authenticatedSession(ctx, token, nil)
	if err != nil {
		return domain.AuthSession{}, err
	}
	account, err := s.AccountForUser(ctx, user.ID)
	if err != nil {
		return domain.AuthSession{}, err
	}
	return domain.AuthSession{User: user, Memberships: account.Workspaces, ExpiresAt: expires}, nil
}

func (s *SQLiteStore) Logout(ctx context.Context, token string) error {
	var userID string
	_ = s.db.QueryRowContext(ctx, `SELECT user_id FROM auth_sessions WHERE token_hash=?`, tokenHash(token)).Scan(&userID)
	err := s.membershipWrite(ctx, func(ctx context.Context, tx *sqlTx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM auth_sessions WHERE token_hash=?`, tokenHash(token))
		return err
	})
	if err == nil {
		s.accountAccessChanged(userID)
	}
	return err
}

func (s *SQLiteStore) UpdateProfile(ctx context.Context, userID, displayName, username, avatarURL string) (domain.User, error) {
	displayName, username = strings.TrimSpace(displayName), strings.TrimSpace(username)
	if displayName == "" || username == "" {
		return domain.User{}, invalidValue("name and username are required")
	}
	if err := checkTextFields(textField{"displayName", displayName, domain.UserNameMaxLength}, textField{"username", username, domain.UserNameMaxLength}, textField{"avatarUrl", strings.TrimSpace(avatarURL), domain.AvatarURLMaxLength}); err != nil {
		return domain.User{}, err
	}
	avatarURL = strings.TrimSpace(avatarURL)
	current, err := s.authUserByID(ctx, userID)
	if err != nil {
		return domain.User{}, err
	}
	if current.Deleted {
		return domain.User{}, ErrAuthForbidden
	}
	// The current values again leave the row (and its updated_at) as it is.
	if current.Name == username && current.DisplayName == displayName && current.AvatarURL == avatarURL {
		return current, nil
	}
	// Erasure can commit after the pre-read. Check the same row at write time.
	result, err := s.db.ExecContext(ctx, `UPDATE auth_users SET name=?,display_name=?,avatar_url=?,updated_at=? WHERE id=? AND deleted_at IS NULL`, username, displayName, avatarURL, formatStoredTime(time.Now()), userID)
	if err != nil {
		return domain.User{}, err
	}
	if count, err := result.RowsAffected(); err != nil {
		return domain.User{}, err
	} else if count != 1 {
		return domain.User{}, ErrAuthForbidden
	}
	current.Name, current.DisplayName, current.AvatarURL = username, displayName, avatarURL
	return current, nil
}

func (s *SQLiteStore) UpdateMemberIdentity(ctx context.Context, userID, displayName, username, email string) (domain.User, error) {
	displayName, username, email = strings.TrimSpace(displayName), strings.TrimSpace(username), normalizeEmail(email)
	if displayName == "" || username == "" || !strings.Contains(email, "@") {
		return domain.User{}, invalidValue("invalid member identity")
	}
	if err := checkTextFields(textField{"displayName", displayName, domain.UserNameMaxLength}, textField{"username", username, domain.UserNameMaxLength}, textField{"email", email, domain.EmailMaxLength}); err != nil {
		return domain.User{}, err
	}
	current, err := s.authUserByID(ctx, userID)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.User{}, ErrAuthForbidden
	}
	if err != nil {
		return domain.User{}, err
	}
	if current.Deleted {
		return domain.User{}, ErrAuthForbidden
	}
	if current.DisplayName == displayName && current.Name == username && current.Email == email {
		return current, nil
	}
	result, err := s.db.ExecContext(ctx, `UPDATE auth_users SET display_name=?,name=?,email=?,updated_at=? WHERE id=? AND deleted_at IS NULL`, displayName, username, email, formatStoredTime(time.Now()), userID)
	if err != nil {
		return domain.User{}, err
	}
	if count, err := result.RowsAffected(); err != nil {
		return domain.User{}, err
	} else if count != 1 {
		return domain.User{}, ErrAuthForbidden
	}
	current.DisplayName, current.Name, current.Email = displayName, username, email
	return current, nil
}

// ChangePassword sets a new password for whoever knows the current one, and ends
// the person's other sessions. The session of currentToken stays.
func (s *SQLiteStore) ChangePassword(ctx context.Context, userID, currentToken, currentPassword, nextPassword string) error {
	if len(nextPassword) < 8 {
		return invalidValue("password must be at least 8 characters")
	}
	var hash string
	if err := s.db.QueryRowContext(ctx, `SELECT password_hash FROM auth_users WHERE id=? AND active=1 AND deleted_at IS NULL`, userID).Scan(&hash); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrAuthExpired
		}
		return err
	}
	if bcrypt.CompareHashAndPassword([]byte(hash), []byte(currentPassword)) != nil {
		return ErrAuthInvalid
	}
	return s.setPassword(ctx, userID, currentToken, nextPassword, "", hash)
}

// setPassword commits the password, session revocation and any reset
// token claim together. Only a reset also revokes linked chat identities.
func (s *SQLiteStore) setPassword(ctx context.Context, userID, keptToken, password, resetHash, verifiedHash string) error {
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return err
	}
	err = s.membershipWrite(ctx, func(ctx context.Context, tx *sqlTx) error {
		query := `UPDATE auth_users SET password_hash=?,updated_at=? WHERE id=?`
		args := []any{string(hash), formatStoredTime(time.Now()), userID}
		if verifiedHash != "" {
			// Recheck the current password in the write that locks the account.
			query += " AND active=1 AND deleted_at IS NULL AND " + s.metadataRecordKeyEquals("password_hash", "?")
			args = append(args, verifiedHash)
		}
		result, err := tx.ExecContext(ctx, query, args...)
		if err != nil {
			return err
		}
		if rowsAffected(result) != 1 {
			if verifiedHash == "" {
				return ErrAuthExpired
			}
			// Only a live account with a different password gets a validation error.
			var current string
			err := tx.QueryRowContext(ctx, `SELECT password_hash FROM auth_users WHERE id=? AND active=1 AND deleted_at IS NULL`+fenceLock(tx, true), userID).Scan(&current)
			if errors.Is(err, sql.ErrNoRows) || (err == nil && current == verifiedHash) {
				return ErrAuthExpired
			}
			if err != nil {
				return err
			}
			return ErrAuthInvalid
		}
		hashes, err := lockSessionsForDelete(ctx, tx, userID, tokenHash(keptToken), "")
		if err != nil {
			return err
		}
		if resetHash != "" {
			// Recheck the link after waiting for the account and sessions on
			// every attempt. Only the transaction that claims it can commit.
			now := formatStoredTime(time.Now())
			result, err := tx.ExecContext(ctx, `UPDATE auth_tokens SET used_at=? WHERE token_hash=? AND user_id=? AND kind='reset' AND used_at IS NULL AND expires_at>?`, now, resetHash, userID, now)
			if err != nil {
				return err
			}
			if rowsAffected(result) != 1 {
				return ErrAuthExpired
			}
			if err := revokeChatIdentities(ctx, tx, userID); err != nil {
				return err
			}
		}
		// Finish the reset before session deletion advances the access epoch.
		_, err = deleteLockedSessions(ctx, tx, userID, hashes)
		return err
	})
	if err != nil {
		return err
	}
	s.accountAccessChanged(userID)
	return nil
}

func (s *SQLiteStore) ListSessions(ctx context.Context, userID, currentToken string) ([]domain.AccountSession, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT token_hash,expires_at,created_at,last_seen_at FROM auth_sessions WHERE user_id=? AND expires_at>? ORDER BY last_seen_at DESC`, userID, formatStoredTime(time.Now()))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []domain.AccountSession{}
	currentHash := tokenHash(currentToken)
	for rows.Next() {
		var hash, expiresRaw, createdRaw, seenRaw string
		if err := rows.Scan(&hash, &expiresRaw, &createdRaw, &seenRaw); err != nil {
			return nil, err
		}
		expires, _ := time.Parse(time.RFC3339Nano, expiresRaw)
		created, _ := time.Parse(time.RFC3339Nano, createdRaw)
		seen, _ := time.Parse(time.RFC3339Nano, seenRaw)
		result = append(result, domain.AccountSession{ID: hash[:min(12, len(hash))], Current: hash == currentHash, ExpiresAt: expires, CreatedAt: created, LastSeenAt: seen})
	}
	return result, rows.Err()
}

// Collect the exact set before any delete advances an epoch. A session
// created after the locking read belongs to a later sign-in.
func lockSessionsForDelete(ctx context.Context, tx *sqlTx, userID, keep, prefix string) ([]string, error) {
	query := "SELECT token_hash FROM auth_sessions WHERE user_id=? AND token_hash<>?"
	args := []any{userID, keep}
	if prefix != "" {
		query += " AND token_hash LIKE ?"
		args = append(args, prefix+"%")
	}
	return lockSessionRows(ctx, tx, query, args...)
}

func (s *SQLiteStore) deleteSessionsTx(ctx context.Context, tx *sqlTx, userID, keep, prefix string) (int, error) {
	hashes, err := lockSessionsForDelete(ctx, tx, userID, keep, prefix)
	if err != nil {
		return 0, err
	}
	return deleteLockedSessions(ctx, tx, userID, hashes)
}

func deleteLockedSessions(ctx context.Context, tx *sqlTx, userID string, hashes []string) (int, error) {
	for batch := range slices.Chunk(hashes, recordFenceBatch) {
		where, args := bindList("token_hash", batch)
		if _, err := tx.ExecContext(ctx, "DELETE FROM auth_sessions WHERE user_id=? AND "+where, append([]any{userID}, args...)...); err != nil {
			return 0, err
		}
	}
	return len(hashes), nil
}

func (s *SQLiteStore) RevokeOtherSessions(ctx context.Context, userID, currentToken string) error {
	err := s.membershipWrite(ctx, func(ctx context.Context, tx *sqlTx) error {
		_, err := s.deleteSessionsTx(ctx, tx, userID, tokenHash(currentToken), "")
		return err
	})
	if err == nil {
		err = revokeChatIdentities(ctx, s.db, userID)
		s.accountAccessChanged(userID)
	}
	return err
}

func (s *SQLiteStore) RevokeSession(ctx context.Context, userID, sessionID, currentToken string) error {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return ErrAuthInvalid
	}
	currentHash := tokenHash(currentToken)
	var count int
	err := s.membershipWrite(ctx, func(ctx context.Context, tx *sqlTx) error {
		var err error
		count, err = s.deleteSessionsTx(ctx, tx, userID, currentHash, sessionID)
		return err
	})
	if err != nil {
		return err
	}
	if count != 1 {
		return sql.ErrNoRows
	}
	err = revokeChatIdentities(ctx, s.db, userID)
	s.accountAccessChanged(userID)
	return err
}

func (s *SQLiteStore) ListAuthIdentities(ctx context.Context, userID string) ([]domain.AuthIdentity, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id,user_id,provider,issuer,subject,username,claims_json,created_at,last_login_at FROM auth_identities WHERE user_id=? ORDER BY last_login_at DESC`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []domain.AuthIdentity{}
	for rows.Next() {
		var item domain.AuthIdentity
		var created, lastLogin string
		if err := rows.Scan(&item.ID, &item.UserID, &item.Provider, &item.Issuer, &item.Subject, &item.Username, &item.ClaimsJSON, &created, &lastLogin); err != nil {
			return nil, err
		}
		item.CreatedAt, _ = time.Parse(time.RFC3339Nano, created)
		item.LastLoginAt, _ = time.Parse(time.RFC3339Nano, lastLogin)
		item.ClaimsJSON = "" // claims can contain sensitive IdP attributes
		items = append(items, item)
	}
	return items, rows.Err()
}

func (s *SQLiteStore) UnlinkAuthIdentity(ctx context.Context, userID, identityID string) error {
	var passwordHash string
	if err := s.db.QueryRowContext(ctx, `SELECT password_hash FROM auth_users WHERE id=?`, userID).Scan(&passwordHash); err != nil {
		return err
	}
	var count int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM auth_identities WHERE user_id=?`, userID).Scan(&count); err != nil {
		return err
	}
	if count <= 1 && passwordHash == "" {
		return errors.New("cannot unlink the only sign-in method")
	}
	result, err := s.db.ExecContext(ctx, `DELETE FROM auth_identities WHERE id=? AND user_id=?`, identityID, userID)
	if err != nil {
		return err
	}
	if affected, _ := result.RowsAffected(); affected != 1 {
		return sql.ErrNoRows
	}
	return nil
}

// Workspace erasure locks the account even when there is no membership yet.
func lockLiveProviderAccount(ctx context.Context, tx *sqlTx, userID string) error {
	if err := tx.lockSQLiteOAuthWriter(ctx); err != nil {
		return err
	}
	lock := ""
	if tx.dialect != "sqlite" {
		lock = " FOR SHARE"
	}
	var live int
	err := tx.QueryRowContext(ctx, `SELECT 1 FROM auth_users WHERE id=? AND active=1 AND deleted_at IS NULL`+lock, userID).Scan(&live)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrAuthInvalid
	}
	return err
}

// EnsureWorkspaceMembership adds a person who signs in through the workspace's
// identity provider. A suspended member stays suspended: only an administrator
// or an invitation brings them back.
func (s *SQLiteStore) EnsureWorkspaceMembership(ctx context.Context, workspaceID, userID string) error {
	err := s.membershipWrite(ctx, func(ctx context.Context, tx *sqlTx) error {
		if err := lockLiveProviderAccount(ctx, tx, userID); err != nil {
			return err
		}
		if err := s.refuseErasedMember(ctx, tx, workspaceID, userID); err != nil {
			return err
		}
		now := formatStoredTime(time.Now())
		if _, err := tx.ExecContext(ctx, `INSERT INTO workspace_memberships(workspace_id,user_id,role,status,joined_at,last_seen_at) VALUES(?,?,?,?,?,?) ON CONFLICT(workspace_id,user_id) DO UPDATE SET last_seen_at=excluded.last_seen_at`, workspaceID, userID, "member", "active", now, now); err != nil {
			return err
		}
		return oauthActiveMembership(ctx, tx, workspaceID, userID, "")
	})
	if err == nil {
		s.syncMemberDirectoryByID(ctx, workspaceID, userID)
	}
	return err
}

// HasWorkspaceMembership reports whether userID has a membership row in the workspace (any status), including
// members provisioned by an identity provider who have not signed in yet.
func (s *SQLiteStore) HasWorkspaceMembership(ctx context.Context, workspaceID, userID string) (bool, error) {
	var count int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM workspace_memberships WHERE workspace_id=? AND user_id=?`, workspaceID, userID).Scan(&count)
	return count > 0, err
}

func (s *SQLiteStore) VerifyEmail(ctx context.Context, token string) error {
	hash := tokenHash(token)
	userID, err := s.unusedAuthTokenOwner(ctx, hash, "verify")
	if err != nil {
		return err
	}
	return s.membershipWrite(ctx, func(ctx context.Context, tx *sqlTx) error {
		// Lock the account before claiming the link. Verification advances the epoch last.
		if tx.dialect == "sqlite" {
			if err := tx.lockSQLiteOAuthWriter(ctx); err != nil {
				return err
			}
		} else if err := lockMembershipAccount(ctx, tx, userID); err != nil {
			return err
		}
		now := formatStoredTime(time.Now())
		result, err := tx.ExecContext(ctx, `UPDATE auth_tokens SET used_at=? WHERE token_hash=? AND user_id=? AND kind='verify' AND used_at IS NULL AND expires_at>?`, now, hash, userID, now)
		if err != nil {
			return err
		}
		if rowsAffected(result) != 1 {
			return ErrAuthExpired
		}
		result, err = tx.ExecContext(ctx, `UPDATE auth_users SET email_verified_at=?,updated_at=? WHERE id=?`, now, now, userID)
		if err != nil {
			return err
		}
		if rowsAffected(result) != 1 {
			return ErrAuthExpired
		}
		return nil
	})
}

func (s *SQLiteStore) RequestEmailVerification(ctx context.Context, email string) (string, error) {
	user, _, err := s.authUserByEmail(ctx, email)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", PreWriteDatabaseError(err)
	}
	if err != nil || user.EmailVerified || !user.Active {
		return "", nil
	}
	return s.createAuthToken(ctx, user.ID, "verify", 24*time.Hour)
}

func (s *SQLiteStore) RequestPasswordReset(ctx context.Context, email string) (string, error) {
	user, _, err := s.authUserByEmail(ctx, email)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", PreWriteDatabaseError(err)
	}
	if err != nil {
		return "", nil
	}
	return s.createAuthToken(ctx, user.ID, "reset", time.Hour)
}

func (s *SQLiteStore) ResetPassword(ctx context.Context, token, password string) error {
	if len(password) < 8 {
		return fmt.Errorf("password must be at least 8 characters")
	}
	resetHash := tokenHash(token)
	userID, err := s.unusedAuthTokenOwner(ctx, resetHash, "reset")
	if err != nil {
		return err
	}
	err = s.setPassword(ctx, userID, "", password, resetHash, "")
	if err == nil {
		if auditErr := s.RecordAccountAudit(ctx, userID, "", domain.AuditLogEntry{Action: "password_reset", ResourceType: "account"}); auditErr != nil {
			slog.Error("password reset not audited", "error", auditErr)
		}
	}
	return err
}

// RequestLoginToken issues a one-time kind=login token for magic-link / SSO bounce (LS-0083).
func (s *SQLiteStore) RequestLoginToken(ctx context.Context, email string) (string, error) {
	user, _, err := s.authUserByEmail(ctx, email)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	if err != nil || !user.Active {
		return "", nil
	}
	if !user.EmailVerified {
		return "", nil
	}
	return s.createAuthToken(ctx, user.ID, "login", time.Hour)
}

// LoginWithAuthToken consumes a kind=login token for email+authToken sign-in.
// When forceReauth is true, existing sessions for the user are revoked first.
func (s *SQLiteStore) LoginWithAuthToken(ctx context.Context, email, token string, forceReauth bool) (domain.AuthSession, string, error) {
	email = normalizeEmail(email)
	if email == "" || strings.TrimSpace(token) == "" {
		return domain.AuthSession{}, "", ErrAuthInvalid
	}
	user, _, err := s.authUserByEmail(ctx, email)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return domain.AuthSession{}, "", err
	}
	if err != nil || !user.Active {
		return domain.AuthSession{}, "", ErrAuthInvalid
	}
	hash := tokenHash(token)
	owner, err := s.unusedAuthTokenOwner(ctx, hash, "login")
	if err != nil {
		return domain.AuthSession{}, "", err
	}
	var session domain.AuthSession
	if owner == user.ID {
		session, err = s.sessionForUser(ctx, user, false)
		if err != nil {
			return domain.AuthSession{}, "", err
		}
	}
	sessionToken, err := randomToken()
	if err != nil {
		return domain.AuthSession{}, "", err
	}
	var expires time.Time
	err = s.membershipWrite(ctx, func(ctx context.Context, tx *sqlTx) error {
		if err := tx.lockSQLiteOAuthWriter(ctx); err != nil {
			return err
		}
		var verified sql.NullString
		err := tx.QueryRowContext(ctx, `SELECT email_verified_at FROM auth_users WHERE id=? AND email=? AND active=1 AND deleted_at IS NULL`+fenceLock(tx, true), user.ID, email).Scan(&verified)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrAuthInvalid
		}
		if err != nil {
			return err
		}
		var hashes []string
		if forceReauth && owner == user.ID {
			hashes, err = lockSessionRows(ctx, tx, "SELECT token_hash FROM auth_sessions WHERE user_id=?", user.ID)
			if err != nil {
				return err
			}
		}
		now := formatStoredTime(time.Now())
		result, err := tx.ExecContext(ctx, `UPDATE auth_tokens SET used_at=? WHERE token_hash=? AND user_id=? AND kind='login' AND used_at IS NULL AND expires_at>?`, now, hash, owner, now)
		if err != nil {
			return err
		}
		if rowsAffected(result) != 1 {
			return ErrAuthExpired
		}
		// A different active email still consumes the link, without signing in.
		if owner != user.ID {
			return nil
		}
		if !verified.Valid {
			if _, err := tx.ExecContext(ctx, `UPDATE auth_users SET email_verified_at=?,updated_at=? WHERE id=?`, now, now, user.ID); err != nil {
				return err
			}
		}
		if forceReauth {
			// Match workspace rename before the session change advances policy.
			if err := revokeChatIdentities(ctx, tx, user.ID); err != nil {
				return err
			}
			if _, err := deleteLockedSessions(ctx, tx, user.ID, hashes); err != nil {
				return err
			}
		}
		expires, err = insertSessionTx(ctx, tx, user.ID, sessionToken)
		return err
	})
	// Recheck streams whenever the revocations may have committed.
	if forceReauth && owner == user.ID && (err == nil || MayHaveCommitted(err)) {
		s.accountAccessChanged(user.ID)
	}
	if err != nil {
		return domain.AuthSession{}, "", err
	}
	if owner != user.ID {
		return domain.AuthSession{}, "", ErrAuthInvalid
	}
	session.User.EmailVerified = true
	session.ExpiresAt = expires
	return session, sessionToken, nil
}

func (s *SQLiteStore) WorkspaceRole(ctx context.Context, workspaceID, userID string) (string, string, error) {
	var role, status string
	// A bound workspace reader still takes precedence over pool selection.
	query, args := streamWorkspaceQuery(ctx, `SELECT role,status FROM workspace_memberships WHERE workspace_id=? AND user_id=?`, workspaceID, userID)
	err := s.db.scanAuthorizationRow(s.db.withCriticalReads(ctx), s.db, telemetry.AuthorizationWorkspaceRole, telemetry.PresenceWorkspaceRole, query, args, &role, &status)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", ErrAuthForbidden
	}
	return role, status, err
}

// mutationWorkspaceRole reads the actor's role before a write. A database
// outage or deadline is returned as ErrDatabaseUnavailable (503 with
// Retry-After); every other failure, including a canceled request, keeps the
// previous answer of no access.
func (s *SQLiteStore) mutationWorkspaceRole(ctx context.Context, workspaceID, userID string) (string, error) {
	return activeMutationRole(s.WorkspaceRole(ctx, workspaceID, userID))
}

func activeMutationRole(role, status string, err error) (string, error) {
	if err != nil {
		if err := PreWriteDatabaseError(err); errors.Is(err, ErrDatabaseUnavailable) {
			return "", err
		}
		return "", ErrAuthForbidden
	}
	if status != "active" {
		return "", ErrAuthForbidden
	}
	return role, nil
}

func (s *SQLiteStore) viewerActorAccess(ctx context.Context, workspaceID, userID, storedID string, take *bool) (string, []string, error) {
	if storedID == userID {
		return s.mutationActorAccess(ctx, workspaceID, userID)
	}
	var role, status string
	column, values := s.viewerRoleColumn(ctx, storedID, nil)
	query, args := streamWorkspaceQuery(ctx, `SELECT role,status`+column+` FROM workspace_memberships WHERE workspace_id=? AND user_id=?`, append(values, workspaceID, userID)...)
	err := s.db.scanAuthorizationRow(ctx, s.db, telemetry.AuthorizationWorkspaceRole, telemetry.PresenceWorkspaceRole, query, args, &role, &status, take)
	role, err = activeMutationRole(role, status, err)
	if err != nil {
		return "", nil, err
	}
	teams, err := s.actorTeamIDs(ctx, workspaceID, userID)
	return role, teams, PreWriteDatabaseError(err)
}

func (s *SQLiteStore) mutationActorAccess(ctx context.Context, workspaceID, userID string) (string, []string, error) {
	role, err := s.mutationWorkspaceRole(ctx, workspaceID, userID)
	if err != nil {
		return "", nil, err
	}
	teams, err := s.actorTeamIDs(ctx, workspaceID, userID)
	return role, teams, PreWriteDatabaseError(err)
}

func (s *SQLiteStore) TeamRole(ctx context.Context, workspaceID, teamID, userID string) (string, error) {
	// Workspace owners/admins can administer every team. Team owners are also
	// inherited by descendants.
	workspaceRole, status, err := s.WorkspaceRole(ctx, workspaceID, userID)
	if err != nil && !errors.Is(err, ErrAuthForbidden) {
		return "", err
	}
	if status == "active" && isWorkspaceAdminRole(workspaceRole) {
		return "owner", nil
	}
	data, _, ok := s.workspaceByID(workspaceID)
	if !ok {
		return "", ErrAuthForbidden
	}
	role, err := s.teamRoleDirect(ctx, workspaceID, teamID, userID)
	if err != nil {
		return "", err
	}
	if role == "owner" {
		return role, nil
	}
	// Walk the parent chain defensively. A malformed cycle must not turn into
	// an unbounded authorization query.
	seen := map[string]bool{}
	for current := teamID; current != "" && !seen[current]; {
		seen[current] = true
		settings, exists := data.TeamSettings[current]
		if !exists || settings.ParentTeamID == "" {
			break
		}
		parent := settings.ParentTeamID
		parentRole, err := s.teamRoleDirect(ctx, workspaceID, parent, userID)
		if err != nil {
			return "", err
		}
		if parentRole == "owner" {
			return "owner", nil
		}
		current = parent
	}
	if role != "" {
		return role, nil
	}
	return "", ErrAuthForbidden
}

func (s *SQLiteStore) teamRoleDirect(ctx context.Context, workspaceID, teamID, userID string) (string, error) {
	var role string
	err := s.db.QueryRowContext(ctx, `SELECT role FROM team_memberships WHERE workspace_id=? AND team_id=? AND user_id=?`, workspaceID, teamID, userID).Scan(&role)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return role, err
}

func isWorkspaceAdminRole(role string) bool {
	role = strings.ToLower(strings.TrimSpace(role))
	return role == "admin" || role == "owner"
}

func (s *SQLiteStore) AccountForUser(ctx context.Context, userID string) (domain.AccountBootstrap, error) {
	// Account statements never queue behind metadata reads and writes for a
	// connection (critical_reads.go).
	ctx = s.db.withCriticalReads(ctx)
	result, err := s.OAuthAccountForUser(ctx, userID)
	if err != nil {
		return result, err
	}
	counts, err := s.issueCollectionCounts(ctx)
	if err != nil {
		return result, err
	}
	for i := range result.Workspaces {
		result.Workspaces[i].IssueCount = counts[result.Workspaces[i].Workspace.URLKey]
	}
	return result, nil
}

func (s *SQLiteStore) SetLastWorkspace(ctx context.Context, userID, workspaceKey string) error {
	var data domain.Bootstrap
	var ok bool
	if s.metadataResidency != nil {
		s.mu.RLock()
		key := workspaceKey
		if key == "" {
			key = s.lastWorkspaceKey
		}
		data, ok = s.workspaces[key]
		s.mu.RUnlock()
	} else {
		data, ok = s.WorkspaceMetadata(workspaceKey)
	}
	if !ok {
		return ErrAuthForbidden
	}
	if _, err := s.mutationWorkspaceRole(ctx, data.Workspace.ID, userID); err != nil {
		return err
	}
	// The current workspace again leaves the account state as it is.
	var current string
	if s.db.QueryRowContext(ctx, `SELECT last_workspace_key FROM auth_account_state WHERE user_id=?`, userID).Scan(&current) == nil && current == workspaceKey {
		return nil
	}
	now := formatStoredTime(time.Now())
	_, err := s.db.ExecContext(ctx, `INSERT INTO auth_account_state(user_id,last_workspace_key,updated_at) VALUES(?,?,?) ON CONFLICT(user_id) DO UPDATE SET last_workspace_key=excluded.last_workspace_key,updated_at=excluded.updated_at`, userID, workspaceKey, now)
	return err
}

func (s *SQLiteStore) BootstrapForUser(ctx context.Context, workspaceKey, userID string) (domain.Bootstrap, bool, error) {
	if view, release, handled := s.coldProjectionView(ctx, "BootstrapForUser", workspaceKey); handled {
		defer release()
		if view == nil {
			return domain.Bootstrap{}, false, nil
		}
		return view.BootstrapForUser(ctx, view.lastWorkspaceKey, userID)
	}
	data, ok := s.BootstrapForContext(ctx, workspaceKey)
	if !ok {
		return domain.Bootstrap{}, false, nil
	}
	return s.projectBootstrapForUser(ctx, data, userID)
}

func (s *SQLiteStore) projectBootstrapForUser(ctx context.Context, data domain.Bootstrap, userID string) (domain.Bootstrap, bool, error) {
	return s.projectBootstrapForMembership(ctx, data, userID, nil, nil)
}

// viewer, when supplied, is the active principal already read in this
// snapshot. Its caller also merged team default favorites in that snapshot.
func (s *SQLiteStore) projectBootstrapForMembership(ctx context.Context, data domain.Bootstrap, userID string, viewer *domain.WorkspaceMember, body *bootstrapBodyProjection, actorIDs ...string) (domain.Bootstrap, bool, error) {
	if s.BoundedMetadataEnabled() && !metadataOutputOwnerPresent(ctx) {
		// Even an unowned legacy caller must observe a newly introduced
		// bounded-read failure rather than silently emptying its directory.
		ctx = WithMetadataOutputOwner(ctx, nil)
	}
	data.CommentActions = nil // Proposals are returned only by their permission-checked issue endpoint.
	if viewer == nil {
		role, status, err := s.WorkspaceRole(ctx, data.Workspace.ID, userID)
		if err != nil {
			return domain.Bootstrap{}, false, err
		}
		if status != "active" {
			return domain.Bootstrap{}, false, ErrAuthForbidden
		}
		user, err := s.authUserByID(ctx, userID)
		if err != nil {
			return domain.Bootstrap{}, false, err
		}
		data.Viewer, data.ViewerRole = user, role
		if err := s.mergeTeamDefaultFavorites(ctx, &data, userID); err != nil {
			return domain.Bootstrap{}, false, err
		}
	} else {
		data.Viewer, data.ViewerRole = viewer.User, viewer.Role
	}
	role := data.ViewerRole
	if !isWorkspaceAdminRole(role) {
		data.AuditLog = []domain.AuditLogEntry{}
	}
	var selection MemberDirectorySelection
	if len(actorIDs) > 0 {
		selection.Users = make(map[string]bool, len(actorIDs))
		for _, id := range actorIDs {
			selection.Users[id] = true
		}
	}
	var err error
	data.Members, err = s.SelectedMembers(ctx, data.Workspace.ID, selection)
	if err != nil {
		return domain.Bootstrap{}, false, err
	}
	if !data.WorkspaceSettings.SCIMEnabled {
		// Turning SCIM provisioning off hands every member back to admins.
		for index := range data.Members {
			data.Members[index].ManagedBy = ""
		}
	}
	data.TeamMembers, err = s.listTeamMembers(ctx, data.Workspace.ID, actorIDs...)
	if err != nil {
		return domain.Bootstrap{}, false, err
	}
	data.DepartedMembers = nil
	if isWorkspaceAdminRole(role) && len(actorIDs) == 0 {
		data.Invitations, _ = s.ListInvitations(ctx, data.Workspace.ID)
		data.DepartedMembers, _ = s.ListDepartedMembers(ctx, data.Workspace.ID, data.Workspace.URLKey)
	} else {
		data.Invitations = []domain.Invitation{}
	}
	return s.finishMembershipProjection(ctx, data, userID, body)
}

func (s *SQLiteStore) finishMembershipProjection(ctx context.Context, data domain.Bootstrap, userID string, body *bootstrapBodyProjection) (domain.Bootstrap, bool, error) {
	role := data.ViewerRole
	if s.BoundedMetadataEnabled() {
		if err := metadataOutputError(ctx); err != nil {
			return domain.Bootstrap{}, false, err
		}
	}
	data.Users = make([]domain.User, 0, len(data.Members))
	for _, member := range data.Members {
		data.Users = append(data.Users, member.User)
	}
	allowed := visibleTeamSet(&data, userID, role)
	if s.BoundedMetadataEnabled() {
		if capture, _ := ctx.Value(collaborationProjectionCaptureKey{}).(*collaborationProjectionCapture); capture != nil {
			if err := capture.capture(ctx, data, allowed); err != nil {
				return domain.Bootstrap{}, false, err
			}
		}
	}
	scope := viewerTeamScope(data, allowed, userID, role)
	data.ProjectEstimates()
	filterBootstrapTeams(&data, scope, role == "guest")
	filterAgentActivities(&data, userID)
	hasSpecificStates := map[string]bool{}
	for _, state := range data.States {
		if state.TeamID != "" {
			hasSpecificStates[state.TeamID] = true
		}
	}
	needGlobalStates := slices.ContainsFunc(data.Teams, func(team domain.Team) bool { return allowed[team.ID] && !hasSpecificStates[team.ID] })
	data.States = slices.DeleteFunc(data.States, func(state domain.WorkflowState) bool {
		if state.TeamID == "" {
			return !needGlobalStates
		}
		return !allowed[state.TeamID]
	})
	for teamID := range data.TeamSettings {
		if !allowed[teamID] {
			delete(data.TeamSettings, teamID)
		}
	}
	if len(data.TeamParents) > 0 {
		filteredParents := make(map[string]string, len(data.TeamParents))
		for teamID, parentID := range data.TeamParents {
			if allowed[teamID] && (parentID == "" || allowed[parentID]) {
				filteredParents[teamID] = parentID
			}
		}
		data.TeamParents = filteredParents
	}
	for teamID := range data.CycleSettings {
		if !allowed[teamID] {
			delete(data.CycleSettings, teamID)
		}
	}
	data.IssueTemplates = slices.DeleteFunc(data.IssueTemplates, func(item domain.IssueTemplate) bool { return item.TeamID != "" && !allowed[item.TeamID] })
	data.ProjectTemplates = slices.DeleteFunc(data.ProjectTemplates, func(item domain.ProjectTemplate) bool {
		return len(item.TeamIDs) > 0 && !slices.ContainsFunc(item.TeamIDs, func(teamID string) bool { return allowed[teamID] })
	})
	if len(data.ProjectTemplates) > 0 {
		data.ProjectTemplates = slices.Clone(data.ProjectTemplates)
		for index := range data.ProjectTemplates {
			if len(data.ProjectTemplates[index].TeamIDs) > 0 {
				data.ProjectTemplates[index].TeamIDs = slices.DeleteFunc(slices.Clone(data.ProjectTemplates[index].TeamIDs), func(teamID string) bool { return !allowed[teamID] })
			}
		}
	}
	BlankHiddenTemplateDefaults(&data)
	data.Notifications = slices.DeleteFunc(data.Notifications, func(item domain.Notification) bool { return item.RecipientID != userID })
	data.NotificationDeliveries = slices.DeleteFunc(data.NotificationDeliveries, func(item domain.NotificationDelivery) bool { return item.RecipientID != userID })
	if preferences, ok := data.NotificationPreferences[userID]; ok {
		data.NotificationPreferences = map[string]domain.NotificationPreferences{userID: preferences}
	} else {
		data.NotificationPreferences = map[string]domain.NotificationPreferences{}
	}
	if settings, ok := data.UserSettings[userID]; ok {
		data.UserSettings = map[string]domain.UserSettings{userID: settings}
	} else {
		data.UserSettings = map[string]domain.UserSettings{}
	}
	data.Drafts = slices.DeleteFunc(data.Drafts, func(item domain.Draft) bool { return item.UserID != userID })
	data.ProviderJobs = slices.DeleteFunc(data.ProviderJobs, func(item domain.ProviderJob) bool { return item.UserID != userID })
	data.Favorites = slices.DeleteFunc(data.Favorites, func(item domain.Favorite) bool { return item.UserID != userID })
	data.FavoriteFolders = slices.DeleteFunc(data.FavoriteFolders, func(item domain.FavoriteFolder) bool { return item.UserID != userID })
	data.Subscriptions = slices.DeleteFunc(data.Subscriptions, func(item domain.Subscription) bool { return item.UserID != userID })
	// The persisted flag is a compatibility field. The viewer's own favorite
	// records determine its value, never another member's last toggle.
	favoriteIDs := map[string]bool{}
	for _, favorite := range data.Favorites {
		favoriteIDs[favorite.ResourceType+":"+favorite.ResourceID] = true
	}
	for i := range data.Documents {
		data.Documents[i].Favorite = favoriteIDs["document:"+data.Documents[i].ID]
	}
	for i := range data.Cycles {
		data.Cycles[i].Favorite = favoriteIDs["cycle:"+data.Cycles[i].ID]
	}
	for i := range data.Initiatives {
		data.Initiatives[i].Favorite = favoriteIDs["initiative:"+data.Initiatives[i].ID]
	}
	for i := range data.SavedViews {
		data.SavedViews[i].Favorite = favoriteIDs["view:"+data.SavedViews[i].ID]
	}
	for i := range data.Reviews {
		data.Reviews[i].Favorite = favoriteIDs["review:"+data.Reviews[i].ID] || favoriteIDs["review:"+data.Reviews[i].SlugID]
	}
	data.ImportJobs = slices.DeleteFunc(data.ImportJobs, func(item domain.ImportJob) bool { return item.UserID != userID })
	data.ExportJobs = slices.DeleteFunc(data.ExportJobs, func(item domain.ExportJob) bool { return item.UserID != userID })
	data.MigrationJobs = slices.DeleteFunc(data.MigrationJobs, func(item domain.MigrationJob) bool {
		return item.UserID != userID && !isWorkspaceAdminRole(role)
	})
	data.AIConversations = slices.DeleteFunc(data.AIConversations, func(item domain.AIConversation) bool { return item.UserID != userID })
	if len(data.AIPromptProgress) > 0 {
		conversations := make(map[string]bool, len(data.AIConversations))
		for _, item := range data.AIConversations {
			conversations[item.ID] = true
		}
		data.AIPromptProgress = slices.DeleteFunc(data.AIPromptProgress, func(item domain.AIPromptProgress) bool {
			return item.ConversationID != "" && !conversations[item.ConversationID]
		})
	}
	if !isWorkspaceAdminRole(role) {
		data.AuditLog = []domain.AuditLogEntry{}
	}
	var window ResourceWindowRead
	data.Trash = slices.DeleteFunc(data.Trash, scope.trashHidden(data, true, func(payload json.RawMessage) json.RawMessage {
		if body == nil {
			return payload
		}
		// Read only the stored header. Keep the original token on the entry for streaming.
		origin := body.rawOrigins[string(payload)]
		if origin == nil {
			return nil
		}
		window.owner = body.owner
		header, _ := window.trashHeader(ctx, origin.node)
		return header
	}))
	if err := ctx.Err(); err != nil {
		return domain.Bootstrap{}, false, err
	}
	stripTrashLinks(&data)
	if role == "guest" {
		visibleUsers := map[string]bool{userID: true}
		for _, membership := range data.TeamMembers {
			if allowed[membership.TeamID] {
				visibleUsers[membership.UserID] = true
			}
		}
		data.Members = slices.DeleteFunc(data.Members, func(member domain.WorkspaceMember) bool { return !visibleUsers[member.User.ID] })
		data.Users = slices.DeleteFunc(data.Users, func(member domain.User) bool { return !visibleUsers[member.ID] })
	}
	data.TeamMembers = slices.DeleteFunc(data.TeamMembers, func(member domain.TeamMember) bool { return !allowed[member.TeamID] })
	refreshResourceCounts(&data)
	return data, true, nil
}

const workspaceMembersSQL = workspaceMemberJoin + ` WHERE m.workspace_id=?`

const workspaceMemberJoin = `SELECT u.id,u.email,u.name,u.display_name,u.avatar_url,u.email_verified_at,u.active,u.deleted_at,m.role,m.status,m.joined_at,m.last_seen_at,
		COALESCE((SELECT i.subject FROM auth_identities i WHERE i.user_id=u.id AND (i.provider IN ('oidc','saml') OR (i.provider='scim' AND i.issuer=m.workspace_id)) ORDER BY CASE WHEN i.provider='scim' THEN 0 ELSE 1 END,i.created_at,i.id LIMIT 1),''),
		CASE WHEN ` + scimManagedMemberSQL + ` THEN 1 ELSE 0 END
		FROM workspace_memberships m JOIN auth_users u ON u.id=m.user_id`

func (s *SQLiteStore) WorkspaceMember(ctx context.Context, workspaceID, userID string) (domain.WorkspaceMember, error) {
	member, err := scanWorkspaceMember(s.db.QueryRowContext(ctx, workspaceMembersSQL+` AND m.user_id=?`, workspaceID, userID))
	if err == nil {
		err = s.decorateAppUser(ctx, &member.User)
	}
	return member, err
}

func scanWorkspaceMember(row interface{ Scan(...any) error }) (domain.WorkspaceMember, error) {
	var member domain.WorkspaceMember
	user := &member.User
	var nullableEmail, verified, deleted, lastSeen sql.NullString
	var active, managed int
	var joinedRaw string
	if err := row.Scan(&user.ID, &nullableEmail, &user.Name, &user.DisplayName, &user.AvatarURL, &verified, &active, &deleted, &member.Role, &member.Status, &joinedRaw, &lastSeen, &user.UserID, &managed); err != nil {
		return domain.WorkspaceMember{}, err
	}
	user.Email = nullableEmail.String
	user.Active, user.EmailVerified, user.Deleted = active == 1, verified.Valid, deleted.Valid
	member.JoinedAt, _ = time.Parse(time.RFC3339Nano, joinedRaw)
	if lastSeen.Valid {
		value, _ := time.Parse(time.RFC3339Nano, lastSeen.String)
		member.LastSeenAt = &value
	}
	if managed == 1 {
		member.ManagedBy = domain.MemberManagedBySCIM
	}
	return member, nil
}

func (s *SQLiteStore) ListMembers(ctx context.Context, workspaceID string) ([]domain.WorkspaceMember, error) {
	return s.SelectedMembers(ctx, workspaceID, MemberDirectorySelection{})
}

func (s *SQLiteStore) SelectedMembers(ctx context.Context, workspaceID string, selection MemberDirectorySelection) ([]domain.WorkspaceMember, error) {
	query, args := selection.membershipQuery(workspaceMembersSQL, workspaceID)
	rows, err := s.db.QueryContext(ctx, query+` ORDER BY lower(u.display_name),u.id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []domain.WorkspaceMember{}
	for rows.Next() {
		member, err := scanWorkspaceMember(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, member)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	for i := range result {
		if err := s.decorateAppUser(ctx, &result[i].User); err != nil {
			return nil, err
		}
	}
	return result, nil
}

// actorTeamIDs lists the teams a user belongs to from the membership records
// (one indexed read), for a mutation's authorization callback. The lookup is
// best effort: an unreadable row is skipped and an ordinary read failure gives
// no teams, so team-based access fails closed. A database outage or deadline
// is returned so the caller answers 503 instead of denying.
func (s *SQLiteStore) actorTeamIDs(ctx context.Context, workspaceID, userID string) ([]string, error) {
	unavailable := func(err error) error {
		if err := PreWriteDatabaseError(err); errors.Is(err, ErrDatabaseUnavailable) {
			return err
		}
		return nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT team_id FROM team_memberships WHERE workspace_id=? AND user_id=?`, workspaceID, userID)
	if err != nil {
		return nil, unavailable(err)
	}
	defer rows.Close()
	teams := []string{}
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			teams = append(teams, id)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, unavailable(err)
	}
	return teams, nil
}

func (s *SQLiteStore) ListTeamMembers(ctx context.Context, workspaceID string) ([]domain.TeamMember, error) {
	return s.listTeamMembers(ctx, workspaceID)
}

// ListTeamMembersForUser reads only the given user's stored team memberships.
func (s *SQLiteStore) ListTeamMembersForUser(ctx context.Context, workspaceID, userID string) ([]domain.TeamMember, error) {
	if userID == "" {
		return nil, nil
	}
	return s.listTeamMembers(ctx, workspaceID, userID)
}

func (s *SQLiteStore) listTeamMembers(ctx context.Context, workspaceID string, actorIDs ...string) ([]domain.TeamMember, error) {
	selection, args := taskMemberSelection(workspaceID, actorIDs)
	where := `m.workspace_id=?` + selection
	rows, err := s.db.QueryContext(ctx, `SELECT m.team_id,m.user_id,m.role,m.joined_at,
		CASE WHEN EXISTS (SELECT 1 FROM scim_team_memberships sm WHERE sm.workspace_id=m.workspace_id AND sm.team_id=m.team_id AND sm.user_id=m.user_id AND sm.managed=1) THEN 1 ELSE 0 END,
		m.origin
		FROM team_memberships m WHERE `+where+` ORDER BY `+teamMemberOrder(s.dialect, "m"), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []domain.TeamMember{}
	for rows.Next() {
		var item domain.TeamMember
		var joined string
		var managed int
		if err := rows.Scan(&item.TeamID, &item.UserID, &item.Role, &joined, &managed, &item.Origin); err != nil {
			return nil, err
		}
		item.JoinedAt, _ = time.Parse(time.RFC3339Nano, joined)
		item.Managed = managed == 1
		item.Origin = domain.TeamMemberOriginOrDefault(item.Origin)
		if item.Managed {
			item.ManagedSource = "scim"
			item.Origin = domain.TeamMemberOriginSCIM
		}
		result = append(result, item)
	}
	return result, rows.Err()
}

// TeamMemberRoles reads the roster of one team for membership edit receipts.
func (s *SQLiteStore) TeamMemberRoles(ctx context.Context, workspaceID, teamID string) (map[string]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT user_id,role FROM team_memberships WHERE workspace_id=? AND team_id=?`, workspaceID, teamID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	roles := map[string]string{}
	for rows.Next() {
		var userID, role string
		if err := rows.Scan(&userID, &role); err != nil {
			return nil, err
		}
		roles[userID] = role
	}
	return roles, rows.Err()
}

// LeavingLastActiveTeam reports whether leaving teamID would leave the user in
// no active (neither retired nor deleted) team of the workspace.
func (s *SQLiteStore) LeavingLastActiveTeam(ctx context.Context, workspaceID, teamID, userID string) (bool, error) {
	data, _, ok := s.workspaceByID(workspaceID)
	if !ok {
		return false, ErrAuthForbidden
	}
	active := map[string]bool{}
	for _, team := range data.Teams {
		if team.RetiredAt == nil && team.ArchivedAt == nil {
			active[team.ID] = true
		}
	}
	if !active[teamID] {
		return false, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT team_id FROM team_memberships WHERE workspace_id=? AND user_id=?`, workspaceID, userID)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return false, err
		}
		if id != teamID && active[id] {
			return false, nil
		}
	}
	return true, rows.Err()
}

// TeamMembership performs an indexed point read for permission checks on a
// single member. The boolean is false when the user is not in the team.
func (s *SQLiteStore) TeamMembership(ctx context.Context, workspaceID, teamID, userID string) (domain.TeamMember, bool, error) {
	var item domain.TeamMember
	var joined string
	var managed int
	err := s.db.QueryRowContext(ctx, `SELECT m.team_id,m.user_id,m.role,m.joined_at,
		CASE WHEN EXISTS (SELECT 1 FROM scim_team_memberships sm WHERE sm.workspace_id=m.workspace_id AND sm.team_id=m.team_id AND sm.user_id=m.user_id AND sm.managed=1) THEN 1 ELSE 0 END,
		m.origin
		FROM team_memberships m WHERE m.workspace_id=? AND m.team_id=? AND m.user_id=?`, workspaceID, teamID, userID).Scan(&item.TeamID, &item.UserID, &item.Role, &joined, &managed, &item.Origin)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.TeamMember{}, false, nil
	}
	if err != nil {
		return domain.TeamMember{}, false, err
	}
	item.JoinedAt, _ = time.Parse(time.RFC3339Nano, joined)
	item.Managed = managed == 1
	item.Origin = domain.TeamMemberOriginOrDefault(item.Origin)
	if item.Managed {
		item.ManagedSource = "scim"
		item.Origin = domain.TeamMemberOriginSCIM
	}
	return item, true, nil
}

func (s *SQLiteStore) Invite(ctx context.Context, workspaceID, inviterID, email, role string, teamIDs []string) (domain.Invitation, error) {
	return s.issueInvitation(ctx, workspaceID, inviterID, email, role, teamIDs, "")
}

func (s *SQLiteStore) issueInvitation(ctx context.Context, workspaceID, inviterID, email, role string, teamIDs []string, replaceID string) (domain.Invitation, error) {
	email = normalizeEmail(email)
	if !validWorkspaceRole(role) || !strings.Contains(email, "@") || role == "guest" && len(teamIDs) == 0 {
		return domain.Invitation{}, fmt.Errorf("invalid invitation")
	}
	if err := checkTextFields(textField{"email", email, domain.EmailMaxLength}); err != nil {
		return domain.Invitation{}, err
	}
	data, _, ok := s.workspaceByID(workspaceID)
	if !ok || slices.ContainsFunc(teamIDs, func(teamID string) bool {
		return !slices.ContainsFunc(data.Teams, func(team domain.Team) bool { return team.ID == teamID })
	}) {
		return domain.Invitation{}, fmt.Errorf("invalid team")
	}
	token, err := randomToken()
	if err != nil {
		return domain.Invitation{}, err
	}
	now := time.Now().UTC()
	item := domain.Invitation{ID: idgen.New("invite_"), WorkspaceID: workspaceID, Email: email, Role: role, TeamIDs: teamIDs, Status: "pending", InviterID: inviterID, ExpiresAt: now.Add(7 * 24 * time.Hour), CreatedAt: now, Token: token}
	return item, s.insertInvitation(ctx, item, replaceID)
}

func (s *SQLiteStore) insertInvitation(ctx context.Context, item domain.Invitation, replaceID string) error {
	return s.membershipWrite(ctx, func(ctx context.Context, tx *sqlTx) error {
		if tx.dialect == "sqlite" {
			if err := tx.lockSQLiteOAuthWriter(ctx); err != nil {
				return err
			}
		}
		if isWorkspaceAdminRole(item.Role) {
			var active int
			err := tx.QueryRowContext(ctx, "SELECT active FROM auth_users WHERE id=? AND deleted_at IS NULL"+s.documentBodyReadLock(), item.InviterID).Scan(&active)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if active != 1 {
				return ErrAuthForbidden
			}
			var role string
			err = tx.QueryRowContext(ctx, "SELECT role FROM workspace_memberships WHERE workspace_id=? AND user_id=? AND status='active'"+s.documentBodyReadLock(), item.WorkspaceID, item.InviterID).Scan(&role)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if !isWorkspaceAdminRole(role) {
				return ErrAuthForbidden
			}
		}
		if replaceID != "" {
			result, err := tx.ExecContext(ctx, "UPDATE workspace_invitations SET status='revoked' WHERE id=? AND workspace_id=? AND status='pending'", replaceID, item.WorkspaceID)
			if err != nil {
				return err
			}
			if n, err := result.RowsAffected(); err != nil {
				return err
			} else if n != 1 {
				return ErrInvitationChanged
			}
		}
		return insertInvitationTx(ctx, tx, item)
	})
}

func insertInvitationTx(ctx context.Context, tx *sqlTx, item domain.Invitation) error {
	teamRaw, _ := json.Marshal(item.TeamIDs)
	_, err := tx.ExecContext(ctx, "INSERT INTO workspace_invitations(id,workspace_id,email,role,team_ids,token_hash,inviter_id,status,expires_at,created_at) VALUES(?,?,?,?,?,?,?,?,?,?)", item.ID, item.WorkspaceID, item.Email, item.Role, teamRaw, tokenHash(item.Token), item.InviterID, item.Status, formatStoredTime(item.ExpiresAt), formatStoredTime(item.CreatedAt))
	return err
}

func (s *SQLiteStore) AcceptInvitation(ctx context.Context, token, userID string) (domain.WorkspaceMembership, error) {
	accepted, err := s.AcceptInvitationWithChanges(ctx, token, userID)
	return accepted.Membership, err
}

// Suspended members return at the invited role. Active members keep their
// role unless they are guests accepting a higher role.
func invitationRole(current, status, invited string, managed bool) string {
	if managed {
		return current
	}
	if status == "active" {
		if current == "guest" && validWorkspaceRole(invited) {
			return invited
		}
		return current
	}
	if status == "suspended" && validWorkspaceRole(invited) {
		return invited
	}
	return current
}

// AcceptInvitationWithChanges accepts an invitation and reports the team
// memberships it added (origin invitation) for the audit log.
func (s *SQLiteStore) AcceptInvitationWithChanges(ctx context.Context, token, userID string) (InvitationAcceptance, error) {
	var id, workspaceID, email, invited, teamRaw, expiresRaw, status, inviterID, createdRaw string
	err := s.db.QueryRowContext(ctx, `SELECT id,workspace_id,email,role,team_ids,expires_at,status,inviter_id,created_at FROM workspace_invitations WHERE token_hash=?`, tokenHash(token)).Scan(&id, &workspaceID, &email, &invited, &teamRaw, &expiresRaw, &status, &inviterID, &createdRaw)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return InvitationAcceptance{}, PreWriteDatabaseError(err)
	}
	if err != nil || status != "pending" {
		return InvitationAcceptance{}, ErrAuthExpired
	}
	expires, _ := time.Parse(time.RFC3339Nano, expiresRaw)
	if time.Now().After(expires) {
		return InvitationAcceptance{}, ErrAuthExpired
	}
	user, err := s.authUserByID(ctx, userID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return InvitationAcceptance{}, PreWriteDatabaseError(err)
	}
	if err != nil || !strings.EqualFold(user.Email, email) {
		return InvitationAcceptance{}, ErrAuthForbidden
	}
	// Plan the team locks before opening the SQL transaction.
	// Mutations take the store lock before acquiring a database connection, so
	// doing this in the reverse order can deadlock with background schedulers.
	// The workspace (or the teams the invitation names) may have been created
	// on another server moments ago, so read it from the database.
	metadata, _, ok, err := s.currentWorkspaceByID(ctx, workspaceID)
	if err != nil {
		return InvitationAcceptance{}, PreWriteDatabaseError(err)
	}
	if !ok {
		return InvitationAcceptance{}, ErrAuthForbidden
	}
	now := time.Now().UTC()
	var teamIDs []string
	_ = json.Unmarshal([]byte(teamRaw), &teamIDs)
	planned := map[string]bool{}
	for _, teamID := range teamIDs {
		for _, id := range teamChain(metadata.TeamSettings, teamID) {
			planned[id] = true
		}
	}
	changes := []domain.TeamMemberChange{}
	var role, workspaceKey string
	err = s.membershipWrite(ctx, func(ctx context.Context, tx *sqlTx) error {
		changes = changes[:0]
		if err := tx.lockSQLiteOAuthWriter(ctx); err != nil {
			return err
		}
		users := []string{userID}
		if (len(teamIDs) > 0 || isWorkspaceAdminRole(invited)) && inviterID != userID {
			users = append(users, inviterID)
		}
		if tx.dialect != "sqlite" {
			if err := lockMembershipRows(ctx, tx, workspaceID, false, users...); err != nil {
				return err
			}
		}
		// The address and account status may have changed since preview.
		var address sql.NullString
		accountErr := tx.QueryRowContext(ctx, "SELECT email FROM auth_users WHERE id=? AND active=1 AND deleted_at IS NULL", userID).Scan(&address)
		if accountErr != nil && !errors.Is(accountErr, sql.ErrNoRows) {
			return accountErr
		}
		if !address.Valid || !strings.EqualFold(address.String, email) {
			return ErrAuthExpired
		}
		if err := s.refuseErasedMember(ctx, tx, workspaceID, userID); err != nil {
			return err
		}
		var current, state string
		var managed int
		err := tx.QueryRowContext(ctx, `SELECT m.role,m.status,CASE WHEN `+scimManagedMemberSQL+` THEN 1 ELSE 0 END FROM workspace_memberships m WHERE m.workspace_id=? AND m.user_id=?`+s.lockClause(), workspaceID, userID).Scan(&current, &state, &managed)
		joining := errors.Is(err, sql.ErrNoRows)
		if err != nil && !joining {
			return err
		}
		// Keep the last departure date even after a later rejoin. An older
		// invitation cannot grant teams on a subsequent membership either.
		var last sql.NullString
		if err := tx.QueryRowContext(ctx, "SELECT MAX(left_at) FROM workspace_departures WHERE workspace_id=? AND user_id=?", workspaceID, userID).Scan(&last); err != nil {
			return err
		}
		older := func(date string) bool {
			created, e1 := time.Parse(time.RFC3339Nano, createdRaw)
			at, e2 := time.Parse(time.RFC3339Nano, date)
			return e1 == nil && e2 == nil && created.Before(at)
		}
		if older(last.String) {
			return ErrAuthExpired
		}
		if state == "suspended" {
			if err := tx.QueryRowContext(ctx, "SELECT MAX(created_at) FROM domain_events WHERE workspace_id=? AND aggregate_id=? AND event_type='workspace_member.suspended'", workspaceID, eventAggregateKey(userID)).Scan(&last); err != nil {
				return err
			}
			if older(last.String) {
				return ErrAuthExpired
			}
		}
		var senderRole string
		if len(teamIDs) > 0 || isWorkspaceAdminRole(invited) {
			err := tx.QueryRowContext(ctx, "SELECT m.role FROM workspace_memberships m JOIN auth_users u ON u.id=m.user_id WHERE m.workspace_id=? AND m.user_id=? AND m.status='active' AND u.active=1 AND u.deleted_at IS NULL", workspaceID, inviterID).Scan(&senderRole)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		fallback := isWorkspaceAdminRole(invited) && !isWorkspaceAdminRole(senderRole)
		role = invited
		if fallback {
			role = "member"
		}
		if fallback && state == "active" {
			role = current
		}
		var policy domain.Bootstrap
		var asking issueQueryMembership
		checkTeams := len(teamIDs) > 0 && senderRole != "" && !fallback
		restore := !joining && domain.InheritsParentTeams(role) && (current == "guest" || state == "suspended")
		if checkTeams || restore {
			actor := inviterID
			if !checkTeams {
				actor = ""
			}
			policy, asking, err = s.invitationTeamPolicy(ctx, tx, domain.Workspace{ID: workspaceID}, actor, userID, senderRole, planned, restore)
			if err != nil {
				return err
			}
		}
		// Lock team memberships before the workspace and its settings.
		// With no planned teams the workspace row is still to be locked.
		workspaceKey = policy.Workspace.URLKey
		if workspaceKey == "" {
			if err := tx.QueryRowContext(ctx, "SELECT workspace_key FROM workspace_states WHERE workspace_id=?"+s.documentBodyReadLock(), workspaceID).Scan(&workspaceKey); err != nil {
				return err
			}
		}
		var enabled sql.NullBool
		err = tx.QueryRowContext(ctx, "SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='workspaceSettings' AND record_key='scimEnabled'"+s.documentBodyReadLock(), workspaceKey).Scan(&enabled)
		if errors.Is(err, sql.ErrNoRows) {
			err = tx.QueryRowContext(ctx, "SELECT "+s.jsonText("data", "workspaceSettings.scimEnabled")+" FROM workspace_states WHERE workspace_id=?", workspaceID).Scan(&enabled)
		}
		if err != nil {
			return err
		}
		if !joining {
			directoryManaged := enabled.Bool && managed != 0
			if directoryManaged && state == "suspended" {
				return ErrAuthExpired
			}
			role = invitationRole(current, state, role, directoryManaged)
			restore = restore && domain.InheritsParentTeams(role)
		}
		if joining && enabled.Bool {
			var direct string
			err := tx.QueryRowContext(ctx, "SELECT m.role FROM scim_user_roles m WHERE m.workspace_id=? AND m.user_id=? AND "+scimManagedMemberSQL, workspaceID, userID).Scan(&direct)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if err == nil {
				role, err = scimEffectiveRole(ctx, tx, workspaceID, userID, direct)
				if err != nil {
					return err
				}
			}
		}
		var allowed []string
		if checkTeams {
			allowed = invitationTeams(policy, asking, inviterID, userID, role, teamIDs)
		}
		// Only directory invitations can be issued to guests without
		// naming a team. Their groups supply team memberships separately.
		if invited == "guest" && len(teamIDs) > 0 && len(allowed) == 0 {
			return invalidValue("No team is available for this guest invitation. Ask a workspace admin to check team access.")
		}
		// Claim the invitation before membership writes advance the access epoch.
		result, err := tx.ExecContext(ctx, `UPDATE workspace_invitations SET status='accepted',accepted_at=? WHERE id=? AND status='pending'`, formatStoredTime(time.Now()), id)
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil {
			return err
		} else if n != 1 {
			return ErrAuthExpired
		}
		if joining {
			inserted, err := tx.ExecContext(ctx, `INSERT INTO workspace_memberships(workspace_id,user_id,role,status,joined_at,last_seen_at) VALUES(?,?,?,?,?,?) ON CONFLICT(workspace_id,user_id) DO NOTHING`, workspaceID, userID, role, "active", formatStoredTime(now), formatStoredTime(now))
			if err != nil {
				return err
			}
			if n, err := inserted.RowsAffected(); err != nil {
				return err
			} else if n == 0 {
				return ErrConcurrentWrite
			}
		} else {
			// This path only activates or promotes. A demotion would also
			// require the workspace and viewer checks in prepareMemberRoleTx.
			if state != "active" || role != current {
				if _, err := tx.ExecContext(ctx, `UPDATE workspace_memberships SET role=?,status='active' WHERE workspace_id=? AND user_id=?`, role, workspaceID, userID); err != nil {
					return err
				}
			}
		}
		confirmed := newConfirmedParents(ctx)
		for _, teamID := range allowed {
			teamRole := "member"
			if role == "owner" && invited == "owner" {
				teamRole = "owner"
			}
			inserted, err := tx.ExecContext(ctx, `INSERT INTO team_memberships(workspace_id,team_id,user_id,role,joined_at,origin) VALUES(?,?,?,?,?,?) ON CONFLICT DO NOTHING`, workspaceID, teamID, userID, teamRole, formatStoredTime(now), domain.TeamMemberOriginInvitation)
			if err != nil {
				return err
			}
			if count, err := inserted.RowsAffected(); err != nil {
				return err
			} else if count > 0 {
				change := domain.TeamMemberChange{TeamID: teamID, UserID: userID, Action: domain.TeamMemberAdded, RoleAfter: teamRole, Origin: domain.TeamMemberOriginInvitation}
				if index := slices.IndexFunc(policy.Teams, func(team domain.Team) bool { return team.ID == teamID }); index >= 0 {
					change.TeamKey = policy.Teams[index].Key
				}
				changes = append(changes, change)
			}
			inherited, err := addTeamAncestorMemberships(ctx, tx, policy, teamChain(policy.TeamSettings, teamID), userID, role, domain.TeamMemberOriginInvitation, false, confirmed)
			if err != nil {
				return err
			}
			changes = append(changes, inherited...)
		}
		if restore {
			added, err := addExistingTeamParents(ctx, tx, policy, userID, role, confirmed)
			if err != nil {
				return err
			}
			changes = append(changes, added...)
		}
		var deadline string
		if err := tx.QueryRowContext(ctx, `SELECT expires_at FROM workspace_invitations WHERE id=?`, id).Scan(&deadline); err != nil {
			return err
		}
		expires, err := time.Parse(time.RFC3339Nano, deadline)
		if err != nil || !time.Now().Before(expires) {
			return ErrAuthExpired
		}
		return nil
	})
	if err != nil {
		return InvitationAcceptance{}, err
	}
	if isWorkspaceAdminRole(role) {
		s.releaseSCIMAdministrators(ctx, workspaceID, userID)
	}
	// After the commit: the directory write takes the workspace lock.
	if metadata.Workspace.URLKey != workspaceKey {
		metadata.Workspace.URLKey = workspaceKey
		s.syncMemberDirectoryByID(context.WithoutCancel(ctx), workspaceID, userID)
	} else {
		s.syncMemberDirectoryLogged(context.WithoutCancel(ctx), workspaceKey, userID)
	}
	return InvitationAcceptance{Membership: domain.WorkspaceMembership{Workspace: metadata.Workspace, Role: titleRole(role), JoinedAt: now, IssueCount: len(metadata.Issues)}, InvitationID: id, InviterID: inviterID, Changes: changes}, nil
}

func (s *SQLiteStore) ListInvitations(ctx context.Context, workspaceID string) ([]domain.Invitation, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id,email,role,team_ids,inviter_id,status,expires_at,created_at,accepted_at FROM workspace_invitations WHERE workspace_id=? ORDER BY created_at DESC`, workspaceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []domain.Invitation{}
	for rows.Next() {
		var item domain.Invitation
		var teamRaw, expiresRaw, createdRaw string
		var accepted sql.NullString
		item.WorkspaceID = workspaceID
		if err := rows.Scan(&item.ID, &item.Email, &item.Role, &teamRaw, &item.InviterID, &item.Status, &expiresRaw, &createdRaw, &accepted); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(teamRaw), &item.TeamIDs)
		item.ExpiresAt, _ = time.Parse(time.RFC3339Nano, expiresRaw)
		item.CreatedAt, _ = time.Parse(time.RFC3339Nano, createdRaw)
		if accepted.Valid {
			value, _ := time.Parse(time.RFC3339Nano, accepted.String)
			item.AcceptedAt = &value
		}
		result = append(result, item)
	}
	return result, rows.Err()
}

func (s *SQLiteStore) UpdateMemberRole(ctx context.Context, workspaceID, userID, role string) error {
	_, err := s.UpdateMemberRoleWithChange(ctx, workspaceID, userID, role)
	return err
}

// UpdateMemberRoleWithChange reports whether the writer committed a role update.
func (s *SQLiteStore) UpdateMemberRoleWithChange(ctx context.Context, workspaceID, userID, role string) (bool, error) {
	if !validWorkspaceRole(role) {
		return false, fmt.Errorf("invalid role")
	}
	var current string
	err := s.db.QueryRowContext(ctx, `SELECT role FROM workspace_memberships WHERE workspace_id=? AND user_id=?`, workspaceID, userID).Scan(&current)
	if errors.Is(err, sql.ErrNoRows) {
		return false, ErrAuthForbidden
	}
	if err != nil {
		return false, PreWriteDatabaseError(err)
	}
	if strings.EqualFold(current, role) {
		return false, nil
	}
	if !isWorkspaceAdminRole(role) {
		if err := s.ensureAdminRemains(ctx, workspaceID, userID); err != nil {
			return false, err
		}
	}
	err = s.writeMemberRole(ctx, workspaceID, userID, role, false)
	return err == nil, err
}

// UpdateProviderRole applies a sign-in role only to an active member.
func (s *SQLiteStore) UpdateProviderRole(ctx context.Context, workspaceID, userID, role string) (bool, error) {
	if !validWorkspaceRole(role) {
		return false, ErrAuthForbidden
	}
	current, err := s.mutationWorkspaceRole(ctx, workspaceID, userID)
	if err != nil || strings.EqualFold(current, role) {
		return false, err
	}
	err = s.writeMemberRole(ctx, workspaceID, userID, role, true)
	return err == nil, err
}

// Directory groups can also change a role. Serialize demotions with the
// successor decision and publish the new viewer only after both writes commit.
func (s *SQLiteStore) writeMemberRole(ctx context.Context, workspaceID, userID, role string, activeOnly bool) error {
	planned := map[string]bool{}
	var replaced string
	if err := s.membershipWrite(ctx, func(ctx context.Context, tx *sqlTx) error {
		var err error
		replaced, err = s.prepareMemberRoleTx(ctx, tx, workspaceID, userID, role, planned)
		if err != nil {
			return err
		}
		query := `UPDATE workspace_memberships SET role=? WHERE workspace_id=? AND user_id=?`
		if activeOnly {
			query += " AND status='active'"
		}
		result, err := tx.ExecContext(ctx, query, role, workspaceID, userID)
		if err != nil {
			return err
		}
		if count, _ := result.RowsAffected(); count == 0 {
			return ErrAuthForbidden
		}
		return nil
	}); err != nil {
		return err
	}
	s.reloadReplacedViewer(ctx, replaced)
	if isWorkspaceAdminRole(role) {
		s.releaseSCIMAdministrators(ctx, workspaceID, userID)
	}
	// A member who becomes a guest may lose teams' issues.
	s.accountAccessChanged(userID)
	return nil
}

// Restart at the account lock after the membership commits.
func (s *SQLiteStore) releaseSCIMAdministrators(ctx context.Context, ws, user string) {
	ctx = context.WithoutCancel(ctx)
	var changes SCIMGroupChanges
	var replaced string
	err := s.membershipWrite(ctx, func(ctx context.Context, tx *sqlTx) error {
		v, admins, err := s.lockSCIMUserRoles(ctx, tx, ws, user)
		if err != nil || len(admins) == 0 {
			return err
		}
		// Check the stored setting under the workspace lock. A peer may
		// have turned provisioning off since this server loaded the workspace.
		scope := MetadataRecordScope{Read: []RecordKey{{Kind: "workspaceSettings", ID: "scimEnabled"}}}
		budget := newMetadataHydrationBudget()
		rows, err := s.loadScopedMetadataRecordRows(context.WithValue(ctx, scopedMetadataWriteKey{}, true), v.workspace, tx, map[string]string{"workspaceSettings": "map"}, scope, &budget, nil)
		if err != nil {
			return err
		}
		var enabled bool
		if len(rows) > 0 {
			err = json.Unmarshal(rows[0].Data, &enabled)
		} else {
			// Legacy workspaces can still have inline settings.
			var inline sql.NullBool
			err = tx.QueryRowContext(ctx, "SELECT "+s.jsonText("data", "workspaceSettings.scimEnabled")+" FROM workspace_states WHERE workspace_key=?", v.workspace).Scan(&inline)
			enabled = inline.Bool
		}
		if err != nil || !enabled {
			return err
		}
		var live int
		if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM scim_tokens WHERE workspace_id=? AND revoked_at IS NULL", ws).Scan(&live); err != nil || live == 0 {
			return err
		}
		replaced, err = s.applySCIMRoles(ctx, tx, v, admins, &changes)
		return err
	})
	if err != nil {
		slog.WarnContext(ctx, "directory administrator update deferred", "workspace", ws, "error", err)
		return
	}
	s.reloadReplacedViewer(ctx, replaced)
	for id := range changes.RolesAfter {
		s.accountAccessChanged(id)
	}
}

func (s *SQLiteStore) SuspendMember(ctx context.Context, workspaceID, userID string) error {
	if err := s.ensureAdminRemains(ctx, workspaceID, userID); err != nil {
		return err
	}
	return s.changeMemberStatus(ctx, workspaceID, userID, "suspended")
}

func (s *SQLiteStore) ResumeMember(ctx context.Context, workspaceID, userID string) error {
	return s.changeMemberStatus(ctx, workspaceID, userID, "active")
}

func revokeMemberInvitations(ctx context.Context, tx *sqlTx, workspaceID, userID string) error {
	ids, err := queryStrings(ctx, tx, `SELECT id FROM workspace_invitations WHERE workspace_id=? AND status='pending' AND lower(email)=(SELECT lower(email) FROM auth_users WHERE id=?) ORDER BY `+rowLockOrder(tx.dialect, "id"), workspaceID, userID)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if _, err := tx.ExecContext(ctx, `UPDATE workspace_invitations SET status='revoked' WHERE id=? AND status='pending'`, id); err != nil {
			return err
		}
	}
	return nil
}

func (s *SQLiteStore) changeMemberStatus(ctx context.Context, workspaceID, userID, status string) error {
	planned := map[string]bool{}
	var replaced string
	var event domain.DomainEvent
	if err := s.membershipWrite(ctx, func(ctx context.Context, tx *sqlTx) error {
		var err error
		if status == "suspended" {
			if replaced, err = s.replaceDepartingViewerTx(ctx, tx, workspaceID, userID); err != nil {
				return err
			}
			if err := revokeMemberInvitations(ctx, tx, workspaceID, userID); err != nil {
				return err
			}
		}
		previous := "active"
		if status == "active" {
			if err := s.prepareMemberReturn(ctx, tx, workspaceID, userID, "", planned); err != nil {
				return err
			}
			previous = "suspended"
		}
		result, err := tx.ExecContext(ctx, `UPDATE workspace_memberships SET status=? WHERE workspace_id=? AND user_id=? AND status=?`, status, workspaceID, userID, previous)
		if err != nil {
			return err
		}
		if count, err := result.RowsAffected(); err != nil {
			return err
		} else if count == 0 {
			return ErrMemberStatusChanged
		}
		event, err = recordMemberStatusTx(ctx, tx, workspaceID, userID, status)
		return err
	}); err != nil {
		return err
	}
	if status == "active" {
		s.releaseSCIMAdministrators(ctx, workspaceID, userID)
		s.syncMemberDirectoryByID(ctx, workspaceID, userID)
	} else {
		s.accountAccessChanged(userID)
	}
	s.reloadReplacedViewer(ctx, replaced)
	s.publishMemberStatus(ctx, workspaceID, event)
	return nil
}

func (s *SQLiteStore) RemoveMember(ctx context.Context, workspaceID, userID string) error {
	_, err := s.RemoveMemberWithChanges(ctx, workspaceID, userID)
	return err
}

func (s *SQLiteStore) ensureAdminRemains(ctx context.Context, workspaceID, userID string) error {
	role, status, err := s.WorkspaceRole(ctx, workspaceID, userID)
	if err != nil {
		return PreWriteDatabaseError(err)
	}
	if !isWorkspaceAdminRole(role) || status != "active" {
		return nil
	}
	var count int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM workspace_memberships WHERE workspace_id=? AND role IN ('admin','owner') AND status='active'`, workspaceID).Scan(&count); err != nil {
		return PreWriteDatabaseError(err)
	}
	if count <= 1 {
		return ErrLastAdmin
	}
	return nil
}

func (s *SQLiteStore) InvitationPreview(ctx context.Context, token string) (domain.Invitation, domain.Workspace, error) {
	var item domain.Invitation
	var teamRaw, expiresRaw, createdRaw string
	err := s.db.QueryRowContext(ctx, `SELECT id,workspace_id,email,role,team_ids,inviter_id,status,expires_at,created_at FROM workspace_invitations WHERE token_hash=?`, tokenHash(token)).Scan(&item.ID, &item.WorkspaceID, &item.Email, &item.Role, &teamRaw, &item.InviterID, &item.Status, &expiresRaw, &createdRaw)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return item, domain.Workspace{}, err
	}
	if err != nil || item.Status != "pending" {
		return item, domain.Workspace{}, ErrAuthExpired
	}
	_ = json.Unmarshal([]byte(teamRaw), &item.TeamIDs)
	item.ExpiresAt, _ = time.Parse(time.RFC3339Nano, expiresRaw)
	item.CreatedAt, _ = time.Parse(time.RFC3339Nano, createdRaw)
	if time.Now().After(item.ExpiresAt) {
		return item, domain.Workspace{}, ErrAuthExpired
	}
	data, _, ok := s.workspaceByID(item.WorkspaceID)
	if !ok {
		// Created on another server and not loaded here yet.
		data, _, ok, err = s.currentWorkspaceByID(ctx, item.WorkspaceID)
		if err != nil {
			return item, domain.Workspace{}, err
		}
	}
	if !ok {
		return item, domain.Workspace{}, ErrAuthExpired
	}
	return item, data.Workspace, nil
}

func (s *SQLiteStore) RevokeInvitation(ctx context.Context, workspaceID, invitationID string) error {
	result, err := s.db.ExecContext(ctx, `UPDATE workspace_invitations SET status='revoked' WHERE id=? AND workspace_id=? AND status='pending'`, invitationID, workspaceID)
	if err != nil {
		return err
	}
	if count, err := result.RowsAffected(); err != nil {
		return err
	} else if count == 0 {
		return ErrInvitationChanged
	}
	return nil
}

func (s *SQLiteStore) ResendInvitation(ctx context.Context, workspaceID, invitationID, actorID string) (domain.Invitation, error) {
	pending, err := s.PendingInvitation(ctx, workspaceID, invitationID)
	if err != nil {
		return domain.Invitation{}, err
	}
	return s.ReissueInvitation(ctx, pending, actorID)
}

func (s *SQLiteStore) PendingInvitation(ctx context.Context, workspaceID, invitationID string) (domain.Invitation, error) {
	var email, role, teamRaw string
	err := s.db.QueryRowContext(ctx, "SELECT email,role,team_ids FROM workspace_invitations WHERE id=? AND workspace_id=? AND status='pending'", invitationID, workspaceID).Scan(&email, &role, &teamRaw)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return domain.Invitation{}, PreWriteDatabaseError(err)
	}
	if err != nil {
		return domain.Invitation{}, ErrInvitationChanged
	}
	var teamIDs []string
	_ = json.Unmarshal([]byte(teamRaw), &teamIDs)
	return domain.Invitation{ID: invitationID, WorkspaceID: workspaceID, Email: email, Role: role, TeamIDs: teamIDs}, nil
}

// ReissueInvitation replaces the invitation checked by the caller only if it is still pending.
func (s *SQLiteStore) ReissueInvitation(ctx context.Context, pending domain.Invitation, actorID string) (domain.Invitation, error) {
	return s.issueInvitation(ctx, pending.WorkspaceID, actorID, pending.Email, pending.Role, pending.TeamIDs, pending.ID)
}

// SetTeamMembership adds (origin manual), updates or removes a team
// membership. ChangeTeamMembership is the full form.
func (s *SQLiteStore) SetTeamMembership(ctx context.Context, workspaceID, teamID, userID, role string, member bool) error {
	_, err := s.ChangeTeamMembership(ctx, TeamMembershipChangeRequest{WorkspaceID: workspaceID, TeamID: teamID, UserID: userID, Role: role, Member: member})
	return err
}

func ensureAnotherTeamOwner(ctx context.Context, tx *sqlTx, workspaceID, teamID, userID string) error {
	var owners int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM team_memberships WHERE workspace_id=? AND team_id=? AND role='owner' AND user_id<>?`, workspaceID, teamID, userID).Scan(&owners); err != nil {
		return err
	}
	if owners == 0 {
		return ErrLastTeamOwner
	}
	return nil
}

// cleanupTeamMemberData removes assignments and subscriptions that are no
// longer valid after a member leaves a team. Explicit issue shares remain
// intact so a private issue can still be shared intentionally. Only the
// team's issues assigned to or subscribed by the member are loaded (through
// the assignee column and subscriber index), never the whole workspace.
func (s *SQLiteStore) cleanupTeamMemberData(ctx context.Context, workspaceKey, teamID string, users ...string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	issues, err := s.teamMemberIssueIDs(ctx, workspaceKey, teamID, users)
	if err != nil && (len(users) == 1 || ctx.Err() != nil) {
		return err
	}
	var empty []string
	var failures []error
	for _, userID := range users {
		if canceled := ctx.Err(); canceled != nil {
			return interruptedTeamCleanup(failures, canceled)
		}
		switch {
		case err != nil:
			failures = append(failures, s.cleanupTeamMemberData(ctx, workspaceKey, teamID, userID))
		case len(issues[userID]) == 0:
			empty = append(empty, userID)
		default:
			failures = append(failures, s.cleanupTeamMemberIssues(ctx, workspaceKey, teamID, userID, issues[userID]))
		}
	}
	if len(empty) > 0 {
		if canceled := ctx.Err(); canceled != nil {
			return interruptedTeamCleanup(failures, canceled)
		}
		failures = append(failures, s.recordMetadataEvent(ctx, workspaceKey, "team_member.cleaned_up", teamID, empty))
	}
	return errors.Join(failures...)
}

// Cancellation between people stops the page even if the last write succeeded.
func interruptedTeamCleanup(failures []error, canceled error) error {
	err := errors.Join(failures...)
	if errors.Is(err, canceled) {
		return err
	}
	return errors.Join(err, canceled)
}

func (s *SQLiteStore) cleanupTeamMemberIssues(ctx context.Context, workspaceKey, teamID, userID string, ids []string) error {
	payload := map[string]string{"userId": userID}
	cleanup := func(data *domain.Bootstrap) error {
		for index := range data.Issues {
			if data.Issues[index].Team.ID != teamID {
				continue
			}
			if data.Issues[index].Assignee != nil && data.Issues[index].Assignee.ID == userID {
				data.Issues[index].Assignee = nil
			}
			data.Issues[index].SubscriberIDs = slices.DeleteFunc(data.Issues[index].SubscriberIDs, func(id string) bool { return id == userID })
		}
		return nil
	}
	slices.Sort(ids)
	ids = slices.Compact(ids)
	const chunk = 500
	for start := 0; start < len(ids); start += chunk {
		if err := ctx.Err(); err != nil {
			return err
		}
		scope := WithIssueRecordMutations(ctx, ids[start:min(start+chunk, len(ids))]...)
		if err := s.MutateWorkspace(scope, workspaceKey, "team_member.cleaned_up", teamID, payload, cleanup); err != nil {
			return err
		}
	}
	return nil
}

// Read assignments and subscriptions for one page, narrowing both to the team.
func (s *SQLiteStore) teamMemberIssueIDs(ctx context.Context, workspaceKey, teamID string, users []string) (map[string][]string, error) {
	ids := make(map[string][]string)
	collect := func(query, column string) error {
		clause, args := bindList(column, users)
		rows, err := s.db.QueryContext(ctx, query+clause, append([]any{workspaceKey, teamID}, args...)...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id, user string
			if err := rows.Scan(&id, &user); err != nil {
				return err
			}
			ids[user] = append(ids[user], id)
		}
		return rows.Err()
	}
	if err := collect("SELECT id,assignee_id FROM issue_records WHERE workspace_key=? AND team_id=? AND ", "assignee_id"); err != nil {
		return nil, err
	}
	err := collect("SELECT i.id,s.user_id FROM issue_subscriber_records s JOIN issue_records i ON i.workspace_key=s.workspace_key AND i.id=s.issue_id WHERE s.workspace_key=? AND i.team_id=? AND ", "s.user_id")
	return ids, err
}

func (s *SQLiteStore) DeleteTeamMemberships(ctx context.Context, workspaceID, teamID string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM team_memberships WHERE workspace_id=? AND team_id=?`, workspaceID, teamID)
	return err
}

func (s *SQLiteStore) authUserByEmail(ctx context.Context, email string) (domain.User, string, error) {
	var user domain.User
	var hash string
	var verified sql.NullString
	var active int
	err := s.db.QueryRowContext(ctx, `SELECT id,email,name,display_name,avatar_url,password_hash,email_verified_at,active FROM auth_users WHERE email=?`, normalizeEmail(email)).Scan(&user.ID, &user.Email, &user.Name, &user.DisplayName, &user.AvatarURL, &hash, &verified, &active)
	user.Active, user.EmailVerified = active == 1, verified.Valid
	return user, hash, err
}

func (s *SQLiteStore) authUserByID(ctx context.Context, id string) (domain.User, error) {
	var user domain.User
	var nullableEmail sql.NullString
	var verified, deleted sql.NullString
	var active int
	err := scanPresenceRow(ctx, s.db, telemetry.PresenceUser, `SELECT id,email,name,display_name,avatar_url,email_verified_at,active,deleted_at FROM auth_users WHERE id=?`, []any{id},
		&user.ID, &nullableEmail, &user.Name, &user.DisplayName, &user.AvatarURL, &verified, &active, &deleted)
	user.Email = nullableEmail.String
	user.Active, user.EmailVerified, user.Deleted = active == 1, verified.Valid, deleted.Valid
	if err == nil {
		err = s.decorateAppUser(ctx, &user)
	}
	return user, err
}

func (s *SQLiteStore) createAuthToken(ctx context.Context, userID, kind string, duration time.Duration) (string, error) {
	token, err := randomToken()
	if err != nil {
		return "", err
	}
	now := time.Now().UTC()
	_, err = s.db.ExecContext(ctx, `INSERT INTO auth_tokens(token_hash,user_id,kind,expires_at,created_at) VALUES(?,?,?,?,?)`, tokenHash(token), userID, kind, formatStoredTime(now.Add(duration)), formatStoredTime(now))
	return token, err
}

func (s *SQLiteStore) unusedAuthTokenOwner(ctx context.Context, hash, kind string) (string, error) {
	var userID, expiresRaw string
	var used sql.NullString
	err := s.db.QueryRowContext(ctx, `SELECT user_id,expires_at,used_at FROM auth_tokens WHERE token_hash=? AND kind=?`, hash, kind).Scan(&userID, &expiresRaw, &used)
	if errors.Is(err, sql.ErrNoRows) || err == nil && used.Valid {
		return "", ErrAuthExpired
	}
	if err != nil {
		return "", err
	}
	expires, _ := time.Parse(time.RFC3339Nano, expiresRaw)
	if time.Now().After(expires) {
		return "", ErrAuthExpired
	}
	return userID, nil
}

func (s *SQLiteStore) sessionForUser(ctx context.Context, user domain.User, membershipPending bool) (domain.AuthSession, error) {
	account, err := s.AccountForUser(ctx, user.ID)
	// A workspace provider grants its first membership in the callback.
	if err != nil && !membershipPending {
		return domain.AuthSession{}, err
	}
	return domain.AuthSession{User: user, Memberships: account.Workspaces}, nil
}

func (s *SQLiteStore) workspaceByID(id string) (domain.Bootstrap, string, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for key, data := range s.workspaces {
		if data.Workspace.ID == id {
			return data, key, true
		}
	}
	return domain.Bootstrap{}, "", false
}

func directoryExcludedTeam(team domain.Team) bool {
	if team.RetiredAt != nil {
		return true
	}
	return orgDirectoryLeafID(team.ExternalSource) || orgDirectoryLeafID(team.ID) || orgDirectoryLeafID(team.Key)
}

func orgDirectoryLeafID(id string) bool {
	id = strings.ToLower(strings.TrimSpace(id))
	return strings.HasPrefix(id, "hr:org:node:") || strings.HasPrefix(id, "hr:org:dc:")
}

// OmitDirectoryExcludedTeams drops retired and org leaf teams (hr:org:node / hr:org:dc)
// from a bootstrap payload unless the viewer is a direct member. Their workflow
// states and settings go with them so a full org-tree import cannot inflate
// GET /api/issue-records/bootstrap.
func OmitDirectoryExcludedTeams(data *domain.Bootstrap) {
	if data == nil || len(data.Teams) == 0 {
		return
	}
	memberOf := map[string]bool{}
	for _, member := range data.TeamMembers {
		if member.UserID == data.Viewer.ID && data.Viewer.ID != "" {
			memberOf[member.TeamID] = true
		}
	}
	allowed := make(map[string]bool, len(data.Teams))
	for _, team := range data.Teams {
		if team.ArchivedAt != nil || directoryExcludedTeam(team) && !memberOf[team.ID] {
			continue
		}
		allowed[team.ID] = true
	}
	// Memberships of deleted or hidden teams never leave with the payload.
	data.TeamMembers = slices.DeleteFunc(data.TeamMembers, func(member domain.TeamMember) bool { return !allowed[member.TeamID] })
	if len(allowed) == len(data.Teams) {
		return
	}
	filterBootstrapTeams(data, bootstrapTeamScope{Teams: allowed, Content: allowed}, false)
	data.States = slices.DeleteFunc(data.States, func(state domain.WorkflowState) bool {
		return state.TeamID != "" && !allowed[state.TeamID]
	})
	for teamID := range data.TeamSettings {
		if !allowed[teamID] {
			delete(data.TeamSettings, teamID)
		}
	}
	for teamID := range data.CycleSettings {
		if !allowed[teamID] {
			delete(data.CycleSettings, teamID)
		}
	}
}

// teamVisibleToUser applies the team access and membership settings before a
// bootstrap projection is returned. Public teams are visible to workspace
// members; private and restricted teams require explicit membership. A parent
// team owner inherits owner access to descendants, but ordinary parent members
// do not bypass a restricted child. Retired and org-leaf teams stay out of
// directory bootstrap unless the viewer is a direct member, including admins.
func teamVisibleToUser(data domain.Bootstrap, teamID, userID, workspaceRole string) bool {
	return teamVisible(&data, nil, teamID, userID, workspaceRole)
}

// teamVisibilityIndex holds teamVisibleToUser's lookups for one policy
// projection. Deciding every team of a workspace with the slice scans is
// quadratic in the number of teams; the index makes it linear. Each map keeps
// exactly what the scan finds: the first team row and first membership row
// for an ID, and whether any row with a team ID is private.
type teamVisibilityIndex struct {
	teams   map[string]*domain.Team
	private map[string]bool
	roles   map[teamMemberKey]string
}

type teamMemberKey struct{ team, user string }

// newTeamVisibilityIndex indexes data's teams and memberships. The index points
// into data.Teams, so data must not change while the index is used.
func newTeamVisibilityIndex(data *domain.Bootstrap) *teamVisibilityIndex {
	index := &teamVisibilityIndex{teams: make(map[string]*domain.Team, len(data.Teams)), private: map[string]bool{}, roles: make(map[teamMemberKey]string, len(data.TeamMembers))}
	for i := range data.Teams {
		if _, found := index.teams[data.Teams[i].ID]; !found {
			index.teams[data.Teams[i].ID] = &data.Teams[i]
		}
		if data.Teams[i].Private {
			index.private[data.Teams[i].ID] = true
		}
	}
	for _, membership := range data.TeamMembers {
		key := teamMemberKey{membership.TeamID, membership.UserID}
		if _, found := index.roles[key]; !found {
			index.roles[key] = membership.Role
		}
	}
	return index
}

// visibleTeamSet is the set of data's teams that teamVisibleToUser admits for
// the user, decided with one index for the whole projection.
func visibleTeamSet(data *domain.Bootstrap, userID, workspaceRole string) map[string]bool {
	index := newTeamVisibilityIndex(data)
	allowed := make(map[string]bool, len(data.Teams))
	for _, team := range data.Teams {
		if teamVisible(data, index, team.ID, userID, workspaceRole) {
			allowed[team.ID] = true
		}
	}
	return allowed
}

func (index *teamVisibilityIndex) team(data *domain.Bootstrap, teamID string) *domain.Team {
	if index != nil {
		return index.teams[teamID]
	}
	for i := range data.Teams {
		if data.Teams[i].ID == teamID {
			return &data.Teams[i]
		}
	}
	return nil
}

func (index *teamVisibilityIndex) privateTeam(data *domain.Bootstrap, teamID string) bool {
	if index != nil {
		return index.private[teamID]
	}
	return slices.ContainsFunc(data.Teams, func(team domain.Team) bool { return team.ID == teamID && team.Private })
}

func (index *teamVisibilityIndex) memberRole(data *domain.Bootstrap, teamID, userID string) (string, bool) {
	if index != nil {
		role, found := index.roles[teamMemberKey{teamID, userID}]
		return role, found
	}
	for _, membership := range data.TeamMembers {
		if membership.TeamID == teamID && membership.UserID == userID {
			return membership.Role, true
		}
	}
	return "", false
}

// teamVisible is teamVisibleToUser with an optional index; a nil index scans.
func teamVisible(data *domain.Bootstrap, index *teamVisibilityIndex, teamID, userID, workspaceRole string) bool {
	team := index.team(data, teamID)
	if team == nil || team.ArchivedAt != nil {
		return false
	}
	if workspaceRole == "app" && (data.Viewer.ID != userID || !data.Viewer.App || !data.Viewer.Active || !slices.Contains(data.Viewer.AppTeamIDs, teamID)) {
		return false
	}
	if memberRole, _ := index.memberRole(data, teamID, userID); memberRole != "" {
		return true
	}
	if directoryExcludedTeam(*team) {
		return false
	}
	if isWorkspaceAdminRole(workspaceRole) || workspaceRole == "app" {
		return true
	}
	settings := data.TeamSettings[teamID]
	access := strings.ToLower(strings.TrimSpace(settings.Access))
	if access == "" && index.privateTeam(data, teamID) {
		access = "private"
	}
	if workspaceRole == "guest" {
		return false
	}
	if access == "private" || strings.EqualFold(settings.MembershipRestriction, "members") || strings.EqualFold(settings.MembershipRestriction, "owners") {
		return false
	}
	// A non-private child of a private team is restricted to that boundary's
	// members; a public-looking child must not expose a private team's content.
	seen := map[string]bool{teamID: true}
	for parent := settings.ParentTeamID; parent != "" && !seen[parent]; parent = data.TeamSettings[parent].ParentTeamID {
		seen[parent] = true
		parentSettings := data.TeamSettings[parent]
		private := strings.EqualFold(parentSettings.Access, "private") || strings.EqualFold(parentSettings.Access, "restricted") && parentSettings.ParentTeamID == "" || index.privateTeam(data, parent)
		if private {
			_, member := index.memberRole(data, parent, userID)
			return member
		}
	}
	return access != "restricted"
}

// bootstrapTeamScope splits what a viewer may see of each team.
type bootstrapTeamScope struct {
	// Teams are the team rows, labels and settings the viewer may see.
	Teams map[string]bool
	// Content are the teams whose issues, projects, documents, cycles and
	// views the viewer may read. It equals Teams except for a workspace admin,
	// who sees and manages every team but reads a private team's content only
	// as a member (the reference app: "As an admin you have access to the team's settings").
	Content map[string]bool
	// AdminClosed holds active teams whose content stays private.
	AdminClosed map[string]bool
	// Documents also retain the privacy decision for each archived row.
	archivedDocumentTeams map[string]bool
}

// viewerTeamScope derives the content scope from the visible team rows.
func viewerTeamScope(data domain.Bootstrap, teams map[string]bool, userID, role string) bootstrapTeamScope {
	scope := bootstrapTeamScope{Teams: teams, Content: teams}
	if !isWorkspaceAdminRole(role) {
		return scope
	}
	readable := make(map[string]bool, len(teams))
	for _, id := range visibleContentTeams(data, userID, role, true) {
		readable[id] = true
	}
	scope.Content, scope.AdminClosed = make(map[string]bool, len(readable)), map[string]bool{}
	for _, team := range data.Teams {
		switch {
		case team.ArchivedAt != nil:
			if scope.archivedDocumentTeams == nil {
				scope.archivedDocumentTeams = make(map[string]bool)
			}
			scope.archivedDocumentTeams[team.ID] = !readable[team.ID]
		case !readable[team.ID]:
			scope.AdminClosed[team.ID] = true
		case teams[team.ID]:
			scope.Content[team.ID] = true
		}
	}
	return scope
}

func filterBootstrapTeams(data *domain.Bootstrap, scope bootstrapTeamScope, guest bool) {
	data.ArchivedDocumentTeams = scope.archivedDocumentTeams
	allowed, teamRows := scope.Content, scope.Teams
	hasIssues := len(data.Issues) > 0
	archived := map[string]bool{}
	for _, id := range ArchivedTeamIDs(*data) {
		archived[id] = true
	}
	data.Teams = slices.DeleteFunc(data.Teams, func(team domain.Team) bool { return !teamRows[team.ID] })
	data.Issues = slices.DeleteFunc(data.Issues, func(issue domain.Issue) bool {
		if archived[issue.Team.ID] {
			return true
		}
		if allowed[issue.Team.ID] {
			return false
		}
		return !issuePermissionAllows(*data, issue, allowed, scope.AdminClosed)
	})
	visibleIssueIDs := map[string]bool{}
	for _, issue := range data.Issues {
		visibleIssueIDs[issue.ID] = true
	}
	data.IssueSuggestions = slices.DeleteFunc(data.IssueSuggestions, func(suggestion domain.IssueSuggestion) bool {
		return suggestion.IsSelfTarget() || !visibleIssueIDs[suggestion.IssueID]
	})
	linkScope := NewDocumentLinkScope(data.Teams, data.TeamSettings)
	var hiddenRestricted map[string]bool
	data.Documents = slices.DeleteFunc(data.Documents, func(document domain.Document) bool {
		hidden := !bootstrapDocumentVisible(data, document, scope, linkScope)
		if hidden && document.Restricted {
			if hiddenRestricted == nil {
				hiddenRestricted = make(map[string]bool)
			}
			hiddenRestricted[document.ID] = true
		}
		return hidden
	})
	HideRestrictedDocumentLinks(data, hiddenRestricted)
	data.Cycles = slices.DeleteFunc(data.Cycles, func(cycle domain.Cycle) bool { return !allowed[cycle.TeamID] })
	data.Labels = slices.DeleteFunc(data.Labels, func(label domain.IssueLabel) bool {
		scope := strings.ToLower(strings.TrimSpace(label.Scope))
		return scope != "" && scope != "workspace" && !teamRows[label.Scope]
	})
	visibleLabels := map[string]bool{}
	for _, label := range data.Labels {
		visibleLabels[label.ID] = true
	}
	data.LabelGroups = slices.DeleteFunc(data.LabelGroups, func(group domain.LabelGroup) bool {
		scope := strings.ToLower(strings.TrimSpace(group.Scope))
		return scope != "" && scope != "workspace" && !teamRows[group.Scope]
	})
	visibleLabelGroups := map[string]bool{}
	for _, group := range data.LabelGroups {
		visibleLabelGroups[group.ID] = true
	}
	for index := range data.Labels {
		if data.Labels[index].GroupID != "" && !visibleLabelGroups[data.Labels[index].GroupID] {
			data.Labels[index].GroupID = ""
		}
	}
	for index := range data.Issues {
		data.Issues[index].Labels = slices.DeleteFunc(data.Issues[index].Labels, func(label domain.IssueLabel) bool { return !visibleLabels[label.ID] })
	}
	data.Projects = slices.DeleteFunc(data.Projects, func(project domain.Project) bool {
		if len(project.TeamIDs) == 0 {
			return false
		}
		for _, id := range project.TeamIDs {
			if allowed[id] {
				return false
			}
		}
		return true
	})
	// A project can be shared by public and private teams. Keep the project
	// shell when at least one team is visible, but redact hidden team bindings
	// and all cross-team references from the projected payload.
	visibleProjects := make(map[string]bool, len(data.Projects))
	for _, project := range data.Projects {
		visibleProjects[project.ID] = true
	}
	for index := range data.Projects {
		data.Projects[index].TeamIDs = slices.DeleteFunc(data.Projects[index].TeamIDs, func(teamID string) bool { return !allowed[teamID] })
		data.Projects[index].DependencyIDs = slices.DeleteFunc(data.Projects[index].DependencyIDs, func(projectID string) bool {
			return !visibleProjects[projectID]
		})
	}
	data.IssueSuggestions = slices.DeleteFunc(data.IssueSuggestions, func(suggestion domain.IssueSuggestion) bool {
		if suggestion.SuggestedIssueID != "" && !visibleIssueIDs[suggestion.SuggestedIssueID] {
			return true
		}
		if suggestion.SuggestedProjectID != "" && !visibleProjects[suggestion.SuggestedProjectID] {
			return true
		}
		if suggestion.SuggestedTeamID != "" && !allowed[suggestion.SuggestedTeamID] {
			return true
		}
		return false
	})
	data.ProjectRelations = slices.DeleteFunc(data.ProjectRelations, func(relation domain.ProjectRelation) bool {
		return !visibleProjects[relation.ProjectID] || !visibleProjects[relation.RelatedProjectID]
	})
	visibleIssues := map[string]bool{}
	for _, issue := range data.Issues {
		visibleIssues[issue.ID] = true
	}
	visibleDocuments := map[string]bool{}
	for _, document := range data.Documents {
		visibleDocuments[document.ID] = true
		if document.SlugID != "" {
			visibleDocuments[document.SlugID] = true
		}
	}
	// Comments and activity are keyed by their parent id in the persisted
	// workspace snapshot.  They must follow the same projection as their
	// parent resources; otherwise a member of a public team could enumerate
	// comments belonging to a private issue by reading bootstrap data.
	for id := range data.Comments {
		if !visibleIssues[id] && !visibleDocuments[id] {
			delete(data.Comments, id)
		}
	}
	for id := range data.Activities {
		if !visibleIssues[id] {
			delete(data.Activities, id)
		}
	}
	// Shared issues can remain visible even when their parent issue is not.
	// Redact dangling hierarchy and relation references so the projection does
	// not disclose identifiers from private teams.
	for index := range data.Issues {
		issue := &data.Issues[index]
		if issue.ParentID != nil && !visibleIssues[*issue.ParentID] {
			issue.ParentID = nil
		}
		issue.SubIssueIDs = slices.DeleteFunc(issue.SubIssueIDs, func(id string) bool { return !visibleIssues[id] })
		issue.Relations = slices.DeleteFunc(issue.Relations, func(relation domain.IssueRelation) bool {
			return !visibleIssues[relation.RelatedIssueID]
		})
		if issue.Project != nil {
			if !visibleProjects[issue.Project.ID] {
				issue.Project = nil
			}
		}
	}
	data.Reviews = slices.DeleteFunc(data.Reviews, func(review domain.CodeReview) bool {
		if len(review.IssueIDs) == 0 {
			return false
		}
		return !slices.ContainsFunc(review.IssueIDs, func(id string) bool { return visibleIssues[id] })
	})
	for index := range data.Reviews {
		data.Reviews[index].IssueIDs = slices.DeleteFunc(data.Reviews[index].IssueIDs, func(id string) bool { return !visibleIssues[id] })
		data.Reviews[index].IssueLinkTypes = maps.Clone(data.Reviews[index].IssueLinkTypes)
		maps.DeleteFunc(data.Reviews[index].IssueLinkTypes, func(id, _ string) bool { return !visibleIssues[id] })
		data.Reviews[index].TeamReviewers = slices.DeleteFunc(data.Reviews[index].TeamReviewers, func(id string) bool { return !allowed[id] })
	}
	data.IssueSLAs = slices.DeleteFunc(data.IssueSLAs, func(item domain.IssueSLA) bool { return !visibleIssues[item.IssueID] })
	data.SLAEvents = slices.DeleteFunc(data.SLAEvents, func(item domain.SLAEvent) bool { return !visibleIssues[item.IssueID] })
	// SLA rules are workspace settings: they follow the team rows, like labels.
	data.SLARules = slices.DeleteFunc(data.SLARules, func(item domain.SLARule) bool {
		return len(item.TeamIDs) > 0 && !slices.ContainsFunc(item.TeamIDs, func(id string) bool { return teamRows[id] })
	})
	for index := range data.SLARules {
		data.SLARules[index].TeamIDs = slices.DeleteFunc(data.SLARules[index].TeamIDs, func(id string) bool { return !teamRows[id] })
	}
	// Recompute project issue counts from the visible issue projection so a
	// public project shell cannot reveal the size of a private team's backlog.
	projectCounts := map[string]int{}
	for _, issue := range data.Issues {
		if issue.Project != nil {
			projectCounts[issue.Project.ID]++
		}
	}
	for index := range data.Projects {
		data.Projects[index].IssueCount = projectCounts[data.Projects[index].ID]
	}
	data.ReleasePipelines = slices.DeleteFunc(data.ReleasePipelines, func(pipeline domain.ReleasePipeline) bool {
		return len(pipeline.TeamIDs) > 0 && !slices.ContainsFunc(pipeline.TeamIDs, func(teamID string) bool { return allowed[teamID] })
	})
	visiblePipelines := map[string]bool{}
	for index := range data.ReleasePipelines {
		data.ReleasePipelines[index].TeamIDs = slices.DeleteFunc(data.ReleasePipelines[index].TeamIDs, func(teamID string) bool { return !allowed[teamID] })
		visiblePipelines[data.ReleasePipelines[index].ID] = true
	}
	data.Releases = slices.DeleteFunc(data.Releases, func(release domain.Release) bool {
		return release.PipelineID != "" && !visiblePipelines[release.PipelineID]
	})
	for index := range data.Releases {
		data.Releases[index].ProjectIDs = slices.DeleteFunc(data.Releases[index].ProjectIDs, func(id string) bool { return !visibleProjects[id] })
		data.Releases[index].IssueIDs = slices.DeleteFunc(data.Releases[index].IssueIDs, func(id string) bool { return !visibleIssues[id] })
	}
	FilterTeamScopedCollections(data, func(id string) bool { return teamRows[id] }, func(id string) bool { return allowed[id] })
	if len(data.Documents) > 0 {
		data.Documents = slices.Clone(data.Documents)
		for index := range data.Documents {
			doc := &data.Documents[index]
			if len(doc.TeamIDs) > 0 {
				doc.TeamIDs = slices.DeleteFunc(slices.Clone(doc.TeamIDs), func(id string) bool { return !teamRows[id] })
			}
			if data.Projects != nil && len(doc.ProjectIDs) > 0 {
				doc.ProjectIDs = slices.DeleteFunc(slices.Clone(doc.ProjectIDs), func(id string) bool { return !visibleProjects[id] })
			}
			if hasIssues && doc.IssueID != "" && !visibleIssues[doc.IssueID] {
				doc.IssueID = ""
			}
		}
	}
	if len(data.WorkflowRuns) > 0 {
		data.WorkflowRuns = slices.DeleteFunc(slices.Clone(data.WorkflowRuns), func(item domain.WorkflowRun) bool {
			if item.ResourceID == "" {
				return false
			}
			switch item.ResourceType {
			case "issue":
				return hasIssues && !visibleIssues[item.ResourceID]
			case "project":
				return data.Projects != nil && !visibleProjects[item.ResourceID]
			default:
				return false
			}
		})
	}
	if hasIssues {
		if len(data.TriageAssignments) > 0 {
			data.TriageAssignments = slices.DeleteFunc(slices.Clone(data.TriageAssignments), func(item domain.TriageAssignment) bool {
				return item.IssueID != "" && !visibleIssues[item.IssueID]
			})
		}
		if len(data.EmailIntakeMessages) > 0 {
			data.EmailIntakeMessages = slices.DeleteFunc(slices.Clone(data.EmailIntakeMessages), func(item domain.EmailIntakeMessage) bool {
				return item.IssueID != "" && !visibleIssues[item.IssueID]
			})
		}
		if len(data.AgentActivities) > 0 {
			data.AgentActivities = slices.DeleteFunc(slices.Clone(data.AgentActivities), func(item domain.AgentActivity) bool {
				return item.IssueID != "" && !visibleIssues[item.IssueID]
			})
		}
	}
	for id := range data.ProjectUpdates {
		if !visibleProjects[id] {
			delete(data.ProjectUpdates, id)
		}
	}
	data.CustomerRequests = slices.DeleteFunc(data.CustomerRequests, func(item domain.CustomerRequest) bool {
		if item.IssueID != "" && !visibleIssues[item.IssueID] {
			return true
		}
		if item.ProjectID != "" && !visibleProjects[item.ProjectID] {
			return true
		}
		return data.ViewerRole == "guest"
	})
	// Preserve workspace initiatives but redact links into projects the viewer
	// cannot access. This keeps a cross-team initiative shell useful without
	// disclosing private project identifiers. Track initiatives that are scoped
	// exclusively to hidden resources so their title and update history can be
	// removed as well.
	hiddenInitiatives := map[string]bool{}
	initiativeParents := domain.InitiativeParents(data)
	for _, initiative := range data.Initiatives {
		if initiative.LeadTeamID != "" && !allowed[initiative.LeadTeamID] {
			hiddenInitiatives[initiative.ID] = true
			continue
		}
		hasScopedResource := initiative.LeadTeamID != "" || len(initiative.ContributingTeamIDs) > 0 || len(initiative.ProjectIDs) > 0
		if !hasScopedResource {
			continue
		}
		visible := initiative.LeadTeamID != "" && allowed[initiative.LeadTeamID]
		visible = visible || slices.ContainsFunc(initiative.ContributingTeamIDs, func(id string) bool { return allowed[id] })
		visible = visible || slices.ContainsFunc(initiative.ProjectIDs, func(id string) bool { return visibleProjects[id] })
		if !visible {
			hiddenInitiatives[initiative.ID] = true
		}
	}
	for index := range data.Initiatives {
		data.Initiatives[index].ProjectIDs = slices.DeleteFunc(data.Initiatives[index].ProjectIDs, func(id string) bool { return !visibleProjects[id] })
		data.Initiatives[index].ParentInitiativeIDs = slices.DeleteFunc(initiativeParents[data.Initiatives[index].ID], func(id string) bool {
			return hiddenInitiatives[id] || !slices.ContainsFunc(data.Initiatives, func(item domain.Initiative) bool { return item.ID == id })
		})
		if !allowed[data.Initiatives[index].LeadTeamID] {
			data.Initiatives[index].LeadTeamID = ""
		}
		data.Initiatives[index].ContributingTeamIDs = slices.DeleteFunc(data.Initiatives[index].ContributingTeamIDs, func(id string) bool { return !allowed[id] })
	}
	data.Initiatives = slices.DeleteFunc(data.Initiatives, func(initiative domain.Initiative) bool { return hiddenInitiatives[initiative.ID] })
	visibleInitiatives := map[string]bool{}
	for _, initiative := range data.Initiatives {
		visibleInitiatives[initiative.ID] = true
	}
	for id := range data.InitiativeUpdates {
		if !visibleInitiatives[id] {
			delete(data.InitiativeUpdates, id)
		}
	}
	data.InitiativeRelations = slices.DeleteFunc(data.InitiativeRelations, func(relation domain.InitiativeRelation) bool {
		return !visibleInitiatives[relation.InitiativeID] || !visibleInitiatives[relation.RelatedInitiativeID]
	})
	data.Asks = slices.DeleteFunc(data.Asks, func(item domain.Ask) bool {
		return item.TeamID != "" && !allowed[item.TeamID]
	})
	filterSettingsByVisibility(data, allowed)
	data.SavedViews = slices.DeleteFunc(data.SavedViews, func(view domain.SavedView) bool {
		if view.Scope == "team" && !allowed[view.TeamID] || view.Scope == "personal" && view.OwnerID != data.Viewer.ID {
			return true
		}
		if view.ProjectID != "" && !visibleProjects[view.ProjectID] {
			return true
		}
		return false
	})
	visibleResource := func(kind, id string) bool {
		switch kind {
		case "issue":
			return visibleIssues[id]
		case "project":
			return visibleProjects[id]
		case "initiative":
			return visibleInitiatives[id]
		case "document":
			return visibleDocuments[id]
		case "view":
			return slices.ContainsFunc(data.SavedViews, func(view domain.SavedView) bool { return view.ID == id || view.SlugID == id })
		case "team", "triage":
			return allowed[id]
		case "label":
			return slices.ContainsFunc(data.Labels, func(label domain.IssueLabel) bool { return label.ID == id && label.ArchivedAt == nil })
		case "review":
			return slices.ContainsFunc(data.Reviews, func(review domain.CodeReview) bool { return review.ID == id || review.SlugID == id })
		case "cycle":
			return slices.ContainsFunc(data.Cycles, func(cycle domain.Cycle) bool { return cycle.ID == id })
		case "release":
			return slices.ContainsFunc(data.Releases, func(release domain.Release) bool { return release.ID == id })
		case "release_pipeline":
			return slices.ContainsFunc(data.ReleasePipelines, func(pipeline domain.ReleasePipeline) bool { return pipeline.ID == id })
		case "customer":
			return data.ViewerRole != "guest" && slices.ContainsFunc(data.Customers, func(customer domain.Customer) bool { return customer.ID == id })
		case "dashboard":
			dashboards, _ := data.Settings["dashboards.v1"].([]domain.Dashboard)
			return slices.ContainsFunc(dashboards, func(dashboard domain.Dashboard) bool { return dashboard.ID == id })
		default:
			return false
		}
	}
	data.Favorites = slices.DeleteFunc(data.Favorites, func(item domain.Favorite) bool {
		return item.UserID == data.Viewer.ID && !visibleResource(item.ResourceType, item.ResourceID)
	})
	data.Subscriptions = slices.DeleteFunc(data.Subscriptions, func(item domain.Subscription) bool {
		return item.UserID == data.Viewer.ID && !visibleResource(item.ResourceType, item.ResourceID)
	})
	data.Notifications = slices.DeleteFunc(data.Notifications, func(item domain.Notification) bool { return item.RecipientID != data.Viewer.ID })
	if !guest {
		return
	}
	data.Initiatives = []domain.Initiative{}
	data.InitiativeUpdates = map[string][]domain.InitiativeUpdate{}
	data.Customers = []domain.Customer{}
	for id := range data.Comments {
		if !visibleIssues[id] {
			delete(data.Comments, id)
		}
	}
	for id := range data.Activities {
		if !visibleIssues[id] {
			delete(data.Activities, id)
		}
	}
	data.Notifications = slices.DeleteFunc(data.Notifications, func(item domain.Notification) bool {
		return item.RecipientID != data.Viewer.ID || !visibleIssues[item.IssueID]
	})
}

// filterAgentActivities keeps the activities of the person's own chats, which
// name their chat by ID or by slug. A chat is private to its owner, for a
// workspace admin too.
func filterAgentActivities(data *domain.Bootstrap, userID string) {
	if len(data.AgentActivities) == 0 {
		return
	}
	own := map[string]bool{}
	for _, session := range data.AgentSessions {
		if session.UserID == userID && session.DeletedAt == nil {
			own[session.ID], own[session.SlugID] = true, true
		}
	}
	data.AgentActivities = slices.DeleteFunc(slices.Clone(data.AgentActivities), func(item domain.AgentActivity) bool {
		return item.SessionID == "" || !own[item.SessionID]
	})
}

// filterSettingsByVisibility redacts team-scoped setting collections embedded
// in the bootstrap map. Keeping this projection at the store boundary avoids
// leaking private posts, meetings, or dashboards, or their copies in the
// content feed, through a raw settings blob.
func filterSettingsByVisibility(data *domain.Bootstrap, allowed map[string]bool) {
	if data.Settings == nil {
		return
	}
	if raw, err := json.Marshal(data.Settings["posts.v1"]); err == nil {
		var posts []domain.Post
		if json.Unmarshal(raw, &posts) == nil {
			posts = slices.DeleteFunc(posts, func(item domain.Post) bool {
				return len(item.TeamIDs) > 0 && !slices.ContainsFunc(item.TeamIDs, func(id string) bool { return allowed[id] })
			})
			data.Settings["posts.v1"] = posts
		}
	}
	data.Settings[meetingsSetting] = slices.DeleteFunc(DecodeSetting[domain.Meeting](data.Settings, meetingsSetting), func(item domain.Meeting) bool {
		if slices.ContainsFunc(item.TeamIDs, func(id string) bool { return allowed[id] }) {
			return false
		}
		return len(item.TeamIDs) > 0 || slices.ContainsFunc(item.IssueIDs, func(issueID string) bool {
			return !slices.ContainsFunc(data.Issues, func(issue domain.Issue) bool { return issue.ID == issueID })
		})
	})
	if raw, err := json.Marshal(data.Settings["dashboards.v1"]); err == nil {
		var dashboards []domain.Dashboard
		if json.Unmarshal(raw, &dashboards) == nil {
			dashboards = slices.DeleteFunc(dashboards, func(item domain.Dashboard) bool {
				switch item.Visibility {
				case "private":
					return item.OwnerID != data.Viewer.ID && !isWorkspaceAdminRole(data.ViewerRole)
				case "team":
					return !slices.ContainsFunc(item.TeamIDs, func(id string) bool { return allowed[id] })
				default:
					return data.ViewerRole == "guest"
				}
			})
			for index := range dashboards {
				dashboards[index].TeamIDs = slices.DeleteFunc(dashboards[index].TeamIDs, func(id string) bool { return !allowed[id] })
			}
			data.Settings["dashboards.v1"] = dashboards
		}
	}
	holdContentFeed(data.Settings)
}

func mutationViewer(data domain.Bootstrap) domain.Bootstrap {
	data.TeamMembers = make([]domain.TeamMember, len(data.ViewerTeamIDs))
	for i, id := range data.ViewerTeamIDs {
		data.TeamMembers[i] = domain.TeamMember{TeamID: id, UserID: data.Viewer.ID, Role: "member"}
	}
	return data
}

// MutationProjectVisible applies the project link read policy to the current
// attempt's projects and the actor's team memberships.
func MutationProjectVisible(data domain.Bootstrap, key *domain.APIKey) func(string) bool {
	return projectLinkVisibility(mutationViewer(data), key)
}

func projectLinkVisibility(data domain.Bootstrap, key *domain.APIKey) func(string) bool {
	teams := visibleTeamSet(&data, data.Viewer.ID, data.ViewerRole)
	policy := resourceAccessPolicy{teams: viewerTeamScope(data, teams, data.Viewer.ID, data.ViewerRole), key: key}
	return func(id string) bool { return policy.projectByID(data, id, true) }
}

func TrashHidden(data domain.Bootstrap) func(domain.TrashEntry) bool {
	data = mutationViewer(data)
	return viewerTeamScope(data, visibleTeamSet(&data, data.Viewer.ID, data.ViewerRole), data.Viewer.ID, data.ViewerRole).trashHidden(data, false, nil)
}

func (scope bootstrapTeamScope) trashHidden(data domain.Bootstrap, listing bool, resolve func(json.RawMessage) json.RawMessage) func(domain.TrashEntry) bool {
	return func(entry domain.TrashEntry) bool {
		outside := len(entry.TeamIDs) > 0 && !slices.ContainsFunc(entry.TeamIDs, func(id string) bool { return scope.Content[id] })
		if isWorkspaceAdminRole(data.ViewerRole) {
			if !scope.trashClosed(entry) {
				return false
			}
			if entry.ResourceType == "document" {
				return listing && entry.DeletedBy.ID != data.Viewer.ID
			}
		}
		if entry.DeletedBy.ID != data.Viewer.ID {
			return true
		}
		if !outside || entry.ResourceType == "document" {
			return false
		}
		if entry.ResourceType != "issue" {
			return true
		}
		payload := entry.Payload
		if resolve != nil {
			payload = resolve(payload)
		}
		var header resourceWindowTrashHeader
		return json.Unmarshal(payload, &header) != nil || header.Issue == nil ||
			!slices.ContainsFunc(header.Issue.Permissions, func(grant domain.IssuePermission) bool {
				return grant.Role != "" && !strings.EqualFold(grant.Role, "none") && issueFacetGrant(data, scope, grant.SubjectType, grant.SubjectID)
			})
	}
}

// issuePermissionAllows reports whether an issue outside the viewer's content
// teams is shared with them. adminClosed lists private teams whose issues a
// workspace admin reads only through such a grant.
func issuePermissionAllows(data domain.Bootstrap, issue domain.Issue, allowed, adminClosed map[string]bool) bool {
	if isWorkspaceAdminRole(data.ViewerRole) && !adminClosed[issue.Team.ID] {
		return true
	}
	seenIssues := map[string]bool{}
	for current := &issue; current != nil && !seenIssues[current.ID]; {
		seenIssues[current.ID] = true
		for _, permission := range current.Permissions {
			if permission.Role == "" || strings.EqualFold(permission.Role, "none") {
				continue
			}
			switch permission.SubjectType {
			case "user":
				if permission.SubjectID == data.Viewer.ID {
					return true
				}
			case "workspace":
				if permission.SubjectID == "" || permission.SubjectID == data.Workspace.ID || permission.SubjectID == data.Workspace.URLKey {
					return true
				}
			case "team":
				if allowed[permission.SubjectID] {
					return true
				}
			}
		}
		if current.ParentID == nil || *current.ParentID == "" {
			break
		}
		parentIndex := slices.IndexFunc(data.Issues, func(candidate domain.Issue) bool { return candidate.ID == *current.ParentID })
		if parentIndex < 0 {
			break
		}
		current = &data.Issues[parentIndex]
	}
	return false
}

// documentGrantAllows reports whether one of the document's grants reaches
// the viewer; workspace grants count only when workspace is true (the
// viewer passes the document's inherited team scope).
func documentGrantAllows(data *domain.Bootstrap, document domain.Document, allowed map[string]bool, workspace bool) bool {
	for _, permission := range document.Permissions {
		if permission.Role == "" || permission.Role == "none" {
			continue
		}
		switch permission.SubjectType {
		case "user":
			if permission.SubjectID == data.Viewer.ID {
				return true
			}
		case "workspace":
			if workspace && (permission.SubjectID == "" || permission.SubjectID == data.Workspace.ID || permission.SubjectID == data.Workspace.URLKey) {
				return true
			}
		case "team":
			if allowed[permission.SubjectID] && (!document.Restricted || documentGrantTeamMember(data, permission.SubjectID)) {
				return true
			}
		}
	}
	return false
}

func documentGrantTeamMember(data *domain.Bootstrap, teamID string) bool {
	return slices.Contains(data.ViewerTeamIDs, teamID) ||
		data.Viewer.App && data.Viewer.Active && slices.Contains(data.Viewer.AppTeamIDs, teamID) ||
		slices.ContainsFunc(data.TeamMembers, func(member domain.TeamMember) bool {
			return member.TeamID == teamID && member.UserID == data.Viewer.ID
		})
}

func randomToken() (string, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

func tokenHash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return fmt.Sprintf("%x", sum[:])
}

func normalizeEmail(value string) string { return strings.ToLower(strings.TrimSpace(value)) }
func boolInt(value bool) int {
	if value {
		return 1
	}
	return 0
}
func validWorkspaceRole(value string) bool {
	return value == "owner" || value == "admin" || value == "member" || value == "guest"
}
func titleRole(value string) string {
	if value == "owner" {
		return "Owner"
	}
	if value == "admin" {
		return "Admin"
	}
	if value == "guest" {
		return "Guest"
	}
	return "Member"
}

// ViewerVisibilityKeys groups the workspace's active members by what the
// per-viewer projection lets them see: viewers with the same key get the same
// teams, projects, initiatives and documents from PagedWorkspaceMetadata, so
// a caller that only counts shared resources can project once per key
// instead of once per member. Inactive members are left out.
func (s *SQLiteStore) ViewerVisibilityKeys(ctx context.Context, workspace string) (map[string]string, error) {
	if s.BoundedMetadataEnabled() {
		return nil, fmt.Errorf("%w: ViewerVisibilityKeys requires BeginViewerVisibilityKeysRead", ErrBoundedMetadataCoverage)
	}
	data, ok := s.WorkspaceMetadataFields(workspace, "teams", "teamSettings")
	if !ok {
		return nil, ErrAuthForbidden
	}
	members, err := s.ListMembers(ctx, data.Workspace.ID)
	if err != nil {
		return nil, err
	}
	teamMembers, err := s.ListTeamMembers(ctx, data.Workspace.ID)
	if err != nil {
		return nil, err
	}
	// teamVisibleToUser only looks at the viewer's own memberships.
	byUser := map[string][]domain.TeamMember{}
	for _, membership := range teamMembers {
		byUser[membership.UserID] = append(byUser[membership.UserID], membership)
	}
	keys := make(map[string]string, len(members))
	for _, member := range members {
		if member.Status != "active" {
			continue
		}
		data.TeamMembers = byUser[member.User.ID]
		allowed := []string{}
		for _, team := range data.Teams {
			if teamVisibleToUser(data, team.ID, member.User.ID, member.Role) {
				allowed = append(allowed, team.ID)
			}
		}
		slices.Sort(allowed)
		keys[member.User.ID] = member.Role + "|" + strings.Join(allowed, ",")
		if isWorkspaceAdminRole(member.Role) {
			// Admins see every team row but only the private content they joined.
			readable := visibleIssueTeams(data, member.User.ID, member.Role)
			slices.Sort(readable)
			keys[member.User.ID] += "|" + strings.Join(readable, ",")
		}
	}
	return keys, nil
}

func (s *SQLiteStore) restoreSCIMParents(ctx context.Context, ws, user string) []domain.TeamMemberChange {
	planned := map[string]bool{}
	var changes []domain.TeamMemberChange
	if err := s.membershipWrite(ctx, func(ctx context.Context, tx *sqlTx) error {
		changes = nil
		if err := s.lockMembershipsOf(ctx, tx, ws, user); err != nil {
			return err
		}
		var role, status string
		if err := tx.QueryRowContext(ctx, "SELECT role,status FROM workspace_memberships WHERE workspace_id=? AND user_id=?", ws, user).Scan(&role, &status); err != nil || status != "active" || !domain.InheritsParentTeams(role) {
			return err
		}
		data, _, err := s.invitationTeamPolicy(ctx, tx, domain.Workspace{ID: ws}, "", user, "", planned, true)
		if err != nil {
			return err
		}
		changes, err = addExistingTeamParents(ctx, tx, data, user, role, newConfirmedParents(ctx))
		return err
	}); err != nil {
		slog.WarnContext(ctx, "directory parent membership update failed", "workspace", ws, "error", err)
		return nil
	}
	return changes
}
