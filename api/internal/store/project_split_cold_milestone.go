package store

import (
	"strconv"
	"strings"
)

// One short row and one overflow witness per parent. A digest prefix and
// a short body are mutually exclusive in the directory projection.
const coldMilestoneWork = coldProgressPageKeys * 2 * (4*projectOrphanPrefixBytes + 8192)

type coldMilestone struct {
	key  string
	body []byte
}

type coldMilestonePage struct {
	entries map[string]coldMilestone
	release func()
}

func (p *coldMilestonePage) close() {
	if p.release != nil {
		p.entries = nil
		p.release()
		p.release = nil
	}
}

func (p *coldProgressPage) milestone(tx *sqlTx, workspace, id string, count int) (coldMilestone, bool) {
	if p == nil || p.tx != tx || p.workspace != workspace || !tx.repeatableRead {
		return coldMilestone{}, false
	}
	m, ok := p.milestones.entries[id]
	return m, ok && (count == 0 && m.key == "" || count == 1 && m.key != "")
}

// A LIMIT on the union would hide siblings. Reuse the directory's two
// bounded ranges per project, keeping their individual LIMIT 2 probes.
// Only adopt a singleton after its own parent has confirmed the count.
func (p *coldProgressPage) loadMilestones(r *metadataLogicalRecovery, ids []string) error {
	if p == nil || p.release == nil || len(ids) < 2 || len(ids) > coldProgressPageKeys {
		return nil
	}
	p.milestones.close()
	ctx, tx := r.ctx, r.tx
	if p.tx != tx || p.workspace != r.workspace || tx.database != r.store.db || !tx.repeatableRead {
		return nil
	}
	_, release, err := r.store.tryMetadataWork(ctx, coldMilestoneWork, true)
	if err != nil {
		return ctx.Err()
	}
	keep := false
	defer func() {
		if !keep {
			release()
		}
	}()
	owner := ResourceRead{store: r.store}
	reader := projectSplitMilestoneReader{owner: &owner, tx: tx, workspace: p.workspace}
	entries := make(map[string]coldMilestone, len(ids))
	var queries []string
	var args []any
	for i, id := range ids {
		_, member := p.rows[id]
		_, seen := entries[id]
		if !member || seen {
			return nil
		}
		entries[id] = coldMilestone{}
		reader.project = id
		q, values, err := reader.headerQuery(1, true)
		if err != nil {
			return err
		}
		queries = append(queries, "SELECT "+strconv.Itoa(i)+",m.* FROM ("+q+") m")
		args = append(args, values...)
	}
	rows, err := tx.QueryContext(ctx, strings.Join(queries, " UNION ALL "), args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var slot, pos int
		var h projectSplitMilestoneHeader
		var prefix, body []byte
		if err := rows.Scan(&slot, &h.key, &pos, &h.size, &prefix, &body); err != nil {
			return err
		}
		if slot < 0 || slot >= len(ids) {
			return rows.Close()
		}
		id := ids[slot]
		reader.project = id
		m, ok := entries[id]
		if !ok || m.key != "" || pos != 0 || reader.checkHeader(h, prefix) != nil || len(body) != h.size || h.key[0] == 'h' {
			// The original reader validates every row of a larger group,
			// checks digest ownership, and reports errors in parent order.
			delete(entries, id)
			continue
		}
		entries[id] = coldMilestone{key: h.key, body: body}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if len(entries) == 0 || ctx.Err() != nil {
		return ctx.Err()
	}
	p.milestones = coldMilestonePage{entries: entries, release: release}
	keep = true
	return nil
}
