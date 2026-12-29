package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"
	"time"

	"flow/api/internal/telemetry"
)

func (s *SQLiteStore) createSessionSecuritySchema(ctx context.Context) error {
	idType := "TEXT"
	if s.dialect == "mysql" {
		idType = "VARCHAR(191)"
	}
	_, err := s.db.ExecContext(ctx, fmt.Sprintf(`CREATE TABLE IF NOT EXISTS auth_session_security (
		token_hash %s PRIMARY KEY, provider VARCHAR(191) NOT NULL, issuer VARCHAR(2048) NOT NULL,
		mfa_verified_at VARCHAR(40), FOREIGN KEY(token_hash) REFERENCES auth_sessions(token_hash) ON DELETE CASCADE
	)`, idType))
	return err
}

type SessionAuthentication struct {
	Provider      string
	Issuer        string
	MFAVerifiedAt *time.Time
}

func (s *SQLiteStore) SetSessionAuthentication(ctx context.Context, token, provider, issuer string, mfa bool) error {
	var verified any
	if mfa {
		verified = formatStoredTime(time.Now())
	}
	return s.membershipWrite(ctx, func(ctx context.Context, tx *sqlTx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO auth_session_security(token_hash,provider,issuer,mfa_verified_at) VALUES(?,?,?,?) ON CONFLICT(token_hash) DO UPDATE SET provider=excluded.provider,issuer=excluded.issuer,mfa_verified_at=excluded.mfa_verified_at`, tokenHash(token), provider, issuer, verified)
		return err
	})
}

func (s *SQLiteStore) SessionAuthentication(ctx context.Context, token string) (SessionAuthentication, error) {
	result := SessionAuthentication{Provider: "legacy"}
	var date sql.NullString
	err := scanPresenceRow(s.db.withCriticalReads(ctx), s.db, telemetry.PresenceSessionSecurity, `SELECT provider,issuer,mfa_verified_at FROM auth_session_security WHERE token_hash=?`, []any{tokenHash(token)}, &result.Provider, &result.Issuer, &date)
	if err == sql.ErrNoRows {
		return result, nil
	}
	if err != nil {
		return result, err
	}
	result.MFAVerifiedAt = parseOptionalTime(date.String)
	return result, nil
}

// EnforceReadSession checks age first. Document reads also need the role
// between age and sign-in policy. Issue reads already evaluated membership.
func (s *SQLiteStore) EnforceReadSession(ctx context.Context, token string, days int, workspaceID, userID string, readRole bool) (auth SessionAuthentication, role, status string, err error) {
	if s.dialect != "sqlite" {
		return s.enforceJoinedReadSession(ctx, token, days, workspaceID, userID, readRole)
	}
	err = s.EnforceSessionDuration(ctx, token, days)
	if err == nil && readRole {
		role, status, err = s.WorkspaceRole(ctx, workspaceID, userID)
		if errors.Is(err, ErrAuthForbidden) {
			err = nil
		}
	}
	if err == nil && (!readRole || status == "active") {
		auth, err = s.SessionAuthentication(ctx, token)
	}
	return
}

func (s *SQLiteStore) enforceJoinedReadSession(ctx context.Context, token string, days int, workspaceID, userID string, readRole bool) (SessionAuthentication, string, string, error) {
	var auth SessionAuthentication
	if token == "" || days < 1 {
		return auth, "", "", ErrAuthInvalid
	}
	var created string
	var date, role, status sql.NullString
	query := `SELECT s.created_at,COALESCE(p.provider,'legacy'),COALESCE(p.issuer,''),p.mfa_verified_at`
	dest := []any{&created, &auth.Provider, &auth.Issuer, &date}
	var args []any
	join := ""
	if readRole {
		query += ",m.role,m.status"
		join, args = streamWorkspaceQuery(ctx, " LEFT JOIN workspace_memberships m ON m.workspace_id=? AND m.user_id=?", workspaceID, userID)
		dest = append(dest, &role, &status)
	}
	query += " FROM auth_sessions s LEFT JOIN auth_session_security p ON p.token_hash=s.token_hash" + join + " WHERE s.token_hash=?"
	args = append(args, tokenHash(token))
	critical := s.db.withCriticalReads(ctx)
	var err error
	if readRole {
		err = s.db.scanAuthorizationRow(critical, s.db, telemetry.AuthorizationWorkspaceRole, telemetry.PresenceWorkspaceRole, query, args, dest...)
	} else {
		err = scanPresenceRow(critical, s.db, telemetry.PresenceSessionDuration, query, args, dest...)
	}
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrAuthInvalid
	}
	if err == nil && sessionDurationNow(ctx).After(sessionDurationEnd(created, days)) {
		err = s.enforceSessionAge(ctx, token, ErrAuthExpired)
	}
	auth.MFAVerifiedAt = parseOptionalTime(date.String)
	return auth, role.String, status.String, err
}

// SessionCreatedAt is when the browser session was issued by a sign-in.
func (s *SQLiteStore) SessionCreatedAt(ctx context.Context, token string) (time.Time, error) {
	var raw string
	if err := s.db.QueryRowContext(ctx, `SELECT created_at FROM auth_sessions WHERE token_hash=?`, tokenHash(token)).Scan(&raw); err != nil {
		return time.Time{}, err
	}
	return time.Parse(time.RFC3339Nano, raw)
}

type sessionDurationClockKey struct{}

// WithSessionDurationClockForTesting controls only the age comparisons in
// one request. The stored timestamps and the database clock stay unchanged.
func WithSessionDurationClockForTesting(ctx context.Context, now func() time.Time) context.Context {
	return context.WithValue(ctx, sessionDurationClockKey{}, now)
}

func sessionDurationNow(ctx context.Context) time.Time {
	if testing.Testing() {
		if now, ok := ctx.Value(sessionDurationClockKey{}).(func() time.Time); ok {
			return now()
		}
	}
	return time.Now()
}

// BackdateSessionForTesting makes a session, and the second-factor
// verification it carries, older by age.
func (s *SQLiteStore) BackdateSessionForTesting(ctx context.Context, token string, age time.Duration) error {
	if !testing.Testing() {
		return sql.ErrConnDone
	}
	hash := tokenHash(token)
	var created string
	if err := s.db.QueryRowContext(ctx, `SELECT created_at FROM auth_sessions WHERE token_hash=?`, hash).Scan(&created); err != nil {
		return err
	}
	parsed, err := time.Parse(time.RFC3339Nano, created)
	if err != nil {
		return err
	}
	if _, err = s.db.ExecContext(ctx, `UPDATE auth_sessions SET created_at=? WHERE token_hash=?`, formatStoredTime(parsed.Add(-age)), hash); err != nil {
		return err
	}
	var verified sql.NullString
	if err = s.db.QueryRowContext(ctx, `SELECT mfa_verified_at FROM auth_session_security WHERE token_hash=?`, hash).Scan(&verified); err == sql.ErrNoRows || !verified.Valid {
		return nil
	} else if err != nil {
		return err
	}
	parsed, err = time.Parse(time.RFC3339Nano, verified.String)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `UPDATE auth_session_security SET mfa_verified_at=? WHERE token_hash=?`, formatStoredTime(parsed.Add(-age)), hash)
	return err
}

func accountMFAPrefix(userID string) string {
	return "mfa:" + tokenHash(userID) + ":"
}

// StartAccountMFA records a five-minute account challenge. Only the latest is kept.
func (s *SQLiteStore) StartAccountMFA(ctx context.Context, userID, sessionHash, challenge string) error {
	if sessionHash == "" {
		return ErrAuthInvalid
	}
	return s.membershipWrite(ctx, func(ctx context.Context, tx *sqlTx) error {
		if tx.dialect == "sqlite" {
			if err := tx.lockSQLiteOAuthWriter(ctx); err != nil {
				return err
			}
		} else if err := lockMembershipAccount(ctx, tx, userID); err != nil {
			return err
		}
		// The account lock serializes starts. Look up the previous challenge
		// in this account's primary key range, then delete by exact key.
		// The suffix is a lowercase hexadecimal digest.
		prefix := accountMFAPrefix(userID)
		var previous string
		err := tx.QueryRowContext(ctx, "SELECT token_hash FROM auth_tokens WHERE token_hash>=? AND token_hash<? AND user_id=? AND kind='mfa' LIMIT 1", prefix, prefix+"g", userID).Scan(&previous)
		if err == nil {
			_, err = tx.ExecContext(ctx, "DELETE FROM auth_tokens WHERE token_hash=? AND user_id=? AND kind='mfa'", previous, userID)
		}
		if err != nil && err != sql.ErrNoRows {
			return err
		}
		now := time.Now()
		_, err = tx.ExecContext(ctx, "INSERT INTO auth_tokens(token_hash,user_id,kind,expires_at,created_at) VALUES(?,?,'mfa',?,?)", prefix+tokenHash(sessionHash+challenge), userID, formatStoredTime(now.Add(5*time.Minute)), formatStoredTime(now))
		return err
	})
}

// ConsumeAccountMFA accepts the issued state once, in the session that started it.
func (s *SQLiteStore) ConsumeAccountMFA(ctx context.Context, userID, sessionHash, challenge string) (bool, error) {
	hash := accountMFAPrefix(userID) + tokenHash(sessionHash+challenge)
	result, err := s.db.ExecContext(ctx, "DELETE FROM auth_tokens WHERE token_hash=? AND user_id=? AND kind='mfa' AND expires_at>?", hash, userID, formatStoredTime(time.Now()))
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n == 1, err
}
