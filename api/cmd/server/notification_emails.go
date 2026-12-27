package main

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"flow/api/internal/domain"
)

// notificationEmailItem is one inbox notification in an email: Title links to its source and Line says what
// happened, next to the actor's avatar (Icon).
type notificationEmailItem struct {
	Title, URL, Icon, Line string
}

// notificationEmailItem describes notification for email, or false when its source no longer exists.
func (s *server) notificationEmailItem(data *domain.Bootstrap, key string, notification domain.Notification) (notificationEmailItem, error) {
	item, err := notificationSummary(data, s.mailer.appURL+"/"+url.PathEscape(key), notification)
	item.Icon = s.mailer.notificationIcon(notification.Actor)
	return item, err
}

var errReviewUnavailable = errors.New("review is unavailable")

// notificationSummary is a notification's linked title and line, shared by
// email and personal chat messages. root is the workspace's app URL.
func notificationSummary(data *domain.Bootstrap, root string, notification domain.Notification) (notificationEmailItem, error) {
	item := notificationEmailItem{}
	actor := inviterDisplayName(notification.Actor)
	switch {
	case notification.ReviewID != "":
		review, err := reviewByID(*data, notification.ReviewID)
		if err != nil {
			return item, errReviewUnavailable
		}
		item.Title, item.URL, item.Line = review.Title, root+"/review/"+url.PathEscape(review.SlugID), actor+" updated the review"
	case notification.Title != "" && notification.IssueID == "":
		// Pulse summaries, update activity and agent runs carry their own title and text.
		item.Title, item.URL, item.Line = notification.Title, notificationOwnPage(root, notification), notification.Text
		if item.Line == "" {
			item.Line = "Open Flow to read it."
		}
	default:
		issue, err := issueByID(data, notification.IssueID)
		if err != nil || issue == nil {
			return item, fmt.Errorf("notification source is unavailable")
		}
		item.Title, item.URL = issue.Identifier+" "+issue.Title, notificationIssueURL(root, issue.Identifier, notification)
		switch notification.Type {
		case "assignment":
			item.Line = actor + " assigned the issue to you"
		case "mention":
			item.Line = actor + " mentioned you"
		case "comment":
			item.Line = actor + " commented on the issue"
		default:
			item.Line = actor + " updated " + issue.Identifier
		}
	}
	return item, nil
}

func notificationIssueURL(root, identifier string, notice domain.Notification) string {
	page := root + "/issue/" + url.PathEscape(identifier)
	if notice.CommentID != "" {
		return page + "#comment-" + url.PathEscape(notice.CommentID)
	}
	if notice.Type == agentReplyNotificationType && notice.SourceType == "agentSession" && notice.SourceID != "" {
		return page + "#comment-" + url.PathEscape(notice.SourceID)
	}
	if notice.ActivityID != "" {
		return page + "#activity-" + url.PathEscape(notice.ActivityID)
	}
	return page
}

// notificationOwnPage is where a notification with its own title leads.
func notificationOwnPage(root string, notification domain.Notification) string {
	if projectUpdateReminder(notification) {
		return root + "/project/" + url.PathEscape(notification.ProjectID) + "/overview"
	}
	if notification.ID != "" {
		return root + "/inbox?notification=" + url.QueryEscape(notification.ID)
	}
	return root + "/inbox"
}

// notificationIcon is the avatar shown beside a notification: the actor's picture when it is a public image,
// Flow's mark for Flow itself, agents and apps, and none otherwise.
func (m *smtpMailer) notificationIcon(actor domain.User) string {
	if strings.HasPrefix(actor.AvatarURL, "https://") {
		return actor.AvatarURL
	}
	if actor.ID == "" || actor.App || actor.BuiltinAgent {
		return m.emailAsset("flow-mark-128.png")
	}
	return ""
}

// notificationMessage is the unread-notification email: "You have an unread notification on Flow.", each
// notification as a linked title and a line, "Open your Inbox", and Unsubscribe to the email notification settings.
// hidden leaves out every notification's content (sensitive data protection).
func (m *smtpMailer) notificationMessage(to, key, subject string, items []notificationEmailItem, hidden bool) (mailMessage, error) {
	root := m.appURL + "/" + url.PathEscape(key)
	inbox, settings := root+"/inbox", root+"/settings/account/notifications/email"
	heading := "You have an unread notification on Flow."
	summary := "You have 1 unread notification on Flow."
	if len(items) != 1 {
		heading = fmt.Sprintf("You have %d unread notifications on Flow.", len(items))
		summary = heading
	}
	if hidden {
		subject = "Flow notification"
	}
	var text strings.Builder
	text.WriteString(summary + "\n\n")
	blocks := []emailBlock{{Kind: "hr"}}
	if !hidden {
		for _, item := range items {
			fmt.Fprintf(&text, "%s\n%s\n%s\n\n", headerText(item.Title), headerText(item.Line), item.URL)
			blocks = append(blocks, emailBlock{Kind: "notice", Label: item.Title, URL: item.URL, Icon: item.Icon, HTML: emailHTML("%s", item.Line)})
		}
	}
	text.WriteString("Open your Inbox: " + inbox + "\n\nUnsubscribe from these emails: " + settings + "\n")
	blocks = append(blocks, emailBlock{Kind: "button", Label: "Open your Inbox", URL: inbox})
	html, err := m.renderEmail(emailLayout{Title: subject, Preheader: summary, Heading: emailHTML("%s", heading), Blocks: blocks, Unsubscribe: settings})
	if err != nil {
		return mailMessage{}, err
	}
	return mailMessage{To: to, Subject: headerText(subject), Text: text.String(), HTML: html, ListUnsubscribe: settings}, nil
}

func (s *server) sendNotificationEmail(ctx context.Context, claimedAt time.Time, to, key, subject string, items []notificationEmailItem, installedHidden bool) error {
	// Include preparation time so even the first claim in a digest has
	// time to save its result before the one-minute recovery check.
	ctx, cancel := context.WithDeadline(ctx, claimedAt.Add(smtpTimeout))
	defer cancel()
	hidden, err := s.store.NotificationEmailContentHidden(ctx, key, installedHidden)
	if err != nil {
		return &notificationAccessError{err}
	}
	message, err := s.mailer.notificationMessage(to, key, subject, items, hidden)
	if err != nil {
		return err
	}
	return s.mailer.deliver(ctx, message)
}
