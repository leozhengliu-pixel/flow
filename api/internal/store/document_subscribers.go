package store

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"strings"

	"flow/api/internal/domain"
)

type documentSubscriberValidationKey struct{}

// WithDocumentSubscriberValidation gives a signed-in document write callback
// access to authoritative membership without loading the member directory.
func WithDocumentSubscriberValidation(ctx context.Context) context.Context {
	return context.WithValue(ctx, documentSubscriberValidationKey{}, true)
}

func validatesDocumentSubscribers(ctx context.Context) bool {
	return ctx.Value(documentSubscriberValidationKey{}) != nil
}

func (s *SQLiteStore) documentSubscriberCallback(ctx context.Context, reader metadataReader, mutate func(*domain.Bootstrap) (string, error)) func(*domain.Bootstrap) (string, error) {
	if !validatesDocumentSubscribers(ctx) {
		return mutate
	}
	return func(data *domain.Bootstrap) (string, error) {
		workspaceID := data.Workspace.ID
		data.ActiveDocumentSubscribers = func(ids []string) (map[string]bool, error) {
			return activeDocumentSubscribers(ctx, reader, s.dialect, workspaceID, ids)
		}
		defer func() { data.ActiveDocumentSubscribers = nil }()
		return mutate(data)
	}
}

func activeDocumentSubscribers(ctx context.Context, reader metadataReader, dialect, workspaceID string, ids []string) (map[string]bool, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	const query = `SELECT m.user_id FROM workspace_memberships m JOIN auth_users u ON u.id=m.user_id
		WHERE m.workspace_id=? AND m.status='active' AND u.active=1 AND u.deleted_at IS NULL AND m.user_id IN (`
	selection, args, err := textListSelection(dialect, ids)
	if err != nil {
		return nil, err
	}
	rows, err := reader.QueryContext(ctx, query+selection+")", append([]any{workspaceID}, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	active := make(map[string]bool, len(ids))
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		active[id] = true
	}
	return active, rows.Err()
}

// textListSelection binds a nonempty IN list in one statement, including
// lists larger than the driver's parameter limit.
func textListSelection(dialect string, ids []string) (string, []any, error) {
	var selection string
	var args []any
	switch {
	case len(ids) <= 1000:
		selection = placeholders(len(ids))
		for _, id := range ids {
			args = append(args, id)
		}
	case dialect == "mysql":
		// Hex literals let the column's collation govern comparison.
		values := make([]string, len(ids))
		for i, id := range ids {
			values[i] = "_utf8mb4 X'" + hex.EncodeToString([]byte(id)) + "'"
		}
		selection = strings.Join(values, ",")
	default:
		// Keep one statement even when the requested list exceeds a driver's
		// bind parameter limit.
		if dialect == "postgres" {
			selection = `SELECT jsonb_array_elements_text(?::jsonb)`
		} else {
			selection = `SELECT value FROM json_each(?)`
		}
		raw, err := json.Marshal(ids)
		if err != nil {
			return "", nil, err
		}
		args = append(args, string(raw))
	}
	return selection, args, nil
}
