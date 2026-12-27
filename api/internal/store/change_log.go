package store

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

// The change log is domain_events with a per-workspace cursor, seq, counted
// by the workspace's workspace_event_seq row. Seqs are gap-free, follow commit
// order, and a reader that sees seq S sees every lower one. On MySQL and
// PostgreSQL a writer's events are numbered right after it commits, so
// concurrent writers do not hold the counter row through their transactions
// (event_sequencer.go); SQLite numbers them in the writing transaction, which
// runs alone anyway. The counter is persisted, so it survives restarts, and
// multi-node deployments share it through the database.
//
// Not in the log (they keep their own channels): presence, agent task and
// session streaming (agent_task.*), coding session state (coding_session.*),
// document collaboration updates, loop run
// progress (loop_run.*), notification.created signals and recurring-issue
// signals. Agent session and task state (agent_task.updated) is written
// outside the workspace transaction and is bursty, so it is not logged: after
// a resume, clients refetch agent sessions (agent_task.replied is logged).
// Those carry no seq and never advance a client's cursor.

// DefaultChangeLogMinRows is how many of a workspace's newest changes
// pruning always keeps, whatever their age.
const DefaultChangeLogMinRows = 10000

// MinChangeLogRetention is the shortest window the change log keeps events.
const MinChangeLogRetention = 7 * 24 * time.Hour

type domainEventExecer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// domainEventRow is one domain_events insert. WorkspaceKey resolves the
// workspace ID for writers that only know the key.
type domainEventRow struct {
	ID, Type, AggregateID string
	Payload               []byte
	PreviousValues        []byte
	CreatedAt             string
	WorkspaceID           string
	WorkspaceKey          string
}

const insertEventSQL = `INSERT INTO domain_events(id,event_type,aggregate_id,payload,previous_values,created_at,workspace_id,seq,actor_id,aggregate_field) VALUES`
const domainEventValues = `(?,?,?,?,?,?,?,?,?,?)`
const insertDomainEventSQL = insertEventSQL + domainEventValues

type scopedEventFieldKey struct{}

type scopedEventField struct {
	eventID, field string
}

// A registered event can deliberately have no type, for example when an
// imported integration ID also identifies a nested object.
func storedAggregateField(ctx context.Context, row domainEventRow) any {
	if ref := storedEventAggregateRef(row.Type, row.AggregateID); ref.Kind != "" {
		return ref.Kind
	}
	if selected, ok := ctx.Value(scopedEventFieldKey{}).(scopedEventField); ok && selected.eventID == row.ID {
		return selected.field
	}
	return nil
}

// insertDomainEvent appends the event and assigns its change-log cursor. It
// must run inside the mutation's transaction so the event and the change
// commit together; through an *sqlTx on MySQL or PostgreSQL the cursor is
// assigned once it commits.
func insertDomainEvent(ctx context.Context, db domainEventExecer, row domainEventRow) (sql.Result, error) {
	plan, _ := ctx.Value(postCommitPlanKey{}).(*PostCommitPlan)
	if row.Type == "issue.deleted" && plan != nil && plan.DeleteRoot != "" {
		row.AggregateID = plan.DeleteRoot
	}
	args, err := domainEventArgs(ctx, db, row, 0)
	if err != nil {
		return nil, err
	}
	result, err := db.ExecContext(ctx, insertDomainEventSQL, args...)
	if err == nil && row.Type == "issue.deleted" && plan != nil && len(plan.ExtraDeletes) > 0 {
		// The first event persisted the cleanup plan for the whole selection.
		ctx, _ = WithPostCommitPlan(ctx, "")
		for _, e := range plan.ExtraDeletes {
			e.ID, e.CreatedAt = idgen.New("evt_"), time.Now().UTC()
			row.ID, row.AggregateID, row.Payload, row.CreatedAt = e.ID, e.AggregateID, e.Payload, e.CreatedAt.Format(time.RFC3339Nano)
			if _, err := insertDomainEvent(ctx, db, row); err != nil {
				return nil, err
			}
		}
	}
	return result, err
}

// A SQLite batch reserves its consecutive cursors in the same transaction.
func domainEventArgs(ctx context.Context, db domainEventExecer, row domainEventRow, reserved int64) ([]any, error) {
	// Store draft references only. The author's live payload is built separately.
	switch row.Type {
	case "draft.created", "draft.updated":
		var ref struct {
			Type       string `json:"type,omitempty"`
			ResourceID string `json:"resourceId,omitempty"`
		}
		if err := json.Unmarshal(row.Payload, &ref); err != nil {
			return nil, err
		}
		row.Payload, _ = json.Marshal(ref)
		row.PreviousValues = nil
	case "draft.deleted", "drafts.deleted":
		row.PreviousValues = nil
	}
	if tx, ok := db.(*sqlTx); ok {
		if err := tx.queueEventCacheRevisions(ctx, row); err != nil {
			return nil, err
		}
		// The transaction that records a mutation's event commits the
		// audit entries the mutation staged (audit_events.go).
		if collector := auditCollectorFrom(ctx); collector != nil {
			tx.audit = collector
		}
		if err := persistPostCommitWork(ctx, tx, row); err != nil {
			return nil, err
		}
	}
	var workspace any = row.WorkspaceID
	if row.WorkspaceID == "" && row.WorkspaceKey != "" {
		var id string
		err := db.QueryRowContext(ctx, `SELECT workspace_id FROM workspace_states WHERE workspace_key=?`, row.WorkspaceKey).Scan(&id)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		row.WorkspaceID = id
		workspace = nil
		if id != "" {
			workspace = id
		}
	}
	var seq, actor any
	if row.WorkspaceID != "" {
		if tx, after := sequencesAfterCommit(db); after {
			tx.sequencing = append(tx.sequencing, pendingEventSequence{workspaceID: row.WorkspaceID, eventID: row.ID})
		} else if reserved > 0 {
			seq = reserved
		} else {
			next, err := nextWorkspaceSeq(ctx, db, row.WorkspaceID, 1)
			if err != nil {
				return nil, err
			}
			seq = next
		}
		if user, ok := actorFromContext(ctx); ok {
			actor = user.ID
		}
	}
	return []any{row.ID, row.Type, eventAggregateKey(row.AggregateID), row.Payload, row.PreviousValues, normalizeStoredTime(row.CreatedAt), workspace, seq, actor, storedAggregateField(ctx, row)}, nil
}

func nextWorkspaceSeq(ctx context.Context, db domainEventExecer, workspaceID string, count int) (int64, error) {
	update := func() (bool, error) {
		result, err := db.ExecContext(ctx, `UPDATE workspace_event_seq SET head=head+? WHERE workspace_id=?`, count, workspaceID)
		if err != nil {
			return false, err
		}
		n, err := result.RowsAffected()
		return n > 0, err
	}
	updated, err := update()
	if err == nil && !updated {
		if _, err = db.ExecContext(ctx, `INSERT INTO workspace_event_seq(workspace_id,head,pruned) VALUES(?,0,0) ON CONFLICT DO NOTHING`, workspaceID); err == nil {
			updated, err = update()
		}
	}
	if err != nil {
		return 0, err
	}
	if !updated {
		return 0, fmt.Errorf("allocate change cursor for workspace %s", workspaceID)
	}
	var seq int64
	if err := db.QueryRowContext(ctx, `SELECT head FROM workspace_event_seq WHERE workspace_id=?`, workspaceID).Scan(&seq); err != nil {
		return 0, err
	}
	return seq, nil
}

// SetChangeLogMinRows sets how many of each workspace's newest changes
// pruning keeps regardless of age; 0 disables the floor.
func (s *SQLiteStore) SetChangeLogMinRows(n int) {
	s.changeLogMinRows.Store(int64(max(n, 0)))
}

// ChangeRecord is one persisted change with its cursor.
type ChangeRecord struct {
	Seq     int64
	ActorID string
	Event   domain.DomainEvent
}

// ChangePage is the result of WorkspaceChanges. Head is the workspace's
// latest cursor. ResyncRequired means the caller's cursor is older than the
// retained log or ahead of the head, so Records is empty and the client must
// reload a snapshot and resume from Head.
type ChangePage struct {
	Records        []ChangeRecord
	Head           int64
	HasMore        bool
	ResyncRequired bool
}

// WorkspaceChanges returns up to limit changes after since, oldest first.
func (s *SQLiteStore) WorkspaceChanges(ctx context.Context, workspaceID string, since int64, limit int) (ChangePage, error) {
	if limit <= 0 {
		limit = 200
	}
	if err := s.rescueStaleSequencing(ctx, workspaceID); err != nil {
		return ChangePage{}, err
	}
	tx, err := s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
	if err != nil {
		return ChangePage{}, err
	}
	defer tx.Rollback()
	var page ChangePage
	var pruned int64
	if err := tx.QueryRowContext(ctx, `SELECT head,pruned FROM workspace_event_seq WHERE workspace_id=?`, workspaceID).Scan(&page.Head, &pruned); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return ChangePage{}, err
	}
	if since < 0 || since > page.Head || since < pruned {
		page.ResyncRequired = true
		return page, nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT seq,id,event_type,aggregate_id,payload,created_at,actor_id FROM domain_events WHERE workspace_id=? AND seq>? ORDER BY seq ASC LIMIT ?`, workspaceID, since, limit+1)
	if err != nil {
		return ChangePage{}, err
	}
	defer rows.Close()
	for rows.Next() {
		if len(page.Records) == limit {
			page.HasMore = true
			break
		}
		var record ChangeRecord
		var created string
		var actor sql.NullString
		if err := rows.Scan(&record.Seq, &record.Event.ID, &record.Event.Type, &record.Event.AggregateID, &record.Event.Payload, &created, &actor); err != nil {
			return ChangePage{}, err
		}
		record.Event.CreatedAt, _ = time.Parse(time.RFC3339Nano, created)
		record.ActorID = actor.String
		page.Records = append(page.Records, record)
	}
	return page, rows.Err()
}

// WorkspaceChangeHead returns the latest cursor of the workspace with the
// given URL key ("" is the last used workspace); 0 when it has no changes.
func (s *SQLiteStore) WorkspaceChangeHead(ctx context.Context, workspaceKey string) (int64, error) {
	if workspaceKey == "" {
		s.mu.RLock()
		workspaceKey = s.lastWorkspaceKey
		s.mu.RUnlock()
	}
	var head sql.NullInt64
	err := s.db.QueryRowContext(ctx, `SELECT e.head FROM workspace_states w JOIN workspace_event_seq e ON e.workspace_id=w.workspace_id WHERE w.workspace_key=?`, workspaceKey).Scan(&head)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return head.Int64, err
}

// WorkspaceChangeHeadByID reads the same event sequence as WorkspaceChanges
// for callers that already know which workspace they are following.
func (s *SQLiteStore) WorkspaceChangeHeadByID(ctx context.Context, workspaceID string) (int64, error) {
	var head int64
	err := s.db.QueryRowContext(ctx, `SELECT head FROM workspace_event_seq WHERE workspace_id=?`, workspaceID).Scan(&head)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return head, err
}

// WorkspaceSettingsChanges checks the complete numbered interval ending at
// the head already read. Later numberings start above that head.
func (s *SQLiteStore) WorkspaceSettingsChanges(ctx context.Context, workspaceID, viewerID string, after, head int64) (onlySettings, viewerChanged bool) {
	if after < 0 || after >= head || head-after > 32 {
		return false, false
	}
	rows, err := s.db.QueryContext(ctx, `SELECT seq,event_type,aggregate_id,
		CASE WHEN event_type='user_settings.updated' AND `+metadataByteLength(s.dialect, "payload")+`<=1024 THEN payload END
		FROM domain_events WHERE workspace_id=? AND seq>? AND seq<=? ORDER BY seq LIMIT 32`, workspaceID, after, head)
	if err != nil {
		return false, false
	}
	defer rows.Close()
	for rows.Next() {
		var seq int64
		var kind, user string
		var payload []byte
		if err := rows.Scan(&seq, &kind, &user, &payload); err != nil || seq != after+1 || kind != "user_settings.updated" || user == "" {
			return false, false
		}
		// Only viewer preferences can refresh independently of directory rows.
		var patch map[string]json.RawMessage
		if json.Unmarshal(payload, &patch) != nil || len(patch) == 0 {
			return false, false
		}
		for key := range patch {
			switch key {
			case "timezone", "language", "homeView", "displayNames", "firstDay", "interfaceTheme", "lightTheme", "darkTheme", "feedLastSeenTime":
			default:
				return false, false
			}
		}
		viewerChanged = viewerChanged || user == viewerID
		after = seq
	}
	if rows.Err() != nil || after != head {
		return false, false
	}
	return true, viewerChanged
}

// DomainEventSeq returns the cursor of a persisted event, or 0 when the event
// is not in the change log.
func (s *SQLiteStore) DomainEventSeq(ctx context.Context, eventID string) int64 {
	var seq sql.NullInt64
	if err := s.db.QueryRowContext(s.db.withCriticalReads(ctx), `SELECT seq FROM domain_events WHERE id=?`, eventID).Scan(&seq); err != nil {
		return 0
	}
	return seq.Int64
}

// Old events keep NULL. A rolling upgrade can still insert old-format
// rows without a default or a backfill of inferred types.
func (s *SQLiteStore) addDomainEventAggregateField(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `ALTER TABLE domain_events ADD COLUMN aggregate_field VARCHAR(191)`)
	if err != nil {
		message := strings.ToLower(err.Error())
		if strings.Contains(message, "duplicate column") || strings.Contains(message, "already exists") {
			return nil
		}
	}
	return err
}

func (s *SQLiteStore) addChangeLog(ctx context.Context) error {
	for _, statement := range []string{
		`ALTER TABLE domain_events ADD COLUMN seq BIGINT`,
		`ALTER TABLE domain_events ADD COLUMN actor_id VARCHAR(191)`,
	} {
		if _, err := s.db.ExecContext(ctx, statement); err != nil {
			message := strings.ToLower(err.Error())
			if !strings.Contains(message, "duplicate column") && !strings.Contains(message, "already exists") {
				return err
			}
		}
	}
	prefix := "CREATE UNIQUE INDEX IF NOT EXISTS "
	if s.dialect == "mysql" {
		prefix = "CREATE UNIQUE INDEX "
	}
	if err := s.applyMigrationStatements(ctx, []string{
		`CREATE TABLE IF NOT EXISTS workspace_event_seq (workspace_id VARCHAR(191) PRIMARY KEY, head BIGINT NOT NULL, pruned BIGINT NOT NULL DEFAULT 0)`,
		prefix + "domain_events_seq_idx ON domain_events(workspace_id,seq)",
	}); err != nil {
		return err
	}
	return s.backfillChangeLog(ctx)
}

// backfillChangeLog numbers events written before the change log existed, per
// workspace in (time,id) order. Those rows hold RFC3339Nano text, which does
// not sort by time (stored_time.go), so they are ordered here by decoded time.
// It resumes after a partial run: rows already numbered are kept and the rest
// continue from the highest seq.
func (s *SQLiteStore) backfillChangeLog(ctx context.Context) error {
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT workspace_id FROM domain_events WHERE seq IS NULL AND workspace_id IS NOT NULL AND workspace_id<>''`)
	if err != nil {
		return err
	}
	workspaces := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		workspaces = append(workspaces, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, workspaceID := range workspaces {
		var last sql.NullInt64
		if err := s.db.QueryRowContext(ctx, `SELECT MAX(seq) FROM domain_events WHERE workspace_id=?`, workspaceID).Scan(&last); err != nil {
			return err
		}
		idRows, err := s.db.QueryContext(ctx, `SELECT id,created_at FROM domain_events WHERE workspace_id=? AND seq IS NULL`, workspaceID)
		if err != nil {
			return err
		}
		type unnumbered struct{ at, id string }
		pending := []unnumbered{}
		for idRows.Next() {
			var row unnumbered
			if err := idRows.Scan(&row.id, &row.at); err != nil {
				idRows.Close()
				return err
			}
			row.at = normalizeStoredTime(row.at)
			pending = append(pending, row)
		}
		err = idRows.Err()
		idRows.Close()
		if err != nil {
			return err
		}
		slices.SortFunc(pending, func(a, b unnumbered) int { return cmp.Or(strings.Compare(a.at, b.at), strings.Compare(a.id, b.id)) })
		ids := make([]string, len(pending))
		for index, row := range pending {
			ids[index] = row.id
		}
		seq := last.Int64
		for start := 0; start < len(ids); start += 500 {
			tx, err := s.db.BeginTx(ctx, nil)
			if err != nil {
				return err
			}
			for _, id := range ids[start:min(start+500, len(ids))] {
				seq++
				if _, err := tx.ExecContext(ctx, `UPDATE domain_events SET seq=? WHERE id=?`, seq, id); err != nil {
					tx.Rollback()
					return err
				}
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO workspace_event_seq(workspace_id,head,pruned) VALUES(?,?,0) ON CONFLICT(workspace_id) DO UPDATE SET head=excluded.head`, workspaceID, seq); err != nil {
				tx.Rollback()
				return err
			}
			if err := tx.Commit(); err != nil {
				return err
			}
		}
	}
	return nil
}
