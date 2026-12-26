package store

import (
	"context"
	"database/sql"
	"time"

	"flow/api/internal/domain"
)

// A departure needs the stored descendant links as well as the parent
// chain. Read both in field and key order after locking the team rows.
func (s *SQLiteStore) lockSCIMTeamTree(ctx context.Context, tx *sqlTx, workspace string) (domain.Bootstrap, error) {
	tree := domain.Bootstrap{Workspace: domain.Workspace{URLKey: workspace}}
	lock := s.documentBodyReadLock()
	if err := s.readInlineTeams(ctx, tx, &tree, lock); err != nil {
		return tree, err
	}
	query := "SELECT field,record_key,CASE WHEN field='teamSettings' THEN " + s.jsonText("data", "parentTeamId") + " ELSE " + s.jsonText("data", "retiredAt") + " END FROM workspace_metadata_records WHERE workspace_key=? AND field IN ('teamSettings','teams') ORDER BY " + rowLockOrder(tx.dialect, "field,record_key") + lock
	rows, err := tx.QueryContext(ctx, query, workspace)
	if err != nil {
		return tree, err
	}
	defer rows.Close()
	for rows.Next() {
		var field, id string
		var value sql.NullString
		if err := rows.Scan(&field, &id, &value); err != nil {
			return tree, err
		}
		if field == "teamSettings" {
			tree.TeamSettings[id] = domain.TeamSettings{TeamID: id, ParentTeamID: value.String}
			continue
		}
		team := domain.Team{ID: id}
		if value.Valid && value.String != "" {
			at, err := time.Parse(time.RFC3339Nano, value.String)
			if err != nil {
				return tree, err
			}
			team.RetiredAt = &at
		}
		tree.Teams = append(tree.Teams, team)
	}
	return tree, rows.Err()
}
