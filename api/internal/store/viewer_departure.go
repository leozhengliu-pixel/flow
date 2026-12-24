package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"

	"flow/api/internal/domain"
)

// membershipWrite retries only the transaction. Each attempt reads the
// locked rows again. Callers publish the committed result once.
func (s *SQLiteStore) membershipWrite(ctx context.Context, write func(context.Context, *sqlTx) error) error {
	var unconfirmed error
	err := mutationAttempts(ctx, fullMutationAttempts, func(ctx context.Context) error {
		tx, err := s.db.BeginTx(ctx, s.recordTxOptions())
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if err := write(ctx, tx); err != nil {
			return err
		}
		err = tx.Commit()
		// Only a confirmed rollback may enter the retry loop after COMMIT.
		if err != nil && tx.commitStarted {
			unconfirmed = err
			return nil
		}
		return err
	}, nil)
	if unconfirmed != nil {
		return unconfirmed
	}
	return err
}

// A viewer change holds the membership rows and then the workspace row.
// Erasure also takes the content rows before updating the root version.
type lockedViewer struct {
	workspace, workspaceID, userID string
	viewer                         sql.NullString
	size                           int64
}

func (s *SQLiteStore) lockViewerTx(ctx context.Context, tx *sqlTx, workspaceID, userID string) (lockedViewer, error) {
	if err := s.lockMembershipsOf(ctx, tx, workspaceID, userID); err != nil {
		return lockedViewer{}, err
	}
	return s.lockViewerAfterMemberships(ctx, tx, workspaceID, userID)
}

func (s *SQLiteStore) lockViewerAfterMemberships(ctx context.Context, tx *sqlTx, workspaceID, userID string) (lockedViewer, error) {
	v := lockedViewer{workspaceID: workspaceID, userID: userID}
	lock := ""
	if tx.dialect != "sqlite" {
		lock = " FOR UPDATE"
	}
	work := &ResourceRead{store: s}
	err := tx.QueryRowContext(ctx, `SELECT workspace_key,`+s.jsonText("data", "viewer.id")+","+work.byteLength("data")+` FROM workspace_states WHERE workspace_id=?`+lock, workspaceID).Scan(&v.workspace, &v.viewer, &v.size)
	if errors.Is(err, sql.ErrNoRows) {
		return v, nil
	}
	return v, err
}

// Check for another active administrator under the workspace lock before
// changing a role, suspending a member or removing their membership.
func (v lockedViewer) requireOtherAdmin(ctx context.Context, tx *sqlTx) error {
	var last int
	err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM workspace_memberships m
 WHERE m.workspace_id=? AND m.user_id=? AND m.status='active' AND m.role IN ('owner','admin')
 AND NOT EXISTS (SELECT 1 FROM workspace_memberships a JOIN auth_users u ON u.id=a.user_id
 WHERE a.workspace_id=m.workspace_id AND a.user_id<>m.user_id AND a.status='active'
 AND a.role IN ('owner','admin') AND u.active=1 AND u.deleted_at IS NULL)`, v.workspaceID, v.userID).Scan(&last)
	if err != nil {
		return err
	}
	if last != 0 {
		return ErrLastAdmin
	}
	return nil
}

// Every active role change that can end an administrator's tenure checks
// for another administrator while holding the same row as departures.
func (s *SQLiteStore) prepareMemberRoleTx(ctx context.Context, tx *sqlTx, workspaceID, userID, role string, planned map[string]bool) (string, error) {
	if role == "guest" || role == "app" {
		return s.replaceDepartingViewerTx(ctx, tx, workspaceID, userID)
	}
	return "", s.prepareMemberReturn(ctx, tx, workspaceID, userID, role, planned)
}

func (s *SQLiteStore) replaceDepartingViewerTx(ctx context.Context, tx *sqlTx, workspaceID, userID string) (string, error) {
	v, err := s.lockViewerTx(ctx, tx, workspaceID, userID)
	if err != nil {
		return "", err
	}
	if err := v.requireOtherAdmin(ctx, tx); err != nil {
		return "", err
	}
	return s.replaceLockedViewer(ctx, tx, v)
}

func (s *SQLiteStore) replaceLockedViewer(ctx context.Context, tx *sqlTx, v lockedViewer) (string, error) {
	if v.workspace == "" || v.viewer.String != v.userID {
		return "", nil
	}
	workspace, workspaceID, userID, size := v.workspace, v.workspaceID, v.userID, v.size
	work := &ResourceRead{store: s}
	defer work.Close()
	next := domain.User{Active: true}
	var email, verified sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT u.id,u.email,u.name,u.display_name,u.avatar_url,u.email_verified_at
		FROM workspace_memberships m JOIN auth_users u ON u.id=m.user_id
		WHERE m.workspace_id=? AND m.user_id<>? AND m.status='active' AND m.role IN ('owner','admin') AND u.active=1 AND u.deleted_at IS NULL
		ORDER BY CASE WHEN m.role='owner' THEN 0 ELSE 1 END,m.joined_at,m.user_id LIMIT 1`, workspaceID, userID).
		Scan(&next.ID, &email, &next.Name, &next.DisplayName, &next.AvatarURL, &verified)
	if errors.Is(err, sql.ErrNoRows) {
		// Leave the slot empty until an eligible editor takes over.
		next = domain.User{}
	} else if err != nil {
		return "", err
	}
	next.Email, next.EmailVerified = email.String, verified.Valid
	raw, err := json.Marshal(next)
	if err != nil {
		return "", err
	}
	root, err := s.scanMetadataInlineRoot(ctx, tx, workspace, size)
	if err != nil {
		return "", err
	}
	defer root.Close()
	return workspace, s.writeStreamedMetadataRootPatch(ctx, tx, workspace, workspaceID, root, map[string]json.RawMessage{"viewer": raw}, work, true)
}

// Take the same primary key locks as a team edit. A lookup by user alone
// can lock a secondary index first on MySQL.
func lockDepartingTeams(ctx context.Context, tx *sqlTx, workspaceID, userID string) error {
	rows, err := tx.QueryContext(ctx, `SELECT team_id FROM team_memberships WHERE workspace_id=? AND user_id=? ORDER BY team_id`, workspaceID, userID)
	if err != nil {
		return err
	}
	defer rows.Close()
	var teams []string
	for rows.Next() {
		var team string
		if err := rows.Scan(&team); err != nil {
			return err
		}
		teams = append(teams, team)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, team := range teams {
		if err := lockRows(ctx, tx, `SELECT user_id FROM team_memberships WHERE workspace_id=? AND team_id=? AND user_id=? FOR UPDATE`, workspaceID, team, userID); err != nil {
			return err
		}
	}
	return nil
}

// reloadReplacedViewer installs a committed successor locally.
// Other servers follow the workspace's metadata revision.
func (s *SQLiteStore) reloadReplacedViewer(ctx context.Context, workspace string) {
	if workspace == "" {
		return
	}
	ctx = context.WithoutCancel(ctx)
	s.dropMetadataCache(ctx, workspace)
	if err := s.ReloadWorkspace(ctx, workspace); err != nil {
		slog.Warn("reload the workspace after its stored viewer left", "workspace", workspace, "error", err)
	}
}
