package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
)

// The next position is an ordered fold, not MAX(position)+1: fractional
// values can fall below the running boundary. Keep the snapshot's inputs
// outside the write transaction. Only changed keys need a second look.
type projectCreateOrder struct {
	head    int64
	catalog bool
	rows    map[string]projectCreateRank
	index   *documentProjectIndex
	records map[string]coldPublishRecord
}

type projectCreateRank struct {
	order    int64
	position float64
}

func (o *projectCreateOrder) rank(id string) (projectCreateRank, bool) {
	if o.index == nil {
		rank, ok := o.rows[id]
		return rank, ok
	}
	rec, ok := o.records[id]
	ordinals := o.index.projects[id]
	if !ok || len(ordinals) != 1 {
		return projectCreateRank{}, false
	}
	return projectCreateRank{rec.order, o.index.rows[ordinals[0]].position}, true
}

func (o *projectCreateOrder) prepare(ctx context.Context, a *smallRecordAttempt, index *documentProjectIndex) (float64, error) {
	head, err := residentJournalHead(ctx, a.tx, a.base.workspaceID)
	if err != nil {
		return 0, err
	}
	o.head = head
	if state := a.source.fenceState.Load(); index != nil && state != nil && state.stamp == a.base && state.fenceableCollection("projects") && len(state.records["projects"]) == len(index.rows) {
		o.index, o.records = index, state.records["projects"]
		return index.nextPosition, nil
	}
	// A behind publication may have the wrong order and positions. Read
	// just the ranks; neither project bodies nor progress histories leave SQL.
	o.rows = make(map[string]projectCreateRank)
	var next float64
	err = a.readProjectCreateRanks(ctx, nil, o.catalog, func(id string, rank projectCreateRank) error {
		if _, duplicate := o.rows[id]; duplicate || id == "" {
			return ErrRecordJournalCoverage
		}
		if len(o.rows)%128 == 0 {
			if err := a.owner.reserve(ctx, 128*(192+128)); err != nil {
				return err
			}
		}
		o.rows[id] = rank
		if rank.position >= next {
			next = rank.position + 1
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	if index != nil && (len(index.rows) != len(o.rows) || index.nextPosition != next) {
		return 0, ErrRecordJournalCoverage
	}
	return next, nil
}

func (a *smallRecordAttempt) readProjectCreateRanks(ctx context.Context, keys []RecordKey, catalog bool, visit func(string, projectCreateRank) error) error {
	where, args := "workspace_key=? AND field='projects'", []any{a.workspace}
	order := " ORDER BY collection_order,record_key"
	if a.tx.dialect == "postgres" {
		order += ` COLLATE "C"`
	}
	if len(keys) > 0 {
		where, args = recordFencePredicate(a.workspace, keys, a.tx.dialect == "sqlite")
		order = ""
	}
	// Omitted summaries have no position. Use the canonical scalar for
	// those rows, preserving zero when the field itself is absent.
	query := "SELECT record_key,collection_order," + a.store.jsonText("data", "position") + " FROM workspace_metadata_records WHERE " + where + order
	if catalog {
		query = "SELECT record_key,collection_order," + a.store.jsonText("summary", "position") + " FROM metadata_catalog WHERE " + where + order
	} else if a.tx.dialect == "sqlite" && len(keys) == 0 {
		query = "SELECT record_key,collection_order," + a.store.jsonText("data", "position") + " FROM workspace_metadata_records WHERE " + where + " ORDER BY collection_order,CAST(record_key AS BLOB)"
	}
	rows, err := a.tx.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var rank projectCreateRank
		var position sql.NullFloat64
		if err := rows.Scan(&id, &rank.order, &position); err != nil {
			return err
		}
		rank.position = position.Float64
		if err := visit(id, rank); err != nil {
			return err
		}
	}
	return rows.Err()
}

// commitChecked calls this after journal flush. Our own insert has already
// advanced the projects checkpoint and holds its normal maintenance lock.
// Another project mutation can commit either before that update (visible
// here at READ COMMITTED) or after our commit. Never lock the peer rows:
// another writer can already hold them while waiting to flush its journal.
func (f *projectCreateFence) checkOrder(ctx context.Context, a *smallRecordAttempt, id string) error {
	var revision string
	err := a.tx.QueryRowContext(ctx, `SELECT revision FROM metadata_catalog_collections WHERE workspace_key=? AND field='projects' AND phase=2`, a.workspace).Scan(&revision)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (revision == "" || revision != a.tx.journalToken) {
		return ErrConcurrentWrite
	}
	if err != nil {
		return err
	}
	// The SQLite writer already verified the entire predecessor before
	// insertion. It owns the journal until this catalog check and commit.
	if f.exactSQLite {
		return nil
	}
	// A contiguous metadata revision proves there was no other committed
	// metadata change. Avoid parsing the journal on that common path.
	stamp, err := readMetadataStampWithCoverage(ctx, a.tx, a.workspace)
	if err != nil {
		return err
	}
	capture := a.tx.metadataCommitStamps[a.workspace]
	if capture != nil && stamp.workspaceID == a.base.workspaceID && stamp.revision == a.base.revision+capture.ownAdvance {
		return nil
	}
	keys, err := f.order.changed(ctx, a, id)
	if err != nil || len(keys) == 0 {
		return err
	}
	seen := make(map[string]bool)
	err = a.readProjectCreateRanks(ctx, keys, false, func(id string, rank projectCreateRank) error {
		if before, ok := f.order.rank(id); !ok || before != rank || seen[id] {
			return ErrConcurrentWrite
		}
		seen[id] = true
		return nil
	})
	if err == nil && len(seen) != len(keys) {
		return ErrConcurrentWrite
	}
	return err
}

// PostgreSQL and MySQL number committed changes after commit. Include
// unnumbered rows and read the head, prune floor and changes in one statement
// so a concurrent numbering pass cannot make a change disappear. A gap,
// invalidation or excessive backlog forces a new snapshot, never a full scan.
func (o *projectCreateOrder) changed(ctx context.Context, a *smallRecordAttempt, id string) ([]RecordKey, error) {
	const maxChanges = 16
	const limit = maxChanges + 1
	// A single OR with ORDER BY can walk the entire workspace index from
	// the beginning. Seek each range separately, retaining an overflow row
	// even if one range is empty. Before first numbering the head is zero.
	workspaceID := a.base.workspaceID
	rows, err := a.tx.QueryContext(ctx, `SELECT COALESCE(h.head,0),COALESCE(h.pruned,0),j.seq,j.payload
        FROM (
            SELECT seq,payload FROM (
                SELECT seq,CASE WHEN LENGTH(payload)<=? THEN payload END AS payload
                FROM record_journal WHERE workspace_id=? AND seq>? ORDER BY seq LIMIT ?
            ) numbered
            UNION ALL
            SELECT seq,payload FROM (
                SELECT seq,CASE WHEN LENGTH(payload)<=? THEN payload END AS payload
                FROM record_journal WHERE workspace_id=? AND seq IS NULL LIMIT ?
            ) pending
        ) j LEFT JOIN workspace_record_journal_heads h ON h.workspace_id=?
        ORDER BY j.seq LIMIT ?`, recordJournalMaxBytes, workspaceID, o.head, limit,
		recordJournalMaxBytes, workspaceID, limit, workspaceID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var keys []RecordKey
	var own bool
	var count, used int
	latest, numbered := o.head, o.head
	for rows.Next() {
		var floor int64
		var seq sql.NullInt64
		var raw []byte
		if err := rows.Scan(&latest, &floor, &seq, &raw); err != nil {
			return nil, err
		}
		count++
		used += len(raw)
		if floor > o.head || latest < o.head || count > maxChanges || len(raw) == 0 || used > recordJournalMaxBytes {
			return nil, ErrConcurrentWrite
		}
		if seq.Valid {
			numbered++
			if seq.Int64 != numbered {
				return nil, ErrConcurrentWrite
			}
		}
		var change CommittedChange
		if err := json.Unmarshal(raw, &change); err != nil {
			return nil, err
		}
		if slices.Contains(change.Invalidations, "workspace") || slices.Contains(change.Invalidations, "projects") {
			return nil, ErrConcurrentWrite
		}
		for _, delta := range change.Records {
			if delta.Key.Kind != "projects" {
				continue
			}
			if delta.Deleted {
				return nil, ErrConcurrentWrite
			}
			if delta.Key.ID == id {
				if own {
					return nil, ErrConcurrentWrite
				}
				own = true
				continue
			}
			if !slices.Contains(keys, delta.Key) {
				if len(keys) == maxChanges {
					return nil, ErrConcurrentWrite
				}
				keys = append(keys, delta.Key)
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if latest != numbered || !own {
		return nil, ErrConcurrentWrite
	}
	return keys, nil
}
