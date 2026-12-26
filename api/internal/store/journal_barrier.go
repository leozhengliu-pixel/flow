package store

import (
	"context"
	"database/sql"
	"errors"
	"strconv"

	"flow/api/internal/telemetry"
)

// JournalBarrier identifies one committed journal transaction. Head is the
// decimal sequence of that transaction, not a replay cursor for a client that
// has not yet consumed the intervening changes. AuthzEpoch includes Generation,
// in the same format as AuthzEpoch on the store.
type JournalBarrier struct {
	WorkspaceID string
	UserID      string
	Generation  string
	AuthzEpoch  string
	Head        string
}

// ReadJournalBarrier is for a server-known event from the caller's successful
// write. It neither authorizes a read nor proves other transactions in a
// multi-commit operation. On any error require a SQL snapshot for the next
// read. Never retry a committed mutation to obtain this optional evidence.
func (s *SQLiteStore) ReadJournalBarrier(ctx context.Context, workspace, workspaceID, userID, eventID string) (JournalBarrier, error) {
	if !s.RecordJournalReady() {
		return JournalBarrier{}, ErrRecordJournalUnavailable
	}
	for _, id := range []string{workspace, workspaceID, userID, eventID} {
		if id == "" || len(id) > indexKeyMaxBytes || indexKey(id) != id {
			return JournalBarrier{}, ErrRecordJournalUnavailable
		}
	}
	ctx, err := s.LiveEventContext(ctx)
	if err != nil {
		return JournalBarrier{}, err
	}

	// Resolve the event, its exact journal mapping and live membership in one
	// statement. A separately sampled workspace head can be behind this event
	// on a post-commit sequencer, or include a different writer's transaction.
	wid := recordJournalIdentitySQL(s.dialect, "w.workspace_id")
	actor := recordJournalIdentitySQL(s.dialect, "m.user_id")
	mapping := `JOIN record_journal_events r ON r.event_id=` + recordJournalIdentitySQL(s.dialect, "e.id") + ` AND r.workspace_id=` + wid + `
		JOIN record_journal j ON j.id=` + recordJournalIdentitySQL(s.dialect, "r.journal_id")
	if s.dialect == "sqlite" {
		// The single-event optimization omits the mapping row. Do not pick
		// either proof if both the implicit and explicit mapping exist.
		mapping = `LEFT JOIN record_journal_events r ON r.event_id=e.id
			JOIN record_journal j ON j.id=COALESCE(r.journal_id,'rje:'||e.id)
				AND (r.event_id IS NULL OR (r.workspace_id=w.workspace_id
					AND NOT EXISTS (SELECT 1 FROM record_journal WHERE id='rje:'||e.id)))`
	}
	gaps, args := recordJournalCoverageSQL(s.db, workspace)
	query := `SELECT j.seq,j.authz_epoch,b.generation,COALESCE(a.epoch,0),e.event_type,e.aggregate_id,e.aggregate_field
		FROM workspace_states w
		JOIN workspace_memberships m ON m.workspace_id=` + wid + `
		JOIN auth_users u ON u.id=` + actor + `
		JOIN domain_events e ON e.workspace_id=` + wid + ` AND e.actor_id=` + actor + `
		` + mapping + `
		JOIN workspace_record_journal_heads h ON h.workspace_id=` + wid + `
		LEFT JOIN workspace_authz_epochs a ON a.workspace_id=` + wid + `
		CROSS JOIN record_journal_mode b
		WHERE b.id=1 AND b.enabled=1 AND b.capturing=1 AND j.workspace_id=` + wid + `
			AND e.seq>0 AND j.seq>0 AND j.seq>h.pruned AND j.seq<=h.head
			AND m.status='active' AND u.active=1 AND u.deleted_at IS NULL
			AND NOT EXISTS (SELECT 1 FROM record_journal_event_pending WHERE workspace_id=` + wid + `)
			AND (` + gaps + `)=0 AND ` + s.metadataRecordKeyEquals("w.workspace_key", "?") + `
			AND ` + s.metadataRecordKeyEquals("w.workspace_id", "?") + `
			AND ` + s.metadataRecordKeyEquals("m.user_id", "?") + `
			AND ` + s.metadataRecordKeyEquals("e.id", "?")
	args = append(args, workspace, workspaceID, userID, eventID)
	if s.dialect == "mysql" {
		// Resolve the unique rows with their own indexes. The byte predicates
		// above still check every relationship, including the mapping's journal.
		query += ` AND w.workspace_key=? AND w.workspace_id=? AND m.workspace_id=? AND m.user_id=?
			AND u.id=? AND e.id=? AND r.event_id=? AND h.workspace_id=?`
		args = append(args, workspace, workspaceID, workspaceID, userID, userID, eventID, eventID, workspaceID)
	}
	var seq, epoch int64
	var changeEpoch, generation, eventType, aggregateID string
	var field sql.NullString
	err = s.db.scanAuthorizationRow(ctx, s.db, telemetry.AuthorizationStamp, telemetry.PresenceAccessStamp, query,
		args, &seq, &changeEpoch, &generation, &epoch, &eventType, &aggregateID, &field)
	if errors.Is(err, sql.ErrNoRows) {
		return JournalBarrier{}, ErrRecordJournalUnavailable
	}
	if err != nil {
		return JournalBarrier{}, err
	}
	kind := eventAggregateRef(eventType, aggregateID).Kind
	if kind == "" || kind == aggregateExternal || !field.Valid || field.String != kind ||
		generation == "" || epoch < 0 || changeEpoch != generation+":"+strconv.FormatInt(epoch, 10) {
		return JournalBarrier{}, ErrRecordJournalUnavailable
	}
	return JournalBarrier{WorkspaceID: workspaceID, UserID: userID, Generation: generation, AuthzEpoch: changeEpoch, Head: strconv.FormatInt(seq, 10)}, nil
}
