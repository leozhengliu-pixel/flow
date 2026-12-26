package store

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"reflect"
	"slices"
	"time"

	"flow/api/internal/domain"
)

var (
	ErrDocumentSaveInline            = errors.New("document save needs inline collections")
	ErrDocumentSavePendingCheckpoint = errors.Join(ErrDocumentCheckpointConflict, errors.New("document has a pending checkpoint"))
	errDocumentSaveDeadline          = errors.Join(ErrDatabaseWriteBusy, errors.New("document transaction deadline exceeded"))
)

// DocumentPointSaveEnabled reports whether editor saves can authorize and
// commit in the record writer. Bounded test views also exercise the old writer.
func (s *SQLiteStore) DocumentPointSaveEnabled() bool {
	return s.metadataResidency != nil && s.metadataResidency.requireCoverage
}

func lockDocumentEditorSession(ctx context.Context, tx *sqlTx, token, userID string) error {
	_, err := lockEditorSessionExpiry(ctx, tx, token, userID)
	return err
}

func lockEditorSessionExpiry(ctx context.Context, tx *sqlTx, token, userID string) (time.Time, error) {
	return readLockedSessionExpiry(ctx, tx, token, userID, fenceLock(tx, false))
}

func readLockedSessionExpiry(ctx context.Context, tx *sqlTx, token, userID, lock string) (time.Time, error) {
	var expiresRaw string
	query := `SELECT expires_at FROM auth_sessions WHERE token_hash=? AND user_id=?`
	args := []any{tokenHash(token), userID}
	if tx.dialect == "mysql" {
		query += ` AND CAST(user_id AS BINARY)=CAST(? AS BINARY)`
		args = append(args, userID)
	}
	err := tx.QueryRowContext(ctx, query+lock, args...).Scan(&expiresRaw)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, ErrAuthExpired
	}
	if err != nil {
		return time.Time{}, err
	}
	return editorSessionExpiry(expiresRaw)
}

func editorSessionExpiry(expiresRaw string) (time.Time, error) {
	expires, err := time.Parse(time.RFC3339Nano, expiresRaw)
	if err != nil || !expires.After(time.Now()) {
		return time.Time{}, ErrAuthExpired
	}
	return expires, nil
}

func lockDocumentJournalMode(ctx context.Context, tx *sqlTx) error {
	var mode string
	err := tx.QueryRowContext(ctx, "SELECT generation FROM record_journal_mode WHERE id=1 AND enabled=1"+fenceLock(tx, false)).Scan(&mode)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrResourceAccessChanged
	}
	return err
}

func checkDocumentDeadline(deadline time.Time) error {
	if !deadline.IsZero() && !time.Now().Before(deadline) {
		return ErrAuthExpired
	}
	return nil
}

func (e *residentDocumentEdit) checkEditorCheckpoint(ctx context.Context, reader metadataRowReader) error {
	if e.base.best < 0 || !e.store.DocumentCheckpointRecoveryEnabled() {
		return nil
	}
	var present int
	err := reader.QueryRowContext(ctx, `SELECT 1 FROM document_checkpoints WHERE workspace_key=? AND document_id=? LIMIT 1`,
		e.workspace, e.base.selectedID).Scan(&present)
	if err == nil {
		return ErrDocumentSavePendingCheckpoint
	}
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	return err
}

// A document save can append or coalesce notices. Keep independent comment,
// activity and delivery writes out of its SQL write set.
func (e *residentDocumentEdit) writeNotificationDelta(ctx context.Context, tx *sqlTx) error {
	previous := make(map[string]domain.Notification, len(e.before.Notifications))
	type contentKey struct{ kind, resource, id string }
	var locks []contentKey
	var notifications []domain.Notification
	for _, item := range e.before.Notifications {
		previous[item.ID] = item
	}
	for _, item := range e.data.Notifications {
		before, found := previous[item.ID]
		delete(previous, item.ID)
		if found && reflect.DeepEqual(before, item) {
			continue
		}
		if found {
			locks = append(locks, contentKey{"notification", before.SourceID, before.ID})
		}
		notifications = append(notifications, item)
	}
	previousDeliveries := make(map[string]domain.NotificationDelivery, len(e.before.NotificationDeliveries))
	var deliveries []domain.NotificationDelivery
	for _, item := range e.before.NotificationDeliveries {
		previousDeliveries[item.ID] = item
	}
	for _, item := range e.data.NotificationDeliveries {
		before, found := previousDeliveries[item.ID]
		delete(previousDeliveries, item.ID)
		if found && reflect.DeepEqual(before, item) {
			continue
		}
		if found {
			locks = append(locks, contentKey{"delivery", "", before.ID})
		}
		deliveries = append(deliveries, item)
	}
	if len(previous) != 0 || len(previousDeliveries) != 0 {
		return residentFallback("notification rows removed")
	}
	slices.SortFunc(locks, func(a, b contentKey) int {
		return cmp.Or(cmp.Compare(a.kind, b.kind), cmp.Compare(a.resource, b.resource), cmp.Compare(a.id, b.id))
	})
	for _, key := range locks {
		if err := e.lockNotificationRow(ctx, tx, key.kind, key.resource, key.id); err != nil {
			return err
		}
	}
	if err := e.checkContent(ctx, tx); err != nil {
		return err
	}
	for _, item := range notifications {
		if err := writeContentRecord(ctx, tx, e.workspace, "notification", item.SourceID, item); err != nil {
			return err
		}
	}
	for _, item := range deliveries {
		if err := writeContentRecord(ctx, tx, e.workspace, "delivery", "", item); err != nil {
			return err
		}
	}
	return nil
}

func (e *residentDocumentEdit) lockNotificationRow(ctx context.Context, tx *sqlTx, kind, resource, id string) error {
	lock := ""
	if tx.dialect != "sqlite" {
		lock = " FOR UPDATE"
	}
	var present int
	err := tx.QueryRowContext(ctx, `SELECT 1 FROM workspace_content_records WHERE workspace_key=? AND kind=? AND resource_id=? AND id=?`+lock,
		e.workspace, kind, resource, id).Scan(&present)
	if errors.Is(err, sql.ErrNoRows) {
		return residentFallback("content rows changed")
	}
	return err
}

// Stored revision bodies can be aliases (the "document" marker), which
// are expanded only by the body reader. Validate and project just the grant
// and generation so admission never needs to interpret a revision body.
type documentSaveHeader struct {
	ID               string                      `json:"id"`
	SlugID           string                      `json:"slugId"`
	Creator          domain.User                 `json:"creator"`
	Permissions      []domain.DocumentPermission `json:"permissions"`
	Restricted       bool                        `json:"restricted"`
	TeamIDs          []string                    `json:"teamIds"`
	InheritedTeamIDs []string                    `json:"inheritedTeamIds"`
	ArchivedAt       *time.Time                  `json:"archivedAt"`
	Version          int64                       `json:"version"`
	ContentVersion   int64                       `json:"contentVersion"`
	CollaborationID  string                      `json:"collaborationId"`
}

// RequireCurrentDocumentReference restricts metadata edits to an existing
// document's ID or current slug. Editor saves also follow earlier slugs.
func (r *IssueReadSnapshot) RequireCurrentDocumentReference() {
	r.currentDocumentOnly = true
}

// DocumentSaveAccess reads the grant and move destinations in the same
// snapshot as the middleware's workspace policy and membership checks.
func (r *IssueReadSnapshot) DocumentSaveAccess(workspace, userID, ref string, projects []string) (domain.Bootstrap, error) {
	ctx := r.Context()
	data, ok := r.store.IssueAccessMetadata(ctx, workspace)
	if !ok || data.Workspace.ID != r.workspaceID {
		return domain.Bootstrap{}, ErrAuthForbidden
	}
	if userID != "" {
		user, role, teams, err := r.store.resourceAccessPrincipal(ctx, r.workspaceID, userID)
		if err != nil {
			return domain.Bootstrap{}, err
		}
		data.Viewer, data.ViewerRole, data.TeamMembers = user, role, teams
	}
	if ref != "" {
		id, err := r.store.documentSaveTarget(ctx, r.tx, workspace, ref)
		if err != nil {
			return domain.Bootstrap{}, err
		}
		if id != "" {
			fields := []string{"ID", "Creator", "Permissions", "Restricted", "TeamIDs", "InheritedTeamIDs", "Version", "ContentVersion", "CollaborationID"}
			if r.currentDocumentOnly && ref != id {
				fields = append(fields, "SlugID")
			}
			err = r.work.visitAuthorizationReference(ctx, r.tx, workspace, "documents", id, nil, reflect.TypeFor[documentSaveHeader](), fields, func(value reflect.Value) {
				h := value.Interface().(documentSaveHeader)
				doc := domain.Document{
					ID: h.ID, SlugID: h.SlugID, Creator: h.Creator, Permissions: h.Permissions, Restricted: h.Restricted,
					TeamIDs: h.TeamIDs, InheritedTeamIDs: h.InheritedTeamIDs, Version: h.Version,
					ContentVersion: h.ContentVersion, CollaborationID: h.CollaborationID,
				}
				normalizeDocumentPermissions(&doc)
				data.Documents = append(data.Documents, doc)
			})
			if err != nil {
				return domain.Bootstrap{}, err
			}
			if len(data.Documents) != 1 || data.Documents[0].ID != id {
				return domain.Bootstrap{}, ErrRecordJournalCoverage
			}
		}
		if r.currentDocumentOnly && (id == "" || ref != id && data.Documents[0].SlugID != ref) {
			return domain.Bootstrap{}, ErrAuthForbidden
		}
	}
	for _, id := range projects {
		err := r.work.visitAuthorizationReference(ctx, r.tx, workspace, "projects", id, nil, reflect.TypeFor[domain.Project](), []string{"ID", "TeamIDs"}, func(value reflect.Value) {
			data.Projects = append(data.Projects, value.Interface().(domain.Project))
		})
		if err != nil {
			return domain.Bootstrap{}, err
		}
	}
	return data, nil
}
