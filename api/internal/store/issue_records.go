package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"flow/api/internal/domain"
)

func isDuplicateIndex(err error) bool {
	return strings.Contains(strings.ToLower(err.Error()), "duplicate key name")
}

func (s *SQLiteStore) migrateIssueCollections(ctx context.Context) error {
	for key, data := range s.workspaces {
		var exists int
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM issue_records_migrations WHERE workspace_key=?`, key).Scan(&exists); err != nil {
			return err
		}
		if exists == 0 || data.Activities != nil || data.Comments != nil || data.Notifications != nil || data.NotificationDeliveries != nil {
			if err := s.persistWorkspace(ctx, key, data, nil); err != nil {
				return err
			}
		}
		data.Issues = nil
		data.Activities = nil
		data.Comments = nil
		data.Notifications = nil
		data.NotificationDeliveries = nil
		s.setWorkspaceLocked(key, data)
	}
	return nil
}

// If the current row differs from the load, an untouched issue is kept
// unconditionally. If it still matches, equalOwned resolves both images
// through the same directory. Require every refreshed reference to resolve
// again and leave indexed state changes and attachment attribution to it.
func (r issueReferences) stableIssueReferences(issue domain.Issue) bool {
	valid := func(id string) bool { return id != "" && utf8.ValidString(id) && !strings.ContainsRune(id, 0) }
	if issue.Assignee != nil || issue.Delegate != nil || len(issue.Labels) != 0 || len(issue.Attachments) != 0 ||
		!valid(issue.State.Type) || !valid(issue.Team.ID) || !valid(issue.State.ID) || !valid(issue.Creator.ID) {
		return false
	}
	if p := issue.Project; p != nil {
		if _, ok := r.projects[p.ID]; !ok || !valid(p.ID) {
			return false
		}
	}
	_, team := r.teams[issue.Team.ID]
	_, state := r.states[issue.State.ID]
	_, user := r.users[issue.Creator.ID]
	return team && state && user
}

// With base (the records a full mutation loaded, see recordBase) rows other
// servers committed after the load are kept rather than deleted or
// overwritten.
func (s *SQLiteStore) replaceIssueRecords(ctx context.Context, tx *sqlTx, workspace string, issues []domain.Issue, metadata domain.Bootstrap, snapshot *recordBase) error {
	base := snapshot.issueRecords()
	refs := newIssueReferences(metadata)
	// Compatibility mutations supply the full collection; compare the existing
	// row payloads so unchanged entities never become database writes.
	query := `SELECT id,collection_order FROM issue_records WHERE workspace_key=?`
	args := []any{workspace}
	if tx.dialect == "sqlite" && snapshot != nil && snapshot.checkNumber {
		// SQLite serializes writers only inside the transaction. Include
		// its counter in the position scan before inserting any issues.
		query += ` UNION ALL SELECT NULL,COALESCE(MAX(last_number),0) FROM issue_number_sequences WHERE workspace_key=?`
		args = append(args, workspace)
	}
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	previous := map[string]bool{}
	positions := map[string]int{}
	for rows.Next() {
		var id sql.NullString
		var position int
		if err := rows.Scan(&id, &position); err != nil {
			rows.Close()
			return err
		}
		if !id.Valid {
			if position != snapshot.lastNumber {
				rows.Close()
				return ErrConcurrentWrite
			}
			continue
		}
		previous[id.String] = true
		positions[id.String] = position
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	order := issueCollectionOrder(issues, positions)
	checkedCycles := map[string]bool{}
	deltas := map[issueStatsKey]int64{}
	for start := 0; start < len(issues); start += 64 {
		batch := issues[start:min(start+64, len(issues))]
		ids := make([]string, 0, len(batch))
		var kept [64]bool
		for i, issue := range batch {
			if fingerprint, loaded := base[issue.ID]; loaded && snapshot.resolvedIssues && previous[issue.ID] &&
				positions[issue.ID] == order[issue.ID] && (fingerprint.stored == fingerprint.loaded || refs.stableIssueReferences(issue)) {
				values, err := s.issueRecordColumns(workspace, issue)
				if err == nil {
					digest := sha256.Sum256(values[len(values)-1].([]byte))
					if fingerprint.loaded == digest {
						kept[i] = true
						delete(previous, issue.ID)
						continue
					}
				}
			}
			ids = append(ids, issue.ID)
		}
		if len(ids) == 0 {
			// Keep the empty batch's authority check.
			if err := s.importIssueRecordBatch(ctx, tx, workspace, nil, order); err != nil {
				return err
			}
			continue
		}
		clause, args := bindList("id", ids)
		rows, err := tx.QueryContext(ctx, `SELECT id,data FROM issue_records WHERE workspace_key=? AND `+clause, append([]any{workspace}, args...)...)
		if err != nil {
			return err
		}
		payloads := map[string][]byte{}
		for rows.Next() {
			var id string
			var raw []byte
			if err := rows.Scan(&id, &raw); err != nil {
				rows.Close()
				return err
			}
			payloads[id] = raw
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		changed := []domain.Issue{}
		for i, issue := range batch {
			if kept[i] {
				continue
			}
			position := order[issue.ID]
			values, err := s.issueRecordColumns(workspace, issue)
			if err != nil {
				return err
			}
			raw := values[len(values)-1].([]byte)
			if base != nil {
				fingerprint, loaded := base[issue.ID]
				current, stored := payloads[issue.ID]
				if loaded && (!stored || sha256.Sum256(current) != fingerprint.stored) || !loaded && stored {
					if loaded && fingerprint.loaded == sha256.Sum256(raw) {
						// Changed or deleted elsewhere, untouched here.
						delete(previous, issue.ID)
						continue
					}
					return fmt.Errorf("issue %s: %w", issue.ID, ErrConcurrentWrite)
				}
			}
			if !equalIssueRecordData(payloads[issue.ID], raw) && !refs.equalOwned(payloads[issue.ID], issue) {
				var previousIssue domain.Issue
				if old := payloads[issue.ID]; len(old) > 0 {
					if err := json.Unmarshal(old, &previousIssue); err != nil {
						return err
					}
					addIssueStats(deltas, issueStatsOf(previousIssue), -1)
				}
				if snapshot != nil && snapshot.checkCycles {
					if err := lockReplacedIssueCycle(ctx, tx, workspace, previousIssue.CycleID, issue.CycleID, checkedCycles, nil); err != nil {
						return err
					}
				}
				addIssueStats(deltas, issueStatsOf(issue), 1)
				changed = append(changed, issue)
			} else if old, ok := positions[issue.ID]; !ok || old != position {
				if _, err := tx.ExecContext(ctx, `UPDATE issue_records SET collection_order=? WHERE workspace_key=? AND id=?`, position, workspace, issue.ID); err != nil {
					return err
				}
			}
			delete(previous, issue.ID)
		}
		if err := s.importIssueRecordBatch(ctx, tx, workspace, changed, order); err != nil {
			return err
		}
	}
	for id := range previous {
		if base != nil {
			fingerprint, loaded := base[id]
			if !loaded {
				continue // committed elsewhere after the load
			}
			var current []byte
			if err := tx.QueryRowContext(ctx, `SELECT data FROM issue_records WHERE workspace_key=? AND id=?`, workspace, id).Scan(&current); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return ErrConcurrentWrite
				}
				return err
			}
			if sha256.Sum256(current) != fingerprint.stored {
				return fmt.Errorf("issue %s: %w", id, ErrConcurrentWrite)
			}
		}
		for _, table := range []string{"issue_subscriber_records", "issue_actor_records", "issue_attribute_records", "issue_attachment_records", "issue_search_documents", "issue_identifier_aliases"} {
			if _, err := tx.ExecContext(ctx, "DELETE FROM "+table+" WHERE workspace_key=? AND issue_id=?", workspace, id); err != nil {
				return err
			}
		}
		old, err := readIssueStats(ctx, tx, workspace, id)
		if err != nil {
			return err
		}
		addIssueStats(deltas, old, -1)
		if _, err := tx.ExecContext(ctx, `DELETE FROM issue_permission_records WHERE workspace_key=? AND issue_id=?`, workspace, id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM issue_label_records WHERE workspace_key=? AND issue_id=?`, workspace, id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM issue_records WHERE workspace_key=? AND id=?`, workspace, id); err != nil {
			return err
		}
	}
	if err := writeIssueStats(ctx, tx, workspace, deltas); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO issue_records_migrations(workspace_key,migrated_at) VALUES(?,?) ON CONFLICT DO NOTHING`, workspace, time.Now().UTC().Format(time.RFC3339Nano))
	if err != nil {
		return err
	}
	total := len(issues)
	if base != nil {
		// Kept rows from other servers count; skipped deleted ones do not.
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM issue_records WHERE workspace_key=?`, workspace).Scan(&total); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO issue_collection_counts(workspace_key,total) VALUES(?,?) ON CONFLICT(workspace_key) DO UPDATE SET total=excluded.total`, workspace, total)
	if err != nil {
		return err
	}
	maxNumber := 0
	for _, issue := range issues {
		maxNumber = max(maxNumber, issue.Number)
	}
	return writeIssueNumber(ctx, tx, workspace, maxNumber)
}

// Issues have independent records and indexed query columns. JSON is retained
// only as the per-entity representation, never as the workspace issue array.
func (s *SQLiteStore) ensureIssueRecords(ctx context.Context) error {
	blob := "BLOB"
	if s.dialect == "mysql" {
		blob = "LONGBLOB"
	}
	if s.dialect == "postgres" {
		blob = "BYTEA"
	}
	statements := []string{
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS issue_records (
		 workspace_key VARCHAR(191) NOT NULL, id VARCHAR(191) NOT NULL,
		 identifier VARCHAR(191) NOT NULL, team_id VARCHAR(191) NOT NULL,
		 state_id VARCHAR(191) NOT NULL, state_type VARCHAR(32) NOT NULL,
		 project_id VARCHAR(191) NOT NULL, assignee_id VARCHAR(191) NOT NULL,
		 creator_id VARCHAR(191) NOT NULL, cycle_id VARCHAR(191) NOT NULL,
		 parent_id VARCHAR(191) NOT NULL, priority INTEGER NOT NULL,
		 sort_order DOUBLE PRECISION NOT NULL, title VARCHAR(2048) NOT NULL,
		 created_at VARCHAR(40) NOT NULL, updated_at VARCHAR(40) NOT NULL,
		 archived INTEGER NOT NULL, version BIGINT NOT NULL, collection_order BIGINT NOT NULL DEFAULT 0, data %s NOT NULL,
		 PRIMARY KEY(workspace_key,id), UNIQUE(workspace_key,identifier))`, blob),
		`CREATE TABLE IF NOT EXISTS issue_label_records (workspace_key VARCHAR(191) NOT NULL, issue_id VARCHAR(191) NOT NULL, label_id VARCHAR(191) NOT NULL, PRIMARY KEY(workspace_key,issue_id,label_id))`,
		`CREATE TABLE IF NOT EXISTS issue_subscriber_records (workspace_key VARCHAR(191) NOT NULL, issue_id VARCHAR(191) NOT NULL, user_id VARCHAR(191) NOT NULL, PRIMARY KEY(workspace_key,issue_id,user_id))`,
		`CREATE TABLE IF NOT EXISTS issue_actor_records (workspace_key VARCHAR(191) NOT NULL, issue_id VARCHAR(191) NOT NULL, user_id VARCHAR(191) NOT NULL, last_at VARCHAR(40) NOT NULL, PRIMARY KEY(workspace_key,issue_id,user_id))`,
		`CREATE TABLE IF NOT EXISTS issue_permission_records (workspace_key VARCHAR(191) NOT NULL, issue_id VARCHAR(191) NOT NULL, subject_type VARCHAR(32) NOT NULL, subject_id VARCHAR(191) NOT NULL, role VARCHAR(32) NOT NULL, PRIMARY KEY(workspace_key,issue_id,subject_type,subject_id))`,
		// The identifiers an issue had before it moved to other teams.
		`CREATE TABLE IF NOT EXISTS issue_identifier_aliases (workspace_key VARCHAR(191) NOT NULL, issue_id VARCHAR(191) NOT NULL, identifier VARCHAR(191) NOT NULL, PRIMARY KEY(workspace_key,issue_id,identifier))`,
		`CREATE TABLE IF NOT EXISTS issue_records_migrations (workspace_key VARCHAR(191) PRIMARY KEY, migrated_at VARCHAR(40) NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS issue_collection_counts (workspace_key VARCHAR(191) PRIMARY KEY, total BIGINT NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS issue_number_sequences (workspace_key VARCHAR(191) PRIMARY KEY, last_number BIGINT NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS issue_attribute_records (workspace_key VARCHAR(191) NOT NULL, issue_id VARCHAR(191) NOT NULL, field VARCHAR(191) NOT NULL, value VARCHAR(191) NOT NULL, PRIMARY KEY(workspace_key,issue_id,field))`,
		`CREATE TABLE IF NOT EXISTS issue_attribute_migrations (workspace_key VARCHAR(191) PRIMARY KEY, last_id VARCHAR(191) NOT NULL, complete INTEGER NOT NULL)`,
	}
	for _, statement := range statements {
		if _, err := s.db.ExecContext(ctx, statement); err != nil {
			return err
		}
	}
	indexes := []string{
		"team_memberships_user ON team_memberships(workspace_id,user_id,team_id)",
		"issue_records_collection_idx ON issue_records(workspace_key,collection_order,id)",
		"issue_records_order_idx ON issue_records(workspace_key,archived,sort_order,id)",
		"issue_records_state_idx ON issue_records(workspace_key,archived,state_id,sort_order,id)",
		"issue_records_team_idx ON issue_records(workspace_key,team_id,archived,sort_order,id)",
		"issue_records_team_state_order_idx ON issue_records(workspace_key,team_id,state_id,sort_order,id)",
		"issue_records_project_idx ON issue_records(workspace_key,project_id,archived,sort_order,id)",
		"issue_records_assignee_idx ON issue_records(workspace_key,assignee_id,archived,sort_order,id)",
		"issue_records_parent_idx ON issue_records(workspace_key,parent_id,id)",
		"issue_records_cycle_idx ON issue_records(workspace_key,cycle_id,id)",
		"issue_records_updated_idx ON issue_records(workspace_key,updated_at,id)",
		"issue_records_created_idx ON issue_records(workspace_key,archived,created_at,id)",
		"issue_records_priority_idx ON issue_records(workspace_key,archived,priority,id)",
		"issue_records_cycle_state_idx ON issue_records(workspace_key,cycle_id,archived,state_type,id)",
		"issue_records_team_assignee_state_idx ON issue_records(workspace_key,team_id,archived,assignee_id,state_type)",
		"issue_records_assignee_state_idx ON issue_records(workspace_key,archived,assignee_id,state_type)",
		"issue_records_team_updated_idx ON issue_records(workspace_key,team_id,archived,updated_at,id)",
		"issue_records_search_ids_idx ON issue_records(workspace_key,id,archived,collection_order)",
		"issue_records_search_candidates_idx ON issue_records(workspace_key,id,archived,updated_at,identifier)",
		"issue_records_search_visibility_idx ON issue_records(workspace_key,id,team_id)",
		// Covers the label-driven join so the team/priority/archived filters
		// and the sort key do not read the clustered issue payload per row.
		"issue_records_label_cover_idx ON issue_records(workspace_key,id,archived,team_id,priority,updated_at,sort_order)",
		"issue_records_assignee_counts_idx ON issue_records(workspace_key,assignee_id,archived,state_id,team_id)",
		"issue_records_creator_counts_idx ON issue_records(workspace_key,creator_id,archived,state_id,team_id)",
		"issue_attributes_value_idx ON issue_attribute_records(workspace_key,field,value,issue_id)",
		"issue_labels_label_idx ON issue_label_records(workspace_key,label_id,issue_id)",
		"issue_subscribers_user_idx ON issue_subscriber_records(workspace_key,user_id,issue_id)",
		"issue_actors_user_idx ON issue_actor_records(workspace_key,user_id,issue_id)",
		"issue_permissions_subject_idx ON issue_permission_records(workspace_key,subject_type,subject_id,issue_id)",
		"issue_identifier_aliases_lookup_idx ON issue_identifier_aliases(workspace_key,identifier,issue_id)",
		issueTreeIndex[s.dialect],
		issueTeamTreeIndex[s.dialect],
	}
	for _, index := range indexes {
		statement := "CREATE INDEX IF NOT EXISTS " + index
		if s.dialect == "mysql" {
			// Online: reads and writes go on while a new index builds
			// (docs/operations.md, "Issue indexes added at startup").
			statement = "CREATE INDEX " + index + " ALGORITHM=INPLACE LOCK=NONE"
		}
		if _, err := s.db.ExecContext(ctx, statement); err != nil && !(s.dialect == "mysql" && isDuplicateIndex(err)) {
			return err
		}
	}
	// Priority ordering puts "No priority" (0) after Low (4); index the rank
	// so both the workspace and team lists read the page from the index
	// instead of sorting every matching row.
	rank := "(CASE WHEN priority=0 THEN 5 ELSE priority END)"
	statement := "CREATE INDEX IF NOT EXISTS issue_records_priority_rank_idx ON issue_records(workspace_key,archived," + rank + ",id)"
	if s.dialect == "mysql" {
		statement = "CREATE INDEX issue_records_priority_rank_idx ON issue_records(workspace_key,archived," + rank + ",id)"
	}
	if _, err := s.db.ExecContext(ctx, statement); err != nil && !(s.dialect == "mysql" && isDuplicateIndex(err)) {
		return err
	}
	return nil
}

const issueRecordInsert = `INSERT INTO issue_records(workspace_key,id,identifier,team_id,state_id,state_type,project_id,assignee_id,creator_id,cycle_id,parent_id,priority,sort_order,title,created_at,updated_at,archived,version,list_data,data) VALUES `
const issueRecordValuesSQL = `(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`
const issueRecordTimestamp = "2006-01-02T15:04:05.000000000Z"
const issueRecordUpdate = ` ON CONFLICT(workspace_key,id) DO UPDATE SET identifier=excluded.identifier,team_id=excluded.team_id,state_id=excluded.state_id,state_type=excluded.state_type,project_id=excluded.project_id,assignee_id=excluded.assignee_id,creator_id=excluded.creator_id,cycle_id=excluded.cycle_id,parent_id=excluded.parent_id,priority=excluded.priority,sort_order=excluded.sort_order,title=excluded.title,created_at=excluded.created_at,updated_at=excluded.updated_at,archived=excluded.archived,version=excluded.version,list_data=excluded.list_data,data=excluded.data`

func equalIssueRecordData(previous, next []byte) bool {
	if bytes.Equal(previous, next) {
		return true
	}
	if len(previous) == 0 {
		return false
	}
	var issue domain.Issue
	if json.Unmarshal(previous, &issue) != nil {
		return false
	}
	return equalDecodedIssueRecordData(issue, next)
}

// equalDecodedIssueRecordData is equalIssueRecordData's slow path for a
// stored payload its caller already decoded: the stored issue, normalized and
// encoded again, is the next payload.
func equalDecodedIssueRecordData(previous domain.Issue, next []byte) bool {
	raw, err := issueRecordDetail(previous)
	return err == nil && bytes.Equal(raw, next)
}

// issueRecordStored is the value a record's data column encodes.
func issueRecordStored(issue domain.Issue) domain.Issue {
	normalizeIssueRecord(&issue)
	// The agent session status is a read decoration of the task row.
	issue.AgentSessionState = ""
	// Usage counts belong to the label read model. Copying them into every
	// issue rewrites the entire labeled collection whenever its count changes.
	issue.Labels = slices.Clone(issue.Labels)
	for i := range issue.Labels {
		issue.Labels[i].IssueCount = 0
	}
	return issue
}

// issueRecordDetail is the data column issueRecordValues writes, without
// the list projection.
func issueRecordDetail(issue domain.Issue) ([]byte, error) {
	raw, err := marshalMetadataJSON(issueRecordStored(issue))
	if err != nil {
		return nil, err
	}
	// Issue JSON is parsed in SQL (descriptions, attachments), where
	// PostgreSQL refuses \u0000; title, description and the rest lose NUL.
	return StripJSONNUL(raw), nil
}

func issueRecordValues(workspace string, issue domain.Issue) ([]any, error) {
	issue = issueRecordStored(issue)
	raw, err := marshalMetadataJSON(issue)
	if err != nil {
		return nil, err
	}
	// Issue JSON is parsed in SQL (descriptions, attachments), where
	// PostgreSQL refuses \u0000; title, description and the rest lose NUL.
	raw = StripJSONNUL(raw)
	project, assignee, parent, cycle := "", "", "", ""
	if issue.Project != nil {
		project = issue.Project.ID
	}
	if issue.Assignee != nil {
		assignee = issue.Assignee.ID
	}
	if issue.ParentID != nil {
		parent = *issue.ParentID
	}
	if issue.CycleID != nil {
		cycle = *issue.CycleID
	}
	archived := 0
	if issue.ArchivedAt != nil {
		archived = 1
	}
	list, err := marshalMetadataJSON(issueListProjection(issue))
	if err != nil {
		return nil, err
	}
	list = StripJSONNUL(list)
	return []any{workspace, issue.ID, issue.Identifier, issue.Team.ID, issue.State.ID, issue.State.Type, project, assignee, issue.Creator.ID, cycle, parent, issue.Priority, issue.SortOrder, StripNUL(issue.Title), issue.CreatedAt.UTC().Format(issueRecordTimestamp), issue.UpdatedAt.UTC().Format(issueRecordTimestamp), archived, issue.Version, list, raw}, nil
}

// The bytes belong to this lock acquisition only. Any possible write
// since then (even a failed one, a savepoint or an earlier family row)
// forces the ordinary read. Rollback never rewinds metadataWrites.
type lockedIssueRows struct {
	tx        *sqlTx
	workspace string
	writes    uint64
	rows      map[string][]byte
}

func (s *SQLiteStore) writeIssueRecord(ctx context.Context, tx *sqlTx, workspace string, issue domain.Issue, metadata ...domain.Bootstrap) error {
	return s.writeIssueRecordLocked(ctx, tx, workspace, issue, lockedIssueRows{}, metadata...)
}

func (s *SQLiteStore) writeIssueRecordLocked(ctx context.Context, tx *sqlTx, workspace string, issue domain.Issue, prior lockedIssueRows, metadata ...domain.Bootstrap) error {
	admission := issueRecordWriteAdmission(ctx)
	releaseColumns, err := reserveIssueRecordColumns(ctx, admission, issue)
	if err != nil {
		return err
	}
	defer releaseColumns()
	values, err := s.issueRecordColumns(workspace, issue)
	if err != nil {
		return err
	}
	raw, ok := prior.rows[issue.ID]
	if !ok || prior.tx != tx || prior.workspace != workspace || tx.metadataWrites != prior.writes || ctx.Err() != nil {
		raw = nil
		err = tx.QueryRowContext(ctx, "SELECT data FROM issue_records WHERE workspace_key=? AND id=?", workspace, issue.ID).Scan(&raw)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	return s.persistIssueRecord(ctx, tx, workspace, issue, values, raw, metadata, false)
}

func (s *SQLiteStore) persistIssueRecord(ctx context.Context, tx *sqlTx, workspace string, issue domain.Issue, values []any, raw []byte, metadata []domain.Bootstrap, probeEmptyIndexes bool) error {
	admission := issueRecordWriteAdmission(ctx)
	next := values[len(values)-1].([]byte)
	if bytes.Equal(raw, next) {
		return nil
	}
	var old *issueStatsDimensions
	if len(raw) > 0 {
		release, err := reserveIssueRecordDecoding(ctx, admission, raw)
		if err != nil {
			return err
		}
		defer release()
		var previous domain.Issue
		if err := json.Unmarshal(raw, &previous); err != nil {
			return err
		}
		// Both normalized encodings preserve the version. A real version
		// change already proves that their data columns differ.
		version := previous.Version
		if version == 0 {
			version = 1
		}
		if version == issue.Version || issue.Version == 0 {
			compare := &issueRecordComparisonAdmission{ctx: ctx, store: admission}
			defer compare.close()
			if err := compare.encode(previous); err != nil {
				return err
			}
			if equalDecodedIssueRecordData(previous, next) {
				return nil
			}
			compare.endEncoding()
			if len(metadata) > 0 {
				equal, err := newIssueReferences(metadata[0]).equalDecodedOwned(previous, issue, compare)
				if err != nil || equal {
					return err
				}
			}
			compare.close()
		}
		old = issueStatsOf(previous)
	}
	if err := s.recordIssueFieldHistory(ctx, tx, workspace, []domain.Issue{issue}, map[string][]byte{issue.ID: raw}); err != nil {
		return err
	}
	delta := map[issueStatsKey]int64{}
	addIssueStats(delta, old, -1)
	addIssueStats(delta, issueStatsOf(issue), 1)
	if err := writeIssueStats(ctx, tx, workspace, delta); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, issueRecordInsert+issueRecordValuesSQL+issueRecordUpdate, values...); err != nil {
		return err
	}
	if err := syncApplicationTask(ctx, tx, workspace, issue, raw); err != nil {
		return err
	}
	if probeEmptyIndexes {
		var err error
		ctx, err = withEmptyIssueIndexes(ctx, tx, workspace, issue.ID)
		if err != nil {
			return err
		}
	}
	return syncIssueIndexes(ctx, tx, workspace, []domain.Issue{issue})
}

func (s *SQLiteStore) readIssueRecords(ctx context.Context, workspace string) ([]domain.Issue, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT data FROM issue_records WHERE workspace_key=? ORDER BY collection_order,id`, workspace)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	issues := []domain.Issue{}
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var issue domain.Issue
		if err := json.Unmarshal(raw, &issue); err != nil {
			return nil, err
		}
		normalizeIssueRecord(&issue)
		issues = append(issues, issue)
	}
	return issues, rows.Err()
}

// Bootstrap keeps only list fields while it computes viewer visibility and
// counts. Full issue bodies are fetched in bounded batches during encoding.
func (s *SQLiteStore) BootstrapOutline(ctx context.Context, workspace, userID string) (domain.Bootstrap, error) {
	reader, data, ok := s.workspaceReadSource(ctx, workspace)
	if !ok {
		return data, ErrAuthForbidden
	}
	deleted, err := readIssueLabelTombstones(ctx, reader, data.Workspace.URLKey, nil, nil, "")
	if err != nil {
		return data, err
	}
	rows, err := reader.QueryContext(ctx, `SELECT COALESCE(list_data,data) FROM issue_records WHERE workspace_key=? ORDER BY collection_order,id`, data.Workspace.URLKey)
	if err != nil {
		return data, err
	}
	data.Issues = []domain.Issue{}
	for rows.Next() {
		var raw []byte
		var issue domain.Issue
		if err := rows.Scan(&raw); err != nil {
			rows.Close()
			return data, err
		}
		if err := json.Unmarshal(raw, &issue); err != nil {
			rows.Close()
			return data, err
		}
		normalizeIssueRecord(&issue)
		data.Issues = append(data.Issues, issueListProjection(hideDeletedIssueLabels(issue, deleted)))
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return data, err
	}
	refreshIssueReferences(&data)
	if userID != "" {
		data, ok, err = s.projectBootstrapForUser(ctx, data, userID)
		if err != nil {
			return data, err
		}
		if !ok {
			return data, ErrAuthForbidden
		}
	} else {
		data.ViewerRole = "admin"
		refreshResourceCounts(&data)
	}
	return data, nil
}

func normalizeIssueRecord(issue *domain.Issue) {
	if issue.Version == 0 {
		issue.Version = 1
	}
	if issue.Reactions == nil {
		issue.Reactions = map[string][]string{}
	}
	if issue.Labels == nil {
		issue.Labels = []domain.IssueLabel{}
	}
	if issue.SubscriberIDs == nil {
		issue.SubscriberIDs = []string{}
	}
	if issue.SubIssueIDs == nil {
		issue.SubIssueIDs = []string{}
	}
	if issue.Relations == nil {
		issue.Relations = []domain.IssueRelation{}
	}
	if issue.Attachments == nil {
		issue.Attachments = []domain.Attachment{}
	}
}

// ImportIssues is an offline seeding tool. It writes bounded batches without building a workspace-sized value.
// Existing IDs are updated atomically with their label index entries.
func (s *SQLiteStore) ImportIssues(ctx context.Context, workspace string, issues []domain.Issue) error {
	if len(issues) > 1000 {
		return fmt.Errorf("issue import batch exceeds 1000 records")
	}
	if len(issues) == 0 {
		return nil
	}
	encoded := make(map[string][]byte, len(issues))
	totalBytes := 0
	for _, issue := range issues {
		if issue.ID == "" {
			return fmt.Errorf("issue import requires non-empty IDs")
		}
		values, err := s.issueRecordColumns(workspace, issue)
		if err != nil {
			return err
		}
		raw := values[len(values)-1].([]byte)
		totalBytes += len(raw)
		if len(raw) > 1<<20 || totalBytes > 16<<20 {
			return fmt.Errorf("issue import exceeds 1 MiB per issue or 16 MiB per transaction")
		}
		encoded[issue.ID] = raw
	}
	if _, ok, err := s.WorkspaceMetadataScoped(ctx, workspace, MetadataRecordScope{}); err != nil {
		return err
	} else if !ok {
		return fmt.Errorf("workspace not found")
	}
	tx, err := s.lockWorkspaceWritesTx(ctx)
	if err != nil {
		return err
	}
	defer s.unlockWorkspaceWrites()
	defer tx.Rollback()
	ids := []string{}
	seen := map[string]bool{}
	for _, issue := range issues {
		if !seen[issue.ID] {
			ids = append(ids, issue.ID)
			seen[issue.ID] = true
		}
	}
	if len(ids) != len(issues) {
		return fmt.Errorf("duplicate IDs in issue import batch")
	}
	clause, args := bindList("id", ids)
	var existing int
	delta := map[issueStatsKey]int64{}
	unchanged := map[string]bool{}
	rows, err := tx.QueryContext(ctx, `SELECT id,data FROM issue_records WHERE workspace_key=? AND `+clause, append([]any{workspace}, args...)...)
	if err != nil {
		return err
	}
	for rows.Next() {
		var id string
		var raw []byte
		if err := rows.Scan(&id, &raw); err != nil {
			rows.Close()
			return err
		}
		existing++
		if equalIssueRecordData(raw, encoded[id]) {
			unchanged[id] = true
			continue
		}
		var previous domain.Issue
		if err := json.Unmarshal(raw, &previous); err != nil {
			rows.Close()
			return err
		}
		addIssueStats(delta, issueStatsOf(previous), -1)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	changed := make([]domain.Issue, 0, len(issues))
	for _, issue := range issues {
		if unchanged[issue.ID] {
			continue
		}
		changed = append(changed, issue)
		addIssueStats(delta, issueStatsOf(issue), 1)
	}
	if len(changed) == 0 {
		return nil
	}
	if err := s.importIssueRecordBatch(ctx, tx, workspace, changed); err != nil {
		return err
	}
	if err := writeIssueStats(ctx, tx, workspace, delta); err != nil {
		return err
	}
	maxNumber := 0
	for _, issue := range issues {
		maxNumber = max(maxNumber, issue.Number)
	}
	if err := writeIssueNumber(ctx, tx, workspace, maxNumber); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO issue_collection_counts(workspace_key,total) VALUES(?,?) ON CONFLICT(workspace_key) DO UPDATE SET total=issue_collection_counts.total+excluded.total`, workspace, len(ids)-existing); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.refreshImportedIssueStatistics(ctx)
	return nil
}

// refreshImportedIssueStatistics analyzes the issue tables on Postgres once
// imports have changed more rows than their statistics describe. Postgres
// takes no index hints, and an index built on an empty table records it as
// empty until autovacuum analyzes it, so lookups by parent or id (sub-issue
// walks, parent checks) would scan the workspace once per row meanwhile.
// SQLite and MySQL name their indexes instead. Each refresh at least doubles
// the rows described, so a large import analyzes a handful of times.
func (s *SQLiteStore) refreshImportedIssueStatistics(ctx context.Context) {
	if s.dialect != "postgres" {
		return
	}
	var behind bool
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(t.n_mod_since_analyze > GREATEST(c.reltuples, 1000), false) FROM pg_stat_user_tables t JOIN pg_class c ON c.oid=t.relid WHERE t.schemaname=current_schema() AND t.relname='issue_records'`).Scan(&behind)
	if err != nil || !behind {
		return
	}
	// Best effort: autovacuum analyzes later in any case.
	_, _ = s.db.ExecContext(ctx, `ANALYZE issue_records, issue_attribute_records, issue_label_records`)
}

func writeIssueNumber(ctx context.Context, tx *sqlTx, workspace string, number int) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO issue_number_sequences(workspace_key,last_number) VALUES(?,?) ON CONFLICT(workspace_key) DO UPDATE SET last_number=CASE WHEN issue_number_sequences.last_number>excluded.last_number THEN issue_number_sequences.last_number ELSE excluded.last_number END`, workspace, number)
	return err
}

func (s *SQLiteStore) migrateIssueSequences(ctx context.Context) error {
	for workspace := range s.workspaces {
		var exists int
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM issue_number_sequences WHERE workspace_key=?`, workspace).Scan(&exists); err != nil {
			return err
		}
		if exists > 0 {
			continue
		}
		expression := `CAST(json_extract(data,'$.number') AS INTEGER)`
		if s.dialect == "mysql" {
			expression = `CAST(JSON_UNQUOTE(JSON_EXTRACT(CONVERT(data USING utf8mb4),'$.number')) AS UNSIGNED)`
		}
		if s.dialect == "postgres" {
			expression = `CAST(flow_utf8(data)::jsonb->>'number' AS BIGINT)`
		}
		if _, err := s.db.ExecContext(ctx, `INSERT INTO issue_number_sequences(workspace_key,last_number) SELECT ?,COALESCE(MAX(`+expression+`),0) FROM issue_records WHERE workspace_key=? ON CONFLICT(workspace_key) DO UPDATE SET last_number=excluded.last_number`, workspace, workspace); err != nil {
			return err
		}
	}
	return nil
}

func (s *SQLiteStore) importIssueRecordBatch(ctx context.Context, tx *sqlTx, workspace string, issues []domain.Issue, orders ...map[string]int) error {
	return s.insertIssueRecordBatch(ctx, tx, workspace, issues, true, orders...)
}

func (s *SQLiteStore) insertIssueRecordBatch(ctx context.Context, tx *sqlTx, workspace string, issues []domain.Issue, upsert bool, orders ...map[string]int) error {
	if prepared, _ := ctx.Value(legacyIssueHistoryPreparedKey{}).(bool); !prepared {
		if err := s.recordIssueFieldHistory(ctx, tx, workspace, issues, nil); err != nil {
			return err
		}
	}
	if err := tx.holdExpectedAuthzEpochForIssues(ctx, workspace, issues); err != nil {
		return err
	}
	insert, tuple, update := issueRecordInsert, issueRecordValuesSQL, issueRecordUpdate
	if len(orders) > 0 {
		insert = strings.TrimSuffix(insert, ") VALUES ") + ",collection_order) VALUES "
		tuple = strings.TrimSuffix(tuple, ")") + ",?)"
		update += ",collection_order=excluded.collection_order"
	}
	if !upsert {
		update = ""
	}
	for start := 0; start < len(issues); {
		end := start
		size := 0
		var args []any
		var tuples []string
		var releases []func()
		releaseBatch := func() {
			for _, release := range releases {
				release()
			}
			releases = nil
		}
		defer releaseBatch()
		for end < len(issues) && end-start < 100 {
			release, err := reserveIssueRecordEncoding(ctx, issueRecordWriteAdmission(ctx), issues[end], nil)
			if err != nil {
				if end > start && errors.Is(err, ErrMetadataWorkBudget) {
					// Flush the admitted arguments before retrying this row.
					// A legal large row need not fit beside 99 other encodings.
					break
				}
				releaseBatch()
				return err
			}
			values, err := s.issueRecordColumns(workspace, issues[end])
			if err != nil {
				release()
				releaseBatch()
				return err
			}
			raw := values[len(values)-1].([]byte)
			if end > start && size+len(raw) > issueRecordBatchBytes {
				release()
				break
			}
			releases = append(releases, release)
			size += len(raw)
			if len(orders) > 0 {
				values = append(values, orders[0][issues[end].ID])
			}
			args = append(args, values...)
			tuples = append(tuples, tuple)
			end++
		}
		if _, err := tx.ExecContext(ctx, insert+strings.Join(tuples, ",")+update, args...); err != nil {
			releaseBatch()
			return err
		}
		releaseBatch()
		start = end
	}
	return syncIssueIndexes(ctx, tx, workspace, issues)
}

func (s *SQLiteStore) issueCollectionCounts(ctx context.Context) (map[string]int, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT workspace_key,total FROM issue_collection_counts`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	values := map[string]int{}
	for rows.Next() {
		var workspace string
		var count int
		if err := rows.Scan(&workspace, &count); err != nil {
			return nil, err
		}
		values[workspace] = count
	}
	return values, rows.Err()
}

var workspaceMetadataClones atomic.Int64

// WorkspaceMetadataClonesForTesting counts full WorkspaceMetadata projections.
func WorkspaceMetadataClonesForTesting() int64 { return workspaceMetadataClones.Load() }

// WorkspaceMetadata does not load the issue collection. Query endpoints must use
// this projection instead of the compatibility full-bootstrap API.
func (s *SQLiteStore) WorkspaceMetadata(workspace string) (domain.Bootstrap, bool) {
	return s.WorkspaceMetadataForRead(context.Background(), workspace)
}

// WorkspaceMetadataForRead uses the caller's explicit snapshot-buffer lifetime.
// Callers without one retain the ordinary owned-snapshot behavior.
func (s *SQLiteStore) WorkspaceMetadataForRead(ctx context.Context, workspace string) (domain.Bootstrap, bool) {
	if view, release, handled := s.coldProjectionView(ctx, "WorkspaceMetadata", workspace); handled {
		defer release()
		if view == nil {
			return domain.Bootstrap{}, false
		}
		return view.WorkspaceMetadataForRead(ctx, view.lastWorkspaceKey)
	}
	if s.skeletalRead("WorkspaceMetadata") {
		return domain.Bootstrap{}, false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if workspace == "" {
		workspace = s.lastWorkspaceKey
	}
	data, ok := s.workspaces[workspace]
	if !ok {
		return domain.Bootstrap{}, false
	}
	// Skip heavy collections; clone the rest while the read lock is held so a
	// concurrent mutateTeamMetadata writer cannot race cloneBootstrap.
	data.Issues = nil
	data.Activities = nil
	data.Comments = nil
	data.Notifications = nil
	data.NotificationDeliveries = nil
	if testing.Testing() {
		workspaceMetadataClones.Add(1)
	}
	clone := CloneHydratedReadSnapshot(ctx, data)
	clone.Issues = []domain.Issue{}
	clone.Activities = map[string][]domain.ActivityEvent{}
	clone.Comments = map[string][]domain.Comment{}
	clone.Notifications = []domain.Notification{}
	clone.NotificationDeliveries = []domain.NotificationDelivery{}
	return clone, true
}
