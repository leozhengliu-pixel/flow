package store

import (
	"context"
	"strconv"
)

type projectContentHeaders struct {
	ids   []string
	sizes []int
	rows  []contentRecordRow
}

type projectContentHeaderPair [2]projectContentHeaders

// Each indexed range keeps its own overflow witness and the byte-exact
// legacy MySQL predicate. The outer limit can remove a witness only when
// the returned total already exceeds the sum of both declared capacities.
func (p projectSplitContentReader) pairedHeaders(ctx context.Context, shape projectSplitContentShape) (*projectContentHeaderPair, error) {
	columns := "SELECT CASE WHEN " + p.owner.projectSplitContentColumns() + " THEN id ELSE '' END AS child_id," +
		p.owner.byteLength("data") + " AS child_bytes FROM workspace_content_records WHERE "
	part := func(kind string, count int) (string, []any) {
		where, args := projectChildRowFilter(p.tx.dialect, p.workspace, kind, p.project, nil)
		return columns + where + " LIMIT " + strconv.Itoa(count+1), args
	}
	c, ca := part(projectCommentKind, shape.comments)
	r, ra := part(projectRevisionKind, shape.revisions)
	query := "SELECT 0,c.* FROM (" + c + ") c UNION ALL SELECT 1,r.* FROM (" + r + ") r LIMIT " +
		strconv.Itoa(shape.comments+shape.revisions+1)
	rows, err := p.tx.QueryContext(ctx, query, append(ca, ra...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var pair projectContentHeaderPair
	var remaining [2]int
	for i, n := range [...]int{shape.comments, shape.revisions} {
		pair[i].ids = make([]string, 0, n)
		pair[i].sizes = make([]int, 0, n)
		remaining[i] = projectSplitBatchBytes
	}
	// On malformed or multi-group input finish the cursor and fall back
	// before any body query, preserving the original validation order and
	// group boundaries. Never retry SQL failures or cancellation.
	fallback := false
	for rows.Next() {
		var kind, size int
		var id string
		if err := rows.Scan(&kind, &id, &size); err != nil {
			return nil, err
		}
		if kind < 0 || kind >= len(pair) {
			return nil, errProjectChildRows
		}
		h := &pair[kind]
		if len(h.ids) == cap(h.ids) || !validProjectChildID(id) || size <= 0 || size > remaining[kind] {
			fallback = true
			continue
		}
		remaining[kind] -= size
		h.ids = append(h.ids, id)
		h.sizes = append(h.sizes, size)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if fallback || len(pair[0].ids) != shape.comments || len(pair[1].ids) != shape.revisions {
		return nil, nil
	}
	return &pair, nil
}
