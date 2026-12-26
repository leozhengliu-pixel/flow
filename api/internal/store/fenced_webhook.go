package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"unicode/utf8"

	"flow/api/internal/domain"
)

const lightRecipientsMaxRows = 64
const receiverRowBytes = 64 << 10

// A partial installation can be missing a peer's receiver changes. Keep
// the warm predicate for an exact source, otherwise recover only the fields
// it examines. This projection stays private to the current attempt.
func (a *smallRecordAttempt) fencedWebhookNeeded(ctx context.Context) (bool, error) {
	return a.receiverDecision(ctx, false)
}

// The callback can outlive its input revision. After journal flush, verify
// the decision against the transaction that will persist the event. A peer
// that changed other records must not cause the business callback to rerun.
// Chat integrations have their own storage and cannot use the metadata stamp.
func (a *smallRecordAttempt) checkRecipients(ctx context.Context, prepared bool) error {
	capture := a.tx.captureMetadataCommitStamp(a.workspace)
	if stamp := capture.sqliteAttachmentStamp; stamp != nil {
		// Attachment preparation checked chat on this very writer after
		// reopening it. The append changes no recipients. A peer revision
		// before reopening still requires a fresh metadata decision.
		if stamp.workspaceID == a.base.workspaceID && stamp.revision == a.base.revision+capture.ownAdvance {
			return nil
		}
		return a.checkRecipientsAt(ctx, prepared, *stamp)
	}
	stamp, err := readMetadataStamp(ctx, a.tx, a.workspace)
	if err != nil {
		return err
	}
	return a.checkRecipientsAt(ctx, prepared, stamp)
}

// The stamp must come from this transaction after the journal flush.
func (a *smallRecordAttempt) checkRecipientsAt(ctx context.Context, prepared bool, stamp copyStamp) error {
	var err error
	if stamp.workspaceID != a.base.workspaceID {
		return ErrResourceAccessChanged
	}
	capture := a.tx.captureMetadataCommitStamp(a.workspace)
	var current bool
	if stamp.revision != a.base.revision+capture.ownAdvance {
		var needed, proved bool
		// A row held by another writer costs one attempt, not all of them:
		// the next attempt decides from an unlocked read, checked below.
		if a.receiversHeld == nil || !*a.receiversHeld {
			if needed, proved, err = a.lightRecipientsCheck(ctx); err != nil {
				return err
			}
		}
		if !proved {
			current, err = a.receiverDecision(ctx, true)
		} else {
			a.metadataRecipients = needed
			current = needed
			if !current {
				current, err = a.chatRecipients(ctx)
			}
		}
		if err != nil {
			return err
		}
		after, err := readMetadataStamp(ctx, a.tx, a.workspace)
		if err != nil {
			return err
		}
		if after != stamp {
			return ErrConcurrentWrite
		}
	} else if a.metadataRecipients {
		current = true
	} else {
		current, err = a.chatRecipients(ctx)
		if err != nil {
			return err
		}
	}
	if current != prepared {
		return ErrConcurrentWrite
	}
	return nil
}

// lightRecipientsCheck verifies the active webhook, loop and integration
// predicate with a small non-blocking locked read of workspace_states and the
// three receiver collections in workspace_metadata_records. Any inline data,
// orphan row, oversized payload, row-count overflow, or unexpected JSON falls
// back to readReceiverSource (proved=false).
func (a *smallRecordAttempt) lightRecipientsCheck(ctx context.Context) (needed, proved bool, err error) {
	s := a.store
	// These rows precede the locks already held by the writer. Never wait
	// for either lock. SQLite has already serialized this writer.
	lock := ""
	if a.tx.dialect != "sqlite" {
		lock = " FOR SHARE NOWAIT"
	}
	size := metadataByteLength(a.tx.dialect, "w.data")
	validJSON := "1=1"
	switch a.tx.dialect {
	case "mysql":
		validJSON = "JSON_VALID(CONVERT(w.data USING utf8mb4))"
	case "sqlite":
		validJSON = "json_valid(CAST(w.data AS TEXT))"
	}
	jsonField := func(path string) string {
		if a.tx.dialect == "sqlite" {
			return "json_extract(CAST(w.data AS TEXT),'$." + path + "')"
		}
		return s.jsonText("w.data", path)
	}
	rootFieldExpr := func(path string) string {
		return "CASE WHEN " + size + "<=? AND " + validJSON + " THEN " + jsonField(path) + " END"
	}
	wsWhere := "w.workspace_key=?"
	wsArgs := []any{
		MetadataRecordPageMaxBytes,
		MetadataRecordPageMaxBytes,
		MetadataRecordPageMaxBytes,
		MetadataRecordPageMaxBytes,
		MetadataRecordPageMaxBytes,
		MetadataRecordPageMaxBytes,
		a.workspace,
	}
	if a.tx.dialect == "mysql" {
		wsWhere += " AND CAST(w.workspace_key AS BINARY)=CAST(? AS BINARY)"
		wsArgs = append(wsArgs, a.workspace)
	}
	wsQuery := "SELECT w.workspace_key,w.workspace_id,CASE WHEN " + size + "<=? AND " +
		journalNoInlineArraySQL(a.tx.dialect, "w.data", "integrationConnections") + " AND " +
		journalNoInlineArraySQL(a.tx.dialect, "w.data", "loops") + " AND " +
		journalNoInlineArraySQL(a.tx.dialect, "w.data", "webhooks") + " THEN 1 ELSE 0 END," +
		rootFieldExpr(metadataCollectionsKey+".integrationConnections") + "," + rootFieldExpr(metadataCollectionsKey+".loops") + "," + rootFieldExpr(metadataCollectionsKey+".webhooks") + "," +
		rootFieldExpr("workspace.id") + "," + rootFieldExpr("workspace.urlKey") +
		" FROM workspace_states w WHERE " + wsWhere + lock
	var actualKey, workspaceID string
	var inlineClean int
	var connShape, loopShape, hookShape, rootWorkspaceID, rootURLKey sql.NullString
	err = a.tx.QueryRowContext(ctx, wsQuery, wsArgs...).Scan(&actualKey, &workspaceID, &inlineClean, &connShape, &loopShape, &hookShape, &rootWorkspaceID, &rootURLKey)
	if a.receiverRowHeld(err) {
		return false, false, ErrConcurrentWrite
	}
	if errors.Is(err, sql.ErrNoRows) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	if actualKey != a.workspace || workspaceID != a.base.workspaceID {
		return false, false, ErrResourceAccessChanged
	}
	if inlineClean != 1 || rootWorkspaceID.String != workspaceID || rootURLKey.String != a.workspace {
		return false, false, nil
	}
	shapes := map[string]string{
		"integrationConnections": connShape.String,
		"loops":                  loopShape.String,
		"webhooks":               hookShape.String,
	}
	for _, shape := range shapes {
		if shape != "" && shape != "array" {
			return false, false, nil
		}
	}
	dataCol := "data"
	if a.tx.dialect == "sqlite" {
		dataCol = "CAST(data AS BLOB)"
	}
	rowSize := metadataByteLength(a.tx.dialect, "data")
	recQuery := "SELECT workspace_key,field,CASE WHEN " + rowSize + "<=? THEN " + dataCol + " END" +
		" FROM workspace_metadata_records WHERE workspace_key=? AND field IN ('integrationConnections','loops','webhooks')" +
		" ORDER BY " + rowLockOrder(a.tx.dialect, "field,record_key") + " LIMIT ?" + lock
	rows, err := a.tx.QueryContext(ctx, recQuery, receiverRowBytes, a.workspace, lightRecipientsMaxRows+1)
	if a.receiverRowHeld(err) {
		return false, false, ErrConcurrentWrite
	}
	if err != nil {
		return false, false, err
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		count++
		if count > lightRecipientsMaxRows {
			return false, false, nil
		}
		var rowWS, field string
		var raw []byte
		if err := rows.Scan(&rowWS, &field, &raw); err != nil {
			return false, false, err
		}
		if rowWS != a.workspace {
			return false, false, nil
		}
		shape, ok := shapes[field]
		if !ok || shape != "array" || raw == nil || !utf8.Valid(raw) {
			return false, false, nil
		}
		if a.owner == nil || len(raw) > receiverRowBytes {
			return false, false, nil
		}
		// The decoded row does not outlive this step, nor does its budget.
		release, err := a.owner.retain(ctx, uint64(len(raw))*8+4096)
		if err != nil {
			return false, false, err
		}
		active, ok := lightRecipientActive(field, raw)
		release()
		if !ok {
			return false, false, nil
		}
		if active {
			needed = true
		}
	}
	if err := rows.Err(); err != nil {
		if a.receiverRowHeld(err) {
			return false, false, ErrConcurrentWrite
		}
		return false, false, err
	}
	return needed, true, nil
}

func (a *smallRecordAttempt) receiverRowHeld(err error) bool {
	code := DatabaseErrorCode(err)
	held := code == "mysql_3572" || code == "postgres_55P03"
	if held && a.receiversHeld != nil {
		*a.receiversHeld = true
	}
	return held
}

func lightRecipientActive(field string, raw []byte) (active, ok bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) < 2 || trimmed[0] != '{' || trimmed[len(trimmed)-1] != '}' {
		return false, false
	}
	switch field {
	case "webhooks":
		var hook domain.Webhook
		if err := json.Unmarshal(trimmed, &hook); err != nil {
			return false, false
		}
		return hook.Enabled && strings.TrimSpace(hook.URL) != "", true
	case "loops":
		var loop domain.Loop
		if err := json.Unmarshal(trimmed, &loop); err != nil {
			return false, false
		}
		return loop.Enabled && loop.Status != "draft" && loop.TriggerType != "" && loop.TriggerType != "schedule", true
	case "integrationConnections":
		var conn domain.IntegrationConnection
		if err := json.Unmarshal(trimmed, &conn); err != nil {
			return false, false
		}
		return connectedChatReceiver(conn.Provider, conn.Status), true
	default:
		return false, false
	}
}

func (a *smallRecordAttempt) receiverDecision(ctx context.Context, refresh bool) (bool, error) {
	source := a.source
	if refresh || source.Stamp() != a.base || source.behind.Load() {
		parser, release, err := a.store.tryAdmitAdditionalMetadataWork(ctx, 2<<20)
		if err != nil {
			return false, err
		}
		defer release()
		// The writer checks journal coverage both before preparation and
		// under the target lock. Avoid a workspace-wide catalog audit.
		parser = context.WithValue(parser, authorizationSnapshotKey{}, authorizationSnapshotScope{})
		read := &ResourceRead{store: a.store}
		defer read.Close()
		read.source, err = a.readReceiverSource(parser, "webhooks", "loops", "integrationConnections")
		if err != nil {
			return false, err
		}
		if read.source.Stamp().workspaceID != a.base.workspaceID {
			return false, ErrResourceAccessChanged
		}
		source = read.source
	} else {
		if err := a.owner.reserve(ctx, 128<<10); err != nil {
			return false, err
		}
	}
	needed, err := logicalWebhookRecipients(ctx, source)
	a.metadataRecipients = needed
	if err != nil || needed {
		return needed, err
	}
	return a.chatRecipients(ctx)
}

func (a *smallRecordAttempt) chatRecipients(ctx context.Context) (bool, error) {
	// Chat changes need not advance the workspace metadata revision. Bypass
	// the replica's cached flag even for an exact source, using the connection
	// already occupied by this write rather than taking a second pool slot.
	snapshot := context.WithValue(ctx, workspaceReadKey{}, workspaceRead{database: a.store.db, workspace: a.workspace, reader: a.tx})
	return a.store.chatSnapshotsNeeded(snapshot, a.workspace)
}
