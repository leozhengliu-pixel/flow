package store

import (
	"context"
	"encoding/json"
	"slices"

	"flow/api/internal/domain"
)

func descendantTeamIDs(data *domain.Bootstrap, root string) []string {
	return domain.TeamDescendantIDs(data, root)
}

// Parent changes can copy the memberships of a whole subtree. Take the
// account locks before checking the session and the editor's membership.
// Use the same subtree as the insert. A callback without a team hint can
// choose any subtree, so in that case cover every team in the workspace.
func lockTeamMoveAccounts(ctx context.Context, tx *sqlTx, data domain.Bootstrap, teamID, actor string) ([]string, error) {
	clause, args := "workspace_id=?", []any{data.Workspace.ID}
	if teamID != "" {
		filter, ids := bindList("team_id", append([]string{teamID}, descendantTeamIDs(&data, teamID)...))
		clause += " AND " + filter
		args = append(args, ids...)
	}
	// Discover the subtree without locking team rows ahead of memberships.
	// The locked membership pass checks for arrivals after this read.
	ids, err := queryStrings(ctx, tx, `SELECT DISTINCT user_id FROM team_memberships WHERE `+clause, args...)
	if err != nil {
		return nil, err
	}
	if actor != "" {
		ids = append(ids, actor)
	}
	slices.Sort(ids)
	return lockTeamAccounts(ctx, tx, slices.Compact(ids))
}

// lockTeamAccounts takes a sorted list of distinct account IDs.
func lockTeamAccounts(ctx context.Context, tx *sqlTx, ids []string) ([]string, error) {
	hint := ""
	if tx.dialect == "mysql" {
		hint = " FORCE INDEX (PRIMARY)"
	}
	var accounts []string
	for batch := range slices.Chunk(ids, 500) {
		filter, params := bindList("id", batch)
		rows, err := queryStrings(ctx, tx, `SELECT id FROM auth_users`+hint+` WHERE `+filter+` ORDER BY `+rowLockOrder(tx.dialect, "id")+` FOR SHARE`, params...)
		if err != nil {
			return nil, err
		}
		accounts = append(accounts, rows...)
	}
	return accounts, nil
}

// After the credential check, take workspace memberships before team rows.
// The editor's grants need exclusive locks, so take them in the same pass.
func lockTeamMoveMemberships(ctx context.Context, tx *sqlTx, data domain.Bootstrap, teamID, parent string, accounts []string, cascade bool) (map[string]bool, error) {
	locked := make(map[string]bool, len(accounts))
	for batch := range slices.Chunk(accounts, 500) {
		clause, args := bindList("user_id", batch)
		ids, err := queryStrings(ctx, tx, `SELECT user_id FROM workspace_memberships WHERE workspace_id=? AND `+clause+` ORDER BY `+rowLockOrder(tx.dialect, "user_id")+` FOR UPDATE`, append([]any{data.Workspace.ID}, args...)...)
		if err != nil {
			return nil, err
		}
		for _, id := range ids {
			locked[id] = true
		}
	}
	teams := "workspace_id=?"
	args := []any{data.Workspace.ID}
	if teamID != "" {
		ids := append(teamChain(data.TeamSettings, teamID), descendantTeamIDs(&data, teamID)...)
		ids = append(ids, teamChain(data.TeamSettings, parent)...)
		filter, values := bindList("team_id", ids)
		teams += " AND " + filter
		args = append(args, values...)
	}
	if err := lockRows(ctx, tx, `SELECT user_id FROM team_memberships WHERE `+teams+` ORDER BY `+rowLockOrder(tx.dialect, "team_id,user_id")+` FOR UPDATE`, args...); err != nil {
		return nil, err
	}
	// A checked join reads this row before committing. Once the move
	// holds it, the final membership scan sees joins under the old parent.
	// Cascades take this row with the other metadata in field and key order.
	if teamID != "" && !cascade {
		if err := lockRows(ctx, tx, `SELECT record_key FROM workspace_metadata_records WHERE workspace_key=? AND field='teamSettings' AND record_key=? FOR UPDATE`, data.Workspace.URLKey, teamID); err != nil {
			return nil, err
		}
	}
	return locked, nil
}

func teamParentChange(event string, payload any) (string, bool) {
	if event != "team.settings_updated" {
		return "", false
	}
	if input, ok := payload.(domain.TeamSettingsMutationInput); ok {
		if input.ParentTeamID == nil {
			return "", false
		}
		return *input.ParentTeamID, true
	}
	raw, err := json.Marshal(payload)
	var fields map[string]json.RawMessage
	if err != nil || json.Unmarshal(raw, &fields) != nil || fields["parentTeamId"] == nil {
		return "", false
	}
	var parent string
	_ = json.Unmarshal(fields["parentTeamId"], &parent)
	return parent, true
}

// Memberships propagate upward as ordinary members. Existing owner roles are
// retained, and detaching a subtree does not silently remove memberships. It
// returns the parent teams that gained a member.
func syncTeamAncestorMembers(ctx context.Context, tx *sqlTx, data domain.Bootstrap, teamID string, locked map[string]bool) ([]string, error) {
	ids := append([]string{teamID}, descendantTeamIDs(&data, teamID)...)
	clause, values := bindList("team_id", ids)
	clause += ` AND user_id IN (SELECT user_id FROM workspace_memberships WHERE workspace_id=team_memberships.workspace_id AND role NOT IN ('guest','app') AND status='active')`
	chain := teamChain(data.TeamSettings, teamID)
	if len(chain) < 2 {
		return nil, nil
	}
	// SQLite writes from one snapshot. On row-locking databases a member
	// can join after the account scan. Retry with their account in order,
	// and restrict every insert to the exact set we checked.
	batches := [][]string{nil}
	if tx.dialect != "sqlite" {
		members, err := queryStrings(ctx, tx, `SELECT DISTINCT `+rowLockOrder(tx.dialect, "user_id")+` FROM team_memberships WHERE workspace_id=? AND `+clause+` ORDER BY 1`, append([]any{data.Workspace.ID}, values...)...)
		if err != nil {
			return nil, err
		}
		for _, id := range members {
			if !locked[id] {
				return nil, ErrConcurrentWrite
			}
		}
		batches = slices.Collect(slices.Chunk(members, 500))
	}
	gained := []string{}
	for _, parent := range chain[1:] {
		changed := false
		for _, batch := range batches {
			where := clause
			args := append([]any{parent, data.Workspace.ID}, values...)
			if batch != nil {
				filter, ids := bindList("user_id", batch)
				where += " AND " + filter
				args = append(args, ids...)
			}
			added, err := tx.ExecContext(ctx, `INSERT INTO team_memberships(workspace_id,team_id,user_id,role,joined_at) SELECT workspace_id,?,user_id,'member',MIN(joined_at) FROM team_memberships WHERE workspace_id=? AND `+where+` GROUP BY workspace_id,user_id ORDER BY `+rowLockOrder(tx.dialect, "user_id")+` ON CONFLICT(workspace_id,team_id,user_id) DO NOTHING`, args...)
			if err != nil {
				return nil, err
			}
			if count, err := added.RowsAffected(); err != nil {
				return nil, err
			} else if count > 0 {
				changed = true
			}
		}
		if changed {
			gained = append(gained, parent)
		}
	}
	return gained, nil
}
