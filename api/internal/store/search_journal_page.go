package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
)

// A checkpoint belongs to one activation and one workspace identity. A
// rename must not let a worker apply old keys to a new owner of the URL.
type searchJournalCursor struct {
	workspace, workspaceID, generation string
	after                              int64
}

type searchJournalPage struct {
	next, head int64
	pending    bool // unnumbered but queued, even if next == head
	records    []RecordDelta
}

var errSearchJournalRebuild = errors.New("search index needs a new journal baseline")

// readSearchJournalPage only plans work. The caller owns a repeatable SQL
// snapshot and the page's work allowance, and runs sequencing rescue before
// opening the transaction. Acknowledge next only with the index changes.
// A coverage error needs journal repair first, not an index rebuild on top
// of a partial capture. No error result contains an advanceable prefix.
func readSearchJournalPage(ctx context.Context, tx *sqlTx, owner *ResourceRead, cursor searchJournalCursor) (searchJournalPage, error) {
	var empty searchJournalPage
	if err := ctx.Err(); err != nil {
		return empty, err
	}
	if cursor.after < 0 || cursor.workspace == "" || cursor.workspaceID == "" {
		return empty, ErrMetadataCursor
	}
	if owner == nil || !owner.store.RecordJournalReady() || tx.database != owner.store.db {
		return empty, ErrRecordJournalUnavailable
	}
	generation, err := residentJournalGeneration(ctx, tx)
	if err != nil {
		return empty, err
	}
	if generation == "" {
		return empty, ErrRecordJournalUnavailable
	}
	if generation != cursor.generation {
		return empty, errSearchJournalRebuild
	}
	var workspace, id string
	var head, floor int64
	var pending, uncovered bool
	err = tx.QueryRowContext(ctx, `SELECT w.workspace_key,w.workspace_id,COALESCE(h.head,0),COALESCE(h.pruned,0),
		EXISTS(SELECT 1 FROM record_journal j WHERE j.workspace_id=`+recordJournalIdentity(tx, "w.workspace_id")+` AND j.seq IS NULL),
		(`+owner.store.recordJournalWorkspaceMarkersSQL()+`)
		FROM workspace_states w LEFT JOIN workspace_record_journal_heads h ON h.workspace_id=`+recordJournalIdentity(tx, "w.workspace_id")+`
		WHERE w.workspace_id=?`, cursor.workspaceID).Scan(&workspace, &id, &head, &floor, &pending, &uncovered)
	if errors.Is(err, sql.ErrNoRows) {
		return empty, errSearchJournalRebuild
	}
	if err != nil {
		return empty, err
	}
	if id != cursor.workspaceID || workspace != cursor.workspace || floor < 0 || cursor.after < floor || cursor.after > head {
		return empty, errSearchJournalRebuild
	}
	if err := checkRecordJournalCoverage(ctx, tx, workspace); err != nil {
		return empty, err
	}
	if uncovered || pending && tx.dialect == "sqlite" {
		return empty, ErrRecordJournalCoverage
	}
	page := searchJournalPage{next: cursor.after, head: head, pending: pending}
	if err := owner.reserve(ctx, 2<<20); err != nil {
		return empty, err
	}

	// The extra header detects duplicates at a page boundary. Do not
	// acknowledge head merely because the result set ended.
	const transactions = 8
	rows, err := tx.QueryContext(ctx, `SELECT id,seq,authz_epoch,CASE WHEN `+metadataByteLength(tx.dialect, "payload")+`<=? THEN payload END
		FROM record_journal WHERE workspace_id=`+recordJournalIdentity(tx, "?")+` AND seq>? ORDER BY seq LIMIT ?`, recordJournalMaxBytes, id, cursor.after, transactions+1)
	if err != nil {
		return empty, err
	}
	defer rows.Close()
	budget := newMetadataHydrationBudget()
	positions := make(map[RecordKey]int)
	for rows.Next() {
		var txID, epoch string
		var seq int64
		var raw []byte
		if err := rows.Scan(&txID, &seq, &epoch, &raw); err != nil {
			return empty, err
		}
		if seq != page.next+1 || seq > head {
			return empty, errSearchJournalRebuild
		}
		if err := ctx.Err(); err != nil {
			return empty, err
		}
		if page.next-cursor.after == transactions {
			return page, nil
		}
		if len(raw) == 0 || len(raw) > recordJournalMaxBytes {
			return empty, errSearchJournalRebuild
		}
		if !consumeSearchJournalChange(&budget, raw) {
			if page.next > cursor.after {
				return page, nil
			}
			return empty, errSearchJournalRebuild
		}
		var change struct {
			CommittedChange
			EventOnly bool `json:"eventOnly"`
		}
		gen, number, _ := strings.Cut(epoch, ":")
		authority, parseErr := strconv.ParseInt(number, 10, 64)
		if parseErr != nil || authority < 0 || gen != generation || txID == "" {
			return empty, errSearchJournalRebuild
		}
		if json.Unmarshal(raw, &change) != nil ||
			change.TxID != txID || change.AuthzEpoch != epoch || (change.Seq != "" && change.Seq != strconv.FormatInt(seq, 10)) ||
			len(change.Records)+len(change.Invalidations) == 0 {
			return empty, errSearchJournalRebuild
		}
		if change.EventOnly {
			if len(change.Records) != 0 || len(change.Invalidations) != 1 || change.Invalidations[0] != "workspace" {
				return empty, errSearchJournalRebuild
			}
		} else {
			for _, kind := range change.Invalidations {
				// Authorization stays synchronous and is checked on every
				// search. Other invalidations may stand for omitted keys.
				if kind != "authz" {
					return empty, errSearchJournalRebuild
				}
			}
		}
		for _, delta := range change.Records {
			key := delta.Key
			version, err := strconv.ParseInt(delta.Version, 10, 64)
			if err != nil || version <= 0 || key.Kind == "" {
				return empty, errSearchJournalRebuild
			}
			if key.Kind != "issues" && !metadataSearchFieldSet[key.Kind] {
				continue
			}
			if key.ID == "" || !validMetadataKey(key) {
				return empty, errSearchJournalRebuild
			}
			// A newer version may already be visible before an older
			// marker is numbered. Never replace a recreation with its
			// prior tombstone. The consumer must reread canonical rows.
			if i, ok := positions[key]; ok {
				old := page.records[i]
				previous, _ := strconv.ParseInt(old.Version, 10, 64)
				if previous == version && old.Deleted != delta.Deleted {
					return empty, errSearchJournalRebuild
				}
				if previous >= version {
					continue
				}
				page.records[i] = delta
			} else {
				positions[key] = len(page.records)
				page.records = append(page.records, delta)
			}
		}
		page.next = seq
	}
	if err := rows.Err(); err != nil {
		return empty, err
	}
	if err := ctx.Err(); err != nil {
		return empty, err
	}
	if page.next != head {
		return empty, errSearchJournalRebuild
	}
	return page, nil
}

const journalChangeBaseWork = 4096

// CommittedChange decodes into typed slices. Charge the encoded bytes,
// strings and decoder scratch, plus space for slice growth, the coalesced
// page and its key map per array element. Count even nulls before decoding.
// Object members do not allocate separate maps in RecordDelta or RecordKey.
func consumeSearchJournalChange(b *metadataHydrationBudget, raw []byte) bool {
	if len(raw) > b.bytes {
		return false
	}
	work := journalChangeBaseWork + 8*len(raw)
	var parent [64]byte
	depth := 0
	quoted, escape := false, false
	for _, c := range raw {
		if quoted {
			if escape {
				escape = false
			} else if c == '\\' {
				escape = true
			} else if c == '"' {
				quoted = false
			}
			continue
		}
		switch c {
		case '"':
			quoted = true
		case '[', '{':
			if depth == len(parent) {
				return false
			}
			parent[depth] = c
			depth++
			if c == '[' {
				work += 1024
			}
		case ']', '}':
			if depth == 0 {
				return false
			}
			depth--
		case ',':
			if depth > 0 && parent[depth-1] == '[' {
				work += 1024
			}
		}
	}
	if work > b.work {
		return false
	}
	b.bytes -= len(raw)
	b.work -= work
	return true
}
