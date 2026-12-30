package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/telemetry"
)

const agentSessionField = "agentSessions"
const AgentHistoryPageSize = domain.MaxListPageSize

// ErrStoredValueInvalid marks a complete value that cannot be decoded within its fixed limit.
var ErrStoredValueInvalid = errors.New("invalid stored value")

var ErrAgentConversationSelection = errors.New("invalid agent conversation selection")

// AgentConversationRead owns the selected transcript and any bodies loaded
// through it. Close it after the last consumer has finished with its values.
type AgentConversationRead struct {
	Session domain.AgentSession
	owner   *ResourceRead
}

func (r *AgentConversationRead) Close() {
	r.Session = domain.AgentSession{}
	r.owner.Close()
}

// LoadBodies admits and hydrates the offloaded transcript while the read is open.
func (r *AgentConversationRead) LoadBodies(ctx context.Context, workspace string) error {
	if !AgentSessionHasOffloaded(r.Session) {
		return nil
	}
	if err := admitAgentSessionBodies(ctx, r.owner, r.Session); err != nil {
		return err
	}
	var err error
	r.Session, err = r.owner.store.LoadAgentSessionBodies(ctx, workspace, r.Session)
	return err
}

// WithAgentSessionBodies admits body hydration for the committed reply snapshot.
// Reading the session again could pick up a later turn or edit.
func (s *SQLiteStore) WithAgentSessionBodies(ctx context.Context, workspace string, session domain.AgentSession, use func(domain.AgentSession)) error {
	read := &AgentConversationRead{Session: session, owner: &ResourceRead{store: s}}
	defer read.Close()
	err := read.LoadBodies(ctx, workspace)
	use(read.Session)
	return err
}

type agentPointQuery interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// ReadAgentConversation looks up an active conversation by ID or slug, within
// the specified owner's records. The caller resolves workspace membership.
func (s *SQLiteStore) ReadAgentConversation(ctx context.Context, workspace, ownerID, ref string, bodies bool) (_ *AgentConversationRead, err error) {
	workspace = s.ResolveWorkspaceKey(workspace)
	read := &AgentConversationRead{owner: &ResourceRead{store: s}}
	defer func() {
		if err != nil {
			read.Close()
		}
	}()
	var tx *sqlTx
	pinned := issueRecordSQLSnapshot(ctx)
	if pinned {
		binding, _, err := s.directorySnapshot(ctx, workspace, ownerID)
		if err != nil {
			return nil, err
		}
		tx = binding.reader
	} else {
		tx, err = s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
		if err != nil {
			return nil, err
		}
		defer tx.Rollback()
	}
	read.Session, _, err = s.agentSessionPoint(ctx, tx, workspace, ownerID, ref, "", read.owner)
	if err != nil {
		return nil, err
	}
	if !pinned {
		if err := tx.Commit(); err != nil {
			return nil, err
		}
	}
	if bodies {
		if err := read.LoadBodies(ctx, workspace); err != nil {
			return nil, err
		}
	}
	return read, nil
}

// ReadAgentHistory selects summaries and one lookahead row. A nil cursor
// keeps the full history in stored order with inline messages.
func (s *SQLiteStore) ReadAgentHistory(ctx context.Context, workspace, ownerID string, after *domain.AgentSession, use func([]domain.AgentSession, bool, func())) error {
	work := &ResourceRead{store: s}
	defer work.Close()
	tx, pinned := heldWorkspaceReader(ctx, s, workspace)
	pinned = pinned && issueRecordSQLSnapshot(ctx)
	if !pinned {
		var err error
		tx, err = s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
		if err != nil {
			return err
		}
		defer tx.Rollback()
	}
	finish := func(items []domain.AgentSession, more bool) error {
		if !pinned {
			if err := tx.Commit(); err != nil {
				return err
			}
		}
		use(items, more, work.Close)
		return nil
	}
	const from = " FROM workspace_metadata_records"
	const scope = ` WHERE workspace_key=? AND field='agentSessions' AND `
	visible := func(user, deleted string) string {
		return scope + s.metadataRecordKeyEquals("COALESCE("+user+",'')", "?") + " AND " + deleted + " IS NULL"
	}
	filter := visible(s.jsonText("data", "userId"), s.jsonText("data", "deletedAt"))
	args := []any{workspace, ownerID}
	where, order := from+filter, " ORDER BY collection_order,record_key"
	projection, keyColumn := "data", ""
	sizes := "SELECT " + work.byteLength("data") + " AS bytes_used" + where
	var size, count, found int
	var positions map[string]int
	if after != nil {
		projection = fmt.Sprintf("CASE WHEN %s<=%d THEN data ELSE %s END", work.byteLength("data"), defaultAgentOffloadBytes, recordWithoutFieldsSQL(s.dialect, []string{"messages", "feedback"}))
		updated, length := s.jsonText("data", "updatedAt"), work.byteLength(projection)
		switch s.dialect {
		case "mysql":
			// Read all three paths in one parse. Keep JSON values until the
			// same unquoting and null checks as the payload lookup.
			where = from + ` JOIN JSON_TABLE(CONVERT(data USING utf8mb4),'$' COLUMNS (
				owner_id JSON PATH '$.userId' ERROR ON ERROR,
				removed JSON PATH '$.deletedAt' ERROR ON ERROR,
				changed JSON PATH '$.updatedAt' ERROR ON ERROR)) chat ON TRUE` +
				visible(mysqlSearchJSONText("chat.owner_id"), mysqlSearchJSONText("chat.removed"))
			updated = mysqlSearchJSONText("chat.changed")
		case "postgres":
			// Keep the lateral decode and the live row projection separate
			// from the cursor so neither gets expanded at each reference.
			projected := strings.Replace(length, "flow_utf8(data)::jsonb", "doc", 1)
			where = ` FROM (SELECT record_key, doc->>'updatedAt' AS changed, ` + projected + ` AS projected_bytes` + from +
				` CROSS JOIN LATERAL (SELECT flow_utf8(data)::jsonb AS doc OFFSET 0) parsed` +
				visible("(doc->>'userId')", "(doc->>'deletedAt')") + ` OFFSET 0) live WHERE TRUE`
			updated, length = "live.changed", "live.projected_bytes"
		}
		stamp := s.timestampTextKey(updated)
		if after.ID != "" {
			where += " AND (" + stamp + ",record_key)<(?,?)"
			args = append(args, formatStoredTime(after.UpdatedAt), after.ID)
		}
		order = " ORDER BY stamp_key DESC,record_key DESC"
		table, key := from, "record_key"
		if s.dialect == "sqlite" {
			// Keep TEXT and BLOB keys distinct and avoid a workspace index scan.
			table, key = from+" NOT INDEXED", "rowid"
			order = " ORDER BY " + stamp + " DESC,record_key DESC"
		}
		keyColumn = "," + key
		sizes = "SELECT " + stamp + " AS stamp_key,record_key," + key + " AS page_key," + length + " AS n" + where + order + fmt.Sprintf(" LIMIT %d", AgentHistoryPageSize+1)
		sizes = fmt.Sprintf(`SELECT page_key,CASE WHEN SUM(8*n+4096) OVER w <= %d AND ROW_NUMBER() OVER w <= %d THEN n END AS bytes_used
			FROM (%s) recent WINDOW w AS (ORDER BY stamp_key DESC,record_key DESC)
			ORDER BY stamp_key DESC,record_key DESC`, min(metadataWorkBytes(), s.metadataRecordWorkLimit())-(64<<10), AgentHistoryPageSize, sizes)
		headers, err := tx.QueryContext(ctx, sizes, args...)
		if err != nil {
			return err
		}
		defer headers.Close()
		// The 4096 bytes per session cover its key (at most 191 characters) and position.
		positions = make(map[string]int, AgentHistoryPageSize)
		args = args[:2]
		for headers.Next() {
			var id any
			var n sql.NullInt64
			if err := headers.Scan(&id, &n); err != nil {
				return err
			}
			found++
			if n.Valid {
				positions[captureString(id)] = count
				args = append(args, id)
				count++
				size += int(n.Int64)
			}
		}
		if err := errors.Join(headers.Err(), headers.Close()); err != nil {
			return err
		}
		where, order = table+filter+" AND "+key+" IN ("+placeholders(count)+")", ""
	} else if err := tx.QueryRowContext(ctx, "SELECT COALESCE(SUM(bytes_used),0),COUNT(bytes_used),COUNT(*) FROM ("+sizes+") page_sizes", args...).Scan(&size, &count, &found); err != nil {
		return err
	}
	if found == 0 {
		return finish([]domain.AgentSession{}, false)
	}
	if count == 0 || count > metadataWorkBytes()/4096 {
		return ErrMetadataWorkBudget
	}
	if err := reserveAgentRecord(ctx, work, size); err != nil {
		return err
	}
	if err := work.reserve(ctx, uint64(count)*4096); err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, "SELECT "+projection+","+work.byteLength("data")+keyColumn+where+order+fmt.Sprintf(" LIMIT %d", count), args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	sessions := make([]domain.AgentSession, 0, count)
	var raw []byte
	var stored int
	var id string
	dest := []any{&raw, &stored}
	if after != nil {
		dest = append(dest, &id)
		sessions = sessions[:count]
	}
	for rows.Next() {
		if err := rows.Scan(dest...); err != nil {
			return err
		}
		var session domain.AgentSession
		if err := json.Unmarshal(raw, &session); err != nil {
			return err
		}
		if after != nil && (stored > defaultAgentOffloadBytes || AgentSessionHasOffloaded(session)) {
			session.Messages, session.Feedback, session.MessagesOmitted = []domain.AgentMessage{}, nil, true
		}
		if after == nil {
			sessions = append(sessions, session)
		} else {
			i, ok := positions[id]
			if !ok {
				return ErrStoredValueInvalid
			}
			sessions[i] = session
			delete(positions, id)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(positions) != 0 {
		return ErrStoredValueInvalid
	}
	sessions = slices.DeleteFunc(sessions, func(item domain.AgentSession) bool { return item.UserID != ownerID || item.DeletedAt != nil })
	return finish(sessions, found > count)
}

func admitAgentSessionBodies(ctx context.Context, owner *ResourceRead, session domain.AgentSession) error {
	for _, message := range session.Messages {
		if err := admitAgentBodyRefs(ctx, owner, message.Offloaded); err != nil {
			return err
		}
		for _, part := range message.Parts {
			if err := admitAgentBodyRefs(ctx, owner, part.Offloaded); err != nil {
				return err
			}
			if part.ToolCall != nil {
				if err := admitAgentBodyRefs(ctx, owner, part.ToolCall.Offloaded); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func admitAgentBodyRefs(ctx context.Context, owner *ResourceRead, refs domain.OffloadedContent) error {
	for _, ref := range refs {
		if ref.Size < 0 || ref.Size > metadataWorkBytes()/4 {
			return ErrMetadataWorkBudget
		}
		if err := owner.reserve(ctx, uint64(ref.Size)*4); err != nil {
			return err
		}
	}
	return nil
}

func (s *SQLiteStore) agentSessionPoint(ctx context.Context, query agentPointQuery, workspace, ownerID, ref, lock string, work *ResourceRead) (domain.AgentSession, int, error) {
	var session domain.AgentSession
	if ref == "" || strings.ContainsRune(ref, 0) || strings.ContainsRune(ownerID, 0) {
		return session, 0, sql.ErrNoRows
	}
	owner := s.metadataRecordKeyEquals("COALESCE("+s.jsonText("data", "userId")+",'')", "?")
	base := ` FROM workspace_metadata_records WHERE workspace_key=? AND field='agentSessions' AND ` + owner + ` AND ` + s.jsonText("data", "deletedAt") + ` IS NULL AND `
	var id string
	var order, size int
	selectRow := `SELECT record_key,collection_order,` + work.byteLength("data") + base
	err := query.QueryRowContext(ctx, selectRow+s.metadataRecordKeyEquals("record_key", "?")+lock,
		workspace, ownerID, ref).Scan(&id, &order, &size)
	if errors.Is(err, sql.ErrNoRows) {
		err = query.QueryRowContext(ctx, selectRow+s.metadataRecordKeyEquals(s.jsonText("data", "slugId"), "?")+` ORDER BY collection_order,record_key LIMIT 1`+lock,
			workspace, ownerID, ref).Scan(&id, &order, &size)
	}
	if err != nil {
		return session, 0, err
	}
	if err := reserveAgentRecord(ctx, work, size); err != nil {
		return session, 0, err
	}
	var raw []byte
	err = query.QueryRowContext(ctx, `SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='agentSessions' AND `+s.metadataRecordKeyEquals("record_key", "?"), workspace, id).Scan(&raw)
	if err == nil {
		if err = json.Unmarshal(raw, &session); err != nil {
			err = errors.Join(ErrStoredValueInvalid, err)
		}
	}
	if err == nil && (session.UserID != ownerID || session.DeletedAt != nil || session.ID != ref && session.SlugID != ref) {
		err = sql.ErrNoRows
	}
	return session, order, err
}

func reserveAgentRecord(ctx context.Context, work *ResourceRead, size int) error {
	if size < 0 || size > (metadataWorkBytes()-(64<<10))/8 {
		return errors.Join(ErrStoredValueInvalid, ErrMetadataWorkBudget)
	}
	return work.reserve(ctx, uint64(size)*8+(64<<10))
}

// AgentReplyContext starts a new write lifetime after the user's append.
// Live saves and completion must not inherit the append's admission deadline.
func AgentReplyContext(ctx context.Context) context.Context {
	return context.WithValue(ctx, interactiveWriteKey{}, nil)
}

// MutateAgentConversation serializes changes to one owned conversation. When
// create is true, aggregate is the new ID. The activity, when returned by edit,
// commits with the transcript, record journal and domain event.
func (s *SQLiteStore) MutateAgentConversation(ctx context.Context, workspace, ownerID, aggregate, eventType string, payload any, create bool, edit func(*domain.AgentSession) (*domain.AgentActivity, error)) error {
	ctx = telemetry.WithWork(metadataLogicalUnpinnedContext(ctx), telemetry.WorkWrite)
	ctx = context.WithValue(ctx, metadataWorkLeaseKey{}, nil)
	defer telemetry.BeginMutation(ctx, eventType).End()
	workspace = s.ResolveWorkspaceKey(workspace)
	err := mutationAttempts(ctx, fullMutationAttempts, func(ctx context.Context) error {
		return s.retryMetadataWriteWork(ctx, func(ctx context.Context, callbackStarted func()) error {
			apply := func() error {
				return s.writeAgentConversation(ctx, workspace, ownerID, aggregate, eventType, payload, create, callbackStarted, edit)
			}
			if s.coordinator != nil {
				return s.withWorkspaceWriteLock(ctx, workspace, apply)
			}
			return apply()
		})
	}, nil)
	if errors.Is(err, ErrNoMutation) {
		return nil
	}
	return err
}

func (s *SQLiteStore) writeAgentConversation(ctx context.Context, workspace, ownerID, aggregate, eventType string, payload any, create bool, callbackStarted func(), edit func(*domain.AgentSession) (*domain.AgentActivity, error)) error {
	if err := s.writeMu.LockContext(ctx); err != nil {
		return err
	}
	locked := true
	defer func() {
		if locked {
			s.writeMu.Unlock()
		}
	}()
	ctx = withCriticalAdmission(ctx)
	work := &ResourceRead{store: s}
	defer work.Close()
	if err := work.reserve(ctx, 512<<10); err != nil {
		return err
	}
	var source *metadataLogicalSource
	if s.BoundedMetadataEnabled() {
		var err error
		source, err = s.retainMetadataLogicalSource(ctx, workspace)
		if err != nil {
			return err
		}
		defer source.Release()
	}
	useWebhook := false
	if s.webhookConfigured() {
		var err error
		useWebhook, err = s.boundedLegacyWebhookNeeded(ctx, workspace)
		if err != nil {
			return err
		}
	}
	tx, err := s.db.BeginTx(ctx, s.recordTxOptions())
	if err != nil {
		return PreWriteDatabaseError(err)
	}
	defer tx.Rollback()
	lock := ""
	if s.dialect != "sqlite" {
		lock = " FOR UPDATE"
	}
	// All conversation point writers take the same root lock before selecting
	// rows or allocating append ordinals, including a collection's first row.
	var workspaceID string
	var viewerID sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT workspace_id,`+s.jsonText("data", "viewer.id")+` FROM workspace_states WHERE workspace_key=?`+lock, workspace).Scan(&workspaceID, &viewerID); err != nil {
		return PreWriteDatabaseError(err)
	}
	if deliveryWorkspaceChanged(ctx, workspaceID) {
		// Undo and Restore treat a chat outside the original workspace as missing.
		if eventType == "agent.message_changes" {
			return sql.ErrNoRows
		}
		return ErrAuthForbidden
	}
	if s.metadataResidency != nil && s.metadataResidency.requireCoverage {
		if err := checkRecordJournalCoverage(ctx, tx, workspace); err != nil {
			return err
		}
	}
	stamp, takeViewer, err := s.viewerStamp(ctx, tx, workspace)
	if err != nil {
		return err
	}
	if source != nil && source.Stamp().workspaceID != stamp.workspaceID {
		return ErrResourceAccessChanged
	}
	before, after := domain.Bootstrap{}, domain.Bootstrap{}
	orders := map[metadataRecordKey]int{}
	scope := MetadataRecordScope{}
	write := func(field, id string, order int, value any, previous []byte) error {
		key := metadataRecordKey{field, id}
		if _, exists := orders[key]; exists {
			return ErrMetadataRecordQuery
		}
		raw, err := json.Marshal(value)
		if err != nil {
			return err
		}
		if err := writeOwnedMetadataRecordRow(ctx, s, tx, workspace, key, metadataRecord{raw, order}, previous); err != nil {
			return err
		}
		orders[key] = order
		scope.Write = append(scope.Write, RecordKey{field, id})
		return nil
	}
	var empty bool
	var next domain.AgentSession
	var order int
	shapes := []string{}
	if create {
		order, empty, err = agentPointAppendOrder(ctx, tx, workspace, agentSessionField)
		next.ID, next.UserID = aggregate, ownerID
		shapes = append(shapes, agentSessionField)
	} else {
		next, order, err = s.agentSessionPoint(ctx, tx, workspace, ownerID, aggregate, lock, work)
		if err == nil {
			old := next
			// Edits may change message parts or other nested fields in place.
			next = cloneSnapshotValue(reflect.ValueOf(next)).Interface().(domain.AgentSession)
			before.AgentSessions = []domain.AgentSession{old}
		}
	}
	if err != nil {
		return err
	}
	sessionID := next.ID
	callbackStarted()
	activity, err := edit(&next)
	if err != nil {
		return err
	}
	if next.ID != sessionID || next.UserID != ownerID || next.ID == "" || len(next.ID) > 191 {
		return ErrMetadataRecordQuery
	}
	if create || eventType == "agent.message_created" {
		if err := validateAgentChoices(ctx, tx, work, workspace, next); err != nil {
			return err
		}
	}
	budget := &boundedDiscussionAttempt{owner: work}
	for _, value := range []any{next, activity, payload} {
		if err := budget.reserveValue(ctx, value); err != nil {
			return err
		}
	}
	after.AgentSessions = []domain.AgentSession{next}
	if create || !reflect.DeepEqual(before.AgentSessions[0], next) {
		if err := write(agentSessionField, next.ID, order, next, nil); err != nil {
			return err
		}
	}
	if activity != nil {
		order, _, err := agentPointAppendOrder(ctx, tx, workspace, "agentActivities")
		if err != nil {
			return err
		}
		shapes = append(shapes, "agentActivities")
		after.AgentActivities = []domain.AgentActivity{*activity}
		if err := write("agentActivities", activity.ID, order, *activity, nil); err != nil {
			return err
		}
	}
	var viewerPatch json.RawMessage
	actor, hasActor := actorFromContext(ctx)
	_, scoped := metadataFieldsFromContext(ctx)
	if hasActor && !scoped {
		viewerPatch, err = s.agentPointActor(ctx, tx, workspace, actor, &before, &after, write, &shapes)
		if err != nil {
			return err
		}
		restoreStoredViewer(ctx, takeViewer, domain.User{ID: viewerID.String}, &after.Viewer)
		if after.Viewer.ID != actor.ID {
			viewerPatch, after.Viewer = nil, domain.User{}
		}
	}
	if err := s.agentPointRoot(ctx, tx, work, workspace, workspaceID, shapes, viewerPatch); err != nil {
		return err
	}
	payloadRaw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	var previous json.RawMessage
	if useWebhook {
		previous = aggregatePreviousValuesRef(before, after, eventAggregateRef(eventType, aggregate))
	}
	event := domain.DomainEvent{ID: idgen.New("evt_"), Type: eventType, AggregateID: aggregate, Payload: payloadRaw,
		PreviousValues: previous, CreatedAt: time.Now().UTC()}
	realtime := enrichRealtimePayload(payloadRaw, aggregateJSONValueRef(after, eventAggregateRef(eventType, aggregate)), eventType)
	viewer := s.DefaultViewer()
	if viewer.ID == "" {
		viewer = after.Viewer
		if viewer.ID == "" {
			stored, _ := s.storedWorkspace(workspace)
			viewer = stored.Viewer
		}
	}
	viewerRaw, err := json.Marshal(viewer)
	if err != nil {
		return err
	}
	if err := writeAccountMetadata(ctx, tx, workspace, viewerRaw); err != nil {
		return err
	}
	if _, err := insertDomainEvent(ctx, tx, domainEventRow{ID: event.ID, Type: event.Type, AggregateID: aggregate, Payload: event.Payload,
		PreviousValues: previous, CreatedAt: event.CreatedAt.Format(time.RFC3339Nano), WorkspaceID: workspaceID, WorkspaceKey: workspace}); err != nil {
		return err
	}
	var publication *metadataLogicalPublication
	if source != nil {
		candidate, err := source.Fork(ctx, before, after, scope, source.Stamp(), orders)
		if err != nil {
			return err
		}
		index, _, _ := metadataLogicalField(agentSessionField)
		if layout := source.fields[index].sessionLayout(); stamp == source.Stamp() && !source.behind.Load() && (!create || order >= 0) {
			if empty {
				layout = &sessionLayout{}
			}
			if layout != nil && !slices.Contains(metadataAppendPrependKinds(ctx), agentSessionField) {
				candidate.fields[index].patchSessionLayout(ctx, layout, nil, nil, map[string]reflect.Value{next.ID: reflect.ValueOf(next)}, nil)
			}
		}
		publication, err = s.prepareMetadataLogicalPublication(ctx, tx, workspace, candidate, stamp, stamp == source.Stamp(), true)
		if err != nil {
			candidate.Release()
			return err
		}
		defer publication.Close()
	}
	if err := s.commitOrMark(tx, workspace); err != nil {
		return err
	}
	if publication != nil {
		if err := publication.Install(); err != nil {
			s.noteMissedInstall(ctx, workspace, err)
		}
	} else if !s.BoundedMetadataEnabled() {
		s.installLegacyAgentPoint(workspace, after, tx, stamp)
	}
	s.writeMu.Unlock()
	locked = false
	s.dropMetadataCache(ctx, workspace)
	s.publishMutation(ctx, workspace, event, realtime)
	return nil
}

// Local writes replace or append a row. Peer patches supply recovery order.
func (frame metadataLogicalNode) patchSessionLayout(ctx context.Context, prior *sessionLayout, before, order []string, changed map[string]reflect.Value, records map[string]coldPublishRecord) {
	n, ok, err := metadataLogicalCollectionSize(ctx, frame)
	if err != nil || !ok || n == 0 || len(prior.rows) != prior.count || order != nil && len(order) != n {
		return
	}
	var tail string
	same := n == prior.count && (order == nil || &before[0] == &order[0])
	for id, value := range changed {
		next := value.Interface().(domain.AgentSession)
		i, known := prior.ids[id]
		wrongSize := order == nil && (known && n != prior.count || !known && n != prior.count+1)
		if wrongSize || records[id].physical || next.ID != id || !issueKeyUsable(RecordKey{agentSessionField, id}) || len(next.SlugID) > 256 {
			return
		}
		tail = id
		same = same && known && prior.rows[i].slug == next.SlugID && prior.rows[i].messages == (len(next.Messages) > 0)
	}
	if same {
		frame.keepSessionLayout(ctx, prior)
		return
	}
	_, _ = directoryIndexForFrame(ctx, frame, "session-rows", func(reserve func(int64) error) (*sessionLayout, error) {
		updated := sessionLayout{bytes: int64(n) * 768, firstMessages: n}
		if err := reserve(updated.bytes); err != nil {
			return nil, err
		}
		updated.rows = make([]sessionLayoutRow, n)
		updated.ids, updated.slugs = make(map[string]int, n), make(map[string]int, n)
		for i := range n {
			id := tail
			if order != nil {
				id = order[i]
			} else if i < prior.count {
				id = prior.rows[i].id
			}
			if v, ok := changed[id]; ok {
				next := v.Interface().(domain.AgentSession)
				updated.addRow(strings.Clone(id), strings.Clone(next.SlugID), len(next.Messages) > 0)
			} else if old, ok := prior.ids[id]; ok {
				row := prior.rows[old]
				updated.addRow(row.id, row.slug, row.messages)
			} else {
				return nil, ErrBoundedMetadataCoverage
			}
			updated.count++
		}
		updated.first, updated.last = updated.rows[0].id, updated.rows[n-1].id
		return &updated, nil
	})
}

func agentPointAppendOrder(ctx context.Context, tx *sqlTx, workspace, field string) (int, bool, error) {
	var highest sql.NullInt64
	err := tx.QueryRowContext(ctx, `SELECT MAX(collection_order) FROM workspace_metadata_records WHERE workspace_key=? AND field=?`, workspace, field).Scan(&highest)
	if highest.Valid {
		return int(highest.Int64) + 1, false, err
	}
	return 0, true, err
}

func (s *SQLiteStore) agentPointActor(ctx context.Context, tx *sqlTx, workspace string, actor domain.User, before, after *domain.Bootstrap,
	write func(string, string, int, any, []byte) error, shapes *[]string) (json.RawMessage, error) {
	var previous []byte
	var order int
	err := tx.QueryRowContext(ctx, `SELECT data,collection_order FROM workspace_metadata_records WHERE workspace_key=? AND field='users' AND record_key=?`, workspace, actor.ID).Scan(&previous, &order)
	if errors.Is(err, sql.ErrNoRows) {
		order, _, err = agentPointAppendOrder(ctx, tx, workspace, "users")
		*shapes = append(*shapes, "users")
	}
	if err != nil {
		return nil, err
	}
	var old domain.User
	if len(previous) > 0 {
		if err := json.Unmarshal(previous, &old); err != nil {
			return nil, err
		}
		before.Users = []domain.User{old}
	}
	actor.Via = nil
	if !reflect.DeepEqual(old, actor) {
		after.Users = []domain.User{actor}
		if err := write("users", actor.ID, order, actor, previous); err != nil {
			return nil, err
		}
	}
	// The core viewer is persisted by unscoped legacy mutations.
	after.Viewer = actor
	return json.Marshal(actor)
}

func (s *SQLiteStore) agentPointRoot(ctx context.Context, tx *sqlTx, work *ResourceRead, workspace, workspaceID string, fields []string, viewer json.RawMessage) error {
	patch := map[string]json.RawMessage{}
	for _, field := range fields {
		index, _, _ := metadataLogicalField(field)
		backed, err := metadataFieldRecordBacked(ctx, tx, workspace, field, reflect.TypeFor[domain.Bootstrap]().Field(index).Type)
		if err != nil {
			return err
		}
		if !backed {
			patch[field] = json.RawMessage(`[]`)
		}
	}
	if viewer != nil {
		patch["viewer"] = viewer
	}
	if len(patch) == 0 {
		return nil
	}
	var size int64
	if err := tx.QueryRowContext(ctx, `SELECT `+work.byteLength("data")+` FROM workspace_states WHERE workspace_key=?`, workspace).Scan(&size); err != nil {
		return err
	}
	root, err := s.scanMetadataInlineRoot(ctx, tx, workspace, size)
	if err != nil {
		return err
	}
	defer root.Close()
	manifest, err := root.shapes()
	if err != nil {
		return err
	}
	if manifest == nil {
		manifest = map[string]string{}
	}
	for field := range patch {
		switch field {
		case "viewer":
			part := root.fields[field]
			if part.size == int64(len(viewer)) {
				old := make([]byte, len(viewer))
				if _, err := root.source.ReadAt(old, part.offset); err != nil {
					return err
				}
				if string(old) == string(viewer) {
					delete(patch, field)
				}
			}
		default:
			part := root.fields[field]
			if part.size > 4 {
				return fmt.Errorf("%w: %s", ErrMetadataFieldInline, field)
			}
			manifest[field] = "array"
		}
	}
	if len(patch) == 0 {
		return nil
	}
	if len(patch) > 1 || patch["viewer"] == nil {
		patch[metadataCollectionsKey], err = json.Marshal(manifest)
		if err != nil {
			return err
		}
	}
	return s.writeStreamedMetadataRootPatch(ctx, tx, workspace, workspaceID, root, patch, work, true)
}

func validateAgentChoices(ctx context.Context, tx *sqlTx, work *ResourceRead, workspace string, session domain.AgentSession) error {
	if len(session.LoopIDs) > 10 {
		return fmt.Errorf("%w: a conversation can build at most 10 loops", ErrAgentConversationSelection)
	}
	if len(session.SkillIDs)+len(session.LoopIDs) == 0 {
		return nil
	}
	var data domain.Bootstrap
	if err := loadAgentChoices(ctx, tx, work, workspace, session.SkillIDs, session.LoopIDs, &data); err != nil {
		return err
	}
	if len(data.Loops) != len(session.LoopIDs) {
		return fmt.Errorf("%w: loop not found", ErrAgentConversationSelection)
	}
	if len(data.AgentSkills) != len(session.SkillIDs) || slices.ContainsFunc(data.AgentSkills, func(skill domain.PersonalAgentSkill) bool { return skill.UserID != session.UserID }) {
		return fmt.Errorf("%w: one or more selected skills were not found", ErrAgentConversationSelection)
	}
	return nil
}

func (s *SQLiteStore) installLegacyAgentPoint(workspace string, next domain.Bootstrap, tx *sqlTx, stamp copyStamp) {
	s.mu.Lock()
	defer s.mu.Unlock()
	data, found := s.workspaces[workspace]
	if !found || data.Workspace.ID != stamp.workspaceID {
		return
	}
	base, known := s.copyRevisionLocked(workspace)
	session := next.AgentSessions[0]
	data.AgentSessions = replaceAgentPoint(data.AgentSessions, session, func(record domain.AgentSession) bool { return record.ID == session.ID })
	if len(next.AgentActivities) != 0 {
		data.AgentActivities = append(slices.Clip(data.AgentActivities), next.AgentActivities...)
	}
	if len(next.Users) != 0 {
		user := next.Users[0]
		data.Users = replaceAgentPoint(data.Users, user, func(record domain.User) bool { return record.ID == user.ID })
	}
	if next.Viewer.ID != "" {
		data.Viewer = next.Viewer
	}
	s.workspaces[workspace], s.lastWorkspaceKey = data, workspace
	if known && stamp == (copyStamp{base.workspaceID, base.revision}) {
		if tx.metadataWritten {
			stamp.revision++
		}
		s.setCopyRevisionLocked(workspace, stamp)
	} else {
		s.forgetCopyRevisionLocked(workspace)
	}
}

func replaceAgentPoint[T any](records []T, value T, match func(T) bool) []T {
	if index := slices.IndexFunc(records, match); index >= 0 {
		records = slices.Clone(records)
		records[index] = value
		return records
	}
	return append(slices.Clip(records), value)
}
