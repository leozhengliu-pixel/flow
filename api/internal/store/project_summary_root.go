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

// Restrict this optimization to small roots. Larger or ambiguous images
// keep the ordinary version check. Never borrow a second SQL connection.
const summaryRootLimit = 32 << 10

func (f *projectResourceFence) captureSummaryRoot(ctx context.Context, a *smallRecordAttempt) error {
	// Only a switch can merge a competing viewer change. A directory
	// insertion in the selected workspace requires an unchanged root.
	if f.member == nil || f.member.directoryOnly {
		return nil
	}
	// Charge the bounded read here. The much larger decode allowance is
	// needed only on an actual root collision, after leaving the queue.
	_, release, err := a.store.tryMetadataWork(ctx, summaryRootLimit*3, true)
	if err != nil {
		return ctx.Err()
	}
	var raw []byte
	query := "SELECT CASE WHEN " + metadataByteLength(a.tx.dialect, "w.data") + "<=? THEN w.data END " +
		"FROM workspace_states w JOIN record_versions v ON v.workspace_key=w.workspace_key AND v.field='@core' AND v.record_key='root' AND v.deleted=0 " +
		"JOIN record_journal_mode m ON m.id=1 AND m.enabled=1 AND m.capturing=1 AND m.generation=? " +
		"WHERE w.workspace_key=? AND w.workspace_id=? AND v.version=?"
	err = a.tx.QueryRowContext(ctx, query, summaryRootLimit, f.generation, a.workspace, a.base.workspaceID, f.root).Scan(&raw)
	if err != nil || len(raw) == 0 {
		release()
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}
	defer release()
	// Retain only the actual owned buffer through the callback and queue.
	_, keep, err := a.store.tryMetadataWork(ctx, cap(raw), true)
	if err != nil {
		return ctx.Err()
	}
	a.owner.release = append(a.owner.release, keep)
	f.member.root = raw
	return nil
}

// Compare the entire serialized root except the value of its one top-level
// viewer. Keep unknown keys and their exact representation in the comparison.
func summaryRootViewer(raw []byte) (prefix, suffix []byte, id string, ok bool) {
	if len(raw) == 0 || len(raw) > summaryRootLimit || !utf8.Valid(raw) || !json.Valid(raw) {
		return
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	start, err := d.Token()
	if err != nil || start != json.Delim('{') {
		return
	}
	seen := make(map[string]bool)
	for d.More() {
		key, err := d.Token()
		name, valid := key.(string)
		if err != nil || !valid || seen[name] || len(seen) >= 512 {
			return
		}
		seen[name] = true
		var value json.RawMessage
		if d.Decode(&value) != nil {
			return
		}
		if strings.EqualFold(name, "viewer") && name != "viewer" {
			return
		}
		if name != "viewer" {
			continue
		}
		var validID bool
		id, validID = summaryViewerID(value)
		if !validID {
			return
		}
		end := d.InputOffset()
		prefix, suffix = raw[:end-int64(len(value))], raw[end:]
	}
	ok = id != ""
	return
}

// Require one unambiguous identity. encoding/json accepts aliases
// case-insensitively and would otherwise keep the last occurrence.
func summaryViewerID(raw []byte) (string, bool) {
	d := json.NewDecoder(bytes.NewReader(raw))
	start, err := d.Token()
	if err != nil || start != json.Delim('{') {
		return "", false
	}
	var id string
	seen := make(map[string]bool)
	for d.More() {
		key, err := d.Token()
		name, ok := key.(string)
		if err != nil || !ok || seen[name] || len(seen) >= 128 {
			return "", false
		}
		seen[name] = true
		if strings.EqualFold(name, "id") {
			if name != "id" || d.Decode(&id) != nil || id == "" {
				return "", false
			}
		} else {
			var ignored json.RawMessage
			if d.Decode(&ignored) != nil {
				return "", false
			}
		}
	}
	return id, id != ""
}

// Caller holds both the root version and the physical workspace write lock.
// The callback saw the session actor, never the previous workspace viewer.
// Keep the original publication stamp so a missed peer cannot be certified.
func (f *projectResourceFence) checkSummaryRoot(ctx context.Context, a *smallRecordAttempt, actor domain.User) error {
	_, release, err := a.store.tryMetadataWork(ctx, summaryRootLimit*32, true)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return ErrConcurrentWrite
	}
	defer release()
	var raw []byte
	query := "SELECT CASE WHEN " + metadataByteLength(a.tx.dialect, "data") + "<=? THEN data END FROM workspace_states WHERE workspace_key=? AND workspace_id=?"
	if err := a.tx.QueryRowContext(ctx, query, summaryRootLimit, a.workspace, a.base.workspaceID).Scan(&raw); err != nil {
		return err
	}
	before, tail, oldID, ok := summaryRootViewer(f.member.root)
	if !ok || oldID != f.member.prior.ID {
		return ErrConcurrentWrite
	}
	current, end, id, ok := summaryRootViewer(raw)
	if !ok || id == oldID || !bytes.Equal(before, current) || !bytes.Equal(tail, end) {
		return ErrConcurrentWrite
	}
	if id == actor.ID {
		// Re-evaluate the directory insertion or workspace switch.
		return ErrConcurrentWrite
	}
	// The previous viewer is still needed by the legacy merge after
	// the temporary decoder has been released.
	cost, err := metadataAggregatePayloadJSONWork(ctx, raw[len(current):len(raw)-len(end)])
	if err != nil {
		return err
	}
	_, keep, err := a.store.tryMetadataWork(ctx, int(cost)+len(raw)*8, true)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return ErrConcurrentWrite
	}
	a.owner.release = append(a.owner.release, keep)
	var prior domain.User
	if err := json.Unmarshal(raw[len(current):len(raw)-len(end)], &prior); err != nil || prior.ID != id {
		return ErrConcurrentWrite
	}
	f.member.prior = prior
	return nil
}
