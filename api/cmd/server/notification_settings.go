package main

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"net/url"
	"slices"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func notificationUrgent(data *domain.Bootstrap, notification domain.Notification) bool {
	issue, err := issueByID(data, notification.IssueID)
	if err != nil || issue.Assignee == nil || issue.Assignee.ID != notification.RecipientID {
		return false
	}
	if issue.Priority == 1 {
		return true
	}
	for _, sla := range data.IssueSLAs {
		if sla.IssueID == issue.ID && sla.Status == "breached" {
			return true
		}
	}
	return false
}

func notificationDigestDue(data *domain.Bootstrap, notification domain.Notification, preferences domain.NotificationPreferences) time.Time {
	due := notification.UpdatedAt.Add(time.Hour)
	if !preferences.DelayLowPriority {
		return due
	}
	zone := time.UTC
	if issue, err := issueByID(data, notification.IssueID); err == nil {
		if location, err := time.LoadLocation(data.TeamSettings[issue.Team.ID].Timezone); err == nil {
			zone = location
		}
	}
	local := due.In(zone)
	if local.Hour() >= 18 {
		local = time.Date(local.Year(), local.Month(), local.Day()+1, 9, 0, 0, 0, zone)
	}
	if local.Hour() < 9 {
		local = time.Date(local.Year(), local.Month(), local.Day(), 9, 0, 0, 0, zone)
	}
	for local.Weekday() == time.Saturday || local.Weekday() == time.Sunday {
		local = local.AddDate(0, 0, 1)
	}
	return local.UTC()
}

func (s *server) dispatchNotificationDigests(ctx context.Context, workspace string, now time.Time) {
	if s.mailer == nil {
		return
	}
	selection := store.NotificationDeliverySelection{Channel: "email", Statuses: []string{"digest"}}
	var data domain.Bootstrap
	var unread map[string]bool
	var err error
	if s.store.BoundedMetadataEnabled() {
		selection.ScheduleMail = true
		read, readErr := s.store.BeginNotificationDeliveryContextRead(ctx, workspace, selection, now)
		if readErr != nil {
			return
		}
		defer read.Close()
		ctx = store.WithDeliveryWorkspace(ctx, read.WorkspaceID)
		data, unread = read.Data, read.Unread
	} else {
		data, err = s.store.NotificationDeliverySnapshot(ctx, workspace, selection, now)
		ctx = store.WithDeliveryWorkspace(ctx, data.Workspace.ID)
		if err != nil {
			return
		}
	}
	byUser := map[string][]domain.NotificationDelivery{}
	for _, delivery := range data.NotificationDeliveries {
		if delivery.Channel == "email" && (delivery.NextAttemptAt == nil || !delivery.NextAttemptAt.After(now)) {
			byUser[delivery.RecipientID] = append(byUser[delivery.RecipientID], delivery)
		}
	}
	ctx, endRound := s.store.WithRoundPolicy(ctx, workspace)
	defer endRound()
	for userID, deliveries := range byUser {
		recipient := userByID(&data, userID)
		claimed := []domain.NotificationDelivery{}
		for _, delivery := range deliveries {
			ok := false
			err := s.store.MutateNotificationDelivery(ctx, workspace, delivery.ID, func(current *domain.NotificationDelivery) error {
				if current.Channel == "email" && current.Status == "digest" && current.UpdatedAt.Equal(delivery.UpdatedAt) &&
					(current.NextAttemptAt == nil || !current.NextAttemptAt.After(now)) {
					claimNotificationMail(current)
					delivery, ok = *current, true
					return nil
				}
				return store.ErrNoMutation
			})
			if err == nil && ok {
				claimed = append(claimed, delivery)
			}
		}
		if len(claimed) == 0 {
			continue
		}
		if recipient == nil {
			s.finishNotificationDigest(ctx, workspace, claimed, errors.New("notification recipient is unavailable"))
			continue
		}
		// The recipient may have lost sources since their notices were queued.
		notifications := make([]domain.Notification, 0, len(claimed))
		waiting := []domain.NotificationDelivery{}
		claimed = slices.DeleteFunc(claimed, func(delivery domain.NotificationDelivery) bool {
			if unread[delivery.NotificationID] {
				waiting = append(waiting, delivery)
				return true
			}
			return false
		})
		s.finishNotificationDigest(ctx, workspace, waiting, errors.New("notification could not be read"))
		if len(claimed) == 0 {
			continue
		}
		for _, delivery := range claimed {
			if index := slices.IndexFunc(data.Notifications, func(item domain.Notification) bool { return item.ID == delivery.NotificationID }); index >= 0 {
				notifications = append(notifications, data.Notifications[index])
			}
		}
		deliverable, accessErr := s.deliverableNotifications(ctx, workspace, userID, notifications, data.Issues...)
		if accessErr != nil {
			s.finishNotificationDigest(ctx, workspace, claimed, accessErr)
			continue
		}
		items := make([]notificationEmailItem, 0, len(claimed))
		sendable := make([]domain.NotificationDelivery, 0, len(claimed))
		for _, delivery := range claimed {
			index := slices.IndexFunc(notifications, func(item domain.Notification) bool { return item.ID == delivery.NotificationID })
			// Nothing is left to say about a notification that is gone.
			if index < 0 {
				s.dropNotificationDelivery(ctx, workspace, delivery)
				continue
			}
			notification := notifications[index]
			if !deliverable[notification.ID] {
				s.dropNotificationDelivery(ctx, workspace, delivery)
				continue
			}
			item, itemErr := s.notificationEmailItem(&data, workspace, notification)
			if itemErr != nil {
				if notification.ReviewID != "" {
					s.finishNotificationDigest(ctx, workspace, []domain.NotificationDelivery{delivery}, itemErr)
					continue
				}
				item = notificationEmailItem{Title: notification.Type, URL: notificationOwnPage(s.mailer.appURL+"/"+url.PathEscape(workspace), notification), Icon: item.Icon, Line: inviterDisplayName(notification.Actor)}
			}
			sendable = append(sendable, delivery)
			items = append(items, item)
		}
		if len(sendable) == 0 {
			continue
		}
		live, err := s.store.CurrentNotificationMailClaims(ctx, workspace, sendable)
		if err == nil {
			items = liveDigestItems(sendable, items, slices.Values(live))
		}
		if err == nil && len(items) > 0 {
			err = s.sendNotificationEmail(ctx, sendable[0].UpdatedAt, recipient.Email, workspace, fmt.Sprintf("Flow: %d notifications", len(items)), items, data.WorkspaceSettings.HIPAACompliance)
		}
		s.finishNotificationDigest(ctx, workspace, sendable, err)
	}
}

func liveDigestItems(sendable []domain.NotificationDelivery, items []notificationEmailItem, live iter.Seq[string]) []notificationEmailItem {
	ids := make(map[string]bool, len(sendable))
	for id := range live {
		ids[id] = true
	}
	kept := items[:0]
	for i, d := range sendable {
		if !ids[d.ID] {
			sendable[i].Status = "failed"
			continue
		}
		kept = append(kept, items[i])
	}
	return kept
}

func (s *server) finishNotificationDigest(ctx context.Context, workspace string, deliveries []domain.NotificationDelivery, deliveryErr error) {
	for _, delivery := range deliveries {
		persistCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		_ = s.store.MutateNotificationDelivery(persistCtx, workspace, delivery.ID, func(current *domain.NotificationDelivery) error {
			if current.Status != "delivering" || !current.UpdatedAt.Equal(delivery.UpdatedAt) {
				return store.ErrNoMutation
			}
			now := time.Now().UTC()
			if delivery.Status == "failed" {
				current.Status, current.Error, current.NextAttemptAt, current.UpdatedAt = "failed", errNotificationNoAccess, nil, now
				return nil
			}
			current.Attempts++
			current.UpdatedAt = now
			if deliveryErr == nil {
				current.Status = "delivered"
				current.DeliveredAt = &now
				current.NextAttemptAt = nil
				current.Error = ""
			} else if current.Error = deliveryErr.Error(); mailNeedsManualRetry(deliveryErr) || notificationAccessExhausted(deliveryErr, current.Attempts) ||
				errors.Is(deliveryErr, errReviewUnavailable) && current.Attempts >= notificationAccessAttempts {
				current.Status, current.NextAttemptAt = "failed", nil
			} else {
				current.Status = "digest"
				retry := now.Add(time.Duration(1<<min(current.Attempts, 6)) * time.Minute)
				current.NextAttemptAt = &retry
			}
			return nil
		})
		cancel()
	}
}
