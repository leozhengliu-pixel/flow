package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"maps"
	"slices"
	"strconv"

	"flow/api/internal/domain"
)

const (
	// Hidden rows of a page are made up for by reading on: a few more rows at
	// first, then larger steps, but not without end.
	notificationPageSpare = 10
	notificationPageStep  = 500
	notificationPageReads = 10
)

// notificationRows reads a person's rows with the issue each is stored under.
// A row that is about no issue, or about one that is gone, has none and is to
// be judged by its sources.
type notificationRows struct {
	prefix, from, join, visible string
	prefixArgs, args            []any
}

const (
	notificationJudged = "i.id IS NULL"
	notificationSource = "CASE WHEN i.id IS NULL THEN n.data END"
)

func (s *SQLiteStore) notificationRows(q NotificationQuery) notificationRows {
	issues := IssueRecordQuery{Workspace: q.Workspace, Access: q.Issues}
	rows := notificationRows{join: " LEFT JOIN issue_records i"}
	if s.dialect == "mysql" {
		rows.join += " FORCE INDEX (issue_records_search_visibility_idx)"
	}
	rows.join += " ON i.workspace_key=n.workspace_key AND i.id=n.resource_id"
	rows.from = " FROM workspace_content_records n" + rows.join + " WHERE "
	rows.prefix, rows.prefixArgs = issueAccessCTE(issues)
	rows.visible, rows.args = issueRecordVisibilityClause(issues, "i")
	if rows.visible == "" {
		rows.visible = "i.id IS NOT NULL"
	}
	return rows
}

func (r notificationRows) open() string { return " AND (i.id IS NULL OR " + r.visible + ")" }
func (r notificationRows) closed() string {
	return " AND (i.id IS NULL OR NOT COALESCE((" + r.visible + "),FALSE))"
}

// notificationSourceOf reduces a row to what says whose access it needs. One
// whose issue is gone keeps the issue's ID.
func notificationSourceOf(id string, raw []byte) (domain.Notification, error) {
	var row domain.Notification
	if err := json.Unmarshal(raw, &row); err != nil {
		return row, err
	}
	return domain.Notification{ID: id, Type: row.Type, IssueID: row.IssueID, ReviewID: row.ReviewID, ProjectID: row.ProjectID, SourceType: row.SourceType, SourceID: row.SourceID, Payload: row.Payload}, nil
}

type notificationRow struct {
	listed int // the place on the page, from 1
	cursor contentCursor
	item   domain.Notification
	judged bool
	raw    []byte
}

// readNotificationPage reads rows of the page and, on request, all unread rows
// from the same snapshot: how many are about an open issue, and the sources of
// the others.
func (s *SQLiteStore) readNotificationPage(ctx context.Context, q NotificationQuery, size int, count, keys bool) (page []notificationRow, unread int, sources []domain.Notification, err error) {
	rows := s.notificationRows(q)
	where, args, err := s.notificationPageWhere(q)
	if err != nil {
		return nil, 0, nil, err
	}
	statement := rows.prefix + "SELECT ROW_NUMBER() OVER (ORDER BY p.created_at DESC,p.id DESC) AS listed,p.id,p.created_at,p.judged,p.data FROM (SELECT n.id,n.created_at," + notificationJudged + " AS judged,n.data" + rows.from + where + rows.open() + " ORDER BY n.created_at DESC,n.id DESC LIMIT ?) p"
	var keySQL string
	var bindings []any
	if keys {
		// Filter bodies before the issue lookup. The left join keeps rejected
		// positions so a short window still proves exhaustion.
		window := NotificationQuery{Workspace: q.Workspace, UserID: q.UserID, Cursor: q.Cursor,
			IncludeSnoozed: true, IncludeArchived: true, IncludeDeleted: true}
		keyWhere, keyArgs, err := s.notificationPageWhere(window)
		if err != nil {
			return nil, 0, nil, err
		}
		keySQL = rows.prefix + `SELECT ROW_NUMBER() OVER (ORDER BY k.created_at DESC,k.id DESC) AS listed,
			k.id,k.created_at,` + notificationJudged + `,CASE WHEN n.id IS NOT NULL` + rows.open() + ` THEN n.data END AS data
			FROM (SELECT n.workspace_key,n.kind,n.resource_id,n.id,n.created_at
				FROM ` + s.notificationOwnerTable() + ` WHERE ` + keyWhere + `
				ORDER BY n.created_at DESC,n.id DESC LIMIT ? OFFSET ?) k
			LEFT JOIN workspace_content_records n ON n.workspace_key=k.workspace_key AND n.kind=k.kind
				AND n.resource_id=k.resource_id AND n.id=k.id AND ` + where + rows.join
		bindings = slices.Concat(rows.prefixArgs, rows.args, keyArgs)
	}
	statementArgs := slices.Concat(rows.prefixArgs, args, rows.args, []any{size})
	var unreadSQL string
	var unreadArgs []any
	if count {
		where, unreadArgs = s.notificationWhere(q, "readAt")
		unreadSQL = "SELECT 0,n.id,n.created_at," + notificationJudged + "," + notificationSource + rows.from + where + rows.open()
		statement += " UNION ALL " + unreadSQL
		statementArgs = slices.Concat(statementArgs, unreadArgs, rows.args)
	}
	// Try the larger window only if the first filled at least a quarter of the page.
	first := (3*size + 1) / 2
	for attempt, width := range [...]int{first, 2 * size, 0} {
		if attempt == 1 && 4*len(page) < size {
			continue
		}
		query, values := statement, statementArgs
		if keys && width > 0 {
			query, values = keySQL, slices.Concat(bindings, []any{width, attempt * first}, args)
		}
		batch, scanned, n, other, err := s.scanNotificationPage(ctx, query, values)
		if err != nil {
			return nil, 0, nil, err
		}
		if !keys || width == 0 {
			page, unread, sources = batch, n, other
			break
		}
		page = append(page, batch[:min(len(batch), size-len(page))]...)
		if len(page) == size || scanned < width {
			if count {
				if _, _, unread, sources, err = s.scanNotificationPage(ctx, rows.prefix+unreadSQL, slices.Concat(rows.prefixArgs, unreadArgs, rows.args)); err != nil {
					return nil, 0, nil, err
				}
			}
			break
		}
	}
	// Keep exactly the original source budget, including the spare rows.
	for i := range page {
		if page[i].item, err = decodeListedNotification(page[i].raw, q.UserID); err != nil {
			return nil, 0, nil, err
		}
		page[i].raw = nil
	}
	return
}

func (s *SQLiteStore) scanNotificationPage(ctx context.Context, statement string, args []any) (page []notificationRow, scanned, unread int, sources []domain.Notification, err error) {
	result, err := s.db.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, 0, 0, nil, err
	}
	defer result.Close()
	for result.Next() {
		var row notificationRow
		var raw []byte
		if err := result.Scan(&row.listed, &row.cursor.ID, &row.cursor.Date, &row.judged, &raw); err != nil {
			return nil, 0, 0, nil, err
		}
		if row.listed > 0 {
			scanned++
			if raw != nil {
				row.raw = raw
				page = append(page, row)
			}
		} else if !row.judged {
			unread++
		} else {
			source, err := notificationSourceOf(row.cursor.ID, raw)
			if err != nil {
				return nil, 0, 0, nil, err
			}
			sources = append(sources, source)
		}
	}
	// A union keeps no order. The database's own is kept, because the cursor
	// is compared there: it can sort IDs in another way than Go.
	slices.SortFunc(page, func(a, b notificationRow) int { return a.listed - b.listed })
	return page, scanned, unread, sources, result.Err()
}

func (s *SQLiteStore) queryReadableNotifications(ctx context.Context, q NotificationQuery, windows bool) (NotificationPage, error) {
	result := NotificationPage{Notifications: []domain.Notification{}}
	limit := q.pageSize()
	size, open := limit+1+notificationPageSpare, []notificationRow{}
	var last contentCursor
	for read := 1; ; read++ {
		count := read == 1 && !q.SkipUnreadCount
		page, unread, sources, err := s.readNotificationPage(ctx, q, size, count, windows && read == 1)
		if err != nil {
			return result, err
		}
		unreadSources := len(sources)
		for _, row := range page {
			if row.judged {
				sources = append(sources, row.item)
			}
		}
		closed, err := q.Judge(ctx, sources)
		if err != nil {
			return result, err
		}
		if count {
			result.UnreadCount = unread
			for _, source := range sources[:unreadSources] {
				if !closed[source.ID] {
					result.UnreadCount++
				}
			}
		}
		for _, row := range page {
			if last = row.cursor; !row.judged || !closed[row.item.ID] {
				open = append(open, row)
			}
		}
		if len(open) > limit || len(page) < size {
			break
		}
		if read == notificationPageReads {
			result.HasMore, result.NextCursor = true, last.encode()
			break
		}
		q.Cursor, size = last.encode(), notificationPageStep
	}
	if len(open) > limit {
		open = open[:limit]
		result.HasMore, result.NextCursor = true, open[limit-1].cursor.encode()
	}
	for _, row := range open {
		result.Notifications = append(result.Notifications, row.item)
	}
	return result, s.currentNotificationActors(ctx, q.Workspace, result.Notifications)
}

// ReadableNotificationState counts only what the query's reader can open.
func (s *SQLiteStore) ReadableNotificationState(ctx context.Context, q NotificationQuery) (NotificationState, error) {
	if q.Issues == nil {
		return s.NotificationState(ctx, q.Workspace, q.UserID)
	}
	result := NotificationState{}
	rows := s.notificationRows(q)
	where, args := s.notificationWhere(q, "readAt")
	// The revision comes from the same statement snapshot, and also when
	// nothing is unread.
	read, err := s.db.QueryContext(ctx, rows.prefix+"SELECT r.revision,u.id,u.judged,u.data FROM (SELECT COALESCE(SUM(revision),0) AS revision FROM workspace_cache_revisions WHERE workspace_key=? AND kind=? AND shard=0) r LEFT JOIN (SELECT n.id,"+notificationJudged+" AS judged,"+notificationSource+" AS data"+rows.from+where+rows.open()+") u ON 1=1",
		slices.Concat(rows.prefixArgs, []any{q.Workspace, notificationStateKind(q.UserID)}, args, rows.args)...)
	if err != nil {
		return result, err
	}
	defer read.Close()
	var revision int64
	sources := []domain.Notification{}
	for read.Next() {
		var id sql.NullString
		var judged sql.NullBool
		var raw []byte
		if err := read.Scan(&revision, &id, &judged, &raw); err != nil {
			return result, err
		}
		if !id.Valid {
			continue
		}
		if !judged.Bool {
			result.UnreadCount++
			continue
		}
		source, err := notificationSourceOf(id.String, raw)
		if err != nil {
			return result, err
		}
		sources = append(sources, source)
	}
	if err := read.Err(); err != nil {
		return result, err
	}
	read.Close()
	closed, err := q.Judge(ctx, sources)
	for _, source := range sources {
		if !closed[source.ID] {
			result.UnreadCount++
		}
	}
	result.Revision = strconv.FormatInt(revision, 10)
	return result, err
}

// HiddenNotifications are the rows that the query's reader cannot open, of
// all rows or of some: those about a closed issue, and those closed by
// another source.
func (s *SQLiteStore) HiddenNotifications(ctx context.Context, q NotificationQuery, ids ...string) (issues, others []string, err error) {
	if q.Issues == nil {
		return nil, nil, nil
	}
	rows := s.notificationRows(q)
	where, args := s.notificationWhere(q)
	if len(ids) > 0 {
		clause, values := bindList("n.id", ids)
		where += " AND " + clause
		args = append(args, values...)
	}
	read, err := s.db.QueryContext(ctx, rows.prefix+"SELECT n.id,"+notificationJudged+","+notificationSource+rows.from+where+rows.closed(), slices.Concat(rows.prefixArgs, args, rows.args)...)
	if err != nil {
		return nil, nil, err
	}
	defer read.Close()
	sources := []domain.Notification{}
	for read.Next() {
		var id string
		var judged bool
		var raw []byte
		if err := read.Scan(&id, &judged, &raw); err != nil {
			return nil, nil, err
		}
		if !judged {
			issues = append(issues, id)
			continue
		}
		source, err := notificationSourceOf(id, raw)
		if err != nil {
			return nil, nil, err
		}
		sources = append(sources, source)
	}
	if err := read.Err(); err != nil {
		return nil, nil, err
	}
	read.Close()
	closed, err := q.Judge(ctx, sources)
	for id := range closed {
		others = append(others, id)
	}
	return issues, others, err
}

// IssueAccess is the principal's ordinary access to issues.
func (r *PointAuthorization) IssueAccess() IssueRecordAccess {
	return issueAccessFromPolicy(domain.Bootstrap{Workspace: r.Workspace, Viewer: r.Viewer, Teams: r.source.Teams, TeamSettings: r.source.TeamSettings, TeamMembers: r.members}, r.Viewer.ID, r.Role)
}

// AccessEpoch is the workspace's access epoch that the principal was read under.
func (r *PointAuthorization) AccessEpoch() string { return r.policy.epoch }

// NotificationSourceVisible reports whether the principal can open a project,
// an initiative, or a document kept on one of them. The record that says so is
// given back at once: one inbox can name thousands.
func (r *PointAuthorization) NotificationSourceVisible(ctx context.Context, kind, id string) (visible bool, err error) {
	err = r.withRecord(func(r *PointAuthorization) error {
		visible, err = r.RecentVisible(ctx, kind, id)
		return err
	})
	return visible, err
}

// NotificationDocument is what a document's own role rule reads, with the
// principal's policy as the document page projects it, and whether that page
// shows the document.
func (r *PointAuthorization) NotificationDocument(ctx context.Context, id string) (document domain.Document, policy domain.Bootstrap, visible, found bool, err error) {
	err = r.withRecord(func(r *PointAuthorization) error {
		value, err := r.record(ctx, "documents", id, "ID", "Creator", "Permissions", "TeamIDs", "InheritedTeamIDs", "Restricted")
		if err == nil && value.IsValid() {
			document, found = value.Interface().(domain.Document), true
			var scope bootstrapTeamScope
			policy, scope = r.teamPolicy(documentPolicyTeamIDs(document)...)
			policy.ArchivedDocumentTeams = scope.archivedDocumentTeams
			policy.Teams = slices.DeleteFunc(slices.Clone(policy.Teams), func(team domain.Team) bool { return !scope.Teams[team.ID] })
			policy.TeamMembers = slices.DeleteFunc(slices.Clone(policy.TeamMembers), func(member domain.TeamMember) bool { return !scope.Teams[member.TeamID] })
			links := NewDocumentLinkScope(policy.Teams, policy.TeamSettings)
			maps.DeleteFunc(policy.TeamSettings, func(id string, _ domain.TeamSettings) bool { return !scope.Teams[id] })
			visible = bootstrapDocumentVisible(&policy, document, scope, links)
		}
		return err
	})
	return document, policy, visible, found, err
}

// NotificationWebhook is what says which teams a webhook is for.
func (r *PointAuthorization) NotificationWebhook(ctx context.Context, id string) (webhook domain.Webhook, found bool, err error) {
	err = r.withRecord(func(r *PointAuthorization) error {
		value, err := r.record(ctx, "webhooks", id, "TeamIDs", "TeamRestriction")
		if err == nil && value.IsValid() {
			webhook, found = value.Interface().(domain.Webhook), true
		}
		return err
	})
	return webhook, found, err
}

// ReviewIssues are the issues that a review is linked to.
func (r *PointAuthorization) ReviewIssues(ctx context.Context, id string) (issues []string, found bool, err error) {
	err = r.withRecord(func(r *PointAuthorization) error {
		value, err := r.record(ctx, "reviews", id, "IssueIDs")
		if err == nil && value.IsValid() {
			issues, found = value.Interface().(domain.CodeReview).IssueIDs, true
		}
		return err
	})
	return issues, found, err
}

func (r *PointAuthorization) withRecord(read func(*PointAuthorization) error) error {
	one := *r
	one.owner = &ResourceRead{store: r.owner.store, source: r.owner.source, image: r.owner.image}
	defer func() {
		one.owner.source = nil // still held by r
		one.owner.Close()
	}()
	return read(&one)
}
