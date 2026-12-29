package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/url"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// Personal chat notifications. A member who linked their Lark or Feishu
// account and turned on personal notifications (NotificationPreferences.Chat,
// with the same per-type choices as email and desktop) receives them as a
// direct message from the app's bot. Each notification gets a "chat"
// delivery, which the delivery scheduler hands to the chat outbox (kind
// "personal"): the outbox keeps the platform's rate limit, retries and error
// codes. The message is sent only while the integration is healthy (tenant
// authorized), the account is still linked and its member still active, and
// the member can still open what it links to.

const chatPersonalJobKind = "personal"

// Stable codes a personal chat delivery can end with (delivery.error).
const (
	chatPersonalNotLinked        = "chat_not_linked"
	chatPersonalUnavailable      = "chat_app_unavailable_to_user"
	chatPersonalNoAccess         = "chat_recipient_no_access"
	chatPersonalSharingBlocked   = "chat_sharing_blocked"
	chatPersonalDeliveryFailure  = "chat_delivery_failed"
	chatPersonalUnconfirmed      = "chat_delivery_unconfirmed"
	chatPersonalStateUnavailable = "unavailable"
)

type chatPersonalJob struct {
	WorkspaceID    string `json:"workspaceId,omitempty"`
	DeliveryID     string `json:"deliveryId"`
	NotificationID string `json:"notificationId"`
	UserID         string `json:"userId"`
	OpenID         string `json:"openId"`
	// Older jobs have no link timestamp.
	AuthenticatedAt time.Time `json:"authenticatedAt,omitzero"`
}

// chatPersonalProviders lists the providers to try, the deployment's chat
// platform first.
func chatPersonalProviders() []string {
	if chatPlatform() == "lark" {
		return []string{"lark", "feishu"}
	}
	return []string{"feishu", "lark"}
}

// dispatchChatNotifications hands pending personal chat deliveries to the
// chat outbox.
func (s *server) dispatchChatNotifications(ctx context.Context, key string) {
	now := time.Now().UTC()
	for _, status := range []string{"delivering", "pending"} {
		selection := store.NotificationDeliverySelection{Channel: "chat", Statuses: []string{status}}
		if status == "delivering" {
			selection.Limit = 64
		}
		var pending domain.Bootstrap
		var read *store.DueNotificationDeliveryRead
		var err error
		if s.store.BoundedMetadataEnabled() {
			read, err = s.store.BeginDueNotificationDeliveryRead(ctx, key, selection, now)
			if err != nil {
				continue
			}
			ctx = store.WithDeliveryWorkspace(ctx, read.WorkspaceID)
			pending.NotificationDeliveries = read.Deliveries
		} else {
			pending, err = s.store.NotificationDeliveries(ctx, key, selection, now)
			ctx = store.WithDeliveryWorkspace(ctx, pending.Workspace.ID)
			if err != nil {
				continue
			}
		}
		for _, d := range pending.NotificationDeliveries {
			if ctx.Err() != nil {
				break
			}
			if status == "delivering" {
				s.recoverChatPersonalDelivery(ctx, key, d, now)
			} else {
				s.queueChatPersonalNotification(ctx, key, d)
			}
		}
		read.Close()
	}
}

// Match jobs by primary key. Older claims were keyed only by connection and
// delivery, so a completed job may describe a previous occurrence.
func (s *server) personalChatJobStatus(ctx context.Context, key string, d domain.NotificationDelivery) (string, error) {
	status, err := s.store.PersonalChatJobStatus(ctx, key, store.PersonalChatJobID(d.ID, d.UpdatedAt))
	if !errors.Is(err, sql.ErrNoRows) {
		return status, err
	}
	for _, provider := range chatPersonalProviders() {
		record, err := s.store.ChatIntegration(ctx, key, provider)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return "", err
		}
		status, err = s.store.PersonalChatJobStatus(ctx, key, "chat_job_"+chatKey(record.ConnectionID, d.ID))
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return "", err
		}
		if status == "pending" || status == "processing" {
			return status, nil
		}
	}
	return "", nil
}

func (s *server) recoverChatPersonalDelivery(ctx context.Context, key string, d domain.NotificationDelivery, now time.Time) {
	status, err := s.personalChatJobStatus(ctx, key, d)
	if err != nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
	}
	_ = s.store.MutateNotificationDelivery(ctx, key, d.ID, func(current *domain.NotificationDelivery) error {
		if current.Status != "delivering" || !current.UpdatedAt.Equal(d.UpdatedAt) {
			return store.ErrNoMutation
		}
		if err != nil || status == "pending" || status == "processing" || status == "" && now.Before(d.UpdatedAt.Add(time.Minute)) {
			// Move live claims behind the rest of the recovery page. Keep the
			// claim timestamp unchanged for the worker.
			later := now.Add(time.Minute)
			current.NextAttemptAt = &later
			return nil
		}
		// A worker that lost its final lease may already have sent the message.
		return endPersonalNotice(current, "failed", chatPersonalUnconfirmed)
	})
}

func (s *server) queueChatPersonalNotification(ctx context.Context, key string, delivery domain.NotificationDelivery) {
	code := chatPersonalNotLinked
	lookupFailed := false
	for _, provider := range chatPersonalProviders() {
		record, err := s.store.ChatIntegration(ctx, key, provider)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			lookupFailed = true
			continue
		}
		identity, err := s.store.ChatIdentityForUser(ctx, record.WorkspaceKey, record.ConnectionID, delivery.RecipientID)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			lookupFailed = true
			continue
		}
		if !record.Connected {
			code = chatErrorCode(chatTenantRefusal(record))
			continue
		}
		at := time.Now().UTC()
		id := store.PersonalChatJobID(delivery.ID, at)
		raw, _ := json.Marshal(chatPersonalJob{WorkspaceID: store.DeliveryWorkspaceID(ctx), DeliveryID: delivery.ID, NotificationID: delivery.NotificationID, UserID: delivery.RecipientID, OpenID: identity.OpenID, AuthenticatedAt: identity.AuthenticatedAt})
		job := domain.ChatJob{ID: id, WorkspaceKey: key, ConnectionID: record.ConnectionID, Kind: chatPersonalJobKind, DedupKey: id, Payload: raw, RunAt: at}
		if err := s.store.ClaimPersonalChatDelivery(ctx, delivery, job); err != nil && !errors.Is(err, store.ErrNoMutation) {
			log.Printf("Chat personal notification workspace=%s: %v", key, err)
		}
		return
	}
	_ = s.store.MutateNotificationDelivery(ctx, key, delivery.ID, func(current *domain.NotificationDelivery) error {
		if current.Status != "pending" || !current.UpdatedAt.Equal(delivery.UpdatedAt) {
			return store.ErrNoMutation
		}
		if lookupFailed {
			now := time.Now().UTC()
			if current.NextAttemptAt == nil {
				current.UpdatedAt = now
			}
			until := current.UpdatedAt.Add(time.Hour)
			if !now.Before(until) {
				return endPersonalNotice(current, "failed", "chat_account_lookup_failed")
			}
			next := now.Add(time.Minute)
			if next.After(until) {
				next = until
			}
			current.NextAttemptAt = &next
			return nil
		}
		return endPersonalNotice(current, "failed", code)
	})
}

func endPersonalNotice(item *domain.NotificationDelivery, status, code string) error {
	now := time.Now().UTC()
	item.Attempts++
	item.Status, item.Error, item.UpdatedAt = status, code, now
	item.NextAttemptAt, item.DeliveredAt = nil, nil
	if status == "delivered" {
		item.DeliveredAt = &now
	}
	return nil
}

// endChatPersonalDelivery fails the delivery of a job that is not tried again.
func (s *server) endChatPersonalDelivery(ctx context.Context, job domain.ChatJob, platform *chatPlatformError) {
	var payload chatPersonalJob
	if json.Unmarshal(job.Payload, &payload) == nil && payload.DeliveryID != "" {
		code := chatPersonalDeliveryFailure
		if platform != nil && (platform.SendTimedOut || platform.WindowExpired) || chatErrorCode("Chat delivery: "+job.LastError) == chatPersonalUnconfirmed {
			code = chatPersonalUnconfirmed
		}
		s.finishChatPersonalDelivery(ctx, job, payload.DeliveryID, "failed", code)
	}
}

func (s *server) finishChatPersonalDelivery(ctx context.Context, job domain.ChatJob, id, status, code string) {
	persistCtx, cancel := chatFinishContext(ctx)
	defer cancel()
	finish := func(item *domain.NotificationDelivery) error {
		if item.Status != "delivering" {
			return store.ErrNoMutation
		}
		return endPersonalNotice(item, status, code)
	}
	var err error
	if job.ID == "" {
		err = s.store.MutateNotificationDelivery(persistCtx, job.WorkspaceKey, id, finish)
	} else {
		err = s.store.WithPersonalChatDelivery(persistCtx, job, id, job.DedupKey == chatKey(job.ConnectionID, id), finish)
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) && !errors.Is(err, store.ErrNoMutation) {
		log.Printf("Chat personal notification workspace=%s delivery=%s: %v", job.WorkspaceKey, id, err)
	}
}

// chatJobFinal reports whether a failed chat job is not retried.
func chatJobFinal(err error, job domain.ChatJob) bool {
	var permanent chatPermanentError
	var platform *chatPlatformError
	// An internal operation over its response limit or with an unreadable
	// answer, and a Flow refusal (4xx), fail the same way every time.
	var operation *chatOperationError
	var refusal *chatMutationError
	return errors.As(err, &permanent) || accessRefused(err) || errors.As(err, &platform) && !platform.Retryable || errors.As(err, &operation) || errors.As(err, &refusal) && refusal.Status >= 400 && refusal.Status < 500 || job.Attempts >= 8
}

// chatUnavailableToUser: the platform refuses to message this account because
// the app is not available to it (Lark and Feishu code 230013, "Bot has NO
// availability to this user").
func chatUnavailableToUser(err error) bool {
	var platform *chatPlatformError
	return errors.As(err, &platform) && platform.Code == 230013
}

func (s *server) processChatPersonalNotification(ctx context.Context, record domain.ChatIntegrationRecord, job domain.ChatJob) error {
	if s.store.BoundedMetadataEnabled() {
		var close func()
		ctx, close = beginMetadataOutputReads(ctx)
		defer close()
	}
	var payload chatPersonalJob
	if json.Unmarshal(job.Payload, &payload) != nil || payload.DeliveryID == "" {
		return chatInvalid("invalid stored personal notification")
	}
	job.WorkspaceKey = record.WorkspaceKey
	fail := func(code string) error {
		if chatErrorCode("Chat delivery: "+job.LastError) == chatPersonalUnconfirmed {
			return &chatPlatformError{SendTimedOut: true}
		}
		s.finishChatPersonalDelivery(ctx, job, payload.DeliveryID, "failed", code)
		return nil
	}
	if !record.Connected {
		return fail(chatErrorCode(chatTenantRefusal(record)))
	}
	// Unlinking (or linking another account) stops delivery.
	identity, err := s.store.ChatIdentityForUser(ctx, record.WorkspaceKey, record.ConnectionID, payload.UserID)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (identity.UserID != payload.UserID || identity.OpenID != payload.OpenID || identity.TenantKey != record.TenantKey ||
		!payload.AuthenticatedAt.IsZero() && !identity.AuthenticatedAt.Equal(payload.AuthenticatedAt)) {
		return fail(chatPersonalNotLinked)
	}
	if err != nil {
		return err
	}
	item, code, err := s.chatPersonalNotificationItem(ctx, record, payload)
	if err != nil {
		return err
	}
	if code != "" {
		return fail(code)
	}
	card, actions, err := s.chatPersonalNotificationCard(ctx, record, identity, payload, item, job)
	if err != nil {
		return err
	}
	progress, _ := ctx.Value(chatDeliveryProgressKey{}).(*chatDeliveryProgress)
	if progress == nil {
		progress = &chatDeliveryProgress{}
		ctx = context.WithValue(ctx, chatDeliveryProgressKey{}, progress)
	}
	unlinked := errors.New(chatPersonalNotLinked)
	progress.beforeSend = func(ctx context.Context) error {
		if job.ID != "" {
			if err := s.store.WithPersonalChatDelivery(ctx, job, payload.DeliveryID, job.DedupKey == chatKey(job.ConnectionID, payload.DeliveryID), nil); err != nil {
				return err
			}
		}
		app, err := s.store.ChatIntegration(ctx, record.WorkspaceKey, record.Provider)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if !app.Connected || app.ConnectionID != record.ConnectionID || app.AppID != record.AppID || app.TenantKey != record.TenantKey {
			return unlinked
		}
		current, err := s.store.ChatIdentityForUser(ctx, record.WorkspaceKey, record.ConnectionID, payload.UserID)
		if errors.Is(err, sql.ErrNoRows) || err == nil && (current.UserID != identity.UserID || current.OpenID != identity.OpenID || current.TenantKey != identity.TenantKey || !current.AuthenticatedAt.Equal(identity.AuthenticatedAt)) {
			return unlinked
		}
		return err
	}
	content, _ := json.Marshal(card)
	var result chatMessageResult
	err = s.chatWorkflowRequest(ctx, record, http.MethodPost, "/open-apis/im/v1/messages?receive_id_type=open_id", map[string]any{"receive_id": identity.OpenID, "msg_type": "interactive", "content": string(content), "uuid": chatKey(job.DedupKey, "personal")[:32]}, &result)
	if errors.Is(err, unlinked) {
		return fail(chatPersonalNotLinked)
	}
	if errors.Is(err, store.ErrNoMutation) {
		return nil
	}
	if chatUnavailableToUser(err) {
		// The member's own state, not the connection's: shown on their
		// notification settings row.
		s.setChatPersonalDeliveryState(ctx, record, identity, chatPersonalStateUnavailable)
		return fail(chatPersonalUnavailable)
	}
	if err != nil {
		return err
	}
	if err := s.chatAttachPersonalActions(ctx, actions, result); err != nil {
		log.Printf("Chat personal card controls could not be attached for job %s", job.ID)
	}
	s.setChatPersonalDeliveryState(ctx, record, identity, "")
	// A reply to the card comments on its issue (chat_dm_agent.go).
	s.rememberChatNotificationCard(ctx, record, identity, payload.NotificationID, result.Data.MessageID)
	s.finishChatPersonalDelivery(ctx, job, payload.DeliveryID, "delivered", "")
	return nil
}

func (s *server) setChatPersonalDeliveryState(ctx context.Context, record domain.ChatIntegrationRecord, identity domain.ChatIdentity, state string) {
	if identity.PersonalDelivery == state {
		return
	}
	if err := s.store.UpdateChatPersonalDelivery(ctx, record.WorkspaceKey, record.ConnectionID, identity, state); err != nil {
		log.Printf("Chat personal notification workspace=%s: %v", record.WorkspaceKey, err)
	}
}

// chatPersonalNotificationItem is the message for the notification, or the
// code of why it is not sent: the member is no longer active, can no longer
// open the issue, or the workspace keeps content away from chat applications.
func (s *server) chatPersonalNotificationItem(ctx context.Context, record domain.ChatIntegrationRecord, payload chatPersonalJob) (notificationEmailItem, string, error) {
	var data domain.Bootstrap
	var display *store.ChatDisplayRead
	var ok bool
	if s.store.BoundedMetadataEnabled() {
		var found bool
		var err error
		display, found, err = s.store.BeginChatDisplayRead(ctx, record.WorkspaceKey, store.ChatDisplayRequest{Directory: true, UserID: payload.UserID})
		if err != nil {
			return notificationEmailItem{}, "", err
		}
		if !found {
			return notificationEmailItem{}, "", chatInvalid("workspace unavailable")
		}
		if err := display.TransferOutput(ctx); err != nil {
			return notificationEmailItem{}, "", err
		}
		data, ok = display.Data, true
	} else {
		data, ok = s.store.WorkspaceMetadata(record.WorkspaceKey)
	}
	if !ok {
		return notificationEmailItem{}, "", chatInvalid("workspace unavailable")
	}
	if data.WorkspaceSettings.HIPAACompliance {
		return notificationEmailItem{}, chatPersonalSharingBlocked, nil
	}
	// Leaving the workspace, or a deactivated account, stops delivery.
	user, err := s.store.UserByID(ctx, payload.UserID)
	if errors.Is(err, sql.ErrNoRows) || err == nil && !user.Active {
		return notificationEmailItem{}, chatPersonalNoAccess, nil
	}
	if err != nil {
		return notificationEmailItem{}, "", err
	}
	notification, err := s.store.NotificationRecord(ctx, record.WorkspaceKey, payload.UserID, payload.NotificationID)
	if errors.Is(err, sql.ErrNoRows) {
		return notificationEmailItem{}, chatPersonalNoAccess, nil
	}
	if err != nil {
		return notificationEmailItem{}, "", err
	}
	judged := []domain.Notification{notification}
	deliverable, err := s.deliverableNotifications(ctx, record.WorkspaceKey, payload.UserID, judged)
	if err != nil {
		return notificationEmailItem{}, "", err
	}
	if !deliverable[notification.ID] {
		return notificationEmailItem{}, chatPersonalNoAccess, nil
	}
	notification = judged[0]
	if display != nil && notification.ReviewID != "" {
		if err := display.LoadReview(ctx, notification.ReviewID); err != nil {
			return notificationEmailItem{}, "", err
		}
		data.Reviews = display.Data.Reviews
	}
	if notification.IssueID != "" && notification.ReviewID == "" {
		issue, err := s.store.IssueRecord(ctx, record.WorkspaceKey, notification.IssueID)
		if errors.Is(err, sql.ErrNoRows) {
			return notificationEmailItem{}, chatPersonalNoAccess, nil
		}
		if err != nil {
			return notificationEmailItem{}, "", err
		}
		data.Issues = append(data.Issues, issue)
	}
	language := chatLanguage(data, payload.UserID, record.Provider)
	item, err := chatPersonalSummary(language, data.UserSettings[payload.UserID].Timezone, &data, s.chatAppOrigin()+"/"+url.PathEscape(record.WorkspaceKey), notification)
	if err != nil && notification.ReviewID != "" {
		stored, lookupErr := s.store.ChatReviewStored(ctx, record.WorkspaceKey, notification.ReviewID)
		if stored || lookupErr != nil {
			return item, "", errors.Join(errReviewUnavailable, lookupErr)
		}
	}
	if err != nil {
		return item, chatPersonalNoAccess, nil
	}
	return item, "", nil
}
