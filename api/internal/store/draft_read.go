package store

import (
	"context"
	"encoding/base64"
	"encoding/json"

	"flow/api/internal/domain"
)

// One caller's draft list is bounded by both its row count and the encoded
// bytes of the records it returns.
const (
	userDraftsMaxRows  = 1000
	userDraftsMaxBytes = 4 << 20
)

// UserDrafts returns the first page of the caller's own drafts.
func (s *SQLiteStore) UserDrafts(ctx context.Context, access AccessContext) ([]domain.Draft, error) {
	drafts, _, err := s.UserDraftPage(ctx, access, "")
	return drafts, err
}

// UserDraftPage returns the caller's own drafts, the same records the bootstrap
// carries for its viewer, without loading the workspace snapshot. The owner
// predicate is applied in SQL and every decoded record is checked again, so a
// caller never receives another member's drafts.
func (s *SQLiteStore) UserDraftPage(ctx context.Context, access AccessContext, cursor string) ([]domain.Draft, string, error) {
	if err := access.checkBinding(s); err != nil {
		return nil, "", err
	}
	binding := catalogCursorBinding(access.WorkspaceID, PageRequest{Kind: "drafts", Filter: access.PrincipalID})
	position, err := decodeMetadataCatalogCursor(cursor, binding, "drafts")
	if err != nil {
		return nil, "", ErrMetadataRecordQuery
	}
	// Decoding costs a multiple of the encoded bytes.
	ctx, release, err := s.admitMetadataWork(ctx, userDraftsMaxBytes*4)
	if err != nil {
		return nil, "", err
	}
	defer release()
	if err := s.ValidateAccess(ctx, access); err != nil {
		return nil, "", err
	}

	tx, err := s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
	if err != nil {
		return nil, "", err
	}
	defer tx.Rollback()
	owner := s.metadataRecordKeyEquals("COALESCE("+s.jsonText("data", "userId")+",'')", "?")
	args := []any{userDraftsMaxBytes, access.policy.workspace, access.PrincipalID}
	query := `SELECT collection_order,record_key,LENGTH(data),CASE WHEN LENGTH(data)<=? THEN data ELSE NULL END
		FROM workspace_metadata_records WHERE workspace_key=? AND field='drafts' AND ` + owner
	if cursor != "" {
		query += ` AND (collection_order>? OR (collection_order=? AND record_key>?))`
		args = append(args, position.Ordinal, position.Ordinal, position.ID)
	}
	rows, err := tx.QueryContext(ctx, query+` ORDER BY collection_order,record_key LIMIT ?`, append(args, userDraftsMaxRows+1)...)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()

	drafts := make([]domain.Draft, 0, min(userDraftsMaxRows, 32))
	remaining := userDraftsMaxBytes
	next := ""
	for rows.Next() {
		var ordinal int64
		var key string
		var size int
		var raw []byte
		if err := rows.Scan(&ordinal, &key, &size, &raw); err != nil {
			return nil, "", err
		}
		if len(drafts) == userDraftsMaxRows || len(drafts) > 0 && size > min(remaining, MetadataRecordPageMaxBytes) {
			token, _ := json.Marshal(position)
			next = base64.RawURLEncoding.EncodeToString(token)
			break
		}
		if raw == nil || size > remaining {
			return nil, "", ErrMetadataPageBudget
		}
		var draft domain.Draft
		if err := json.Unmarshal(raw, &draft); err != nil || draft.ID == "" || draft.UserID != access.PrincipalID {
			return nil, "", ErrMetadataRecordQuery
		}
		drafts = append(drafts, draft)
		remaining -= size
		if size > MetadataRecordPageMaxBytes {
			remaining = 0 // A large draft occupies its own page.
		}
		position = metadataCatalogCursor{Schema: 2, Binding: binding, Revision: "drafts", Ordinal: ordinal, ID: key}
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	// The check below reads the live policy on a connection of its own. Give
	// this one back first, or readers can fill the pool waiting for each other.
	_ = rows.Close()
	_ = tx.Rollback()
	if err := s.ValidateAccess(ctx, access); err != nil {
		return nil, "", err
	}
	return drafts, next, nil
}
