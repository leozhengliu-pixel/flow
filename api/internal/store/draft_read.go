package store

import (
	"context"
	"encoding/json"

	"flow/api/internal/domain"
)

// One caller's draft list is bounded by both its row count and the encoded
// bytes of the records it returns.
const (
	userDraftsMaxRows  = 1000
	userDraftsMaxBytes = 4 << 20
)

// UserDrafts returns the caller's own drafts, the same records the bootstrap
// carries for its viewer, without loading the workspace snapshot. The owner
// predicate is applied in SQL and every decoded record is checked again, so a
// caller never receives another member's drafts.
func (s *SQLiteStore) UserDrafts(ctx context.Context, access AccessContext) ([]domain.Draft, error) {
	if err := access.checkBinding(s); err != nil {
		return nil, err
	}
	// Decoding costs a multiple of the encoded bytes.
	ctx, release, err := s.admitMetadataWork(ctx, userDraftsMaxBytes*4)
	if err != nil {
		return nil, err
	}
	defer release()
	if err := s.ValidateAccess(ctx, access); err != nil {
		return nil, err
	}

	tx, err := s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	owner := s.metadataRecordKeyEquals("COALESCE("+s.jsonText("data", "userId")+",'')", "?")
	query := `SELECT LENGTH(data),CASE WHEN LENGTH(data)<=? THEN data ELSE NULL END
		FROM workspace_metadata_records
		WHERE workspace_key=? AND field='drafts' AND ` + owner + `
		ORDER BY collection_order,record_key LIMIT ?`
	rows, err := tx.QueryContext(ctx, query, MetadataRecordPageMaxBytes, access.policy.workspace, access.PrincipalID, userDraftsMaxRows+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	drafts := make([]domain.Draft, 0, min(userDraftsMaxRows, 32))
	remaining := userDraftsMaxBytes
	for rows.Next() {
		if len(drafts) == userDraftsMaxRows {
			return nil, ErrMetadataPageBudget
		}
		var size int
		var raw []byte
		if err := rows.Scan(&size, &raw); err != nil {
			return nil, err
		}
		remaining -= size
		if raw == nil || remaining < 0 {
			return nil, ErrMetadataPageBudget
		}
		var draft domain.Draft
		if err := json.Unmarshal(raw, &draft); err != nil || draft.ID == "" || draft.UserID != access.PrincipalID {
			return nil, ErrMetadataRecordQuery
		}
		drafts = append(drafts, draft)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// The check below reads the live policy on a connection of its own. Give
	// this one back first, or readers can fill the pool waiting for each other.
	_ = rows.Close()
	_ = tx.Rollback()
	if err := s.ValidateAccess(ctx, access); err != nil {
		return nil, err
	}
	return drafts, nil
}
