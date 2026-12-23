package store

import (
	"bytes"
	"context"
	"encoding/json"
	"reflect"
	"strconv"

	"flow/api/internal/domain"
)

// Supplied by the parent projection in the same snapshot. A valid chain
// alone cannot distinguish a missing tail, or null from an empty array.
type projectSplitContentShape struct {
	comments, revisions       int
	commentsNil, revisionsNil bool
}

// The caller owns phase selection, project authorization and the final live
// authority check. Never open another snapshot or return a partial result.
func (r *ResourceRead) readProjectSplitContent(ctx context.Context, tx *sqlTx, workspace, project string, shape projectSplitContentShape) ([]domain.Comment, []domain.ProjectDescriptionRevision, error) {
	return r.readProjectSplitContentMode(ctx, tx, workspace, project, shape, false)
}

// bulk is supplied only by complete-phase cold recovery. Direct reads and
// moving transactions continue to check each kind immediately before use.
func (r *ResourceRead) readProjectSplitContentMode(ctx context.Context, tx *sqlTx, workspace, project string, shape projectSplitContentShape, bulk bool) ([]domain.Comment, []domain.ProjectDescriptionRevision, error) {
	return r.readProjectSplitContentPage(ctx, tx, workspace, project, shape, bulk, nil)
}

func (r *ResourceRead) readProjectSplitContentPage(ctx context.Context, tx *sqlTx, workspace, project string, shape projectSplitContentShape, bulk bool, page *coldProgressPage) ([]domain.Comment, []domain.ProjectDescriptionRevision, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if r == nil || r.store == nil || r.closed || tx == nil || tx.database != r.store.db ||
		!validProjectChildID(workspace) || !validProjectChildID(project) ||
		shape.comments < 0 || shape.revisions < 0 || shape.commentsNil && shape.comments != 0 || shape.revisionsNil && shape.revisions != 0 {
		return nil, nil, errProjectChildRows
	}
	if snap, ok := ctx.Value(workspaceReadKey{}).(workspaceRead); ok && snap.database != nil &&
		(snap.database != tx.database || snap.reader != tx || snap.workspace != workspace) {
		return nil, nil, ErrResourceAccessChanged
	}
	// Charge keys, links, both order maps, the unordered and ordered slices
	// before allocating. Decode charges below stay with the returned values.
	n, err := boundedMetadataSize(metadataWorkBytes()/4096, shape.comments, shape.revisions)
	if err != nil {
		return nil, nil, err
	}
	owner := &ResourceRead{store: r.store, allowance: r.allowance}
	defer owner.Close()
	if err := owner.reserve(ctx, uint64(n)*4096+16384); err != nil {
		return nil, nil, err
	}
	reader := projectSplitContentReader{owner: owner, tx: tx, workspace: workspace, project: project}
	var result domain.Project
	if !shape.commentsNil {
		result.Comments = make([]domain.Comment, 0, shape.comments)
	}
	if !shape.revisionsNil {
		result.DescriptionRevisions = make([]domain.ProjectDescriptionRevision, 0, shape.revisions)
	}
	var pair *projectContentHeaderPair
	if bulk && tx.repeatableRead && n <= MetadataRecordBatchMaxKeys {
		pair = page.contentHeaders(tx, workspace, project, shape)
		if pair == nil {
			pair, err = reader.pairedHeaders(ctx, shape)
			if err != nil {
				return nil, nil, err
			}
		}
	}
	for i, kind := range []string{projectCommentKind, projectRevisionKind} {
		var h projectContentHeaders
		if pair != nil {
			h = pair[i]
		} else {
			size := shape.comments
			if i == 1 {
				size = shape.revisions
			}
			h.ids, h.sizes, err = reader.headers(ctx, kind, size)
			if err != nil {
				return nil, nil, err
			}
		}
		if err := reader.read(ctx, kind, &result, h); err != nil {
			return nil, nil, err
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	r.release = append(r.release, owner.release...)
	owner.release = nil
	return result.Comments, result.DescriptionRevisions, nil
}

type projectSplitContentReader struct {
	owner              *ResourceRead
	tx                 *sqlTx
	workspace, project string
}

// Cutover and serving must admit the same row headers.
func (r *ResourceRead) projectSplitContentColumns() string {
	size := r.byteLength
	return "record_version=1 AND " + size("id") + " BETWEEN 1 AND 191 AND " + size("created_at") + "<=40 AND " +
		size("owner_id") + "<=191 AND " + size("parent_id") + "<=191 AND " + size("status") + "=0 AND " + size("next_attempt_at") + "=0"
}

// Read only bounded headers, including one overflow witness. The primary
// key makes each ID unique within this prefix. Snapshot isolation keeps the
// sizes exact for the following batched primary-key lookups.
func (p projectSplitContentReader) headers(ctx context.Context, kind string, n int) ([]string, []int, error) {
	where, args := projectChildRowFilter(p.tx.dialect, p.workspace, kind, p.project, nil)
	size := p.owner.byteLength
	valid := p.owner.projectSplitContentColumns()
	if p.tx.dialect == "sqlite" {
		// A BLOB alias of any prefix component must count as a bad row,
		// including when the projected collection is empty.
		where = "workspace_key IN (?,?) AND kind IN (?,?) AND resource_id IN (?,?)"
		args = []any{p.workspace, []byte(p.workspace), kind, []byte(kind), p.project, []byte(p.project)}
		valid += " AND typeof(workspace_key)='text' AND typeof(kind)='text' AND typeof(resource_id)='text' AND typeof(id)='text'"
	}
	query := "SELECT CASE WHEN " + valid + " THEN id ELSE '' END," + size("data") + " FROM workspace_content_records WHERE " + where + " LIMIT " + strconv.Itoa(n+1)
	rows, err := p.tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	ids := make([]string, 0, n)
	sizes := make([]int, 0, n)
	for rows.Next() {
		var id string
		var length int
		if err := rows.Scan(&id, &length); err != nil {
			return nil, nil, err
		}
		if len(ids) == n || !validProjectChildID(id) || length <= 0 {
			return nil, nil, errProjectChildRows
		}
		// As in verifyGroup, the physical encoding also includes the
		// predecessor property beyond the parent child allowance.
		if length > 2*projectSplitBatchBytes {
			return nil, nil, ErrMetadataWorkBudget
		}
		ids = append(ids, id)
		sizes = append(sizes, length)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	if len(ids) != n {
		return nil, nil, errProjectChildRows
	}
	return ids, sizes, nil
}

func (p projectSplitContentReader) read(ctx context.Context, kind string, result *domain.Project, h projectContentHeaders) error {
	reverse := kind == projectRevisionKind
	ids, sizes := h.ids, h.sizes
	n := len(ids)
	if n == 0 {
		return nil
	}
	previous := make([]string, n)
	var unordered domain.Project
	if reverse {
		unordered.DescriptionRevisions = make([]domain.ProjectDescriptionRevision, n)
	} else {
		unordered.Comments = make([]domain.Comment, n)
	}
	for start := 0; start < n; {
		end, total := start+1, sizes[start]
		for end < n && end-start < MetadataRecordBatchMaxKeys && sizes[end] <= projectSplitBatchBytes-total {
			total += sizes[end]
			end++
		}
		if err := p.group(ctx, kind, ids[start:end], sizes[start:end], total, previous[start:end], &unordered, start, h.rows); err != nil {
			return err
		}
		start = end
	}
	order, err := projectChildOrder(ids, previous, reverse)
	if err != nil {
		return err
	}
	for _, i := range order {
		if reverse {
			result.DescriptionRevisions = append(result.DescriptionRevisions, unordered.DescriptionRevisions[i])
		} else {
			result.Comments = append(result.Comments, unordered.Comments[i])
		}
	}
	return ctx.Err()
}

func (p projectSplitContentReader) group(ctx context.Context, kind string, ids []string, sizes []int, total int, previous []string, dst *domain.Project, start int, prefetched []contentRecordRow) error {
	// SQL and decoder buffers plus the optional NUL check are temporary.
	release, err := p.owner.retain(ctx, uint64(total)*6+uint64(len(ids))*4096+16384)
	if err != nil {
		return err
	}
	defer release()
	// Preserve the original decoder allowance even with a separately
	// charged page. The group boundaries and validation order stay fixed.
	if prefetched != nil {
		for i, id := range ids {
			row := prefetched[start+i]
			if row.resource != p.project || row.kind != kind || row.id != id || len(row.raw) != sizes[i] {
				return errProjectChildRows
			}
			previous[i], err = p.decode(ctx, kind, row, dst, start+i)
			if err != nil {
				return err
			}
		}
		return ctx.Err()
	}
	pending := make(map[string]int, len(ids))
	for i, id := range ids {
		pending[id] = i
	}
	where, args := projectChildRowFilter(p.tx.dialect, p.workspace, kind, p.project, ids)
	rows, err := p.tx.QueryContext(ctx, "SELECT id,created_at,owner_id,parent_id,data FROM workspace_content_records WHERE "+where, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var row contentRecordRow
		if err := rows.Scan(&row.id, &row.created, &row.owner, &row.parent, &row.raw); err != nil {
			return err
		}
		i, ok := pending[row.id]
		if !ok || len(row.raw) != sizes[i] {
			return errProjectChildRows
		}
		delete(pending, row.id)
		previous[i], err = p.decode(ctx, kind, row, dst, start+i)
		if err != nil {
			return err
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(pending) != 0 {
		return errProjectChildRows
	}
	return ctx.Err()
}

func (p projectSplitContentReader) decode(ctx context.Context, kind string, row contentRecordRow, dst *domain.Project, i int) (string, error) {
	// Walk the flattened domain fields. The wrapper adds one string,
	// already covered by the raw JSON and link allowances. The typed
	// walker rejects anonymously embedded structs.
	typ := reflect.TypeFor[domain.Comment]()
	if kind == projectRevisionKind {
		typ = reflect.TypeFor[domain.ProjectDescriptionRevision]()
	}
	scratch := &ResourceRead{store: p.owner.store}
	defer scratch.Close()
	cost, err := largeRowTypedJSONWork(ctx, scratch, row.raw, typ)
	if err != nil {
		return "", err
	}
	if err := p.owner.reserve(ctx, cost); err != nil {
		return "", err
	}
	if len(StripJSONNUL(row.raw)) != len(row.raw) || row.owner != "" && !validProjectChildID(row.owner) || row.parent != "" && !validProjectChildID(row.parent) {
		return "", errProjectChildRows
	}
	var item any
	if kind == projectRevisionKind {
		item = new(projectRevisionRow)
	} else {
		item = new(projectCommentRow)
	}
	decoder := json.NewDecoder(bytes.NewReader(row.raw))
	decoder.UseNumber()
	if err := decoder.Decode(item); err != nil {
		return "", err
	}
	// Reject incomplete, duplicate, unknown and noncanonical fields. Keep
	// arbitrary precision numbers in rich text intact across the round trip.
	encoded, err := encodeOwnedMetadataValue(ctx, scratch, item)
	if err != nil {
		return "", err
	}
	if !bytes.Equal(encoded, row.raw) {
		return "", errProjectChildRows
	}
	switch v := item.(type) {
	case *projectCommentRow:
		var parent string
		if v.ParentID != nil {
			parent = *v.ParentID
		}
		if v.ID != row.id || v.User.ID != row.owner || parent != row.parent || v.CreatedAt.UTC().Format(issueRecordTimestamp) != row.created {
			return "", errProjectChildRows
		}
		dst.Comments[i] = v.Comment
		return v.PreviousID, nil
	case *projectRevisionRow:
		if v.ID != row.id || v.ProjectID != "" && v.ProjectID != p.project || v.Author.ID != row.owner || row.parent != "" || v.CreatedAt.UTC().Format(issueRecordTimestamp) != row.created {
			return "", errProjectChildRows
		}
		dst.DescriptionRevisions[i] = v.ProjectDescriptionRevision
		return v.PreviousID, nil
	}
	return "", errProjectChildRows
}
