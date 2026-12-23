package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"

	"flow/api/internal/domain"
)

// The workspace root names one person as the workspace's viewer: the author
// of what the server writes on nobody's behalf (automations, webhooks).
// Callbacks run with the actor as their viewer; storing that made each edit
// by another person than the last one rewrite the root, and every server and
// client reload for it.

// keepStoredViewer returns the viewer a write stores: the stored one, not the
// actor its callback ran as. The callback's value stays when it is not the
// actor (the callback chose it), when it is the stored person's own current
// profile, when the actor is the server's own viewer (no sign-in), or when
// nobody usable is stored, which includes someone who is no longer an active
// member: they may have left before leaving replaced them, or through a
// server that does not.
func (s *SQLiteStore) keepStoredViewer(ctx context.Context, workspaceID string, stored, written domain.User) domain.User {
	actor, ok := actorFromContext(ctx)
	if !ok || written.ID != actor.ID || stored.ID == actor.ID || actor.ID == s.viewer.ID ||
		stored.ID == "" || stored.Deleted || !stored.Active || stored.ID == bootstrapViewer().ID {
		return written
	}
	if seen, ok := s.viewerMembers.Load(workspaceID); ok && seen == (viewerMember{stored.ID, false}) {
		return written
	}
	return stored
}

// viewerMember is whether a workspace's stored viewer was an active member
// when a writer last read its actor's role.
type viewerMember struct {
	userID string
	active bool
}

// viewerMemberColumn is that answer as a column of the statement that reads
// the actor's role before a write, so the check costs no statement. It takes
// the workspace and the stored viewer. The snapshot's own members are not
// kept up to date with sign-in.
const viewerMemberColumn = `(SELECT COUNT(*) FROM workspace_memberships vm JOIN auth_users vu ON vu.id=vm.user_id WHERE vm.workspace_id=? AND vm.user_id=? AND vm.status='active' AND vu.active=1 AND vu.deleted_at IS NULL)`

func (s *SQLiteStore) storedViewerID(workspaceID string) string {
	data, _, _ := s.workspaceByID(workspaceID)
	return data.Viewer.ID
}

func (s *SQLiteStore) noteViewerMember(workspaceID, viewerID string, count int) {
	if viewerID != "" {
		s.viewerMembers.Store(workspaceID, viewerMember{viewerID, count > 0})
	}
}

// keepStoredViewerImage is keepStoredViewer for a write's logical images. The
// caller owns the returned source.
func (s *SQLiteStore) keepStoredViewerImage(ctx context.Context, work *ResourceRead, before, target *metadataLogicalSource) (*metadataLogicalSource, error) {
	index, _, _ := metadataLogicalField("viewer")
	keep := false
	if _, ok := actorFromContext(ctx); ok && before.fields[index] != target.fields[index] {
		if err := work.reserve(ctx, before.fields[index].cost+target.fields[index].cost); err != nil {
			return nil, err
		}
		var viewers [2]domain.User
		for i, source := range []*metadataLogicalSource{before, target} {
			value, err := source.fields[index].Value(ctx, MetadataRecordPageMaxBytes)
			if err != nil {
				return nil, err
			}
			viewers[i] = value.Interface().(domain.User)
		}
		keep = viewers[0].ID != viewers[1].ID && s.keepStoredViewer(ctx, before.Stamp().workspaceID, viewers[0], viewers[1]).ID == viewers[0].ID
	}
	if !keep {
		return target, target.Retain()
	}
	return target.Transform(ctx, func(name string, node metadataLogicalNode) (metadataAggregateNode, bool, error) {
		if name == "viewer" {
			return metadataAggregateStoredNode{before.fields[index]}, true, nil
		}
		return metadataAggregateStoredNode{node}, false, nil
	})
}

// replaceDepartingViewerTx names a successor when userID, who is about to
// leave the workspace, is its stored viewer: the owner, else the active admin
// who joined first. It runs before the transaction's other statements, so its
// locks follow the global order: account, membership, team rows, then
// workspace row. The workspace row also serializes two people leaving at
// once. teams are the person's teams when the transaction deletes those rows
// (memberTeams). The returned key is set when the root changed; pass it to
// reloadReplacedViewer after commit.
func (s *SQLiteStore) replaceDepartingViewerTx(ctx context.Context, tx *sqlTx, workspaceID, userID string, teams []string) (string, error) {
	_, workspace, ok := s.workspaceByID(workspaceID)
	if !ok {
		return "", nil
	}
	if err := tx.lockSQLiteOAuthWriter(ctx); err != nil {
		return "", err
	}
	lock := ""
	if s.dialect != "sqlite" {
		lock = " FOR UPDATE"
	}
	var id string
	for _, row := range []struct {
		query string
		args  []any
	}{
		{`SELECT id FROM auth_users WHERE id=?`, []any{userID}},
		{`SELECT user_id FROM workspace_memberships WHERE workspace_id=? AND user_id=?`, []any{workspaceID, userID}},
	} {
		if err := tx.QueryRowContext(ctx, row.query+lock, row.args...).Scan(&id); errors.Is(err, sql.ErrNoRows) {
			return "", nil
		} else if err != nil {
			return "", err
		}
	}
	for _, team := range teams {
		// By primary key, like a change of the team's members. MySQL would
		// otherwise lock the person's index entry first and the row second.
		if err := tx.QueryRowContext(ctx, `SELECT user_id FROM team_memberships WHERE workspace_id=? AND team_id=? AND user_id=?`+lock, workspaceID, team, userID).Scan(&id); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return "", err
		}
	}
	var viewer sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT `+s.jsonText("data", "viewer.id")+` FROM workspace_states WHERE workspace_key=?`+lock, workspace).Scan(&viewer); err != nil {
		return "", err
	}
	if viewer.String != userID {
		return "", nil
	}
	next := domain.User{Active: true}
	var email, verified sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT u.id,u.email,u.name,u.display_name,u.avatar_url,u.email_verified_at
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
	return workspace, scaleWriteRoot(ctx, tx, workspace, map[string]json.RawMessage{"viewer": raw})
}

// memberTeams lists the teams of a person who is about to leave, in lock
// order. It reads before the transaction: a plain read inside it would fix
// what MySQL shows the successor query before the workspace row is locked.
func (s *SQLiteStore) memberTeams(ctx context.Context, workspaceID, userID string) ([]string, error) {
	members, err := s.ListTeamMembersForUser(ctx, workspaceID, userID)
	teams := make([]string, 0, len(members))
	for _, member := range members {
		teams = append(teams, member.TeamID)
	}
	slices.Sort(teams)
	return teams, err
}

// reloadReplacedViewer brings this server's copy to a committed successor;
// other servers follow the workspace's metadata revision.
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
