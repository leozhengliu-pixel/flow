package store

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"

	"flow/api/internal/domain"
)

func (s *SQLiteStore) HasNotificationDeliveries(ctx context.Context, workspace string) bool {
	var id string
	return s.db.QueryRowContext(ctx, `SELECT id FROM workspace_content_records WHERE workspace_key=? AND kind='delivery' LIMIT 1`, workspace).Scan(&id) == nil
}

func (s *SQLiteStore) ResourceComment(ctx context.Context, workspace, resource, id string) (domain.Comment, error) {
	var raw []byte
	var comment domain.Comment
	filter, args := s.deliveryOwnerFilter(ctx, workspace, []any{workspace, resource, id})
	err := s.db.QueryRowContext(ctx, `SELECT data FROM workspace_content_records WHERE workspace_key=? AND kind='comment' AND resource_id=? AND id=?`+filter, args...).Scan(&raw)
	if err != nil {
		return comment, err
	}
	err = json.Unmarshal(raw, &comment)
	return comment, err
}

func (s *SQLiteStore) WalkContentRecords(ctx context.Context, workspace, kind string, visit func(string, json.RawMessage) error) error {
	return s.WalkContentRecordsForResources(ctx, workspace, kind, nil, visit)
}

// WalkContentRecordsForResources keeps collection order over an already
// authorized selection. A nil selection walks the original collection.
func (s *SQLiteStore) WalkContentRecordsForResources(ctx context.Context, workspace, kind string, resources []string, visit func(string, json.RawMessage) error) error {
	var reader metadataReader = s.db
	if snapshot, ok := ctx.Value(workspaceReadKey{}).(workspaceRead); ok && snapshot.workspace == workspace {
		reader = snapshot.reader
	}
	if resources == nil {
		return walkContentRecords(ctx, reader, workspace, kind, nil, visit)
	}
	const resourceBatch = 500
	for batch := range slices.Chunk(resources, resourceBatch) {
		if err := walkContentRecords(ctx, reader, workspace, kind, batch, visit); err != nil {
			return err
		}
	}
	return ctx.Err()
}

func walkContentRecords(ctx context.Context, reader metadataReader, workspace, kind string, resources []string, visit func(string, json.RawMessage) error) error {
	query := `SELECT resource_id,data FROM workspace_content_records WHERE workspace_key=? AND kind=?`
	args := []any{workspace, kind}
	if resources != nil {
		clause, ids := bindList("resource_id", resources)
		query += " AND " + clause
		args = append(args, ids...)
	}
	rows, err := reader.QueryContext(ctx, query+` ORDER BY resource_id,created_at,id`, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var resource string
		// Scan into []byte: rows written as TEXT (older SQLite json_set
		// batch updates) do not scan into json.RawMessage.
		var raw []byte
		if err := rows.Scan(&resource, &raw); err != nil {
			return err
		}
		if err := visit(resource, json.RawMessage(raw)); err != nil {
			return err
		}
	}
	return rows.Err()
}

func (s *SQLiteStore) CommentResource(ctx context.Context, workspace, id string) (string, domain.Comment, error) {
	var resource string
	var raw []byte
	var comment domain.Comment
	err := s.db.QueryRowContext(ctx, `SELECT resource_id,data FROM workspace_content_records WHERE workspace_key=? AND kind='comment' AND id=?`, workspace, id).Scan(&resource, &raw)
	if err != nil {
		return resource, comment, err
	}
	err = json.Unmarshal(raw, &comment)
	return resource, comment, err
}

// ResourceComments returns IssueContent's comments without reading the
// resource's activity, for a caller that answers with the comments alone.
func (s *SQLiteStore) ResourceComments(ctx context.Context, workspace, id string) ([]domain.Comment, error) {
	comments, err := readContentRecords[domain.Comment](ctx, s, workspace, "comment", &id)
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(comments[id]))
	for _, comment := range comments[id] {
		ids = append(ids, comment.User.ID)
	}
	refs, err := s.readIssueReferences(ctx, workspace, ids)
	if err != nil {
		return nil, err
	}
	for i, comment := range comments[id] {
		if user, ok := refs.users[comment.User.ID]; ok {
			comments[id][i].User = user
		}
	}
	return comments[id], nil
}

func (s *SQLiteStore) IssueContent(ctx context.Context, workspace, id string) ([]domain.Comment, []domain.ActivityEvent, error) {
	comments, err := readContentRecords[domain.Comment](ctx, s, workspace, "comment", &id)
	if err != nil {
		return nil, nil, err
	}
	activities, err := readContentRecords[domain.ActivityEvent](ctx, s, workspace, "activity", &id)
	if err != nil {
		return nil, nil, err
	}
	ids := []string{}
	for _, comment := range comments[id] {
		ids = append(ids, comment.User.ID)
	}
	for _, activity := range activities[id] {
		ids = append(ids, activity.Actor.ID)
	}
	refs, err := s.readIssueReferences(ctx, workspace, ids)
	if err != nil {
		return nil, nil, err
	}
	for i, comment := range comments[id] {
		if user, ok := refs.users[comment.User.ID]; ok {
			comments[id][i].User = user
		}
	}
	for i, activity := range activities[id] {
		if user, ok := refs.users[activity.Actor.ID]; ok {
			activities[id][i].Actor = user
		}
	}
	return comments[id], activities[id], nil
}

func (s *SQLiteStore) ensureContentRecords(ctx context.Context) error {
	blob := "BLOB"
	if s.dialect == "mysql" {
		blob = "LONGBLOB"
	}
	if s.dialect == "postgres" {
		blob = "BYTEA"
	}
	_, err := s.db.ExecContext(ctx, fmt.Sprintf(`CREATE TABLE IF NOT EXISTS workspace_content_records(workspace_key VARCHAR(191) NOT NULL,kind VARCHAR(24) NOT NULL,resource_id VARCHAR(191) NOT NULL,id VARCHAR(191) NOT NULL,created_at VARCHAR(40) NOT NULL,data %s NOT NULL,PRIMARY KEY(workspace_key,kind,resource_id,id))`, blob))
	if err != nil {
		return err
	}
	for _, column := range []string{"owner_id VARCHAR(191)", "parent_id VARCHAR(191)", "status VARCHAR(32)", "next_attempt_at VARCHAR(40)"} {
		if _, err := s.db.ExecContext(ctx, `ALTER TABLE workspace_content_records ADD COLUMN `+column+` NOT NULL DEFAULT ''`); err != nil && !strings.Contains(strings.ToLower(err.Error()), "duplicate column") && !strings.Contains(strings.ToLower(err.Error()), "already exists") {
			return err
		}
	}
	if _, err := s.db.ExecContext(ctx, `ALTER TABLE workspace_content_records ADD COLUMN record_version INTEGER NOT NULL DEFAULT 0`); err != nil && !strings.Contains(strings.ToLower(err.Error()), "duplicate column") && !strings.Contains(strings.ToLower(err.Error()), "already exists") {
		return err
	}
	// Cycle history reads the activities that moved an issue between cycles.
	// They are indexed in their own sparse table so the cycle graph never
	// parses every activity row in the workspace (cycle_graph_history.go).
	if _, err := s.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS issue_activity_cycles(workspace_key VARCHAR(191) NOT NULL,activity_id VARCHAR(191) NOT NULL,cycle_id VARCHAR(191) NOT NULL,issue_id VARCHAR(191) NOT NULL,PRIMARY KEY(workspace_key,activity_id,cycle_id))`); err != nil {
		return err
	}
	for _, index := range []string{"content_resource_order_idx ON workspace_content_records(workspace_key,kind,resource_id,created_at,id)", "content_owner_idx ON workspace_content_records(workspace_key,kind,owner_id,created_at,id)", "content_parent_idx ON workspace_content_records(workspace_key,kind,parent_id,id)", "content_identity_idx ON workspace_content_records(workspace_key,kind,id)", "content_status_idx ON workspace_content_records(workspace_key,kind,status,next_attempt_at,id)", "content_version_idx ON workspace_content_records(record_version,workspace_key,kind,id)", "issue_activity_cycles_cycle_idx ON issue_activity_cycles(workspace_key,cycle_id,issue_id)"} {
		prefix := "CREATE INDEX IF NOT EXISTS "
		if s.dialect == "mysql" {
			prefix = "CREATE INDEX "
		}
		if _, err := s.db.ExecContext(ctx, prefix+index); err != nil && !(s.dialect == "mysql" && isDuplicateIndex(err)) {
			return err
		}
	}
	return nil
}

func encodedContentRecordIdentity(raw []byte) (string, string, error) {
	var identity struct {
		ID        string `json:"id"`
		CreatedAt string `json:"createdAt"`
	}
	err := json.Unmarshal(raw, &identity)
	return identity.ID, identity.CreatedAt, err
}

type lockedContentRow struct {
	batch          *issueContentBatch
	raw            []byte
	version        int
	versionUnknown bool
	exists         bool
}

func writeContentRecord[T any](ctx context.Context, tx *sqlTx, workspace, kind, resource string, item T, locked ...lockedContentRow) error {
	var owner *ResourceRead
	if store := issueRecordWriteAdmission(ctx); store != nil {
		owner = &ResourceRead{store: store}
		defer owner.Close()
		ctx = context.WithValue(ctx, legacyContentWriteBudgetKey{}, store)
	}
	raw, err := encodeOwnedMetadataValue(ctx, owner, item)
	if err != nil {
		return err
	}
	if owner != nil {
		work, err := metadataOffloadAssemblyWork(ctx, raw, 4)
		if err != nil {
			return err
		}
		if err := owner.reserve(ctx, work); err != nil {
			return err
		}
	}
	id, _, err := encodedContentRecordIdentity(raw)
	if err != nil {
		return err
	}
	return writeEncodedContentRecord(ctx, tx, workspace, kind, resource, id, raw, locked...)
}

type issueActivityPageKey struct{}

// Only independent new activities share a page. Use the strict key check on
// every database because cycle references are keyed by activity ID alone.
func writeIssueActivities(ctx context.Context, tx *sqlTx, workspace string, activities map[string][]domain.ActivityEvent, heads map[string]domain.ActivityEvent) error {
	if store := issueRecordWriteAdmission(ctx); store != nil && len(activities) > 1 {
		ctx = context.WithValue(ctx, legacyContentWriteBudgetKey{}, store)
	}
	resources := maps.Keys(activities)
	page, release := issueContentPage(ctx, len(activities) > 1 && len(activities) <= 1000)
	defer release()
	if page != nil && page.limit > 1 {
		for resource, items := range activities {
			head, loaded := heads[resource]
			if len(items) == 2 && loaded && reflect.DeepEqual(head, items[0]) {
				items = items[1:]
			}
			if len(items) != 1 || items[0].UpdatedAt != nil || loaded && items[0].ID == head.ID {
				page.limit = 1
				break
			}
		}
		if page.limit == 1 || !distinctImportContent("mysql", activities, nil) ||
			tx.dialect == "mysql" && (tx.readImportPacket(ctx) != nil || tx.importPacket < 4<<20) {
			release()
			page = nil
		} else {
			resources = slices.Values(sortedKeys(activities))
			ctx = context.WithValue(ctx, issueContentPageKey{}, page)
			ctx = context.WithValue(ctx, issueActivityPageKey{}, page)
		}
	}
	for resource := range resources {
		for _, item := range activities[resource] {
			if head, exists := heads[resource]; exists && item.ID == head.ID {
				delete(heads, resource)
				if reflect.DeepEqual(head, item) {
					continue
				}
			}
			write := func() error { return writeContentRecord(ctx, tx, workspace, "activity", resource, item) }
			if err := page.writeRow(ctx, tx, release, write); err != nil {
				return err
			}
		}
	}
	return page.flush(ctx, tx)
}

func writeEncodedContentRecord(ctx context.Context, tx *sqlTx, workspace, kind, resource, id string, raw []byte, locked ...lockedContentRow) error {
	raw = StripJSONNUL(raw) // as stored (buildContentRecordRow), for the comparison below
	var previous []byte
	var version int
	var err error
	budgetStore, bounded := ctx.Value(legacyContentWriteBudgetKey{}).(*SQLiteStore)
	// A comparison lock proves the body only. Equal bytes still need
	// the storage version to decide whether to rewrite the row.
	useLocked := len(locked) != 0 && (!locked[0].exists || locked[0].raw != nil)
	if useLocked && !(locked[0].versionUnknown && bytes.Equal(locked[0].raw, raw)) {
		before := locked[0]
		previous, version = before.raw, before.version
		if !before.exists {
			err = sql.ErrNoRows
		} else if bounded {
			owner := &ResourceRead{store: budgetStore}
			defer owner.Close()
			cost, err := metadataAggregatePayloadJSONWork(ctx, previous)
			if err != nil {
				return err
			}
			if err := owner.reserve(ctx, cost); err != nil {
				return err
			}
		}
	} else if bounded {
		var release func()
		previous, version, release, err = readLegacyContentBefore(ctx, tx, workspace, kind, resource, id, budgetStore)
		defer release()
	} else {
		err = tx.QueryRowContext(ctx, `SELECT data,record_version FROM workspace_content_records WHERE workspace_key=? AND kind=? AND resource_id=? AND id=?`, workspace, kind, resource, id).Scan(&previous, &version)
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err == nil && version == 1 && bytes.Equal(previous, raw) {
		return nil
	}
	existed := err == nil
	row, err := buildContentRecordRow(workspace, kind, resource, raw)
	if err != nil {
		return err
	}
	if page, _ := ctx.Value(issueActivityPageKey{}).(*issueContentBatch); page != nil && page.limit > 1 {
		if !existed && len(row.cycleRefs) == 0 {
			return page.add(ctx, tx, row)
		}
		if err := page.flush(ctx, tx); err != nil {
			return err
		}
	}
	if len(locked) > 0 && locked[0].batch != nil {
		if row.id != id {
			return ErrConcurrentWrite
		}
		row.insertOnly = !existed
		if row.insertOnly && ctx.Value(documentCommentInboxKey{}) != nil {
			// Scoped inserts replace individual upserts. Keep their suffix
			// charge and let the page signal each successful insert once.
			if err := tx.admitStatementWriteBytes(len(contentRecordUpsertSuffix)); err != nil {
				return err
			}
		} else {
			tx.noteNotificationRow(row, previous, existed)
		}
		return locked[0].batch.add(ctx, tx, row)
	}
	if !existed && ctx.Value(issueInboxWriteKey{}) == true {
		// Individual Inbox inserts keep the same byte charge and conflict checks as a page.
		if row.id != id {
			return ErrConcurrentWrite
		}
		if err := tx.admitStatementWriteBytes(len(contentRecordUpsertSuffix)); err != nil {
			return err
		}
		row.insertOnly = true
		err = writeContentRecordRows(ctx, tx, []contentRecordRow{row})
	} else {
		_, err = tx.ExecContext(ctx, contentRecordUpsertPrefix+contentRecordTuple+contentRecordUpsertSuffix, row.args()...)
	}
	if err == nil {
		tx.noteNotificationRow(row, previous, existed)
	}
	if err == nil && row.actorID != "" {
		_, err = tx.ExecContext(ctx, issueActorUpsertPrefix+issueActorTuple+issueActorUpsertSuffix, workspace, resource, row.actorID, row.actorAt)
	}
	if err == nil && kind == "comment" {
		err = syncApplicationMentions(ctx, tx, workspace, resource, raw)
	}
	if err == nil {
		err = syncActivityCycleRefs(ctx, tx, row)
	}
	return err
}

const (
	contentRecordUpsertPrefix = `INSERT INTO workspace_content_records(workspace_key,kind,resource_id,id,created_at,data,owner_id,parent_id,status,next_attempt_at,record_version) VALUES `
	contentRecordTuple        = `(?,?,?,?,?,?,?,?,?,?,1)`
	contentRecordUpsertSuffix = ` ON CONFLICT(workspace_key,kind,resource_id,id) DO UPDATE SET created_at=excluded.created_at,data=excluded.data,owner_id=excluded.owner_id,parent_id=excluded.parent_id,status=excluded.status,next_attempt_at=excluded.next_attempt_at,record_version=excluded.record_version`
	issueActorUpsertPrefix    = `INSERT INTO issue_actor_records(workspace_key,issue_id,user_id,last_at) VALUES `
	issueActorTuple           = `(?,?,?,?)`
	issueActorUpsertSuffix    = ` ON CONFLICT(workspace_key,issue_id,user_id) DO UPDATE SET last_at=CASE WHEN issue_actor_records.last_at>excluded.last_at THEN issue_actor_records.last_at ELSE excluded.last_at END`
)

// contentRecordRow is one workspace_content_records row with its derived
// index columns (and, for activities, the issue actor it records).
type contentRecordRow struct {
	insertOnly                             bool
	workspace, kind, resource, id, created string
	raw                                    []byte
	owner, parent, status, nextAttempt     string
	actorID, actorAt                       string
	// cycleRefs are the cycles an activity row says the issue was moved to
	// or from; they are indexed in issue_activity_cycles.
	cycleRefs []string
}

func (row contentRecordRow) args() []any {
	return []any{row.workspace, row.kind, row.resource, row.id, row.created, row.raw, row.owner, row.parent, row.status, row.nextAttempt}
}

func buildContentRecordRow(workspace, kind, resource string, raw []byte) (contentRecordRow, error) {
	// Content JSON is parsed in SQL (notification state), where PostgreSQL
	// refuses \u0000: comments and other bodies lose NUL.
	raw = StripJSONNUL(raw)
	row := contentRecordRow{workspace: workspace, kind: kind, resource: resource, raw: raw}
	var identity struct {
		ID             string      `json:"id"`
		CreatedAt      string      `json:"createdAt"`
		RecipientID    string      `json:"recipientId"`
		NotificationID string      `json:"notificationId"`
		ParentID       *string     `json:"parentId"`
		Status         string      `json:"status"`
		NextAttemptAt  *time.Time  `json:"nextAttemptAt"`
		Actor          domain.User `json:"actor"`
		User           domain.User `json:"user"`
	}
	if err := json.Unmarshal(raw, &identity); err != nil {
		return row, err
	}
	row.id, row.created = identity.ID, identity.CreatedAt
	owner := identity.RecipientID
	if owner == "" {
		owner = identity.Actor.ID
	}
	if owner == "" {
		owner = identity.User.ID
	}
	parent := identity.NotificationID
	if parent == "" && identity.ParentID != nil {
		parent = *identity.ParentID
	}
	nextAttempt := ""
	if identity.NextAttemptAt != nil {
		nextAttempt = identity.NextAttemptAt.UTC().Format(issueRecordTimestamp)
	}
	if kind == "notification" {
		var notification domain.Notification
		if err := json.Unmarshal(raw, &notification); err != nil {
			return row, err
		}
		identity.Status = "unread"
		if notification.ReadAt != nil {
			identity.Status = "read"
		}
		if notification.ArchivedAt != nil {
			identity.Status = "archived"
		}
		if notification.DeletedAt != nil {
			identity.Status = "deleted"
		}
		if notification.SnoozedUntil != nil {
			nextAttempt = notification.SnoozedUntil.UTC().Format(issueRecordTimestamp)
		}
	}
	if date, err := time.Parse(time.RFC3339Nano, row.created); err == nil {
		row.created = date.UTC().Format(issueRecordTimestamp)
	}
	row.owner, row.parent, row.status, row.nextAttempt = owner, parent, identity.Status, nextAttempt
	if kind == "activity" {
		var activity domain.ActivityEvent
		if err := json.Unmarshal(raw, &activity); err != nil {
			return row, err
		}
		if activity.Actor.ID != "" {
			row.actorID, row.actorAt = activity.Actor.ID, activity.CreatedAt.UTC().Format(issueRecordTimestamp)
		}
		for _, field := range []string{"cycle", "cycleBefore", "initialCycle"} {
			if value := strings.TrimSpace(activity.Metadata[field]); value != "" && !slices.Contains(row.cycleRefs, value) {
				row.cycleRefs = append(row.cycleRefs, value)
			}
		}
	}
	return row, nil
}

type importContentKey struct{}

const activityCycleDelete = `DELETE FROM issue_activity_cycles WHERE workspace_key=? AND activity_id`
const activityCycleInsert = `INSERT INTO issue_activity_cycles(workspace_key,activity_id,cycle_id,issue_id) VALUES`
const activityCycleConflict = ` ON CONFLICT DO NOTHING`

// syncActivityCycleRefs keeps issue_activity_cycles equal to the cycle
// references of one activity row. An edit that drops a reference removes it.
func syncActivityCycleRefs(ctx context.Context, tx *sqlTx, row contentRecordRow) error {
	if row.kind != "activity" {
		return nil
	}
	if _, err := tx.ExecContext(ctx, activityCycleDelete+"=?", row.workspace, row.id); err != nil {
		return err
	}
	for _, cycle := range row.cycleRefs {
		if _, err := tx.ExecContext(ctx, activityCycleInsert+"(?,?,?,?)"+activityCycleConflict, row.workspace, row.id, cycle, row.resource); err != nil {
			return err
		}
	}
	return nil
}

// syncActivityCycleRefRows is syncActivityCycleRefs for a batch: one delete
// per chunk and one multi-row insert of the references.
func syncActivityCycleRefRows(ctx context.Context, tx *sqlTx, rows []contentRecordRow) error {
	activities := []contentRecordRow{}
	for _, row := range rows {
		if row.kind == "activity" {
			activities = append(activities, row)
		}
	}
	if len(activities) == 0 {
		return nil
	}
	ids := make([]string, len(activities))
	for i, row := range activities {
		ids[i] = row.id
	}
	workspaces := make([]string, len(activities))
	for i, row := range activities {
		workspaces[i] = row.workspace
	}
	// Activities in one write all belong to one workspace.
	args := []any{workspaces[0]}
	marks := make([]string, len(ids))
	for i, id := range ids {
		marks[i] = "?"
		args = append(args, id)
	}
	if !activities[0].insertOnly || ctx.Value(importContentKey{}) != nil || tx.rolloverActivities != nil {
		if _, err := tx.ExecContext(ctx, activityCycleDelete+" IN ("+strings.Join(marks, ",")+`)`, args...); err != nil {
			return err
		}
	}
	tuples := []string{}
	insertArgs := []any{}
	for _, row := range activities {
		for _, cycle := range row.cycleRefs {
			tuples = append(tuples, "(?,?,?,?)")
			insertArgs = append(insertArgs, row.workspace, row.id, cycle, row.resource)
		}
	}
	if len(tuples) == 0 {
		return nil
	}
	_, err := tx.ExecContext(ctx, activityCycleInsert+" "+strings.Join(tuples, ",")+activityCycleConflict, insertArgs...)
	return err
}

// writeContentRecordRows upserts rows (and their issue actors) with
// multi-row statements; it is writeContentRecord without the per-record
// unchanged check, for rows known to need rewriting.
// contentRecordRowFor encodes item as a content record row for writeContentRecordRows.
func contentRecordRowFor[T any](workspace, kind, resource string, item T) (contentRecordRow, error) {
	raw, err := marshalMetadataJSON(item)
	if err != nil {
		return contentRecordRow{}, err
	}
	return buildContentRecordRow(workspace, kind, resource, raw)
}

const contentRecordWriteBatchSize = 200
const issueContentPageBytes = 5<<20 + 2048*contentRecordWriteBatchSize

func writeContentRecordRows(ctx context.Context, tx *sqlTx, rows []contentRecordRow) error {
	const chunk = contentRecordWriteBatchSize
	activityPage := ctx.Value(issueActivityPageKey{}) != nil
	type actorKey struct{ workspace, issue, user string }
	actors := map[actorKey]string{}
	actorOrder := []actorKey{}
	for start := 0; start < len(rows); start += chunk {
		part := rows[start:min(start+chunk, len(rows))]
		// A statement may not touch one key twice (PostgreSQL); keep the last.
		seen := map[[4]string]int{}
		unique := make([]contentRecordRow, 0, len(part))
		for _, row := range part {
			key := [4]string{row.workspace, row.kind, row.resource, row.id}
			if index, ok := seen[key]; ok {
				unique[index] = row
				continue
			}
			seen[key] = len(unique)
			unique = append(unique, row)
		}
		tuples := make([]string, len(unique))
		args := make([]any, 0, len(unique)*10)
		for i, row := range unique {
			tuples[i] = contentRecordTuple
			args = append(args, row.args()...)
		}
		suffix := contentRecordUpsertSuffix
		if unique[0].insertOnly {
			suffix = ""
		}
		result, err := tx.ExecContext(ctx, contentRecordUpsertPrefix+strings.Join(tuples, ",")+suffix, args...)
		if unique[0].insertOnly && tx.writeErr == nil {
			switch DatabaseErrorCode(err) {
			case "mysql_1062", "postgres_23505", "sqlite_1555", "sqlite_2067":
				return ErrConcurrentWrite
			}
			if err == nil && rowsAffected(result) != int64(len(unique)) {
				return ErrConcurrentWrite
			}
		}
		if err != nil {
			return err
		}
		if !activityPage {
			if err := syncActivityCycleRefRows(ctx, tx, unique); err != nil {
				return err
			}
		}
		for _, row := range part {
			if row.actorID == "" {
				continue
			}
			key := actorKey{row.workspace, row.resource, row.actorID}
			if previous, ok := actors[key]; !ok {
				actorOrder = append(actorOrder, key)
				actors[key] = row.actorAt
			} else if row.actorAt > previous {
				actors[key] = row.actorAt
			}
		}
	}
	if len(rows) > 0 && rows[0].kind == "activity" && tx.batchIssueJournal {
		slices.SortFunc(actorOrder, func(a, b actorKey) int { return cmp.Or(cmp.Compare(a.issue, b.issue), cmp.Compare(a.user, b.user)) })
	}
	for start := 0; start < len(actorOrder); start += chunk {
		part := actorOrder[start:min(start+chunk, len(actorOrder))]
		tuples := make([]string, len(part))
		args := make([]any, 0, len(part)*4)
		for i, key := range part {
			tuples[i] = issueActorTuple
			args = append(args, key.workspace, key.issue, key.user, actors[key])
		}
		if _, err := tx.ExecContext(ctx, issueActorUpsertPrefix+strings.Join(tuples, ",")+issueActorUpsertSuffix, args...); err != nil {
			return err
		}
	}
	// Keep the single-row order: content, actors, then cycle cleanup.
	if activityPage {
		if len(rows) == 1 {
			return syncActivityCycleRefs(ctx, tx, rows[0])
		}
		return syncActivityCycleRefRows(ctx, tx, rows)
	}
	for _, row := range rows {
		if row.kind == "comment" {
			if err := syncApplicationMentions(ctx, tx, row.workspace, row.resource, row.raw); err != nil {
				return err
			}
		}
	}
	return nil
}

// A scheduled batch has no comment, activity or issue actor side effects.
// Keep only one SQL batch of encoded rows live while this transaction writes.
// The cursor lock serializes schedulers. Check identities only, leaving
// previously stored notifications and their entire delivery sets untouched.
func writePulseSummaryRows(ctx context.Context, tx *sqlTx, workspace string, notifications []domain.Notification, deliveries []domain.NotificationDelivery) (bool, error) {
	if len(notifications) == 0 && len(deliveries) == 0 {
		return false, nil
	}
	ids := make([]string, 0, len(notifications))
	for _, n := range notifications {
		ids = append(ids, n.ID)
	}
	nClause, args := bindList("id", ids)
	deliveryParent := make(map[string]string, len(deliveries))
	ids = ids[:0]
	for _, d := range deliveries {
		deliveryParent[d.ID] = d.NotificationID
		ids = append(ids, d.ID)
	}
	dClause, values := bindList("id", ids)
	rows, err := tx.QueryContext(ctx, "SELECT kind,id FROM workspace_content_records WHERE workspace_key=? AND resource_id='' AND ((kind='notification' AND "+nClause+") OR (kind='delivery' AND "+dClause+"))", append(append([]any{workspace}, args...), values...)...)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	stored := map[string]bool{}
	for rows.Next() {
		var kind, id string
		if err := rows.Scan(&kind, &id); err != nil {
			return false, err
		}
		if kind == "delivery" {
			id = deliveryParent[id]
		}
		stored[id] = true
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	if len(stored) > 0 {
		notifications = slices.DeleteFunc(slices.Clone(notifications), func(n domain.Notification) bool { return stored[n.ID] })
		deliveries = slices.DeleteFunc(slices.Clone(deliveries), func(d domain.NotificationDelivery) bool { return stored[d.NotificationID] })
	}
	if len(notifications) == 0 && len(deliveries) == 0 {
		return false, nil
	}
	return true, insertPulseSummaryRows(ctx, tx, workspace, notifications, deliveries)
}

func insertPulseSummaryRows(ctx context.Context, tx *sqlTx, workspace string, notifications []domain.Notification, deliveries []domain.NotificationDelivery) error {
	// Insert each deterministic id once, in primary key order. Keep the
	// original notification order for post-commit signals.
	start := len(tx.signals)
	positions := make(map[string]int, len(notifications))
	order := make([]int, len(notifications))
	for i := range notifications {
		positions[notifications[i].ID] = i
		order[i] = i
	}
	slices.SortFunc(order, func(i, j int) int { return strings.Compare(notifications[i].ID, notifications[j].ID) })
	rows := make([]contentRecordRow, 0, contentRecordWriteBatchSize)
	flush := func() error {
		if len(rows) == 0 {
			return nil
		}
		args := make([]any, 0, 10*len(rows))
		tuples := make([]string, len(rows))
		for i, row := range rows {
			tuples[i] = contentRecordTuple
			args = append(args, row.args()...)
		}
		if _, err := tx.ExecContext(ctx, contentRecordUpsertPrefix+strings.Join(tuples, ","), args...); err != nil {
			return err
		}
		for _, row := range rows {
			tx.noteNotificationRow(row, nil, false)
		}
		clear(rows)
		rows = rows[:0]
		return nil
	}
	add := func(row contentRecordRow, err error) error {
		if err != nil {
			return err
		}
		rows = append(rows, row)
		if len(rows) == contentRecordWriteBatchSize {
			return flush()
		}
		return nil
	}
	deliveryOrder := make([]int, len(deliveries))
	for i := range deliveries {
		deliveryOrder[i] = i
	}
	slices.SortFunc(deliveryOrder, func(i, j int) int { return strings.Compare(deliveries[i].ID, deliveries[j].ID) })
	for _, i := range deliveryOrder {
		if err := add(contentRecordRowFor(workspace, "delivery", "", deliveries[i])); err != nil {
			return err
		}
	}
	for _, i := range order {
		n := notifications[i]
		if err := add(contentRecordRowFor(workspace, "notification", n.IssueID, n)); err != nil {
			return err
		}
	}
	if err := flush(); err != nil {
		return err
	}
	slices.SortFunc(tx.signals[start:], func(a, b notificationSignal) int { return positions[a.id] - positions[b.id] })
	return nil
}

// Keep one ordered run of inserts or updates. A single row already has
// encoding space, including when the optional page reservation is refused.
type issueContentBatch struct {
	rows               []contentRecordRow
	size, links, limit int
	commentInbox       bool
}

func issueContentPage(ctx context.Context, enabled bool) (*issueContentBatch, func()) {
	store, _ := ctx.Value(legacyContentWriteBudgetKey{}).(*SQLiteStore)
	if !enabled || store == nil {
		return nil, func() {}
	}
	_, release, err := store.tryMetadataWork(ctx, issueContentPageBytes, true)
	if err != nil {
		return &issueContentBatch{limit: 1}, func() {}
	}
	return &issueContentBatch{limit: contentRecordWriteBatchSize}, release
}

// A mandatory reservation before any write takes precedence over the optional page.
func (b *issueContentBatch) writeRow(ctx context.Context, tx *sqlTx, release func(), write func() error) error {
	writes := tx.metadataWrites
	err := write()
	if (b != nil && b.limit > 1 || tx.releaseRollover != nil) && tx.metadataWrites == writes && errors.Is(err, ErrMetadataWorkBudget) {
		if err := b.flush(ctx, tx); err != nil {
			return err
		}
		release()
		tx.dropRolloverActivities()
		if b != nil {
			b.limit = 1
		}
		return write()
	}
	return err
}

func (b *issueContentBatch) flush(ctx context.Context, tx *sqlTx) error {
	if b == nil || len(b.rows) == 0 {
		return nil
	}
	upserts := ctx.Value(issueActivityPageKey{}) != nil
	if b.commentInbox {
		// Charge the same SQL text as the individual writes.
		saved := len(contentRecordUpsertPrefix) - 1
		if !b.rows[0].insertOnly {
			saved += len(contentRecordUpsertSuffix)
		}
		extra := (len(b.rows) - 1) * saved
		if err := tx.admitStatementWriteBytes(extra); err != nil {
			return err
		}
	} else if upserts && len(b.rows) > 1 || ctx.Value(importContentKey{}) != nil || tx.rolloverActivities != nil {
		// Each resource appears once. Charge the single-row upserts and
		// cycle statements, less the text and bindings sent by this page.
		n, actors := len(b.rows), 0
		extra := (n-1)*(len(contentRecordUpsertPrefix)-1) + n*len(contentRecordUpsertSuffix)
		if upserts {
			extra -= len(contentRecordUpsertSuffix)
		}
		if b.rows[0].kind == "activity" {
			for _, row := range b.rows {
				if row.actorID != "" {
					actors++
				}
			}
			if actors > 1 {
				extra += (actors - 1) * (len(issueActorUpsertPrefix) + len(issueActorUpsertSuffix) - 1)
			}
			extra += (n-1)*(len(activityCycleDelete)+len(b.rows[0].workspace)) - len(" IN (")
			if b.links > 0 {
				extra += (b.links-1)*(len(activityCycleInsert)+len(activityCycleConflict)-1) - 1
			}
		}
		if err := tx.admitStatementWriteBytes(extra); err != nil {
			return err
		}
	}
	err := writeContentRecordRows(ctx, tx, b.rows)
	if err == nil && b.commentInbox && b.rows[0].insertOnly {
		for _, row := range b.rows {
			tx.noteNotificationRow(row, nil, false)
		}
	}
	*b = issueContentBatch{limit: b.limit, commentInbox: b.commentInbox}
	return err
}

func (b *issueContentBatch) add(ctx context.Context, tx *sqlTx, row contentRecordRow) error {
	size := len(contentRecordTuple) + 1 + len(row.workspace) + len(row.kind) + len(row.resource) + len(row.id) +
		len(row.created) + len(row.raw) + len(row.owner) + len(row.parent) + len(row.status) + len(row.nextAttempt)
	// Allow for escaped values, parameter framing and the rewritten suffix.
	full := false
	if b.commentInbox && tx.dialect == "mysql" && len(b.rows) > 0 {
		packet := 1024 + 2*(b.size+size) + 64*(len(b.rows)+1)
		full = tx.readImportPacket(ctx) != nil || packet > tx.importPacket
	}
	if len(b.rows) > 0 && (full || b.size+size+len(contentRecordUpsertPrefix)+len(contentRecordUpsertSuffix) > 1<<20 ||
		b.links+len(row.cycleRefs) > contentRecordWriteBatchSize || b.rows[0].insertOnly != row.insertOnly) {
		if err := b.flush(ctx, tx); err != nil {
			return err
		}
	}
	b.rows = append(b.rows, row)
	b.size += size
	b.links += len(row.cycleRefs)
	if len(b.rows) == b.limit || tx.dialect == "sqlite" && len(b.rows) == 90 || size > 1<<20 {
		return b.flush(ctx, tx)
	}
	return nil
}

func syncContentRecords[T any](ctx context.Context, tx *sqlTx, workspace, kind string, items map[string][]T, metadata domain.Bootstrap, scopes ...[]string) error {
	// An explicit empty scope selects no stored rows. There may still be
	// new records to append, even with no selected resources.
	if len(scopes) > 0 && len(scopes[0]) == 0 && len(items) == 0 {
		return nil
	}
	return syncContentRecordsFrom(ctx, tx, workspace, kind, items, metadata, nil, scopes...)
}

var plainContentKey = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,191}$`)

// Reuse locked issue history immediately, but leave all room for issue writes
// until activity sync starts.
func (tx *sqlTx) prepareRolloverActivities(ctx context.Context, s *SQLiteStore, before, after map[string][]domain.ActivityEvent, loaded map[string]domain.Issue) func() {
	tx.indexRollover = func() { tx.indexRolloverActivities(ctx, s, before, after, loaded) }
	return tx.dropRolloverActivities
}

func (tx *sqlTx) dropRolloverActivities() {
	tx.indexRollover, tx.rolloverActivities, tx.rolloverStored = nil, nil, nil
	if tx.releaseRollover != nil {
		tx.releaseRollover()
		tx.releaseRollover = nil
	}
}

// Cycle links use the activity ID alone. Check both images across all chunks.
func (tx *sqlTx) indexRolloverActivities(ctx context.Context, s *SQLiteStore, before, after map[string][]domain.ActivityEvent, loaded map[string]domain.Issue) {
	work := 1024 * (1 + len(loaded))
	images := []map[string][]domain.ActivityEvent{before, after}
	for _, image := range images {
		for issue, history := range image {
			if _, ok := loaded[issue]; tx.dialect == "mysql" && (!ok || !plainContentKey.MatchString(issue)) {
				return
			}
			for _, event := range history {
				if tx.dialect == "mysql" && !plainContentKey.MatchString(event.ID) {
					return
				}
				work += 320 + 8*len(event.ID)
			}
		}
	}
	_, release, err := s.tryMetadataWork(ctx, work, true)
	if err != nil {
		return
	}
	tx.releaseRollover = release
	tx.rolloverActivities = map[string]string{}
	fold := func(id string) string { return strings.ToUpper(strings.ToLower(strings.TrimSpace(StripNUL(id)))) }
	issues, ids := map[string]int{}, map[string]int{}
	for issue := range loaded {
		issues[fold(issue)]++
	}
	tx.rolloverStored = map[contentRecordKey]bool{}
	for i, image := range images {
		for issue, history := range image {
			for _, event := range history {
				if i == 0 {
					tx.rolloverStored[contentRecordKey{issue, event.ID}] = true
				}
				ids[fold(event.ID)]++
			}
		}
	}
	for issue, history := range after {
		old := before[issue]
		if _, ok := loaded[issue]; !ok || len(history) != len(old)+1 || len(old) > 0 && !reflect.DeepEqual(old, history[:len(old)]) {
			continue
		}
		event := history[len(old)]
		if event.UpdatedAt == nil && plainContentKey.MatchString(issue) && plainContentKey.MatchString(event.ID) &&
			issues[fold(issue)] == 1 && ids[fold(event.ID)] == 1 {
			tx.rolloverActivities[issue] = event.ID
		}
	}
	if len(tx.rolloverActivities) == 0 {
		tx.dropRolloverActivities()
	}
}

// Check the whole kind before queuing any rows. Cycle links use the activity
// ID alone. PostgreSQL strips NUL and MySQL can fold distinct spellings.
func distinctImportContent[T any](dialect string, items map[string][]T, previous map[contentRecordKey][32]byte) bool {
	if dialect == "sqlite" {
		return true
	}
	resources, ids := map[string]string{}, map[string]string{}
	check := func(seen map[string]string, key string, stored bool) bool {
		if dialect == "postgres" {
			return !strings.ContainsRune(key, 0)
		}
		if !plainContentKey.MatchString(key) {
			return false
		}
		folded := strings.ToLower(key)
		if earlier, ok := seen[folded]; ok {
			return stored && earlier == key
		}
		seen[folded] = key
		return true
	}
	for resource, values := range items {
		if !check(resources, resource, false) {
			return false
		}
		for _, value := range values {
			var id string
			switch v := any(value).(type) {
			case domain.ActivityEvent:
				id = v.ID
			case domain.Comment:
				id = v.ID
			default:
				return false
			}
			if !check(ids, id, false) {
				return false
			}
		}
	}
	if dialect == "mysql" {
		for k := range previous {
			if !check(resources, k.resource, true) || !check(ids, k.id, true) {
				return false
			}
		}
	}
	return true
}

// syncContentRecordsFrom writes items as the kind's records. With base (the
// records a full mutation loaded, see recordBase) it keeps records other
// servers committed after the load instead of deleting or overwriting them.
func syncContentRecordsFrom[T any](ctx context.Context, tx *sqlTx, workspace, kind string, items map[string][]T, metadata domain.Bootstrap, base map[contentRecordKey]recordFingerprint, scopes ...[]string) error {
	refs := newIssueReferences(metadata)
	query := `SELECT resource_id,id,data FROM workspace_content_records WHERE workspace_key=? AND kind=?`
	args := []any{workspace, kind}
	if len(scopes) > 0 {
		clause, values := bindList("resource_id", scopes[0])
		query += " AND " + clause
		args = append(args, values...)
	}
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	type key = contentRecordKey
	previous := map[key][32]byte{}
	rollover := kind == "activity" && tx.rolloverActivities != nil
	storedRows := map[string]int{}
	for rows.Next() {
		var k key
		var raw []byte
		if err := rows.Scan(&k.resource, &k.id, &raw); err != nil {
			rows.Close()
			return err
		}
		previous[k] = sha256.Sum256(raw)
		if rollover && tx.rolloverStored[k] {
			storedRows[k.resource]++
		} else if rollover && tx.dialect == "mysql" {
			clear(tx.rolloverActivities)
		} else if rollover {
			delete(tx.rolloverActivities, k.resource)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	resources := maps.Keys(items)
	batch, release := issueContentPage(ctx, rollover && len(tx.rolloverActivities) > 0 || kind == "activity" && tx.batchIssueJournal)
	defer release()
	if batch != nil {
		if !rollover {
			resources = slices.Values(sortedKeys(items))
		} else if batch.limit > 1 && tx.dialect == "mysql" {
			// One candidate can still group three cycle links.
			if err := tx.readImportPacket(ctx); err != nil {
				return err
			} else if tx.importPacket < 4<<20 {
				clear(tx.rolloverActivities)
			}
		}
		if rollover && batch.limit > 1 && len(tx.rolloverActivities) > 0 {
			// Write edits first so they cannot split a page of new activities.
			keys := make([]string, 0, len(items))
			for _, appendOnly := range []bool{false, true} {
				start := len(keys)
				for id := range items {
					if _, ok := tx.rolloverActivities[id]; ok == appendOnly {
						keys = append(keys, id)
					}
				}
				slices.Sort(keys[start:])
			}
			resources = slices.Values(keys)
		}
		ctx = context.WithValue(ctx, issueContentPageKey{}, batch)
	}
	var imports *issueContentBatch
	if store, ok := ctx.Value(importContentKey{}).(*SQLiteStore); ok && base != nil && batch == nil && len(items) > 1 {
		charge := issueContentPageBytes
		if tx.dialect == "mysql" {
			charge += 320 * (len(items) + 2*len(previous))
			for _, values := range items {
				charge += 320 * len(values)
			}
		}
		if _, done, err := store.tryMetadataWork(ctx, charge, true); err == nil {
			if distinctImportContent(tx.dialect, items, previous) {
				defer done()
				imports = &issueContentBatch{limit: contentRecordWriteBatchSize}
			} else {
				done()
			}
		}
	}
	for resource := range resources {
		values := items[resource]
		if batch != nil && !rollover && len(values) > 1 {
			values = slices.Clone(values)
			activities := any(values).([]domain.ActivityEvent)
			slices.SortStableFunc(activities, func(a, b domain.ActivityEvent) int { return strings.Compare(a.ID, b.ID) })
		}
		for _, value := range values {
			raw, err := marshalMetadataJSON(value)
			if err != nil {
				return err
			}
			id, _, err := encodedContentRecordIdentity(raw)
			if err != nil {
				return err
			}
			k := key{resource, id}
			if base != nil {
				fingerprint, loaded := base[contentRecordKey{resource, id}]
				current, stored := previous[k]
				if loaded && (!stored || current != fingerprint.stored) || !loaded && stored {
					if loaded && fingerprint.loaded == sha256.Sum256(raw) {
						// Changed or removed elsewhere, untouched here.
						delete(previous, k)
						continue
					}
					return fmt.Errorf("%s %s: %w", kind, id, ErrConcurrentWrite)
				}
			}
			if previous[k] != sha256.Sum256(raw) {
				var before []byte
				var locked []lockedContentRow
				if _, exists := previous[k]; exists {
					if err := tx.QueryRowContext(ctx, `SELECT data FROM workspace_content_records WHERE workspace_key=? AND kind=? AND resource_id=? AND id=?`, workspace, kind, resource, id).Scan(&before); err != nil {
						return err
					}
				}
				if refs.equalDisplayData(before, raw) {
					delete(previous, k)
					continue
				}
				if imports != nil {
					// Only single new rows use insert-only conflict detection. Repeated
					// activity IDs must replace their cycle links in encounter order.
					fresh := before == nil && len(values) == 1 && validMetadataKey(RecordKey{Kind: resource, ID: id}) &&
						strings.TrimSpace(id) == id && strings.TrimSpace(resource) == resource
					if !fresh || slices.ContainsFunc(imports.rows, func(row contentRecordRow) bool { return row.id == id }) {
						if err := imports.flush(ctx, tx); err != nil {
							return err
						}
					}
					if fresh {
						locked = []lockedContentRow{{batch: imports}}
					}
				}
				if rollover && (batch == nil || batch.limit == 1 || before != nil || id == "" ||
					tx.rolloverActivities[resource] != id || storedRows[resource] != len(values)-1) {
					delete(tx.rolloverActivities, resource)
					if err := batch.flush(ctx, tx); err != nil {
						return err
					}
				} else if batch != nil {
					locked = []lockedContentRow{{exists: before != nil, batch: batch}}
				}
				write := func() error { return writeEncodedContentRecord(ctx, tx, workspace, kind, resource, id, raw, locked...) }
				if err := batch.writeRow(ctx, tx, release, write); err != nil {
					return err
				}
			}
			delete(previous, k)
		}
	}
	if err := imports.flush(ctx, tx); err != nil {
		return err
	}
	if err := batch.flush(ctx, tx); err != nil {
		return err
	}
	for k, current := range previous {
		if base != nil {
			fingerprint, loaded := base[contentRecordKey{k.resource, k.id}]
			if !loaded {
				continue // committed elsewhere after the load
			}
			if current != fingerprint.stored {
				return fmt.Errorf("%s %s: %w", kind, k.id, ErrConcurrentWrite)
			}
		}
		if kind == "activity" {
			if err := deleteIssueActivity(ctx, tx, workspace, k.resource, k.id); err != nil {
				return err
			}
			continue
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM workspace_content_records WHERE workspace_key=? AND kind=? AND resource_id=? AND id=?`, workspace, kind, k.resource, k.id); err != nil {
			return err
		}
	}
	return nil
}

func (s *SQLiteStore) DeliveryHistory(ctx context.Context, workspace, recipient string) ([]domain.NotificationDelivery, error) {
	rows, err := queryContentRecords[domain.NotificationDelivery](ctx, s, "SELECT resource_id,data FROM workspace_content_records WHERE workspace_key=? AND kind='delivery' AND owner_id=? ORDER BY created_at,id", workspace, recipient)
	return orderedDeliveries(rows), err
}

func orderedDeliveries(rows map[string][]domain.NotificationDelivery) []domain.NotificationDelivery {
	if len(rows) == 1 && rows[""] != nil {
		return rows[""]
	}
	deliveries := []domain.NotificationDelivery{}
	for _, key := range sortedKeys(rows) {
		deliveries = append(deliveries, rows[key]...)
	}
	return deliveries
}

func readContentRecords[T any](ctx context.Context, s *SQLiteStore, workspace, kind string, resource *string) (map[string][]T, error) {
	query := `SELECT resource_id,data FROM workspace_content_records WHERE workspace_key=? AND kind=?`
	args := []any{workspace, kind}
	if resource != nil {
		query += ` AND resource_id=?`
		args = append(args, *resource)
	}
	if resource == nil && s.dialect == "mysql" && (kind == "activity" || kind == "comment") {
		// These collections return a map of resource slices. MySQL can use
		// content_resource_order_idx without sorting rows from different resources.
		query += ` ORDER BY resource_id,created_at,id`
	} else {
		query += ` ORDER BY created_at,id`
	}
	return queryContentRecords[T](ctx, s, query, args...)
}

func queryContentRecords[T any](ctx context.Context, s *SQLiteStore, query string, args ...any) (map[string][]T, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	values := map[string][]T{}
	for rows.Next() {
		var id string
		var raw []byte
		if err := rows.Scan(&id, &raw); err != nil {
			return nil, err
		}
		var item T
		if err := json.Unmarshal(raw, &item); err != nil {
			return nil, err
		}
		values[id] = append(values[id], item)
	}
	return values, rows.Err()
}

func (s *SQLiteStore) hydrateContentRecords(ctx context.Context, workspace string, data *domain.Bootstrap) error {
	return s.hydrateContentRecordsWithBase(ctx, workspace, data, nil)
}

// hydrateContentRecordsWithBase loads the content collections data lacks;
// with base it remembers each loaded record (see recordBase).
func (s *SQLiteStore) hydrateContentRecordsWithBase(ctx context.Context, workspace string, data *domain.Bootstrap, base *recordBase) error {
	if err := s.hydrateImportInputs(ctx, workspace, data); err != nil {
		return err
	}
	var err error
	if data.Activities == nil {
		data.Activities, err = readContentRecordsWithBase[domain.ActivityEvent](ctx, s, workspace, "activity", base)
		if err != nil {
			return err
		}
	}
	if data.Comments == nil {
		data.Comments, err = readContentRecordsWithBase[domain.Comment](ctx, s, workspace, "comment", base)
		if err != nil {
			return err
		}
	}
	if data.Notifications == nil {
		values, err := readContentRecordsWithBase[domain.Notification](ctx, s, workspace, "notification", base)
		if err != nil {
			return err
		}
		data.Notifications = []domain.Notification{}
		// Group order follows resource ids so reads are deterministic.
		for _, key := range sortedKeys(values) {
			data.Notifications = append(data.Notifications, values[key]...)
		}
	}
	if data.NotificationDeliveries == nil {
		values, err := readContentRecordsWithBase[domain.NotificationDelivery](ctx, s, workspace, "delivery", base)
		if err != nil {
			return err
		}
		data.NotificationDeliveries = orderedDeliveries(values)
	}
	return nil
}

func normalizeStoredMetadata(data *domain.Bootstrap) {
	issues, activities, comments, notifications, deliveries := data.Issues == nil, data.Activities == nil, data.Comments == nil, data.Notifications == nil, data.NotificationDeliveries == nil
	normalize(data)
	refreshDisplayReferences(data)
	if issues {
		data.Issues = nil
	}
	if activities {
		data.Activities = nil
	}
	if comments {
		data.Comments = nil
	}
	if notifications {
		data.Notifications = nil
	}
	if deliveries {
		data.NotificationDeliveries = nil
	}
}

func notificationRecords(values []domain.Notification) map[string][]domain.Notification {
	result := map[string][]domain.Notification{}
	for _, item := range values {
		resource := item.IssueID
		if resource == "" {
			resource = item.SourceID
		}
		result[resource] = append(result[resource], item)
	}
	return result
}

func collectionMetadata(data domain.Bootstrap) domain.Bootstrap {
	data = compactImportInputs(data)
	data.Issues = nil
	data.Activities = nil
	data.Comments = nil
	data.Notifications = nil
	data.NotificationDeliveries = nil
	return data
}
