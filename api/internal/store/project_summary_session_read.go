package store

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"flow/api/internal/domain"
)

// A summary account belongs to the preparation transaction only. Defer the
// profile comparison until after session policy and root shape validation.
type summaryAccount struct {
	tx   *sqlTx
	user domain.User
}

func (f *projectResourceFence) checkPreparedAccount(ctx context.Context, a *smallRecordAttempt, actor domain.User) error {
	account := f.summaryAccount
	f.summaryAccount = nil
	if account == nil || account.tx != a.tx {
		return a.checkSummaryAccount(ctx, actor, "")
	}
	if account.user.Deleted {
		return ErrAuthForbidden
	}
	if !resourceWireEqual(account.user, actor) {
		return ErrResourceAccessChanged
	}
	return nil
}

// The summary preparation snapshot pins all three primary-key lookups.
// Do not use this for the write fence, which must check the live session.
func (f *projectResourceFence) summarySession(ctx context.Context, a *smallRecordAttempt, token, actor string) (SessionAuthentication, string, error) {
	var auth SessionAuthentication
	var verified, email, emailVerified, deleted sql.NullString
	var user domain.User
	var owner, expiry, created string
	var active int
	err := a.tx.QueryRowContext(ctx, `SELECT s.user_id,s.expires_at,u.active,s.created_at,
  COALESCE(p.provider,'legacy'),COALESCE(p.issuer,''),p.mfa_verified_at,
  u.id,u.email,u.name,u.display_name,u.avatar_url,u.email_verified_at,u.deleted_at
  FROM auth_sessions s JOIN auth_users u ON u.id=s.user_id
  LEFT JOIN auth_session_security p ON p.token_hash=s.token_hash
  WHERE s.token_hash=?`, tokenHash(token)).Scan(&owner, &expiry, &active, &created, &auth.Provider, &auth.Issuer, &verified,
		&user.ID, &email, &user.Name, &user.DisplayName, &user.AvatarURL, &emailVerified, &deleted)
	if errors.Is(err, sql.ErrNoRows) {
		return auth, "", ErrAuthForbidden
	}
	if err != nil {
		return auth, "", err
	}
	expires, err := time.Parse(time.RFC3339Nano, expiry)
	if err != nil || time.Now().After(expires) || active != 1 || owner != actor {
		return auth, "", ErrAuthForbidden
	}
	if verified.Valid {
		if at, err := time.Parse(time.RFC3339Nano, verified.String); err == nil {
			auth.MFAVerifiedAt = &at
		}
	}
	if a.tx.repeatableRead || a.tx.dialect == "sqlite" {
		user.Email, user.EmailVerified, user.Active, user.Deleted = email.String, emailVerified.Valid, true, deleted.Valid
		f.summaryAccount = &summaryAccount{tx: a.tx, user: user}
	}
	return auth, created, nil
}
