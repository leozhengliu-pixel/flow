package store

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"flow/api/internal/domain"
	"flow/api/internal/telemetry"
)

var errWebhookHealthLayout = errors.New("webhook health requires scoped mutation")

type webhookHealthRow struct {
	id                   string
	version, order, size int64
}

type webhookHealthSnapshot struct {
	generation  string
	root        int64
	rows        []webhookHealthRow
	hooks       []domain.Webhook
	target      int
	canonical   bool
	replacement metadataHydrationBudget
}

// Check logical identities as well as the physical keys. A legacy row under
// a different key can name the same webhook. Only handle a single bounded
// batch, with a page-sized total of bodies and no SQLite key aliases.
func (a *smallRecordAttempt) webhookRows(ctx context.Context) ([]webhookHealthRow, error) {
	key := "CASE WHEN " + a.owner.byteLength("h.record_key") + "<=191 THEN h.record_key END"
	if a.tx.dialect == "sqlite" {
		key = "CASE WHEN typeof(h.record_key)='text' THEN " + key + " END"
	}
	body := "," + a.owner.byteLength("h.data")
	where := "h.workspace_key=? AND h.field='webhooks'"
	if a.tx.dialect == "mysql" {
		where += " AND CAST(h.field AS BINARY)=CAST('webhooks' AS BINARY)"
	}
	query := "SELECT " + key + ",h.collection_order,COALESCE(v.version,-1)" + body + ` FROM workspace_metadata_records h LEFT JOIN record_versions v
       ON v.workspace_key=h.workspace_key AND v.field=h.field AND v.record_key=h.record_key AND v.deleted=0
       WHERE ` + where + " ORDER BY h.record_key LIMIT ?"
	args := []any{a.workspace, MetadataRecordBatchMaxKeys + 1}
	rows, err := a.tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []webhookHealthRow
	remaining := int64(MetadataRecordPageMaxBytes)
	for rows.Next() {
		if len(result) >= MetadataRecordBatchMaxKeys {
			return nil, errWebhookHealthLayout
		}
		var row webhookHealthRow
		var id sql.NullString
		if err := rows.Scan(&id, &row.order, &row.version, &row.size); err != nil {
			return nil, err
		}
		row.id = id.String
		if row.size <= 0 || row.size > remaining || row.id == "" || !utf8.ValidString(row.id) || !validMetadataKey(RecordKey{"webhooks", row.id}) || row.version <= 0 {
			return nil, errWebhookHealthLayout
		}
		remaining -= row.size
		result = append(result, row)
	}
	return result, rows.Err()
}

// Headers and bodies come from the same repeatable snapshot. Rebuild
// just this field, without scanning a possibly much larger obsolete copy.
func (h *webhookHealthSnapshot) readHooks(ctx context.Context, a *smallRecordAttempt, id string) error {
	h.target = -1
	recovery := metadataLogicalRecovery{store: a.store, workspace: a.workspace}
	where, body, _, _, _ := recovery.canonicalColumns()
	args := append(recovery.canonicalArgs("webhooks"), MetadataRecordBatchMaxKeys+1)
	rows, err := a.tx.QueryContext(ctx, "SELECT record_key,"+body+" FROM workspace_metadata_records WHERE "+where+" ORDER BY record_key LIMIT ?", args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	type item struct {
		order int64
		hook  domain.Webhook
	}
	var items []item
	budget := newMetadataHydrationBudget()
	for rows.Next() {
		var key string
		var raw []byte
		if err := rows.Scan(&key, &raw); err != nil {
			return err
		}
		i := len(items)
		prior := budget
		if i >= len(h.rows) || key != h.rows[i].id || int64(len(raw)) != h.rows[i].size || budget.consume(raw) != nil {
			return errWebhookHealthLayout
		}
		var hook domain.Webhook
		if unmarshalMetadataRecord(raw, &hook) != nil || hook.ID != key {
			return errWebhookHealthLayout
		}
		if key == id {
			// Remember the cost of the old row, even if other rows follow it.
			h.replacement = metadataHydrationBudget{bytes: prior.bytes - budget.bytes, work: prior.work - budget.work}
			encoded, release, err := a.store.encodeMetadataJSONRetained(ctx, reflect.ValueOf(hook), marshalMetadataRecord)
			if err != nil {
				return err
			}
			h.canonical = bytes.Equal(encoded, raw) && hook.TeamRestriction != ""
			release()
		}
		if hook.TeamRestriction == "" {
			hook.TeamRestriction = "all"
			if len(hook.TeamIDs) > 0 {
				hook.TeamRestriction = "selected"
			}
		}
		items = append(items, item{h.rows[i].order, hook})
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(items) != len(h.rows) {
		return errWebhookHealthLayout
	}
	h.replacement.bytes += budget.bytes
	h.replacement.work += budget.work
	slices.SortFunc(items, func(x, y item) int {
		if n := cmp.Compare(x.order, y.order); n != 0 {
			return n
		}
		return cmp.Compare(x.hook.ID, y.hook.ID)
	})
	for i, item := range items {
		if item.hook.ID == id {
			if h.target >= 0 {
				return errWebhookHealthLayout
			}
			h.target = i
		}
		h.hooks = append(h.hooks, item.hook)
	}
	return nil
}

func (a *smallRecordAttempt) webhookHealthSnapshot(ctx context.Context, id string) (webhookHealthSnapshot, error) {
	var h webhookHealthSnapshot
	if a.source.Stamp().workspaceID != a.base.workspaceID {
		return h, ErrResourceAccessChanged
	}
	if err := h.readRoot(ctx, a); err != nil {
		return h, err
	}
	if err := a.owner.reserve(ctx, 2<<20); err != nil {
		return h, err
	}
	var err error
	h.rows, err = a.webhookRows(ctx)
	if err != nil {
		return h, err
	}
	err = h.readHooks(ctx, a, id)
	return h, err
}

func (h *webhookHealthSnapshot) readRoot(ctx context.Context, a *smallRecordAttempt) error {
	work := &ResourceRead{store: a.store}
	defer work.Close()
	if err := work.reserve(ctx, 4*MetadataRecordPageMaxBytes); err != nil {
		return err
	}
	var raw []byte
	query := "SELECT m.generation,v.version,CASE WHEN " + a.owner.byteLength("w.data") + "<=? THEN w.data END" + `
        FROM workspace_states w JOIN record_versions v ON v.workspace_key=w.workspace_key
        AND v.field='@core' AND v.record_key='root' AND v.deleted=0
        CROSS JOIN record_journal_mode m WHERE w.workspace_key=? AND w.workspace_id=?
        AND m.id=1 AND m.enabled=1 AND m.capturing=1`
	err := a.tx.QueryRowContext(ctx, query, MetadataRecordPageMaxBytes, a.workspace, a.base.workspaceID).Scan(&h.generation, &h.root, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return errWebhookHealthLayout
	}
	if err != nil {
		return err
	}
	if raw == nil || h.generation == "" || h.root <= 0 {
		return errWebhookHealthLayout
	}
	if state := a.source.fenceState.Load(); state != nil && state.generation != h.generation {
		return errWebhookHealthLayout
	}
	cost, err := metadataAggregatePayloadJSONWork(ctx, raw)
	if err != nil {
		return err
	}
	if err := work.reserve(ctx, cost); err != nil {
		return err
	}
	var identity struct{ Workspace struct{ ID string } }
	_, shapes, err := residentMetadataRoot(raw)
	if err != nil || shapes["webhooks"] != "array" || json.Unmarshal(raw, &identity) != nil || identity.Workspace.ID != a.base.workspaceID {
		return errWebhookHealthLayout
	}
	state := coldPublishState{occurrences: map[string][]byte{}, manifest: map[string]string{}}
	if state.readRoot(raw) != nil || state.manifest["webhooks"] != "array" || !state.fenceableCollection("webhooks") {
		return errWebhookHealthLayout
	}
	return nil
}

// Hold the root shape and the target version in the same order as other
// record writers. The catalog checkpoint orders changes to other webhook
// keys, including insertions, until our commit. Compare the whole key vector
// after locking it instead of relying on the backfill revision token.
func (h *webhookHealthSnapshot) lock(ctx context.Context, a *smallRecordAttempt) error {
	return a.tx.measureWriteLock(ctx, func() error {
		if a.tx.dialect == "sqlite" {
			if err := a.tx.beginRecordJournal(ctx); err != nil {
				return err
			}
		}
		var generation string
		var root int64
		err := a.tx.QueryRowContext(ctx, `SELECT m.generation,v.version FROM record_journal_mode m CROSS JOIN record_versions v
         WHERE m.id=1 AND m.enabled=1 AND m.capturing=1 AND v.workspace_key=?
            AND v.field='@core' AND v.record_key='root' AND v.deleted=0`+a.shareLock, a.workspace).Scan(&generation, &root)
		if err != nil {
			return err
		}
		if h.generation != generation {
			return ErrRecordJournalCoverage
		}
		if root != h.root {
			return ErrConcurrentWrite
		}
		key := RecordKey{"webhooks", h.hooks[h.target].ID}
		locked, err := a.tx.lockRecordVersions(a.workspace, []RecordKey{key}, true)
		if err != nil {
			return err
		}
		if v, ok := locked[key]; !ok || v.deleted || v.version <= 0 {
			return ErrConcurrentWrite
		}
		physical := a.lock
		if physical != "" {
			physical += " NOWAIT"
		}
		var exists int
		err = a.tx.QueryRowContext(ctx, `SELECT 1 FROM workspace_metadata_records WHERE workspace_key=? AND field='webhooks' AND record_key=?`+physical, a.workspace, key.ID).Scan(&exists)
		if code := DatabaseErrorCode(err); code == "mysql_3572" || code == "postgres_55P03" || errors.Is(err, sql.ErrNoRows) {
			return ErrConcurrentWrite
		}
		if err != nil {
			return err
		}
		err = a.tx.QueryRowContext(ctx, `SELECT 1 FROM metadata_catalog_collections WHERE workspace_key=? AND field='webhooks' AND phase=2 AND revision<>''`+a.lock, a.workspace).Scan(&exists)
		if errors.Is(err, sql.ErrNoRows) {
			return errWebhookHealthLayout
		}
		if err != nil {
			return err
		}
		if err := checkRecordJournalCoverage(ctx, a.tx, a.workspace); err != nil {
			return err
		}
		now, err := a.webhookRows(ctx)
		if err != nil {
			return err
		}
		if !slices.Equal(h.rows, now) {
			return ErrConcurrentWrite
		}
		return nil
	})
}

// TryWebhookHealth applies only the two delivery health transitions. A nil
// timestamp clears the failing period. Eligibility is decided from current
// SQL, never from the webhook read before sending the request.
func (s *SQLiteStore) TryWebhookHealth(ctx context.Context, workspace, id string, since *time.Time) (handled bool, err error) {
	if !s.BoundedMetadataEnabled() || !s.metadataResidency.requireCoverage || !s.RecordJournalReady() || s.writeMu.shared != nil || workspace == "" || id == "" || !validMetadataKey(RecordKey{"webhooks", id}) {
		return false, nil
	}
	if mutationTraceFrom(ctx) == nil {
		var trace *mutationTrace
		ctx, trace = startMutationTrace(ctx)
		defer func() { trace.report(workspace, "webhook.updated", err) }()
	}
	traceStart(ctx, "webhook-health")
	ctx = telemetry.WithWork(ctx, telemetry.WorkWrite)
	defer telemetry.BeginMutation(ctx, "webhook.updated").End()
	ctx = trackMetadataWorkDemand(ctx)
	attemptedWrite := false
	err = s.smallRecordAttempts(ctx, workspace, false, metadataReadOptions(s.dialect), func(ctx context.Context, a *smallRecordAttempt) error {
		h, err := a.webhookHealthSnapshot(ctx, id)
		traceMark(ctx, "health-snapshot")
		if err != nil {
			return err
		}
		if h.target < 0 {
			return ErrNoMutation
		}
		before := h.hooks[h.target]
		if (before.FailingSince == nil) == (since == nil) {
			return ErrNoMutation
		}
		// The webhook prefix selects this top-level entity before any
		// embedded one. Keep legacy collision resolution on the scoped path.
		if !strings.HasPrefix(id, "webhook_") || !h.canonical || !before.Enabled || strings.TrimSpace(before.URL) == "" {
			return errWebhookHealthLayout
		}
		if err := a.tx.Rollback(); err != nil {
			return err
		}
		after := before
		after.FailingSince = since
		h.hooks[h.target] = after
		raw, release, err := s.encodeMetadataJSONRetained(ctx, reflect.ValueOf(after), marshalMetadataRecord)
		if err != nil {
			return err
		}
		defer release()
		// Keep the replacement readable by WebhookForDelivery. If only the
		// combined batch is too large, let the scoped path handle it.
		if err := h.replacement.consume(raw); err != nil {
			if err := s.validateResidentRecordBody(raw); err != nil {
				return err
			}
			return errWebhookHealthLayout
		}
		scope := MetadataRecordScope{Fields: []string{"webhooks"}}
		candidate, err := a.source.Fork(WithScopedSelectionWrite(ctx), domain.Bootstrap{}, domain.Bootstrap{Webhooks: h.hooks}, scope, a.source.Stamp())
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
		a.webhookHealth = true
		a.summaryInstall = true
		return a.commitResolvedEvent(ctx, candidate, "webhook.updated", id, map[string]any{"health": true}, func(prior bool) (metadataAggregateNode, error) {
			hook := after
			if prior {
				hook = before
			}
			return metadataAggregateNativeNode{reflect.ValueOf(hook)}, nil
		}, func() error {
			if err := h.lock(ctx, a); err != nil {
				return err
			}
			a.recordFenced = true
			attemptedWrite = true
			a.tx.metadataWritten = true
			result, err := a.tx.ExecContext(ctx, "UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field='webhooks' AND record_key=?", raw, workspace, id)
			if err != nil {
				return err
			}
			n, err := result.RowsAffected()
			if err == nil && n != 1 {
				return ErrConcurrentWrite
			}
			return err
		}, func() error {
			// A journal budget fallback can leave our own dirty rows.
			// The ordinary coverage check ignores this transaction's token.
			var complete int
			if err := a.tx.QueryRowContext(ctx, `SELECT CASE WHEN EXISTS(
			  SELECT 1 FROM metadata_catalog_collections WHERE workspace_key=? AND field='webhooks' AND phase=2 AND revision<>'')
			  AND NOT EXISTS(SELECT 1 FROM record_journal_dirty WHERE tx_id=? AND workspace_key=?) THEN 1 ELSE 0 END`, workspace, a.tx.journalToken, workspace).Scan(&complete); err != nil {
				return err
			}
			if complete != 1 {
				return errWebhookHealthLayout
			}
			return nil
		})
	})
	if errors.Is(err, errWebhookHealthLayout) || !attemptedWrite && (errors.Is(err, ErrRecordJournalCoverage) || errors.Is(err, ErrBoundedMetadataCoverage) || errors.Is(err, sql.ErrNoRows)) {
		traceMark(ctx, "health-fallback")
		return false, nil
	}
	return true, err
}
