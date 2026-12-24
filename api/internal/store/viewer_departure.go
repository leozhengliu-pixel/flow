package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"

	"flow/api/internal/domain"
)

// replaceDepartingViewerTx runs before the membership change. Lock the
// account, membership and any teams to be removed before the workspace.
// Concurrent departures choose successors in workspace lock order.
func (s *SQLiteStore) replaceDepartingViewerTx(ctx context.Context, tx *sqlTx, workspaceID, userID string, removeTeams bool) (string, error) {
	if err := tx.lockSQLiteOAuthWriter(ctx); err != nil {
		return "", err
	}
	lock := ""
	if tx.dialect != "sqlite" {
		lock = " FOR UPDATE"
		if err := lockRows(ctx, tx, `SELECT id FROM auth_users WHERE id=? FOR UPDATE`, userID); err != nil {
			return "", err
		}
		if err := lockRows(ctx, tx, `SELECT user_id FROM workspace_memberships WHERE workspace_id=? AND user_id=? FOR UPDATE`, workspaceID, userID); err != nil {
			return "", err
		}
		if removeTeams {
			if err := lockDepartingTeams(ctx, tx, workspaceID, userID); err != nil {
				return "", err
			}
		}
	}
	work := &ResourceRead{store: s}
	defer work.Close()
	var workspace string
	var viewer sql.NullString
	var size int64
	err := tx.QueryRowContext(ctx, `SELECT workspace_key,`+s.jsonText("data", "viewer.id")+","+work.byteLength("data")+` FROM workspace_states WHERE workspace_id=?`+lock, workspaceID).Scan(&workspace, &viewer, &size)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil || viewer.String != userID {
		return "", err
	}
	next := domain.User{Active: true}
	var email, verified sql.NullString
	err = tx.QueryRowContext(ctx, `SELECT u.id,u.email,u.name,u.display_name,u.avatar_url,u.email_verified_at
		FROM workspace_memberships m JOIN auth_users u ON u.id=m.user_id
		WHERE m.workspace_id=? AND m.user_id<>? AND m.status='active' AND m.role IN ('owner','admin') AND u.active=1 AND u.deleted_at IS NULL
		ORDER BY CASE WHEN m.role='owner' THEN 0 ELSE 1 END,m.joined_at,m.user_id LIMIT 1`, workspaceID, userID).
		Scan(&next.ID, &email, &next.Name, &next.DisplayName, &next.AvatarURL, &verified)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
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
