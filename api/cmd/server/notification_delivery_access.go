package main

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// errNotificationNoAccess is the final reason of a delivery that was dropped
// because its recipient can no longer open the notification's source.
const errNotificationNoAccess = "recipient cannot open the notification's source"

// notificationAccessAttempts ends a delivery whose access check keeps failing.
const notificationAccessAttempts = 8

// notificationAccessError is a failed access check. Nothing was sent.
type notificationAccessError struct{ err error }

func (e *notificationAccessError) Error() string {
	return fmt.Sprintf("notification access check: %v", e.err)
}
func (e *notificationAccessError) Unwrap() error { return e.err }

// notificationAccessExhausted reports whether err is a failed access check
// that has used up the delivery's attempts.
func notificationAccessExhausted(err error, attempts int) bool {
	var access *notificationAccessError
	return errors.As(err, &access) && attempts >= notificationAccessAttempts
}

func documentNotification(notification domain.Notification) bool {
	return notification.SourceType == "document" && notification.SourceID != ""
}

// deliverableNotifications is the delivery-time recheck of notifications that
// leave Flow by email or chat, by notification ID. The recipient must still be
// an active member who can open the source now: an issue through its team or a
// grant (having created the issue or being subscribed to it is not access), a
// document as the document API projects it for them, a review through one of
// its issues, a coding session and a webhook as their own pages show them, and
// every project and initiative the notification names. One call serves one
// message, so access is resolved once however many entries the message has. A
// project update reminder that may be sent gets its title and text here, in
// notifications only: a stored name would outlive access. The issues as they
// were loaded with the message only make the check cheaper.
func (s *server) deliverableNotifications(ctx context.Context, workspace, recipientID string, notifications []domain.Notification, loaded ...domain.Issue) (map[string]bool, error) {
	result := make(map[string]bool, len(notifications))
	if s.authDisabled {
		for _, notification := range notifications {
			result[notification.ID] = true
		}
		return result, nil
	}
	// A message that is being sent is judged even while its sender shuts down.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	ctx, closeReads := beginIndependentMetadataOutputReads(ctx)
	defer closeReads()
	access, err := s.store.ResolveAccess(ctx, workspace, recipientID, nil)
	if accessRefused(err) || err == nil && !access.ViewerActive() {
		return result, nil
	}
	if err != nil {
		return nil, &notificationAccessError{err}
	}
	if owner := store.DeliveryWorkspaceID(ctx); owner != "" && access.WorkspaceID != owner {
		return nil, &notificationAccessError{store.ErrResourceAccessChanged}
	}
	// Every member may be asked to approve a coding session, and no guest.
	guest := access.ViewerRole() == "guest"
	closed := map[string]bool{}
	judged := slices.Clone(notifications)
	for index, notification := range judged {
		// Pulse is closed to guests as a whole.
		closed[notification.ID] = guest && (notification.SourceType == "pulse" || notification.Type == notificationCodingApproval)
		if notification.SourceType == "agentSession" && notification.IssueID == "" && !closed[notification.ID] {
			source, open, err := s.codingSessionSource(ctx, workspace, access.ViewerID(), access.ViewerRole(), notification)
			if err != nil {
				return nil, &notificationAccessError{err}
			}
			judged[index], closed[notification.ID] = source, !open
		}
	}
	var issueIDs, documentIDs []string
	named := notificationSources{}
	for _, notification := range judged {
		switch {
		case documentNotification(notification):
			documentIDs = append(documentIDs, notification.SourceID)
		case notification.IssueID != "":
			issueIDs = append(issueIDs, notification.IssueID)
		default:
			sources, _ := sourcesOf(notification)
			named.add(sources)
		}
	}
	records, err := s.readNotificationSources(ctx, workspace, access, named)
	if err != nil {
		return nil, &notificationAccessError{err}
	}
	for _, review := range records.reviews {
		issueIDs = append(issueIDs, review.IssueIDs...)
	}
	issues := map[string]bool{}
	if len(issueIDs) > 0 {
		scope, _, err := s.store.ProjectDirectoryScope(access)
		if err == nil {
			issues, err = s.visibleLoadedIssues(ctx, workspace, scope, issueIDs, loaded)
		}
		if err != nil {
			return nil, &notificationAccessError{err}
		}
	}
	documents := map[string]string{}
	if len(documentIDs) > 0 {
		if documents, err = s.recipientDocumentRoles(ctx, workspace, recipientID, documentIDs); err != nil {
			return nil, &notificationAccessError{err}
		}
	}
	for index, notification := range judged {
		switch {
		case closed[notification.ID]:
		case documentNotification(notification):
			role, found := documents[notification.SourceID]
			// A deletion is still announced to the people who got the notice.
			result[notification.ID] = found && role != "none" || !found && notification.Type == notificationDocumentDeleted
		case notification.IssueID != "":
			result[notification.ID] = issues[notification.IssueID]
		default:
			sources, known := sourcesOf(notification)
			result[notification.ID] = known && !outdatedProjectUpdateReminder(notification) && records.readable(access, sources, issues)
			if result[notification.ID] && projectUpdateReminder(notification) {
				notifications[index].Title, notifications[index].Text = records.projects[notification.ProjectID].Name, "A project update is overdue"
				if notification.Type == notificationProjectUpdateDue {
					notifications[index].Text = "A project update is due soon"
				}
			}
		}
	}
	return result, nil
}

// visibleLoadedIssues is VisibleIssueRecordIDs with a cheaper first question.
// A person's whole team list costs far more than one issue does, so it asks
// with only those of their current teams that the loaded issues were in. Fewer
// teams can only give fewer issues: what this confirms is visible, and all
// other issues are asked about with the whole list.
func (s *server) visibleLoadedIssues(ctx context.Context, workspace string, scope store.IssueRecordAccess, ids []string, loaded []domain.Issue) (map[string]bool, error) {
	visible := map[string]bool{}
	first := scope
	first.VisibleTeamIDs = slices.DeleteFunc(slices.Clone(scope.VisibleTeamIDs), func(team string) bool {
		return !slices.ContainsFunc(loaded, func(issue domain.Issue) bool { return issue.Team.ID == team && slices.Contains(ids, issue.ID) })
	})
	if teams := len(first.VisibleTeamIDs); !scope.Admin && teams > 0 && teams < len(scope.VisibleTeamIDs) {
		var err error
		if visible, err = s.store.VisibleIssueRecordIDs(ctx, store.IssueRecordQuery{Workspace: workspace, Access: &first}, ids); err != nil {
			return nil, err
		}
		ids = slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return visible[id] })
	}
	rest, err := s.store.VisibleIssueRecordIDs(ctx, store.IssueRecordQuery{Workspace: workspace, Access: &scope}, ids)
	maps.Copy(visible, rest)
	return visible, err
}

// accessRefused tells a person without access from access that changed while it
// was read.
func accessRefused(err error) bool {
	return errors.Is(err, store.ErrAuthForbidden) && !errors.Is(err, store.ErrResourceAccessChanged)
}

// recipientDocumentRoles is the recipient's role on each of the documents
// their projection of the workspace holds, read once for all of them.
func (s *server) recipientDocumentRoles(ctx context.Context, workspace, recipientID string, ids []string) (map[string]string, error) {
	roles := map[string]string{}
	wanted := make(map[string]bool, len(ids))
	for _, id := range ids {
		wanted[id] = true
	}
	var viewer *store.DocumentRoleEvaluator
	add := func(data domain.Bootstrap, document domain.Document) {
		if !wanted[document.ID] {
			return
		}
		if s.authDisabled || data.DocumentRolesProjected || len(wanted) == 1 {
			roles[document.ID] = documentRole(s, data, document)
			return
		}
		if viewer == nil {
			viewer = store.NewDocumentRoleEvaluator(data, nil)
		}
		roles[document.ID] = viewer.Role(document)
	}
	if !s.store.BoundedMetadataEnabled() {
		data, err := s.store.PagedWorkspaceMetadata(ctx, workspace, recipientID)
		if err != nil {
			return nil, err
		}
		for _, document := range data.Documents {
			add(data, document)
		}
		return roles, nil
	}
	var read *store.DocumentDirectoryRead
	var err error
	for range 3 {
		read, err = s.store.BeginDocumentDirectoryRead(ctx, workspace, recipientID, nil)
		if !errors.Is(err, store.ErrResourceAccessChanged) {
			break
		}
	}
	if err != nil {
		return nil, err
	}
	defer read.Close()
	for _, entry := range read.Entries {
		add(read.Data, entry.Document)
	}
	return roles, nil
}

// dropNotificationDelivery ends a delivery for good: no retry, no later digest.
func (s *server) dropNotificationDelivery(ctx context.Context, key string, claim domain.NotificationDelivery) {
	persistCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	_ = s.store.MutateNotificationDelivery(persistCtx, key, claim.ID, func(item *domain.NotificationDelivery) error {
		if item.Status != "delivering" || !item.UpdatedAt.Equal(claim.UpdatedAt) {
			return store.ErrNoMutation
		}
		item.Attempts++
		item.Status, item.Error, item.NextAttemptAt, item.UpdatedAt = "failed", errNotificationNoAccess, nil, time.Now().UTC()
		return nil
	})
}
