package store

import "strconv"

// Keep the normal header and body readers for larger groups. Even a
// malformed page returns at most one overflow witness beyond the bound.
const (
	coldContentParents = 7
	coldContentBytes   = 4 << 10
	coldContentWork    = (MetadataRecordBatchMaxKeys + 1) * (4*coldContentBytes + 8192)
)

type coldContentPage struct {
	pairs   map[string]*projectContentHeaderPair
	release func()
}

func (p *coldContentPage) close() {
	if p.release != nil {
		p.pairs = nil
		p.release()
		p.release = nil
	}
}

// Only an existing complete-phase progress page can own this optional
// batch. Drop the preceding batch before admitting the next one.
func (p *coldProgressPage) loadContent(r *metadataLogicalRecovery, keys []string, i int) error {
	if p == nil || i%coldContentParents != 0 {
		return nil
	}
	p.content.close()
	tx, ctx := r.tx, r.ctx
	keys = keys[i:min(i+coldContentParents, len(keys))]
	if len(keys) < 2 || p.tx != tx || !tx.repeatableRead || p.workspace != r.workspace || tx.database != r.store.db {
		return nil
	}
	_, release, err := r.store.tryMetadataWork(ctx, coldContentWork, true)
	if err != nil {
		return ctx.Err()
	}
	keep := false
	defer func() {
		if !keep {
			release()
		}
	}()
	pairs := make(map[string]*projectContentHeaderPair, len(keys))
	for _, key := range keys {
		if _, ok := p.rows[key]; !ok || pairs[key] != nil {
			return nil
		}
		pairs[key] = new(projectContentHeaderPair)
	}
	owner := ResourceRead{store: r.store}
	in, ids := bindList("resource_id", keys)
	where := "workspace_key=? AND kind IN (?,?) AND " + in
	args := append([]any{p.workspace, projectCommentKind, projectRevisionKind}, ids...)
	if tx.dialect == "mysql" {
		exact, values := bindList(recordJournalIdentitySQL(tx.dialect, "resource_id"), keys)
		where += " AND CAST(workspace_key AS BINARY)=? AND CAST(kind AS BINARY) IN (?,?) AND " + exact
		args = append(args, p.workspace, projectCommentKind, projectRevisionKind)
		args = append(args, values...)
	}
	size := owner.byteLength
	bounded := func(field string, limit int) string {
		return "CASE WHEN " + size(field) + "<=" + strconv.Itoa(limit) + " THEN " + field + " ELSE '' END"
	}
	query := "SELECT " + bounded("resource_id", 191) + "," + bounded("kind", 191) +
		",CASE WHEN " + owner.projectSplitContentColumns() + " THEN id ELSE '' END," +
		bounded("created_at", 40) + "," + bounded("owner_id", 191) + "," + bounded("parent_id", 191) +
		",CASE WHEN " + size("data") + " BETWEEN 1 AND " + strconv.Itoa(coldContentBytes) + " THEN data END" +
		" FROM workspace_content_records WHERE " + where + " LIMIT " + strconv.Itoa(MetadataRecordBatchMaxKeys+1)
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	n := 0
	valid := true
	for rows.Next() {
		var row contentRecordRow
		if err := rows.Scan(&row.resource, &row.kind, &row.id, &row.created, &row.owner, &row.parent, &row.raw); err != nil {
			return err
		}
		n++
		pair := pairs[row.resource]
		if pair == nil || !validProjectChildID(row.id) || len(row.raw) == 0 || len(row.raw) > coldContentBytes || n > MetadataRecordBatchMaxKeys {
			valid = false
			continue
		}
		h := &pair[0]
		if row.kind == projectRevisionKind {
			h = &pair[1]
		} else if row.kind != projectCommentKind {
			valid = false
			continue
		}
		h.ids = append(h.ids, row.id)
		h.sizes = append(h.sizes, len(row.raw))
		h.rows = append(h.rows, row)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if !valid || ctx.Err() != nil {
		return ctx.Err()
	}
	p.content = coldContentPage{pairs: pairs, release: release}
	keep = true
	return nil
}

func (p *coldProgressPage) contentHeaders(tx *sqlTx, workspace, project string, shape projectSplitContentShape) *projectContentHeaderPair {
	if p == nil || p.tx != tx || p.workspace != workspace || !tx.repeatableRead {
		return nil
	}
	pair := p.content.pairs[project]
	if pair == nil || len(pair[0].ids) != shape.comments || len(pair[1].ids) != shape.revisions {
		return nil
	}
	return pair
}
