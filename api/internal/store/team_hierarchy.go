package store

import (
	"context"
	"flow/api/internal/domain"
)

func descendantTeamIDs(data *domain.Bootstrap, root string) []string {
	return domain.TeamDescendantIDs(data, root)
}

// Memberships propagate upward as ordinary members. Existing owner roles are
// retained, and detaching a subtree does not silently remove memberships. It
// returns the parent teams that gained a member.
func syncTeamAncestorMembers(ctx context.Context, tx *sqlTx, data domain.Bootstrap, teamID string, userIDs ...string) ([]string, error) {
	ids := append([]string{teamID}, descendantTeamIDs(&data, teamID)...)
	clause, values := bindList("team_id", ids)
	if len(userIDs) > 0 {
		userClause, userValues := bindList("user_id", userIDs)
		clause += " AND " + userClause
		values = append(values, userValues...)
	}
	gained := []string{}
	seen := map[string]bool{teamID: true}
	for parent := data.TeamSettings[teamID].ParentTeamID; parent != "" && !seen[parent]; parent = data.TeamSettings[parent].ParentTeamID {
		seen[parent] = true
		args := append([]any{parent, data.Workspace.ID}, values...)
		added, err := tx.ExecContext(ctx, `INSERT INTO team_memberships(workspace_id,team_id,user_id,role,joined_at) SELECT workspace_id,?,user_id,'member',MIN(joined_at) FROM team_memberships WHERE workspace_id=? AND `+clause+` AND user_id IN (SELECT user_id FROM workspace_memberships WHERE workspace_id=team_memberships.workspace_id AND role<>'guest' AND status='active') GROUP BY workspace_id,user_id ON CONFLICT(workspace_id,team_id,user_id) DO NOTHING`, args...)
		if err != nil {
			return nil, err
		}
		if count, err := added.RowsAffected(); err != nil {
			return nil, err
		} else if count > 0 {
			gained = append(gained, parent)
		}
	}
	return gained, nil
}
