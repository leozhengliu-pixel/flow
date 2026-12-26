package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"unicode/utf8"

	"flow/api/internal/domain"
)

// workflowNotifyInputs belongs to the attempt's owner. Keep the ordered
// definition versions for the eventual first-match check. The history fence
// alone cannot validate definitions, recipient membership or event inputs.
type workflowNotifyInputs struct {
	definition  domain.WorkflowDefinition
	definitions []workflowHistoryRow
	history     *workflowHistoryFence
	lastAttempt int
	hasPrior    bool
}

// Only the due-only scheduler can use this projection. It must still check
// NextRunAt at callback time. Manual runs, retries and issue actions read
// other fields. Use a single metadataReadOptions snapshot for this method
// and all other authorization and callback inputs.
func (a *smallRecordAttempt) readScheduledNotifyInputs(ctx context.Context, item WorkflowScheduleItem) (*workflowNotifyInputs, error) {
	id := item.WorkflowID
	if item.Trigger != "schedule" || !resourceFreeWorkflow(item.ResourceType, item.ResourceID) ||
		id == "" || !utf8.ValidString(id) || !validMetadataKey(RecordKey{"workflowDefinitions", id}) {
		return nil, ErrBoundedMetadataCoverage
	}
	history, err := a.beginWorkflowHistoryFence(ctx)
	if errors.Is(err, ErrRecordJournalCoverage) && a.store.db.boundedCatalog.Load() {
		history, err = a.emptyNotifyHistory(ctx)
	}
	if err != nil {
		return nil, err
	}
	if err := a.checkNotifyLayout(ctx); err != nil {
		return nil, err
	}
	if err := a.owner.reserve(ctx, 64<<10); err != nil {
		return nil, err
	}
	result := &workflowNotifyInputs{history: history}
	if err := a.readNotifyDefinitions(ctx, id, result); err != nil {
		return nil, err
	}
	d := &result.definition
	if !d.Enabled || d.Trigger != "schedule" || len(d.Actions) != 1 || d.Actions[0].Type != "notify" {
		return nil, ErrBoundedMetadataCoverage
	}
	if err := a.readNotifyAttempts(ctx, result); err != nil {
		return nil, err
	}
	return result, nil
}

// An empty split collection can lack its first checkpoint. The same layout
// check still applies. Commit must prove that openNewCatalogCollections
// installed and updated the checkpoint while flushing this transaction.
func (a *smallRecordAttempt) emptyNotifyHistory(ctx context.Context) (*workflowHistoryFence, error) {
	if err := checkRecordJournalCoverage(ctx, a.tx, a.workspace); err != nil {
		return nil, err
	}
	h := &workflowHistoryFence{workspace: a.workspace, workspaceID: a.base.workspaceID}
	err := a.tx.QueryRowContext(ctx, `SELECT m.generation,v.version FROM workspace_states w
		JOIN record_versions v ON v.workspace_key=w.workspace_key AND v.field='@core' AND v.record_key='root' AND v.deleted=0
		CROSS JOIN record_journal_mode m WHERE w.workspace_key=? AND w.workspace_id=?
		AND m.id=1 AND m.enabled=1 AND m.capturing=1
		AND NOT EXISTS (SELECT 1 FROM metadata_catalog_collections c WHERE c.workspace_key=w.workspace_key AND c.field='workflowRuns')
		AND NOT EXISTS (SELECT 1 FROM workspace_metadata_records h WHERE h.workspace_key=w.workspace_key AND h.field='workflowRuns')`,
		h.workspace, h.workspaceID).Scan(&h.generation, &h.root)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (h.generation == "" || h.root <= 0) {
		return nil, ErrRecordJournalCoverage
	}
	return h, err
}

// Check all root occurrences using recovery's case folding, including a
// legacy inline value hidden by another spelling of the same field.
func (a *smallRecordAttempt) checkNotifyLayout(ctx context.Context) error {
	work := &ResourceRead{store: a.store}
	defer work.Close()
	if err := work.reserve(ctx, 4*MetadataRecordPageMaxBytes+64<<10); err != nil {
		return err
	}
	var raw []byte
	var ready int
	var workspace string
	if err := a.tx.QueryRowContext(ctx, "SELECT CASE WHEN "+work.byteLength("data")+
		`<=? THEN data END, CASE WHEN EXISTS (SELECT 1 FROM metadata_catalog_collections c
		WHERE c.workspace_key=w.workspace_key AND c.field='workflowDefinitions' AND c.phase=2 AND c.revision<>'')
		THEN 1 ELSE 0 END,w.workspace_key FROM workspace_states w WHERE w.workspace_key=? AND w.workspace_id=?`,
		MetadataRecordPageMaxBytes, a.workspace, a.base.workspaceID).Scan(&raw, &ready, &workspace); err != nil {
		return err
	}
	if ready != 1 || workspace != a.workspace {
		return ErrRecordJournalCoverage
	}
	if raw == nil {
		return ErrMetadataPageBudget
	}
	cost, err := metadataAggregatePayloadJSONWork(ctx, raw)
	if err != nil {
		return err
	}
	if err := work.reserve(ctx, cost); err != nil {
		return err
	}
	state := coldPublishState{occurrences: map[string][]byte{}, manifest: map[string]string{}}
	if err := state.readRoot(raw); err != nil {
		return err
	}
	if !state.fenceableCollection("workflowDefinitions") || !state.fenceableCollection("workflowRuns") ||
		state.manifest["workflowDefinitions"] != "array" || state.manifest["workflowRuns"] != "array" {
		return ErrMetadataFieldInline
	}
	return nil
}

// Decode identifying fields with encoding/json's field matching. Reject
// duplicates, including "id" followed by "ID" or null, rather than allowing
// different SQL JSON implementations to resolve them differently.
type workflowNotifyID string

func (id *workflowNotifyID) UnmarshalJSON(raw []byte) error {
	var value string
	if *id != "" || json.Unmarshal(raw, &value) != nil || value == "" {
		return ErrBoundedMetadataCoverage
	}
	*id = workflowNotifyID(value)
	return nil
}

// The first logical ID need not be the row stored under that key in old
// imports. Check the complete small definition set, never a truncated page.
// An empty ID requests only the ordered keys and versions for commit.
func (a *smallRecordAttempt) readNotifyDefinitions(ctx context.Context, id string, result *workflowNotifyInputs) error {
	work := &ResourceRead{store: a.store}
	defer work.Close()
	body := "NULL"
	budget := uint64(64 << 10)
	args := []any{a.workspace, MetadataRecordBatchMaxKeys + 1}
	if id != "" {
		body = "CASE WHEN " + work.byteLength("d.data") + "<=? THEN d.data END"
		budget += 4 * MetadataRecordPageMaxBytes
		args = append([]any{MetadataRecordPageMaxBytes}, args...)
	}
	if err := work.reserve(ctx, budget); err != nil {
		return err
	}
	key := "CASE WHEN " + work.byteLength("d.record_key") + "<=191 THEN d.record_key END"
	if a.tx.dialect == "sqlite" {
		key = "CASE WHEN typeof(d.record_key)='text' THEN " + key + " END"
	}
	if a.tx.dialect == "mysql" {
		// Keep the indexed predicate. A differently spelled field would
		// shift all subsequent ordinals relative to canonical recovery.
		key = "CASE WHEN CAST(d.field AS BINARY)=CAST('workflowDefinitions' AS BINARY) AND CAST(d.workspace_key AS BINARY)=CAST(? AS BINARY) THEN " + key + " END"
		args = append([]any{a.workspace}, args...)
	}
	rows, err := a.tx.QueryContext(ctx, "SELECT "+key+",d.collection_order,COALESCE(v.version,-1),"+body+`
		FROM workspace_metadata_records d
		LEFT JOIN record_versions v ON v.workspace_key=d.workspace_key AND v.field=d.field AND v.record_key=d.record_key AND v.deleted=0
		WHERE d.workspace_key=? AND d.field='workflowDefinitions' ORDER BY d.collection_order LIMIT ?`,
		args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		n := len(result.definitions)
		if n == MetadataRecordBatchMaxKeys {
			return ErrMetadataPageBudget
		}
		var row workflowHistoryRow
		var key sql.NullString
		var raw []byte
		if err := rows.Scan(&key, &row.order, &row.version, &raw); err != nil {
			return err
		}
		row.id = key.String
		if row.version <= 0 || row.id == "" || !utf8.ValidString(row.id) || !validMetadataKey(RecordKey{"workflowDefinitions", row.id}) {
			return ErrRecordJournalCoverage
		}
		if n > 0 && row.order <= result.definitions[n-1].order {
			return ErrBoundedMetadataCoverage
		}
		result.definitions = append(result.definitions, row)
		if id == "" {
			continue
		}
		if raw == nil {
			return ErrMetadataPageBudget
		}
		var identity struct {
			ID workflowNotifyID `json:"id"`
		}
		if err := unmarshalMetadataRecord(raw, &identity); err != nil {
			return err
		}
		if string(identity.ID) != row.id {
			return ErrBoundedMetadataCoverage
		}
		if row.id != id {
			continue
		}
		cost, err := resourceWindowTypedJSONWork(ctx, raw, reflect.TypeFor[domain.WorkflowDefinition]())
		if err != nil {
			return err
		}
		if err := a.owner.reserve(ctx, cost); err != nil {
			return err
		}
		if err := unmarshalMetadataRecord(raw, &result.definition); err != nil {
			return err
		}
	}
	return rows.Err()
}

func (a *smallRecordAttempt) readNotifyAttempts(ctx context.Context, result *workflowNotifyInputs) error {
	expected := result.history.rows
	if len(expected) == 0 {
		return ctx.Err()
	}
	work := &ResourceRead{store: a.store}
	defer work.Close()
	if err := work.reserve(ctx, 8*metadataRecordChunkBytes+64<<10); err != nil {
		return err
	}
	// The history fence already checked physical keys, versions and strict
	// order in this snapshot. Reuse that order to validate each typed ID.
	rows, err := a.tx.QueryContext(ctx, "SELECT collection_order,CASE WHEN "+work.byteLength("data")+
		`<=? THEN data END FROM workspace_metadata_records
		WHERE workspace_key=? AND field='workflowRuns' ORDER BY collection_order LIMIT 501`, metadataRecordChunkBytes, a.workspace)
	if err != nil {
		return err
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		var order int64
		var raw []byte
		if err := rows.Scan(&order, &raw); err != nil {
			return err
		}
		if raw == nil {
			return ErrMetadataPageBudget
		}
		var prior struct {
			ID         workflowNotifyID `json:"id"`
			WorkflowID workflowNotifyID `json:"workflowId"`
			Attempt    int              `json:"attempt"`
		}
		if err := unmarshalMetadataRecord(raw, &prior); err != nil {
			return err
		}
		if count >= len(expected) || expected[count].order != order || expected[count].id != string(prior.ID) || prior.WorkflowID == "" {
			return ErrBoundedMetadataCoverage
		}
		if string(prior.WorkflowID) == result.definition.ID {
			result.lastAttempt, result.hasPrior = prior.Attempt, true
		}
		count++
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if count != len(expected) {
		return ErrRecordJournalCoverage
	}
	return ctx.Err()
}
