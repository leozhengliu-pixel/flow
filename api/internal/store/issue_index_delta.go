package store

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

var issueIndexTables = [...]string{
	"issue_search_documents", "issue_attachment_records", "issue_label_records", "issue_subscriber_records",
	"issue_permission_records", "issue_identifier_aliases", "issue_attribute_records",
}

type emptyIssueIndexesKey struct{}

type emptyIssueIndexes struct {
	tx            *sqlTx
	workspace, id string
}

// Check the indexes together after the transaction locks the issue row
// by writing it. An older orphan still needs the normal diff.
func withEmptyIssueIndexes(ctx context.Context, tx *sqlTx, workspace, id string) (context.Context, error) {
	var queries []string
	var args []any
	for _, table := range issueIndexTables {
		queries = append(queries, "EXISTS(SELECT 1 FROM "+table+" WHERE workspace_key=? AND issue_id=?)")
		args = append(args, workspace, id)
	}
	var exists bool
	if err := tx.QueryRowContext(ctx, "SELECT "+strings.Join(queries, " OR "), args...).Scan(&exists); err != nil || exists {
		return ctx, err
	}
	return context.WithValue(ctx, emptyIssueIndexesKey{}, emptyIssueIndexes{tx, workspace, id}), nil
}

// Index changes are set differences, not delete-and-reinsert operations. A
// title edit must not generate row events for every label and subscriber.
func syncIssueIndexes(ctx context.Context, tx *sqlTx, workspace string, issues []domain.Issue) error {
	if err := writeIssueSearchIndex(ctx, tx, workspace, issues); err != nil {
		return err
	}
	if err := writeAttachmentIndex(ctx, tx, workspace, issues); err != nil {
		return err
	}
	specs := []struct {
		table      string
		columns    []string
		keyColumns int
		rows       [][]string
	}{
		{"issue_label_records", []string{"issue_id", "label_id"}, 2, nil},
		{"issue_subscriber_records", []string{"issue_id", "user_id"}, 2, nil},
		{"issue_permission_records", []string{"issue_id", "subject_type", "subject_id", "role"}, 3, nil},
		{"issue_identifier_aliases", []string{"issue_id", "identifier"}, 2, nil},
	}
	for _, issue := range issues {
		for _, label := range issue.Labels {
			specs[0].rows = append(specs[0].rows, []string{issue.ID, label.ID})
		}
		for _, id := range issue.SubscriberIDs {
			specs[1].rows = append(specs[1].rows, []string{issue.ID, id})
		}
		for _, p := range issue.Permissions {
			if p.Role != "" && !strings.EqualFold(p.Role, "none") {
				specs[2].rows = append(specs[2].rows, []string{issue.ID, p.SubjectType, p.SubjectID, p.Role})
			}
		}
		for _, identifier := range issue.PreviousIdentifiers {
			if identifier = strings.ToUpper(strings.TrimSpace(identifier)); identifier != "" && identifier != strings.ToUpper(issue.Identifier) {
				specs[3].rows = append(specs[3].rows, []string{issue.ID, identifier})
			}
		}
	}
	ids := make([]string, len(issues))
	for i, issue := range issues {
		ids[i] = issue.ID
	}
	for _, spec := range specs {
		var labelID func(string) string
		if spec.table == "issue_label_records" {
			labelID = func(value string) string { return value }
		}
		if err := syncIssueIndexRowsGuarded(ctx, tx, workspace, spec.table, spec.columns, spec.keyColumns, ids, spec.rows, issueIndexGuard{labelID: labelID}); err != nil {
			return err
		}
	}
	return syncIssueAttributes(ctx, tx, workspace, issues, issueIndexGuard{sourceWritten: true})
}

func syncIssueIndexRows(ctx context.Context, tx *sqlTx, workspace, table string, columns []string, keyColumns int, ids []string, desired [][]string) error {
	return syncIssueIndexRowsGuarded(ctx, tx, workspace, table, columns, keyColumns, ids, desired, issueIndexGuard{})
}

type singleIndexDeleteKey struct{}

// WithSingleIssueIndexDeletesForTesting runs the point statements for comparison.
func WithSingleIssueIndexDeletesForTesting(ctx context.Context) context.Context {
	return context.WithValue(ctx, singleIndexDeleteKey{}, true)
}

type issueIndexGuard struct {
	labelID       func(string) string
	sourceWritten bool
}

func syncIssueIndexRowsGuarded(ctx context.Context, tx *sqlTx, workspace, table string, columns []string, keyColumns int, ids []string, desired [][]string, guard issueIndexGuard) error {
	if len(ids) == 0 {
		return nil
	}
	key := func(row []string) string { raw, _ := json.Marshal(row[:keyColumns]); return string(raw) }
	previous := map[string][]string{}
	from, lock := table, ""
	if tx.dialect == "mysql" {
		// A repeatable-read snapshot may predate the last source write or
		// a label cascade. After writing the issue, diff even an empty set
		// of relations against current attributes, using the source key.
		// A migration that merely scanned a snapshot has no such source lock.
		if guard.sourceWritten {
			from += " FORCE INDEX (PRIMARY)"
		}
		if guard.sourceWritten || guard.labelID != nil {
			lock = " FOR UPDATE"
		}
	}
	preimage, _ := ctx.Value(emptyIssueIndexesKey{}).(emptyIssueIndexes)
	empty := len(ids) == 1 && preimage.tx == tx && preimage.workspace == workspace && preimage.id == ids[0] && slices.Contains(issueIndexTables[:], table)
	for start := 0; !empty && start < len(ids); start += 250 {
		batch := ids[start:min(start+250, len(ids))]
		where, args := bindList("issue_id", batch)
		if tx.dialect == "mysql" {
			// Retain the indexed lookup and restrict the diff to byte-identical owners.
			exact, values := bindList("CAST(issue_id AS BINARY)", batch)
			where += " AND workspace_key=CAST(? AS BINARY) AND " + exact
			args = append(append(args, workspace), values...)
		}
		rows, err := tx.QueryContext(ctx, "SELECT "+strings.Join(columns, ",")+" FROM "+from+" WHERE workspace_key=? AND "+where+lock, append([]any{workspace}, args...)...)
		if err != nil {
			return err
		}
		for rows.Next() {
			row := make([]string, len(columns))
			dest := make([]any, len(columns))
			for i := range row {
				dest[i] = &row[i]
			}
			if err := rows.Scan(dest...); err != nil {
				rows.Close()
				return err
			}
			previous[key(row)] = row
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
	}
	wanted := map[string][]string{}
	for _, row := range desired {
		wanted[key(row)] = row
	}
	changed := [][]string{}
	// MySQL drops the rows that a multi-row INSERT ... ON DUPLICATE KEY
	// UPDATE changes from an InnoDB FULLTEXT index (8.4: later MATCH queries
	// miss them; single-row upserts and UPDATE keep them). Existing rows of
	// a full-text table are therefore updated in place there.
	var updated [][]string
	var addedLabels []string
	fullText := tx.dialect == "mysql" && mysqlFullTextIndexTables[table] && keyColumns == 1
	for k, row := range wanted {
		old, exists := previous[k]
		same := exists
		for i := keyColumns; same && i < len(columns); i++ {
			same = old[i] == row[i]
		}
		if !same {
			if !exists && guard.labelID != nil {
				if id := guard.labelID(row[1]); id != "" {
					addedLabels = append(addedLabels, id)
				}
			}
			if fullText && exists {
				updated = append(updated, row)
			} else {
				changed = append(changed, row)
			}
		}
		delete(previous, k)
	}
	if err := checkNewIssueLabelReferences(ctx, tx, workspace, addedLabels); err != nil {
		return err
	}
	predicates := make([]string, keyColumns)
	for i, c := range columns[:keyColumns] {
		predicates[i] = c + "=?"
	}
	if len(previous) > 0 {
		single := "DELETE FROM " + table + " WHERE workspace_key=? AND " + strings.Join(predicates, " AND ")
		keys := make([][]string, 0, len(previous))
		for _, row := range previous {
			keys = append(keys, row[:keyColumns])
		}
		slices.SortFunc(keys, slices.Compare[[]string])
		limit := 200
		if testing.Testing() && ctx.Value(singleIndexDeleteKey{}) != nil {
			limit = 1
		}
		for len(keys) > 0 {
			args := make([]any, 0, min(limit, len(keys))*(keyColumns+1))
			n, size := 0, 0
			for _, row := range keys[:min(limit, len(keys))] {
				cost := len(single) + len(workspace)
				for _, v := range row {
					cost += len(v)
				}
				if n > 0 && size+cost > 64<<10 {
					break
				}
				size += cost
				n++
				args = append(args, workspace)
				for _, v := range row {
					args = append(args, v)
				}
			}
			query := single
			if n > 1 {
				tuple := "(?" + strings.Repeat(",?", keyColumns) + ")"
				query = "DELETE FROM " + table + " WHERE (workspace_key," + strings.Join(columns[:keyColumns], ",") +
					") IN (" + strings.Repeat(tuple+",", n-1) + tuple + ")"
				// Exec charges all key bytes. Keep the original statement text allowance too.
				if err := tx.admitStatementWriteBytes(n*len(single) - len(query)); err != nil {
					return err
				}
			}
			if _, err := tx.ExecContext(ctx, query, args...); err != nil {
				return err
			}
			keys = keys[n:]
		}
	}
	conflict := " ON CONFLICT DO NOTHING"
	if keyColumns < len(columns) {
		updates := []string{}
		for _, c := range columns[keyColumns:] {
			updates = append(updates, c+"=excluded."+c)
		}
		conflict = " ON CONFLICT(workspace_key," + strings.Join(columns[:keyColumns], ",") + ") DO UPDATE SET " + strings.Join(updates, ",")
	}
	for start := 0; start < len(updated); start += 200 {
		part := updated[start:min(start+200, len(updated))]
		sets := make([]string, 0, len(columns)-keyColumns)
		args := []any{}
		for c := keyColumns; c < len(columns); c++ {
			cases := make([]string, 0, len(part))
			for _, row := range part {
				cases = append(cases, "WHEN ? THEN ?")
				args = append(args, row[0], row[c])
			}
			sets = append(sets, columns[c]+"=CASE "+columns[0]+" "+strings.Join(cases, " ")+" END")
		}
		ids := make([]string, 0, len(part))
		for _, row := range part {
			ids = append(ids, row[0])
		}
		clause, values := bindList(columns[0], ids)
		args = append(append(args, workspace), values...)
		if _, err := tx.ExecContext(ctx, "UPDATE "+table+" SET "+strings.Join(sets, ",")+" WHERE workspace_key=? AND "+clause, args...); err != nil {
			return err
		}
	}
	for start := 0; start < len(changed); start += 200 {
		tuples := []string{}
		args := []any{}
		for _, row := range changed[start:min(start+200, len(changed))] {
			tuples = append(tuples, "(?"+strings.Repeat(",?", len(columns))+")")
			args = append(args, workspace)
			for _, v := range row {
				args = append(args, v)
			}
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO "+table+"(workspace_key,"+strings.Join(columns, ",")+") VALUES "+strings.Join(tuples, ",")+conflict, args...); err != nil {
			return err
		}
	}
	return nil
}
