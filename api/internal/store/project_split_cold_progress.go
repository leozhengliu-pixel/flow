package store

import (
	"context"
	"strconv"

	"flow/api/internal/domain"
)

const (
	// Three 30-point histories with fractional seconds exceed 4 KiB.
	// Fit a 5 KiB body by trading three slots for bytes, keeping the
	// whole page (including the extra witness row) below 340 KiB.
	coldProgressPageKeys  = 13
	coldProgressBodyBytes = 5 << 10
	// Include a possible extra row, the result buffers and driver copies,
	// query arguments, keys, and map entries.
	coldProgressPageWork = (coldProgressPageKeys + 1) * (4*coldProgressBodyBytes + 4096)
)

// A page is local to a single recovery, never to the installed image.
type coldProgressPage struct {
	tx         *sqlTx
	workspace  string
	rows       map[string][]byte
	content    coldContentPage
	parents    coldParentPage
	milestones coldMilestonePage
	release    func()
}

func (p *coldProgressPage) close() {
	if p != nil && p.release != nil {
		p.content.close()
		p.parents.close()
		p.milestones.close()
		p.rows = nil
		p.release()
		p.release = nil
	}
}

// Read all IDs for the exact resource prefixes. Filtering by the expected
// child ID or by valid columns in WHERE could hide a second progress row.
// A page with ambiguous evidence is discarded, leaving the original point
// reader to report the error in canonical project order.
func (r *metadataLogicalRecovery) coldProgressRows(phase int, keys []string) (*coldProgressPage, error) {
	if phase != projectSplitComplete || !r.tx.repeatableRead || len(keys) < 2 || len(keys) > coldProgressPageKeys || !validProjectChildID(r.workspace) {
		return nil, nil
	}
	_, release, err := r.store.tryMetadataWork(r.ctx, coldProgressPageWork, true)
	if err != nil {
		return nil, r.ctx.Err()
	}
	keep := false
	defer func() {
		if !keep {
			release()
		}
	}()
	values := make(map[string][]byte, len(keys))
	for _, key := range keys {
		if _, exists := values[key]; exists || !validProjectChildID(key) {
			return nil, nil
		}
		values[key] = nil
	}
	d := r.tx.dialect
	in, ids := bindList("resource_id", keys)
	where := "workspace_key=? AND kind=? AND " + in
	args := append([]any{r.workspace, projectProgressKind}, ids...)
	if d == "mysql" {
		exact, ids := bindList(recordJournalIdentitySQL(d, "resource_id"), keys)
		where += " AND CAST(workspace_key AS BINARY)=? AND CAST(kind AS BINARY)=? AND " + exact
		args = append(args, r.workspace, projectProgressKind)
		args = append(args, ids...)
	}
	size := metadataByteLength(d, "data")
	query := "SELECT resource_id,id," + size + ",CASE WHEN " + projectSplitProgressColumns(d) + " AND " + size + " BETWEEN 1 AND " + strconv.Itoa(coldProgressBodyBytes) + " THEN data END" +
		" FROM workspace_content_records WHERE " + where + " LIMIT " + strconv.Itoa(len(keys)+1)
	rows, err := r.tx.QueryContext(r.ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		var key, id string
		var length uint64
		var raw []byte
		if err := rows.Scan(&key, &id, &length, &raw); err != nil {
			return nil, err
		}
		prior, ok := values[key]
		if !ok || prior != nil || id != projectProgressRowID(key) || length == 0 {
			return nil, rows.Close()
		}
		// A non-nil empty slice marks a visited resource that needs the
		// ordinary point check (large body or noncanonical columns).
		if len(raw) == 0 {
			raw = []byte{}
		} else if uint64(len(raw)) != length {
			return nil, errProjectSplitProgress
		}
		values[key] = raw
		count++
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if count != len(keys) {
		return nil, nil
	}
	keep = true
	return &coldProgressPage{tx: r.tx, workspace: r.workspace, rows: values, release: release}, nil
}

func (p *coldProgressPage) progress(ctx context.Context, tx *sqlTx, owner *ResourceRead, workspace, id string, snapshot bool) (*domain.Project, error) {
	if p != nil && snapshot && tx.repeatableRead && p.tx == tx && tx.database == owner.store.db && p.workspace == workspace {
		if raw := p.rows[id]; len(raw) > 0 {
			scratch := &ResourceRead{store: owner.store}
			defer scratch.Close()
			return decodeProjectProgressRow(ctx, owner, scratch, id, raw)
		}
	}
	return owner.store.readProjectProgressRow(ctx, tx, owner, workspace, id, snapshot)
}
