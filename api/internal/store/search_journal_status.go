package store

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"time"
)

// SearchJournalStatus describes a certified consumer's position at a
// single database snapshot. Numbered excludes unnumbered commits. Neither
// a zero difference nor a creation timestamp is a visibility measurement.
type SearchJournalStatus struct {
	Generation              string
	Applied, Head, Numbered int64
	Pending                 bool
	NextCreated             time.Time // next sequence only, not the age of the oldest edit
}

// SearchJournalStatus samples one enrolled workspace, never its payloads.
// No sample is returned across a change of generation, ownership or rules,
// a known coverage gap, a pruned checkpoint, or a missing/duplicate next
// sequence. Tail validation belongs to the normal bounded page reader.
func (s *SQLiteStore) SearchJournalStatus(ctx context.Context, workspace, workspaceID string) (SearchJournalStatus, error) {
	return s.searchJournalStatus(ctx, s.db, workspace, workspaceID)
}

func (s *SQLiteStore) searchJournalStatus(ctx context.Context, db metadataRowReader, workspace, workspaceID string) (SearchJournalStatus, error) {
	var empty, st SearchJournalStatus
	if !s.RecordJournalReady() {
		return empty, ErrRecordJournalUnavailable
	}
	if workspace == "" || workspaceID == "" {
		return empty, ErrMetadataCursor
	}
	id := recordJournalIdentity(db, "c.workspace_id")
	key := recordJournalIdentity(db, "c.bound_key")
	inline := ""
	if s.dialect == "sqlite" {
		inline = ` OR EXISTS(SELECT 1 FROM record_journal_context i,json_each(i.keys) k WHERE i.id=1 AND json_extract(k.value,'$.workspace')=c.bound_key)
			OR EXISTS(SELECT 1 FROM record_journal_context i,json_each(i.events) e WHERE i.id=1 AND json_extract(e.value,'$.workspaceId')=c.workspace_id)`
	}
	var generation, rules, fence, capValue, owner, bound string
	var floor int64
	var gap, duplicate bool
	var next sql.NullString
	// LIMIT 1 OFFSET 1 probes only the second entry for the next key,
	// avoiding a COUNT/MIN over an arbitrary backlog or a malformed run.
	query := `SELECT c.workspace_id,c.bound_key,c.generation,c.rules,c.fence,c.applied_seq,
		j.generation,i.value,COALESCE(h.head,0),COALESCE(h.pruned,0),
		EXISTS(SELECT 1 FROM record_journal r WHERE r.workspace_id=` + id + ` AND r.seq IS NULL),
		(EXISTS(SELECT 1 FROM record_journal_coverage cv WHERE cv.workspace_key=` + key + `)
			OR EXISTS(SELECT 1 FROM record_journal_dirty d WHERE d.workspace_key=` + key + `)
			OR EXISTS(SELECT 1 FROM record_journal_event_pending e WHERE e.workspace_id=` + id + `)` + inline + `),
		(SELECT r.created_at FROM record_journal r WHERE r.workspace_id=` + id + ` AND r.seq=c.applied_seq+1 LIMIT 1),
		EXISTS(SELECT 1 FROM record_journal r WHERE r.workspace_id=` + id + ` AND r.seq=c.applied_seq+1 LIMIT 1 OFFSET 1)
		FROM search_journal_checkpoints c
		JOIN workspace_states w ON w.workspace_id=` + id + ` AND w.workspace_key=` + key + `
		JOIN record_journal_mode j ON j.id=1 AND j.enabled=1 AND j.capturing=1
		JOIN search_index_settings i ON i.name='max_chars'
		LEFT JOIN workspace_record_journal_heads h ON h.workspace_id=` + id + `
		WHERE c.workspace_id=? AND c.bound_key=?`
	err := db.QueryRowContext(ctx, query, workspaceID, workspace).Scan(&owner, &bound, &st.Generation, &rules, &fence, &st.Applied,
		&generation, &capValue, &st.Head, &floor, &st.Pending, &gap, &next, &duplicate)
	if errors.Is(err, sql.ErrNoRows) {
		return empty, ErrRecordJournalUnavailable
	}
	if err != nil {
		return empty, err
	}
	if owner != workspaceID || bound != workspace || st.Generation == "" || st.Generation != generation || rules != s.searchJournalRules() ||
		fence == "" || capValue != strconv.Itoa(s.db.searchMaxChars) || floor < 0 || st.Applied < floor || st.Applied > st.Head {
		return empty, errSearchJournalRebuild
	}
	if gap || duplicate || st.Pending && s.dialect == "sqlite" || next.Valid != (st.Head > st.Applied) {
		return empty, ErrRecordJournalCoverage
	}
	if next.Valid {
		st.NextCreated, err = time.Parse(time.RFC3339Nano, next.String)
		if err != nil {
			return empty, ErrRecordJournalCoverage
		}
	}
	st.Numbered = st.Head - st.Applied
	if err := ctx.Err(); err != nil {
		return empty, err
	}
	return st, nil
}
