package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/telemetry"
)

const webhookFailureWriteRetention = 50

type webhookFailureWriteWork struct {
	store    *SQLiteStore
	ctx      context.Context
	releases []func()
}

func (w *webhookFailureWriteWork) close() {
	for _, release := range w.releases {
		release()
	}
	w.releases = nil
}

func (w *webhookFailureWriteWork) reserve(cost uint64) error {
	if cost > uint64(metadataWorkBytes()) {
		return ErrMetadataWorkBudget
	}
	_, release, err := w.store.tryAdmitAdditionalMetadataWork(w.ctx, int(cost))
	if err == nil {
		w.releases = append(w.releases, release)
	}
	return err
}

func webhookFailureWriteField(source *metadataLogicalSource, name string) metadataLogicalNode {
	index, _, _ := metadataLogicalField(name)
	return source.fields[index]
}

func webhookFailureWriteMatches(ctx context.Context, record metadataLogicalNode, field, id string) (bool, error) {
	child, err := metadataAggregateChild(ctx, metadataAggregateStoredNode{record}, field)
	if err != nil {
		return false, err
	}
	return metadataAggregateStringEqual(ctx, child, id)
}

// webhookFailureWriteCollection preserves the original array order while
// dropping only the oldest matching occurrences. Bodies remain typed frames.
type webhookFailureWriteCollection struct {
	base      metadataLogicalNode
	webhookID string
	drop      int
	failure   domain.WebhookFailureEvent
}

func (n webhookFailureWriteCollection) nodeType() reflect.Type           { return n.base.typ }
func (n webhookFailureWriteCollection) logicalBase() metadataLogicalNode { return n.base }
func (n webhookFailureWriteCollection) nodeValue(ctx context.Context, limit int) (reflect.Value, error) {
	return metadataAggregateMaterializeChildren(ctx, n, limit)
}
func (n webhookFailureWriteCollection) nodeChildren(ctx context.Context, visit func(reflect.Value, metadataAggregateNode) error) error {
	matched, ordinal := 0, 0
	err := n.base.Children(ctx, func(_ reflect.Value, record metadataLogicalNode) error {
		match, err := webhookFailureWriteMatches(ctx, record, "WebhookID", n.webhookID)
		if err != nil {
			return err
		}
		if match {
			matched++
			if matched <= n.drop {
				return nil
			}
		}
		err = visit(reflect.ValueOf(ordinal), metadataAggregateStoredNode{record})
		ordinal++
		return err
	})
	if err != nil {
		return err
	}
	return visit(reflect.ValueOf(ordinal), metadataAggregateNativeNode{reflect.ValueOf(n.failure)})
}

type webhookFailureWriteRecord struct {
	before, after metadataLogicalNode
	position      int
	retained      bool
}

type webhookFailureWritePlan struct {
	found    bool
	drop     int
	changes  []metadataRecordChange
	orders   map[metadataRecordKey]int
	previous map[string]int
}

func (w *webhookFailureWriteWork) encoded(node metadataLogicalNode) ([]byte, error) {
	if node.cost > (uint64(metadataWorkBytes())-4096)/16 {
		return nil, ErrMetadataWorkBudget
	}
	if err := w.reserve(node.cost*16 + 4096); err != nil {
		return nil, err
	}
	value, err := node.Value(w.ctx, int(node.cost))
	if err != nil {
		return nil, err
	}
	return json.Marshal(value.Interface())
}

func (w *webhookFailureWriteWork) plan(tx *sqlTx, workspace string, source *metadataLogicalSource, failure domain.WebhookFailureEvent) (*webhookFailureWritePlan, error) {
	plan := &webhookFailureWritePlan{}
	found := false
	err := webhookFailureWriteField(source, "webhooks").Children(w.ctx, func(_ reflect.Value, record metadataLogicalNode) error {
		match, err := webhookFailureWriteMatches(w.ctx, record, "ID", failure.WebhookID)
		found = found || match
		return err
	})
	if err != nil || !found {
		return plan, err
	}
	plan.found = true
	failures := webhookFailureWriteField(source, "webhookFailureEvents")
	count := 0
	err = failures.Children(w.ctx, func(_ reflect.Value, record metadataLogicalNode) error {
		match, err := webhookFailureWriteMatches(w.ctx, record, "WebhookID", failure.WebhookID)
		if match {
			count++
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	plan.drop = max(0, count-(webhookFailureWriteRetention-1))
	records := map[string]*webhookFailureWriteRecord{}
	matched, position := 0, 0
	err = failures.Children(w.ctx, func(_ reflect.Value, record metadataLogicalNode) error {
		match, err := webhookFailureWriteMatches(w.ctx, record, "WebhookID", failure.WebhookID)
		if err != nil {
			return err
		}
		if match {
			matched++
		}
		retained := !match || matched > plan.drop
		idNode, err := metadataAggregateChild(w.ctx, metadataAggregateStoredNode{record}, "ID")
		if err != nil {
			return err
		}
		node, ok := idNode.(metadataAggregateStoredNode)
		if !ok || node.value.typ.Kind() != reflect.String {
			return ErrMetadataRecordQuery
		}
		if node.value.cost > (uint64(metadataWorkBytes())-2048)/8 {
			return ErrMetadataWorkBudget
		}
		if err := w.reserve(node.value.cost*8 + 4096); err != nil {
			return err
		}
		value, err := node.value.Value(w.ctx, int(node.value.cost))
		if err != nil {
			return err
		}
		id := value.String()
		item := records[id]
		if item == nil {
			item = &webhookFailureWriteRecord{}
			records[id] = item
		}
		item.before = record
		if retained {
			item.after, item.position, item.retained = record, position, true
			position++
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	keys := make([]string, 0, len(records)+1)
	for key := range records {
		keys = append(keys, key)
	}
	if _, exists := records[failure.ID]; !exists {
		keys = append(keys, failure.ID)
	}
	plan.previous = map[string]int{}
	for start := 0; start < len(keys); start += MetadataRecordBatchMaxKeys {
		batch := keys[start:min(start+MetadataRecordBatchMaxKeys, len(keys))]
		clause, args := bindList("record_key", batch)
		rows, err := tx.QueryContext(w.ctx, `SELECT record_key,collection_order FROM workspace_metadata_records WHERE workspace_key=? AND field='webhookFailureEvents' AND `+clause, append([]any{workspace}, args...)...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var key string
			var order int
			if err := rows.Scan(&key, &order); err != nil {
				rows.Close()
				return nil, err
			}
			if slices.Contains(batch, key) {
				plan.previous[key] = order
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	wanted := []domain.Issue{{ID: failure.ID, Number: position}}
	for key, item := range records {
		if key == failure.ID {
			continue
		}
		if !item.retained {
			plan.changes = append(plan.changes, metadataRecordChange{field: "webhookFailureEvents", key: key, drop: true})
			continue
		}
		wanted = append(wanted, domain.Issue{ID: key, Number: item.position})
		if item.before.source == item.after.source && item.before.offset == item.after.offset {
			continue
		}
		// Duplicates retain every native occurrence, while the canonical row
		// belongs to the last surviving occurrence for this ID.
		before, err := w.encoded(item.before)
		if err != nil {
			return nil, err
		}
		after, err := w.encoded(item.after)
		if err != nil {
			return nil, err
		}
		plan.changes = append(plan.changes, metadataRecordChange{field: "webhookFailureEvents", key: key, base: before, raw: after})
	}
	raw, err := json.Marshal(failure)
	if err != nil {
		return nil, err
	}
	if err := w.reserve(uint64(len(raw))*16 + 4096); err != nil {
		return nil, err
	}
	change := metadataRecordChange{field: "webhookFailureEvents", key: failure.ID, insert: true, raw: raw}
	if old := records[failure.ID]; old != nil {
		change.insert = false
		change.base, err = w.encoded(old.before)
		if err != nil {
			return nil, err
		}
	}
	plan.changes = append(plan.changes, change)
	slices.SortFunc(wanted, func(a, b domain.Issue) int { return a.Number - b.Number })
	plan.orders = map[metadataRecordKey]int{}
	for key, order := range issueCollectionOrder(wanted, plan.previous) {
		plan.orders[metadataRecordKey{field: "webhookFailureEvents", key: key}] = order
	}
	return plan, nil
}

// Prepare every coordinated attempt before either lock. Both writers check
// the installed source again under the locks before making any decision.
func (s *SQLiteStore) webhookWriteAttempts(ctx context.Context, workspace string, apply func(context.Context) error) error {
	refresh := s.refreshConflictedLogicalMetadata(ctx, workspace)
	if s.coordinator == nil {
		return mutationAttempts(ctx, fullMutationAttempts, apply, refresh)
	}
	return mutationAttempts(ctx, fullMutationAttempts, func(ctx context.Context) error {
		if err := s.refreshCoordinatedSource(ctx, workspace); err != nil {
			return PreWriteDatabaseError(err)
		}
		return s.coordinator.WithWorkspaceLock(ctx, workspace, func() error { return apply(ctx) })
	}, func(conflict error) error {
		// The next preflight can also recover a missing publication.
		if errors.Is(conflict, errMutationCopyStale) {
			return nil
		}
		return refresh(conflict)
	})
}

// tryWebhookFailure appends one failure and applies its webhook's retention
// to the stored rows. Writers of one webhook take turns on its row; other
// changes in the workspace neither delay nor refuse the record. It leaves a
// missing webhook and inline or incomplete legacy collections to the caller.
func (s *SQLiteStore) tryWebhookFailure(ctx context.Context, workspace string, failure domain.WebhookFailureEvent, httpStatus int) (handled bool, err error) {
	id := failure.WebhookID
	if !s.metadataResidency.requireCoverage || !s.RecordJournalReady() || s.writeMu.shared != nil || workspace == "" ||
		// The prefix selects this entity for the event before any embedded one.
		!strings.HasPrefix(id, "webhook_") || !validMetadataKey(RecordKey{"webhooks", id}) || !validMetadataKey(RecordKey{"webhookFailureEvents", failure.ID}) {
		return false, nil
	}
	const eventType = "webhook.delivery_failed"
	ctx = telemetry.WithWork(ctx, telemetry.WorkWrite)
	defer telemetry.BeginMutation(ctx, eventType).End()
	ctx = trackMetadataWorkDemand(ctx)
	attemptedWrite := false
	err = s.smallRecordAttempts(ctx, workspace, false, metadataReadOptions(s.dialect), func(ctx context.Context, a *smallRecordAttempt) error {
		h, err := a.webhookHealthSnapshot(ctx, id)
		if err != nil {
			return err
		}
		if h.target < 0 {
			return errWebhookHealthLayout
		}
		inline, err := metadataFieldStoredInline(ctx, a.tx, s.dialect, workspace, "webhookFailureEvents")
		if err != nil {
			return err
		}
		if inline {
			return errWebhookHealthLayout
		}
		if err := a.tx.Rollback(); err != nil {
			return err
		}
		if err := a.owner.reserve(ctx, 64<<10); err != nil {
			return err
		}
		raw, err := marshalMetadataRecord(failure)
		if err != nil {
			return err
		}
		// An installed image that precedes this commit holds the same rows as
		// the transaction reads below. Any other image is never certified.
		stored := 0
		if err := webhookFailureWriteField(a.source, "webhookFailureEvents").Children(ctx, func(_ reflect.Value, record metadataLogicalNode) error {
			match, err := webhookFailureWriteMatches(ctx, record, "WebhookID", id)
			if match {
				stored++
			}
			return err
		}); err != nil {
			return err
		}
		candidate, err := a.source.Transform(ctx, func(name string, node metadataLogicalNode) (metadataAggregateNode, bool, error) {
			if name == "webhookFailureEvents" {
				return webhookFailureWriteCollection{base: node, webhookID: id, drop: max(0, stored-(webhookFailureWriteRetention-1)), failure: failure}, true, nil
			}
			return metadataAggregateStoredNode{node}, false, nil
		})
		if err != nil {
			return err
		}
		tx, err := s.db.BeginTx(ctx, s.recordTxOptions())
		if err != nil {
			candidate.Release()
			return err
		}
		a.tx = tx
		defer tx.Rollback()
		a.summaryInstall = true
		a.fenceRecipients = true
		hook := metadataAggregateNativeNode{reflect.ValueOf(h.hooks[h.target])}
		return a.commitResolvedEvent(ctx, candidate, eventType, id, map[string]any{"executionId": failure.ExecutionID, "httpStatus": httpStatus},
			func(bool) (metadataAggregateNode, error) { return hook, nil },
			func() error {
				if s.dialect == "sqlite" {
					if err := a.tx.beginRecordJournal(ctx); err != nil {
						return err
					}
				}
				if err := h.lockJournalMode(ctx, a); err != nil {
					return err
				}
				drops, order, err := h.lockRetention(ctx, a)
				if err != nil {
					return err
				}
				a.recordFenced = true
				attemptedWrite = true
				a.tx.metadataWritten = true
				changes := append(drops, metadataRecordChange{field: "webhookFailureEvents", key: failure.ID, insert: true, raw: raw})
				writeCtx := context.WithValue(ctx, metadataAppendOrdersKey{}, map[metadataRecordKey]int{{field: "webhookFailureEvents", key: failure.ID}: order})
				return scaleWriteChanges(writeCtx, a.tx, workspace, newIssueReferences(domain.Bootstrap{}), changes)
			}, nil)
	})
	if errors.Is(err, errWebhookHealthLayout) || !attemptedWrite && (errors.Is(err, ErrRecordJournalCoverage) || errors.Is(err, ErrBoundedMetadataCoverage) || errors.Is(err, sql.ErrNoRows)) {
		return false, nil
	}
	return true, err
}

func (h *webhookHealthSnapshot) lockJournalMode(ctx context.Context, a *smallRecordAttempt) error {
	var generation string
	if err := a.tx.QueryRowContext(ctx, `SELECT generation FROM record_journal_mode WHERE id=1 AND enabled=1 AND capturing=1`+a.shareLock).Scan(&generation); err != nil {
		return err
	}
	if generation != h.generation {
		return ErrRecordJournalCoverage
	}
	return nil
}

// lockRetention orders the writers of one webhook's failures and checks that
// the webhook is still the one read for the event. It returns the webhook's
// oldest failures to delete and the position to append at.
//
// All its failures are locked with the webhook, not only the ones to delete: a
// writer that waited finds the next oldest one among them and need not retry.
func (h *webhookHealthSnapshot) lockRetention(ctx context.Context, a *smallRecordAttempt) (drops []metadataRecordChange, order int, err error) {
	hook := RecordKey{"webhooks", h.hooks[h.target].ID}
	err = a.tx.measureWriteLock(ctx, func() error {
		reserve := func(cost uint64) error { return a.owner.reserve(ctx, cost) }
		keys, _, err := a.store.webhookFailures(ctx, a.tx, a.workspace, hook.ID, reserve)
		if err != nil {
			return err
		}
		if slices.ContainsFunc(keys, func(key RecordKey) bool { return !validMetadataKey(key) }) {
			return errWebhookHealthLayout
		}
		rows, err := lockRecordRows(ctx, a.tx, a.workspace, append(keys, hook), true)
		if err != nil {
			return err
		}
		// The first failure also declares the collection. Take the root
		// without waiting while holding the canonical webhook, before either
		// version is updated. Retry if a root writer is already active.
		backed, err := metadataFieldRecordBacked(ctx, a.tx, a.workspace, "webhookFailureEvents", reflect.TypeFor[[]domain.WebhookFailureEvent]())
		if err != nil {
			return err
		}
		if !backed {
			lock := a.lock
			if lock != "" {
				lock += " NOWAIT"
			}
			if err := ensureOAuthMetadataShape(ctx, a.tx, a.workspace, "webhookFailureEvents", "array", lock); err != nil {
				return workflowLockError(a.tx, err)
			}
		}
		versions, err := a.tx.lockRecordVersions(a.workspace, []RecordKey{hook}, true)
		if err != nil {
			return err
		}
		index := slices.IndexFunc(h.rows, func(row webhookHealthRow) bool { return row.id == hook.ID })
		if v, ok := versions[hook]; !ok || !rows[hook] || index < 0 || v.deleted || v.version != h.rows[index].version {
			return ErrConcurrentWrite
		}
		if keys, order, err = a.store.webhookFailures(ctx, a.tx, a.workspace, hook.ID, reserve); err != nil {
			return err
		}
		for _, key := range keys[:max(0, len(keys)-(webhookFailureWriteRetention-1))] {
			if !rows[key] {
				return ErrConcurrentWrite
			}
			drops = append(drops, metadataRecordChange{field: key.Kind, key: key.ID, drop: true})
		}
		return checkRecordJournalCoverage(ctx, a.tx, a.workspace)
	})
	return drops, order, err
}

// deleteLateWebhookFailures deletes the failures of a webhook that were
// recorded after its deletion read the workspace. A failure is recorded
// without the workspace lock, so the deletion locks the webhook as that writer
// does: a record either commits before and is found here, or waits and finds no
// webhook. The caller deletes the webhook and the failures it knows. Its
// transaction must read committed rows (recordTxOptions).
func (s *SQLiteStore) deleteLateWebhookFailures(ctx context.Context, tx *sqlTx, workspace, event string, before, after *domain.Bootstrap) error {
	if event != "webhook.deleted" {
		return nil
	}
	for _, webhook := range before.Webhooks {
		hook := RecordKey{"webhooks", webhook.ID}
		if !validMetadataKey(hook) || slices.ContainsFunc(after.Webhooks, func(item domain.Webhook) bool { return item.ID == hook.ID }) ||
			slices.ContainsFunc(after.WebhookFailureEvents, func(item domain.WebhookFailureEvent) bool { return item.WebhookID == hook.ID }) {
			continue
		}
		keep := func(uint64) error { return nil }
		keys, _, err := s.webhookFailures(ctx, tx, workspace, hook.ID, keep)
		if err != nil {
			return err
		}
		rows, err := lockRecordRows(ctx, tx, workspace, append(slices.Clone(keys), hook), true)
		if err != nil {
			return err
		}
		keys = slices.DeleteFunc(keys, func(key RecordKey) bool { return !rows[key] })
		stored, _, err := s.webhookFailures(ctx, tx, workspace, hook.ID, keep)
		if err != nil {
			return err
		}
		for _, key := range stored {
			// Another writer that locks this row locks the smaller one held
			// here first, so it cannot wait for the webhook while holding it.
			if !rows[key] && !slices.ContainsFunc(keys, func(held RecordKey) bool { return held.ID < key.ID }) {
				return ErrConcurrentWrite
			}
			if slices.ContainsFunc(before.WebhookFailureEvents, func(item domain.WebhookFailureEvent) bool { return item.ID == key.ID }) {
				continue
			}
			if err := deleteMetadataRecordRow(ctx, tx, workspace, metadataRecordKey{key.Kind, key.ID}); err != nil {
				return err
			}
		}
	}
	return nil
}

// webhookFailures reads the webhook's stored failures in collection order and
// the position after every failure of the workspace.
func (s *SQLiteStore) webhookFailures(ctx context.Context, tx *sqlTx, workspace, webhookID string, reserve func(uint64) error) ([]RecordKey, int, error) {
	rows, err := tx.QueryContext(ctx, `SELECT record_key,collection_order,COALESCE(`+s.jsonText("data", "webhookId")+`,'') FROM workspace_metadata_records
		WHERE workspace_key=? AND field='webhookFailureEvents' ORDER BY collection_order,record_key`, workspace)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var own []RecordKey
	next := 0
	for rows.Next() {
		var key, owner string
		var order int
		if err := rows.Scan(&key, &order, &owner); err != nil {
			return nil, 0, err
		}
		next = order + 1
		if owner != webhookID {
			continue
		}
		if err := reserve(uint64(len(key)) + 128); err != nil {
			return nil, 0, err
		}
		own = append(own, RecordKey{"webhookFailureEvents", key})
	}
	return own, next, rows.Err()
}

// RecordWebhookDeliveryFailure is the bounded audit-stream failure writer.
// The server retains its literal MutateWorkspace callback off mode. Membership
// selection, retention, append and event insertion share one root-locked tx.
func (s *SQLiteStore) RecordWebhookDeliveryFailure(ctx context.Context, workspace string, failure domain.WebhookFailureEvent, httpStatus int) error {
	if !s.BoundedMetadataEnabled() {
		return ErrBoundedMetadataCoverage
	}
	if workspace == "" {
		s.mu.RLock()
		workspace = s.lastWorkspaceKey
		s.mu.RUnlock()
	}
	if handled, err := s.tryWebhookFailure(ctx, workspace, failure, httpStatus); handled || err != nil {
		return err
	}
	ctx = context.WithValue(metadataLogicalUnpinnedContext(ctx), metadataWorkLeaseKey{}, nil)
	ctx, release, err := s.tryAdmitAdditionalMetadataWork(ctx, 2<<20)
	if err != nil {
		return err
	}
	defer release()
	_, releaseInput, err := s.reserveMetadataAggregatePayload(ctx, failure)
	if err != nil {
		return err
	}
	defer releaseInput()
	var committed domain.DomainEvent
	var realtime json.RawMessage
	var releaseEvent func()
	defer func() {
		if releaseEvent != nil {
			releaseEvent()
		}
	}()
	apply := func(ctx context.Context) error {
		if releaseEvent != nil {
			releaseEvent()
			releaseEvent = nil
		}
		committed, realtime = domain.DomainEvent{}, nil
		s.writeMu.Lock()
		defer s.writeMu.Unlock()
		if s.coordinator != nil {
			if err := s.checkResidentMutationCopy(ctx, workspace); err != nil {
				return err
			}
		}
		read, found, err := s.BeginInstalledMetadataRead(ctx, workspace)
		if err != nil {
			return err
		}
		if !found {
			return ErrBoundedMetadataCoverage
		}
		defer read.Close()
		source := read.source
		owned := &webhookFailureWriteWork{store: s, ctx: ctx}
		defer owned.close()
		tx, err := s.db.BeginTx(ctx, s.recordTxOptions())
		if err != nil {
			return err
		}
		defer tx.Rollback()
		lock := ""
		if tx.dialect != "sqlite" {
			lock = " FOR UPDATE"
		}
		var root []byte
		if err := tx.QueryRowContext(ctx, `SELECT CASE WHEN LENGTH(data)<=? THEN data ELSE NULL END FROM workspace_states WHERE workspace_key=?`+lock, MetadataRecordPageMaxBytes, workspace).Scan(&root); err != nil {
			return err
		}
		if root == nil {
			return ErrMetadataPageBudget
		}
		_, shapes, err := residentMetadataRoot(root)
		if err != nil {
			return err
		}
		if s.metadataResidency.requireCoverage {
			if err := checkRecordJournalCoverage(ctx, tx, workspace); err != nil {
				return err
			}
		}
		baseStamp, err := readMetadataStamp(ctx, tx, workspace)
		if err != nil {
			return err
		}
		if deliveryWorkspaceChanged(ctx, baseStamp.workspaceID) {
			return ErrResourceAccessChanged
		}
		exactSource := source.Stamp() == baseStamp
		if !exactSource || source.behind.Load() {
			return errMutationCopyStale
		}
		identityCtx := WithMetadataRecords(ctx, MetadataRecordScope{})
		storageBefore, err := s.decodeWorkspaceMetadata(identityCtx, workspace, root, tx)
		if err != nil {
			return err
		}
		if storageBefore.Workspace.ID != baseStamp.workspaceID {
			return ErrResourceAccessChanged
		}
		refreshed, err := source.Transform(ctx, func(name string, node metadataLogicalNode) (metadataAggregateNode, bool, error) {
			base := metadataAggregateNode(metadataAggregateStoredNode{node})
			refresh := metadataAggregateRefreshField(source, name, base)
			_, changed := refresh.(metadataAggregateRefreshCollection)
			return refresh, changed, nil
		})
		if err != nil {
			return err
		}
		defer refreshed.Release()
		retention, err := owned.plan(tx, workspace, refreshed, failure)
		if err != nil {
			return err
		}
		inline := false
		if retention.found && shapes["webhookFailureEvents"] != "array" {
			nonempty := false
			if err := webhookFailureWriteField(source, "webhookFailureEvents").Children(ctx, func(_ reflect.Value, _ metadataLogicalNode) error {
				nonempty = true
				return nil
			}); err != nil {
				return err
			}
			inline = nonempty
		}
		candidate, err := refreshed.Transform(ctx, func(name string, node metadataLogicalNode) (metadataAggregateNode, bool, error) {
			if name == "webhookFailureEvents" && retention.found {
				return webhookFailureWriteCollection{base: node, webhookID: failure.WebhookID, drop: retention.drop, failure: failure}, true, nil
			}
			return metadataAggregateStoredNode{node}, false, nil
		})
		if err != nil {
			return err
		}
		defer func() {
			if candidate != nil {
				candidate.Release()
			}
		}()
		payload := map[string]any{"executionId": failure.ExecutionID, "httpStatus": httpStatus}
		payloadRaw, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		hooks, err := s.logicalWebhookNeeded(ctx, source, workspace)
		if err != nil {
			return err
		}
		eventPublication, err := s.prepareMetadataAggregatePublication(ctx, metadataAggregateImage{Source: source}, metadataAggregateImage{Source: candidate}, eventAggregateRef("webhook.delivery_failed", failure.WebhookID), hooks && s.webhookConfigured(), payloadRaw, "webhook.delivery_failed")
		if err != nil {
			return err
		}
		releaseEvent = eventPublication.Close
		committed = domain.DomainEvent{ID: idgen.New("evt_"), Type: "webhook.delivery_failed", AggregateID: failure.WebhookID, Payload: payloadRaw, PreviousValues: eventPublication.PreviousValues, CreatedAt: time.Now().UTC()}
		realtime = eventPublication.RealtimePayload
		complete := storageBefore
		if err := s.persistWorkspaceTx(identityCtx, tx, workspace, &storageBefore, &complete, nil, &committed, nil); err != nil {
			return err
		}
		if inline {
			postimage, err := s.persistMetadataLogicalInlinePostimage(ctx, tx, workspace, "webhookFailureEvents", candidate,
				webhookFailureWriteField(source, "webhookFailureEvents"), webhookFailureWriteField(candidate, "webhookFailureEvents"))
			if err != nil {
				return err
			}
			candidate.Release()
			candidate = postimage
		} else if retention.found {
			if err := ensureOAuthMetadataShape(ctx, tx, workspace, "webhookFailureEvents", "array", lock); err != nil {
				return err
			}
			writeCtx := context.WithValue(ctx, metadataAppendOrdersKey{}, retention.orders)
			if err := scaleWriteChanges(writeCtx, tx, workspace, newIssueReferences(domain.Bootstrap{}), retention.changes); err != nil {
				return err
			}
			for key, order := range retention.orders {
				if old, exists := retention.previous[key.key]; exists && old != order {
					if _, err := tx.ExecContext(ctx, `UPDATE workspace_metadata_records SET collection_order=? WHERE workspace_key=? AND field=? AND record_key=?`, order, workspace, key.field, key.key); err != nil {
						return err
					}
					tx.metadataWritten = true
				}
			}
		}
		if !inline {
			merged, err := metadataLogicalMergedPostimage(ctx, candidate, retention.changes)
			if err != nil {
				return err
			}
			candidate.Release()
			candidate = merged
		}
		if err := s.persistMetadataLogicalRefresh(ctx, tx, workspace, source, refreshed, MetadataRecordScope{}, candidate); err != nil {
			return err
		}
		publication, err := s.prepareMetadataLogicalPublication(ctx, tx, workspace, candidate, baseStamp, exactSource, true)
		if err != nil {
			return err
		}
		candidate = nil
		defer publication.Close()
		if err := tx.Commit(); err != nil {
			return err
		}
		return publication.Install()
	}
	err = s.webhookWriteAttempts(ctx, workspace, apply)
	if errors.Is(err, ErrNoMutation) {
		return nil
	}
	if err != nil {
		return err
	}
	s.dropMetadataCache(ctx, workspace)
	releaseInput()
	release()
	s.publishMutation(context.WithValue(ctx, metadataWorkLeaseKey{}, nil), workspace, committed, realtime)
	return nil
}
