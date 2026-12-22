package store

import (
	"context"
	"database/sql"
	"encoding/json"

	"flow/api/internal/domain"
)

// A missing teamIds must never turn into an unrestricted project. Require
// the exact path (including explicit null), and count both authority names
// with the same case aliases as the old Go decoder. Long s also folds to s.
// MySQL collapses identical JSON keys, so the phase transition must reject
// duplicates in the original bytes and subsequent writers must be canonical.
func projectSplitAuthorityFields(dialect string) string {
	var keys, team, name string
	switch dialect {
	case "mysql":
		keys = "JSON_TABLE(JSON_KEYS(CONVERT(data USING utf8mb4)),'$[*]' COLUMNS(k LONGTEXT PATH '$')) AS member_keys"
		name = "member_keys.k"
		team = "JSON_CONTAINS_PATH(CONVERT(data USING utf8mb4),'one','$.teamIds')"
	case "postgres":
		keys = "json_object_keys(flow_utf8(data)::json) AS member_keys(k)"
		name = `member_keys.k COLLATE "C"`
		team = "(flow_utf8(data)::json->'teamIds') IS NOT NULL"
	default:
		keys = "json_each(CAST(data AS TEXT)) AS member_keys"
		name = "member_keys.key"
		team = "json_type(CAST(data AS TEXT),'$.teamIds') IS NOT NULL"
	}
	return team + " AND (SELECT COUNT(*) FROM " + keys + " WHERE LOWER(REPLACE(" + name + ",'ſ','s')) IN ('id','teamids'))=2"
}

// Keep the point lookup inside the projection. The LIMIT prevents the network
// databases from expanding the header expression at each outer reference.
// The second row witnesses a SQLite BLOB alias of the same physical key.
func (r *ResourceRead) projectSplitAuthorityQuery(workspace, id string) (string, []any) {
	s := r.store
	valid := projectSplitAuthorityFields(s.dialect)
	where := "workspace_key=? AND field='projects' AND " + s.metadataRecordKeyEquals("record_key", "?")
	args := []any{workspace, id}
	switch s.dialect {
	case "mysql":
		where += " AND CAST(workspace_key AS BINARY)=? AND CAST(field AS BINARY)='projects'"
		args = append(args, workspace)
	case "sqlite":
		where = "workspace_key IN (?,?) AND field IN (?,?) AND record_key IN (?,?)"
		args = []any{workspace, []byte(workspace), "projects", []byte("projects"), id, []byte(id)}
		valid = "typeof(workspace_key)='text' AND typeof(field)='text' AND typeof(record_key)='text' AND " + valid
	}
	length := r.byteLength("data")
	header := s.projectDetailHeader("id", "teamIds")
	point := "SELECT " + length + " AS parent_size,CASE WHEN " + length + " BETWEEN 1 AND 67108864 THEN CASE WHEN " + valid +
		" THEN " + header + " END END AS projection FROM workspace_metadata_records WHERE " + where + " LIMIT 2"
	size := r.byteLength("projection")
	return "SELECT parent_size,COALESCE(" + size + ",0),CASE WHEN " + size + "<=? THEN projection END FROM (" + point + ") AS authority_row", args
}

func projectSplitAuthorityPage(ctx context.Context, tx *sqlTx, query string, args []any, limit int64) ([]byte, int64, error) {
	rows, err := tx.QueryContext(ctx, query, append([]any{limit}, args...)...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, 0, err
		}
		return nil, 0, sql.ErrNoRows
	}
	var parentSize, size int64
	var raw []byte
	if err := rows.Scan(&parentSize, &size, &raw); err != nil {
		return nil, 0, err
	}
	if rows.Next() {
		return nil, 0, errProjectChildRows
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	if parentSize < 1 || parentSize > 64<<20 {
		return nil, 0, ErrMetadataWorkBudget
	}
	if size < 1 || size <= limit && int64(len(raw)) != size || size > limit && raw != nil {
		return nil, 0, errProjectChildRows
	}
	return raw, size, nil
}

// The phase-3 caller still owns visibility, redaction and the final live
// authorization check. Only the policy inputs leave the database. As with
// route headers, charge for decoding before allocating the team list.
func (r *ResourceRead) readProjectSplitAuthority(ctx context.Context, tx *sqlTx, workspace, id string) (domain.Project, error) {
	var empty domain.Project
	if err := ctx.Err(); err != nil {
		return empty, err
	}
	if r == nil || r.closed || r.store == nil || tx == nil || tx.Tx == nil || tx.database != r.store.db || !validProjectChildID(workspace) || !validProjectChildID(id) {
		return empty, ErrMetadataRecordQuery
	}
	snap, ok := ctx.Value(workspaceReadKey{}).(workspaceRead)
	if !ok || snap.database != tx.database || snap.reader != tx || snap.workspace != workspace {
		return empty, ErrResourceAccessChanged
	}
	release, err := r.retain(ctx, 4*MetadataRecordPageMaxBytes+4096)
	if err != nil {
		return empty, err
	}
	defer release()
	query, args := r.projectSplitAuthorityQuery(workspace, id)
	raw, size, err := projectSplitAuthorityPage(ctx, tx, query, args, MetadataRecordPageMaxBytes)
	if err != nil {
		return empty, err
	}
	if size > int64(metadataWorkBytes()/32) {
		return empty, ErrMetadataWorkBudget
	}
	owner := &ResourceRead{store: r.store, allowance: r.allowance}
	defer owner.Close()
	if err := owner.reserve(ctx, uint64(size)*32+4096); err != nil {
		return empty, err
	}
	if size > MetadataRecordPageMaxBytes {
		var observed int64
		raw, observed, err = projectSplitAuthorityPage(ctx, tx, query, args, size)
		if err != nil {
			return empty, err
		}
		if observed != size {
			return empty, errProjectSplitMismatch
		}
	}
	var project domain.Project
	if err := json.Unmarshal(raw, &project); err != nil || project.ID != id {
		return empty, errProjectChildRows
	}
	for _, team := range project.TeamIDs {
		if !validProjectChildID(team) {
			return empty, errProjectChildRows
		}
	}
	if err := ctx.Err(); err != nil {
		return empty, err
	}
	r.release = append(r.release, owner.release...)
	owner.release = nil
	return project, nil
}
