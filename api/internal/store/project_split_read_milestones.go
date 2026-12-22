package store

import (
	"bytes"
	"context"
	"encoding/json"
	"reflect"
	"strconv"
	"strings"

	"flow/api/internal/domain"
)

// The caller authorizes the parent and reads its count and null marker in
// this snapshot. The caller still checks the live epoch before responding.
// Do not publish even the first page until both key ranges are complete.
func (r *ResourceRead) readProjectSplitMilestones(ctx context.Context, tx *sqlTx, workspace, project string, count int, null bool) ([]domain.ProjectMilestone, error) {
	return r.readProjectSplitMilestonePage(ctx, tx, workspace, project, count, null, nil)
}

func (r *ResourceRead) readProjectSplitMilestonePage(ctx context.Context, tx *sqlTx, workspace, project string, count int, null bool, page *coldProgressPage) ([]domain.ProjectMilestone, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r == nil || r.store == nil || r.closed || tx == nil || tx.database != r.store.db ||
		!validMilestoneRowID(workspace) || !validMilestoneRowID(project) || count < 0 || null && count != 0 {
		return nil, errProjectMilestoneRow
	}
	if snap, ok := ctx.Value(workspaceReadKey{}).(workspaceRead); ok && snap.database != nil &&
		(snap.database != tx.database || snap.reader != tx || snap.workspace != workspace) {
		return nil, ErrResourceAccessChanged
	}
	// The short keys and ordinal index are temporary. Hold response and
	// nested history charges through encoding, releasing all on refusal.
	if count > metadataWorkBytes()/2048 {
		return nil, ErrMetadataWorkBudget
	}
	owner := &ResourceRead{store: r.store, allowance: r.allowance}
	defer owner.Close()
	release, err := owner.retain(ctx, uint64(count)*1024+(64<<10))
	if err != nil {
		return nil, err
	}
	defer release()
	reader := projectSplitMilestoneReader{owner: owner, tx: tx, workspace: workspace, project: project}
	cached, ok := page.milestone(tx, workspace, project, count)
	var headers []projectSplitMilestoneHeader
	if !ok {
		headers, err = reader.headers(ctx, count)
		if err != nil {
			return nil, err
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if null {
		return nil, nil
	}
	if err := owner.reserve(ctx, uint64(count)*1024+4096); err != nil {
		return nil, err
	}
	out := make([]domain.ProjectMilestone, count)
	if ok && count == 1 {
		release, err := owner.retain(ctx, uint64(len(cached.body))*3+4096+16384)
		if err != nil {
			return nil, err
		}
		err = reader.decode(ctx, cached.key, cached.body, &out[0])
		release()
		if err != nil {
			return nil, err
		}
	}
	for start := 0; start < len(headers); {
		// A single row can exceed the parent item bound by its wrapper.
		end, total := start+1, headers[start].size
		for end < count && end-start < MetadataRecordBatchMaxKeys && headers[end].size <= projectSplitBatchBytes-total {
			total += headers[end].size
			end++
		}
		if err := reader.group(ctx, headers[start:end], total, out[start:end]); err != nil {
			return nil, err
		}
		start = end
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r.release = append(r.release, owner.release...)
	owner.release = nil
	return out, nil
}

type projectSplitMilestoneReader struct {
	owner              *ResourceRead
	tx                 *sqlTx
	workspace, project string
}

type projectSplitMilestoneHeader struct {
	key  string
	size int
}

// Both directory batches and individual reads must use the same two
// prefix ranges, physical type checks and overflow witness.
func (p projectSplitMilestoneReader) headerQuery(count int, directory bool) (string, []any, error) {
	table, where, args := projectVerifyRange(p.tx.dialect, p.workspace, p.project, projectMilestoneField)
	valid := p.owner.byteLength("record_key") + " BETWEEN 1 AND 191"
	data, order := "data", "collection_order"
	if p.tx.dialect == "sqlite" {
		// Include BLOB aliases only for this project's two ranges.
		spans, ok := strings.CutPrefix(where, "workspace_key=? AND field=? AND ")
		if !ok {
			return "", nil, errProjectMilestoneRow
		}
		where = "workspace_key IN (?,?) AND field IN (?,?) AND " + spans
		args = append([]any{p.workspace, []byte(p.workspace), projectMilestoneField, []byte(projectMilestoneField)}, args[2:]...)
		valid += " AND typeof(workspace_key)='text' AND typeof(field)='text' AND typeof(record_key)='text'"
		data = "CAST(data AS BLOB)"
		order = "CASE WHEN typeof(collection_order)='integer' THEN collection_order ELSE -1 END"
	}
	// Only derived tables need named columns. Preserve the original SQL
	// shape for every individual read.
	columns := []string{
		"CASE WHEN " + valid + " THEN record_key ELSE '' END",
		order,
		p.owner.byteLength("data"),
		"CASE WHEN SUBSTR(record_key,1,1)='h' THEN SUBSTR(" + data + ",1," + strconv.Itoa(projectOrphanPrefixBytes) + ") END",
	}
	if directory {
		for i, alias := range []string{"child_key", "child_position", "child_size", "child_prefix"} {
			columns[i] += " AS " + alias
		}
		// Use a typed NULL for empty parents. Digest keys retain their
		// separate ownership preflight before reading the whole body.
		body := "CASE WHEN 1=0 THEN data END"
		if count == 1 {
			body = "CASE WHEN SUBSTR(record_key,1,1)<>'h' AND " + p.owner.byteLength("data") + "<=1024 THEN " + data + " END"
		}
		columns = append(columns, body+" AS child_body")
	}
	return "SELECT " + strings.Join(columns, ",") + " FROM " + table + " WHERE " + where + " LIMIT " + strconv.Itoa(count+1), args, nil
}

func (p projectSplitMilestoneReader) checkHeader(h projectSplitMilestoneHeader, prefix []byte) error {
	if !validMilestoneRowID(h.key) || h.size <= 0 {
		return errProjectMilestoneRow
	}
	if h.size > 2*projectSplitBatchBytes {
		return ErrMetadataWorkBudget
	}
	if h.key[0] == 'h' {
		parent, err := projectOrphanOwner(projectMilestoneField, "", h.key, prefix)
		if err != nil || parent != p.project {
			return errProjectMilestoneRow
		}
	}
	return nil
}

// The two disjoint prefix ranges include every physical key of this
// project. Require a bijection onto [0,count) with one overflow witness.
// A digest is only a locator. Reject a foreign identity before transferring
// a potentially large description history.
func (p projectSplitMilestoneReader) headers(ctx context.Context, count int) ([]projectSplitMilestoneHeader, error) {
	query, args, err := p.headerQuery(count, false)
	if err != nil {
		return nil, err
	}
	rows, err := p.tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	headers := make([]projectSplitMilestoneHeader, count)
	seen := 0
	for rows.Next() {
		var h projectSplitMilestoneHeader
		var position int
		var prefix []byte
		if err := rows.Scan(&h.key, &position, &h.size, &prefix); err != nil {
			return nil, err
		}
		if position < 0 || position >= count || headers[position].key != "" {
			return nil, errProjectMilestoneRow
		}
		if err := p.checkHeader(h, prefix); err != nil {
			return nil, err
		}
		headers[position] = h
		seen++
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if seen != count {
		return nil, errProjectMilestoneRow
	}
	return headers, nil
}

func (p projectSplitMilestoneReader) group(ctx context.Context, headers []projectSplitMilestoneHeader, total int, out []domain.ProjectMilestone) error {
	release, err := p.owner.retain(ctx, uint64(total)*3+uint64(len(headers))*4096+16384)
	if err != nil {
		return err
	}
	defer release()
	keys := make([]string, len(headers))
	pending := make(map[string]int, len(headers))
	for i, h := range headers {
		keys[i] = h.key
		pending[h.key] = i
	}
	clause, args := bindList("record_key", keys)
	where := "workspace_key=? AND field=? AND " + clause
	args = append([]any{p.workspace, projectMilestoneField}, args...)
	if p.tx.dialect == "mysql" {
		where += " AND CAST(workspace_key AS BINARY)=? AND CAST(field AS BINARY)=?"
		args = append(args, p.workspace, projectMilestoneField)
	}
	rows, err := p.tx.QueryContext(ctx, "SELECT record_key,data FROM workspace_metadata_records WHERE "+where, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var key string
		var raw []byte
		if err := rows.Scan(&key, &raw); err != nil {
			return err
		}
		i, ok := pending[key]
		if !ok || len(raw) != headers[i].size {
			return errProjectMilestoneRow
		}
		delete(pending, key)
		if err := p.decode(ctx, key, raw, &out[i]); err != nil {
			return err
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(pending) != 0 {
		return errProjectMilestoneRow
	}
	return ctx.Err()
}

func (p projectSplitMilestoneReader) decode(ctx context.Context, key string, raw []byte, dst *domain.ProjectMilestone) error {
	scratch := &ResourceRead{store: p.owner.store}
	defer scratch.Close()
	// The wrapper adds one scalar parent ID. Walk the actual domain type
	// so tiny JSON elements still pay for full revision and user structs.
	cost, err := largeRowTypedJSONWork(ctx, scratch, raw, reflect.TypeFor[domain.ProjectMilestone]())
	if err != nil {
		return err
	}
	if err := p.owner.reserve(ctx, cost); err != nil {
		return err
	}
	var row projectMilestoneRow
	if err := json.Unmarshal(raw, &row); err != nil {
		return err
	}
	if row.ParentID != p.project || row.ProjectID != "" && row.ProjectID != p.project || !validMilestoneRowID(row.ID) || projectMilestoneKey(p.project, row.ID).ID != key || len(StripJSONNUL(raw)) != len(raw) {
		return errProjectMilestoneRow
	}
	encoded, err := encodeOwnedMetadataValue(ctx, scratch, row)
	if err != nil {
		return err
	}
	if !bytes.Equal(encoded, raw) {
		return errProjectMilestoneRow
	}
	*dst = row.ProjectMilestone
	return nil
}
