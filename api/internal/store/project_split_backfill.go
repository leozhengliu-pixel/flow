package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"

	"flow/api/internal/domain"
)

// One invocation owns one transaction. The offline caller controls pacing
// between batches and must independently verify readiness before a read flip.
const (
	projectSplitBatchParents = 16
	projectSplitBatchBytes   = 8 << 20
	projectSplitBatchRows    = 256
)

type projectSplitBatch struct {
	completed, written, parentBytes, journalBytes int
	checkpoint                                    string
	exhausted                                     bool
}

// backfillProjectSplit never changes phases. While phase 2 is active, S2
// must mirror all inserts, changes and deletions under the same parent lock.
// Thus the committed child keys are also a durable, sparse resume marker.
func (s *SQLiteStore) backfillProjectSplit(ctx context.Context, workspace, workspaceID string, limit int) (projectSplitBatch, error) {
	return s.applyProjectSplitBatch(ctx, workspace, workspaceID, limit, nil)
}

func (s *SQLiteStore) applyProjectSplitBatch(ctx context.Context, workspace, workspaceID string, limit int, large *largeProjectBackfill) (projectSplitBatch, error) {
	var empty projectSplitBatch
	if !validProjectChildID(workspace) || !validProjectSplitWorkspace(workspaceID) || limit < 1 || limit > projectSplitBatchParents || large != nil && limit != 1 {
		return empty, ErrMetadataRecordQuery
	}
	if !s.RecordJournalReady() {
		return empty, ErrRecordJournalUnavailable
	}
	tx, err := s.db.BeginTx(ctx, s.recordTxOptions())
	if err != nil {
		return empty, err
	}
	defer tx.Rollback()
	batch, err := s.runProjectSplitBatch(ctx, tx, workspace, workspaceID, limit, large)
	if err == nil {
		err = tx.commitChecked(nil, func() error {
			// Reject deferred journal repair, including our own dirty keys.
			// A successful page must publish its deltas with the checkpoint.
			if batch.written == 0 {
				return nil
			}
			var pending int
			if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM record_journal_dirty WHERE tx_id=?", tx.journalToken).Scan(&pending); err != nil {
				return err
			}
			if pending != 0 {
				return ErrRecordJournalCoverage
			}
			return nil
		})
	}
	if err != nil {
		if !tx.commitStarted && (errors.Is(err, sql.ErrNoRows) || databaseLockWait(err) || DatabaseErrorCode(err) == "mysql_3572" || sqliteBusy(err) || databaseDeadlock(err)) {
			err = errors.Join(ErrConcurrentWrite, err)
		}
		return empty, err
	}
	return batch, nil
}

func projectSplitCandidates(ctx context.Context, tx *sqlTx, workspace, workspaceID string, limit int, share string) (projectSplitState, []string, error) {
	// Hold the stable identity through commit. A rename or key reuse must
	// not redirect children into an unrelated workspace.
	var key, id string
	if err := tx.QueryRowContext(ctx, "SELECT workspace_key,workspace_id FROM workspace_states WHERE workspace_key=?"+share, workspace).Scan(&key, &id); err != nil {
		return projectSplitState{}, nil, err
	}
	if key != workspace || id != workspaceID {
		return projectSplitState{}, nil, ErrConcurrentWrite
	}
	old, err := readProjectSplitState(ctx, tx, workspaceID)
	if err != nil {
		return projectSplitState{}, nil, err
	}
	if old.phase != projectSplitBackfill {
		return projectSplitState{}, nil, ErrConcurrentWrite
	}
	if inline, err := metadataFieldStoredInline(ctx, tx, tx.dialect, workspace, "projects"); err != nil {
		return projectSplitState{}, nil, err
	} else if inline {
		return projectSplitState{}, nil, ErrMetadataFieldInline
	}
	if err := checkRecordJournalCoverage(ctx, tx, workspace); err != nil {
		return projectSplitState{}, nil, err
	}

	order := "record_key"
	if tx.dialect == "postgres" {
		order = `record_key COLLATE "C"`
	}
	query := "SELECT record_key FROM workspace_metadata_records WHERE workspace_key=? AND field='projects'"
	args := []any{workspace}
	if old.checkpoint != "" {
		query += " AND " + order + ">?"
		args = append(args, old.checkpoint)
	}
	rows, err := tx.QueryContext(ctx, query+" ORDER BY "+order+" LIMIT "+strconv.Itoa(limit), args...)
	if err != nil {
		return projectSplitState{}, nil, err
	}
	var keys []string
	last := old.checkpoint
	for rows.Next() {
		var project string
		if err := rows.Scan(&project); err != nil {
			rows.Close()
			return projectSplitState{}, nil, err
		}
		if !validProjectChildID(project) || project <= last {
			rows.Close()
			return projectSplitState{}, nil, errProjectChildRows
		}
		keys, last = append(keys, project), project
	}
	if err := rows.Close(); err != nil {
		return projectSplitState{}, nil, err
	}
	if err := rows.Err(); err != nil {
		return projectSplitState{}, nil, err
	}
	return old, keys, nil
}

func (s *SQLiteStore) projectSplitParentHead(ctx context.Context, tx *sqlTx, workspace, project, exclusive, share string) (int64, int64, error) {
	length := "LENGTH(data)"
	if tx.dialect == "sqlite" {
		length = "LENGTH(CAST(data AS BLOB))"
	}
	var size int64
	if err := tx.QueryRowContext(ctx, "SELECT "+length+" FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND record_key=?"+exclusive, workspace, project).Scan(&size); err != nil {
		return 0, 0, err
	}
	var version int64
	if err := tx.QueryRowContext(ctx, "SELECT version FROM record_versions WHERE workspace_key=? AND field='projects' AND record_key=? AND deleted=0"+share, workspace, project).Scan(&version); err != nil {
		return 0, 0, err
	}
	if version <= 0 {
		return 0, 0, ErrRecordJournalCoverage
	}
	return size, version, nil
}

func (s *SQLiteStore) runProjectSplitBatch(ctx context.Context, tx *sqlTx, workspace, workspaceID string, limit int, large *largeProjectBackfill) (projectSplitBatch, error) {
	var batch projectSplitBatch
	share, exclusive := "", ""
	if tx.dialect != "sqlite" {
		share, exclusive = " FOR SHARE NOWAIT", " FOR UPDATE NOWAIT"
	}
	old, keys, err := projectSplitCandidates(ctx, tx, workspace, workspaceID, limit, share)
	if err != nil {
		return batch, err
	}
	if large != nil && (large.workspace != workspace || large.workspaceID != workspaceID || old != large.state || len(keys) != 1 || keys[0] != large.child.ID) {
		return batch, ErrConcurrentWrite
	}
	batch.checkpoint = old.checkpoint
	for _, project := range keys {
		size, version, err := s.projectSplitParentHead(ctx, tx, workspace, project, exclusive, share)
		if err != nil {
			return batch, err
		}
		if large != nil {
			if err := large.revalidate(ctx, tx, size, version, share); err != nil {
				return batch, err
			}
		} else if size <= 0 || size > int64(projectSplitBatchBytes-batch.parentBytes) {
			if batch.completed != 0 {
				break
			}
			if size > projectSplitBatchBytes {
				return batch, fmt.Errorf("project backfill parent bytes %d: %w", size, errProjectSplitLargeParent)
			}
			return batch, fmt.Errorf("project backfill parent bytes %d outside [1,%d]: %w", size, projectSplitBatchBytes, ErrMetadataWorkBudget)
		}
		batch.parentBytes += int(size)
		complete, err := s.fillProjectSplitParent(ctx, tx, workspace, project, int(size), &batch, large)
		if err != nil {
			return batch, fmt.Errorf("project backfill parent %d (%d bytes): %w", batch.completed+1, size, err)
		}
		if !complete {
			break
		}
		batch.checkpoint = project
		batch.completed++
		if batch.written == projectSplitBatchRows {
			break
		}
	}
	// Never upgrade a shared phase lock. Even partial work must still
	// belong to the same phase and cursor after locking the parents.
	lock := share
	if batch.completed != 0 {
		lock = exclusive
	}
	current, err := queryProjectSplitState(ctx, tx, workspaceID, lock)
	if err != nil {
		return batch, err
	}
	if current != old {
		return batch, ErrConcurrentWrite
	}
	if batch.completed != 0 {
		next := projectSplitState{phase: old.phase, checkpoint: batch.checkpoint}
		if err := tx.advanceProjectSplitState(ctx, workspaceID, old, next); err != nil {
			return batch, err
		}
	}
	batch.exhausted = len(keys) == 0
	return batch, nil
}

// Reserve enough for the largest decimal SQL version, including escaping
// the JSON pair a second time as the journal ID. No domain events or other
// canonical writes share this transaction.
func (b *projectSplitBatch) take(key RecordKey) bool {
	cost := int(recordDeltaJSONBytes(RecordDelta{Key: key, Version: "18446744073709551615"})) + 1
	if b.written >= projectSplitBatchRows || cost > recordJournalMaxBytes-1024-b.journalBytes {
		return false
	}
	b.written++
	b.journalBytes += cost
	return true
}

// Never infer a missing mirror from an empty history. The five history
// fields are optional in the parent. An omitted or null field decodes to
// nil, and a present [] must survive as an empty non-nil slice.
func projectSplitBackfillFields(ctx context.Context, part legacySessionJSONPart) (map[string]legacySessionJSONPart, error) {
	return projectBackfillFields(ctx, part, "id", "teamIds", "descriptionOmitted", "comments", "descriptionRevisions", "milestones",
		"issueCountHistory", "scopeHistory", "completedScopeHistory", "inProgressScopeHistory", "progressHistory", "_flowProgressCompact")
}

func decodeProjectBackfillPart(ctx context.Context, owner *ResourceRead, part legacySessionJSONPart, dst any) error {
	if part.input == nil {
		return errProjectChildRows
	}
	raw, err := largeRowPartBytes(ctx, owner, part, 2)
	if err != nil {
		return err
	}
	cost, err := largeRowTypedJSONWork(ctx, owner, raw, reflect.TypeOf(dst).Elem())
	if err != nil {
		return err
	}
	if err := projectSplitChildKeys(ctx, owner, raw, reflect.TypeOf(dst).Elem()); err != nil {
		return err
	}
	if err := owner.reserve(ctx, cost+4096); err != nil {
		return err
	}
	return json.Unmarshal(raw, dst)
}

func decodeProjectBackfillProgress(ctx context.Context, owner *ResourceRead, fields map[string]legacySessionJSONPart, p *domain.Project) (int64, error) {
	var size int64
	for _, item := range []struct {
		name string
		dst  any
	}{
		{"issueCountHistory", &p.IssueCountHistory},
		{"scopeHistory", &p.ScopeHistory},
		{"completedScopeHistory", &p.CompletedScopeHistory},
		{"inProgressScopeHistory", &p.InProgressScopeHistory},
		{"progressHistory", &p.ProgressHistory},
		{"_flowProgressCompact", &p.ProgressHistoryCompact},
	} {
		part, ok := fields[item.name]
		if !ok {
			continue
		}
		size += part.size
		if size > projectSplitBatchBytes {
			return 0, fmt.Errorf("project backfill progress bytes %d exceed %d: %w", size, projectSplitBatchBytes, ErrMetadataWorkBudget)
		}
		if err := decodeProjectBackfillPart(ctx, owner, part, item.dst); err != nil {
			return 0, fmt.Errorf("project backfill %s: %w", item.name, err)
		}
	}
	return size, nil
}

func (s *SQLiteStore) fillProjectSplitParent(ctx context.Context, tx *sqlTx, workspace, project string, size int, batch *projectSplitBatch, large *largeProjectBackfill) (bool, error) {
	if large != nil {
		return s.fillProjectSplitRows(ctx, tx, workspace, &large.child, batch, large)
	}
	owner := &ResourceRead{store: s}
	defer owner.Close()
	if err := owner.reserve(ctx, uint64(size)*4+512<<10); err != nil {
		return false, err
	}
	var raw []byte
	if err := tx.QueryRowContext(ctx, "SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND record_key=?", workspace, project).Scan(&raw); err != nil {
		return false, err
	}
	if len(raw) != size {
		return false, ErrConcurrentWrite
	}
	fields, err := projectSplitBackfillFields(ctx, legacySessionJSONPart{input: bytes.NewReader(raw), size: int64(size)})
	if err != nil {
		return false, err
	}
	id, err := projectBackfillID(fields["id"])
	if err != nil {
		return false, err
	}
	if id != project {
		return false, errProjectChildRows
	}
	if part, ok := fields["descriptionOmitted"]; ok {
		var omitted bool
		if err := decodeProjectBackfillPart(ctx, owner, part, &omitted); err != nil {
			return false, err
		}
		if omitted {
			return false, errProjectChildRows
		}
	}
	child := domain.Project{ID: project}
	if err := decodeProjectBackfillPart(ctx, owner, fields["comments"], &child.Comments); err != nil {
		return false, err
	}
	if err := decodeProjectBackfillPart(ctx, owner, fields["descriptionRevisions"], &child.DescriptionRevisions); err != nil {
		return false, err
	}
	if err := decodeProjectBackfillPart(ctx, owner, fields["milestones"], &child.Milestones); err != nil {
		return false, err
	}
	if _, err := decodeProjectBackfillProgress(ctx, owner, fields, &child); err != nil {
		return false, err
	}
	n := len(child.Comments) + len(child.DescriptionRevisions) + len(child.Milestones)
	if err := owner.reserve(ctx, uint64(n)*768+65536); err != nil {
		return false, err
	}
	return s.fillProjectSplitRows(ctx, tx, workspace, &child, batch, nil)
}

func (s *SQLiteStore) fillProjectSplitRows(ctx context.Context, tx *sqlTx, workspace string, child *domain.Project, batch *projectSplitBatch, large *largeProjectBackfill) (bool, error) {
	project := child.ID
	for _, kind := range []string{projectCommentKind, projectRevisionKind} {
		complete, err := s.fillProjectSplitContent(ctx, tx, workspace, child, kind, batch, large)
		if err != nil || !complete {
			return false, err
		}
	}
	seen := make(map[string]bool, len(child.Milestones))
	for _, m := range child.Milestones {
		if !validMilestoneRowID(m.ID) || seen[m.ID] || m.ProjectID != "" && m.ProjectID != project {
			return false, errProjectMilestoneRow
		}
		seen[m.ID] = true
	}
	for offset := 0; offset < len(child.Milestones); offset += MetadataRecordBatchMaxKeys {
		group := child.Milestones[offset:min(len(child.Milestones), offset+MetadataRecordBatchMaxKeys)]
		complete, err := s.fillProjectSplitMilestones(ctx, tx, workspace, project, group, offset, batch, large)
		if err != nil || !complete {
			return false, err
		}
	}
	return s.fillProjectProgressSingleton(ctx, tx, workspace, child, batch, large)
}

// Try the reservation on a copy. A correct existing mirror consumes no
// row or journal capacity, even on a page exactly at either limit.
func (s *SQLiteStore) fillProjectProgressSingleton(ctx context.Context, tx *sqlTx, workspace string, child *domain.Project, batch *projectSplitBatch, large *largeProjectBackfill) (bool, error) {
	reserved := *batch
	if !reserved.take(projectSplitProgressKey(child.ID)) || large != nil && large.progressBytes > projectSplitBatchBytes-large.loaded {
		err := s.matchProjectSplitProgress(ctx, tx, workspace, child, true)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		if errors.Is(err, errProjectSplitProgress) {
			return false, errors.Join(ErrConcurrentWrite, err)
		}
		return err == nil, err
	}
	inserted, err := s.backfillProjectSplitProgress(ctx, tx, workspace, child)
	if err != nil {
		return false, err
	}
	if inserted {
		*batch = reserved
	}
	return true, nil
}

// The parent is locked. The only other project that could match one of
// these keys is a long-key collision. Compare both stored IDs in that case,
// and let writeProjectMilestoneRow protect a concurrent initial insert.
func (s *SQLiteStore) fillProjectSplitMilestones(ctx context.Context, tx *sqlTx, workspace, project string, group []domain.ProjectMilestone, start int, batch *projectSplitBatch, large *largeProjectBackfill) (bool, error) {
	owner := &ResourceRead{store: s}
	defer owner.Close()
	if err := owner.reserve(ctx, uint64(len(group))*12288+8192); err != nil {
		return false, err
	}
	keys := make([]string, len(group))
	missing := make(map[string]int, len(group))
	columns := "record_key,collection_order"
	for i := range group {
		key := projectMilestoneKey(project, group[i].ID).ID
		if _, exists := missing[key]; exists {
			return false, errProjectMilestoneRow
		}
		if key[0] == 'h' {
			// At most two 191-byte IDs, each byte escaped to six, plus
			// fixed property names. Do not fetch the description history.
			columns = "record_key,collection_order,SUBSTR(data,1,2400)"
		}
		keys[i], missing[key] = key, i
	}
	clause, args := bindList("record_key", keys)
	rows, err := tx.QueryContext(ctx, "SELECT "+columns+" FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND "+clause, append([]any{workspace, projectMilestoneField}, args...)...)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var key string
		var order int
		var prefix []byte
		dest := []any{&key, &order}
		if columns != "record_key,collection_order" {
			dest = append(dest, &prefix)
		}
		if err := rows.Scan(dest...); err != nil {
			return false, err
		}
		i, found := missing[key]
		if !found || order != start+i {
			return false, errProjectMilestoneRow
		}
		if key[0] == 'h' {
			identity, err := json.Marshal(struct {
				ParentID string `json:"milestoneProjectId"`
				ID       string `json:"id"`
			}{project, group[i].ID})
			if err != nil {
				return false, err
			}
			identity[len(identity)-1] = ','
			if !bytes.HasPrefix(prefix, identity) {
				return false, errProjectMilestoneRow
			}
		}
		delete(missing, key)
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	for i, key := range keys {
		if _, ok := missing[key]; !ok {
			continue
		}
		ok, err := large.take(ctx, batch, RecordKey{Kind: projectMilestoneField, ID: key}, start+i)
		if err != nil || !ok {
			return false, err
		}
		if err := s.writeProjectMilestoneRow(ctx, tx, workspace, project, &group[i], start+i); err != nil {
			return false, err
		}
	}
	return true, nil
}

func (s *SQLiteStore) fillProjectSplitContent(ctx context.Context, tx *sqlTx, workspace string, p *domain.Project, kind string, batch *projectSplitBatch, large *largeProjectBackfill) (bool, error) {
	n := len(p.Comments)
	if kind == projectRevisionKind {
		n = len(p.DescriptionRevisions)
	}
	if n == 0 {
		return true, nil
	}
	// Scan in insertion order so an earlier slice may end anywhere,
	// including in the middle of a descending revision history.
	id := func(i int) string {
		if i < 0 {
			return ""
		}
		if kind == projectRevisionKind {
			return p.DescriptionRevisions[n-i-1].ID
		}
		return p.Comments[i].ID
	}
	seen := make(map[string]bool, n)
	for i := range n {
		if !validProjectChildID(id(i)) || seen[id(i)] {
			return false, errProjectChildRows
		}
		seen[id(i)] = true
	}
	where, args := projectChildRowFilter(tx.dialect, workspace, kind, p.ID, nil)
	rows, err := tx.QueryContext(ctx, "SELECT id FROM workspace_content_records WHERE "+where+" LIMIT "+strconv.Itoa(n+1), args...)
	if err != nil {
		return false, err
	}
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			rows.Close()
			return false, err
		}
		if !seen[key] {
			rows.Close()
			return false, errProjectChildRows
		}
		delete(seen, key)
	}
	if err := rows.Close(); err != nil {
		return false, err
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	var missing []int
	for i := range n {
		if !seen[id(i)] {
			continue
		}
		pair, err := json.Marshal([2]string{p.ID, id(i)})
		if err != nil {
			return false, err
		}
		pos := i
		if kind == projectRevisionKind {
			pos = n - i - 1
		}
		ok, err := large.take(ctx, batch, RecordKey{Kind: kind, ID: string(pair)}, pos)
		if err != nil {
			return false, err
		}
		if !ok {
			break
		}
		missing = append(missing, i)
	}
	writer := projectChildWriter{store: s, tx: tx, workspace: workspace, project: p.ID}
	for chunk := range slices.Chunk(missing, contentRecordWriteBatchSize) {
		if err := writer.upsert(ctx, kind, chunk, func(i int) any {
			if kind == projectRevisionKind {
				return projectRevisionRow{p.DescriptionRevisions[n-i-1], id(i - 1)}
			}
			return projectCommentRow{p.Comments[i], id(i - 1)}
		}); err != nil {
			return false, err
		}
	}
	return len(missing) == len(seen), nil
}
