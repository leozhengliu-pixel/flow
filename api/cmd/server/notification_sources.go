package main

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// The app's own reminders about project updates. They are stored without a title
// or a text; the inbox writes both itself.
const (
	notificationProjectUpdateOverdue = "projectUpdateReminder"
	notificationProjectUpdateDue     = "projectUpdateDueReminder"
)

// projectUpdateReminderAge is how long such a reminder may wait to be sent: a
// digest of Friday evening leaves on Monday morning.
const projectUpdateReminderAge = 3 * 24 * time.Hour

func projectUpdateReminder(notification domain.Notification) bool {
	return notification.Type == notificationProjectUpdateOverdue || notification.Type == notificationProjectUpdateDue
}

// outdatedProjectUpdateReminder reports a reminder that is no longer worth
// sending: an update answered it, it was removed, or it waited too long.
func outdatedProjectUpdateReminder(notification domain.Notification) bool {
	return projectUpdateReminder(notification) && (notification.ArchivedAt != nil || notification.DeletedAt != nil || time.Since(notification.CreatedAt) > projectUpdateReminderAge)
}

// notificationSources are the projects, initiatives, reviews and webhooks that
// notifications are about.
type notificationSources struct{ projects, initiatives, reviews, webhooks []string }

func (n *notificationSources) add(other notificationSources) {
	n.projects = append(n.projects, other.projects...)
	n.initiatives = append(n.initiatives, other.initiatives...)
	n.reviews = append(n.reviews, other.reviews...)
	n.webhooks = append(n.webhooks, other.webhooks...)
}

// codingSessionSource replaces a coding session by what its thread belongs to,
// and reports whether the person may open a session without such a resource.
// It is the rule of the session's page (codingSessionAnchorAccess), without its
// part for loops: a loop's session never asks for approval.
func (s *server) codingSessionSource(ctx context.Context, workspace, viewerID, role string, notification domain.Notification) (domain.Notification, bool, error) {
	if notification.SourceID == "" {
		return notification, workspaceAdminRole(role), nil
	}
	task, err := s.store.AgentTask(ctx, workspace, notification.SourceID)
	if errors.Is(err, sql.ErrNoRows) {
		return notification, false, nil
	}
	if err != nil {
		return notification, false, err
	}
	switch task.ResourceType {
	case "", "issue":
		notification.IssueID = task.IssueID
		return notification, task.IssueID != "", nil
	case "document":
		notification.SourceType, notification.SourceID = "document", task.ResourceID
		return notification, task.ResourceID != "", nil
	case "project":
		notification.SourceType, notification.SourceID = "project", task.ResourceID
		return notification, task.ResourceID != "", nil
	case codingEnvironmentAnchorResource:
		return notification, workspaceAdminRole(role), nil
	}
	return notification, codingAnchorAccess(domain.User{ID: viewerID}, role, task) == nil, nil
}

// sourcesOf is what a notification without an issue or a document is about.
// known is false when it is about updates but does not say of which projects or
// initiatives. A Pulse summary is about every update it lists, because its text
// names their sources together. The greetings of the workspace name no source.
// TestEveryNotificationSourceHasADeliveryRule lists every kind of source.
func sourcesOf(notification domain.Notification) (sources notificationSources, known bool) {
	if notification.ReviewID != "" {
		sources.reviews = []string{notification.ReviewID}
	}
	if notification.ProjectID != "" {
		sources.projects = []string{notification.ProjectID}
	}
	switch notification.SourceType {
	case "project":
		sources.projects = appendUnique(sources.projects, notification.SourceID)
	case "initiative":
		sources.initiatives = []string{notification.SourceID}
	case "webhook":
		sources.webhooks = []string{notification.SourceID}
	case "projectUpdate", "initiativeUpdate", "pulse":
		if notification.Payload != nil {
			for _, update := range notification.Payload.Updates {
				if update.Kind == "initiative" {
					sources.initiatives = appendUnique(sources.initiatives, update.SourceID)
				} else {
					sources.projects = appendUnique(sources.projects, update.SourceID)
				}
			}
		}
		return sources, len(sources.projects)+len(sources.initiatives) > 0
	}
	return sources, true
}

// notificationSourceRecords are the access headers of those sources. A source
// that is gone has none, and nobody can open it.
type notificationSourceRecords struct {
	projects    map[string]domain.Project
	initiatives map[string]domain.Initiative
	reviews     map[string]domain.CodeReview
	webhooks    map[string]domain.Webhook
}

// readNotificationSources reads each collection at most once.
func (s *server) readNotificationSources(ctx context.Context, workspace string, access store.AccessContext, wanted notificationSources) (notificationSourceRecords, error) {
	records := notificationSourceRecords{projects: map[string]domain.Project{}, initiatives: map[string]domain.Initiative{}, reviews: map[string]domain.CodeReview{}, webhooks: map[string]domain.Webhook{}}
	if len(wanted.projects)+len(wanted.initiatives)+len(wanted.reviews)+len(wanted.webhooks) == 0 {
		return records, nil
	}
	read := func(kind string, ids []string) (domain.Bootstrap, error) {
		if len(ids) == 0 {
			return domain.Bootstrap{}, nil
		}
		headers, err := s.store.BeginRecordsAuthorizationRead(ctx, access, kind, ids)
		if err != nil {
			return domain.Bootstrap{}, err
		}
		defer headers.Close()
		return headers.Data, nil
	}
	if !s.store.BoundedMetadataEnabled() {
		data, found := s.store.WorkspaceMetadata(workspace)
		if !found {
			return records, errors.New("workspace not found")
		}
		read = func(string, []string) (domain.Bootstrap, error) { return data, nil }
	}
	reviews, err := read("reviews", wanted.reviews)
	if err != nil {
		return records, err
	}
	for _, item := range reviews.Reviews {
		if slices.Contains(wanted.reviews, item.ID) {
			records.reviews[item.ID] = item
		}
	}
	webhooks, err := read("webhooks", wanted.webhooks)
	if err != nil {
		return records, err
	}
	for _, item := range webhooks.Webhooks {
		if slices.Contains(wanted.webhooks, item.ID) {
			records.webhooks[item.ID] = item
		}
	}
	initiatives, err := read("initiatives", wanted.initiatives)
	if err != nil {
		return records, err
	}
	projectIDs := slices.Clone(wanted.projects)
	for _, item := range initiatives.Initiatives {
		if slices.Contains(wanted.initiatives, item.ID) {
			records.initiatives[item.ID] = item
			projectIDs = append(projectIDs, item.ProjectIDs...)
		}
	}
	slices.Sort(projectIDs)
	projectIDs = slices.Compact(projectIDs)
	projects, err := read("projects", projectIDs)
	if err != nil {
		return records, err
	}
	for _, item := range projects.Projects {
		if slices.Contains(projectIDs, item.ID) {
			records.projects[item.ID] = item
		}
	}
	return records, nil
}

func (records notificationSourceRecords) projectVisible(access store.AccessContext, id string) bool {
	project, found := records.projects[id]
	return found && access.ProjectVisible(project)
}

func (records notificationSourceRecords) initiativeVisible(access store.AccessContext, id string) bool {
	initiative, found := records.initiatives[id]
	if !found {
		return false
	}
	visible, err := initiativeVisible(access, initiative, func(id string) (bool, error) { return records.projectVisible(access, id), nil })
	return err == nil && visible
}

// readable reports whether every named source is open to the person.
func (records notificationSourceRecords) readable(access store.AccessContext, sources notificationSources, issues map[string]bool) bool {
	for _, id := range sources.projects {
		if !records.projectVisible(access, id) {
			return false
		}
	}
	for _, id := range sources.initiatives {
		if !records.initiativeVisible(access, id) {
			return false
		}
	}
	for _, id := range sources.reviews {
		review, found := records.reviews[id]
		if !found || len(review.IssueIDs) > 0 && !slices.ContainsFunc(review.IssueIDs, func(id string) bool { return issues[id] }) {
			return false
		}
	}
	for _, id := range sources.webhooks {
		if !records.webhookVisible(access, id) {
			return false
		}
	}
	return true
}

func (records notificationSourceRecords) webhookVisible(access store.AccessContext, id string) bool {
	webhook, found := records.webhooks[id]
	return found && webhookOpen(webhook, access.ViewerRole(), access.TeamRowVisible)
}

// webhookOpen is the rule of the webhook settings. They are for administrators,
// who see a webhook of chosen teams while one of these is there.
func webhookOpen(webhook domain.Webhook, role string, teamVisible func(string) bool) bool {
	return workspaceAdminRole(role) && (!webhookNeedsVisibleTeam(webhook) || slices.ContainsFunc(webhook.TeamIDs, teamVisible))
}
