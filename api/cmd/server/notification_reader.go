package main

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"slices"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// Inbox pages and the badge use the same recipient policy across their independent reads.
func (s *server) notificationReadMetadata(r *http.Request) (domain.Bootstrap, bool) {
	if r.Context().Value(issueReadSnapshotKey{}) == nil {
		return s.store.WorkspaceSettingsMetadata(workspaceKey(r))
	}
	access, ok := r.Context().Value(issueRequestAccessKey{}).(issueRequestAccess)
	return access.metadata, ok && access.err == nil
}

// workspaceReadMetadata copies only the workspace and its settings, except
// inside a snapshot, whose own policy stays authoritative.
func (s *server) workspaceReadMetadata(r *http.Request) (domain.Bootstrap, bool) {
	if r.Context().Value(issueReadSnapshotKey{}) == nil {
		return s.store.WorkspaceSettingsMetadata(workspaceKey(r))
	}
	return s.store.IssueAccessMetadata(r.Context(), workspaceKey(r))
}

func (s *server) validateNotificationRead(w http.ResponseWriter, r *http.Request, err *error) bool {
	if (*err == nil || errors.Is(*err, store.ErrResourceAccessChanged)) && !s.validateIssueRead(w, r, nil) {
		return false
	}
	return *err == nil || !s.writePolicyMoved(w, r, err)
}

// readNotifications runs a read limited to the notifications about something
// that the person can open now. The others stay stored and come back with the
// person's access. Issues are judged by the read itself; every other source is
// judged here, once however many notifications name it. read runs again when
// the access moves under it.
func (s *server) readNotifications(ctx context.Context, query store.NotificationQuery, read func(store.NotificationQuery) error) error {
	return s.readNotificationsWithRetries(ctx, query, 2, read)
}

func (s *server) readNotificationsWithRetries(ctx context.Context, query store.NotificationQuery, retries int, read func(store.NotificationQuery) error) error {
	if s.authDisabled {
		return read(query)
	}
	err := s.readNotificationsOnce(ctx, query, read)
	for attempt := 0; attempt < retries && ctx.Value(issueReadSnapshotKey{}) == nil && errors.Is(err, store.ErrResourceAccessChanged); attempt++ {
		err = s.readNotificationsOnce(ctx, query, read)
	}
	return err
}

func (s *server) queryReadableNotifications(ctx context.Context, query store.NotificationQuery) (page store.NotificationPage, err error) {
	// Like other snapshot pages, rebuild once under the new policy.
	err = s.readNotificationsWithRetries(ctx, query, 1, func(query store.NotificationQuery) (err error) {
		page, err = s.store.QueryNotifications(ctx, query)
		return err
	})
	if err != nil {
		return store.NotificationPage{}, err
	}
	return page, nil
}

func (s *server) readNotificationsOnce(ctx context.Context, query store.NotificationQuery, read func(store.NotificationQuery) error) error {
	point, err := s.store.BeginPointAuthorization(ctx, query.Workspace, query.UserID, nil, "projects", "initiatives", "documents", "reviews", "webhooks")
	if err != nil {
		return err
	}
	defer point.Close()
	issues := point.IssueAccess()
	query.Workspace, query.Issues, query.AccessEpoch = point.Workspace.URLKey, &issues, point.AccessEpoch()
	reviews, decided := map[string]bool{}, map[store.RecordKey]bool{}
	sessions := map[string]notificationSession{}
	query.Judge = func(ctx context.Context, rows []domain.Notification) (map[string]bool, error) {
		rows, closed, err := s.judgeCodingSessions(ctx, query, point.Role, sessions, rows)
		if err != nil {
			return nil, err
		}
		linked := map[string][]string{}
		for _, row := range rows {
			if _, known := reviews[row.ReviewID]; known || row.ReviewID == "" {
				continue
			}
			ids, found, err := point.ReviewIssues(ctx, row.ReviewID)
			if err != nil {
				return nil, err
			}
			linked[row.ReviewID], reviews[row.ReviewID] = ids, found
		}
		if err := s.judgeLinkedReviews(ctx, query, linked, reviews); err != nil {
			return nil, err
		}
		others, err := closedNotifications(rows, point.Role, func(kind, id string) (bool, error) {
			if kind == "review" {
				return reviews[id], nil
			}
			key := store.RecordKey{Kind: kind, ID: id}
			visible, known := decided[key]
			if known {
				return visible, nil
			}
			visible, err := s.notificationSourceOpen(ctx, point, kind, id)
			decided[key] = visible
			return visible, err
		})
		maps.Copy(closed, others)
		return closed, err
	}
	if err := read(query); err != nil {
		return err
	}
	return point.Validate(ctx)
}

func (s *server) notificationSourceOpen(ctx context.Context, point *store.PointAuthorization, kind, id string) (bool, error) {
	if kind == "document" || kind == "deleted document" {
		document, policy, visible, found, err := point.NotificationDocument(ctx, id)
		if err != nil {
			return false, err
		}
		if found {
			return visible && documentRole(s, policy, document) != "none", nil
		}
		if kind == "deleted document" {
			return true, nil
		}
	}
	if kind == "webhook" {
		webhook, found, err := point.NotificationWebhook(ctx, id)
		return found && webhookOpen(webhook, point.Role, point.TeamVisible), err
	}
	return point.NotificationSourceVisible(ctx, kind, id)
}

// notificationSession is what a coding session's thread belongs to, and whether
// the person may open a session that belongs to nothing.
type notificationSession struct {
	source domain.Notification
	open   bool
}

// judgeCodingSessions decides the rows about a coding session without an issue
// of its own. rest are the other rows, and those whose session belongs to a
// document or a project, as rows about these.
func (s *server) judgeCodingSessions(ctx context.Context, query store.NotificationQuery, role string, sessions map[string]notificationSession, rows []domain.Notification) (rest []domain.Notification, closed map[string]bool, err error) {
	closed = map[string]bool{}
	issues := map[string]string{}
	for _, row := range rows {
		if row.SourceType != "agentSession" || row.IssueID != "" {
			rest = append(rest, row)
			continue
		}
		// Every member may be asked to approve a coding session, and no guest.
		if row.Type == notificationCodingApproval && role == "guest" {
			closed[row.ID] = true
			continue
		}
		session, known := sessions[row.SourceID]
		if !known {
			session.source, session.open, err = s.codingSessionSource(ctx, query.Workspace, query.UserID, role, domain.Notification{SourceType: row.SourceType, SourceID: row.SourceID})
			if err != nil {
				return nil, nil, err
			}
			sessions[row.SourceID] = session
		}
		switch {
		case !session.open:
			closed[row.ID] = true
		case session.source.IssueID != "":
			issues[row.ID] = session.source.IssueID
		default:
			row.SourceType, row.SourceID = session.source.SourceType, session.source.SourceID
			rest = append(rest, row)
		}
	}
	if len(issues) == 0 {
		return rest, closed, nil
	}
	visible, err := s.store.VisibleIssueRecordIDs(ctx, store.IssueRecordQuery{Workspace: query.Workspace, Access: query.Issues}, slices.Collect(maps.Values(issues)))
	for id, issue := range issues {
		if !visible[issue] {
			closed[id] = true
		}
	}
	return rest, closed, err
}

// judgeLinkedReviews closes the reviews whose linked issues are all closed to
// the person. A review without issues is open to everybody.
func (s *server) judgeLinkedReviews(ctx context.Context, query store.NotificationQuery, linked map[string][]string, reviews map[string]bool) error {
	ids := []string{}
	for _, issues := range linked {
		ids = append(ids, issues...)
	}
	if len(ids) == 0 {
		return nil
	}
	visible, err := s.store.VisibleIssueRecordIDs(ctx, store.IssueRecordQuery{Workspace: query.Workspace, Access: query.Issues}, ids)
	if err != nil {
		return err
	}
	for id, issues := range linked {
		open := len(issues) == 0
		for _, issue := range issues {
			open = open || visible[issue]
		}
		reviews[id] = reviews[id] && open
	}
	return nil
}

// closedNotifications are the rows with a source that is not open.
func closedNotifications(rows []domain.Notification, role string, open func(kind, id string) (bool, error)) (map[string]bool, error) {
	closed := map[string]bool{}
	for _, row := range rows {
		visible, err := notificationOpen(row, role, open)
		if err != nil {
			return nil, err
		}
		if !visible {
			closed[row.ID] = true
		}
	}
	return closed, nil
}

func notificationOpen(row domain.Notification, role string, open func(kind, id string) (bool, error)) (bool, error) {
	if row.IssueID != "" {
		return false, nil // the issue is gone
	}
	if documentNotification(row) {
		if row.Type == notificationDocumentDeleted {
			// Written for the people who could open it. A document that is gone
			// can no longer say who they were.
			return open("deleted document", row.SourceID)
		}
		return open("document", row.SourceID)
	}
	if row.SourceType == "pulse" && role == "guest" {
		return false, nil
	}
	sources, known := sourcesOf(row)
	if !known {
		return false, nil
	}
	for _, named := range []struct {
		kind string
		ids  []string
	}{{"review", sources.reviews}, {"project", sources.projects}, {"initiative", sources.initiatives}, {"webhook", sources.webhooks}} {
		for _, id := range named.ids {
			if visible, err := open(named.kind, id); err != nil || !visible {
				return false, err
			}
		}
	}
	return true, nil
}

// notificationReadable reports whether one of the person's notifications is
// among those. One that does not exist is not hidden: its reader finds nothing.
func (s *server) notificationReadable(ctx context.Context, workspace, userID, id string) (readable bool, err error) {
	query := store.NotificationQuery{Workspace: workspace, UserID: userID, IncludeArchived: true, IncludeDeleted: true, IncludeSnoozed: true}
	err = s.readNotifications(ctx, query, func(query store.NotificationQuery) error {
		issues, others, err := s.store.HiddenNotifications(ctx, query, id)
		readable = len(issues)+len(others) == 0
		return err
	})
	return readable && err == nil, err
}

// hiddenNotifications are the person's notifications that a bootstrap leaves
// out, with their deliveries, which archived and deleted ones keep too. They
// are found under epoch, before the bootstrap's snapshot, which holds a
// connection of its own.
type hiddenNotifications struct {
	ids   map[string]bool
	epoch string
}

// A key limited to teams has a rule of its own.
func (s *server) hiddenNotifications(r *http.Request) (hiddenNotifications, error) {
	return s.hiddenNotificationsWithHistory(r, nil)
}

func (s *server) hiddenNotificationsWithHistory(r *http.Request, history *[]domain.NotificationDelivery) (hiddenNotifications, error) {
	key, credential := r.Context().Value(apiKeyContextKey{}).(domain.APIKey)
	if s.authDisabled || credential && apiKeyTeamRestrictionSelected(key) {
		return hiddenNotifications{}, nil
	}
	workspace := workspaceKey(r)
	if workspace == "" {
		if data, found := s.store.WorkspaceSettingsMetadata(workspace); found {
			workspace = data.Workspace.URLKey
		}
	}
	hidden := hiddenNotifications{}
	err := s.readNotifications(r.Context(), store.NotificationQuery{Workspace: workspace, UserID: authUser(r).ID, IncludeArchived: true, IncludeDeleted: true, IncludeSnoozed: true}, func(query store.NotificationQuery) error {
		issues, others, err := s.store.HiddenNotifications(r.Context(), query)
		if err == nil && history != nil {
			*history, err = s.store.DeliveryHistory(r.Context(), query.Workspace, query.UserID)
		}
		hidden = hiddenNotifications{ids: map[string]bool{}, epoch: query.AccessEpoch}
		for _, id := range slices.Concat(issues, others) {
			hidden.ids[id] = true
		}
		return err
	})
	return hidden, err
}
