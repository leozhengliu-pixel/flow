package store

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

const journalActivationSeed = 1
const journalSeedPage = 2048

// On first activation there are no versions from an earlier epoch. Live
// writes after trigger installation already set the current version and
// tombstone. Fill only missing versions and let the catalog pass build
// summaries, avoiding per-record journal work during the initial walk.
func (tx *sqlTx) seedRecordJournalVersions(ctx context.Context, workspace, field, key, cursor string) (bool, error) {
	// Old binaries can finish an interrupted walk from their own checkpoint.
	// Keep using that order when resuming a checkpoint they wrote.
	if tx.dialect != "sqlite" && field == "" && key == "" {
		return tx.seedRecordJournalByPrimaryKey(ctx, workspace, cursor)
	}
	keys := `field,record_key`
	switch tx.dialect {
	case "mysql":
		keys = `CAST(field AS BINARY) AS field,CAST(record_key AS BINARY) AS record_key`
	case "postgres":
		keys = `field COLLATE "C" AS field,record_key COLLATE "C" AS record_key`
	}
	query := `WITH canonical AS (SELECT ` + keys + ` FROM (` + tx.recordJournalCanonicalKeys() + `) c)
		SELECT field,record_key FROM canonical WHERE field>? OR (field=? AND record_key>?)
		ORDER BY field,record_key LIMIT ` + strconv.Itoa(journalSeedPage)
	rows, err := tx.QueryContext(ctx, query, workspace, workspace, workspace, workspace, field, field, key)
	if err != nil {
		return true, err
	}
	args := make([]any, 0, journalSeedPage*3)
	cost, budget := int64(0), tx.recordJournalRepairBudget()
	more := false
	for rows.Next() {
		var nextField, nextKey string
		if err := rows.Scan(&nextField, &nextKey); err != nil {
			rows.Close()
			return true, err
		}
		cost += int64(len(workspace) + len(nextField) + len(nextKey) + 128)
		if len(args) != 0 && cost > budget {
			more = true
			break
		}
		field, key = nextField, nextKey
		args = append(args, workspace, field, key)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return true, err
	}
	if count := len(args) / 3; count > 0 {
		if err := tx.insertRecordJournalVersionSeeds(ctx, args); err != nil {
			return true, err
		}
		more = more || count == journalSeedPage
	}
	if more {
		_, err = tx.ExecContext(ctx, `UPDATE record_journal_coverage SET last_field=?,last_key=? WHERE workspace_key=?`, field, key, workspace)
	} else {
		_, err = tx.ExecContext(ctx, `DELETE FROM record_journal_coverage WHERE workspace_key=?`, workspace)
	}
	return more, err
}

type journalSeedPosition struct {
	// Source is the index in the persisted walk order below.
	Source int
	// A canonical metadata record key can contain arbitrary bytes on MySQL.
	After [][]byte
}

func (tx *sqlTx) seedRecordJournalByPrimaryKey(ctx context.Context, workspace, cursor string) (bool, error) {
	// Page each source on its native key and collation. Use derived keys only
	// for the journal write so the seek can use the canonical primary key.
	// Keep this order stable for checkpoints from interrupted starts.
	sources := []struct {
		table, field, key string
		order             []string
	}{
		{"workspace_states", "'@core'", "'root'", []string{"workspace_key"}},
		{"workspace_metadata_records", "field", "record_key", []string{"field", "record_key"}},
		{"issue_records", "'issues'", "id", []string{"id"}},
		{"workspace_content_records", recordJournalContentFieldSQL("kind"), recordJournalContentKeySQL(tx.dialect, "resource_id", "id"), []string{"kind", "resource_id", "id"}},
	}
	var pos journalSeedPosition
	if cursor != "" {
		if err := json.Unmarshal([]byte(cursor), &pos); err != nil {
			return true, fmt.Errorf("decode journal seed cursor: %w", err)
		}
	}
	if pos.Source < 0 || pos.Source >= len(sources) {
		return true, fmt.Errorf("invalid journal seed cursor")
	}
	source := sources[pos.Source]
	if len(pos.After) != 0 && len(pos.After) != len(source.order) {
		return true, fmt.Errorf("invalid journal seed cursor for %s", source.table)
	}
	order := strings.Join(source.order, ",")
	query := `SELECT ` + source.field + ` AS journal_field,` + source.key + ` AS journal_key,` + order + ` FROM ` + source.table + ` WHERE workspace_key=?`
	queryArgs := []any{workspace}
	if len(pos.After) > 0 {
		if tx.dialect == "mysql" {
			// The expanded comparison lets MySQL seek on every PK column.
			seek := source.order[len(source.order)-1] + ">?"
			args := []any{string(pos.After[len(pos.After)-1])}
			for i := len(source.order) - 2; i >= 0; i-- {
				column, value := source.order[i], string(pos.After[i])
				seek = column + ">? OR (" + column + "=? AND (" + seek + "))"
				args = append([]any{value, value}, args...)
			}
			query += " AND (" + seek + ")"
			queryArgs = append(queryArgs, args...)
		} else {
			query += " AND (" + order + ")>(" + strings.TrimSuffix(strings.Repeat("?,", len(source.order)), ",") + ")"
			for _, part := range pos.After {
				queryArgs = append(queryArgs, string(part))
			}
		}
	}
	query += " ORDER BY " + order + " LIMIT " + strconv.Itoa(journalSeedPage)
	rows, err := tx.QueryContext(ctx, query, queryArgs...)
	if err != nil {
		return true, err
	}
	var field, key string
	parts := make([][]byte, len(source.order))
	dest := []any{&field, &key}
	for i := range parts {
		dest = append(dest, &parts[i])
	}
	args := make([]any, 0, journalSeedPage*3)
	cost, budget, more := int64(0), tx.recordJournalRepairBudget(), false
	for rows.Next() {
		if err := rows.Scan(dest...); err != nil {
			rows.Close()
			return true, err
		}
		cost += int64(len(workspace) + len(field) + len(key) + 128)
		if len(args) != 0 && cost > budget {
			more = true
			break
		}
		args = append(args, workspace, field, key)
		pos.After = append(pos.After[:0], parts...)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return true, err
	}
	rows.Close()
	if len(args) != 0 {
		if err := tx.insertRecordJournalVersionSeeds(ctx, args); err != nil {
			return true, err
		}
	}
	if !more && len(args)/3 < journalSeedPage {
		pos.Source++
		pos.After = nil
	}
	if pos.Source == len(sources) {
		_, err := tx.ExecContext(ctx, `DELETE FROM record_journal_coverage WHERE workspace_key=?`, workspace)
		return false, err
	}
	next, err := json.Marshal(pos)
	if err != nil {
		return true, err
	}
	_, err = tx.ExecContext(ctx, `UPDATE record_journal_coverage SET seed_cursor=? WHERE workspace_key=?`, string(next), workspace)
	return true, err
}

func (tx *sqlTx) insertRecordJournalVersionSeeds(ctx context.Context, args []any) error {
	values := strings.TrimSuffix(strings.Repeat("(?,?,?,1,0),", len(args)/3), ",")
	_, err := tx.ExecContext(ctx, `INSERT INTO record_versions(workspace_key,field,record_key,version,deleted) VALUES `+values+`
		ON CONFLICT(workspace_key,field,record_key) DO NOTHING`, args...)
	return err
}
