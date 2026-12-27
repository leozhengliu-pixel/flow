package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

// ErrDesktopAckSelection requests the installed writer after rollback.
var ErrDesktopAckSelection = errors.New("desktop acknowledgement requires the installed writer")

type DesktopAckInput struct {
	NotificationIDs []string `json:"notificationIds"`
}

// AcknowledgeDesktopDeliveries changes only split content. The resident
// collections stay nil and both local and peer reads use the committed rows.
func (s *SQLiteStore) AcknowledgeDesktopDeliveries(ctx context.Context, workspace, session string, input DesktopAckInput) error {
	auth := writeAuthorityFrom(ctx)
	actor, ok := actorFromContext(ctx)
	if !ok || auth == nil || actor.ID != auth.actor || workspace != auth.workspace || session == "" {
		return ErrAuthForbidden
	}
	if field, _ := metadataAggregatePrefixField(actor.ID); field != "users" || !s.SmallRecordWritesEnabled() || len(input.NotificationIDs) > recordFenceBatch {
		return ErrDesktopAckSelection
	}
	err := s.runSmallRecordAttempts(ctx, workspace, false, s.recordTxOptions(), nil, nil, func(ctx context.Context, a *smallRecordAttempt) error {
		if a.base.workspaceID != auth.workspaceID {
			return ErrResourceAccessChanged
		}
		if err := a.tx.reserveInboxRetry(ctx); err != nil {
			return err
		}
		generation, _, _ := strings.Cut(auth.epoch, ":")
		if err := a.lockJournalMode(ctx, generation); err != nil {
			return err
		}
		if err := a.checkSummaryAccount(ctx, actor, a.shareLock); err != nil {
			return err
		}
		if err := a.lockAdmittedSession(ctx, auth, session); err != nil {
			return err
		}
		if err := a.loadActorRole(ctx, &domain.Bootstrap{}, actor); err != nil {
			return err
		}
		if err := s.refuseErasedMember(ctx, a.tx, auth.workspaceID, actor.ID); err != nil {
			if errors.Is(err, ErrErasedFromWorkspace) {
				return ErrAuthForbidden
			}
			return err
		}
		if err := a.checkDesktopAckProfile(ctx, actor); err != nil {
			return err
		}
		payload, release, err := s.encodeMetadataMutationPayload(ctx, input)
		if err != nil {
			return err
		}
		defer release()
		const eventType = "notification.desktop_acknowledged"
		outputs, err := s.prepareMetadataAggregateResolvedOutputs(ctx, func(bool) (metadataAggregateNode, error) {
			return metadataAggregateNativeNode{reflect.ValueOf(actor)}, nil
		}, actor.ID, false, payload, eventType, true)
		if err != nil {
			return err
		}
		defer outputs.Close()
		if err := a.writeDesktopDeliveries(ctx, actor.ID, input.NotificationIDs); err != nil {
			return err
		}
		if err := s.lockWriteAuthority(ctx, a.tx, auth, authzEpochShared); err != nil {
			if errors.Is(err, ErrAuthForbidden) && auth.CheckDeadline() != nil {
				return ErrAuthExpired
			}
			return err
		}
		event := domain.DomainEvent{ID: idgen.New("evt_"), Type: eventType, AggregateID: actor.ID, Payload: payload, CreatedAt: time.Now().UTC()}
		if err := a.insertEvent(ctx, event, nil); err != nil {
			return err
		}
		if err := a.tx.Commit(); err != nil {
			if !MayHaveCommitted(err) && errors.Is(err, ErrAuthForbidden) && !time.Now().Before(a.tx.familyDeadline) {
				return ErrAuthExpired
			}
			return err
		}
		s.publishMutation(ctx, workspace, event, outputs.RealtimePayload)
		return nil
	})
	if !MayHaveCommitted(err) && errors.Is(err, sql.ErrNoRows) {
		return ErrResourceAccessChanged
	}
	return err
}

// Hold the collection layout and the aggregate preimage through commit.
func (a *smallRecordAttempt) checkDesktopAckProfile(ctx context.Context, actor domain.User) error {
	var user domain.User
	var split int
	conditions := []string{
		"EXISTS (SELECT 1 FROM issue_records_migrations WHERE workspace_key=?)",
		a.store.jsonText("data", metadataCollectionsKey+".users") + "='array'",
		journalNoInlineArraySQL(a.tx.dialect, "data", "users"),
	}
	for _, field := range []string{"issues", "activities", "comments", "notifications", "notificationDeliveries"} {
		conditions = append(conditions, a.store.jsonText("data", field)+" IS NULL")
	}
	query := "SELECT CASE WHEN " + strings.Join(conditions, " AND ") + " THEN 1 ELSE 0 END FROM workspace_states WHERE workspace_key=? AND workspace_id=?" + a.shareLock
	if err := a.tx.QueryRowContext(ctx, query, a.workspace, a.workspace, a.base.workspaceID).Scan(&split); err != nil {
		return err
	}
	if split == 0 {
		return ErrDesktopAckSelection
	}
	row, err := readLabelCascadeRow(ctx, a.tx, a.workspace, metadataRecordKey{"users", actor.ID}, a.shareLock, a.owner)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrDesktopAckSelection
	}
	if err != nil {
		return err
	}
	if err := unmarshalMetadataRecord(row.data, &user); err != nil {
		return err
	}
	if user.ID != actor.ID || user.Deleted {
		return ErrAuthForbidden
	}
	// The installed writer persists a profile change together with its event.
	if !resourceWireEqual(user, actor) {
		return ErrDesktopAckSelection
	}
	return nil
}

func (a *smallRecordAttempt) writeDesktopDeliveries(ctx context.Context, actor string, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	predicate, args := bindList("parent_id", ids)
	table := "workspace_content_records"
	channel := a.store.jsonText("data", "channel")
	if a.tx.dialect == "mysql" {
		table += " FORCE INDEX (content_parent_idx)"
		channel = "CAST(" + channel + " AS BINARY)"
	} else if a.tx.dialect == "sqlite" {
		table += " INDEXED BY content_parent_idx"
	}
	query := "SELECT id,parent_id,owner_id FROM " + table + " WHERE workspace_key=? AND kind='delivery' AND resource_id='' AND owner_id=? AND " + predicate + " AND " + channel + "='desktop'"
	rows, err := a.tx.QueryContext(ctx, query, append([]any{a.workspace, actor}, args...)...)
	if err != nil {
		return err
	}
	defer rows.Close()
	var keys []string
	for rows.Next() {
		var id, parent, owner string
		if err := rows.Scan(&id, &parent, &owner); err != nil {
			return err
		}
		if owner != actor || !slices.Contains(ids, parent) {
			continue
		}
		if len(keys) == recordFenceBatch {
			return ErrDesktopAckSelection
		}
		if err := a.owner.reserve(ctx, uint64(len(id))*4+512); err != nil {
			return err
		}
		keys = append(keys, id)
	}
	if err := rows.Err(); err != nil || len(keys) == 0 {
		return err
	}
	// Several deliveries can share a parent. Lock the complete set in
	// one statement so the database orders every key by its primary index.
	slices.Sort(keys)
	locked := make(map[string]lockedContentRow, len(keys))
	if err := lockChanged(ctx, a.tx, a.workspace, "delivery", "", keys, nil, locked, a.owner); err != nil {
		return err
	}
	now := time.Now().UTC()
	for _, id := range keys {
		row := locked[id]
		if !row.exists {
			continue
		}
		var d domain.NotificationDelivery
		if err := json.Unmarshal(row.raw, &d); err != nil {
			return err
		}
		if d.ID != id {
			return ErrDesktopAckSelection
		}
		if d.RecipientID != actor || d.Channel != "desktop" || !slices.Contains(ids, d.NotificationID) {
			continue
		}
		d.Status, d.AcknowledgedAt, d.DeliveredAt, d.UpdatedAt = "delivered", &now, &now, now
		if err := writeContentRecord(ctx, a.tx, a.workspace, "delivery", "", d, row); err != nil {
			return err
		}
	}
	return nil
}
