package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"
	"strings"
	"time"
)

const labelIssueCascadeBatch = contentRecordWriteBatchSize

func (s *SQLiteStore) dropIssueLabelReferences(ctx context.Context, tx *sqlTx, workspace string, ids []string, admit bool) error {
	deleted := make(map[string]bool, len(ids))
	fields := make([]string, len(ids))
	for i, id := range ids {
		deleted[id] = true
		fields[i] = indexKey("suggestedLabel:" + id)
	}
	applied, appliedArgs := bindList("label_id", ids)
	suggested, suggestedArgs := bindList("field", fields)
	query := `SELECT issue_id FROM issue_label_records WHERE workspace_key=? AND issue_id>? AND ` + applied + `
		UNION SELECT issue_id FROM issue_attribute_records WHERE workspace_key=? AND issue_id>? AND value='true' AND ` + suggested + `
		ORDER BY issue_id LIMIT ?`
	now := time.Now().UTC()
	last := ""
	for {
		args := append([]any{workspace, last}, appliedArgs...)
		args = append(append(args, workspace, last), suggestedArgs...)
		batch, err := labelReferenceIDs(ctx, tx, query, append(args, labelIssueCascadeBatch)...)
		if err != nil || len(batch) == 0 {
			return err
		}
		if err := s.dropIssueLabelBatch(ctx, tx, workspace, batch, deleted, ids, fields, now, admit); err != nil {
			return err
		}
		if len(batch) < labelIssueCascadeBatch {
			return nil
		}
		last = batch[len(batch)-1]
	}
}

func labelReferenceIDs(ctx context.Context, tx *sqlTx, query string, args ...any) ([]string, error) {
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
	return ids, rows.Err()
}

type issueLabelPatch struct {
	id, json       string
	version        int64
	labelsChanged  bool
	firstChanged   bool
	first          string
	clearSuggested bool
	pendingTeam    string
}

func (s *SQLiteStore) dropIssueLabelBatch(ctx context.Context, tx *sqlTx, workspace string, batch []string, deleted map[string]bool, labels, suggested []string, now time.Time, admit bool) error {
	owner := &ResourceRead{store: s}
	defer owner.Close()
	lock := " FOR UPDATE"
	if tx.dialect == "sqlite" {
		lock = ""
	}
	where, args := bindList("id", batch)
	columns := "id,version," + s.jsonText("data", "labels") + "," + s.jsonText("data", "suggestedLabelIds") + `,
		CASE WHEN state_type='backlog' AND archived=0 AND creator_id<>'' AND ` + s.jsonText("data", "triagedAt") + ` IS NULL AND ` +
		s.jsonText("data", "suggestionsGeneratedAt") + ` IS NULL THEN team_id ELSE '' END`
	rows, err := tx.QueryContext(ctx, `SELECT `+columns+` FROM issue_records WHERE workspace_key=? AND `+where+` ORDER BY id`+lock, append([]any{workspace}, args...)...)
	if err != nil {
		return err
	}
	defer rows.Close()
	patches := make([]issueLabelPatch, 0, len(batch))
	for rows.Next() {
		var row issueLabelPatch
		var applied, hints sql.RawBytes
		if err := rows.Scan(&row.id, &row.version, &applied, &hints, &row.pendingTeam); err != nil {
			return err
		}
		if admit {
			if err := owner.reserve(ctx, 6*uint64(len(applied)+len(hints))+2048); err != nil {
				return err
			}
		}
		if row.version == 0 {
			row.version = 1
		}
		if err := row.removeReferences(applied, hints, deleted, now); err != nil {
			return err
		}
		if row.json != "" {
			patches = append(patches, row)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	if err := writeIssueLabelPatches(ctx, tx, workspace, patches, now); err != nil {
		return err
	}
	for _, index := range []struct {
		table, key string
		ids        []string
	}{{"issue_label_records", "label_id", labels}, {"issue_attribute_records", "field", suggested}} {
		where, args := bindList("issue_id", batch)
		refs, refArgs := bindList(index.key, index.ids)
		if _, err := tx.ExecContext(ctx, `DELETE FROM `+index.table+` WHERE workspace_key=? AND `+where+` AND `+refs,
			append(append([]any{workspace}, args...), refArgs...)...); err != nil {
			return err
		}
	}
	return writeIssueLabelAttributes(ctx, tx, workspace, patches, now)
}

func (p *issueLabelPatch) removeReferences(applied, hints []byte, deleted map[string]bool, now time.Time) error {
	var labels []json.RawMessage
	if len(applied) != 0 {
		if err := json.Unmarshal(applied, &labels); err != nil {
			return err
		}
	}
	var previousFirst string
	kept := make([]json.RawMessage, 0, len(labels))
	for i, label := range labels {
		var key struct{ ID string }
		if err := json.Unmarshal(label, &key); err != nil {
			return err
		}
		if i == 0 {
			previousFirst = key.ID
		}
		if !deleted[key.ID] {
			if len(kept) == 0 {
				p.first = key.ID
			}
			kept = append(kept, label)
		}
	}
	var suggestions []string
	if len(hints) != 0 {
		if err := json.Unmarshal(hints, &suggestions); err != nil {
			return err
		}
	}
	previousHints := len(suggestions)
	suggestions = slices.DeleteFunc(suggestions, func(id string) bool { return deleted[id] })
	p.labelsChanged = len(kept) != len(labels)
	p.firstChanged = p.first != previousFirst
	suggestionsChanged := len(suggestions) != previousHints
	if !p.labelsChanged && !suggestionsChanged {
		return nil
	}
	patch := map[string]any{"version": p.version + 1, "updatedAt": now}
	if p.labelsChanged {
		patch["labels"] = kept
	}
	if suggestionsChanged {
		p.clearSuggested = !slices.ContainsFunc(suggestions, func(id string) bool { return id != "" })
		if len(suggestions) == 0 {
			suggestions = nil // SQL removes the omitted field.
		}
		patch["suggestedLabelIds"] = suggestions
	}
	raw, err := json.Marshal(patch)
	p.json = string(raw)
	return err
}

// Patch the two issue projections in place. Issue bodies and unrelated
// index entries stay in SQL, and each changed issue advances once.
func writeIssueLabelPatches(ctx context.Context, tx *sqlTx, workspace string, patches []issueLabelPatch, now time.Time) error {
	if len(patches) == 0 {
		return nil
	}
	ids := make([]string, 0, len(patches))
	args := make([]any, 0, 2*len(patches))
	for _, patch := range patches {
		ids = append(ids, patch.id)
		args = append(args, patch.id, patch.json)
	}
	patch := "CASE id" + strings.Repeat(" WHEN ? THEN ?", len(patches)) + " END"
	apply := func(column string) string {
		switch tx.dialect {
		case "mysql":
			return "JSON_MERGE_PATCH(CONVERT(" + column + " USING utf8mb4), " + patch + ")"
		case "postgres":
			return "convert_to(((flow_utf8(" + column + ")::jsonb || (" + patch + ")::jsonb) - CASE WHEN (" + patch + ")::jsonb -> 'suggestedLabelIds' = 'null'::jsonb THEN ARRAY['suggestedLabelIds'] ELSE ARRAY[]::text[] END)::text,'UTF8')"
		default:
			return "CAST(json_patch(" + column + ", " + patch + ") AS BLOB)"
		}
	}
	where, idArgs := bindList("id", ids)
	updateArgs := slices.Concat(args, args)
	if tx.dialect == "postgres" {
		updateArgs = slices.Concat(updateArgs, args, args)
	}
	updateArgs = append(append(updateArgs, now.Format(issueRecordTimestamp), workspace), idArgs...)
	if _, err := tx.ExecContext(ctx, `UPDATE issue_records SET data=`+apply("data")+`,list_data=`+apply("list_data")+`,
		version=CASE WHEN version=0 THEN 2 ELSE version+1 END,updated_at=? WHERE workspace_key=? AND `+where, updateArgs...); err != nil {
		return err
	}
	queueIssueCountRevision(ctx, tx, workspace)
	histories, err := scopedContentChunked[issueFieldHistory](ctx, tx, workspace, issueFieldHistoryKind, ids)
	if err != nil {
		return err
	}
	rows := make([]contentRecordRow, 0, len(patches))
	for _, patch := range patches {
		history := nextIssueFieldHistory(patch.id, now, patch.version, patch.version+1, histories[patch.id])
		if patch.labelsChanged {
			history.Fields["labelIds"] = history.Version
		}
		row, err := contentRecordRowFor(workspace, issueFieldHistoryKind, patch.id, history)
		if err != nil {
			return err
		}
		rows = append(rows, row)
	}
	return writeContentRecordRows(ctx, tx, rows)
}

func writeIssueLabelAttributes(ctx context.Context, tx *sqlTx, workspace string, patches []issueLabelPatch, now time.Time) error {
	var noFirst, noSuggestions []string
	var values []string
	var args []any
	add := func(id, field, value string) {
		values = append(values, "(?,?,?,?)")
		args = append(args, workspace, id, indexKey(field), indexKey(value))
	}
	for _, patch := range patches {
		if patch.firstChanged {
			if patch.first == "" {
				noFirst = append(noFirst, patch.id)
			} else {
				add(patch.id, "firstLabel", patch.first)
			}
		}
		if patch.clearSuggested {
			noSuggestions = append(noSuggestions, patch.id)
		}
		if patch.pendingTeam != "" {
			add(patch.id, triageRecoveryField(patch.pendingTeam, true), now.Format(issueRecordTimestamp))
		}
	}
	for _, drop := range []struct {
		field string
		ids   []string
	}{{"firstLabel", noFirst}, {"suggested:label", noSuggestions}} {
		if len(drop.ids) == 0 {
			continue
		}
		where, args := bindList("issue_id", drop.ids)
		if _, err := tx.ExecContext(ctx, `DELETE FROM issue_attribute_records WHERE workspace_key=? AND field=? AND `+where, append([]any{workspace, drop.field}, args...)...); err != nil {
			return err
		}
	}
	if len(values) > 0 {
		_, err := tx.ExecContext(ctx, `INSERT INTO issue_attribute_records(workspace_key,issue_id,field,value) VALUES `+strings.Join(values, ",")+
			` ON CONFLICT(workspace_key,issue_id,field) DO UPDATE SET value=excluded.value`, args...)
		return err
	}
	return nil
}
