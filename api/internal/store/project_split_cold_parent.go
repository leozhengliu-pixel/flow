package store

import (
	"context"
	"errors"
	"io"
	"strconv"
)

const projectParentIdentity = "SELECT p.workspace_key,p.field,p.record_key,s.phase"
const projectParentWork = 6 << 20
const projectParentJoin = `
        FROM workspace_metadata_records p JOIN workspace_states w ON p.workspace_key=w.workspace_key
        JOIN project_split_state s ON s.workspace_id=w.workspace_id
        WHERE p.workspace_key=? AND p.field='projects' AND `

func (owner *ResourceRead) projectParentSpool(ctx context.Context, tx *sqlTx, workspace, id string, phase int, bulk bool, page *coldProgressPage) (*RecordSpool, error) {
	if bulk {
		// Move the same temporary reservation ahead of the first query.
		// If unavailable, keep the original identity check and mandatory
		// admission order, including its contention and refusal accounting.
		_, release, err := owner.store.tryMetadataWork(ctx, projectParentWork, true)
		if err == nil {
			defer release()
			if page != nil && page.tx == tx && page.workspace == workspace && tx.database == owner.store.db && tx.repeatableRead && phase == projectSplitComplete {
				if w, ok := page.parents.windows[id]; ok {
					return w.spool(ctx, tx, workspace, id)
				}
			}
			return owner.coldParentWindow(ctx, tx, workspace, id, phase)
		}
		if !errors.Is(err, ErrMetadataWorkBudget) {
			return nil, err
		}
	}
	var w, field, key string
	var actual int
	err := tx.QueryRowContext(ctx, projectParentIdentity+projectParentJoin+"p.record_key=?", workspace, id).Scan(&w, &field, &key, &actual)
	if err != nil {
		return nil, err
	}
	if w != workspace || field != "projects" || key != id || actual != phase {
		return nil, ErrConcurrentWrite
	}
	release, err := owner.retain(ctx, projectParentWork)
	if err != nil {
		return nil, err
	}
	defer release()
	plan := legacyMetadataWritePlan{store: owner.store, tx: tx, workspace: workspace}
	return plan.agentSessionCanonicalSpool(ctx, owner, id, "projects")
}

// The indexed predicate finds candidates. Guard the body expression too:
// even a legacy MySQL table with folding keys must not supply an alias.
func (owner *ResourceRead) coldParentQuery(tx *sqlTx, workspace string, phase int, ids []string) (string, []any) {
	predicate := func(column string) (string, []any) {
		if len(ids) == 1 {
			return column + "=?", []any{ids[0]}
		}
		return bindList(column, ids)
	}
	valid := "s.phase=?"
	args := []any{phase}
	if tx.dialect == "mysql" {
		exact, values := predicate("CAST(p.record_key AS BINARY)")
		valid += " AND CAST(p.workspace_key AS BINARY)=? AND CAST(p.field AS BINARY)='projects' AND " + exact
		args = append(args, workspace)
		args = append(args, values...)
	}
	length := owner.byteLength("p.data")
	keys, values := predicate("p.record_key")
	query := projectParentIdentity + "," + length + ",CASE WHEN " + valid + " AND " + length + "<=? THEN SUBSTR(p.data,1,?) END" + projectParentJoin + keys
	args = append(args, metadataLogicalFrameBytes, metadataRecordChunkBytes, workspace)
	return query, append(args, values...)
}

type coldParentWindow struct {
	size  int64
	first []byte
}

func (w coldParentWindow) check() error {
	if w.size < 0 || w.size > metadataLogicalFrameBytes {
		return ErrMetadataWorkBudget
	}
	if int64(len(w.first)) != min(w.size, metadataRecordChunkBytes) {
		return io.ErrUnexpectedEOF
	}
	return nil
}

func (owner *ResourceRead) coldParentWindow(ctx context.Context, tx *sqlTx, workspace, id string, phase int) (*RecordSpool, error) {
	var w, field, key string
	var actual int
	var window coldParentWindow
	query, args := owner.coldParentQuery(tx, workspace, phase, []string{id})
	if err := tx.QueryRowContext(ctx, query, args...).Scan(&w, &field, &key, &actual, &window.size, &window.first); err != nil {
		return nil, err
	}
	if w != workspace || field != "projects" || key != id || actual != phase {
		return nil, ErrConcurrentWrite
	}
	if err := window.check(); err != nil {
		return nil, err
	}
	return window.spool(ctx, tx, workspace, id)
}

func (w coldParentWindow) spool(ctx context.Context, tx *sqlTx, workspace, id string) (*RecordSpool, error) {
	size, first := w.size, w.first
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	spool, err := newMetadataLogicalRecordSpool(ctx)
	if err != nil {
		return nil, err
	}
	reader := &canonicalMetadataReader{ctx: ctx, tx: tx, workspace: workspace, key: RecordKey{"projects", id}, size: size, readAhead: first}
	count, err := io.CopyBuffer(spool, reader, make([]byte, metadataRecordChunkBytes))
	if err != nil || count != size {
		spool.Close()
		if err == nil {
			err = io.ErrUnexpectedEOF
		}
		return nil, err
	}
	return spool, nil
}

// Charge driver buffers and copies, including one extra witness row.
const coldParentPageWork = (coldProgressPageKeys + 1) * (4*metadataRecordChunkBytes + 8192)

type coldParentPage struct {
	windows map[string]coldParentWindow
	release func()
}

func (p *coldParentPage) close() {
	if p.release != nil {
		p.windows = nil
		p.release()
		p.release = nil
	}
}

// Only the private progress page owns the windows. Reject a partial or
// ambiguous result as a unit, preserving the ordinary point checks in
// canonical order. No source cursor may remain open during expansion.
func (p *coldProgressPage) loadParents(r *metadataLogicalRecovery, phase int, ids []string) error {
	if p == nil || p.release == nil || phase != projectSplitComplete || len(ids) < 2 || len(ids) > coldProgressPageKeys {
		return nil
	}
	p.parents.close()
	tx, ctx := r.tx, r.ctx
	if p.tx != tx || !tx.repeatableRead || p.workspace != r.workspace || tx.database != r.store.db || len(p.rows) != len(ids) {
		return nil
	}
	_, release, err := r.store.tryMetadataWork(ctx, coldParentPageWork, true)
	if err != nil {
		return ctx.Err()
	}
	keep := false
	defer func() {
		if !keep {
			release()
		}
	}()
	_, done, err := r.store.tryMetadataWork(ctx, projectParentWork, true)
	if err != nil {
		return ctx.Err()
	}
	defer done()
	owner := ResourceRead{store: r.store}
	query, args := owner.coldParentQuery(tx, p.workspace, phase, ids)
	rows, err := tx.QueryContext(ctx, query+" LIMIT "+strconv.Itoa(len(ids)+1), args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	windows := make(map[string]coldParentWindow, len(ids))
	for rows.Next() {
		var workspace, field, id string
		var actual int
		var window coldParentWindow
		if err := rows.Scan(&workspace, &field, &id, &actual, &window.size, &window.first); err != nil {
			return err
		}
		_, member := p.rows[id]
		_, seen := windows[id]
		if !member || seen || workspace != p.workspace || field != "projects" || actual != phase || window.check() != nil {
			return rows.Close()
		}
		windows[id] = window
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if len(windows) != len(ids) || ctx.Err() != nil {
		return ctx.Err()
	}
	p.parents = coldParentPage{windows: windows, release: release}
	keep = true
	return nil
}
