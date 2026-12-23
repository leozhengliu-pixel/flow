package main

import (
	"context"
	"errors"
	"net/http"
	"slices"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// readNotifications runs a read limited to the notifications about something
// that the person can open now. The others stay stored and come back with the
// person's access. Issues are judged by the read itself; every other source is
// judged here, once however many notifications name it. read runs again when
// the access moves under it.
func (s *server) readNotifications(ctx context.Context, query store.NotificationQuery, read func(store.NotificationQuery) error) error {
	if s.authDisabled {
		return read(query)
	}
	limited := s.readNotificationsFromPoint
	if !s.store.BoundedMetadataEnabled() {
		limited = s.readNotificationsFromSnapshot
	}
	err := limited(ctx, query, read)
	for attempt := 0; attempt < 2 && errors.Is(err, store.ErrResourceAccessChanged); attempt++ {
		err = limited(ctx, query, read)
	}
	return err
}

func (s *server) queryReadableNotifications(ctx context.Context, query store.NotificationQuery) (page store.NotificationPage, err error) {
	err = s.readNotifications(ctx, query, func(query store.NotificationQuery) (err error) {
		page, err = s.store.QueryNotifications(ctx, query)
		return err
	})
	return page, err
}

func (s *server) readNotificationsFromPoint(ctx context.Context, query store.NotificationQuery, read func(store.NotificationQuery) error) error {
	point, err := s.store.BeginPointAuthorization(ctx, query.Workspace, query.UserID, nil, "projects", "initiatives", "documents", "reviews")
	if err != nil {
		return err
	}
	defer point.Close()
	issues := point.IssueAccess()
	query.Workspace, query.Issues, query.AccessEpoch = point.Workspace.URLKey, &issues, point.AccessEpoch()
	reviews, decided := map[string]bool{}, map[store.RecordKey]bool{}
	query.Judge = func(ctx context.Context, rows []domain.Notification) (map[string]bool, error) {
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
		return closedNotifications(rows, point.Role, func(kind, id string) (bool, error) {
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
	}
	return read(query)
}

func (s *server) notificationSourceOpen(ctx context.Context, point *store.PointAuthorization, kind, id string) (bool, error) {
	if kind == "document" || kind == "deleted document" {
		document, policy, found, err := point.NotificationDocument(ctx, id)
		if err != nil {
			return false, err
		}
		if found {
			return documentRole(s, policy, document) != "none", nil
		}
		if kind == "deleted document" {
			return true, nil
		}
	}
	return point.NotificationSourceVisible(ctx, kind, id)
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

func (s *server) readNotificationsFromSnapshot(ctx context.Context, query store.NotificationQuery, read func(store.NotificationQuery) error) error {
	access, err := s.store.ResolveAccess(ctx, query.Workspace, query.UserID, nil)
	if err != nil {
		return err
	}
	issues, role, err := s.store.ProjectDirectoryScope(access)
	if err != nil {
		return err
	}
	query.Issues = &issues
	query.Judge = func(ctx context.Context, rows []domain.Notification) (map[string]bool, error) {
		var documents []string
		named := notificationSources{}
		for _, row := range rows {
			if documentNotification(row) {
				documents = append(documents, row.SourceID)
				continue
			}
			sources, _ := sourcesOf(row)
			named.add(sources)
		}
		records, err := s.readNotificationSources(ctx, query.Workspace, access, named)
		if err != nil {
			return nil, err
		}
		linked, reviews := map[string][]string{}, map[string]bool{}
		for id, review := range records.reviews {
			linked[id], reviews[id] = review.IssueIDs, true
		}
		if err := s.judgeLinkedReviews(ctx, query, linked, reviews); err != nil {
			return nil, err
		}
		roles, err := s.recipientDocumentRoles(ctx, query.Workspace, query.UserID, documents)
		if err != nil {
			return nil, err
		}
		return closedNotifications(rows, role, func(kind, id string) (bool, error) {
			switch kind {
			case "review":
				return reviews[id], nil
			case "document", "deleted document":
				role, found := roles[id]
				return found && role != "none" || !found && kind == "deleted document", nil
			case "project":
				return records.projectVisible(access, id), nil
			default:
				return records.initiativeVisible(access, id), nil
			}
		})
	}
	return read(query)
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
	}{{"review", sources.reviews}, {"project", sources.projects}, {"initiative", sources.initiatives}} {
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

// hiddenNotifications are the person's current notifications that a bootstrap
// leaves out, found under epoch. They are read before the bootstrap's snapshot,
// which holds a connection of its own.
type hiddenNotifications struct {
	ids   map[string]bool
	epoch string
}

// A key limited to teams has a rule of its own.
func (s *server) hiddenNotifications(r *http.Request) (hiddenNotifications, error) {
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
	err := s.readNotifications(r.Context(), store.NotificationQuery{Workspace: workspace, UserID: authUser(r).ID, IncludeSnoozed: true}, func(query store.NotificationQuery) error {
		issues, others, err := s.store.HiddenNotifications(r.Context(), query)
		hidden = hiddenNotifications{ids: map[string]bool{}, epoch: query.AccessEpoch}
		for _, id := range slices.Concat(issues, others) {
			hidden.ids[id] = true
		}
		return err
	})
	return hidden, err
}
