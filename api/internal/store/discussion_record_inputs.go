package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"flow/api/internal/domain"
	"flow/api/internal/telemetry"
)

// discussionWriteInputs loads the callback's input through the write's own
// transaction, once it holds the issue row that serializes the discussion.
type discussionWriteInputs struct {
	*boundedDiscussionAttempt
	small    *smallRecordAttempt
	write    *DiscussionWrite
	creation *domain.CommentCreateInput
	event    string

	inlineReferences   []string
	plainEdit          bool
	hasAudience        bool
	split              map[string]bool // Collections stored as rows.
	subscriptionThread string
	ordinals           []int // Native subscription positions for installed-image writes.
	issueRaw           []byte
	notificationRows   [][]byte
	reuseInbox         bool
	notifications      int
	deliveries         int
}

var discussionRecordFields = []string{
	"users", "teams", "states", "labels", "projects", "teamSettings",
	"notificationPreferences", "pushSubscriptions", "issueSlas", "threadSubscriptions",
}

// notifies reports whether the event can add notifications.
func (r *discussionWriteInputs) notifies() bool {
	switch r.event {
	case "comment.created", "comment.updated", "comment.resolved", "comment.unresolved":
		return !r.plainEdit
	}
	return false
}

func (r *discussionWriteInputs) mentionsOnly() bool {
	return r.event == "comment.updated" && r.write.MentionsOnly
}

func (r *discussionWriteInputs) editsSubscriptions() bool {
	return r.event == "comment.thread_subscription" || r.event == "comment.deleted"
}

func (r *discussionWriteInputs) addRecipient(ctx context.Context, recipients map[string]bool) func(string) error {
	return func(id string) error {
		if id == "" || recipients[id] {
			return nil
		}
		recipients[id] = true
		return r.owner.reserve(ctx, 512)
	}
}

func (r *discussionWriteInputs) load(ctx context.Context) error {
	a, data, issueID := r.small, r.data, r.write.IssueID
	if err := r.checkCollections(ctx); err != nil {
		return err
	}
	data.Workspace = domain.Workspace{ID: a.base.workspaceID, URLKey: a.workspace}
	actor, _ := actorFromContext(ctx)
	if err := r.reserveValue(ctx, actor); err != nil {
		return err
	}
	if err := a.loadActorRole(ctx, data, actor); err != nil {
		return err
	}
	recipients := map[string]bool{}
	add := r.addRecipient(ctx, recipients)
	text, structured := r.write.Text, r.write.BodyData
	if r.creation != nil {
		text, structured = r.creation.Body, r.creation.BodyData
	}
	if r.notifies() && !r.mentionsOnly() {
		// The directory scan needs no lock; keep it ahead of the issue's.
		if err := r.mentioned(ctx, text, add); err != nil {
			return err
		}
		if err := issueHotMentionIDs(structured, add); err != nil {
			return err
		}
	}
	locked, err := r.lockSubscriptions(ctx)
	if err != nil {
		return err
	}
	r.rows = a.store.newIssueMutationRows(a.tx, a.workspace)
	records, err := r.rows.load(ctx, []string{issueID}, true)
	if err != nil {
		return err
	}
	if record, ok := records[issueID]; ok {
		data.Issues, r.issueRaw = []domain.Issue{record.issue}, record.raw
	}
	data.Comments, data.Activities = map[string][]domain.Comment{}, map[string][]domain.ActivityEvent{}
	data.Notifications, data.NotificationDeliveries = []domain.Notification{}, []domain.NotificationDelivery{}
	if r.event != "issue.reaction_toggled" {
		if err := r.loadThread(ctx, text, add); err != nil {
			return err
		}
	}
	// Every subscription of the issue changes under the issue row. One that
	// moved before this write took it needs its own lock first.
	if r.editsSubscriptions() && !reflect.DeepEqual(locked, data.ThreadSubscriptions) {
		return ErrConcurrentWrite
	}
	delete(recipients, data.Viewer.ID)
	if err := r.loadReferences(ctx, recipients); err != nil {
		return err
	}
	if len(recipients) != 0 {
		if err := r.loadNotifications(ctx, recipients); err != nil {
			return err
		}
	}
	refreshDisplayReferences(data)
	refreshIssueReferences(data)
	return nil
}

// checkCollections refuses a workspace that still keeps entries of a needed
// collection inside its root document. An empty one has no entries to miss.
func (r *discussionWriteInputs) checkCollections(ctx context.Context) error {
	a := r.small
	var manifest sql.NullString
	if err := a.tx.QueryRowContext(ctx, `SELECT `+a.store.jsonText("data", metadataCollectionsKey)+` FROM workspace_states WHERE workspace_key=?`, a.workspace).Scan(&manifest); err != nil {
		return err
	}
	shapes := map[string]string{}
	if manifest.Valid && manifest.String != "" {
		if err := json.Unmarshal([]byte(manifest.String), &shapes); err != nil {
			return err
		}
	}
	r.split = map[string]bool{}
	var columns []string
	for _, name := range discussionRecordFields {
		switch name {
		case "notificationPreferences", "pushSubscriptions", "issueSlas", "teamSettings":
			if !r.notifies() {
				continue
			}
		case "threadSubscriptions":
			if !r.editsSubscriptions() && (!r.notifies() || r.mentionsOnly()) {
				continue
			}
		}
		field, ok := metadataFieldByName(name)
		if !ok {
			return ErrMetadataRecordQuery
		}
		if shapes[name] == inlineMetadataShape(field) {
			r.split[name] = true
			continue
		}
		columns = append(columns, `CASE WHEN COALESCE(`+a.store.jsonText("data", name)+`,'') IN ('','[]','{}','null') THEN 0 ELSE 1 END`)
	}
	if len(columns) == 0 {
		return nil
	}
	var inline int
	if err := a.tx.QueryRowContext(ctx, `SELECT `+strings.Join(columns, "+")+` FROM workspace_states WHERE workspace_key=?`, a.workspace).Scan(&inline); err != nil {
		return err
	}
	if inline != 0 {
		return ErrDiscussionWriteUnsupported
	}
	return nil
}

// mentioned adds the people a text @mentions by email or name.
func (r *discussionWriteInputs) mentioned(ctx context.Context, text string, add func(string) error) error {
	if r.inputs != nil {
		return r.inputs.discussionMentions(ctx, text, add)
	}
	lower := strings.ToLower(text)
	if !strings.Contains(lower, "@") {
		return nil
	}
	a := r.small
	rows, err := a.tx.QueryContext(ctx, `SELECT record_key,`+a.store.writeNameSQL("email")+`,`+a.store.writeNameSQL("name")+`,`+a.store.writeNameSQL("displayName")+
		` FROM workspace_metadata_records WHERE workspace_key=? AND field='users'`, a.workspace)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var email, name, display sql.NullString
		if err := rows.Scan(&id, &email, &name, &display); err != nil {
			return err
		}
		if domain.UserMatchesTextMention(lower, domain.User{Email: email.String, Name: name.String, DisplayName: display.String}) {
			if err := add(id); err != nil {
				return err
			}
		}
	}
	return rows.Err()
}

func (r *discussionWriteInputs) loadThread(ctx context.Context, text string, add func(string) error) error {
	a, data, issueID := r.small, r.data, r.write.IssueID
	target := r.write.CommentID
	if r.creation != nil {
		target = ""
		if r.creation.ParentID != nil {
			target = *r.creation.ParentID
		}
	}
	if target != "" && a.lock != "" {
		// Account erasure rewrites comments without the issue row, and a reply
		// must not outlive its parent.
		lock := a.lock
		if r.creation != nil || r.event == "comment.thread_subscription" {
			lock = a.shareLock
		}
		var present int
		err := a.tx.QueryRowContext(ctx, `SELECT 1 FROM workspace_content_records WHERE workspace_key=? AND kind='comment' AND resource_id=? AND id=?`+lock,
			a.workspace, issueID, target).Scan(&present)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	if r.event == "comment.thread_subscription" {
		chain, root, err := loadCommentAncestors(ctx, a.tx, a.workspace, issueID, target)
		if err != nil {
			return err
		}
		data.Comments[issueID] = chain
		data.ThreadSubscriptions, err = r.subscriptions(ctx, root, "")
		return err
	}
	// persistDiscussion removes replies by parent_id in the same statement
	// as the target. Neither authorization nor the activity needs their bodies.
	r.rows.targetOnly = r.event == "comment.deleted" || r.event == "comment.reaction_toggled" ||
		r.plainEdit || r.mentionsOnly() && !r.write.BuildSummary
	comments, err := r.rows.loadDiscussionComment(ctx, issueID, target)
	if err != nil {
		return err
	}
	data.Comments = comments
	if r.plainEdit || r.event == "comment.reaction_toggled" {
		return nil
	}
	if r.mentionsOnly() {
		// Summary-only updates keep the stored body. The session writer
		// checks authorship here too. Ordinary routes use their callback.
		for _, comment := range comments[issueID] {
			if comment.ID != target {
				continue
			}
			body, structured := strings.TrimSpace(text), r.write.BodyData
			if body == "" {
				body, structured = comment.Body, comment.BodyData
			} else if r.inputs == nil && comment.User.ID != data.Viewer.ID {
				return ErrAuthForbidden
			}
			if err := r.mentioned(ctx, body, add); err != nil {
				return err
			}
			return issueHotMentionIDs(structured, add)
		}
		return nil
	}
	// Deleting a reply leaves its parent's subscriptions alone.
	thread := target
	if r.event != "comment.deleted" {
		thread = commentCreationRoot(data, issueID, &domain.CommentCreateInput{ParentID: &target})
	}
	if data.ThreadSubscriptions, err = r.subscriptions(ctx, thread, ""); err != nil {
		return err
	}
	if !r.notifies() {
		return nil
	}
	for _, issue := range data.Issues {
		for _, id := range issue.SubscriberIDs {
			if err := add(id); err != nil {
				return err
			}
		}
	}
	// Only replies notify thread participants. Root resolutions still
	// need the thread's mute states for issue subscribers.
	watchers := r.creation != nil || thread != target
	for _, comment := range comments[issueID] {
		if watchers {
			if err := add(comment.User.ID); err != nil {
				return err
			}
		}
		if r.creation == nil && comment.ID == target {
			// Resolving notifies the people the stored body mentions.
			if comment.Body != text {
				if err := r.mentioned(ctx, comment.Body, add); err != nil {
					return err
				}
			}
			if err := issueHotMentionIDs(comment.BodyData, add); err != nil {
				return err
			}
		}
	}
	if watchers {
		for _, subscription := range data.ThreadSubscriptions {
			if err := add(subscription.UserID); err != nil {
				return err
			}
		}
	}
	return nil
}

// lockSubscriptions locks the rows the callback may change. Metadata rows
// precede the issue in the lock order, and a comment never changes its thread.
func (r *discussionWriteInputs) lockSubscriptions(ctx context.Context) ([]domain.ThreadSubscription, error) {
	if !r.editsSubscriptions() {
		return nil, nil
	}
	if r.event == "comment.thread_subscription" && !r.split["threadSubscriptions"] {
		// The workspace's first subscription also declares the collection in
		// the root, which is locked before metadata and issues. Another writer
		// may have declared it by the time this one holds the root.
		var present int
		if err := r.small.tx.QueryRowContext(ctx, `SELECT 1 FROM workspace_states WHERE workspace_key=?`+r.small.lock, r.small.workspace).Scan(&present); err != nil {
			return nil, err
		}
		if err := r.checkCollections(ctx); err != nil {
			return nil, err
		}
	}
	if r.event == "comment.deleted" {
		return r.subscriptions(ctx, r.write.CommentID, r.small.lock)
	}
	_, root, err := loadCommentAncestors(ctx, r.small.tx, r.small.workspace, r.write.IssueID, r.write.CommentID)
	if err != nil {
		return nil, err
	}
	return r.subscriptions(ctx, root, r.small.lock)
}

func (r *discussionWriteInputs) subscriptions(ctx context.Context, thread, lock string) ([]domain.ThreadSubscription, error) {
	a, issueID := r.small, r.write.IssueID
	r.subscriptionThread = thread
	if thread == "" {
		return nil, nil
	}
	if r.inputs != nil {
		ordinals, err := r.inputs.selectDiscussionThread(ctx, issueID, thread)
		r.ordinals = ordinals
		return r.inputs.data.ThreadSubscriptions, err
	}
	// The workspace's first subscription can be written after the root was
	// read. A deletion must still find it, or its row stays behind.
	if !r.split["threadSubscriptions"] && r.event != "comment.deleted" && !r.notifies() {
		return nil, nil
	}
	var items []domain.ThreadSubscription
	if err := r.rawRows(ctx, a.store.commentSubscriptionQuery()+lock, []any{a.workspace, thread}, func(raw []byte) error {
		var item domain.ThreadSubscription
		err := unmarshalMetadataRecord(raw, &item)
		if err == nil && item.IssueID == issueID && item.CommentID == thread {
			items = append(items, item)
		}
		return err
	}); err != nil {
		return nil, err
	}
	if len(items) != 0 && !r.split["threadSubscriptions"] && r.editsSubscriptions() {
		// Read the root again before the issue is locked.
		return nil, ErrConcurrentWrite
	}
	slices.SortFunc(items, func(a, b domain.ThreadSubscription) int { return strings.Compare(a.ID, b.ID) })
	return items, nil
}

func (r *discussionWriteInputs) rawRows(ctx context.Context, query string, args []any, visit func([]byte) error) error {
	rows, err := r.small.tx.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return err
		}
		if err := r.owner.reserve(ctx, uint64(len(raw))*8+1024); err != nil {
			return err
		}
		if err := visit(raw); err != nil {
			return err
		}
	}
	return rows.Err()
}

func (r *discussionWriteInputs) loadReferences(ctx context.Context, recipients map[string]bool) error {
	data := r.data
	keys := map[string]map[string]bool{}
	want := func(field, id string) {
		if id != "" {
			if keys[field] == nil {
				keys[field] = map[string]bool{}
			}
			keys[field][id] = true
		}
	}
	want("users", data.Viewer.ID)
	for id := range recipients {
		want("users", id)
		want("notificationPreferences", id)
	}
	if !r.editsSubscriptions() {
		for _, comments := range data.Comments {
			for _, comment := range comments {
				if r.creation != nil || comment.ID == r.write.CommentID {
					want("users", comment.User.ID)
				}
			}
		}
	}
	for _, issue := range data.Issues {
		for _, id := range commentCreationIssueUsers(issue) {
			want("users", id)
		}
		for _, attachment := range issue.Attachments {
			want("users", attachment.Creator.ID)
		}
		want("teams", issue.Team.ID)
		if r.notifies() {
			want("teamSettings", issue.Team.ID)
		}
		want("states", issue.State.ID)
		if issue.Project != nil {
			want("projects", issue.Project.ID)
		}
		for _, label := range issue.Labels {
			want("labels", label.ID)
		}
	}
	if r.inputs != nil {
		for _, notification := range data.Notifications {
			want("users", notification.Actor.ID)
		}
		return r.inputs.installedDiscussionReferences(ctx, data, keys)
	}
	data.TeamSettings = map[string]domain.TeamSettings{}
	data.NotificationPreferences = map[string]domain.NotificationPreferences{}
	if err := r.records(ctx, keys, func(field, key string, raw []byte) error {
		switch field {
		case "users":
			return appendDiscussionRecord(&data.Users, raw)
		case "teams":
			return appendDiscussionRecord(&data.Teams, raw)
		case "states":
			return appendDiscussionRecord(&data.States, raw)
		case "labels":
			return appendDiscussionRecord(&data.Labels, raw)
		case "projects":
			var project domain.ProjectSummary
			err := unmarshalMetadataRecord(raw, &project)
			data.Projects = append(data.Projects, domain.Project{ID: project.ID, Name: project.Name, Icon: project.Icon, Color: project.Color})
			return err
		case "teamSettings":
			var settings domain.TeamSettings
			err := unmarshalMetadataRecord(raw, &settings)
			data.TeamSettings[key] = settings
			return err
		case "notificationPreferences":
			var preferences domain.NotificationPreferences
			err := unmarshalMetadataRecord(raw, &preferences)
			data.NotificationPreferences[key] = preferences
			return err
		}
		return ErrMetadataRecordQuery
	}); err != nil {
		return err
	}
	// Loading a workspace fills in the built-in state colors; so must this.
	states := domain.Bootstrap{States: data.States}
	normalize(&states)
	data.States = states.States
	return nil
}

// loadTeamDirectory reads split teams and teamSettings rows directly in tx.
// checkCollections has already verified neither collection has inline entries,
// and reading each row in one statement avoids READ COMMITTED length/slice races.
func (r *discussionWriteInputs) loadTeamDirectory(ctx context.Context) (domain.Bootstrap, error) {
	data := domain.Bootstrap{TeamSettings: map[string]domain.TeamSettings{}}
	if !r.split["teams"] && !r.split["teamSettings"] {
		return data, nil
	}
	err := r.recordRows(ctx, `field IN ('teams','teamSettings')`, nil, func(field, key string, raw []byte) error {
		switch field {
		case "teams":
			return appendDiscussionRecord(&data.Teams, raw)
		case "teamSettings":
			var settings domain.TeamSettings
			err := unmarshalMetadataRecord(raw, &settings)
			data.TeamSettings[key] = settings
			return err
		}
		return ErrMetadataRecordQuery
	})
	return data, err
}

func appendDiscussionRecord[T any](items *[]T, raw []byte) error {
	var item T
	if err := unmarshalMetadataRecord(raw, &item); err != nil {
		return err
	}
	*items = append(*items, item)
	return nil
}

// records reads metadata rows by key, a bounded number per statement.
func (r *discussionWriteInputs) records(ctx context.Context, keys map[string]map[string]bool, visit func(field, key string, raw []byte) error) error {
	for _, field := range r.inlineReferences {
		for id := range keys[field] {
			from, args := r.small.store.inlineAuthorizationRecords(r.small.workspace, field, id)
			if field == "userSettings" || field == "teamSettings" {
				from += " WHERE data IS NOT NULL"
			}
			if err := r.owner.visitProjectRouteHeaders(ctx, r.small.tx, telemetry.AuthorizationMetadataRoot, "data", from, args, func(raw []byte) error {
				return visit(field, id, raw)
			}); err != nil {
				return err
			}
		}
		delete(keys, field)
	}
	const batch = 400
	var where []string
	var args []any
	flush := func() error {
		if len(where) == 0 {
			return nil
		}
		err := r.recordRows(ctx, strings.Join(where, " OR "), args, visit)
		where, args = nil, nil
		return err
	}
	for _, field := range sortedKeys(keys) {
		for ids := sortedKeys(keys[field]); len(ids) != 0; {
			part := ids[:min(len(ids), batch)]
			ids = ids[len(part):]
			clause, values := bindBootstrapRecordKeys("record_key", part, r.small.tx.dialect == "sqlite")
			where, args = append(where, "(field='"+field+"' AND "+clause+")"), append(args, values...)
			if len(args) >= batch {
				if err := flush(); err != nil {
					return err
				}
			}
		}
	}
	return flush()
}

func (r *discussionWriteInputs) recordRows(ctx context.Context, where string, args []any, visit func(field, key string, raw []byte) error) error {
	rows, err := r.small.tx.QueryContext(ctx, `SELECT field,record_key,data FROM workspace_metadata_records WHERE workspace_key=? AND (`+where+`)`,
		append([]any{r.small.workspace}, args...)...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var field, key string
		var raw []byte
		if err := rows.Scan(&field, &key, &raw); err != nil {
			return err
		}
		if err := r.owner.reserve(ctx, uint64(len(raw))*8+1024); err != nil {
			return err
		}
		if err := visit(field, key, raw); err != nil {
			return fmt.Errorf("%s %q: %w", field, key, err)
		}
	}
	return rows.Err()
}

// Keep the entire audience in one statement, including large discussions.
func (s *SQLiteStore) pushRecipientPredicate(ids []string) (string, []any, error) {
	list, args, err := textListSelection(s.dialect, ids)
	user := s.writeNameSQL("userId")
	if s.dialect == "mysql" && len(ids) == 1 {
		// Skip JSON parsing when the ID bytes are absent. An escaped ID
		// still needs the exact comparison.
		user = "CASE WHEN LOCATE(CAST(? AS BINARY),data)>0 OR LOCATE(CHAR(92),data)>0 THEN " + user + " END"
		args = append([]any{ids[0]}, args...)
	} else if s.dialect == "postgres" && len(ids) == 1 && !strings.ContainsRune(ids[0], '\uFFFD') {
		// Check for the ID or a JSON escape before decoding. flow_utf8 can
		// supply a replacement character that is absent from the stored bytes.
		user = "CASE WHEN POSITION(convert_to(?,'UTF8') IN data)>0 OR POSITION(decode('5c','hex') IN data)>0 THEN " + user + " END"
		args = append([]any{ids[0]}, args...)
	}
	return "field='pushSubscriptions' AND " + recordJournalIdentitySQL(s.dialect, user) + " IN (" + list + ")", args, err
}

func (r *discussionWriteInputs) loadNotifications(ctx context.Context, recipients map[string]bool) error {
	a, data, issueID := r.small, r.data, r.write.IssueID
	text := a.store.jsonText
	ids := sortedKeys(recipients)
	for _, id := range ids {
		if _, ok := data.NotificationPreferences[id]; !ok {
			data.NotificationPreferences[id] = defaultNotificationPreferences(id)
		}
	}
	if r.split["pushSubscriptions"] {
		ids = slices.DeleteFunc(ids, func(id string) bool { return !data.NotificationPreferences[id].Desktop.Enabled })
		if len(ids) > 0 {
			where, args, err := a.store.pushRecipientPredicate(ids)
			if err != nil {
				return err
			}
			if err := r.recordRows(ctx, where, args, func(_, _ string, raw []byte) error {
				var item domain.PushSubscription
				if err := unmarshalMetadataRecord(raw, &item); err != nil {
					return err
				}
				if recipients[item.UserID] {
					data.PushSubscriptions = append(data.PushSubscriptions, item)
				}
				return nil
			}); err != nil {
				return err
			}
		}
	}
	// A breached SLA makes the assignee's digest email immediate.
	if r.split["issueSlas"] && len(data.Issues) == 1 && data.Issues[0].Assignee != nil && data.Issues[0].Priority != 1 {
		id := data.Issues[0].Assignee.ID
		if preferences := data.NotificationPreferences[id]; recipients[id] && preferences.EmailFormat == "digest" && preferences.ImmediateUrgent {
			if err := r.recordRows(ctx, `field='issueSlas' AND `+text("data", "issueId")+`=?`, []any{issueID}, func(_, _ string, raw []byte) error {
				return appendDiscussionRecord(&data.IssueSLAs, raw)
			}); err != nil {
				return err
			}
		}
	}
	start := 0
	if r.rows.discussion != nil {
		start = len(r.rows.discussion.raw)
	}
	stored, err := r.rows.activeDiscussionNotifications(ctx, issueID, recipients)
	if err != nil {
		return err
	}
	data.Notifications = append(data.Notifications, stored[issueID]...)
	if data.NotificationDeliveries, err = r.rows.issueNotificationDeliveries(ctx, data.Notifications); err != nil {
		return err
	}
	r.notificationRows = r.rows.discussion.raw[start:]
	r.reuseInbox = r.creation != nil && !r.rows.discussion.blobLocator
	r.notifications, r.deliveries = len(data.Notifications), len(data.NotificationDeliveries)
	return nil
}
