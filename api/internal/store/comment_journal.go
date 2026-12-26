package store

import (
	"encoding/json"
	"strconv"
	"strings"
	"weak"
)

// SQLite increments the workspace head and inserts the numbered row in
// the same writer transaction (journal_flush.go and flushRecordJournal).
// No second writer can finish ahead of it. Only the other dialects defer
// numbering. Repair numbers only NULL sequences and writes a workspace
// invalidation. Reject pending rows and history pruned past our cursor.
const commentHeadSQL = `,COALESCE((SELECT head FROM workspace_record_journal_heads h
 WHERE m.capturing=1 AND m.enabled=1 AND m.generation<>''
 AND h.workspace_id=workspace_states.workspace_id AND h.head>=h.pruned AND h.pruned>=0
 AND NOT EXISTS (SELECT 1 FROM record_journal_event_pending p WHERE p.workspace_id=h.workspace_id)
 AND NOT EXISTS (SELECT 1 FROM record_journal j WHERE j.workspace_id=h.workspace_id AND j.seq IS NULL)),-1)`

// record_journal_workspace_idx supplies (workspace_id,seq) in order.
// Take eight entries and one overflow sentinel, even for duplicate sequences.
const commentRangeSQL = `,CASE WHEN ? >= (SELECT pruned FROM workspace_record_journal_heads WHERE workspace_id=workspace_states.workspace_id)
 THEN (SELECT json_group_array(json_object('seq',seq,'id',id,'epoch',authz_epoch,'body',body))
 FROM (SELECT seq,CASE WHEN length(CAST(id AS BLOB))<=64 THEN CAST(id AS TEXT) END AS id,
 CASE WHEN length(CAST(authz_epoch AS BLOB))<=64 THEN CAST(authz_epoch AS TEXT) END AS authz_epoch,
 CASE WHEN length(CAST(payload AS BLOB))<=4096 THEN CAST(payload AS TEXT) END AS body
 FROM record_journal WHERE workspace_id=workspace_states.workspace_id AND seq>? ORDER BY seq LIMIT 9)) END`

type commentCursor struct {
	source weak.Pointer[metadataLogicalSource]
	stamp  copyStamp
	head   int64
}

type commentWindow struct {
	start   commentCursor
	live    copyStamp
	head    int64
	rows    []byte
	project string
}

func (w *commentWindow) covers(live copyStamp, policy commentCreationPolicy, epoch string) bool {
	base := w.start.stamp
	if base.workspaceID != live.workspaceID || live.workspaceID != policy.workspaceID || base.revision < 0 || live.revision <= base.revision ||
		epoch != policy.epoch || strings.HasPrefix(epoch, ":") || w.start.head < 0 || w.head <= w.start.head || w.head-w.start.head > 8 || strings.HasPrefix(policy.issue, "project_milestone_") {
		return false
	}
	var rows []struct {
		Seq             int64
		ID, Epoch, Body string
	}
	if json.Unmarshal(w.rows, &rows) != nil || int64(len(rows)) != w.head-w.start.head {
		return false
	}
	// The revision queue advances once per metadata transaction, even
	// when several records change. Issue-only rows still occupy a sequence.
	advances := int64(0)
	for i, row := range rows {
		var change CommittedChange
		decoder := json.NewDecoder(strings.NewReader(row.Body))
		decoder.DisallowUnknownFields()
		if row.Seq != w.start.head+int64(i)+1 || row.ID == "" || row.Epoch != epoch || !json.Valid([]byte(row.Body)) || decoder.Decode(&change) != nil ||
			change.TxID != row.ID || change.AuthzEpoch != epoch || change.Invalidations == nil || len(change.Invalidations) != 0 || len(change.Records) == 0 {
			return false
		}
		metadata := false
		for _, delta := range change.Records {
			key := delta.Key
			v, err := strconv.ParseInt(delta.Version, 10, 64)
			if err != nil || v <= 0 || key.ID == "" || !validMetadataKey(key) {
				return false
			}
			switch key.Kind {
			case "projects":
				if key.ID == w.project {
					return false
				}
				metadata = true
			case "documents":
				metadata = true
			case "issues":
				if key.ID == policy.issue {
					return false
				}
			case "comments", "activities", "notifications":
				var pair []string
				if json.Unmarshal([]byte(key.ID), &pair) != nil || len(pair) != 2 || pair[0] == "" || pair[1] == "" || pair[0] == policy.issue {
					return false
				}
			case issueFieldHistoryKind:
				var pair []string
				if json.Unmarshal([]byte(key.ID), &pair) != nil || len(pair) != 2 ||
					pair[0] == "" || pair[0] != pair[1] || pair[0] == policy.issue {
					return false
				}
			default:
				return false
			}
		}
		if metadata {
			advances++
		}
	}
	return advances == live.revision-base.revision
}
