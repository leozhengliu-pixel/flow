package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// InviteLinkRole returns the role an invite link gives a person without a
// membership. The company directory keeps its guests, and only the directory
// brings back a person it removed.
func (s *SQLiteStore) InviteLinkRole(ctx context.Context, workspaceID, userID string) (string, error) {
	return s.inviteLinkRole(ctx, s.db, workspaceID, userID)
}

type rowReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func (s *SQLiteStore) inviteLinkRole(ctx context.Context, q rowReader, workspaceID, userID string) (string, error) {
	var direct string
	var departed bool
	err := q.QueryRowContext(ctx, `SELECT m.role,EXISTS(SELECT 1 FROM workspace_departures d WHERE d.workspace_id=m.workspace_id AND d.user_id=m.user_id)
		FROM scim_user_roles m WHERE m.workspace_id=? AND m.user_id=? AND `+scimManagedMemberSQL, workspaceID, userID).Scan(&direct, &departed)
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
	if departed {
		return "", ErrAuthForbidden
	}
	role, err := scimEffectiveRole(ctx, q, workspaceID, userID, direct)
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
