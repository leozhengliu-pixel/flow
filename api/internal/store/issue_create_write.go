package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/telemetry"
)

// createBoundedIssueRecords retains the creation callback and transaction,
// selecting only its template, policy and reference closure. Metadata outside
// that closure stays in the installed logical image through publication.
func (s *SQLiteStore) createBoundedIssueRecords(ctx context.Context, workspace string, payload any, mutate func(*domain.Bootstrap) (string, error)) error {
	input, ok := payload.(domain.IssueCreateInput)
	if !ok || !metadataOutputOwnerPresent(ctx) {
		return ErrBoundedMetadataCoverage
	}
	if workspace == "" {
		s.mu.RLock()
		workspace = s.lastWorkspaceKey
		s.mu.RUnlock()
	}
	binding, session := ctx.Value(issueCreateSessionKey{}).(issueCreateSession)
	if _, found := s.storedWorkspace(workspace); !found {
		if session {
			return ErrAuthForbidden
		}
		return fmt.Errorf("workspace not found")
	}
	// The literal writer captures its actor before the retry loop. A
	// concurrent profile refresh during a metadata rebase must not change the
	// actor of the retried creation.
	actor, hasActor := actorFromContext(ctx)
	if session && (!hasActor || actor.ID != binding.actor || binding.store != s || workspace != binding.workspace ||
		!binding.matches(input) || IssueCreationKey(ctx) != "" || !s.RecordJournalReady()) {
		return ErrAuthForbidden
	}
	if !hasActor {
		entryCtx := metadataLogicalUnpinnedContext(context.WithoutCancel(ctx))
		entryCtx = context.WithValue(entryCtx, metadataWorkLeaseKey{}, nil)
		source, err := s.retainMetadataLogicalSource(entryCtx, workspace)
		if err != nil {
			return err
		}
		owner := &ResourceRead{store: s, source: source}
		index, _, _ := metadataLogicalField("viewer")
		value, err := owner.node(entryCtx, source.fields[index], false)
		if err != nil {
			owner.Close()
			return err
		}
		actor = value.Interface().(domain.User)
		if !registerMetadataOutputClose(ctx, owner.Close) {
			owner.Close()
			return ErrBoundedMetadataCoverage
		}
	}
	if err := ctx.Err(); err != nil {
		if hasActor {
			return ErrAuthForbidden
		}
		return err
	}
	ctx = metadataLogicalUnpinnedContext(ctx)
	ctx = context.WithValue(ctx, metadataWorkLeaseKey{}, nil)
	ctx, finish, err := s.startMetadataTimestampInputs(ctx)
	if err != nil {
		return err
	}
	defer finish()
	var event domain.DomainEvent
	var realtime json.RawMessage
	// The admitted work of the attempt whose event and realtime payload are
	// held above; released once they are published (or abandoned).
	releaseEvent := func() {}
	defer func() { releaseEvent() }()
	extra := map[RecordKey]bool{}
	inlineReferences := false
	metadataWritten := false
	pointProjects := newLegacyMetadataPointRequest([]string{"projects"})
	traceStart(ctx, "issue_create")
	apply := func(ctx context.Context, stopWorkRetry func()) error {
		// Clone the immutable inputs before joining the writer queue. A local
		// publication while queued invalidates the clone, not the attempt.
		snapshot, err := s.retainMetadataLogicalSource(ctx, workspace)
		if err != nil {
			return err
		}
		cloned, err := cloneIssueCreateInputs(ctx, snapshot)
		snapshot.Release()
		if err != nil {
			return err
		}
		defer func() {
			if cloned != nil {
				cloned.Release()
			}
		}()
		traceMark(ctx, "snapshot")
		if !session || binding.serialized {
			if err := s.writeMu.LockContext(ctx); err != nil {
				return err
			}
			defer s.writeMu.Unlock()
			traceLocked(ctx)
			defer traceUnlocked(ctx)
		}
		if _, found := s.storedWorkspace(workspace); !found {
			if session {
				return ErrAuthForbidden
			}
			return fmt.Errorf("workspace not found")
		}
		unbind, err := s.bindMetadataTimestampInputs(ctx)
		if err != nil {
			return err
		}
		defer unbind()
		attempt := &boundedDiscussionAttempt{owner: &ResourceRead{store: s}}
		transferred := false
		defer func() {
			if !transferred {
				attempt.Close()
			}
		}()
		source, err := s.retainMetadataLogicalSource(ctx, workspace)
		if err != nil {
			return err
		}
		attempt.owner.source = source
		if source != snapshot {
			cloned.Release()
			cloned, err = cloneIssueCreateInputs(ctx, source)
			if err != nil {
				return err
			}
		}
		var data domain.Bootstrap
		attempt.data = &data
		for _, name := range []string{"workspace", "viewerRole"} {
			index, _, _ := metadataLogicalField(name)
			value, err := attempt.owner.node(ctx, cloned.fields[index], false)
			if err != nil {
				return err
			}
			reflect.ValueOf(&data).Elem().Field(index).Set(value)
		}
		if err := attempt.reserveValue(ctx, actor); err != nil {
			return err
		}
		data.Viewer = actor
		if hasActor && !session {
			role, err := s.mutationWorkspaceRole(ctx, data.Workspace.ID, actor.ID)
			if err != nil {
				return err
			}
			data.ViewerRole = role
		}
		inputs, err := s.beginIssueCreateInputs(ctx, cloned, &data, input)
		if err != nil {
			return err
		}
		attempt.inputs = inputs.issueHotInputs
		var workflowVersions map[string]int64
		if binding.target.project != "" {
			workflowVersions, err = binding.workflowVersions(ctx)
			if err != nil {
				return err
			}
		}
		tx, err := s.db.BeginTx(ctx, s.recordTxOptions())
		if err != nil {
			return PreWriteDatabaseError(err)
		}
		defer tx.Rollback()
		if err := tx.reserveInboxRetry(ctx); err != nil {
			return err
		}
		if session {
			if err := lockDocumentJournalMode(ctx, tx); err != nil {
				return err
			}
		}
		var refs map[RecordKey]bool
		if tx.dialect != "sqlite" {
			if binding.target.project != "" {
				tx.issueProjectTarget = binding.target.project
				if err := binding.lockInlineProject(ctx, tx); err != nil {
					return err
				}
			} else {
				if inlineReferences {
					// An inline collection shares its row with metadata this
					// callback can change. Take it first, without an upgrade.
					if err := lockRows(ctx, tx, "SELECT workspace_id FROM workspace_states WHERE workspace_key=? FOR UPDATE NOWAIT", workspace); err != nil {
						return workflowLockError(tx, err)
					}
				}
				refs = inputs.createReferences(extra)
				lockReferences := s.planIssueReferences(workspace, input.CycleID, inputs.effective.ProjectID, nil, nil, refs, nil)
				if err := lockReferences(ctx, tx, nil, input.ParentID != nil || input.TemplateID != ""); err != nil {
					return err
				}
			}
		}
		verifyFamily, err := lockCreationFamily(ctx, tx, workspace, input.ParentID)
		if err != nil {
			return err
		}
		lock := ""
		if s.dialect != "sqlite" {
			lock = " FOR UPDATE"
		}
		last, err := lockIssueCreateSequence(ctx, tx, workspace, lock)
		if err != nil {
			return err
		}
		data.NextIssueNumber = last + 1
		if verifyFamily != nil {
			if err := verifyFamily(); err != nil {
				return err
			}
			lock = "" // Further reads use the rows already held.
		}
		readStamp := readMetadataStamp
		if session || s.metadataResidency.requireCoverage {
			readStamp = readMetadataStampWithCoverage
		}
		baseStamp, err := readStamp(ctx, tx, workspace)
		if session && (errors.Is(err, sql.ErrNoRows) || err == nil && baseStamp.workspaceID != binding.workspaceID) {
			return ErrAuthForbidden
		}
		if err != nil {
			return err
		}
		if data.Workspace.ID != baseStamp.workspaceID {
			// SQL still names the authorized workspace. Discard this generation
			// before entering the callback and use the bounded refresh path.
			if session {
				return errMutationCopyStale
			}
			return ErrResourceAccessChanged
		}
		if inlineReferences && (source.Stamp() != baseStamp || source.behind.Load()) {
			return errMutationCopyStale
		}
		attempt.rows = s.newIssueMutationRows(tx, workspace)
		if key := IssueCreationKey(ctx); key != "" {
			var present int
			err := tx.QueryRowContext(ctx, `SELECT 1 FROM issue_records WHERE workspace_key=? AND id=?`+lock, workspace, key).Scan(&present)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if err == nil {
				records, err := attempt.rows.load(ctx, []string{key}, false)
				if err != nil {
					return err
				}
				if record, ok := records[key]; ok {
					var issue domain.Issue
					if err := json.Unmarshal(record.raw, &issue); err != nil {
						return err
					}
					data.Issues = append(data.Issues, issue)
				}
			}
		}
		previous := map[string]domain.Issue{}
		if input.ParentID != nil && *input.ParentID != "" {
			// The legacy creation path reads the parent and then its children,
			// each in ID order with its independent synchronous limit.
			for _, column := range []string{"id", "parent_id"} {
				ids, err := s.issueCreateFamilyIDs(ctx, tx, workspace, column, *input.ParentID, lock, attempt.owner)
				if err != nil {
					return err
				}
				for start := 0; start < len(ids); start += 1000 {
					batch := ids[start:min(start+1000, len(ids))]
					records, err := attempt.rows.load(ctx, batch, false)
					if err != nil {
						return err
					}
					for _, recordID := range batch {
						record, ok := records[recordID]
						if !ok {
							continue
						}
						// Creation uses the stored JSON without normalizing the
						// parent's embedded references.
						var issue domain.Issue
						if err := json.Unmarshal(record.raw, &issue); err != nil {
							return err
						}
						record.issue = issue
						if _, seen := previous[record.issue.ID]; !seen {
							previous[record.issue.ID] = record.issue
							data.Issues = append(data.Issues, record.issue)
						}
					}
				}
			}
			if len(previous) > 1000 {
				return fmt.Errorf("issue family exceeds synchronous limit")
			}
		}
		_, err = inputs.finishCreateInputs(ctx, &data)
		if err != nil {
			return err
		}
		inputs.install(&data)
		var point *smallRecordAttempt
		var expires time.Time
		if session {
			point = newSmallRecordAttempt(s, tx, attempt.owner, workspace, baseStamp, source)
			expires, err = binding.verify(ctx, point, &data)
			if err != nil {
				return PreWriteDatabaseError(err)
			}
		}
		data.Activities, data.Comments = map[string][]domain.ActivityEvent{}, map[string][]domain.Comment{}
		data.Notifications, data.NotificationDeliveries = []domain.Notification{}, []domain.NotificationDelivery{}
		attempt.lookups, err = newIssueEditorLookups(ctx, inputs.issueHotInputs, tx, workspace, data.Workspace.ID, domain.Issue{})
		if err != nil {
			return err
		}
		releaseCallback, err := attempt.reserveIssueCreateCallback(ctx, data, payload)
		if err != nil {
			return err
		}
		defer releaseCallback()
		before := cloneBootstrap(data)
		attempt.lookups.install(&data)
		if !registerMetadataOutputClose(ctx, attempt.Close) {
			return ErrBoundedMetadataCoverage
		}
		transferred = true
		stopWorkRetry()
		traceMark(ctx, "load")
		id, err := mutate(&data)
		releaseCallback()
		data.FormerMembers, data.IssueReaders, data.CollaborationUpdates, data.CollaborationWork = nil, nil, nil, nil
		if err != nil {
			return err
		}
		if err := attempt.lookups.check(); err != nil {
			return err
		}
		traceMark(ctx, "mutate")
		newCount := 0
		var created domain.Issue
		changed := []domain.Issue{}
		for _, issue := range data.Issues {
			if issue.ID == id {
				created = issue
			}
			old, exists := previous[issue.ID]
			if !exists {
				newCount++
			}
			last = max(last, issue.Number)
			if !exists || !reflect.DeepEqual(old, issue) {
				changed = append(changed, issue)
			}
		}
		if binding.target.project != "" && (!binding.matches(input) || created.Team.ID != binding.team ||
			created.Project == nil || created.Project.ID != binding.target.project || created.State.ID != binding.target.state) {
			return ErrAuthForbidden
		}
		if refs != nil {
			if err := checkCreateReferences(ctx, tx, workspace, refs, extra, previous, changed, &inlineReferences); err != nil {
				return err
			}
		}
		if err := lockCallbackCycles(ctx, tx, workspace, input.CycleID, previous, changed); err != nil {
			return err
		}
		if err := s.writeIssueCreateRows(ctx, tx, workspace, attempt.rows, changed, data); err != nil {
			return err
		}
		if created.ID == "" || newCount < 1 || newCount > 1000 {
			return fmt.Errorf("invalid issue create result")
		}
		if err := writeIssueNumber(ctx, tx, workspace, last); err != nil {
			return err
		}
		counts := tx.pendingIssueCounts(ctx)
		counts.totals = append(counts.totals, func() error {
			_, err := tx.ExecContext(ctx, `INSERT INTO issue_collection_counts(workspace_key,total) VALUES(?,?) ON CONFLICT(workspace_key) DO UPDATE SET total=issue_collection_counts.total+excluded.total`, workspace, newCount)
			return err
		})
		if err := func() error {
			releaseContent, err := reserveIssueBatchContentEncoding(ctx, s, data)
			if err != nil {
				return err
			}
			defer releaseContent()
			writeCtx := context.WithValue(ctx, legacyContentWriteBudgetKey{}, s)
			for resource, items := range data.Activities {
				for _, item := range items {
					if err := writeContentRecord(writeCtx, tx, workspace, "activity", resource, item); err != nil {
						return err
					}
				}
			}
			for resource, items := range data.Comments {
				for _, item := range items {
					if err := writeContentRecord(writeCtx, tx, workspace, "comment", resource, item); err != nil {
						return err
					}
				}
			}
			for resource, items := range notificationRecords(data.Notifications) {
				for _, item := range items {
					if err := writeContentRecord(writeCtx, tx, workspace, "notification", resource, item); err != nil {
						return err
					}
				}
			}
			for _, item := range data.NotificationDeliveries {
				if err := writeContentRecord(writeCtx, tx, workspace, "delivery", "", item); err != nil {
					return err
				}
			}
			return nil
		}(); err != nil {
			return err
		}
		traceMark(ctx, "records")
		patches, releasePatches, err := inputs.patch(ctx, before, data)
		if err != nil {
			return err
		}
		defer releasePatches()
		// NextIssueNumber is transient and does not appear in the logical
		// field transform. A plain create only advances its SQL sequence.
		recordsOnly := session && len(patches) == 0 && len(data.Issues) == 1 && created.Project == nil
		var merged *metadataLogicalSource
		if !recordsOnly {
			patches["nextIssueNumber"] = metadataAggregateNativeNode{reflect.ValueOf(data.NextIssueNumber)}
			requested, err := source.Transform(ctx, func(name string, original metadataLogicalNode) (metadataAggregateNode, bool, error) {
				if patch, ok := patches[name]; ok {
					return patch, true, nil
				}
				return metadataAggregateStoredNode{original}, false, nil
			})
			if err != nil {
				return err
			}
			defer requested.Release()
			loaded := make([]domain.Issue, 0, len(previous))
			for _, issue := range previous {
				loaded = append(loaded, issue)
			}
			progress, err := s.prepareScopedIssueReactionProgress(ctx, requested, loaded, data.Issues)
			if err != nil {
				return err
			}
			defer progress.Close()
			fields := []string{}
			for name := range patches {
				fields = append(fields, name)
			}
			slices.Sort(fields)
			persistCtx := context.WithValue(ctx, legacyMetadataExtraFieldsKey{}, fields)
			persistCtx = withLegacyMetadataPointFields(persistCtx, pointProjects)
			merged, err = s.persistLegacyMetadataImageWithProgress(persistCtx, tx, workspace, source, requested, progress)
			if err != nil {
				return err
			}
			defer merged.Release()
		}
		traceMark(ctx, "metadata")
		eventWork, err := attempt.reserveIssueCreateEvent(ctx, payload, created)
		if err != nil {
			return err
		}
		raw, err := marshalMetadataJSON(payload)
		if err != nil {
			eventWork()
			return err
		}
		// A retried attempt replaces the earlier attempt's event, whose
		// work ends with it.
		previousEvent := releaseEvent
		releaseEvent = eventWork
		event = domain.DomainEvent{ID: idgen.New("evt_"), Type: "issue.created", AggregateID: id, Payload: raw, CreatedAt: time.Now().UTC()}
		realtime = enrichMetadataRealtimePayload(raw, created, event.Type)
		previousEvent()
		traceMark(ctx, "event-prepare")
		var install func() error
		if recordsOnly {
			// Retain the precommit continuity check even without an install.
			tx.captureMetadataCommitStampFrom(workspace, baseStamp)
		} else {
			candidate, err := metadataLogicalInstalledCandidate(ctx, merged)
			if err != nil {
				return err
			}
			projects, _, _ := metadataLogicalField("projects")
			if prior := source.fields[projects].documentProjectIndex(); prior != nil {
				_, _ = buildDocumentProjectIndex(ctx, candidate, prior, nil, true)
			}
			traceMark(ctx, "publication-index")
			publication, err := s.prepareIssueCreatePublication(ctx, tx, workspace, source, candidate, baseStamp)
			if err != nil {
				candidate.Release()
				return err
			}
			defer publication.Close()
			traceMark(ctx, "publication-policy")
			install = publication.Install
			if session && !binding.serialized {
				// A stale candidate cannot replace a concurrent install.
				// Publication must never try to reload under the swap lock.
				base := publication.publication
				if !base.exact || base.reload {
					return errMutationCopyStale
				}
				base.expected, base.issueCreateInstall = source, true
				base.policy = &fencedViewerPolicy{data: publication.policy, cost: publication.cost}
				install = base.Install
			}
		}
		var check func() error
		if session {
			if err := binding.lock(ctx, point, actor, expires); err != nil {
				return err
			}
			if binding.target.project != "" {
				if err := binding.lockWorkflow(ctx, tx, workflowVersions); err != nil {
					return err
				}
			}
			check = func() error { return binding.checkLifetime(ctx, tx, expires, issueCreateIdentityLock(tx)) }
		}
		if _, err := insertDomainEvent(ctx, tx, domainEventRow{ID: event.ID, Type: event.Type, AggregateID: id, Payload: raw, CreatedAt: event.CreatedAt.Format(time.RFC3339Nano), WorkspaceID: data.Workspace.ID, WorkspaceKey: workspace}); err != nil {
			return err
		}
		traceMark(ctx, "event-prepare")
		committed := false
		if err := tx.commitChecked(func() error {
			committed = true
			defer telemetry.Begin(ctx, telemetry.MetadataPublicationInstall).End()
			metadataWritten = tx.metadataWritten
			if install != nil {
				if err := install(); err != nil {
					if session {
						return binding.commitFailure(ctx, true, err)
					}
					s.noteMissedInstall(ctx, workspace, err)
				}
			}
			return nil
		}, check); err != nil {
			if session && tx.commitStarted {
				return binding.commitFailure(ctx, committed, err)
			}
			return err
		}
		traceMark(ctx, "commit")
		return nil
	}
	refresh := s.refreshConflictedLogicalMetadata(ctx, workspace)
	if session {
		refresh = func(error) error {
			return PreWriteDatabaseError(s.refreshCoordinatedSource(ctx, workspace))
		}
	}
	err = mutationAttempts(ctx, fullMutationAttempts, func(ctx context.Context) error {
		return s.retryMetadataWriteWork(ctx, apply)
	}, refresh)
	if binding.credential.key.ID != "" && errors.Is(err, errMutationCopyStale) && !MayHaveCommitted(err) {
		binding.serialized = true
		err = s.retryMetadataWriteWork(ctx, apply)
	}
	if metadataWritten {
		s.dropMetadataCache(ctx, workspace)
	}
	if errors.Is(err, ErrNoMutation) {
		return nil
	}
	if err != nil {
		if sqliteBusy(err) && !MayHaveCommitted(err) {
			return errors.Join(ErrDatabaseWriteBusy, err)
		}
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("workspace not found")
		}
		return err
	}
	s.publishMutation(ctx, workspace, event, realtime)
	return nil
}

// The early state selection contains only the destination workflow.
// Match teamSettings and createIssueInWorkspace without reordering it.
func (read *issueCreateInputs) defaultCreateState(team string) string {
	settings := read.data.TeamSettings[team]
	states := read.data.States
	if len(states) == 0 {
		return settings.DefaultStateID
	}
	first := &states[0]
	var marked *domain.WorkflowState
	for i := range states {
		state := &states[i]
		if settings.TeamID != "" && state.ID == settings.DefaultStateID {
			return state.ID
		}
		if domain.CompareWorkflowStates(*state, *first) < 0 {
			first = state
		}
		// Without a settings row, teamSettings uses the last marked default in workflow order.
		if settings.TeamID == "" && state.Default && (marked == nil || domain.CompareWorkflowStates(*state, *marked) > 0) {
			marked = state
		}
	}
	if marked != nil {
		return marked.ID
	}
	return first.ID
}

func (read *issueCreateInputs) createReferences(extra map[RecordKey]bool) map[RecordKey]bool {
	refs := maps.Clone(extra)
	add := func(team, state string, labels []string) {
		if team == "" {
			team = read.effective.TeamID
		}
		if state == "" {
			state = read.defaultCreateState(team)
		}
		if state != "" {
			refs[RecordKey{"states", state}] = false
		}
		for _, id := range labels {
			refs[RecordKey{"labels", id}] = false
		}
	}
	add(read.effective.TeamID, optionalString(read.effective.StateID), read.effective.LabelIDs)
	for _, child := range read.children {
		add(child.TeamID, "", child.LabelIDs)
	}
	return refs
}

func lockCreateReferences(ctx context.Context, tx *sqlTx, workspace string, keys []RecordKey, held map[RecordKey]bool) error {
	slices.SortFunc(keys, compareRecordKeys)
	table, _ := metadataRowLockOrder(tx.dialect)
	for batch := range slices.Chunk(keys, recordFenceBatch) {
		where, args := recordFencePredicate(workspace, batch, false)
		rows, err := tx.QueryContext(ctx, "SELECT field,record_key FROM "+table+" WHERE "+where+" ORDER BY "+rowLockOrder(tx.dialect, "field,record_key")+" FOR SHARE NOWAIT", args...)
		if err != nil {
			return workflowLockError(tx, err)
		}
		for rows.Next() {
			var key RecordKey
			if err := rows.Scan(&key.Kind, &key.ID); err != nil {
				rows.Close()
				return err
			}
			held[key] = true
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return workflowLockError(tx, err)
		}
	}
	return nil
}

// A fallback state or automation can select a different row. Plan it on
// the next attempt, without taking another metadata lock after numbering.
func checkCreateReferences(ctx context.Context, tx *sqlTx, workspace string, refs, extra map[RecordKey]bool, previous map[string]domain.Issue, changed []domain.Issue, inlineReferences *bool) error {
	replan := false
	var stale []metadataRecordKey
	for _, issue := range changed {
		if _, existed := previous[issue.ID]; existed {
			continue
		}
		for key := range issueRefKeys(issue) {
			if key.Kind != "states" && key.Kind != "labels" || key.ID == "" {
				continue
			}
			if held, planned := refs[key]; !planned {
				extra[key] = false
				replan = true
			} else if !held {
				inline, err := metadataFieldStoredInline(ctx, tx, tx.dialect, workspace, key.Kind)
				if err != nil {
					return err
				}
				if !inline {
					stale = append(stale, metadataRecordKey{key.Kind, key.ID})
				} else if !*inlineReferences {
					*inlineReferences, replan = true, true
				}
			}
		}
	}
	if len(stale) != 0 {
		return &metadataConflictError{keys: stale}
	}
	if replan {
		return ErrConcurrentWrite
	}
	return nil
}

func lockIssueCreateSequence(ctx context.Context, tx *sqlTx, workspace, lock string) (int, error) {
	const query = `SELECT last_number FROM issue_number_sequences WHERE workspace_key=?`
	var last int
	if lock != "" {
		err := tx.QueryRowContext(ctx, query+lock, workspace).Scan(&last)
		if !errors.Is(err, sql.ErrNoRows) {
			return last, err
		}
	}
	// SQLite takes its database write lock before reading a creation snapshot.
	if err := writeIssueNumber(ctx, tx, workspace, 0); err != nil {
		return 0, err
	}
	err := tx.QueryRowContext(ctx, query+lock, workspace).Scan(&last)
	return last, err
}

func (s *SQLiteStore) issueCreateFamilyIDs(ctx context.Context, tx *sqlTx, workspace, column, parent, lock string, owner *ResourceRead) ([]string, error) {
	length := "OCTET_LENGTH(id)"
	if s.dialect == "sqlite" {
		length = "LENGTH(CAST(id AS BLOB))"
	}
	var count, size int64
	query := `SELECT id,` + length + ` AS size FROM issue_records WHERE workspace_key=? AND ` + column + `=? ORDER BY id LIMIT 1001`
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*),COALESCE(SUM(size),0) FROM (`+query+`) AS selected`, workspace, parent).Scan(&count, &size); err != nil {
		return nil, err
	}
	if count < 0 || count > 1001 || size < 0 || uint64(size) > (uint64(metadataWorkBytes())-4096)/8 {
		return nil, ErrMetadataWorkBudget
	}
	if err := owner.reserve(ctx, uint64(size)*8+uint64(count)*512+4096); err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT id FROM issue_records WHERE workspace_key=? AND `+column+`=? ORDER BY id LIMIT 1001`+lock, workspace, parent)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := make([]string, 0, int(count))
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// A child create shares the parent and siblings with edits. Reserve those
// rows and the optional creation key together, then confirm the set after
// taking the sequence. A concurrent insertion needs a new ordered pass.
func lockCreationFamily(ctx context.Context, tx *sqlTx, workspace string, parent *string) (func() error, error) {
	key := IssueCreationKey(ctx)
	var terms []string
	args := []any{workspace}
	if parent != nil && *parent != "" {
		terms = append(terms, "id=? OR parent_id=?")
		args = append(args, *parent, *parent)
	}
	if key != "" {
		terms = append(terms, "id=?")
		args = append(args, key)
	}
	if len(terms) == 0 {
		return nil, nil
	}
	query := "SELECT id FROM issue_records WHERE workspace_key=? AND (" + strings.Join(terms, " OR ") + ") ORDER BY id LIMIT 1002"
	read := func() ([]string, error) {
		rows, err := tx.QueryContext(ctx, query, args...)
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
		if err := rows.Err(); err != nil {
			return nil, err
		}
		if len(ids) > 1001 {
			return nil, fmt.Errorf("issue family exceeds synchronous limit")
		}
		slices.Sort(ids)
		return ids, nil
	}
	ids, err := read()
	if err != nil || tx.dialect == "sqlite" {
		return nil, err
	}
	if err := lockIssueIDs(ctx, tx, workspace, ids); err != nil {
		return nil, err
	}
	return func() error {
		current, err := read()
		if err != nil {
			return err
		}
		if !slices.Equal(ids, current) {
			return ErrConcurrentWrite
		}
		return nil
	}, nil
}
