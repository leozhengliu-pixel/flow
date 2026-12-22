package store

import (
	"context"
	"slices"
	"strconv"
	"strings"
)

// Defer only after selection. Each subquery retains its own overflow
// witness. The union can neither hide an extra sibling nor fill a gap.
type projectDirectoryMilestone struct {
	reader       projectSplitMilestoneReader
	index, count int
}

func (p *projectDirectoryPager) loadPendingMilestones(ctx context.Context) error {
	for batch := range slices.Chunk(p.pendingMilestones, 8) {
		if err := p.readMilestoneBatch(ctx, batch); err != nil {
			return err
		}
	}
	return ctx.Err()
}

func (p *projectDirectoryPager) readMilestoneBatch(ctx context.Context, batch []projectDirectoryMilestone) error {
	release, err := p.read.owner.retain(ctx, 64<<10)
	if err != nil {
		return err
	}
	defer release()
	var selects []string
	var args []any
	tx := batch[0].reader.tx
	for i, b := range batch {
		query, bindings, err := b.reader.headerQuery(b.count, true)
		if err != nil {
			return err
		}
		// A derived table keeps LIMIT local to this exact parent on all three engines.
		selects = append(selects, "SELECT "+strconv.Itoa(i)+",m.* FROM ("+query+") m")
		args = append(args, bindings...)
	}
	rows, err := tx.QueryContext(ctx, strings.Join(selects, " UNION ALL "), args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	headers := make([]projectSplitMilestoneHeader, len(batch))
	bodies := make([][]byte, len(batch))
	for rows.Next() {
		var slot, position int
		var h projectSplitMilestoneHeader
		var prefix, body []byte
		if err := rows.Scan(&slot, &h.key, &position, &h.size, &prefix, &body); err != nil {
			return err
		}
		if slot < 0 || slot >= len(batch) || batch[slot].count == 0 || position != 0 || headers[slot].key != "" {
			return errProjectMilestoneRow
		}
		if err := batch[slot].reader.checkHeader(h, prefix); err != nil {
			return err
		}
		if body != nil && len(body) != h.size {
			return ErrConcurrentWrite
		}
		headers[slot], bodies[slot] = h, body
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	// Use the very same parent transaction for any large or digest-key row.
	for i, b := range batch {
		if b.count == 0 {
			continue
		}
		h := headers[i]
		if h.key == "" {
			return errProjectMilestoneRow
		}
		r := b.reader
		visit := r.appendDirectoryMilestone(ctx, &p.read.Page.Items[b.index].Milestones)
		if bodies[i] == nil {
			if err := r.visitDirectoryGroup(ctx, headers[i:i+1], false, visit); err != nil {
				return err
			}
			continue
		}
		input := &canonicalMetadataReader{ctx: ctx, tx: tx, workspace: r.workspace, key: RecordKey{Kind: projectMilestoneField, ID: h.key}, size: int64(h.size), pageBytes: MetadataRecordPageMaxBytes, readAhead: bodies[i]}
		if err := r.visitDirectoryItem(ctx, input, false, visit); err != nil {
			return err
		}
	}
	return ctx.Err()
}
