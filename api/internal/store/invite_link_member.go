package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// InviteLinkRole returns the role an invite link gives a person without a
// membership. A guest in the company directory stays a guest. A directory
// member who left or was deleted there needs a new invitation from the directory first.
func (s *SQLiteStore) InviteLinkRole(ctx context.Context, workspaceID, userID string) (string, error) {
	return s.inviteLinkRole(ctx, s.db, workspaceID, userID)
}

type rowReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func (s *SQLiteStore) inviteLinkRole(ctx context.Context, q rowReader, workspaceID, userID string) (string, error) {
	// A deleted directory account keeps its identity under another provider.
	var direct sql.NullString
	var departed, invited bool
	err := q.QueryRowContext(ctx, `SELECT (SELECT m.role FROM scim_user_roles m WHERE m.workspace_id=i.issuer AND m.user_id=i.user_id),
		CASE WHEN i.provider=? OR EXISTS(SELECT 1 FROM workspace_departures d WHERE d.workspace_id=i.issuer AND d.user_id=i.user_id) THEN 1 ELSE 0 END,
		EXISTS(SELECT 1 FROM workspace_invitations v JOIN auth_users u ON lower(u.email)=lower(v.email) WHERE v.workspace_id=i.issuer AND u.id=i.user_id AND v.status='pending' AND v.expires_at>?)
		FROM auth_identities i WHERE i.user_id=? AND i.issuer=? AND i.provider IN ('scim',?)
		AND EXISTS(SELECT 1 FROM scim_tokens t WHERE t.workspace_id=i.issuer AND t.revoked_at IS NULL) ORDER BY i.provider LIMIT 1`,
		scimDeletedProvider, formatStoredTime(time.Now()), userID, workspaceID, scimDeletedProvider).Scan(&direct, &departed, &invited)
	if errors.Is(err, sql.ErrNoRows) {
		return "member", nil
	}
	if err != nil {
		return "", err
	}
	var enabled sql.NullBool
	err = q.QueryRowContext(ctx, `SELECT r.data FROM workspace_metadata_records r JOIN workspace_states w ON w.workspace_key=r.workspace_key
		WHERE w.workspace_id=? AND r.field='workspaceSettings' AND r.record_key='scimEnabled'`, workspaceID).Scan(&enabled)
	if errors.Is(err, sql.ErrNoRows) {
		err = q.QueryRowContext(ctx, "SELECT "+s.jsonText("data", "workspaceSettings.scimEnabled")+" FROM workspace_states WHERE workspace_id=?", workspaceID).Scan(&enabled)
	}
	if err != nil {
		return "", err
	}
	if !enabled.Bool {
		return "member", nil
	}
	if departed && !invited {
		return "", ErrAuthForbidden
	}
	role, err := scimEffectiveRole(ctx, q, workspaceID, userID, direct.String)
	if err != nil {
		return "", err
	}
	if role != "guest" {
		role = "member"
	}
	return role, nil
}

// AddInviteLinkMember stores the membership of a person who joined with an
// invite link. A person who already has one keeps it.
func (s *SQLiteStore) AddInviteLinkMember(ctx context.Context, workspaceID, userID string) (role string, added bool, err error) {
	err = s.membershipWrite(ctx, func(ctx context.Context, tx *sqlTx) error {
		role, added = "", false
		if err := lockLiveProviderAccount(ctx, tx, userID); err != nil {
			return err
		}
		if err := s.refuseErasedMember(ctx, tx, workspaceID, userID); err != nil {
			return err
		}
		var status string
		err := tx.QueryRowContext(ctx, "SELECT role,status FROM workspace_memberships WHERE workspace_id=? AND user_id=?"+s.documentBodyReadLock(), workspaceID, userID).Scan(&role, &status)
		if err == nil && status != "active" {
			return ErrAuthForbidden
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if role, err = s.inviteLinkRole(ctx, tx, workspaceID, userID); err != nil {
			return err
		}
		now := formatStoredTime(time.Now())
		result, err := tx.ExecContext(ctx, `INSERT INTO workspace_memberships(workspace_id,user_id,role,status,joined_at,last_seen_at) VALUES(?,?,?,?,?,?) ON CONFLICT(workspace_id,user_id) DO NOTHING`, workspaceID, userID, role, "active", now, now)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return ErrConcurrentWrite
		}
		added = true
		return nil
	})
	if err != nil {
		return "", false, err
	}
	return role, added, nil
}
