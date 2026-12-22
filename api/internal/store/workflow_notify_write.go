package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"unicode/utf8"

	"flow/api/internal/domain"
)

// TryScheduledNotify accepts only the scheduler's due-only callback. The
// callback sees the selected definition, its last attempt and a proven
// active recipient. It can be replayed on a pre-commit conflict. A false
// return guarantees it was never called, so the normal executor can run.
func (s *SQLiteStore) TryScheduledNotify(ctx context.Context, workspace string, item WorkflowScheduleItem, mutate func(*domain.Bootstrap) error) (handled bool, err error) {
	field, _ := metadataAggregatePrefixField(item.WorkflowID)
	_, actor := actorFromContext(ctx)
	_, audit := AuditRequestFrom(ctx)
	if actor || audit || field != "workflowDefinitions" || item.Trigger != "schedule" ||
		!resourceFreeWorkflow(item.ResourceType, item.ResourceID) || workspace == "" || mutate == nil ||
		!metadataOutputOwnerPresent(ctx) || ctx.Value(metadataTimestampInputsKey{}) != nil ||
		!s.SmallRecordWritesEnabled() || !s.RecordJournalReady() || !s.db.boundedCatalog.Load() {
		return false, nil
	}
	s.mu.RLock()
	selected, account := s.lastWorkspaceKey, s.viewer
	s.mu.RUnlock()
	if selected != workspace || account.ID == "" {
		return false, nil
	}
	ctx, trace := startMutationTrace(ctx)
	defer func() { trace.report(workspace, "workflow_run.executed", err) }()
	traceStart(ctx, "workflow")
	ctx, _, callback := collectMutationAudit(ctx, workspace, func(data *domain.Bootstrap) (string, error) {
		return item.WorkflowID, mutate(data)
	})
	var commitErr error
	called := false
	err = s.smallRecordAttempts(ctx, workspace, false, metadataReadOptions(s.dialect), func(ctx context.Context, a *smallRecordAttempt) error {
		if a.source.Stamp().workspaceID != a.base.workspaceID {
			return ErrResourceAccessChanged
		}
		if !called {
			if err := a.checkNotifySelection(ctx, account); err != nil {
				return err
			}
		}
		in, err := a.readScheduledNotifyInputs(ctx, item)
		if err != nil {
			return err
		}
		r, err := in.readRecipient(ctx, a)
		if err != nil {
			return err
		}
		collision, err := workflowRunRecordIDExists(ctx, a.tx, workspace, item.WorkflowID)
		if err != nil {
			return err
		}
		if collision {
			return ErrBoundedMetadataCoverage
		}
		if err := a.tx.Rollback(); err != nil {
			return err
		}
		output := &ResourceRead{store: a.store}
		data, err := in.notifyCallbackInput(ctx, output, r)
		if err != nil {
			return err
		}
		called = true
		if _, err := callback(&data); err != nil {
			return err
		}
		traceMark(ctx, "callback")
		if err := in.checkNotifyOutput(data, r); err != nil {
			return err
		}
		for _, value := range []any{data.WorkflowRuns, data.Notifications} {
			cost, err := metadataAggregateNativeCost(ctx, reflect.ValueOf(value), 0)
			if err != nil {
				return err
			}
			if err := output.reserve(ctx, cost); err != nil {
				return err
			}
		}
		next := data.WorkflowDefinitions[0]
		run := data.WorkflowRuns[len(data.WorkflowRuns)-1]
		idx := slices.IndexFunc(in.definitions, func(row workflowHistoryRow) bool { return row.id == item.WorkflowID })
		if idx < 0 {
			return ErrBoundedMetadataCoverage
		}
		candidate, err := in.notifyCandidate(ctx, a, idx, next, run)
		if err != nil {
			return err
		}
		tx, err := s.db.BeginTx(ctx, s.recordTxOptions())
		if err != nil {
			candidate.Release()
			return err
		}
		a.tx = tx
		a.fenceRecipients = true
		resolve := func(prior bool) (metadataAggregateNode, error) {
			if prior {
				return metadataAggregateNativeNode{value: reflect.ValueOf(in.definition)}, nil
			}
			return metadataAggregateNativeNode{value: reflect.ValueOf(next)}, nil
		}
		persist := func() error {
			if err := r.stage(ctx, a, data.Notifications); err != nil {
				return err
			}
			if err := in.persistScheduledNotify(ctx, a, idx, next, run); err != nil {
				return err
			}
			a.recordFenced = true
			return nil
		}
		err = a.commitResolvedEvent(ctx, candidate, "workflow_run.executed", item.WorkflowID, map[string]string{"trigger": "schedule"}, resolve, persist, func() error {
			return in.checkNotifyCommit(ctx, a, idx, run.ID)
		})
		if err != nil && tx.commitStarted {
			// Even a driver busy error has an unknown outcome after COMMIT.
			// Keep it out of the generic pre-commit retry classifier.
			commitErr = err
			return errors.New("scheduled workflow commit outcome unknown")
		}
		return err
	})
	if commitErr != nil {
		return true, commitErr
	}
	if !called && (errors.Is(err, ErrBoundedMetadataCoverage) || errors.Is(err, ErrMetadataFieldInline) ||
		errors.Is(err, ErrRecordJournalCoverage) || errors.Is(err, ErrMetadataPageBudget)) {
		return false, nil
	}
	return true, err
}

func (in *workflowNotifyInputs) notifyCallbackInput(ctx context.Context, work *ResourceRead, r *workflowNotifyRecipient) (domain.Bootstrap, error) {
	transferred := false
	defer func() {
		if !transferred {
			work.Close()
		}
	}()
	data := domain.Bootstrap{Viewer: r.viewer, Users: []domain.User{{ID: r.id}}, WorkflowDefinitions: []domain.WorkflowDefinition{in.definition}}
	data.Workspace.ID = r.workspaceID
	if in.hasPrior {
		data.WorkflowRuns = []domain.WorkflowRun{{WorkflowID: r.definition, Attempt: in.lastAttempt}}
	}
	// As in workflowRunAttempt.admitCallback, allow one action's output
	// plus fixed overhead. No native callback result borrows the snapshot.
	if err := work.reserve(ctx, 16<<10+64<<10); err != nil {
		return domain.Bootstrap{}, err
	}
	for _, value := range []any{data.Viewer, data.Users, data.WorkflowDefinitions, data.WorkflowRuns} {
		cost, err := metadataAggregateNativeCost(ctx, reflect.ValueOf(value), 0)
		if err != nil {
			return domain.Bootstrap{}, err
		}
		if err := work.reserve(ctx, cost); err != nil {
			return domain.Bootstrap{}, err
		}
	}
	data = cloneBootstrap(data)
	data.FormerMembers = func() map[string]bool { return nil }
	// The callback can retain aliases even if a later attempt reports
	// that this definition is no longer due. Only the caller may
	// release a transferred output.
	if !registerMetadataOutputClose(ctx, work.Close) {
		return domain.Bootstrap{}, ErrBoundedMetadataCoverage
	}
	transferred = true
	return data, nil
}

func (in *workflowNotifyInputs) checkNotifyOutput(data domain.Bootstrap, r *workflowNotifyRecipient) error {
	attempt, n := 1, 1
	if in.hasPrior {
		attempt, n = in.lastAttempt+1, 2
		if len(data.WorkflowRuns) != 2 || !reflect.DeepEqual(data.WorkflowRuns[0], domain.WorkflowRun{WorkflowID: r.definition, Attempt: in.lastAttempt}) {
			return ErrBoundedMetadataCoverage
		}
	}
	if len(data.WorkflowDefinitions) != 1 || len(data.WorkflowRuns) != n || len(data.Notifications) != 1 {
		return ErrBoundedMetadataCoverage
	}
	d := in.definition
	next := data.WorkflowDefinitions[0]
	run := data.WorkflowRuns[n-1]
	notice := data.Notifications[0]
	if run.ID == "" || !utf8.ValidString(run.ID) || !validMetadataKey(RecordKey{"workflowRuns", run.ID}) ||
		run.CompletedAt == nil || d.NextRunAt == nil || run.StartedAt.Before(*d.NextRunAt) ||
		notice.CreatedAt.Before(run.StartedAt) || notice.CreatedAt.After(*run.CompletedAt) ||
		next.NextRunAt == nil || (!next.NextRunAt.After(*run.CompletedAt) && !next.NextRunAt.Equal(*d.NextRunAt)) {
		return ErrBoundedMetadataCoverage
	}
	want := domain.WorkflowRun{ID: run.ID, WorkflowID: d.ID, Trigger: "schedule", Status: "succeeded", Attempt: attempt,
		Output: map[string]string{}, StartedAt: run.StartedAt, ScheduledAt: run.StartedAt, CompletedAt: run.CompletedAt}
	d.LastRunAt, d.UpdatedAt, d.NextRunAt = run.CompletedAt, *run.CompletedAt, next.NextRunAt
	d.ConsecutiveErr, d.LastRunStatus = 0, "succeeded"
	if !reflect.DeepEqual(want, run) || !reflect.DeepEqual(d, next) {
		return ErrBoundedMetadataCoverage
	}
	data.FormerMembers, data.WorkflowDefinitions, data.WorkflowRuns, data.Notifications = nil, nil, nil, nil
	unmodified := domain.Bootstrap{Viewer: r.viewer, Users: []domain.User{{ID: r.id}}}
	unmodified.Workspace.ID = r.workspaceID
	if !reflect.DeepEqual(data, unmodified) {
		return ErrBoundedMetadataCoverage
	}
	if slices.ContainsFunc(in.history.rows, func(row workflowHistoryRow) bool { return row.id == run.ID }) {
		return ErrConcurrentWrite
	}
	return nil
}

// Never use current SQL ordinals against an older source. An identity
// candidate in that case is marked behind by the fenced publication.
func (in *workflowNotifyInputs) notifyCandidate(ctx context.Context, a *smallRecordAttempt, idx int, next domain.WorkflowDefinition, run domain.WorkflowRun) (*metadataLogicalSource, error) {
	var def, runs metadataAggregateNode
	if a.source.Stamp() == a.base && !a.source.behind.Load() {
		var release func()
		var err error
		def, release, err = issueBatchSlicePatchNode(ctx, a.store, a.source, "workflowDefinitions", nil, map[int]domain.WorkflowDefinition{idx: next}, nil)
		if err != nil {
			return nil, err
		}
		defer release()
		var drop map[int]bool
		if len(in.history.rows) == workflowHistoryLimit {
			drop = map[int]bool{0: true}
		}
		runs, release, err = issueBatchSlicePatchNode(ctx, a.store, a.source, "workflowRuns", drop, nil, []domain.WorkflowRun{run})
		if err != nil {
			return nil, err
		}
		defer release()
	}
	return a.source.Transform(ctx, func(field string, node metadataLogicalNode) (metadataAggregateNode, bool, error) {
		switch field {
		case "workflowDefinitions":
			return def, def != nil, nil
		case "workflowRuns":
			return runs, runs != nil, nil
		}
		return nil, false, nil
	})
}

func (in *workflowNotifyInputs) appendOrder() int64 {
	rows := in.history.rows
	if len(rows) == 0 {
		return 0
	}
	return rows[len(rows)-1].order + 1
}

// Match the legacy account write byte for byte before accepting a job.
// Once accepted it cannot select this workspace again, even across a
// retry after the user selected a different workspace.
func (a *smallRecordAttempt) checkNotifySelection(ctx context.Context, viewer domain.User) error {
	work, err := metadataAggregatePayloadEncodingWork(ctx, reflect.ValueOf(viewer), 0)
	if err != nil {
		return err
	}
	if err := a.owner.reserve(ctx, uint64(work)); err != nil {
		return err
	}
	want, err := json.Marshal(viewer)
	if err != nil {
		return err
	}
	if err := a.owner.reserve(ctx, 2*uint64(len(want))+4096); err != nil {
		return err
	}
	var key string
	var raw []byte
	err = a.tx.QueryRowContext(ctx, "SELECT last_workspace_key,viewer FROM account_state WHERE id=1 AND last_workspace_key=? AND "+a.owner.byteLength("viewer")+"=?", a.workspace, len(want)).Scan(&key, &raw)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (key != a.workspace || !bytes.Equal(raw, want)) {
		return ErrBoundedMetadataCoverage
	}
	return err
}

func (in *workflowNotifyInputs) persistScheduledNotify(ctx context.Context, a *smallRecordAttempt, idx int, next domain.WorkflowDefinition, run domain.WorkflowRun) error {
	// A postimage cannot reveal a change we just overwrote or evicted.
	// Lock these canonical rows first, then their versions, in field order.
	def := in.definitions[idx]
	keys := []RecordKey{{"workflowDefinitions", def.id}}
	rows := in.history.rows
	if len(rows) == workflowHistoryLimit {
		keys = append(keys, RecordKey{"workflowRuns", rows[0].id})
	}
	for _, key := range keys {
		// An UPDATE to a collation-equivalent field between snapshots
		// can leave the old byte-keyed version in place. Check the actual
		// locked tuple before overwriting a definition or deleting a run.
		var workspace, field, id string
		err := a.tx.QueryRowContext(ctx, `SELECT workspace_key,field,record_key FROM workspace_metadata_records
			WHERE workspace_key=? AND field=? AND record_key=?`+a.lock, a.workspace, key.Kind, key.ID).Scan(&workspace, &field, &id)
		if errors.Is(err, sql.ErrNoRows) || err == nil && (workspace != a.workspace || field != key.Kind || id != key.ID) {
			return ErrConcurrentWrite
		}
		if err != nil {
			return err
		}
	}
	versions, err := a.tx.lockRecordVersions(a.workspace, keys, true)
	if err != nil {
		return err
	}
	if versions[keys[0]] != (lockedRecordVersion{version: def.version}) ||
		len(keys) == 2 && versions[keys[1]] != (lockedRecordVersion{version: rows[0].version}) {
		return ErrConcurrentWrite
	}
	body, err := encodeOwnedMetadataValue(ctx, a.owner, next)
	if err != nil {
		return err
	}
	if err := writeOwnedMetadataRecordRow(ctx, a.store, a.tx, a.workspace, metadataRecordKey{"workflowDefinitions", def.id},
		metadataRecord{data: body, order: int(def.order)}, nil); err != nil {
		return err
	}
	if len(keys) == 2 {
		if err := deleteMetadataRecordRow(ctx, a.tx, a.workspace, metadataRecordKey{"workflowRuns", rows[0].id}); err != nil {
			return err
		}
	}
	body, err = encodeOwnedMetadataValue(ctx, a.owner, run)
	if err != nil {
		return err
	}
	// Unlike an upsert, a collision cannot replace another execution.
	if _, err := a.tx.ExecContext(ctx, `INSERT INTO workspace_metadata_records(workspace_key,field,record_key,collection_order,data) VALUES(?,?,?,?,?)`,
		a.workspace, "workflowRuns", run.ID, in.appendOrder(), body); err != nil {
		switch DatabaseErrorCode(err) {
		case "postgres_23505", "mysql_1062", "sqlite_1555", "sqlite_2067":
			return ErrConcurrentWrite
		}
		return err
	}
	return nil
}

// Called by commitChecked after journal maintenance and before SQL COMMIT.
// Both checkpoint rows are already held by this transaction. Verify their
// ownership, then read the ordered postimages at READ COMMITTED. Taking
// either checkpoint before the canonical rows would invert legacy writers.
func (in *workflowNotifyInputs) checkNotifyCommit(ctx context.Context, a *smallRecordAttempt, idx int, runID string) error {
	if err := checkRecordJournalCoverage(ctx, a.tx, a.workspace); err != nil {
		return err
	}
	var locked int
	if err := a.tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM metadata_catalog_collections WHERE workspace_key=?
		AND field IN ('workflowDefinitions','workflowRuns') AND phase=2 AND revision=?`, a.workspace, a.tx.journalToken).Scan(&locked); err != nil {
		return err
	}
	if locked != 2 || a.tx.journalToken == "" {
		return ErrRecordJournalCoverage
	}
	var current workflowNotifyInputs
	if err := a.readNotifyDefinitions(ctx, in.definition.ID, &current); err != nil {
		return err
	}
	if len(current.definitions) != len(in.definitions) ||
		!a.tx.lockedRecordAdvanced(in.definitions[idx].version, current.definitions[idx].version) {
		return ErrConcurrentWrite
	}
	expected := slices.Clone(in.definitions)
	expected[idx].version = current.definitions[idx].version
	if !slices.Equal(current.definitions, expected) {
		return ErrConcurrentWrite
	}
	rows, err := readWorkflowHistoryRows(ctx, a.tx, a.owner, a.workspace)
	if errors.Is(err, ErrBoundedMetadataCoverage) {
		// Two appends from the same tail can share the last order, or
		// transiently leave 501 rows in the losing transaction.
		return ErrConcurrentWrite
	}
	if err != nil {
		return err
	}
	prior := in.history.rows
	if len(prior) == workflowHistoryLimit {
		prior = prior[1:]
	}
	if len(rows) != len(prior)+1 || !slices.Equal(rows[:len(prior)], prior) {
		return ErrConcurrentWrite
	}
	if last := rows[len(prior)]; last.id != runID || last.order != in.appendOrder() {
		return ErrConcurrentWrite
	}
	return nil
}
