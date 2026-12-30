package store

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

func TestDiscussionPlainEditFallback(t *testing.T) {
	f := newDiscussionWriteFixture(t)
	issue := f.issues[0]
	ops := f.operations(issue)
	if err := f.run(t, scaleResourceOutputContext(t), issue, ops[0], true); err != nil {
		t.Fatal(err)
	}
	// Direct updates default to the full thread and inbox. The declaration
	// has no effect on a different event.
	full := func(data *domain.Bootstrap, target domain.Issue) error {
		if data.HasAudience != nil || len(data.Comments[target.ID]) != 2 || len(data.ThreadSubscriptions) != 1 || len(data.Notifications) != 1 || len(data.NotificationDeliveries) != 1 || !data.NotificationPreferences[f.watcher].Inbox.Enabled {
			t.Fatal("missing full discussion inputs")
		}
		return ErrNoMutation
	}
	for _, op := range ops[2:4] {
		op.write = DiscussionWrite{Text: "Edited", PlainEdit: op.event != "comment.updated"}
		op.edit = full
		if err := f.run(t, scaleResourceOutputContext(t), issue, op, true); err != nil {
			t.Fatal(err)
		}
	}
	for _, result := range []string{"recipient", "notification", "delivery"} {
		op := ops[2]
		op.write = DiscussionWrite{Text: "Edited", PlainEdit: true}
		calls := 0
		op.edit = func(data *domain.Bootstrap, target domain.Issue) error {
			calls++
			if calls == 1 {
				if len(data.Comments[target.ID]) != 1 || len(data.ThreadSubscriptions)+len(data.Notifications)+len(data.NotificationDeliveries)+len(data.NotificationPreferences) != 0 {
					t.Fatal("plain replacement loaded an audience")
				}
				data.Comments[target.ID][0].Body = "Discarded"
				switch result {
				case "recipient":
					if data.HasAudience == nil {
						t.Fatal("missing recipient check")
					}
					*data.HasAudience = true
				case "delivery":
					data.NotificationDeliveries = append(data.NotificationDeliveries, domain.NotificationDelivery{RecipientID: f.watcher})
				default:
					data.Notifications = append(data.Notifications, domain.Notification{RecipientID: f.watcher})
				}
				return nil
			}
			if data.Comments[target.ID][0].Body != "Root" {
				t.Fatal("fallback reused callback changes")
			}
			return full(data, target)
		}
		before, seen := businessRows(t, f.view, f.ws, issue.ID), eventIDs(t, f.view, f.ws)
		if err := f.run(t, scaleResourceOutputContext(t), issue, op, true); err != nil || calls != 2 {
			t.Fatalf("fallback callbacks=%d: %v", calls, err)
		}
		if !reflect.DeepEqual(before, businessRows(t, f.view, f.ws, issue.ID)) || len(newEvents(t, f.view, f.ws, seen)) != 0 {
			t.Fatal("discarded attempt wrote rows or events")
		}
	}
}

func TestDiscussionPlainEditReferences(t *testing.T) {
	f := newDiscussionWriteFixture(t)
	issue := f.issues[0]
	const author = "deleted-author"
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "discussion references"), f.ws, "test.discussion_references", "", nil, func(data *domain.Bootstrap) error {
		data.Users = append(data.Users, domain.User{ID: author, Deleted: true})
		for i := range data.Users {
			if data.Users[i].ID == f.watcher {
				data.Users[i] = domain.User{ID: f.watcher, Deleted: true}
			}
		}
		for i, comment := range data.Comments[issue.ID] {
			if comment.ID == issue.ID+"-root" {
				data.Comments[issue.ID][i].User = domain.User{ID: author, Name: "Earlier author"}
			}
		}
		for i := range data.Issues {
			if data.Issues[i].ID == issue.ID {
				data.Issues[i].Attachments = []domain.Attachment{{ID: "file", IssueID: issue.ID, Creator: domain.User{ID: f.watcher, Name: "Earlier creator"}}}
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	op := f.operations(issue)[2]
	op.write = DiscussionWrite{Text: "Edited", PlainEdit: true}
	op.edit = func(data *domain.Bootstrap, target domain.Issue) error {
		user := data.Comments[target.ID][0].User
		if user.ID != author || !user.Deleted || len(target.Attachments) != 1 || !target.Attachments[0].Creator.Deleted || !reflect.DeepEqual(target.SubscriberIDs, issue.SubscriberIDs) {
			t.Fatal("lost current author, attachment creator or subscribers")
		}
		return ErrAuthForbidden
	}
	if err := f.run(t, scaleResourceOutputContext(t), issue, op, true); !errors.Is(err, ErrAuthForbidden) {
		t.Fatalf("wrong author: %v", err)
	}
}

func TestDiscussionPlainEditRevoked(t *testing.T) {
	f := newDiscussionWriteFixture(t)
	issue := f.issues[0]
	op := f.operations(issue)[2]
	ctx := f.admit(t, ContextWithActor(scaleResourceOutputContext(t), f.actor), DiscussionWrite{IssueID: issue.ID, CommentID: op.comment, Text: "Edited", PlainEdit: true})
	before, seen := businessRows(t, f.view, f.ws, issue.ID), eventIDs(t, f.view, f.ws)
	// SQLite holds the writer reservation by the time the callback runs.
	if f.dialect == "sqlite" {
		advanceCommentEpoch(t, t.Context(), f.scaleFixture)
	}
	calls := 0
	err := f.view.MutateWorkspace(ctx, f.ws, op.event, issue.ID, op.payload, func(data *domain.Bootstrap) error {
		calls++
		if f.dialect != "sqlite" {
			advanceCommentEpoch(t, t.Context(), f.scaleFixture)
		}
		return op.edit(data, data.Issues[0])
	})
	if !errors.Is(err, ErrResourceAccessChanged) || (calls == 1) != (f.dialect != "sqlite") {
		t.Fatalf("revoked edit callbacks=%d: %v", calls, err)
	}
	if !reflect.DeepEqual(before, businessRows(t, f.view, f.ws, issue.ID)) || len(newEvents(t, f.view, f.ws, seen)) != 0 {
		t.Fatal("revoked edit changed rows or events")
	}
}

func TestDiscussionPlainEditTarget(t *testing.T) {
	f := newDiscussionWriteFixture(t)
	issue := f.issues[0]
	op := f.operations(issue)[2]
	op.comment = issue.ID + "-reply"
	op.payload["commentId"] = op.comment
	op.write = DiscussionWrite{Text: "Edited", PlainEdit: true}
	calls, targets, locks := 0, 0, 0
	ctx := WithSQLStatementArgsObserverForTesting(scaleResourceOutputContext(t), func(q string, args []any) {
		if strings.HasPrefix(q, "SELECT 1 FROM workspace_content_records WHERE workspace_key=? AND kind='comment' AND resource_id=? AND id=?") && strings.HasSuffix(q, " FOR UPDATE") && args[2] == op.comment {
			locks++
		}
		if strings.HasPrefix(q, "SELECT 0 AS ordinal,") && len(args) >= 5 && args[2] == "comment" {
			targets += len(args) / 5
		}
	})
	op.edit = func(data *domain.Bootstrap, target domain.Issue) error {
		calls++
		comments := data.Comments[target.ID]
		if len(comments) != 1 || comments[0].ID != op.comment || comments[0].ParentID == nil || *comments[0].ParentID != issue.ID+"-root" || len(data.ThreadSubscriptions) != 0 {
			t.Fatal("expected only the selected reply with its parent reference")
		}
		comments[0].Body, comments[0].Version = "Edited", comments[0].Version+1
		f.activity(data, target, op.event, op.comment, f.at)
		return nil
	}
	if err := f.run(t, ctx, issue, op, true); err != nil || calls != 1 || targets != 1 || f.dialect != "sqlite" && locks != 1 {
		t.Fatalf("reply edit callbacks=%d targets=%d locks=%d: %v", calls, targets, locks, err)
	}
	rows, err := readContentRecords[domain.Comment](t.Context(), f.view, f.ws, "comment", &issue.ID)
	if err != nil || len(rows[issue.ID]) != 2 {
		t.Fatalf("stored thread length=%d: %v", len(rows[issue.ID]), err)
	}
	for _, c := range rows[issue.ID] {
		if c.ID == op.comment && (c.Body != "Edited" || c.Version != 2) || c.ID != op.comment && (c.Body != "Root" || c.Version != 1) {
			t.Fatal("unexpected stored thread after reply edit")
		}
	}
}
