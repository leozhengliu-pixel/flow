package store

import (
	"context"
	"encoding/json"
	"errors"
	"slices"

	"flow/api/internal/domain"
)

// A short directory usually fits in a single ordered query. Bound both
// transfer and decoded work. Larger or offloaded inputs use the streaming
// field reader on the same SQL snapshot, without consulting an installation.
func (s *SQLiteStore) issueLifecycleSource(ctx context.Context, owner *ResourceRead, tx *sqlTx, workspace string, stamp copyStamp, fields []string) error {
	if !slices.Contains(fields, "documents") && !slices.Contains(fields, "trash") {
		source, err := s.issueLifecyclePage(ctx, tx, workspace, stamp, fields)
		if err != nil && !errors.Is(err, ErrMetadataPageBudget) {
			return err
		}
		if source != nil {
			owner.source = source
			return nil
		}
	}
	return owner.readDirectorySource(ctx, tx, workspace, fields, true, nil)
}

func (s *SQLiteStore) issueLifecyclePage(ctx context.Context, tx *sqlTx, workspace string, stamp copyStamp, fields []string) (*metadataLogicalSource, error) {
	if slices.Contains(fields, "projects") {
		phase, err := s.coldProjectPhase(ctx, tx, stamp)
		if err != nil || phase >= projectSplitCompact {
			return nil, err
		}
	}
	work := &ResourceRead{store: s}
	defer work.Close()
	var raw []byte
	const limit = 256 << 10
	length := work.byteLength("data")
	if err := tx.QueryRowContext(ctx, "SELECT CASE WHEN "+length+"<=? THEN data END FROM workspace_states WHERE workspace_key=?", limit, workspace).Scan(&raw); err != nil || raw == nil {
		return nil, err
	}
	cost, err := metadataResidentCost(raw)
	if err != nil {
		return nil, err
	}
	if err := work.reserve(ctx, uint64(cost)*3+128<<10); err != nil {
		return nil, err
	}
	root, err := scopedMetadataRoot(raw, MetadataRecordScope{Fields: fields})
	if err != nil {
		return nil, err
	}
	var header struct {
		Collections map[string]string `json:"_flowCollections"`
	}
	if err := json.Unmarshal(root, &header); err != nil {
		return nil, err
	}
	var data domain.Bootstrap
	if err := json.Unmarshal(root, &data); err != nil {
		return nil, err
	}
	if data.Workspace.ID != stamp.workspaceID || data.Workspace.URLKey != workspace {
		return nil, ErrAuthForbidden
	}
	directory, _ := ctx.Value(lifecycleDirectoryKey{}).(*lifecycleDirectory)
	where, args := directory.where(fields)
	rows, err := tx.QueryContext(ctx, "SELECT field,record_key,collection_order,CASE WHEN "+length+"<=? THEN data END FROM workspace_metadata_records WHERE workspace_key=? AND "+where+" ORDER BY field,collection_order,record_key LIMIT 513", append([]any{limit, workspace}, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	remaining := limit
	for n := 0; rows.Next(); n++ {
		var row metadataCacheRow
		if err := rows.Scan(&row.Field, &row.Key, &row.Order, &row.Data); err != nil {
			return nil, err
		}
		directory.remember(row.Field, row.Key)
		remaining -= len(row.Data)
		if n == 512 || remaining < 0 || row.Data == nil {
			return nil, nil
		}
		cost, err := metadataResidentCost(row.Data)
		if err != nil {
			return nil, err
		}
		if err := work.reserve(ctx, metadataPolicyRowWork(row, cost)*2); err != nil {
			return nil, err
		}
		if err := appendResidentMetadataRow(&data, row, header.Collections[row.Field]); err != nil {
			return nil, nil
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	normalizeStoredMetadata(&data)
	return captureMetadataLogicalSource(s.metadataLogicalScratchContext(ctx, workspace), data, stamp)
}
