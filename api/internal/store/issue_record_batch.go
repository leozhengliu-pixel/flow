package store

import (
	"bytes"
	"context"
	"encoding/json"
	"slices"

	"flow/api/internal/domain"
)

// issueRecordBatchSize bounds the ids bound into one IN (...) lookup.
const issueRecordBatchSize = 200

const issueRecordBatchBytes = 4 << 20

func (s *SQLiteStore) issueGroupsFitPacket(ctx context.Context, tx *sqlTx, workspace string, issues []domain.Issue) bool {
	if tx.dialect != "mysql" {
		return true
	}
	largest := 0
	for part := range slices.Chunk(issues, 100) {
		size := 1024
		for _, issue := range part {
			raw, release, err := s.encodeMetadataMutationPayload(ctx, issueRecordStored(issue))
			if err != nil {
				return false
			}
			// Budget one detail each for data, list and scalar columns, doubled for escaping.
			size += 512 + 2*(len(workspace)+3*len(raw))
			release()
		}
		largest = max(largest, size)
	}
	return tx.importPacket == 0 && largest <= 128<<10 ||
		tx.readImportPacket(ctx) == nil && largest <= tx.importPacket
}

// storedIssueRecord is an issue record as loaded for a write: its decoded
// value, its stored payload (for change detection) and its collection order.
type storedIssueRecord struct {
	issue domain.Issue
	raw   []byte
	order int64
}

// loadIssueRecordsByID reads issue records by id in batches (one round trip
// per issueRecordBatchSize ids). Unknown ids are skipped.
func (s *SQLiteStore) loadIssueRecordsByID(ctx context.Context, tx *sqlTx, workspace string, ids []string, lock bool) (map[string]storedIssueRecord, error) {
	table, suffix := "issue_records", ""
	if lock && s.dialect != "sqlite" {
		var order string
		table, order = issueLockOrder(s.dialect)
		suffix = " ORDER BY " + order + " FOR UPDATE"
	}
	result := make(map[string]storedIssueRecord, len(ids))
	pending := make([]string, 0, len(ids))
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		if id != "" && !seen[id] {
			seen[id] = true
			pending = append(pending, id)
		}
	}
	if suffix != "" {
		slices.Sort(pending)
	}
	for start := 0; start < len(pending); start += issueRecordBatchSize {
		clause, args := bindList("id", pending[start:min(start+issueRecordBatchSize, len(pending))])
		rows, err := tx.QueryContext(ctx, `SELECT id,collection_order,data FROM `+table+` WHERE workspace_key=? AND `+clause+suffix, append([]any{workspace}, args...)...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var record storedIssueRecord
			var id string
			if err := rows.Scan(&id, &record.order, &record.raw); err != nil {
				rows.Close()
				return nil, err
			}
			if err := json.Unmarshal(record.raw, &record.issue); err != nil {
				rows.Close()
				return nil, err
			}
			normalizeIssueRecord(&record.issue)
			result[id] = record
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	return result, nil
}

// writeIssueRecordBatch persists the issues whose owned data differs from the
// stored payloads with multi-row statements: one stats update, one upsert per
// 100 records and one index sync per table for the whole batch, instead of
// several round trips per issue. previous holds the stored payloads the caller
// already read (keyed by id); missing ones are read here. It returns the ids
// it wrote.
func (s *SQLiteStore) writeIssueRecordBatch(ctx context.Context, tx *sqlTx, workspace string, issues []domain.Issue, metadata domain.Bootstrap, previous map[string][]byte) ([]string, error) {
	if len(issues) == 0 {
		return nil, nil
	}
	missing := []string{}
	for _, issue := range issues {
		if _, ok := previous[issue.ID]; !ok {
			missing = append(missing, issue.ID)
		}
	}
	if len(missing) > 0 {
		if issueRecordWriteAdmission(ctx) != nil {
			// Bounded writers supply every preimage through the owned row
			// reader; the compatibility fallback has no transfer allowance.
			return nil, ErrBoundedMetadataCoverage
		}
		payloads := make(map[string][]byte)
		for id, raw := range previous {
			payloads[id] = raw
		}
		for start := 0; start < len(missing); start += issueRecordBatchSize {
			clause, args := bindList("id", missing[start:min(start+issueRecordBatchSize, len(missing))])
			rows, err := tx.QueryContext(ctx, `SELECT id,data FROM issue_records WHERE workspace_key=? AND `+clause, append([]any{workspace}, args...)...)
			if err != nil {
				return nil, err
			}
			for rows.Next() {
				var id string
				var raw []byte
				if err := rows.Scan(&id, &raw); err != nil {
					rows.Close()
					return nil, err
				}
				payloads[id] = raw
			}
			err = rows.Err()
			rows.Close()
			if err != nil {
				return nil, err
			}
		}
		previous = payloads
	}
	refs := newIssueReferences(metadata)
	deltas := map[issueStatsKey]int64{}
	changed := []domain.Issue{}
	written := []string{}
	for _, issue := range issues {
		// Standalone status groups already proved every version changed.
		if _, family := ctx.Value(issueFamilyWorkKey{}).(*resourceReadAllowance); family {
			var before domain.Issue
			if err := json.Unmarshal(previous[issue.ID], &before); err != nil {
				return nil, err
			}
			addIssueStats(deltas, issueStatsOf(before), -1)
			addIssueStats(deltas, issueStatsOf(issue), 1)
			changed, written = append(changed, issue), append(written, issue.ID)
			continue
		}
		err := func() error {
			admission := issueRecordWriteAdmission(ctx)
			release, err := reserveIssueRecordColumns(ctx, admission, issue)
			if err != nil {
				return err
			}
			defer release()
			values, err := s.issueRecordColumns(workspace, issue)
			if err != nil {
				return err
			}
			old, raw := previous[issue.ID], values[len(values)-1].([]byte)
			if bytes.Equal(old, raw) {
				return nil
			}
			if len(old) > 0 {
				// The stored payload is decoded once, for both comparisons
				// (equalIssueRecordData, then equalOwned) and its stats.
				releaseDecoded, err := reserveIssueRecordDecoding(ctx, admission, old)
				if err != nil {
					return err
				}
				defer releaseDecoded()
				var before domain.Issue
				if err := json.Unmarshal(old, &before); err != nil {
					return err
				}
				compare := &issueRecordComparisonAdmission{ctx: ctx, store: admission}
				defer compare.close()
				if err := compare.encode(before); err != nil {
					return err
				}
				if equalDecodedIssueRecordData(before, raw) {
					return nil
				}
				equal, err := refs.equalDecodedOwned(before, issue, compare)
				if err != nil || equal {
					return err
				}
				addIssueStats(deltas, issueStatsOf(before), -1)
			}
			addIssueStats(deltas, issueStatsOf(issue), 1)
			changed = append(changed, issue)
			written = append(written, issue.ID)
			return nil
		}()
		if err != nil {
			return nil, err
		}
	}
	if len(changed) == 0 {
		return nil, nil
	}
	if err := writeIssueStats(ctx, tx, workspace, deltas); err != nil {
		return nil, err
	}
	// Team cascades and scoped cycle rollover lock the selected issue rows
	// before the callback. Reuse only exact, complete physical preimages.
	rollover := tx.indexRollover != nil && !slices.ContainsFunc(changed, func(issue domain.Issue) bool {
		return len(previous[issue.ID]) == 0 || !plainContentKey.MatchString(issue.ID)
	})
	if (teamIssueCascadeFromContext(ctx) != nil || rollover) && len(missing) == 0 {
		if err := s.recordIssueFieldHistory(ctx, tx, workspace, changed, previous); err != nil {
			return nil, err
		}
		ctx = context.WithValue(ctx, legacyIssueHistoryPreparedKey{}, true)
	}
	if err := s.importIssueRecordBatch(ctx, tx, workspace, changed); err != nil {
		return nil, err
	}
	for _, issue := range changed {
		err := func() error {
			// syncApplicationTask admits its own decoding and encoding.
			return syncApplicationTask(ctx, tx, workspace, issue, previous[issue.ID])
		}()
		if err != nil {
			return nil, err
		}
	}
	return written, nil
}

func (s *SQLiteStore) deletionTextIDSQL() string {
	if s.dialect == "sqlite" {
		return "typeof(id)='text'"
	}
	return "TRUE"
}

// deletionIssuePage retains only one batch of already locked payloads.
// Larger pages keep the original per-issue reads and encoding lifetime.
type deletionIssuePage struct {
	ids      []string
	previous map[string][]byte
	size     int
}

func (p *deletionIssuePage) add(id string, raw []byte, textID bool) {
	p.size += len(raw)
	// A non-TEXT key cannot supply the point lookup's prior row.
	// Leave this page incomplete so every issue gets a point read.
	if !textID || p.size > issueRecordBatchBytes {
		p.previous = nil
		return
	}
	if p.previous == nil {
		p.previous = make(map[string][]byte)
	}
	p.ids = append(p.ids, id)
	p.previous[id] = raw
}

func (s *SQLiteStore) writeDeletionIssuePage(ctx context.Context, tx *sqlTx, workspace string, issues []domain.Issue, page deletionIssuePage) error {
	// Keep the single writer's admission and epoch ordering for callers
	// with those preconditions. Only batch the original distinct rows.
	batch := tx.expectedEpoch == nil && issueRecordWriteAdmission(ctx) == nil &&
		len(issues) == len(page.previous) && len(issues) == len(page.ids)
	for i, issue := range issues {
		if !batch || issue.ID == "" || issue.ID != page.ids[i] {
			batch = false
			break
		}
	}
	if batch {
		_, err := s.writeIssueRecordBatch(ctx, tx, workspace, issues, domain.Bootstrap{}, page.previous)
		return err
	}
	for _, issue := range issues {
		if err := s.writeIssueRecord(ctx, tx, workspace, issue); err != nil {
			return err
		}
	}
	return nil
}
