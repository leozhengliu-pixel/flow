package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"flow/api/internal/domain"
)

type discussionMutationKey struct{}
type discussionMutation struct {
	CommentID string
	Edit      *DiscussionWrite
}

// WithIssueCommentEdit declares the replacement body and notification scope
// of an ordinary edit. It grants no authority to use the session writer.
func WithIssueCommentEdit(ctx context.Context, edit DiscussionWrite) context.Context {
	mutation, ok := ctx.Value(discussionMutationKey{}).(discussionMutation)
	if !ok || mutation.CommentID == "" {
		return ctx
	}
	mutation.Edit = &edit
	return context.WithValue(ctx, discussionMutationKey{}, mutation)
}

type issueAncestorInputsKey struct{}

// WithIssueAncestorInputs makes a discussion mutation also load the target
// issue's ancestor chain as read-only callback inputs, so a callback that
// checks issue permissions sees the grants sub-issues inherit from their
// parents (issueRole and issuePermissionAllows walk the same chain).
func WithIssueAncestorInputs(ctx context.Context) context.Context {
	return context.WithValue(ctx, issueAncestorInputsKey{}, true)
}

func issueAncestorInputs(ctx context.Context) bool {
	enabled, _ := ctx.Value(issueAncestorInputsKey{}).(bool)
	return enabled
}

// issueAncestorLimit matches the ancestor walk of the comment action read:
// the target and at most 63 ancestors.
const issueAncestorLimit = 63

// loadIssueAncestorChain loads target's ancestors, nearest first, one record
// at a time; it stops at a missing record, a cycle or issueAncestorLimit.
func loadIssueAncestorChain(target domain.Issue, load func(id string) (storedIssueRecord, bool, error)) ([]storedIssueRecord, error) {
	chain := []storedIssueRecord{}
	seen := map[string]bool{target.ID: true}
	for parent := target.ParentID; parent != nil && *parent != "" && !seen[*parent] && len(chain) < issueAncestorLimit; {
		record, found, err := load(*parent)
		if err != nil {
			return nil, err
		}
		if !found {
			break
		}
		seen[record.issue.ID] = true
		chain = append(chain, record)
		parent = record.issue.ParentID
	}
	return chain, nil
}

func WithIssueDiscussionMutation(ctx context.Context, issueID, commentID string) context.Context {
	if commentID == "" {
		commentID = CommentCreationKey(ctx)
	}
	return context.WithValue(WithIssueRecordMutations(ctx, issueID), discussionMutationKey{}, discussionMutation{CommentID: commentID})
}

// IsIssueDiscussionMutation lets the scoped writer omit unrelated, high-volume
// metadata collections while editing one issue's discussion.
func IsIssueDiscussionMutation(ctx context.Context) bool {
	_, ok := ctx.Value(discussionMutationKey{}).(discussionMutation)
	return ok
}

// loadDiscussionComment loads the thread around commentID: its ancestors up
// to the root and every reply below that root, so thread fan-out and thread
// subscriptions see all participants. Unchanged comments are not rewritten.
func loadDiscussionComment(ctx context.Context, tx *sqlTx, workspace, issue, commentID string) (map[string][]domain.Comment, error) {
	result := map[string][]domain.Comment{}
	load := func(id string) (*domain.Comment, error) {
		var raw []byte
		err := tx.QueryRowContext(ctx, `SELECT data FROM workspace_content_records WHERE workspace_key=? AND kind='comment' AND resource_id=? AND id=?`, workspace, issue, id).Scan(&raw)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		var comment domain.Comment
		if err := json.Unmarshal(raw, &comment); err != nil {
			return nil, err
		}
		return &comment, nil
	}
	if issueCommentCreation(ctx) != nil {
		if key := CommentCreationKey(ctx); key != "" {
			existing, err := load(key)
			if err != nil {
				return nil, err
			}
			if existing != nil {
				result[issue] = []domain.Comment{*existing}
				return result, nil
			}
		}
		comments, err := loadCommentCreationThread(ctx, tx, workspace, issue, commentID, nil)
		if len(comments) > 0 {
			result[issue] = comments
		}
		return result, err
	}
	if commentID == "" {
		return result, nil
	}
	target, err := load(commentID)
	if err != nil || target == nil {
		return result, err
	}
	root := *target
	seen := map[string]bool{root.ID: true}
	ancestors := []domain.Comment{}
	for depth := 0; root.ParentID != nil && *root.ParentID != "" && depth < 16; depth++ {
		parent, err := load(*root.ParentID)
		if err != nil {
			return result, err
		}
		if parent == nil || seen[parent.ID] {
			break
		}
		ancestors = append(ancestors, root)
		seen[parent.ID] = true
		root = *parent
	}
	comments := append([]domain.Comment{root}, ancestors...)
	frontier := []string{root.ID}
	for len(frontier) > 0 && len(comments) < 1000 {
		parentID := frontier[0]
		frontier = frontier[1:]
		rows, err := tx.QueryContext(ctx, `SELECT data FROM workspace_content_records WHERE workspace_key=? AND kind='comment' AND resource_id=? AND parent_id=? ORDER BY created_at,id LIMIT 1000`, workspace, issue, parentID)
		if err != nil {
			return result, err
		}
		for rows.Next() {
			var raw []byte
			var comment domain.Comment
			if err := rows.Scan(&raw); err != nil {
				rows.Close()
				return result, err
			}
			if err := json.Unmarshal(raw, &comment); err != nil {
				rows.Close()
				return result, err
			}
			if !seen[comment.ID] {
				seen[comment.ID] = true
				comments = append(comments, comment)
				frontier = append(frontier, comment.ID)
			} else if comment.ID != root.ID {
				frontier = append(frontier, comment.ID)
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return result, err
		}
	}
	if !seen[target.ID] {
		comments = append(comments, *target)
	}
	result[issue] = comments
	return result, nil
}

func persistDiscussion(ctx context.Context, tx *sqlTx, workspace, issue, commentID string, data domain.Bootstrap) error {
	found := false
	for resource, comments := range data.Comments {
		for _, comment := range comments {
			if comment.ID == commentID {
				found = true
			}
			if err := writeContentRecord(ctx, tx, workspace, "comment", resource, comment); err != nil {
				return err
			}
		}
	}
	if commentID != "" && !found {
		if _, err := tx.ExecContext(ctx, `DELETE FROM workspace_content_records WHERE workspace_key=? AND kind='comment' AND resource_id=? AND (id=? OR parent_id=?)`, workspace, issue, commentID, commentID); err != nil {
			return err
		}
	}
	for resource, events := range data.Activities {
		for _, event := range events {
			if err := writeContentRecord(ctx, tx, workspace, "activity", resource, event); err != nil {
				return err
			}
		}
	}
	return nil
}

// Each set of recipients is independent for notification aggregation. Batching
// keeps a large thread's recipient predicate within SQL parameter limits.
func visitDiscussionAudience(where string, args []any, recipients map[string]bool, visit func(string, []any) error) error {
	if recipients == nil {
		return visit(where, args)
	}
	for users := range slices.Chunk(sortedKeys(recipients), 500) {
		filter, values := bindList("owner_id", users)
		if err := visit(where+" AND "+filter, append(append([]any(nil), args...), values...)); err != nil {
			return err
		}
	}
	return nil
}

func (s *SQLiteStore) activeDiscussionNotifications(ctx context.Context, tx *sqlTx, workspace, issue string, recipients map[string]bool) (map[string][]domain.Notification, error) {
	result := map[string][]domain.Notification{}
	where := "workspace_key=? AND kind='notification' AND resource_id=? AND status='unread' AND " + s.timestampTextKey(s.jsonText("data", "updatedAt")) + ">=?"
	err := visitDiscussionAudience(where, []any{workspace, issue, formatStoredTime(time.Now().Add(-6 * time.Hour))}, recipients, func(filter string, args []any) error {
		rows, err := tx.QueryContext(ctx, `SELECT data FROM workspace_content_records WHERE `+filter+` ORDER BY created_at,id`, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var raw []byte
			var notification domain.Notification
			if err := rows.Scan(&raw); err != nil {
				return err
			}
			if err := json.Unmarshal(raw, &notification); err != nil {
				return err
			}
			tx.recordInboxRow("notification", issue, notification.ID, raw)
			result[issue] = append(result[issue], notification)
		}
		return rows.Err()
	})
	return result, err
}
