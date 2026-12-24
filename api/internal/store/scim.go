package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

// SCIMToken is the non-secret representation returned by token listing APIs.
// Secret is populated only by CreateSCIMToken and is never persisted.
type SCIMToken struct {
	ID          string     `json:"id"`
	WorkspaceID string     `json:"workspaceId"`
	Name        string     `json:"name"`
	Secret      string     `json:"secret,omitempty"`
	CreatedAt   time.Time  `json:"createdAt"`
	LastUsedAt  *time.Time `json:"lastUsedAt,omitempty"`
	RevokedAt   *time.Time `json:"revokedAt,omitempty"`
}

// ErrSCIMUniqueness reports a SCIM create or update that would duplicate
// another member's userName, externalId or email (409 uniqueness).
var ErrSCIMUniqueness = errors.New("a member with this userName, externalId or email already exists")

// ErrSCIMNotFound reports a SCIM user that does not exist in the workspace
// (or was deleted through SCIM).
var ErrSCIMNotFound = errors.New("SCIM user not found")

// ErrSCIMInvalid wraps a SCIM value the store rejects (400 invalidValue).
var ErrSCIMInvalid = errors.New("invalid SCIM value")

// SCIM identities removed with DELETE keep their row (and the suspended
// account) under this provider, so the resource reads as gone while a
// later create with the same externalId restores the same account.
const scimDeletedProvider = "scim_deleted"

type SCIMUser struct {
	ReleasedRoles *SCIMGroupChanges `json:"-"`
	User          domain.User
	ExternalID    string
	UserName      string
	Name          SCIMName
	// ExternalIDDefaulted is true when the IdP sent no externalId and the
	// identity is keyed by userName; the resource then has no externalId.
	ExternalIDDefaulted bool
	Role                string
	// MemberStatus is the workspace membership status ("active",
	// "suspended", or "" when the member was removed from the workspace).
	MemberStatus string
	Profile      SCIMProfile
	// NoDisplayName is set when the IdP sent no displayName.
	NoDisplayName bool
	CreatedAt     time.Time
	UpdatedAt     time.Time
	// Restored and Linked describe what CreateSCIMUser did: restored an
	// account deleted through SCIM earlier, or linked an existing account
	// with the same email.
	Restored, Linked bool
	// LinkedExisting is true for an identity attached to an account that
	// existed before SCIM provisioned it. Such an account is a member only
	// after its owner accepted an invitation: until then MemberStatus is ""
	// (the resource reads active=false) and its name, avatar and dates are
	// the directory's, not the account's.
	LinkedExisting bool
	// Invitation is the pending invitation the directory issued to a linked
	// account that is not a member yet (nil otherwise). It carries the token
	// the caller delivers to the account's email address.
	Invitation *domain.Invitation
	// InvitationWorkspace is the workspace's name, for the invitation email.
	InvitationWorkspace string

	ParentChanges []domain.TeamMemberChange `json:"-"`
}

// Active is the SCIM active attribute: the account is active and is an
// active member of the workspace.
func (u SCIMUser) Active() bool {
	return u.User.Active && u.MemberStatus == "active"
}

// SCIMName is the SCIM name complex attribute, kept with the SCIM identity
// so IdPs read back what they wrote.
type SCIMName struct {
	Formatted       string `json:"formatted,omitempty"`
	GivenName       string `json:"givenName,omitempty"`
	FamilyName      string `json:"familyName,omitempty"`
	MiddleName      string `json:"middleName,omitempty"`
	HonorificPrefix string `json:"honorificPrefix,omitempty"`
	HonorificSuffix string `json:"honorificSuffix,omitempty"`
}

// FullName is formatted, else givenName familyName.
func (n SCIMName) FullName() string {
	if strings.TrimSpace(n.Formatted) != "" {
		return strings.TrimSpace(n.Formatted)
	}
	return strings.TrimSpace(strings.TrimSpace(n.GivenName) + " " + strings.TrimSpace(n.FamilyName))
}

type scimIdentityClaims struct {
	Name                SCIMName    `json:"name,omitzero"`
	ExternalIDDefaulted bool        `json:"externalIdDefaulted,omitempty"`
	Profile             SCIMProfile `json:"profile,omitzero"`
	// NoDisplayName records that the IdP set no displayName (the account
	// still shows one derived from the name), so the resource omits it.
	NoDisplayName bool `json:"noDisplayName,omitempty"`
	// LinkedExisting marks an identity attached to an account that already
	// existed (matched by email). SCIM never writes such an account's own
	// attributes (name, email, active) and never grants it membership: the
	// person joins by accepting an invitation.
	LinkedExisting bool `json:"linkedExisting,omitempty"`
	// DisplayName is what the directory sent for a linked account, shown
	// back to it while the account's own name stays private.
	DisplayName string `json:"displayName,omitempty"`
}

// SCIMUserInput is a complete SCIM user write. Role is applied only when
// RoleExplicit is set or the member has no role yet, so profile updates do
// not reset a role an IdP assigned earlier.
type SCIMUserInput struct {
	// linkedExisting is set by the store for an identity attached to a
	// pre-existing account.
	linkedExisting bool

	ExternalID   string
	UserName     string
	DisplayName  string
	Name         SCIMName
	Email        string
	AvatarURL    string
	Role         string
	RoleExplicit bool
	Active       bool
	Profile      SCIMProfile
	// KeepRemoved leaves an inactive user that has no workspace membership
	// (removed on deprovisioning) out of the workspace instead of adding
	// them back as a suspended member.
	KeepRemoved bool
	// KeepInvitation leaves a linked account's invitation alone on profile-only updates.
	KeepInvitation bool
	// ClearExternalID removes the externalId (PATCH remove): the identity
	// is keyed by userName again.
	ClearExternalID bool
}

// SCIMUserQuery narrows a SCIM user listing to one exact attribute value
// (userName and email compare case-insensitively). Limit 0 counts only.
type SCIMUserQuery struct {
	Attribute string // "", "userName", "externalId", "id", "email", "displayName"
	Value     string
	// SortBy orders the page: "" or "userName", "displayName", "externalId",
	// "email", "id", "created", "lastModified". Missing values sort last
	// ascending and first descending.
	SortBy     string
	Descending bool
	Offset     int
	Limit      int
}

// SCIMUserSortColumns are the sortBy values ListSCIMUsers orders in SQL.
var SCIMUserSortColumns = map[string]bool{"userName": true, "displayName": true, "externalId": true, "email": true, "id": true, "created": true, "lastModified": true}

// SCIMGroup is a provisioned SCIM group. Role is set when the group display
// name matches a configured SCIM role group; ordinary groups are retained for
// directory interoperability but never create Flow teams.
type SCIMGroup struct {
	ID          string
	WorkspaceID string
	ExternalID  string
	DisplayName string
	Role        string
	Members     []SCIMGroupMember
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

type SCIMGroupMember struct {
	UserID     string
	ExternalID string
	UpdatedAt  time.Time
}

func (s *SQLiteStore) ensureSCIMSchema(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS scim_tokens (id VARCHAR(191) PRIMARY KEY, workspace_id VARCHAR(191) NOT NULL, token_hash VARCHAR(191) NOT NULL UNIQUE, name VARCHAR(191) NOT NULL, created_at VARCHAR(40) NOT NULL, last_used_at VARCHAR(40), revoked_at VARCHAR(40))`); err != nil {
		return err
	}
	index := `CREATE INDEX IF NOT EXISTS scim_tokens_workspace_idx ON scim_tokens(workspace_id,revoked_at)`
	if s.dialect == "mysql" {
		index = `CREATE INDEX scim_tokens_workspace_idx ON scim_tokens(workspace_id,revoked_at)`
	}
	if _, err := s.db.ExecContext(ctx, index); err != nil && !(s.dialect == "mysql" && strings.Contains(strings.ToLower(err.Error()), "duplicate")) {
		return err
	}
	// Groups and role assignments are deliberately kept outside workspace JSON:
	// SCIM pushes can be large and need indexed, per-member timestamps so role
	// precedence remains deterministic across restarts.
	groupSchema := []string{
		`CREATE TABLE IF NOT EXISTS scim_groups (id VARCHAR(191) PRIMARY KEY, workspace_id VARCHAR(191) NOT NULL, external_id VARCHAR(320) NOT NULL DEFAULT '', display_name VARCHAR(320) NOT NULL, role VARCHAR(32) NOT NULL DEFAULT '', created_at VARCHAR(40) NOT NULL, updated_at VARCHAR(40) NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS scim_group_memberships (workspace_id VARCHAR(191) NOT NULL, group_id VARCHAR(191) NOT NULL, user_id VARCHAR(191) NOT NULL, updated_at VARCHAR(40) NOT NULL, PRIMARY KEY(group_id,user_id))`,
		`CREATE TABLE IF NOT EXISTS scim_user_roles (workspace_id VARCHAR(191) NOT NULL, user_id VARCHAR(191) NOT NULL, role VARCHAR(32) NOT NULL, updated_at VARCHAR(40) NOT NULL, PRIMARY KEY(workspace_id,user_id))`,
		`CREATE TABLE IF NOT EXISTS scim_team_memberships (workspace_id VARCHAR(191) NOT NULL, team_id VARCHAR(191) NOT NULL, group_id VARCHAR(191) NOT NULL, user_id VARCHAR(191) NOT NULL, managed INTEGER NOT NULL DEFAULT 1, updated_at VARCHAR(40) NOT NULL, PRIMARY KEY(group_id,user_id))`,
	}
	for _, statement := range groupSchema {
		if _, err := s.db.ExecContext(ctx, statement); err != nil {
			return err
		}
	}
	groupIndexes := []string{
		"scim_groups_workspace_idx ON scim_groups(workspace_id,display_name)",
		"scim_group_memberships_user_idx ON scim_group_memberships(workspace_id,user_id,updated_at)",
		"scim_group_memberships_group_idx ON scim_group_memberships(group_id,updated_at)",
		"scim_user_roles_workspace_idx ON scim_user_roles(workspace_id,updated_at)",
		"scim_team_memberships_team_user_idx ON scim_team_memberships(workspace_id,team_id,user_id)",
	}
	for _, index := range groupIndexes {
		prefix := "CREATE INDEX IF NOT EXISTS "
		if s.dialect == "mysql" {
			prefix = "CREATE INDEX "
		}
		if _, err := s.db.ExecContext(ctx, prefix+index); err != nil && !(s.dialect == "mysql" && strings.Contains(strings.ToLower(err.Error()), "duplicate")) {
			return err
		}
	}
	return nil
}

func (s *SQLiteStore) MustWorkspaceID(workspaceKey string) string {
	if s.metadataResidency != nil {
		s.mu.RLock()
		defer s.mu.RUnlock()
		workspaceKey = strings.TrimSpace(workspaceKey)
		if workspaceKey == "" {
			workspaceKey = s.lastWorkspaceKey
		}
		return s.workspaces[workspaceKey].Workspace.ID
	}
	if data, ok := s.WorkspaceMetadata(strings.TrimSpace(workspaceKey)); ok {
		return data.Workspace.ID
	}
	return ""
}

func (s *SQLiteStore) CreateSCIMToken(ctx context.Context, workspaceID, name string) (SCIMToken, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		name = "SCIM token"
	}
	secret, err := randomToken()
	if err != nil {
		return SCIMToken{}, err
	}
	now := time.Now().UTC()
	item := SCIMToken{ID: idgen.New("scim_"), WorkspaceID: workspaceID, Name: name, Secret: secret, CreatedAt: now}
	_, err = s.db.ExecContext(ctx, `INSERT INTO scim_tokens(id,workspace_id,token_hash,name,created_at) VALUES(?,?,?,?,?)`, item.ID, workspaceID, tokenHash(secret), name, formatStoredTime(now))
	return item, err
}

func (s *SQLiteStore) ListSCIMTokens(ctx context.Context, workspaceID string) ([]SCIMToken, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id,name,created_at,last_used_at,revoked_at FROM scim_tokens WHERE workspace_id=? ORDER BY created_at DESC`, workspaceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []SCIMToken{}
	for rows.Next() {
		var item SCIMToken
		var created string
		var last, revoked sql.NullString
		item.WorkspaceID = workspaceID
		if err := rows.Scan(&item.ID, &item.Name, &created, &last, &revoked); err != nil {
			return nil, err
		}
		item.CreatedAt, _ = time.Parse(time.RFC3339Nano, created)
		if last.Valid {
			value, _ := time.Parse(time.RFC3339Nano, last.String)
			item.LastUsedAt = &value
		}
		if revoked.Valid {
			value, _ := time.Parse(time.RFC3339Nano, revoked.String)
			item.RevokedAt = &value
		}
		result = append(result, item)
	}
	return result, rows.Err()
}

func (s *SQLiteStore) RevokeSCIMToken(ctx context.Context, workspaceID, tokenID string) error {
	result, err := s.db.ExecContext(ctx, `UPDATE scim_tokens SET revoked_at=? WHERE workspace_id=? AND id=? AND revoked_at IS NULL`, formatStoredTime(time.Now()), workspaceID, tokenID)
	if err != nil {
		return err
	}
	if affected, _ := result.RowsAffected(); affected != 1 {
		return sql.ErrNoRows
	}
	return nil
}

// AuthenticateSCIMToken validates an opaque bearer token and returns the
// workspace it belongs to. Revoked tokens are rejected and successful use is
// recorded without exposing the hash to callers.
func (s *SQLiteStore) AuthenticateSCIMToken(ctx context.Context, secret string) (string, error) {
	secret = strings.TrimSpace(secret)
	if secret == "" {
		return "", ErrAuthInvalid
	}
	var workspaceID string
	err := s.db.QueryRowContext(ctx, `SELECT workspace_id FROM scim_tokens WHERE token_hash=? AND revoked_at IS NULL`, tokenHash(secret)).Scan(&workspaceID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrAuthInvalid
	}
	if err != nil {
		return "", err
	}
	_, _ = s.db.ExecContext(ctx, `UPDATE scim_tokens SET last_used_at=? WHERE token_hash=? AND revoked_at IS NULL`, formatStoredTime(time.Now()), tokenHash(secret))
	return workspaceID, nil
}

const scimUserColumns = `i.subject,i.username,i.claims_json,u.id,u.email,u.name,u.display_name,u.avatar_url,u.email_verified_at,u.active,u.created_at,u.updated_at,COALESCE(m.role,''),COALESCE(m.status,'')`

// A SCIM user stays a resource after the deprovisioning setting "remove from
// workspace" removed the membership (active false), so the join is outer.
const scimUserFrom = ` FROM auth_identities i JOIN auth_users u ON u.id=i.user_id LEFT JOIN workspace_memberships m ON m.user_id=i.user_id AND m.workspace_id=? WHERE i.provider='scim' AND i.issuer=?`

type scimRowScanner interface{ Scan(...any) error }

func scanSCIMUser(row scimRowScanner) (SCIMUser, error) {
	var item SCIMUser
	var claims string
	var email, verified sql.NullString
	var active int
	var created, updated string
	if err := row.Scan(&item.ExternalID, &item.UserName, &claims, &item.User.ID, &email, &item.User.Name, &item.User.DisplayName, &item.User.AvatarURL, &verified, &active, &created, &updated, &item.Role, &item.MemberStatus); err != nil {
		return SCIMUser{}, err
	}
	item.User.Email = email.String
	item.User.Active, item.User.EmailVerified = active == 1, verified.Valid
	item.CreatedAt, _ = time.Parse(time.RFC3339Nano, created)
	item.UpdatedAt, _ = time.Parse(time.RFC3339Nano, updated)
	var parsed scimIdentityClaims
	if json.Unmarshal([]byte(claims), &parsed) == nil {
		item.Name, item.ExternalIDDefaulted, item.Profile, item.NoDisplayName = parsed.Name, parsed.ExternalIDDefaulted, parsed.Profile, parsed.NoDisplayName
		item.LinkedExisting = parsed.LinkedExisting
	}
	if item.LinkedExisting && item.MemberStatus == "" {
		// Not a member yet: the directory learns nothing the account's owner
		// did not hand it (the email it matched on is its own input).
		name := item.Name.FullName()
		if name == "" {
			name = item.UserName
		}
		display := parsed.DisplayName
		if display == "" {
			display = name
		}
		item.User.Name, item.User.DisplayName, item.User.AvatarURL, item.User.Active, item.User.EmailVerified = name, display, "", true, false
	}
	return item, nil
}

// ListSCIMUsers pages the workspace's SCIM users ordered by userName. An
// exact-match query uses the identity and user indexes instead of a scan.
func (s *SQLiteStore) ListSCIMUsers(ctx context.Context, workspaceID string, query SCIMUserQuery) ([]SCIMUser, int, error) {
	where, args := "", []any{workspaceID, workspaceID}
	value := strings.TrimSpace(query.Value)
	switch query.Attribute {
	case "":
	case "userName":
		where, args = ` AND lower(i.username)=?`, append(args, strings.ToLower(value))
	case "externalId":
		where, args = ` AND `+s.scimExactEquals("i.subject"), append(args, value)
	case "id":
		where, args = ` AND u.id=?`, append(args, value)
	case "email":
		where, args = ` AND u.email=?`, append(args, normalizeEmail(value))
	case "displayName":
		where, args = ` AND lower(u.display_name)=?`, append(args, strings.ToLower(value))
	default:
		return nil, 0, fmt.Errorf("unsupported SCIM user query attribute %q", query.Attribute)
	}
	var total int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*)`+scimUserFrom+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	result := []SCIMUser{}
	if query.Limit <= 0 || total == 0 {
		return result, total, nil
	}
	order, err := scimUserOrder(query.SortBy, query.Descending)
	if err != nil {
		return nil, 0, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+scimUserColumns+scimUserFrom+where+` ORDER BY `+order+` LIMIT ? OFFSET ?`, append(args, query.Limit, max(query.Offset, 0))...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	for rows.Next() {
		item, err := scanSCIMUser(rows)
		if err != nil {
			return nil, 0, err
		}
		result = append(result, item)
	}
	return result, total, rows.Err()
}

// scimUserOrder is the ORDER BY clause for a sortBy value, with a unique
// tie-breaker so pages are stable. An externalId the IdP did not send (the
// identity is keyed by userName) is missing, so it sorts last ascending.
func scimUserOrder(sortBy string, descending bool) (string, error) {
	direction := ""
	if descending {
		direction = " DESC"
	}
	var columns []string
	switch sortBy {
	case "", "userName":
		columns = []string{"lower(i.username)"}
	case "displayName":
		columns = []string{"lower(u.display_name)"}
	case "externalId":
		columns = []string{`CASE WHEN i.claims_json LIKE '%"externalIdDefaulted":true%' THEN 1 ELSE 0 END`, "i.subject"}
	case "email":
		columns = []string{"CASE WHEN u.email IS NULL THEN 1 ELSE 0 END", "u.email"}
	case "id":
		columns = []string{"u.id"}
	case "created":
		columns = []string{"u.created_at"}
	case "lastModified":
		columns = []string{"u.updated_at"}
	default:
		return "", fmt.Errorf("unsupported SCIM user sort %q", sortBy)
	}
	for index := range columns {
		columns[index] += direction
	}
	return strings.Join(append(columns, "i.subject"+direction), ","), nil
}

// scimExactEquals compares column with a bound value byte for byte: externalId is case-exact in SCIM, and MySQL's
// default collation would otherwise match "EXT-3" to "ext-3".
func (s *SQLiteStore) scimExactEquals(column string) string {
	return s.metadataRecordKeyEquals(column, "?")
}

// SCIMUser finds a SCIM user by Flow user id or externalId.
func (s *SQLiteStore) SCIMUser(ctx context.Context, workspaceID, id string) (SCIMUser, error) {
	item, err := scanSCIMUser(s.db.QueryRowContext(ctx, `SELECT `+scimUserColumns+scimUserFrom+` AND (u.id=? OR `+s.scimExactEquals("i.subject")+`) ORDER BY CASE WHEN u.id=? THEN 0 ELSE 1 END LIMIT 1`, workspaceID, workspaceID, id, id, id))
	if errors.Is(err, sql.ErrNoRows) {
		return SCIMUser{}, ErrSCIMNotFound
	}
	return item, err
}

// ProvisionSCIMUser creates the user for externalID, or updates it when it
// already exists. role is always applied.
func (s *SQLiteStore) ProvisionSCIMUser(ctx context.Context, workspaceID, externalID, username, displayName, email, avatarURL, role string, active bool) (SCIMUser, error) {
	input := SCIMUserInput{ExternalID: externalID, UserName: username, DisplayName: displayName, Email: email, AvatarURL: avatarURL, Role: role, RoleExplicit: true, Active: active}
	subject := strings.TrimSpace(externalID)
	if subject == "" {
		subject = strings.TrimSpace(username)
	}
	if existing, err := s.SCIMUser(ctx, workspaceID, subject); err == nil {
		return s.UpdateSCIMUser(ctx, workspaceID, existing.User.ID, input)
	}
	return s.CreateSCIMUser(ctx, workspaceID, input)
}

// CreateSCIMUser provisions a member (POST /Users). An existing account
// with the same email is linked rather than duplicated, keeping its
// workspace role unless the IdP sends one. A userName or externalId already
// provisioned in the workspace is ErrSCIMUniqueness. An externalId deleted
// through SCIM earlier restores that account.
func (s *SQLiteStore) CreateSCIMUser(ctx context.Context, workspaceID string, input SCIMUserInput) (SCIMUser, error) {
	input = normalizeSCIMUserInput(input)
	if err := checkSCIMUserLengths(input); err != nil {
		return SCIMUser{}, err
	}
	if input.UserName == "" {
		return SCIMUser{}, fmt.Errorf("%w: userName is required", ErrSCIMInvalid)
	}
	subject, defaulted := input.ExternalID, false
	if subject == "" {
		subject, defaulted = input.UserName, true
	}
	var count int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM auth_identities WHERE provider='scim' AND issuer=? AND (`+s.scimExactEquals("subject")+` OR lower(username)=?)`, workspaceID, subject, strings.ToLower(input.UserName)).Scan(&count); err != nil {
		return SCIMUser{}, err
	}
	if count > 0 {
		return SCIMUser{}, ErrSCIMUniqueness
	}
	now := time.Now().UTC()
	stamp := formatStoredTime(now)
	// The account is a SCIM user deleted earlier (restored), an existing
	// account with the same email (linked), or new.
	var userID string
	err := s.db.QueryRowContext(ctx, `SELECT user_id FROM auth_identities WHERE provider=? AND issuer=? AND `+s.scimExactEquals("subject"), scimDeletedProvider, workspaceID, subject).Scan(&userID)
	restored, linked := err == nil, false
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return SCIMUser{}, err
	}
	if restored {
		// An account SCIM only ever linked stays linked when it is restored.
		var priorClaims string
		if err := s.db.QueryRowContext(ctx, `SELECT claims_json FROM auth_identities WHERE provider=? AND issuer=? AND `+s.scimExactEquals("subject"), scimDeletedProvider, workspaceID, subject).Scan(&priorClaims); err != nil {
			return SCIMUser{}, err
		}
		var prior scimIdentityClaims
		if json.Unmarshal([]byte(priorClaims), &prior) == nil {
			linked = prior.LinkedExisting
		}
	}
	if !restored && input.Email != "" {
		if err := s.db.QueryRowContext(ctx, `SELECT id FROM auth_users WHERE email=?`, input.Email).Scan(&userID); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return SCIMUser{}, err
		}
		if userID != "" {
			if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM auth_identities WHERE provider='scim' AND issuer=? AND user_id=?`, workspaceID, userID).Scan(&count); err != nil {
				return SCIMUser{}, err
			}
			if count > 0 {
				return SCIMUser{}, ErrSCIMUniqueness
			}
			linked = true
			var role string
			if err := s.db.QueryRowContext(ctx, `SELECT role FROM workspace_memberships WHERE workspace_id=? AND user_id=?`, workspaceID, userID).Scan(&role); err == nil && !input.RoleExplicit {
				input.Role = role
			}
		}
	}
	if restored && input.Email != "" {
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM auth_users WHERE email=? AND id<>?`, input.Email, userID).Scan(&count); err != nil {
			return SCIMUser{}, err
		}
		if count > 0 {
			return SCIMUser{}, ErrSCIMUniqueness
		}
	}
	// An account that existed before SCIM provisioned it is not the
	// directory's to edit or to enrol: SCIM leaves its attributes alone and
	// the person joins by accepting an invitation (unless they already are a
	// member of this workspace).
	input.linkedExisting = linked
	claims := scimClaimsJSON(input, defaulted)
	newAccount := userID == ""
	if newAccount {
		userID = idgen.New("usr_")
	}
	writeProfile := func(ctx context.Context, tx *sqlTx) error {
		// All creates for this directory hold the workspace row, even
		// when the two requests chose different new account IDs.
		var matches int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM auth_identities WHERE provider='scim' AND issuer=? AND (user_id=? OR lower(username)=? OR `+s.scimExactEquals("subject")+`)`, workspaceID, userID, strings.ToLower(input.UserName), subject).Scan(&matches); err != nil {
			return err
		}
		if matches != 0 {
			return ErrSCIMUniqueness
		}
		var err error
		if restored && !linked {
			_, err = tx.ExecContext(ctx, `UPDATE auth_users SET email=?,name=?,display_name=?,active=?,email_verified_at=COALESCE(email_verified_at,?),updated_at=? WHERE id=?`, nullableString(input.Email), scimFullName(input), scimDisplayName(input), boolInt(input.Active), nullableTime(input.Active && input.Email != "", now), stamp, userID)
			if err != nil {
				return err
			}
		}
		if restored {
			_, err = tx.ExecContext(ctx, `UPDATE auth_identities SET provider='scim',username=?,claims_json=? WHERE provider=? AND issuer=? AND `+s.scimExactEquals("subject"), input.UserName, claims, scimDeletedProvider, workspaceID, subject)
		} else {
			_, err = tx.ExecContext(ctx, `INSERT INTO auth_identities(id,user_id,provider,issuer,subject,identity_key,username,claims_json,created_at,last_login_at) VALUES(?,?,?,?,?,?,?,?,?,?)`, idgen.New("identity_"), userID, "scim", workspaceID, subject, externalIdentityKey("scim", workspaceID, subject), input.UserName, claims, stamp, stamp)
		}
		return err
	}
	// A restored account keeps the role it had unless the IdP sends one.
	input.RoleExplicit = input.RoleExplicit || !restored
	item, err := s.writeSCIMUser(ctx, workspaceID, userID, input, now, newAccount, writeProfile)
	if err != nil {
		if errors.Is(err, ErrCommitOutcomeUnknown) {
			return SCIMUser{}, err
		}
		switch DatabaseErrorCode(err) {
		case "mysql_1062", "postgres_23505", "sqlite_2067", "sqlite_1555":
			return SCIMUser{}, ErrSCIMUniqueness
		}
		return SCIMUser{}, err
	}
	item.Restored, item.Linked = restored, linked
	return item, nil
}

// inviteSCIMLinkedAccount invites the existing account SCIM matched by email
// to the workspace. Membership exists only once the account's owner accepts
// while signed in, so a directory token cannot enrol an account it does not
// control. An invitation still open for the email is kept (nil is returned,
// its token is not recoverable).
func (s *SQLiteStore) inviteSCIMLinkedAccount(ctx context.Context, tx *sqlTx, workspaceID, userID, email, role string, now time.Time) (*domain.Invitation, error) {
	stamp := formatStoredTime(now)
	var open int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM workspace_invitations WHERE workspace_id=? AND lower(email)=? AND status='pending' AND expires_at>?`, workspaceID, strings.ToLower(email), stamp).Scan(&open); err != nil {
		return nil, err
	}
	if open > 0 || email == "" {
		return nil, nil
	}

	if !validWorkspaceRole(role) {
		role = "member"
	}
	// The inviter is the longest-standing active owner or, failing that, an admin.
	inviter := userID
	if err := tx.QueryRowContext(ctx, `SELECT m.user_id FROM workspace_memberships m JOIN auth_users u ON u.id=m.user_id WHERE m.workspace_id=? AND m.role IN ('owner','admin') AND m.status='active' AND u.active=1 AND u.deleted_at IS NULL ORDER BY CASE WHEN m.role='owner' THEN 0 ELSE 1 END,m.joined_at LIMIT 1`, workspaceID).Scan(&inviter); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	token, err := randomToken()
	if err != nil {
		return nil, err
	}
	item := domain.Invitation{ID: idgen.New("invite_"), WorkspaceID: workspaceID, Email: email, Role: role, TeamIDs: []string{}, Status: "pending", InviterID: inviter, ExpiresAt: now.Add(7 * 24 * time.Hour), CreatedAt: now, Token: token}
	if err := insertInvitationTx(ctx, tx, item); err != nil {
		return nil, err
	}
	return &item, nil
}

// UpdateSCIMUser replaces a SCIM user's attributes (PUT, or the result of a
// PATCH). Taking another member's userName or email is ErrSCIMUniqueness.
func (s *SQLiteStore) UpdateSCIMUser(ctx context.Context, workspaceID, userID string, input SCIMUserInput) (SCIMUser, error) {
	input = normalizeSCIMUserInput(input)
	if err := checkSCIMUserLengths(input); err != nil {
		return SCIMUser{}, err
	}
	current, err := s.SCIMUser(ctx, workspaceID, userID)
	if err != nil {
		return SCIMUser{}, err
	}
	input.linkedExisting = current.LinkedExisting
	if input.UserName == "" {
		return SCIMUser{}, fmt.Errorf("%w: userName is required", ErrSCIMInvalid)
	}
	var count int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM auth_identities WHERE provider='scim' AND issuer=? AND lower(username)=? AND user_id<>?`, workspaceID, strings.ToLower(input.UserName), current.User.ID).Scan(&count); err != nil {
		return SCIMUser{}, err
	}
	if count == 0 && input.Email != "" {
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM auth_users WHERE email=? AND id<>?`, input.Email, current.User.ID).Scan(&count); err != nil {
			return SCIMUser{}, err
		}
	}
	if count > 0 {
		return SCIMUser{}, ErrSCIMUniqueness
	}
	// externalId is readWrite: a new value re-keys the identity, and
	// removing it keys the identity by userName again. Either must stay
	// unique among the workspace's SCIM identities, deleted ones included
	// (they restore by externalId).
	subject, defaulted := current.ExternalID, current.ExternalIDDefaulted
	switch {
	case input.ExternalID != "" && (input.ExternalID != current.ExternalID || current.ExternalIDDefaulted):
		subject, defaulted = input.ExternalID, false
	case input.ClearExternalID && !current.ExternalIDDefaulted:
		subject, defaulted = input.UserName, true
	}
	if subject != current.ExternalID {
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM auth_identities WHERE provider IN ('scim',?) AND issuer=? AND user_id<>? AND `+s.scimExactEquals("subject"), scimDeletedProvider, workspaceID, current.User.ID, subject).Scan(&count); err != nil {
			return SCIMUser{}, err
		}
		if count > 0 {
			return SCIMUser{}, ErrSCIMUniqueness
		}
	}
	now := time.Now().UTC()
	return s.writeSCIMUser(ctx, workspaceID, current.User.ID, input, now, false, func(ctx context.Context, tx *sqlTx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE auth_identities SET subject=?,identity_key=?,username=?,claims_json=? WHERE provider='scim' AND issuer=? AND `+s.scimExactEquals("subject"), subject, externalIdentityKey("scim", workspaceID, subject), input.UserName, scimClaimsJSON(input, defaulted), workspaceID, current.ExternalID); err != nil {
			return err
		}

		if !current.LinkedExisting {
			if _, err := tx.ExecContext(ctx, `UPDATE auth_users SET email=?,name=?,display_name=?,avatar_url=?,active=?,email_verified_at=COALESCE(email_verified_at,?),updated_at=? WHERE id=?`, nullableString(input.Email), scimFullName(input), scimDisplayName(input), input.AvatarURL, boolInt(input.Active), nullableTime(input.Active && input.Email != "", now), formatStoredTime(now), current.User.ID); err != nil {
				return err
			}
		}
		return nil
	})
}

// Commit the directory profile and status together after checking the
// active administrators of the directory’s workspace.
func (s *SQLiteStore) writeSCIMUser(ctx context.Context, workspaceID, userID string, input SCIMUserInput, now time.Time, newAccount bool, writeProfile func(context.Context, *sqlTx) error) (SCIMUser, error) {
	var replaced string
	var pending bool
	var invitation *domain.Invitation
	var item SCIMUser
	var released SCIMGroupChanges
	write := func(ctx context.Context, tx *sqlTx) error {
		replaced, pending, invitation = "", false, nil
		released = SCIMGroupChanges{}
		var admins []string
		if newAccount {
			stamp := formatStoredTime(now)
			_, err := tx.ExecContext(ctx, `INSERT INTO auth_users(id,email,name,display_name,avatar_url,password_hash,email_verified_at,active,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?,?,?)`, userID, nullableString(input.Email), scimFullName(input), scimDisplayName(input), input.AvatarURL, "", nullableTime(input.Active && input.Email != "", now), boolInt(input.Active), stamp, stamp)
			if err != nil {
				return err
			}
		}
		var v lockedViewer
		var err error
		if !input.Active {
			v, err = s.lockDirectoryDeparture(ctx, tx, workspaceID, userID, input.linkedExisting)
		} else {
			v, admins, err = s.lockSCIMUserRoles(ctx, tx, workspaceID, userID)
		}
		if err != nil {
			return err
		}
		direct := strings.ToLower(strings.TrimSpace(input.Role))
		if !input.RoleExplicit || !validSCIMRole(direct) {
			var existing string
			err := tx.QueryRowContext(ctx, "SELECT role FROM scim_user_roles WHERE workspace_id=? AND user_id=?", workspaceID, userID).Scan(&existing)
			switch {
			case err == nil:
				direct = existing
			case !errors.Is(err, sql.ErrNoRows):
				return err
			case !validSCIMRole(direct):
				direct = "member"
			}
		}
		if err := setSCIMDirectRole(ctx, tx, workspaceID, userID, direct, now); err != nil {
			return err
		}
		if err := s.refuseErasedMember(ctx, tx, workspaceID, userID); err != nil {
			return err
		}
		var address sql.NullString
		if input.linkedExisting || !input.Active && input.KeepRemoved {
			var membership sql.NullString
			if err := tx.QueryRowContext(ctx, `SELECT u.email,m.status FROM auth_users u LEFT JOIN workspace_memberships m ON m.workspace_id=? AND m.user_id=u.id WHERE u.id=? AND u.deleted_at IS NULL`, workspaceID, userID).Scan(&address, &membership); err != nil {
				return err
			}
			pending = !membership.Valid
		}
		role, err := scimEffectiveRole(ctx, tx, workspaceID, userID, direct)
		if err != nil {
			return err
		}
		status := "active"
		retain := false
		if !input.Active {
			status = "suspended"
		} else if !pending && !isWorkspaceAdminRole(role) {
			if err := v.requireOtherAdmin(ctx, tx); err != nil {
				if !errors.Is(err, ErrLastAdmin) {
					return err
				}
				retain = true
			}
		}
		if !pending && !retain && (!input.Active || role == "guest") {
			replaced, err = s.replaceLockedViewer(ctx, tx, v)
			if err != nil {
				return err
			}
		}
		if !input.Active && !input.KeepInvitation {
			if err := revokeMemberInvitations(ctx, tx, workspaceID, userID); err != nil {
				return err
			}
		}
		if !input.linkedExisting {
			if err := lockDirectoryAccountEpochs(ctx, tx, userID); err != nil {
				return err
			}
		}
		if err := writeProfile(ctx, tx); err != nil {
			return err
		}
		if pending || retain {
			if pending && input.linkedExisting && input.Active && !input.KeepInvitation {
				invitation, err = s.inviteSCIMLinkedAccount(ctx, tx, workspaceID, userID, address.String, role, now)
			}
			return err
		}
		// Provisioning does not count as activity.
		_, err = tx.ExecContext(ctx, "INSERT INTO workspace_memberships(workspace_id,user_id,role,status,joined_at,last_seen_at) VALUES(?,?,?,?,?,NULL) ON CONFLICT(workspace_id,user_id) DO UPDATE SET role=excluded.role,status=excluded.status", workspaceID, userID, role, status, formatStoredTime(now))
		if err == nil && len(admins) > 0 && replaced == "" {
			replaced, err = s.applySCIMRoles(ctx, tx, v, admins, &released)
		}
		return err
	}
	// Read the resource before committing so a failed read also rolls back
	// the identity, account and any invitation the caller needs to deliver.
	err := s.membershipWrite(ctx, func(ctx context.Context, tx *sqlTx) error {
		if err := write(ctx, tx); err != nil {
			return err
		}
		var err error
		item, err = scanSCIMUser(tx.QueryRowContext(ctx, "SELECT "+scimUserColumns+scimUserFrom+" AND u.id=?", workspaceID, workspaceID, userID))
		return err
	})
	if err != nil {
		return SCIMUser{}, err
	}
	if pending {
		item.Invitation = invitation
		if invitation != nil {
			if data, _, ok := s.workspaceByID(workspaceID); ok {
				item.InvitationWorkspace = data.Workspace.Name
			}
		}
		return item, nil
	}
	ctx = context.WithoutCancel(ctx)
	s.reloadReplacedViewer(ctx, replaced)
	s.accountAccessChanged(userID)
	if len(released.RolesAfter) > 0 {
		item.ReleasedRoles = &released
		for id := range released.RolesAfter {
			s.accountAccessChanged(id)
		}
	}
	if !newAccount && item.Active() && domain.InheritsParentTeams(item.Role) {
		item.ParentChanges = s.restoreSCIMParents(ctx, workspaceID, userID)
	}
	if input.Active {
		s.syncMemberDirectoryByID(ctx, workspaceID, userID)
	}
	return item, nil
}

func normalizeSCIMUserInput(input SCIMUserInput) SCIMUserInput {
	input.ExternalID, input.UserName, input.DisplayName = strings.TrimSpace(input.ExternalID), strings.TrimSpace(input.UserName), strings.TrimSpace(input.DisplayName)
	name := &input.Name
	for _, value := range []*string{&name.Formatted, &name.GivenName, &name.FamilyName, &name.MiddleName, &name.HonorificPrefix, &name.HonorificSuffix} {
		*value = strings.TrimSpace(*value)
	}
	input.Profile = normalizeSCIMProfile(input.Profile)
	input.Email, input.AvatarURL = normalizeEmail(input.Email), strings.TrimSpace(input.AvatarURL)
	if input.Email == "" && strings.Contains(input.UserName, "@") {
		input.Email = normalizeEmail(input.UserName)
	}
	return input
}

// scimFullName is the account name: name.formatted, else given and family
// name, else displayName, else userName.
func scimFullName(input SCIMUserInput) string {
	for _, value := range []string{input.Name.FullName(), input.DisplayName, input.UserName} {
		if value != "" {
			return value
		}
	}
	return input.UserName
}

func scimDisplayName(input SCIMUserInput) string {
	if input.DisplayName != "" {
		return input.DisplayName
	}
	return scimFullName(input)
}

func linkedDisplayName(input SCIMUserInput) string {
	if input.linkedExisting {
		return input.DisplayName
	}
	return ""
}

func scimClaimsJSON(input SCIMUserInput, externalIDDefaulted bool) string {
	raw, _ := json.Marshal(scimIdentityClaims{Name: input.Name, ExternalIDDefaulted: externalIDDefaulted, Profile: input.Profile, NoDisplayName: input.DisplayName == "", LinkedExisting: input.linkedExisting, DisplayName: linkedDisplayName(input)})
	return string(raw)
}

// DeprovisionSCIMUser handles DELETE /Users/{id}: the account is suspended
// in the workspace (never deleted, so its history stays attributed), its
// SCIM group memberships end, and the SCIM resource reads as gone. It
// returns the groups the user left so callers can resync linked teams.
func (s *SQLiteStore) DeprovisionSCIMUser(ctx context.Context, workspaceID, id string) ([]string, error) {
	item, err := s.SCIMUser(ctx, workspaceID, id)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT group_id FROM scim_group_memberships WHERE workspace_id=? AND user_id=?`, workspaceID, item.User.ID)
	if err != nil {
		return nil, err
	}
	groups := []string{}
	for rows.Next() {
		var groupID string
		if err := rows.Scan(&groupID); err != nil {
			rows.Close()
			return nil, err
		}
		groups = append(groups, groupID)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	stamp := formatStoredTime(time.Now())
	var replaced string
	if err := s.membershipWrite(ctx, func(ctx context.Context, tx *sqlTx) error {
		v, err := s.lockDirectoryDeparture(ctx, tx, workspaceID, item.User.ID, item.LinkedExisting)
		if err != nil {
			return err
		}
		replaced, err = s.replaceLockedViewer(ctx, tx, v)
		if err != nil {
			return err
		}
		if err := revokeMemberInvitations(ctx, tx, workspaceID, item.User.ID); err != nil {
			return err
		}
		statements := []struct {
			query string
			args  []any
		}{
			{`UPDATE workspace_memberships SET status='suspended' WHERE workspace_id=? AND user_id=?`, []any{workspaceID, item.User.ID}},
			{`DELETE FROM scim_group_memberships WHERE workspace_id=? AND user_id=?`, []any{workspaceID, item.User.ID}},
			{`UPDATE auth_identities SET provider=? WHERE provider='scim' AND issuer=? AND ` + s.scimExactEquals("subject"), []any{scimDeletedProvider, workspaceID, item.ExternalID}},
		}
		if !item.LinkedExisting {
			if err := lockDirectoryAccountEpochs(ctx, tx, item.User.ID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, "UPDATE auth_users SET active=0,updated_at=? WHERE id=?", stamp, item.User.ID); err != nil {
				return err
			}
		}
		for _, statement := range statements {
			if _, err := tx.ExecContext(ctx, statement.query, statement.args...); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return nil, err
	}
	s.accountAccessChanged(item.User.ID)
	s.reloadReplacedViewer(ctx, replaced)
	return groups, nil
}

func nullableString(value string) any {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	return value
}

func nullableTime(active bool, now time.Time) any {
	if active {
		return formatStoredTime(now)
	}
	return nil
}

func (s *SQLiteStore) setSCIMUserRole(ctx context.Context, workspaceID, userID, role string, at time.Time) error {
	return s.membershipWrite(ctx, func(ctx context.Context, tx *sqlTx) error {
		return setSCIMDirectRole(ctx, tx, workspaceID, userID, role, at)
	})
}

func setSCIMDirectRole(ctx context.Context, tx *sqlTx, workspaceID, userID, role string, at time.Time) error {
	if !validSCIMRole(role) {
		return errors.New("invalid SCIM role")
	}
	_, err := tx.ExecContext(ctx, "INSERT INTO scim_user_roles(workspace_id,user_id,role,updated_at) VALUES(?,?,?,?) ON CONFLICT(workspace_id,user_id) DO UPDATE SET role=excluded.role,updated_at=excluded.updated_at", workspaceID, userID, role, formatStoredTime(at))
	return err
}

func validSCIMRole(role string) bool {
	role = strings.ToLower(strings.TrimSpace(role))
	return role == "owner" || role == "admin" || role == "member" || role == "guest"
}

// ErrSCIMMemberNotFound reports a group member value that is not a SCIM
// user of the workspace (400 invalidValue).
var ErrSCIMMemberNotFound = errors.New("SCIM group member not found")

// CreateSCIMGroup persists a group pushed by an IdP. Groups never create Flow
// teams; role is assigned by the caller from the workspace role-group mapping.
// A second group with the same displayName or externalId is
// ErrSCIMUniqueness.
func (s *SQLiteStore) CreateSCIMGroup(ctx context.Context, workspaceID, externalID, displayName, role string) (SCIMGroup, error) {
	group, _, err := s.createSCIMGroup(ctx, workspaceID, externalID, displayName, role, nil, false)
	return group, err
}

// CreateSCIMGroupWithMembers commits the initial list and its role changes with the group.
func (s *SQLiteStore) CreateSCIMGroupWithMembers(ctx context.Context, workspaceID, externalID, displayName, role string, values []string) (SCIMGroup, SCIMGroupChanges, error) {
	return s.createSCIMGroup(ctx, workspaceID, externalID, displayName, role, values, true)
}

func (s *SQLiteStore) createSCIMGroup(ctx context.Context, workspaceID, externalID, displayName, role string, values []string, replace bool) (SCIMGroup, SCIMGroupChanges, error) {
	externalID, displayName, role = strings.TrimSpace(externalID), strings.TrimSpace(displayName), strings.ToLower(strings.TrimSpace(role))
	if err := checkSCIMGroupLengths(externalID, displayName); err != nil {
		return SCIMGroup{}, SCIMGroupChanges{}, err
	}
	if displayName == "" {
		return SCIMGroup{}, SCIMGroupChanges{}, fmt.Errorf("%w: SCIM group displayName is required", ErrSCIMInvalid)
	}
	if role != "" && !validSCIMRole(role) {
		return SCIMGroup{}, SCIMGroupChanges{}, fmt.Errorf("%w: invalid SCIM group role", ErrSCIMInvalid)
	}
	add, err := s.resolveSCIMMembers(ctx, workspaceID, values, false)
	if err != nil {
		return SCIMGroup{}, SCIMGroupChanges{}, err
	}
	group := SCIMGroup{ID: idgen.New("scimg_"), WorkspaceID: workspaceID, ExternalID: externalID, DisplayName: displayName, Role: role}
	changes, err := s.writeSCIMGroup(ctx, workspaceID, group.ID, add, nil, nil, replace, false, &group)
	if err != nil {
		return SCIMGroup{}, SCIMGroupChanges{}, err
	}
	updated, err := s.SCIMGroup(context.WithoutCancel(ctx), workspaceID, group.ID)
	return updated, changes, err
}

func (s *SQLiteStore) checkSCIMGroupUnique(ctx context.Context, reader metadataRowReader, workspaceID, groupID, externalID, displayName string) error {
	var count int
	if err := reader.QueryRowContext(ctx, `SELECT COUNT(*) FROM scim_groups WHERE workspace_id=? AND id<>? AND (lower(display_name)=? OR (external_id<>'' AND `+s.scimExactEquals("external_id")+`))`, workspaceID, groupID, strings.ToLower(displayName), externalID).Scan(&count); err != nil {
		return err
	}
	if count > 0 {
		return ErrSCIMUniqueness
	}
	return nil
}

func (s *SQLiteStore) SCIMGroup(ctx context.Context, workspaceID, id string) (SCIMGroup, error) {
	var group SCIMGroup
	var created, updated string
	err := s.db.QueryRowContext(ctx, `SELECT id,workspace_id,external_id,display_name,role,created_at,updated_at FROM scim_groups WHERE workspace_id=? AND (id=? OR `+s.scimExactEquals("external_id")+`) ORDER BY CASE WHEN id=? THEN 0 ELSE 1 END LIMIT 1`, workspaceID, id, id, id).Scan(&group.ID, &group.WorkspaceID, &group.ExternalID, &group.DisplayName, &group.Role, &created, &updated)
	if err != nil {
		return SCIMGroup{}, err
	}
	group.CreatedAt, _ = time.Parse(time.RFC3339Nano, created)
	group.UpdatedAt, _ = time.Parse(time.RFC3339Nano, updated)
	members, err := s.scimGroupMembers(ctx, workspaceID, group.ID)
	group.Members = members[group.ID]
	return group, err
}

// scimGroupMembers loads members of one group, or of every group in the
// workspace when groupID is empty, keyed by group id.
func (s *SQLiteStore) scimGroupMembers(ctx context.Context, workspaceID, groupID string) (map[string][]SCIMGroupMember, error) {
	query := `SELECT m.group_id,m.user_id,COALESCE(i.subject,''),m.updated_at FROM scim_group_memberships m LEFT JOIN auth_identities i ON i.user_id=m.user_id AND i.provider='scim' AND i.issuer=? WHERE m.workspace_id=?`
	args := []any{workspaceID, workspaceID}
	if groupID != "" {
		query += ` AND m.group_id=?`
		args = append(args, groupID)
	}
	rows, err := s.db.QueryContext(ctx, query+` ORDER BY m.updated_at,m.user_id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := map[string][]SCIMGroupMember{}
	for rows.Next() {
		var member SCIMGroupMember
		var group, stamp string
		if err := rows.Scan(&group, &member.UserID, &member.ExternalID, &stamp); err != nil {
			return nil, err
		}
		member.UpdatedAt, _ = time.Parse(time.RFC3339Nano, stamp)
		result[group] = append(result[group], member)
	}
	return result, rows.Err()
}

// ListSCIMGroups lists the workspace's SCIM groups by display name. Members
// are loaded (in one query) only when withMembers is set.
func (s *SQLiteStore) ListSCIMGroups(ctx context.Context, workspaceID string, withMembers bool) ([]SCIMGroup, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id,workspace_id,external_id,display_name,role,created_at,updated_at FROM scim_groups WHERE workspace_id=? ORDER BY lower(display_name),id`, workspaceID)
	if err != nil {
		return nil, err
	}
	groups := []SCIMGroup{}
	for rows.Next() {
		var group SCIMGroup
		var created, updated string
		if err := rows.Scan(&group.ID, &group.WorkspaceID, &group.ExternalID, &group.DisplayName, &group.Role, &created, &updated); err != nil {
			rows.Close()
			return nil, err
		}
		group.CreatedAt, _ = time.Parse(time.RFC3339Nano, created)
		group.UpdatedAt, _ = time.Parse(time.RFC3339Nano, updated)
		groups = append(groups, group)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if !withMembers || len(groups) == 0 {
		return groups, nil
	}
	members, err := s.scimGroupMembers(ctx, workspaceID, "")
	if err != nil {
		return nil, err
	}
	for index := range groups {
		groups[index].Members = members[groups[index].ID]
	}
	return groups, nil
}

// UpdateSCIMGroup sets a group's externalId (kept when empty), displayName
// (kept when empty) and role ("" clears it), then recomputes members' roles.
func (s *SQLiteStore) UpdateSCIMGroup(ctx context.Context, workspaceID, id, externalID, displayName, role string) (SCIMGroup, error) {
	return s.UpdateSCIMGroupWithMembers(ctx, workspaceID, id, externalID, displayName, role, SCIMGroupMemberEdit{})
}

// SCIMGroupMemberEdit applies additions and removals, or replaces the
// complete list with Add when Replace is set.
type SCIMGroupMemberEdit struct {
	Replace     bool
	Add, Remove []string
	// Attributes also sets the group role, name and external ID. Empty
	// names and external IDs keep their previous values unless cleared.
	Attributes      *SCIMGroup
	ClearExternalID bool
}

// UpdateSCIMGroupWithMembers applies a group edit and its member list before
// calculating the final role of anyone in the old or new group.
func (s *SQLiteStore) UpdateSCIMGroupWithMembers(ctx context.Context, workspaceID, id, externalID, displayName, role string, edit SCIMGroupMemberEdit) (SCIMGroup, error) {
	edit.Attributes = &SCIMGroup{ExternalID: externalID, DisplayName: displayName, Role: role}
	group, _, err := s.EditSCIMGroup(ctx, workspaceID, id, edit)
	return group, err
}

// EditSCIMGroup returns the committed changes even if the subsequent
// resource read fails.
func (s *SQLiteStore) EditSCIMGroup(ctx context.Context, workspaceID, id string, edit SCIMGroupMemberEdit) (SCIMGroup, SCIMGroupChanges, error) {
	var externalID, displayName, role string
	if attr := edit.Attributes; attr != nil {
		externalID, displayName, role = attr.ExternalID, attr.DisplayName, attr.Role
	}
	if err := checkSCIMGroupLengths(externalID, displayName); err != nil {
		return SCIMGroup{}, SCIMGroupChanges{}, err
	}
	group, err := s.SCIMGroup(ctx, workspaceID, id)
	if err != nil {
		return SCIMGroup{}, SCIMGroupChanges{}, err
	}
	if edit.Attributes == nil {
		return s.applySCIMGroupMembers(ctx, workspaceID, group, edit, nil)
	}
	previous := group
	if edit.ClearExternalID {
		group.ExternalID = ""
	} else if strings.TrimSpace(externalID) != "" {
		group.ExternalID = strings.TrimSpace(externalID)
	}
	if strings.TrimSpace(displayName) != "" {
		group.DisplayName = strings.TrimSpace(displayName)
	}
	role = strings.ToLower(strings.TrimSpace(role))
	if role != "" && !validSCIMRole(role) {
		return SCIMGroup{}, SCIMGroupChanges{}, fmt.Errorf("%w: invalid SCIM group role", ErrSCIMInvalid)
	}
	group.Role = role
	if err := s.checkSCIMGroupUnique(ctx, s.db, workspaceID, group.ID, group.ExternalID, group.DisplayName); err != nil {
		return SCIMGroup{}, SCIMGroupChanges{}, err
	}
	return s.applySCIMGroupMembers(ctx, workspaceID, previous, edit, &group)
}

// DeleteSCIMGroup removes a group and its memberships, recomputes its
// members' roles, and unlinks the team memberships it managed: they stay on
// the team as ordinary memberships.
func (s *SQLiteStore) DeleteSCIMGroup(ctx context.Context, workspaceID, id string) error {
	_, err := s.DeleteSCIMGroupWithChanges(ctx, workspaceID, id)
	return err
}

func (s *SQLiteStore) DeleteSCIMGroupWithChanges(ctx context.Context, workspaceID, id string) (SCIMGroupChanges, error) {
	group, err := s.SCIMGroup(ctx, workspaceID, id)
	if err != nil {
		return SCIMGroupChanges{}, err
	}
	return s.writeSCIMGroup(ctx, workspaceID, group.ID, nil, nil, nil, true, true, nil)
}

// A single group request resolves the same references for PATCH and storage. Keep the mapping local to that request and workspace.
type scimMemberLookupKey struct{}
type scimMemberLookup struct {
	workspace string
	refs      map[string]SCIMGroupMember
}

func WithSCIMMemberLookup(ctx context.Context, workspaceID string) context.Context {
	return context.WithValue(ctx, scimMemberLookupKey{}, scimMemberLookup{workspaceID, map[string]SCIMGroupMember{}})
}

// ResolveSCIMMembers accepts account IDs and exact external IDs. As in
// SCIMUser, an account ID takes precedence over a matching external ID.
func (s *SQLiteStore) ResolveSCIMMembers(ctx context.Context, workspaceID string, values []string, lenient bool) ([]SCIMGroupMember, error) {
	lookup, _ := ctx.Value(scimMemberLookupKey{}).(scimMemberLookup)
	if lookup.workspace != workspaceID || lookup.refs == nil {
		lookup.refs = map[string]SCIMGroupMember{}
	}
	refs := lookup.refs
	var missing []string
	for _, value := range values {
		value = strings.TrimSpace(value)
		if _, ok := refs[value]; value != "" && !ok {
			missing = append(missing, value)
		}
	}
	slices.Sort(missing)
	// Account IDs follow the account column's comparison. External IDs
	// are always exact, even when they match another person's account ID.
	accountKey := func(id string) string {
		if s.dialect == "mysql" {
			return strings.ToLower(id)
		}
		return id
	}
	for batch := range slices.Chunk(slices.Compact(missing), 500) {
		ids, args := bindList("u.id", batch)
		subjects, more := bindList("i.subject", batch)
		rows, err := s.db.QueryContext(ctx, "SELECT u.id,i.subject FROM auth_identities i JOIN auth_users u ON u.id=i.user_id WHERE i.provider='scim' AND i.issuer=? AND ("+ids+" OR "+subjects+")", append(append([]any{workspaceID}, args...), more...)...)
		if err != nil {
			return nil, err
		}
		byID, bySubject := map[string]SCIMGroupMember{}, map[string]SCIMGroupMember{}
		for rows.Next() {
			var member SCIMGroupMember
			if err := rows.Scan(&member.UserID, &member.ExternalID); err != nil {
				rows.Close()
				return nil, err
			}
			byID[accountKey(member.UserID)] = member
			bySubject[member.ExternalID] = member
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		for _, value := range batch {
			member, ok := byID[accountKey(value)]
			if !ok {
				member = bySubject[value]
			}
			refs[value] = member
			if member.UserID != "" {
				refs[member.UserID] = member
			}
		}
	}
	result := make([]SCIMGroupMember, 0, len(values))
	seen := map[string]bool{}
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		member := refs[value]
		if member.UserID == "" {
			if lenient {
				continue
			}
			return nil, fmt.Errorf("%w: %q", ErrSCIMMemberNotFound, value)
		}
		if !seen[member.UserID] {
			seen[member.UserID] = true
			result = append(result, member)
		}
	}
	return result, nil
}

func (s *SQLiteStore) resolveSCIMMembers(ctx context.Context, ws string, values []string, lenient bool) ([]string, error) {
	members, err := s.ResolveSCIMMembers(ctx, ws, values, lenient)
	if err != nil {
		return nil, err
	}
	ids := make([]string, len(members))
	for i, m := range members {
		ids[i] = m.UserID
	}
	return ids, nil
}

// ReplaceSCIMGroupMembers sets a group's complete member list (PUT, or a
// PATCH replace of members). Members already in the group keep their
// membership timestamp, so re-sending the same list does not change which
// role group is the latest for anyone.
func (s *SQLiteStore) ReplaceSCIMGroupMembers(ctx context.Context, workspaceID, id string, userIDs []string) (SCIMGroup, error) {
	group, _, err := s.EditSCIMGroup(ctx, workspaceID, id, SCIMGroupMemberEdit{Replace: true, Add: userIDs})
	return group, err
}

// PatchSCIMGroupMembers adds and removes members in one step. Adding a
// current member or removing a non-member changes nothing; removing an
// unknown user is ignored.
func (s *SQLiteStore) PatchSCIMGroupMembers(ctx context.Context, workspaceID, id string, add, remove []string) (SCIMGroup, error) {
	group, _, err := s.EditSCIMGroup(ctx, workspaceID, id, SCIMGroupMemberEdit{Add: add, Remove: remove})
	return group, err
}

func (s *SQLiteStore) applySCIMGroupMembers(ctx context.Context, workspaceID string, group SCIMGroup, edit SCIMGroupMemberEdit, update *SCIMGroup) (SCIMGroup, SCIMGroupChanges, error) {
	add, err := s.resolveSCIMMembers(ctx, workspaceID, edit.Add, false)
	if err != nil {
		return SCIMGroup{}, SCIMGroupChanges{}, err
	}
	var remove []string
	if !edit.Replace {
		remove, err = s.resolveSCIMMembers(ctx, workspaceID, edit.Remove, true)
		if err != nil {
			return SCIMGroup{}, SCIMGroupChanges{}, err
		}
	}
	changes, err := s.writeSCIMGroup(ctx, workspaceID, group.ID, add, remove, update, edit.Replace, false, nil)
	if err != nil {
		return SCIMGroup{}, SCIMGroupChanges{}, err
	}
	updated, err := s.SCIMGroup(context.WithoutCancel(ctx), workspaceID, group.ID)
	return updated, changes, err
}

// SyncSCIMGroupTeam mirrors a mapped IdP group into Flow team membership.
// Memberships introduced by SCIM are tracked separately so removing a user
// from the IdP group does not remove a manually managed team membership.
func (s *SQLiteStore) SyncSCIMGroupTeam(ctx context.Context, workspaceID, groupID, teamID string) error {
	_, err := s.SyncSCIMGroupTeamChanges(ctx, workspaceID, groupID, teamID)
	return err
}

// SyncSCIMGroupTeamChanges is SyncSCIMGroupTeam that also returns the team
// memberships it added (origin scim) and removed, for the audit log. It only
// removes memberships SCIM added itself (managed), and never a team owner.
// Whoever it removes gives up the team's issues as after any other removal; a
// failure there returns the changes too, which are committed by then.
func (s *SQLiteStore) SyncSCIMGroupTeamChanges(ctx context.Context, workspaceID, groupID, teamID string) ([]domain.TeamMemberChange, error) {
	teamID, groupID = strings.TrimSpace(teamID), strings.TrimSpace(groupID)
	if workspaceID == "" || groupID == "" || teamID == "" {
		return nil, nil
	}
	var canonical string
	if err := s.db.QueryRowContext(ctx, "SELECT id FROM scim_groups WHERE workspace_id=? AND (id=? OR "+s.scimExactEquals("external_id")+") ORDER BY CASE WHEN id=? THEN 0 ELSE 1 END LIMIT 1", workspaceID, groupID, groupID, groupID).Scan(&canonical); err != nil {
		return nil, err
	}
	groupID = canonical
	nextMembers, previous, err := scimTeamSelection(ctx, s.db, workspaceID, teamID, groupID)
	if err != nil {
		return nil, err
	}
	// Looked up before anything is removed: the cleanup needs the workspace,
	// which may have been created on another server.
	data, _, ok := s.currentWorkspaceByID(ctx, workspaceID)
	if !ok {
		return nil, ErrAuthForbidden
	}
	teamKey := ""
	if index := slices.IndexFunc(data.Teams, func(team domain.Team) bool { return team.ID == teamID }); index >= 0 {
		teamKey = data.Teams[index].Key
	}
	changes := []domain.TeamMemberChange{}
	var workspaceKey string
	var chain, descendants []string
	stamp := formatStoredTime(time.Now())
	needCleanup := errors.New("team removal requires issue cleanup")
	err = s.membershipWrite(ctx, func(ctx context.Context, tx *sqlTx) error {
		workspaceKey = ""
		changes = changes[:0]
		users := sortedKeys(nextMembers)
		joining := len(users)
		leaving := false
		for id := range previous {
			if !nextMembers[id] {
				users = append(users, id)
				leaving = true
			}
		}
		if leaving && s.BoundedMetadataEnabled() && !InColdFacade(ctx) {
			return needCleanup
		}
		if chain == nil {
			chain = []string{teamID}
			if len(nextMembers) > 0 {
				chain = teamChain(data.TeamSettings, teamID)
			}
			if leaving {
				descendants = descendantTeamIDs(&data, teamID)
				slices.Sort(descendants)
			}
		}
		lock := ""
		if tx.dialect == "sqlite" {
			if err := tx.lockSQLiteOAuthWriter(ctx); err != nil {
				return err
			}
		} else {
			if _, err := lockTeamAccounts(ctx, tx, users[:joining]); err != nil {
				return err
			}
			lock = " FOR UPDATE"
		}
		// Group edits take this row before the workspace memberships too.
		var locked string
		if err := tx.QueryRowContext(ctx, "SELECT id FROM scim_groups WHERE workspace_id=? AND id=?"+lock, workspaceID, groupID).Scan(&locked); err != nil {
			return err
		}
		current, prior, err := scimTeamSelection(ctx, tx, workspaceID, teamID, groupID)
		if err != nil {
			return err
		}
		if !maps.Equal(current, nextMembers) || !maps.Equal(prior, previous) {
			nextMembers, previous = current, prior
			chain, descendants = nil, nil
			return ErrConcurrentWrite
		}
		slices.Sort(users)
		members := make(map[string]string, len(nextMembers))
		for batch := range slices.Chunk(users, 500) {
			clause, args := bindList("user_id", batch)
			rows, err := tx.QueryContext(ctx, `SELECT user_id,role FROM workspace_memberships WHERE workspace_id=? AND `+clause+` ORDER BY `+rowLockOrder(tx.dialect, "user_id")+lock, append([]any{workspaceID}, args...)...)
			if err != nil {
				return err
			}
			for rows.Next() {
				var id, role string
				if err := rows.Scan(&id, &role); err != nil {
					rows.Close()
					return err
				}
				members[id] = role
			}
			if err := rows.Close(); err != nil {
				return err
			}
			if err := rows.Err(); err != nil {
				return err
			}
		}
		teams := slices.Clone(chain)
		slices.Sort(teams)
		lockedTeams := append(slices.Clone(teams), descendants...)
		slices.Sort(lockedTeams)
		type membership struct{ team, user string }
		roles := make(map[membership]string, len(users))
		// Keep team_id first even when users span more than one batch.
		width := min(500, len(lockedTeams))
		if len(users) > 500 {
			width = 1
		}
		directoryOrigin := make(map[string]bool, len(users))
		for teamBatch := range slices.Chunk(lockedTeams, width) {
			filter, ids := bindList("m.team_id", teamBatch)
			for batch := range slices.Chunk(users, 500) {
				clause, people := bindList("m.user_id", batch)
				args := append([]any{workspaceID}, ids...)
				rows, err := tx.QueryContext(ctx, "SELECT m.team_id,m.user_id,m.role,m.origin FROM team_memberships m WHERE m.workspace_id=? AND "+filter+" AND "+clause+" ORDER BY "+rowLockOrder(tx.dialect, "m.team_id,m.user_id")+lock, append(args, people...)...)
				if err != nil {
					return err
				}
				for rows.Next() {
					var team, id, role, origin string
					if err := rows.Scan(&team, &id, &role, &origin); err != nil {
						rows.Close()
						return err
					}
					roles[membership{team, id}] = role
					if team == teamID && origin == domain.TeamMemberOriginSCIM {
						directoryOrigin[id] = true
					}
				}
				if err := rows.Close(); err != nil {
					return err
				}
				if err := rows.Err(); err != nil {
					return err
				}
			}
		}
		if err := tx.QueryRowContext(ctx, "SELECT workspace_key FROM workspace_states WHERE workspace_id=?"+s.documentBodyReadLock(), workspaceID).Scan(&workspaceKey); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrAuthForbidden
			}
			return err
		}
		if leaving {
			tree, err := s.lockSCIMTeamTree(ctx, tx, workspaceKey)
			if err != nil {
				return err
			}
			stored := descendantTeamIDs(&tree, teamID)
			slices.Sort(stored)
			parents := chain
			if len(nextMembers) > 0 {
				parents = teamChain(tree.TeamSettings, teamID)
			}
			if !slices.Equal(stored, descendants) || !slices.Equal(parents, chain) {
				descendants, chain = stored, parents
				return ErrConcurrentWrite
			}
		} else if len(nextMembers) != 0 {
			settings, err := s.lockTeamParentLinks(ctx, tx, workspaceKey, data.TeamSettings, chain)
			if err != nil {
				return err
			}
			if stored := teamChain(settings, teamID); !slices.Equal(stored, chain) {
				chain = stored
				return ErrConcurrentWrite
			}
		}
		// A manual row stays unmanaged unless another group manages it.
		var check []string
		for _, id := range users {
			if members[id] == "app" {
				continue
			}
			if nextMembers[id] {
				if roles[membership{teamID, id}] != "" && !directoryOrigin[id] && !previous[id] {
					check = append(check, id)
				}
			} else if (previous[id] || directoryOrigin[id]) && roles[membership{teamID, id}] == "member" {
				check = append(check, id)
			}
		}
		others, err := otherSCIMTeamGroups(ctx, tx, workspaceID, teamID, groupID, check)
		if err != nil {
			return err
		}
		desired := make(map[string]bool, len(nextMembers))
		var removed []string
		for _, id := range users {
			role := roles[membership{teamID, id}]
			if members[id] == "app" {
				continue
			}
			if nextMembers[id] {
				if role != "" || members[id] != "" {
					desired[id] = role == "" || directoryOrigin[id] || previous[id] || others[id]
				}
				continue
			}
			if _, held := others[id]; held || (!previous[id] && !directoryOrigin[id]) || role != "member" {
				continue
			}
			if domain.InheritsParentTeams(members[id]) && slices.ContainsFunc(descendants, func(child string) bool { return roles[membership{child, id}] != "" }) {
				// Keep a reminder for the next sync. Only the directory
				// origin on the locked team row permits later cleanup.
				desired[id] = false
				continue
			}
			removed = append(removed, id)
		}
		if err := writeSCIMTeamMappings(ctx, tx, workspaceID, teamID, groupID, stamp, users, previous, desired); err != nil {
			return err
		}
		// Only the linked team is managed by this mapping. Parent rows
		// inherit the origin and remain when the user leaves the group.
		for _, team := range teams {
			key := ""
			if i := slices.IndexFunc(data.Teams, func(t domain.Team) bool { return t.ID == team }); i >= 0 {
				key = data.Teams[i].Key
			}
			for _, id := range users {
				if !nextMembers[id] || members[id] == "" || members[id] == "app" || roles[membership{team, id}] != "" || team != teamID && !domain.InheritsParentTeams(members[id]) {
					continue
				}
				changes = append(changes, domain.TeamMemberChange{TeamID: team, TeamKey: key, UserID: id, Action: domain.TeamMemberAdded, RoleAfter: "member", Origin: domain.TeamMemberOriginSCIM, Inherited: team != teamID})
			}
		}
		// Team writes move the access epoch. Finish all selection and
		// mapping work first, then write only the locked IDs in key order.
		for start := 0; start < len(changes); {
			team := changes[start].TeamID
			ids := make([]string, 0, 500)
			for start < len(changes) && changes[start].TeamID == team && len(ids) < 500 {
				ids = append(ids, changes[start].UserID)
				start++
			}
			clause, args := bindList("user_id", ids)
			result, err := tx.ExecContext(ctx, "INSERT INTO team_memberships(workspace_id,team_id,user_id,role,joined_at,origin) SELECT workspace_id,? AS team_id,user_id,'member' AS role,? AS joined_at,? AS origin FROM workspace_memberships WHERE workspace_id=? AND "+clause+" ORDER BY "+rowLockOrder(tx.dialect, "user_id")+" ON CONFLICT(workspace_id,team_id,user_id) DO NOTHING", append([]any{team, stamp, domain.TeamMemberOriginSCIM, workspaceID}, args...)...)
			if err := checkSCIMTeamPage(result, err, len(ids)); err != nil {
				return err
			}
		}
		for batch := range slices.Chunk(removed, 500) {
			clause, args := bindList("user_id", batch)
			result, err := tx.ExecContext(ctx, "DELETE FROM team_memberships WHERE workspace_id=? AND team_id=? AND role='member' AND "+clause, append([]any{workspaceID, teamID}, args...)...)
			if err := checkSCIMTeamPage(result, err, len(batch)); err != nil {
				return err
			}
			for _, id := range batch {
				changes = append(changes, domain.TeamMemberChange{TeamID: teamID, TeamKey: teamKey, UserID: id, Action: domain.TeamMemberRemoved, RoleBefore: "member", Origin: domain.TeamMemberOriginSCIM})
			}
		}
		return nil
	})
	if errors.Is(err, needCleanup) {
		// Admit issue cleanup outside the transaction, including when a
		// refreshed group selection introduced the first removal.
		err = s.withColdMetadataRead(WithColdWork(ctx, "team member cleanup"), func(ctx context.Context, _ *SQLiteStore) error {
			var err error
			changes, err = s.SyncSCIMGroupTeamChanges(ctx, workspaceID, groupID, teamID)
			return err
		})
		return changes, err
	}
	if err != nil {
		return nil, err
	}
	slices.SortFunc(changes, func(a, b domain.TeamMemberChange) int {
		return strings.Compare(a.Action+"\x00"+a.UserID, b.Action+"\x00"+b.UserID)
	})
	// A peer may have renamed the workspace since the initial lookup.
	if !s.HasWorkspace(workspaceKey) && slices.ContainsFunc(changes, func(c domain.TeamMemberChange) bool { return c.Action == domain.TeamMemberRemoved }) {
		if err := s.ReloadWorkspace(ctx, workspaceKey); err != nil {
			return changes, err
		}
	}
	var failures []error
	for _, change := range changes {
		if change.Action != domain.TeamMemberRemoved {
			continue
		}
		// The memberships are gone and a repeated sync finds nothing to remove,
		// so one person's failure does not end the cleanup of the others.
		if err := s.cleanupTeamMemberData(ctx, workspaceKey, teamID, change.UserID); err != nil {
			failures = append(failures, err)
			if ctx.Err() != nil {
				break
			}
		}
	}
	return changes, errors.Join(failures...)
}

const scimGroupRoleSQL = "SELECT g.role FROM scim_group_memberships m JOIN scim_groups g ON g.id=m.group_id AND g.workspace_id=m.workspace_id WHERE "
const scimGroupRoleOrder = " AND g.role<>'' ORDER BY m.updated_at DESC,g.updated_at DESC,g.id DESC LIMIT 1"

func scimEffectiveRole(ctx context.Context, tx *sqlTx, workspaceID, userID, direct string) (string, error) {
	var role string
	err := tx.QueryRowContext(ctx, scimGroupRoleSQL+"m.workspace_id=? AND m.user_id=?"+scimGroupRoleOrder, workspaceID, userID).Scan(&role)
	if errors.Is(err, sql.ErrNoRows) {
		return direct, nil
	}
	return role, err
}

// SCIMUsersByID reads only accounts whose role changed for the audit log.
func (s *SQLiteStore) SCIMUsersByID(ctx context.Context, ws string, ids []string) (map[string]SCIMUser, error) {
	users := map[string]SCIMUser{}
	for batch := range slices.Chunk(ids, 500) {
		clause, args := bindList("u.id", batch)
		rows, err := s.db.QueryContext(ctx, "SELECT "+scimUserColumns+scimUserFrom+" AND "+clause, append([]any{ws, ws}, args...)...)
		if err != nil {
			return users, err
		}
		for rows.Next() {
			item, err := scanSCIMUser(rows)
			if err != nil {
				rows.Close()
				return users, err
			}
			users[item.User.ID] = item
		}
		if err := rows.Close(); err != nil {
			return users, err
		}
		if err := rows.Err(); err != nil {
			return users, err
		}
	}
	return users, nil
}

// Include administrators retained after leaving a role group.
func scimAdministrators(ctx context.Context, reader metadataReader, workspaceID string) ([]string, error) {
	return queryStrings(ctx, reader, `SELECT m.user_id FROM workspace_memberships m
 WHERE m.workspace_id=? AND m.status='active' AND m.role IN ('owner','admin')
 AND EXISTS (SELECT 1 FROM auth_identities i WHERE i.provider='scim' AND i.issuer=m.workspace_id AND i.user_id=m.user_id)
 ORDER BY m.user_id`, workspaceID)
}
