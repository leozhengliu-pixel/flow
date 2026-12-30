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
)

type issueCommentCreationKey struct{}

// MutateIssueCommentCreation declares the comment and reply inputs of the
// issue discussion writer. Authorization belongs to the caller.
func (s *SQLiteStore) MutateIssueCommentCreation(ctx context.Context, workspace, issueID string, input domain.CommentCreateInput, payload any, mutate func(*domain.Bootstrap) error) error {
	parent := ""
	if input.ParentID != nil {
		parent = *input.ParentID
	}
	ctx = context.WithValue(WithIssueRecordMutations(ctx, issueID), discussionMutationKey{}, discussionMutation{CommentID: parent})
	ctx = context.WithValue(ctx, issueCommentCreationKey{}, &input)
	return s.MutateWorkspace(ctx, workspace, "comment.created", issueID, payload, mutate)
}

func issueCommentCreation(ctx context.Context) *domain.CommentCreateInput {
	input, _ := ctx.Value(issueCommentCreationKey{}).(*domain.CommentCreateInput)
	return input
}

// Only the appended comment belongs to the write. The thread preimage is a
// read-only input even when its embedded author references were refreshed.
func keepCreatedComment(data *domain.Bootstrap, issueID string, before int) error {
	comments := data.Comments[issueID]
	if len(data.Comments) != 1 || len(comments) != before+1 {
		return ErrBoundedMetadataCoverage
	}
	data.Comments[issueID] = comments[before:]
	return nil
}

// Subscription writes need only the target's path to the root.
func loadCommentAncestors(ctx context.Context, tx *sqlTx, workspace, issue, parent string) ([]domain.Comment, string, error) {
	const scope = `workspace_key=? AND kind='comment' AND resource_id=?`
	var ancestors []domain.Comment
	var root string
	for depth, id := 0, parent; depth < 16 && id != ""; depth++ {
		var head domain.Comment
		var next string
		err := tx.QueryRowContext(ctx, `SELECT id,parent_id,owner_id FROM workspace_content_records WHERE `+scope+` AND id=?`, workspace, issue, id).
			Scan(&head.ID, &next, &head.User.ID)
		if errors.Is(err, sql.ErrNoRows) {
			break
		}
		if err != nil {
			return nil, "", err
		}
		if next != "" {
			head.ParentID = &next
		}
		ancestors = append(ancestors, head)
		if next == "" {
			root = head.ID
			break
		}
		id = next
	}
	return ancestors, root, nil
}

// A reply needs the parent chain for validation and the thread's participants
// for fan-out. The content index already carries those fields for every comment.
func loadCommentCreationThread(ctx context.Context, tx *sqlTx, workspace, issue, parent string, owner *ResourceRead) ([]domain.Comment, error) {
	const scope = `workspace_key=? AND kind='comment' AND resource_id=?`
	ancestors, root, err := loadCommentAncestors(ctx, tx, workspace, issue, parent)
	if err != nil {
		return nil, err
	}
	if root == "" {
		return ancestors, nil
	}
	rows, err := tx.QueryContext(ctx, `WITH RECURSIVE thread AS (
		SELECT id,parent_id,owner_id,0 AS depth FROM workspace_content_records WHERE `+scope+` AND id=?
		UNION ALL
		SELECT c.id,c.parent_id,c.owner_id,thread.depth+1 FROM workspace_content_records c
		JOIN thread ON c.parent_id=thread.id
		WHERE c.workspace_key=? AND c.kind='comment' AND c.resource_id=? AND thread.depth<15
	) SELECT id,parent_id,owner_id FROM thread`, workspace, issue, root, workspace, issue)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var comments []domain.Comment
	for rows.Next() {
		var head domain.Comment
		var parentID string
		if err := rows.Scan(&head.ID, &parentID, &head.User.ID); err != nil {
			return nil, err
		}
		if owner != nil {
			if err := owner.reserve(ctx, uint64(len(head.ID)+len(parentID)+len(head.User.ID))*2+2048); err != nil {
				return nil, err
			}
		}
		if parentID != "" {
			head.ParentID = &parentID
		}
		comments = append(comments, head)
	}
	return comments, rows.Err()
}

func commentCreationRoot(data *domain.Bootstrap, issueID string, input *domain.CommentCreateInput) string {
	if input.ParentID == nil {
		return ""
	}
	id := *input.ParentID
	for depth := 0; depth < 16; depth++ {
		rows := data.Comments[issueID]
		index := slices.IndexFunc(rows, func(comment domain.Comment) bool { return comment.ID == id })
		if index < 0 {
			return ""
		}
		if rows[index].ParentID == nil || *rows[index].ParentID == "" {
			return id
		}
		id = *rows[index].ParentID
	}
	return ""
}

func commentCreationRecipients(data *domain.Bootstrap, issueID string, input *domain.CommentCreateInput, add func(string) error) error {
	for _, issue := range data.Issues {
		for _, userID := range issue.SubscriberIDs {
			if err := add(userID); err != nil {
				return err
			}
		}
	}
	for _, comment := range data.Comments[issueID] {
		if err := add(comment.User.ID); err != nil {
			return err
		}
	}
	for _, subscription := range data.ThreadSubscriptions {
		if err := add(subscription.UserID); err != nil {
			return err
		}
	}
	return issueHotMentionIDs(input.BodyData, add)
}

func commentCreationIssueUsers(issue domain.Issue) []string {
	users := []string{issue.Creator.ID}
	for _, user := range []*domain.User{issue.Assignee, issue.Delegate} {
		if user != nil {
			users = append(users, user.ID)
		}
	}
	return users
}

func (read *issueHotInputs) discussionMentions(ctx context.Context, body string, add func(string) error) error {
	if lower := strings.ToLower(body); strings.Contains(lower, "@") {
		index, _, _ := metadataLogicalField("users")
		return read.source.fields[index].Children(ctx, func(_ reflect.Value, user metadataLogicalNode) error {
			_, err := read.withHeader(ctx, user, []string{"ID", "Email", "Name", "DisplayName"}, func(value reflect.Value) (bool, error) {
				person := value.Interface().(domain.User)
				if domain.UserMatchesTextMention(lower, person) {
					return true, add(person.ID)
				}
				return false, nil
			})
			return err
		})
	}
	return nil
}

func (s *SQLiteStore) loadCommentCreationInputs(ctx context.Context, tx *sqlTx, read *issueHotInputs, data *domain.Bootstrap, workspace, issueID string, input *domain.CommentCreateInput) (map[string]bool, error) {
	if root := commentCreationRoot(data, issueID, input); root != "" {
		subscriptions, inline, err := s.commentCreationSubscriptions(ctx, tx, read, workspace, issueID, root)
		if err != nil {
			return nil, err
		}
		if inline {
			// Historical entries with duplicate IDs were kept inline.
			err := read.selectSlice(ctx, "threadSubscriptions", func(record metadataLogicalNode) (bool, error) {
				return read.withHeader(ctx, record, []string{"IssueID", "CommentID"}, func(value reflect.Value) (bool, error) {
					item := value.Interface().(domain.ThreadSubscription)
					return item.IssueID == issueID && item.CommentID == root, nil
				})
			})
			if err != nil {
				return nil, err
			}
			subscriptions = read.data.ThreadSubscriptions
		}
		data.ThreadSubscriptions = subscriptions
	}
	traceLoadMark(ctx, "thread_subscriptions")
	recipients, err := read.keys(ctx, data.Viewer.ID)
	if err != nil {
		return nil, err
	}
	add := func(id string) error { return read.addKey(ctx, recipients, id) }
	if err := commentCreationRecipients(data, issueID, input, add); err != nil {
		return nil, err
	}
	if err := read.discussionMentions(ctx, input.Body, add); err != nil {
		return nil, err
	}
	if err := read.selectMap(ctx, "notificationPreferences", recipients, "UserID", "Inbox", "Email", "Desktop", "Chat",
		"EmailFormat", "ImmediateUrgent", "DelayLowPriority"); err != nil {
		return nil, err
	}
	if err := read.selectSlice(ctx, "pushSubscriptions", func(record metadataLogicalNode) (bool, error) {
		return issueHotMatches(ctx, record, "UserID", recipients)
	}, "UserID", "Enabled"); err != nil {
		return nil, err
	}
	users, err := read.keys(ctx)
	if err != nil {
		return nil, err
	}
	for id := range recipients {
		// These keys are already charged by the recipient selection.
		users[id] = true
	}
	if len(data.Issues) != 0 {
		issue := data.Issues[0]
		for _, id := range commentCreationIssueUsers(issue) {
			if err := read.addKey(ctx, users, id); err != nil {
				return nil, err
			}
		}
		teams, err := read.keys(ctx, issue.Team.ID)
		if err != nil {
			return nil, err
		}
		if err := read.selectMap(ctx, "teamSettings", teams, "Timezone"); err != nil {
			return nil, err
		}
		if err := read.selectSliceByID(ctx, "teams", teams); err != nil {
			return nil, err
		}
		if err := read.selectSliceByID(ctx, "states", map[string]bool{issue.State.ID: true}); err != nil {
			return nil, err
		}
		if issue.Project != nil {
			if err := read.selectSliceByID(ctx, "projects", map[string]bool{issue.Project.ID: true}, "ID", "Name", "Icon", "Color"); err != nil {
				return nil, err
			}
		}
		if len(issue.Labels) != 0 {
			labels, err := read.keys(ctx)
			if err != nil {
				return nil, err
			}
			for _, label := range issue.Labels {
				if err := read.addKey(ctx, labels, label.ID); err != nil {
					return nil, err
				}
			}
			if err := read.selectSliceByID(ctx, "labels", labels); err != nil {
				return nil, err
			}
		}
		if issue.Assignee != nil && recipients[issue.Assignee.ID] {
			ids, err := read.keys(ctx, issue.ID)
			if err != nil {
				return nil, err
			}
			if err := read.selectSlice(ctx, "issueSlas", func(record metadataLogicalNode) (bool, error) {
				return issueHotMatches(ctx, record, "IssueID", ids)
			}, "IssueID", "Status"); err != nil {
				return nil, err
			}
		}
	}
	if err := read.selectSliceByID(ctx, "users", users); err != nil {
		return nil, err
	}
	data.Users, data.TeamSettings = read.data.Users, read.data.TeamSettings
	data.Teams, data.States, data.Projects, data.Labels = read.data.Teams, read.data.States, read.data.Projects, read.data.Labels
	data.NotificationPreferences, data.PushSubscriptions = read.data.NotificationPreferences, read.data.PushSubscriptions
	data.IssueSLAs = read.data.IssueSLAs
	return recipients, nil
}

func (s *SQLiteStore) commentCreationSubscriptions(ctx context.Context, tx *sqlTx, read *issueHotInputs, workspace, issueID, root string) ([]domain.ThreadSubscription, bool, error) {
	inline, err := metadataFieldStoredInline(ctx, tx, s.dialect, workspace, "threadSubscriptions")
	if inline || err != nil {
		return nil, inline, err
	}
	rows, err := tx.QueryContext(ctx, s.commentSubscriptionQuery(), workspace, root)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	var subscriptions []domain.ThreadSubscription
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, false, err
		}
		if read != nil {
			if err := read.reserve(ctx, uint64(len(raw))*8+1024); err != nil {
				return nil, false, err
			}
		}
		var item domain.ThreadSubscription
		if err := json.Unmarshal(raw, &item); err != nil {
			return nil, false, err
		}
		if item.IssueID == issueID && item.CommentID == root {
			subscriptions = append(subscriptions, item)
		}
	}
	return subscriptions, false, rows.Err()
}

func (s *SQLiteStore) loadLegacyCommentCreationInputs(ctx context.Context, tx *sqlTx, current domain.Bootstrap, data *domain.Bootstrap, workspace, issueID string, input *domain.CommentCreateInput) (map[string]bool, error) {
	if root := commentCreationRoot(data, issueID, input); root != "" {
		subscriptions, inline, err := s.commentCreationSubscriptions(ctx, tx, nil, workspace, issueID, root)
		if err != nil {
			return nil, err
		}
		if inline {
			for _, item := range current.ThreadSubscriptions {
				if item.IssueID == issueID && item.CommentID == root {
					subscriptions = append(subscriptions, item)
				}
			}
		}
		data.ThreadSubscriptions = subscriptions
	}
	traceLoadMark(ctx, "thread_subscriptions")
	recipients := map[string]bool{data.Viewer.ID: true}
	if err := commentCreationRecipients(data, issueID, input, func(id string) error {
		recipients[id] = true
		return nil
	}); err != nil {
		return nil, err
	}
	if lower := strings.ToLower(input.Body); strings.Contains(lower, "@") {
		for _, user := range current.Users {
			if domain.UserMatchesTextMention(lower, user) {
				recipients[user.ID] = true
			}
		}
	}
	data.NotificationPreferences = make(map[string]domain.NotificationPreferences, len(recipients))
	for userID := range recipients {
		if preferences, ok := current.NotificationPreferences[userID]; ok {
			data.NotificationPreferences[userID] = preferences
		}
	}
	for _, subscription := range current.PushSubscriptions {
		if recipients[subscription.UserID] {
			data.PushSubscriptions = append(data.PushSubscriptions, subscription)
		}
	}
	var issueUsers []string
	if len(data.Issues) != 0 {
		issue := data.Issues[0]
		issueUsers = commentCreationIssueUsers(issue)
		data.TeamSettings = map[string]domain.TeamSettings{issue.Team.ID: current.TeamSettings[issue.Team.ID]}
		for _, team := range current.Teams {
			if team.ID == issue.Team.ID {
				data.Teams = append(data.Teams, team)
			}
		}
		for _, state := range current.States {
			if state.ID == issue.State.ID {
				data.States = append(data.States, state)
			}
		}
		for _, label := range current.Labels {
			if slices.ContainsFunc(issue.Labels, func(item domain.IssueLabel) bool { return item.ID == label.ID }) {
				data.Labels = append(data.Labels, label)
			}
		}
		if issue.Project != nil {
			for _, project := range current.Projects {
				if project.ID == issue.Project.ID {
					data.Projects = append(data.Projects, domain.Project{ID: project.ID, Name: project.Name, Icon: project.Icon, Color: project.Color})
				}
			}
		}
		if issue.Assignee != nil && recipients[issue.Assignee.ID] {
			for _, sla := range current.IssueSLAs {
				if sla.IssueID == issueID {
					data.IssueSLAs = append(data.IssueSLAs, sla)
				}
			}
		}
	}
	for _, user := range current.Users {
		if recipients[user.ID] || slices.Contains(issueUsers, user.ID) {
			data.Users = append(data.Users, user)
		}
	}
	return recipients, nil
}

const issueCommentSubscriptionIndexVersion = 49

// The notification callback uses subscriptions as a set. Asking SQL for
// collection order can lead it to scan the entire collection in order.
const commentSubscriptionLookupSQL = `SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='threadSubscriptions' AND `
const sqliteCommentSubscriptionKey = `json_extract(data,'$.commentId')`
const mysqlCommentSubscriptionKey = `issue_comment_subscription_key`
const postgresCommentSubscriptionKey = `flow_comment_subscription_key(data)`

func (s *SQLiteStore) commentSubscriptionQuery() string {
	switch s.dialect {
	case "mysql":
		// Derive the lookup key from the bound comment ID using the same digest
		// as the generated column. Keeping the column bare allows an index seek.
		return commentSubscriptionLookupSQL + mysqlCommentSubscriptionKey + `=UNHEX(SHA2(CAST(? AS BINARY),256))`
	case "postgres":
		return commentSubscriptionLookupSQL + postgresCommentSubscriptionKey + `=? ORDER BY record_key COLLATE "C"`
	default:
		return commentSubscriptionLookupSQL + sqliteCommentSubscriptionKey + `=?`
	}
}

func (s *SQLiteStore) ensureIssueCommentSubscriptionIndex(ctx context.Context) error {
	applied, err := s.migrationApplied(ctx, issueCommentSubscriptionIndexVersion)
	if err != nil || applied {
		return err
	}
	var statements []string
	switch s.dialect {
	case "mysql":
		// A typed column lets MySQL match the indexed key directly in the lookup.
		if _, err := s.db.ExecContext(ctx, `ALTER TABLE workspace_metadata_records ADD COLUMN `+mysqlCommentSubscriptionKey+` BINARY(32)
			GENERATED ALWAYS AS (CASE WHEN field='threadSubscriptions' THEN UNHEX(SHA2(JSON_UNQUOTE(JSON_EXTRACT(CONVERT(data USING utf8mb4),'$.commentId')),256)) END) VIRTUAL`); err != nil &&
			!strings.Contains(strings.ToLower(err.Error()), "duplicate column") {
			return err
		}
		statements = []string{`CREATE INDEX issue_comment_subscription_idx ON workspace_metadata_records(workspace_key,field,` + mysqlCommentSubscriptionKey + `)`}
	case "postgres":
		// The decoder's repair version handles previously invalid UTF-8.
		// Both versions return identical text for valid stored subscriptions.
		// Keep the schema path available when PostgreSQL maintains the index.
		statements = []string{
			`CREATE OR REPLACE FUNCTION flow_comment_subscription_key(body BYTEA) RETURNS TEXT IMMUTABLE LANGUAGE SQL
				SET search_path FROM CURRENT AS $$ SELECT flow_utf8(body)::json ->> 'commentId' $$`,
			`CREATE INDEX IF NOT EXISTS issue_comment_subscription_idx ON workspace_metadata_records(workspace_key, (` + postgresCommentSubscriptionKey + `)) WHERE field='threadSubscriptions'`,
		}
	default:
		statements = []string{`CREATE INDEX IF NOT EXISTS issue_comment_subscription_idx ON workspace_metadata_records(workspace_key, (` + sqliteCommentSubscriptionKey + `)) WHERE field='threadSubscriptions'`}
	}
	if err := s.applyMigrationStatements(ctx, statements); err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO schema_migrations(version,name,applied_at) VALUES(?,?,?)`,
		issueCommentSubscriptionIndexVersion, "issue comment thread lookup", formatStoredTime(time.Now()))
	return err
}
