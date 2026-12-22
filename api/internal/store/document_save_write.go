package store

import (
	"context"
	"database/sql"
	"errors"
	"reflect"
	"time"

	"flow/api/internal/domain"
)

var (
	ErrDocumentSavePendingCheckpoint = errors.Join(ErrDocumentCheckpointConflict, errors.New("document has a pending checkpoint"))
	errDocumentSaveDeadline          = errors.Join(ErrDatabaseWriteBusy, errors.New("document transaction deadline exceeded"))
)

// DocumentPointSaveEnabled reports whether editor saves can authorize and
// commit in the record writer. Bounded test views also exercise the old writer.
func (s *SQLiteStore) DocumentPointSaveEnabled() bool {
	return s.metadataResidency != nil && s.metadataResidency.requireCoverage
}

func lockDocumentEditorSession(ctx context.Context, tx *sqlTx, token, userID string) error {
	lock := ""
	if tx.dialect != "sqlite" {
		lock = " FOR SHARE"
	}
	var expiresRaw string
	err := tx.QueryRowContext(ctx, `SELECT expires_at FROM auth_sessions WHERE token_hash=? AND user_id=?`+lock,
		tokenHash(token), userID).Scan(&expiresRaw)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrAuthExpired
	}
	if err != nil {
		return err
	}
	if expires, err := time.Parse(time.RFC3339Nano, expiresRaw); err != nil || !expires.After(time.Now()) {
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
			if err := e.lockNotificationRow(ctx, tx, "notification", before.SourceID, before.ID); err != nil {
				return err
			}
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
			if err := e.lockNotificationRow(ctx, tx, "delivery", "", before.ID); err != nil {
				return err
			}
		}
		deliveries = append(deliveries, item)
	}
	if len(previous) != 0 || len(previousDeliveries) != 0 {
		return residentFallback("notification rows removed")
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
	Creator          domain.User                 `json:"creator"`
	Permissions      []domain.DocumentPermission `json:"permissions"`
	Restricted       bool                        `json:"restricted"`
	TeamIDs          []string                    `json:"teamIds"`
	InheritedTeamIDs []string                    `json:"inheritedTeamIds"`
	Version          int64                       `json:"version"`
	ContentVersion   int64                       `json:"contentVersion"`
	CollaborationID  string                      `json:"collaborationId"`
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
			err = r.work.visitAuthorizationReference(ctx, r.tx, workspace, "documents", id, nil, reflect.TypeFor[documentSaveHeader](), fields, func(value reflect.Value) {
				h := value.Interface().(documentSaveHeader)
				doc := domain.Document{
					ID: h.ID, Creator: h.Creator, Permissions: h.Permissions, Restricted: h.Restricted,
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
