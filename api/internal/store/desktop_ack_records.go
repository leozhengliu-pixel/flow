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
	if field, _ := metadataAggregatePrefixField(actor.ID); field != "users" || !s.SmallRecordWritesEnabled() {
		return ErrMetadataFieldInline
	}
	err := s.smallRecordWrite(ctx, workspace, false, func(ctx context.Context, a *smallRecordAttempt) error {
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
		expiry, err := lockEditorSessionExpiry(ctx, a.tx, session, actor.ID)
		if err != nil {
			return err
		}
		a.tx.familyDeadline = auth.deadline
		if expiry.Before(auth.deadline) || auth.deadline.IsZero() {
			a.tx.familyDeadline = expiry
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
		before, err := a.desktopAckUser(ctx, actor.ID)
		if err != nil {
			return err
		}
		payload, release, err := s.encodeMetadataMutationPayload(ctx, input)
		if err != nil {
			return err
		}
		defer release()
		webhook := false
		if s.webhookConfigured() && !resourceWireEqual(before, actor) {
			webhook, err = a.receiverDecision(ctx, true)
			if err != nil {
				return err
			}
		}
		const eventType = "notification.desktop_acknowledged"
		outputs, err := s.prepareMetadataAggregateResolvedOutputs(ctx, func(prior bool) (metadataAggregateNode, error) {
			if prior {
				return metadataAggregateNativeNode{reflect.ValueOf(before)}, nil
			}
			return metadataAggregateNativeNode{reflect.ValueOf(actor)}, nil
		}, actor.ID, webhook, payload, eventType, true)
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
		event := domain.DomainEvent{ID: idgen.New("evt_"), Type: eventType, AggregateID: actor.ID, Payload: payload, PreviousValues: outputs.PreviousValues, CreatedAt: time.Now().UTC()}
		previous, err := storedEventPreviousValuesOwned(ctx, a.owner, a.tx, workspace, eventType, actor.ID, event.PreviousValues)
		if err != nil {
			return err
		}
		if err := a.insertEvent(ctx, event, previous); err != nil {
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
func (a *smallRecordAttempt) desktopAckUser(ctx context.Context, id string) (domain.User, error) {
	var user domain.User
	var workspaceID string
	var split int
	conditions := []string{
		"EXISTS (SELECT 1 FROM issue_records_migrations WHERE workspace_key=?)",
		a.store.jsonText("data", metadataCollectionsKey+".users") + "='array'",
		journalNoInlineArraySQL(a.tx.dialect, "data", "users"),
	}
	for _, field := range []string{"issues", "activities", "comments", "notifications", "notificationDeliveries"} {
		conditions = append(conditions, a.store.jsonText("data", field)+" IS NULL")
	}
	query := "SELECT workspace_id,CASE WHEN " + strings.Join(conditions, " AND ") + " THEN 1 ELSE 0 END FROM workspace_states WHERE workspace_key=?" + a.shareLock
	err := a.tx.QueryRowContext(ctx, query, a.workspace, a.workspace).Scan(&workspaceID, &split)
	if errors.Is(err, sql.ErrNoRows) || err == nil && workspaceID != a.base.workspaceID {
		return user, ErrResourceAccessChanged
	}
	if err != nil {
		return user, err
	}
	if split == 0 {
		return user, ErrMetadataFieldInline
	}
	row, err := readLabelCascadeRow(ctx, a.tx, a.workspace, metadataRecordKey{"users", id}, a.shareLock, a.owner)
	if errors.Is(err, sql.ErrNoRows) {
		return user, ErrMetadataFieldInline
	}
	if err != nil {
		return user, err
	}
	if err := unmarshalMetadataRecord(row.data, &user); err != nil {
		return user, err
	}
	if user.ID != id || user.Deleted {
		return user, ErrAuthForbidden
	}
	return user, nil
}

func (a *smallRecordAttempt) writeDesktopDeliveries(ctx context.Context, actor string, ids []string) error {
	selected := map[string]bool{}
	candidates := map[string]bool{}
	for _, id := range ids {
		if !selected[id] {
			if err := a.owner.reserve(ctx, uint64(len(id))+256); err != nil {
				return err
			}
			selected[id] = true
		}
	}
	for part := range slices.Chunk(sortedKeys(selected), recordFenceBatch) {
		if err := a.desktopDeliveryIDs(ctx, actor, part, candidates); err != nil {
			return err
		}
	}
	// Acquire the complete set in primary key order before any version
	// changes. A parent can have several desktop deliveries for this user.
	keys := sortedKeys(candidates)
	locked := make(map[string]lockedContentRow, len(keys))
	for part := range slices.Chunk(keys, recordFenceBatch) {
		if err := lockChanged(ctx, a.tx, a.workspace, "delivery", "", part, nil, locked, a.owner); err != nil {
			return err
		}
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
		if d.ID != id || d.RecipientID != actor || d.Channel != "desktop" || !selected[d.NotificationID] {
			continue
		}
		d.Status, d.AcknowledgedAt, d.DeliveredAt, d.UpdatedAt = "delivered", &now, &now, now
		if err := writeContentRecord(ctx, a.tx, a.workspace, "delivery", "", d, row); err != nil {
			return err
		}
	}
	return nil
}

func (a *smallRecordAttempt) desktopDeliveryIDs(ctx context.Context, actor string, parents []string, ids map[string]bool) error {
	predicate, args := bindList("parent_id", parents)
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
	for rows.Next() {
		var id, parent, owner string
		if err := rows.Scan(&id, &parent, &owner); err != nil {
			return err
		}
		if owner != actor || !slices.Contains(parents, parent) {
			continue
		}
		if err := a.owner.reserve(ctx, uint64(len(id))*4+512); err != nil {
			return err
		}
		ids[id] = true
	}
	return rows.Err()
}
