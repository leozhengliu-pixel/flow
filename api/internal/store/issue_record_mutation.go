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
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

var ErrIssueVersion = errors.New("issue version conflict")

// ErrNoMutation discards an idempotent operation without persisting an event.
var ErrNoMutation = errors.New("no mutation")

type IssueMutationScope struct {
	RelatedIDs    []string
	IncludeFamily bool
	NewParentID   string
	KnownParentID *string // Optional hint. The locked issue must still have this parent.
	Payload       any
	RebaseVersion *int64 // Optional version advanced directly from the supplied base, including on replay.
}

// UpdateIssueRecord is a bounded entity transaction. The callback may update
// the target, its immediate family, and the supplied related IDs. Large graph
// changes must be scheduled as batches rather than materialized in a request.
// Its metadata changes other than to documents are discarded. Untyped
// callbacks must treat Projects and Trash as read-only (issueUpdateMetadata).
func (s *SQLiteStore) UpdateIssueRecord(ctx context.Context, workspace, id string, expected *int64, scope IssueMutationScope, mutate func(*domain.Bootstrap, *domain.Issue) error) (domain.Issue, error) {
	mutationKey := ChatMutationKey(ctx)
	mutationActor := ""
	if mutationKey != "" {
		actor, ok := actorFromContext(ctx)
		if !ok || actor.App || !validChatKey(workspace, actor.ID, mutationKey) {
			return domain.Issue{}, ErrAuthForbidden
		}
		mutationActor = actor.ID
	}
	webhookEnabled := false
	if s.BoundedMetadataEnabled() {
		if s.webhookConfigured() {
			err := s.retryMetadataWriteWork(ctx, func(ctx context.Context, _ func()) error {
				var err error
				webhookEnabled, err = s.issueMetadataWebhookNeeded(ctx, workspace)
				return err
			})
			if err != nil {
				return domain.Issue{}, err
			}
		}
	} else {
		webhookEnabled = s.webhookConfigured() && s.webhookNeeded(ctx, workspace)
	}
	if len(scope.RelatedIDs) > 100 {
		return domain.Issue{}, fmt.Errorf("too many related issues")
	}
	// Each attempt starts from the server's current copy of the metadata.
	// It runs under writeMu, so the copy cannot change meanwhile.
	fields := issueRecordCallbackFields(scope.Payload)
	var storedMetadata domain.Bootstrap
	loadMetadata := func() (domain.Bootstrap, error) {
		stored, ok := s.storedWorkspace(workspace)
		if !ok {
			return domain.Bootstrap{}, sql.ErrNoRows
		}
		storedMetadata = stored
		metadata := issueUpdateMetadata(stored, fields...)
		if actor, ok := actorFromContext(ctx); ok {
			actor = mutationInputActor(actor)
			metadata.Viewer = actor
			role, status, err := s.WorkspaceRole(ctx, metadata.Workspace.ID, actor.ID)
			if err != nil {
				return domain.Bootstrap{}, PreWriteDatabaseError(err)
			}
			if mutationKey != "" && status != "active" {
				return domain.Bootstrap{}, ErrAuthForbidden
			}
			metadata.ViewerRole = role
		}
		if !s.BoundedMetadataEnabled() {
			// Bounded writes read the rows of the people they can name
			// in the transaction instead (issueMoveAudience).
			if err := s.loadMemberAccess(ctx, &metadata); err != nil {
				return domain.Bootstrap{}, err
			}
		}
		return metadata, nil
	}
	var metadata domain.Bootstrap
	var result domain.Issue
	var event domain.DomainEvent
	var realtime json.RawMessage
	var publicationWork *ResourceRead
	defer func() { publicationWork.Close() }()
	var progressMetadata *domain.Bootstrap
	metadataWritten := false
	// written: the issues this write changed (the target and its family).
	var written []string
	// affected: the other issues whose version this write raised (an
	// auto-closed parent, sub-issues moved with their parent).
	var affected []domain.IssueVersion
	knownParent := scope.KnownParentID
	// A metadata record the write changes (a project's progress, a document's
	// scope) was changed on another server in the same field: refresh it and
	// rerun the write; after the last attempt the conflict is the error.
	refresh := s.refreshConflictedMetadata(ctx, workspace)
	if s.BoundedMetadataEnabled() {
		refresh = s.refreshConflictedLogicalMetadata(ctx, workspace)
	}
	apply := func(ctx context.Context, stopWorkRetry func()) error {
		var err error
		// The callback edits a metadata clone (sharing only what it never
		// changes, see issueUpdateMetadata) and progress refreshes copy the
		// projects they change, so readers keep the committed snapshot while
		// the transaction runs (see SQLiteStore.writeMu).
		if err := s.writeMu.LockContext(ctx); err != nil {
			return err
		}
		defer s.writeMu.Unlock()
		if metadata, err = loadMetadata(); err != nil {
			return err
		}
		progressMetadata, metadataWritten, written, affected = nil, false, nil, nil
		// writeMu holds the copy persistIssueMetadata starts from (and its
		// revision) until the install. The metadata this write changes is
		// that copy's projects and documents.
		ctx, copyWrite := s.watchMetadataWrite(ctx, workspace)
		tx, err := s.db.BeginTx(ctx, s.recordTxOptions())
		if err != nil {
			return err
		}
		defer tx.Rollback()
		result = domain.Issue{}
		if issueRenumbering(ctx) && s.BoundedMetadataEnabled() {
			// The installed image holds NextIssueNumber (issueTeamMove).
			if metadata.NextIssueNumber, err = s.issueUpdateSequence(ctx, tx, workspace); err != nil {
				return err
			}
		} else if issueRenumbering(ctx) {
			// Lock the sequence before any issue row, in the order issue
			// creation takes them.
			next, err := s.lockedNextIssueNumber(ctx, tx, workspace)
			if err != nil {
				return err
			}
			metadata.NextIssueNumber = max(metadata.NextIssueNumber, next)
		}
		// Discover the rows without holding any of them. A peer can move
		// an issue meanwhile, so check the links again under the locks.
		if knownParent == nil {
			var parent string
			if err := tx.QueryRowContext(ctx, "SELECT parent_id FROM issue_records WHERE workspace_key=? AND id=?", workspace, id).Scan(&parent); err != nil {
				return err
			}
			knownParent = &parent
		}
		named := append([]string{id}, scope.RelatedIDs...)
		above := map[string]string{}
		for _, parent := range []string{scope.NewParentID, *knownParent} {
			for parent != "" {
				if _, seen := above[parent]; seen {
					break
				}
				if len(above) > 64 {
					if err := s.validateIssuePointWrite(ctx, tx, workspace); err != nil {
						return err
					}
					return fmt.Errorf("issue ancestor limit exceeded")
				}
				var next string
				if err := tx.QueryRowContext(ctx, "SELECT parent_id FROM issue_records WHERE workspace_key=? AND id=?", workspace, parent).Scan(&next); err != nil {
					if errors.Is(err, sql.ErrNoRows) {
						break
					}
					return err
				}
				named = append(named, parent)
				above[parent] = next
				parent = next
			}
		}
		family := []string{id}
		if *knownParent != "" {
			family = append(family, *knownParent)
		}
		var members []string
		if scope.IncludeFamily {
			members, err = childIssueIDs(ctx, tx, workspace, family...)
			if err != nil {
				return err
			}
		}
		bodies, err := lockIssueEditRows(ctx, tx, workspace, slices.Concat(named, members))
		if err != nil {
			return err
		}
		raw := bodies[id]
		if raw == nil {
			return sql.ErrNoRows
		}
		// The epoch follows every issue lock and precedes even a replay
		// receipt or a version conflict.
		if err := s.validateIssuePointWrite(ctx, tx, workspace); err != nil {
			return err
		}
		var original domain.Issue
		if err := json.Unmarshal(raw, &original); err != nil {
			return err
		}
		normalizeIssueRecord(&original)
		result = original
		receipt := issueMutationReceipt{issueID: id}
		if scope.RebaseVersion != nil {
			*scope.RebaseVersion = 0
		}
		if mutationKey != "" {
			applied, found, err := readChatMutationReceipt(ctx, tx, workspace, mutationActor, mutationKey)
			if err != nil {
				return err
			}
			if found {
				if applied.issueID != id {
					return ErrIssueQuery
				}
				if scope.RebaseVersion != nil {
					*scope.RebaseVersion = applied.rebaseVersion
				}
				return ErrNoMutation
			}
		}
		if expected != nil {
			if err := checkIssueFieldVersion(ctx, tx, workspace, original, *expected, scope.Payload); err != nil {
				return err
			}
		}
		if parent := optionalValue(original.ParentID); parent != *knownParent {
			knownParent = &parent
			return ErrConcurrentWrite
		}
		previous := map[string]domain.Issue{}
		metadata.Issues = []domain.Issue{}
		addIssue := func(encoded []byte) error {
			var issue domain.Issue
			if err := json.Unmarshal(encoded, &issue); err != nil {
				return err
			}
			normalizeIssueRecord(&issue)
			if _, seen := previous[issue.ID]; !seen {
				previous[issue.ID] = issue
				metadata.Issues = append(metadata.Issues, issue)
			}
			return nil
		}
		// Keep the callback's order: named issues first, then family.
		slices.Sort(named)
		for _, key := range slices.Compact(named) {
			if encoded := bodies[key]; encoded != nil {
				if err := addIssue(encoded); err != nil {
					return err
				}
			}
		}
		for key, parent := range above {
			if stored, ok := previous[key]; !ok || optionalValue(stored.ParentID) != parent {
				return ErrConcurrentWrite
			}
		}
		if scope.IncludeFamily {
			members, err = childIssueIDs(ctx, tx, workspace, family...)
			if err != nil {
				return err
			}
			for _, key := range members {
				encoded := bodies[key]
				if encoded == nil {
					return ErrConcurrentWrite
				}
				if err := addIssue(encoded); err != nil {
					return err
				}
			}
		}
		if len(metadata.Issues) > 1000 {
			return fmt.Errorf("issue family exceeds the synchronous mutation limit")
		}
		var target *domain.Issue
		for i := range metadata.Issues {
			if metadata.Issues[i].ID == id {
				target = &metadata.Issues[i]
				break
			}
		}
		if target == nil {
			return sql.ErrNoRows
		}
		var projectInputs *issueHotInputs
		var editor *issueEditorLookups
		if s.BoundedMetadataEnabled() {
			states, err := s.loadIssueWorkflowStates(ctx, workspace, &metadata, scope.Payload)
			if err != nil {
				return err
			}
			defer states.close()
			metadata.States = states.states
			storedMetadata.States = slices.Clone(states.states)
			// An untyped payload (the stale-close and archive automation) runs
			// applyUpdate's state path at most: it reads the closure of an
			// update without input fields. Its event payload is unchanged.
			input, _ := scope.Payload.(domain.IssueUpdateInput)
			var inputs *issueHotInputs
			if issueHotInputsSupported(metadata.Issues, *target, input) {
				if inputs, err = s.loadIssueHotInputs(ctx, workspace, &metadata, *target, input); err != nil {
					return err
				}
				defer inputs.close()
				inputs.install(&metadata, &storedMetadata)
			} else if issueProjectInputsSupported(*target, input) {
				if projectInputs, err = s.loadIssueProjectInputs(ctx, workspace, &metadata, *target, input); err != nil {
					return err
				}
				defer projectInputs.close()
				projectInputs.installProjects(&metadata, &storedMetadata)
				inputs = projectInputs
			} else {
				return ErrBoundedMetadataCoverage
			}
			_, actor := actorFromContext(ctx)
			moving := input.TeamID != nil && *input.TeamID != target.Team.ID
			if issueRenumbering(ctx) || moving {
				users := []string{metadata.Viewer.ID}
				for _, user := range metadata.Users {
					users = append(users, user.ID)
				}
				if issueRenumbering(ctx) && actor {
					metadata.Members, metadata.TeamMembers, err = inputs.issueMoveAudience(ctx, tx, metadata.Workspace.ID, users)
				} else {
					// Without the marker, or without an actor, the literal
					// writer keeps the installed member snapshots.
					metadata.Members, metadata.TeamMembers, err = inputs.issueMoveSnapshotAudience(ctx, users)
				}
				if err != nil {
					return PreWriteDatabaseError(err)
				}
				storedMetadata.Members, storedMetadata.TeamMembers = slices.Clone(metadata.Members), slices.Clone(metadata.TeamMembers)
			}
			if moving && !issueRenumbering(ctx) {
				// Moved by another write since the caller read the issue: the
				// legacy write numbers it from the snapshot, unlocked.
				metadata.NextIssueNumber, err = inputs.issueMoveSnapshotNumber(ctx)
				if err != nil {
					return err
				}
				storedMetadata.NextIssueNumber = metadata.NextIssueNumber
			}
			if editor, err = newIssueEditorLookups(ctx, inputs, tx, workspace, metadata.Workspace.ID, *target); err != nil {
				return err
			}
			defer editor.close()
			editor.liveMembers = issueRenumbering(ctx) && actor
		}
		metadata.Activities = map[string][]domain.ActivityEvent{}
		metadata.Comments = map[string][]domain.Comment{}
		metadata.ActivityHistoryHeads = map[string]domain.ActivityEvent{}
		// Activity heads are read lazily, only for the issues whose timeline
		// the callback appends to (two bounded index lookups per issue), never
		// for the rest of the loaded family.
		metadata.ActivityHistoryLoader = func(issueID string) (domain.ActivityHistorySnapshot, error) {
			return loadIssueHistoryHead(ctx, tx, workspace, issueID)
		}
		rows, err := tx.QueryContext(ctx, `SELECT data FROM workspace_content_records WHERE workspace_key=? AND kind='notification' AND resource_id=? ORDER BY created_at DESC LIMIT 1000`, workspace, id)
		if err != nil {
			return err
		}
		for rows.Next() {
			var encoded []byte
			if err := rows.Scan(&encoded); err != nil {
				rows.Close()
				return err
			}
			var notification domain.Notification
			if err := json.Unmarshal(encoded, &notification); err != nil {
				rows.Close()
				return err
			}
			metadata.Notifications = append(metadata.Notifications, notification)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
		metadata.NotificationDeliveries, err = issueNotificationDeliveries(ctx, tx, workspace, metadata.Notifications)
		if err != nil {
			return err
		}
		if editor != nil {
			editor.install(&metadata)
		} else {
			metadata.FormerMembers = s.formerMemberLookup(ctx, tx, &metadata)
			metadata.CollaborationUpdates = collaborationUpdatesLookup(ctx, tx, workspace)
		}
		if len(fields) > 0 && !slices.Contains(fields, "projects") {
			if projectInputs != nil {
				metadata.Projects = nil
			}
			copyMutationProjects(&metadata, storedMetadata)
		}
		stopWorkRetry()
		err = mutate(&metadata, target)
		metadata.CollaborationUpdates = nil
		metadata.FormerMembers = nil
		metadata.CollaborationWork = nil
		if editor != nil && editor.err != nil {
			// A budget, coverage or cancellation failure of a bounded lookup
			// the callback used; SQL errors keep the legacy warning.
			return editor.err
		}
		if metadata.ActivityHistoryError != nil {
			return metadata.ActivityHistoryError
		}
		if len(fields) > 0 {
			restoreUnlistedMetadata(&metadata, storedMetadata, fields)
		}
		if err != nil {
			if errors.Is(err, ErrNoMutation) {
				result = original
				if mutationKey != "" {
					if receiptErr := writeChatMutationReceipt(ctx, tx, workspace, mutationActor, mutationKey, receipt); receiptErr != nil {
						return receiptErr
					}
					if commitErr := tx.Commit(); commitErr != nil {
						return commitErr
					}
				}
				return err
			}
			return err
		}
		target.Version = original.Version + 1
		target.UpdatedAt = time.Now().UTC()
		result = *target
		writeCtx := ctx
		if s.BoundedMetadataEnabled() {
			writeCtx = withIssueRecordWriteAdmission(ctx, s)
		}
		for _, issue := range metadata.Issues {
			if !reflect.DeepEqual(previous[issue.ID], issue) {
				if err := s.writeIssueRecord(writeCtx, tx, workspace, issue, metadata); err != nil {
					return err
				}
				written = append(written, issue.ID)
				if issue.ID != id && issue.Version != previous[issue.ID].Version {
					affected = append(affected, domain.IssueVersion{ID: issue.ID, Version: issue.Version})
				}
			}
		}
		if issueRenumbering(ctx) {
			if err := advanceIssueNumberSequence(ctx, tx, workspace, metadata.Issues); err != nil {
				return err
			}
		}
		for resource, items := range metadata.Activities {
			for _, item := range items {
				if head, exists := metadata.ActivityHistoryHeads[resource]; exists && item.ID == head.ID {
					delete(metadata.ActivityHistoryHeads, resource)
					if reflect.DeepEqual(head, item) {
						continue
					}
				}
				if err := writeContentRecord(writeCtx, tx, workspace, "activity", resource, item); err != nil {
					return err
				}
			}
		}
		for resource, head := range metadata.ActivityHistoryHeads {
			if head.Type != "issue.updated" || !hasIssueActivityChanges(head.Metadata) {
				continue
			}
			if err := deleteIssueActivity(ctx, tx, workspace, resource, head.ID); err != nil {
				return err
			}
		}
		metadata.ActivityHistoryLoader = nil
		metadata.ActivityHistoryError = nil
		metadata.ActivityHistoryHeads = nil
		for resource, items := range notificationRecords(metadata.Notifications) {
			for _, item := range items {
				if err := writeContentRecord(writeCtx, tx, workspace, "notification", resource, item); err != nil {
					return err
				}
			}
		}
		for _, delivery := range metadata.NotificationDeliveries {
			if err := writeContentRecord(writeCtx, tx, workspace, "delivery", "", delivery); err != nil {
				return err
			}
		}
		// Issue edits only touch issue records, except the progress history
		// of the projects whose scope or completion they changed and the
		// scope documents attached to an issue inherit from its team
		// (domain.Document.InheritedTeamIDs) when it moved team.
		loadedIssues := make([]domain.Issue, 0, len(previous))
		for _, issue := range previous {
			loadedIssues = append(loadedIssues, issue)
		}
		var documents []domain.Document
		if original.Team.ID != result.Team.ID {
			documents = metadata.Documents
		}
		var publication *metadataLogicalPublication
		if projectInputs != nil {
			publication, err = s.persistSelectedIssueMetadata(ctx, tx, workspace, storedMetadata, loadedIssues, metadata.Issues, documents, projectInputs)
			if publication != nil {
				defer publication.Close()
			}
		} else {
			progressMetadata, err = s.persistIssueMetadata(ctx, tx, workspace, loadedIssues, metadata.Issues, documents)
		}
		if err != nil {
			return err
		}
		metadataWritten = tx.metadataWritten
		var output *ResourceRead
		if s.BoundedMetadataEnabled() {
			output = &ResourceRead{store: s}
		}
		defer func() {
			if publicationWork != output {
				output.Close()
			}
		}()
		receipts := []domain.Issue{result, original}
		if err := projectLiveIssueLabels(ctx, tx, workspace, receipts, output); err != nil {
			return err
		}
		result = receipts[0]
		payload, before, err := issueUpdateEventFields(ctx, output, receipts[1], result, scope.Payload, webhookEnabled)
		if err != nil {
			return err
		}
		event = domain.DomainEvent{ID: idgen.New("evt_"), Type: "issue.updated", AggregateID: id, Payload: payload, PreviousValues: before, CreatedAt: time.Now().UTC()}
		if output != nil {
			realtime, err = s.encodeMetadataRealtimePayload(ctx, output, payload, result, "issue.updated")
			if err != nil {
				return err
			}
		} else {
			realtime = enrichMetadataRealtimePayload(payload, result, event.Type)
		}
		if _, err := insertDomainEvent(ctx, tx, domainEventRow{ID: event.ID, Type: event.Type, AggregateID: id, Payload: payload, PreviousValues: before, CreatedAt: event.CreatedAt.Format(time.RFC3339Nano), WorkspaceID: metadata.Workspace.ID, WorkspaceKey: workspace}); err != nil {
			return err
		}
		if mutationKey != "" {
			if scope.RebaseVersion != nil && expected != nil && *expected == original.Version {
				receipt.rebaseVersion = result.Version
			}
			if err := writeChatMutationReceipt(ctx, tx, workspace, mutationActor, mutationKey, receipt); err != nil {
				return err
			}
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		publicationWork.Close()
		publicationWork = output
		if scope.RebaseVersion != nil {
			*scope.RebaseVersion = receipt.rebaseVersion
		}
		if publication != nil {
			if err := publication.Install(); err != nil {
				return err
			}
		}
		if progressMetadata != nil {
			s.installWrittenWorkspace(workspace, *progressMetadata, false, copyWrite)
		}
		if metadataWritten {
			s.dropMetadataCache(ctx, workspace)
		}
		return nil
	}
	err := mutationAttempts(ctx, fullMutationAttempts, func(ctx context.Context) error {
		return s.retryMetadataWriteWork(ctx, apply)
	}, refresh)
	projectReceipt := func(receiptErr error) (domain.Issue, error) {
		items := []domain.Issue{result}
		if projectErr := s.HideDeletedIssueLabels(ctx, workspace, items); projectErr != nil {
			return domain.Issue{}, projectErr
		}
		return items[0], receiptErr
	}
	if errors.Is(err, ErrNoMutation) {
		return projectReceipt(nil)
	}
	if errors.Is(err, ErrIssueVersion) {
		return projectReceipt(err)
	}
	if MetadataWorkContended(err) {
		return domain.Issue{}, err
	}
	if err != nil {
		return result, err
	}
	// Servers sharing the hot cache must not serve the records or query pages
	// from before this write (a re-parented issue's old parent, say).
	s.invalidateIssueRecords(ctx, workspace, written)
	result.AffectedIssues = affected
	if sink := s.webhook(); sink != nil {
		sink(workspace, webhookEvent(ctx, event, realtime))
	}
	if sink := s.realtime(); sink != nil {
		actor, _ := actorFromContext(ctx)
		sink(workspace, domain.RealtimeEvent{ID: event.ID, Type: event.Type, AggregateID: id, Payload: realtime, ActorID: actor.ID, ClientID: realtimeClientFromContext(ctx), CreatedAt: event.CreatedAt})
	}
	// Return the projection from the committed transaction even when
	// publication ends the request context.
	return result, nil
}

func childIssueIDs(ctx context.Context, tx *sqlTx, workspace string, parents ...string) ([]string, error) {
	where, args := bindList("parent_id", parents)
	rows, err := tx.QueryContext(ctx, `SELECT id FROM issue_records WHERE workspace_key=? AND `+where+` ORDER BY id LIMIT 1001`, append([]any{workspace}, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// Sort before batching as well as in SQL. MySQL must visit the primary
// index in order, and PostgreSQL must use the same byte order as Go.
func lockIssueEditRows(ctx context.Context, tx *sqlTx, workspace string, ids []string) (map[string][]byte, error) {
	table, order, suffix := "issue_records", "id", ""
	switch tx.dialect {
	case "mysql":
		table += " FORCE INDEX (PRIMARY)"
	case "postgres":
		order += ` COLLATE "C"`
	}
	if tx.dialect != "sqlite" {
		suffix = " FOR UPDATE"
	}
	slices.Sort(ids)
	result := map[string][]byte{}
	for part := range slices.Chunk(slices.Compact(ids), issueRecordBatchSize) {
		where, args := bindList("id", part)
		rows, err := tx.QueryContext(ctx, `SELECT id,data FROM `+table+` WHERE workspace_key=? AND `+where+` ORDER BY `+order+suffix, append([]any{workspace}, args...)...)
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
			result[id] = raw
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return nil, err
		}
	}
	return result, nil
}

func issueUpdateEventFields(ctx context.Context, owner *ResourceRead, original, updated domain.Issue, input any, previous bool) (payload, before []byte, err error) {
	if input != nil {
		payload, err = encodeOwnedMetadataValue(ctx, owner, input)
		if err != nil || !previous {
			return payload, nil, err
		}
	}
	var scratch *ResourceRead
	if owner != nil {
		scratch = &ResourceRead{store: owner.store}
		defer scratch.Close()
	}
	readFields := func(issue domain.Issue) (map[string]json.RawMessage, error) {
		raw, err := encodeOwnedMetadataValue(ctx, scratch, issue)
		if err != nil {
			return nil, err
		}
		if scratch != nil {
			work, err := issueRecordDecodeWork(ctx, raw)
			if err != nil {
				return nil, err
			}
			if err := scratch.reserve(ctx, work); err != nil {
				return nil, err
			}
		}
		var fields map[string]json.RawMessage
		err = json.Unmarshal(raw, &fields)
		return fields, err
	}
	old, err := readFields(original)
	if err != nil {
		return nil, nil, err
	}
	next, err := readFields(updated)
	if err != nil {
		return nil, nil, err
	}
	changed, previousFields := map[string]json.RawMessage{}, map[string]json.RawMessage{}
	for field, value := range next {
		if !bytes.Equal(value, old[field]) {
			changed[field] = value
			previousFields[field] = old[field]
		}
	}
	for field, value := range old {
		if _, exists := next[field]; !exists {
			changed[field] = json.RawMessage("null")
			previousFields[field] = value
		}
	}
	if input == nil {
		payload, err = encodeOwnedMetadataValue(ctx, owner, changed)
		if err != nil {
			return nil, nil, err
		}
	}
	if previous {
		before, err = encodeOwnedMetadataValue(ctx, owner, previousFields)
	}
	return payload, before, err
}
