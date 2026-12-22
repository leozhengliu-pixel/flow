package store

import (
	"context"
	"strconv"
	"strings"
)

type residentPolicyHeader struct {
	key         string
	order, size int
}

// The issue reader reserves 2 MiB before opening the snapshot. Even at
// 191 bytes per key these three header pages take at most 21 KiB of the
// 64 KiB excluded from the hydration budget. Bodies remain single-field.
type residentPolicyHeaders struct {
	pages [3][metadataRecoveryPageRows]residentPolicyHeader
	count [3]int
}

// Each branch must have the same limit and order as its first ordinary
// page. A shared limit or smaller pages would change the hydration budget.
func issuePolicyHeaders(ctx context.Context, tx *sqlTx, workspace string, fields []string) (*residentPolicyHeaders, error) {
	if !tx.repeatableRead || (tx.dialect != "postgres" && tx.dialect != "mysql") || len(fields) < 2 {
		return nil, nil
	}
	var heads residentPolicyHeaders
	if len(fields) > len(heads.pages) {
		return nil, ErrBoundedMetadataCoverage
	}
	var parts []string
	var args []any
	structKey := "record_key"
	if tx.dialect == "postgres" {
		structKey = `record_key COLLATE "C"`
	}
	for i, field := range fields {
		order := "record_key"
		if field == "workspaceSettings" {
			order = "collection_order," + structKey
		}
		// The slot is an internal ordinal, never a field or input value.
		part := "SELECT " + strconv.Itoa(i) + " AS slot,h.* FROM (" +
			"SELECT record_key,collection_order,LENGTH(data) AS body_bytes FROM workspace_metadata_records " +
			"WHERE workspace_key=? AND field=? ORDER BY " + order + " LIMIT ?) h"
		parts = append(parts, part)
		args = append(args, workspace, field, metadataRecoveryPageRows)
	}
	// A UNION alone does not guarantee branch order. Only the struct
	// uses the C collation on PostgreSQL. Its field sorts last if present.
	query := "SELECT slot,record_key,collection_order,body_bytes FROM (" + strings.Join(parts, " UNION ALL ") + ") p ORDER BY slot,"
	if fields[len(fields)-1] == "workspaceSettings" {
		suffix := strconv.Itoa(len(fields) - 1)
		query += "CASE WHEN slot=" + suffix + " THEN collection_order END,CASE WHEN slot=" + suffix + " THEN " + structKey + " END,"
	}
	rows, err := tx.QueryContext(ctx, query+"record_key", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var slot int
		var h residentPolicyHeader
		if err := rows.Scan(&slot, &h.key, &h.order, &h.size); err != nil {
			return nil, err
		}
		if slot < 0 || slot >= len(fields) || heads.count[slot] >= metadataRecoveryPageRows {
			return nil, ErrMetadataRecordQuery
		}
		heads.pages[slot][heads.count[slot]] = h
		heads.count[slot]++
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return &heads, nil
}
