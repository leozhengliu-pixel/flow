package store

import (
	"bytes"
	"context"
	"encoding/json"
	"slices"
	"strings"

	"flow/api/internal/domain"
)

// Counts alone cannot distinguish a null collection from an empty array.
// While the parent is still dual-written it supplies both pieces of evidence.
type projectSplitParentShape struct {
	projectSplitContentShape
	milestones    int
	milestonesNil bool
}

// Remove all child fields in one pass, including the same progress fields
// omitted by projectRecordWithoutProgressSQL. The count expressions return
// -1 for JSON null, -2 for absent or malformed fields, and >=0 for arrays.
func projectSplitParentSQL(dialect string) (string, string) {
	children := []string{"comments", "descriptionRevisions", "milestones"}
	fields := append(slices.Clone(projectProgressJSONFields[:]), "_flowProgressCompact")
	fields = append(fields, children...)
	paths := func(prefix string) string { return "'" + prefix + strings.Join(fields, "','"+prefix) + "'" }
	var body string
	var counts []string
	switch dialect {
	case "mysql":
		body = "CAST(JSON_REMOVE(CONVERT(data USING utf8mb4)," + paths("$.") + ") AS BINARY)"
		for _, name := range children {
			value := "JSON_EXTRACT(CONVERT(data USING utf8mb4),'$." + name + "')"
			counts = append(counts, "CASE JSON_TYPE("+value+") WHEN 'NULL' THEN -1 WHEN 'ARRAY' THEN JSON_LENGTH("+value+") ELSE -2 END")
		}
	case "postgres":
		body = "convert_to((doc - ARRAY[" + paths("") + "])::text,'UTF8')"
		for _, name := range children {
			value := "doc->'" + name + "'"
			counts = append(counts, "CASE jsonb_typeof("+value+") WHEN 'null' THEN -1 WHEN 'array' THEN jsonb_array_length("+value+") ELSE -2 END")
		}
	default:
		body = "CAST(json_remove(CAST(data AS TEXT)," + paths("$.") + ") AS BLOB)"
		for _, name := range children {
			path := "CAST(data AS TEXT),'$." + name + "'"
			counts = append(counts, "CASE json_type("+path+") WHEN 'null' THEN -1 WHEN 'array' THEN json_array_length("+path+") ELSE -2 END")
		}
	}
	return body, strings.Join(counts, ",")
}

// Fetch the already authorized project by its physical key. The caller owns
// the repeatable read snapshot, phase choice, and final authority check.
// No child body crosses the SQL boundary. Work in the database still depends
// on the size of the embedded record until compaction.
func (r *ResourceRead) readProjectSplitParent(ctx context.Context, tx *sqlTx, workspace, key string) (domain.Project, projectSplitParentShape, error) {
	var empty domain.Project
	var none projectSplitParentShape
	if err := ctx.Err(); err != nil {
		return empty, none, err
	}
	if r == nil || r.closed || r.store == nil || tx == nil || tx.database != r.store.db || !validProjectChildID(workspace) || !validProjectChildID(key) {
		return empty, none, ErrMetadataRecordQuery
	}
	if snap, ok := ctx.Value(workspaceReadKey{}).(workspaceRead); ok && snap.database != nil &&
		(snap.database != tx.database || snap.reader != tx || snap.workspace != workspace) {
		return empty, none, ErrResourceAccessChanged
	}
	body, counts := projectSplitParentSQL(tx.dialect)
	from := " FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND " + r.store.metadataRecordKeyEquals("record_key", "?")
	args := []any{workspace, key}
	switch tx.dialect {
	case "mysql":
		from += " AND CAST(workspace_key AS BINARY)=? AND CAST(field AS BINARY)='projects'"
		args = append(args, workspace)
	case "postgres":
		// Keep the conversion to jsonb inside the single-row subquery instead
		// of parsing the entire record again for each count expression.
		from = " FROM (SELECT flow_utf8(data)::jsonb AS doc" + from + " OFFSET 0) AS parent"
	}
	var size int64
	var comments, revisions, milestones int
	if err := tx.QueryRowContext(ctx, "SELECT "+r.byteLength(body)+","+counts+from, args...).Scan(&size, &comments, &revisions, &milestones); err != nil {
		return empty, none, err
	}
	if comments < -1 || revisions < -1 || milestones < -1 {
		return empty, none, errProjectChildRows
	}
	if size <= 0 || size > int64(metadataWorkBytes()/16) {
		return empty, none, ErrMetadataWorkBudget
	}
	shape := projectSplitParentShape{
		projectSplitContentShape: projectSplitContentShape{
			comments: max(0, comments), commentsNil: comments < 0,
			revisions: max(0, revisions), revisionsNil: revisions < 0,
		},
		milestones: max(0, milestones), milestonesNil: milestones < 0,
	}
	release, err := r.retain(ctx, uint64(size)*4+metadataRecordChunkBytes+4096)
	if err != nil {
		return empty, none, err
	}
	defer release()
	var raw []byte
	if err := tx.QueryRowContext(ctx, "SELECT "+body+from, args...).Scan(&raw); err != nil {
		return empty, none, err
	}
	if int64(len(raw)) != size {
		return empty, none, errProjectSplitMismatch
	}
	work, err := metadataAggregatePayloadJSONWork(ctx, raw)
	if err != nil {
		return empty, none, err
	}
	owner := &ResourceRead{store: r.store, allowance: r.allowance}
	defer owner.Close()
	if err := owner.reserve(ctx, work); err != nil {
		return empty, none, err
	}
	// SQL removes exact paths. Do not let case-insensitive decoding restore
	// an alias left in the parent. Full pre-cutover verification also checks
	// duplicate input keys before any SQL JSON conversion can collapse them.
	fields, err := projectSplitBackfillFields(ctx, legacySessionJSONPart{input: bytes.NewReader(raw), size: size})
	if err != nil {
		return empty, none, err
	}
	delete(fields, "id")
	delete(fields, "teamIds")
	delete(fields, "descriptionOmitted")
	if len(fields) != 0 {
		return empty, none, errProjectChildRows
	}
	var project domain.Project
	if err := json.Unmarshal(raw, &project); err != nil {
		return empty, none, err
	}
	if project.ID != key || project.DescriptionOmitted {
		return empty, none, errProjectChildRows
	}
	if err := ctx.Err(); err != nil {
		return empty, none, err
	}
	r.release = append(r.release, owner.release...)
	owner.release = nil
	return project, shape, nil
}
