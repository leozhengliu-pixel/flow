package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

type issueRowsFixture struct {
	edit, other *SQLiteStore
	workspace   string
	viewer      domain.User
	issue       domain.Issue
}

func (f issueRowsFixture) notice(index int) string {
	return fmt.Sprintf("%s-notice-%03d", f.issue.ID, index)
}

func (f issueRowsFixture) delivery(index int, channel string) string {
	return "delivery_" + f.notice(index) + "_" + channel
}

// issueRows is a workspace whose issue has count notifications for the
// viewer, each with a chat delivery that is due and a failed email delivery
// (the first email is on its way), edited by one server while another one works on the same database.
func issueRows(t *testing.T, bounded bool, count int) issueRowsFixture {
	t.Helper()
	fixture, issue := scaleIssuePersistenceFixture(t, nil, nil)
	workspace, at := fixture.data.Workspace.URLKey, time.Now().UTC().Add(-time.Minute)
	f := issueRowsFixture{workspace: workspace, viewer: fixture.data.Viewer, issue: issue}
	discussionWriterSeed(t, fixture, issue, at)
	if err := fixture.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), workspace, "notices.seeded", "", nil, func(data *domain.Bootstrap) error {
		data.Notifications, data.NotificationDeliveries = nil, nil
		for index := range count {
			id := f.notice(index)
			recipient := f.viewer.ID
			if index == 4 {
				recipient = "p21-person"
			}
			data.Notifications = append(data.Notifications, domain.Notification{ID: id, RecipientID: recipient, IssueID: issue.ID,
				Actor: f.viewer, Category: "comments", Type: "comment", SourceType: "comment", SourceID: issue.ID + "-root", GroupKey: id,
				OccurrenceCount: 1, LatestActorIDs: []string{f.viewer.ID}, CreatedAt: at, UpdatedAt: at})
			for channel, status := range map[string]string{"chat": "pending", "email": "failed"} {
				if index == 0 && channel == "email" {
					status = "delivering"
				}
				data.NotificationDeliveries = append(data.NotificationDeliveries, domain.NotificationDelivery{ID: f.delivery(index, channel),
					NotificationID: id, RecipientID: recipient, Channel: channel, Status: status, CreatedAt: at, UpdatedAt: at})
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	f.edit = scaleIssuePersistenceView(t, fixture, bounded, true)
	if f.edit.dialect == "sqlite" {
		f.other = fixture.SQLiteStore
		return f
	}
	other, err := OpenDatabaseContext(t.Context(), journalScaleDatabaseConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = other.Close() })
	f.other = other
	return f
}

func (f issueRowsFixture) row(t *testing.T, kind, id string, value any) bool {
	t.Helper()
	var raw []byte
	rows, err := f.other.db.QueryContext(t.Context(), `SELECT data FROM workspace_content_records WHERE workspace_key=? AND kind=? AND id=?`, f.workspace, kind, id)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return false
	}
	if err := rows.Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, value); err != nil {
		t.Fatal(err)
	}
	return true
}

func (f issueRowsFixture) status(t *testing.T, index int, channel string) string {
	t.Helper()
	var delivery domain.NotificationDelivery
	f.row(t, "delivery", f.delivery(index, channel), &delivery)
	return delivery.Status
}

// send takes a due delivery as the dispatcher does, and finishes it.
func (f issueRowsFixture) send(ctx context.Context, repo *SQLiteStore, sent *int) error {
	id := f.delivery(0, "chat")
	step := func(from, to string) error {
		return repo.MutateNotificationDelivery(ctx, f.workspace, id, func(item *domain.NotificationDelivery) error {
			if item.Status != from {
				return ErrNoMutation
			}
			item.Status, item.UpdatedAt = to, time.Now().UTC()
			return nil
		})
	}
	if err := step("pending", "delivering"); errors.Is(err, ErrNoMutation) {
		return nil
	} else if err != nil {
		return err
	}
	*sent++
	return step("delivering", "delivered")
}

// fail finishes the email that is on its way, which is tried again later.
func (f issueRowsFixture) fail(ctx context.Context) error {
	return f.other.MutateNotificationDelivery(ctx, f.workspace, f.delivery(0, "email"), func(item *domain.NotificationDelivery) error {
		if item.Status != "delivering" {
			return errors.New("the email is not on its way")
		}
		now := time.Now().UTC()
		next := now.Add(2 * time.Minute)
		item.Attempts++
		item.Status, item.Error, item.UpdatedAt, item.NextAttemptAt = "failed", "refused", now, &next
		return nil
	})
}

// retry is the callback of the person's request to send a failed one again.
func (f issueRowsFixture) retry(ctx context.Context) error {
	id := f.delivery(1, "email")
	return f.other.MutateWorkspace(WithColdWork(ctx, "workspace fixture"), f.workspace, "notification.delivery_retried", id, nil, func(data *domain.Bootstrap) error {
		index := slices.IndexFunc(data.NotificationDeliveries, func(item domain.NotificationDelivery) bool { return item.ID == id })
		if index < 0 || data.NotificationDeliveries[index].Status != "failed" {
			return errors.New("no failed delivery")
		}
		data.NotificationDeliveries[index].Status, data.NotificationDeliveries[index].UpdatedAt = "pending", time.Now().UTC()
		return nil
	})
}

// store writes a notification of the issue in a transaction that does not lock
// the issue.
func (f issueRowsFixture) store(ctx context.Context) error {
	tx, err := f.other.db.BeginTx(ctx, f.other.recordTxOptions())
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := time.Now().UTC()
	if err := writeContentRecord(ctx, tx, f.workspace, "notification", f.issue.ID, domain.Notification{ID: f.issue.ID + "-stored", RecipientID: f.viewer.ID, IssueID: f.issue.ID,
		Type: "comment", Category: "comments", GroupKey: "stored", OccurrenceCount: 1, CreatedAt: now, UpdatedAt: now}); err != nil {
		return err
	}
	return tx.Commit()
}

// add is the write of a coding approval request.
func (f issueRowsFixture) add(ctx context.Context) error {
	now := time.Now().UTC()
	return f.other.MutateWorkspace(WithColdWork(ctx, "workspace fixture"), f.workspace, "coding_session.approval_requested", f.issue.ID, nil, func(data *domain.Bootstrap) error {
		data.Notifications = append(data.Notifications, domain.Notification{ID: f.issue.ID + "-approval", RecipientID: f.viewer.ID, IssueID: f.issue.ID,
			Type: "codingApproval", Category: "mentions", SourceType: "agentSession", SourceID: "session", GroupKey: "approval", OccurrenceCount: 1, CreatedAt: now, UpdatedAt: now})
		return nil
	})
}

type issueRowsWriter struct {
	name    string
	bounded bool
	run     func(t *testing.T, f issueRowsFixture, ctx context.Context, during func(*domain.Bootstrap)) error
}

func issueRowsWriters() []issueRowsWriter {
	mutate := func(event string, payload any, prepare func(context.Context, issueRowsFixture) context.Context, change func(*domain.Bootstrap, issueRowsFixture)) func(*testing.T, issueRowsFixture, context.Context, func(*domain.Bootstrap)) error {
		return func(t *testing.T, f issueRowsFixture, ctx context.Context, during func(*domain.Bootstrap)) error {
			aggregate := f.issue.ID
			if event == "issue.batch_updated" {
				aggregate = "issue_batch_rows" // A batch names itself, not an issue.
			}
			return f.edit.MutateWorkspace(prepare(ctx, f), f.workspace, event, aggregate, payload, func(data *domain.Bootstrap) error {
				during(data)
				change(data, f)
				return nil
			})
		}
	}
	title := func(data *domain.Bootstrap, f issueRowsFixture) {
		for index := range data.Issues {
			if data.Issues[index].ID == f.issue.ID {
				data.Issues[index].Title = "Edited"
				data.Issues[index].Version++
			}
		}
	}
	record := func(ctx context.Context, f issueRowsFixture) context.Context {
		return WithIssueRecordMutations(ctx, f.issue.ID)
	}
	comment := func(ctx context.Context, f issueRowsFixture) context.Context {
		return WithIssueDiscussionMutation(ctx, f.issue.ID, f.issue.ID+"-root")
	}
	body := func(data *domain.Bootstrap, f issueRowsFixture) {
		data.Comments[f.issue.ID][0].Body = "Edited"
	}
	cold := func(next func(context.Context, issueRowsFixture) context.Context) func(context.Context, issueRowsFixture) context.Context {
		return func(ctx context.Context, f issueRowsFixture) context.Context {
			return next(WithColdWork(ctx, "workspace fixture"), f)
		}
	}
	edit := func(t *testing.T, f issueRowsFixture, ctx context.Context, during func(*domain.Bootstrap)) error {
		value := "Edited"
		_, err := f.edit.UpdateIssueRecord(ctx, f.workspace, f.issue.ID, nil, IssueMutationScope{Payload: domain.IssueUpdateInput{Title: &value}}, func(data *domain.Bootstrap, issue *domain.Issue) error {
			during(data)
			issue.Title = value
			return nil
		})
		return err
	}
	value := "Edited"
	return []issueRowsWriter{
		{"issue_record_mutation", true, edit},
		{"issue_record_mutation", false, edit},
		{"bounded_discussion_write", true, mutate("comment.updated", nil, comment, body)},
		{"comment_action_write", true, mutate("comment.actions_started", nil, func(ctx context.Context, f issueRowsFixture) context.Context {
			return ContextWithCommentActionProposal(WithIssueAncestorInputs(comment(ctx, f)), CommentActionProposal{IssueID: f.issue.ID, CommentID: f.issue.ID + "-root"})
		}, func(data *domain.Bootstrap, f issueRowsFixture) {
			now := time.Now().UTC()
			data.Comments[f.issue.ID][0].ActionsGeneratedAt = &now
		})},
		{"issue_batch_write", true, mutate("issue.batch_updated", nil, func(ctx context.Context, f issueRowsFixture) context.Context {
			return ContextWithIssueBatchUpdate(record(ctx, f), domain.IssueUpdateInput{Title: &value})
		}, title)},
		{"issue_reaction_write", true, mutate("issue.reaction_toggled", &domain.ReactionInput{Emoji: "like"}, record, func(data *domain.Bootstrap, f issueRowsFixture) {
			index := slices.IndexFunc(data.Issues, func(item domain.Issue) bool { return item.ID == f.issue.ID })
			data.Issues[index].Reactions = map[string][]string{"like": {data.Viewer.ID}}
			data.Issues[index].Version++
		})},
		{"issue_scope_mutation/discussion", false, mutate("comment.updated", nil, cold(comment), body)},
		{"issue_scope_mutation/issue", false, mutate("issue.releases_updated", nil, cold(record), title)},
		{"scoped_mutation", false, mutate("issue.recurrence_updated", nil, cold(func(ctx context.Context, f issueRowsFixture) context.Context {
			return WithMutationScope(ctx, MutationScope{IssueIDs: []string{f.issue.ID}})
		}), title)},
		{"triage_suggestion_write", true, mutate("issue.suggestions_generated", nil, func(ctx context.Context, f issueRowsFixture) context.Context {
			return ContextWithIssueSuggestionWrite(record(ctx, f), IssueSuggestionWrite{})
		}, title)},
		{"triage_suggestion_history", true, mutate("issue.suggestions_generated", nil, func(ctx context.Context, f issueRowsFixture) context.Context {
			return ContextWithIssueSuggestionWrite(record(ctx, f), IssueSuggestionWrite{HistoryHeads: true})
		}, func(data *domain.Bootstrap, f issueRowsFixture) {
			title(data, f)
			RecordIssueActivity(data, f.issue.ID, domain.ActivityEvent{ID: f.issue.ID + "-edited", Type: "issue.updated", Actor: data.Viewer, CreatedAt: time.Now().UTC(), Metadata: map[string]string{"titleBefore": "Before", "title": "Edited"}})
		})},
	}
}

func (f issueRowsFixture) context(t *testing.T) context.Context {
	return ContextWithActor(scaleResourceOutputContext(t), f.viewer)
}

func externalIssueRows(t *testing.T) {
	t.Helper()
	if driver := os.Getenv("FLOW_TEST_DATABASE_DRIVER"); driver != "mysql" && driver != "postgres" {
		t.Skip("one SQLite writer at a time")
	}
}

// Rows an edit of the issue leaves alone keep what is stored meanwhile.
func TestIssueWritesKeepRowsStoredMeanwhile(t *testing.T) {
	externalIssueRows(t)
	writers := issueRowsWriters()
	// History heads reload the chunk after the callback. Also exercise the
	// interval after that read, when the writer starts syncing comments.
	for _, writer := range writers {
		if writer.name == "triage_suggestion_history" {
			writer.name += "/sync"
			writers = append(writers, writer)
		}
	}
	for _, writer := range writers {
		t.Run(fmt.Sprintf("%s/bounded=%t", writer.name, writer.bounded), func(t *testing.T) {
			f := issueRows(t, writer.bounded, 5)
			sent, calls := 0, 0
			var erased chan error
			during := func(*domain.Bootstrap) {
				if calls++; calls > 1 {
					return
				}
				ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
				defer cancel()
				read := time.Now().UTC()
				if err := f.send(ctx, f.other, &sent); err != nil {
					t.Error("send", err)
				}
				if err := f.fail(ctx); err != nil {
					t.Error("fail", err)
				}
				if _, err := f.other.UpdateNotificationRecord(ctx, f.workspace, f.viewer.ID, f.notice(2), "notification.updated", nil, func(item *domain.Notification) { item.ReadAt = &read }); err != nil {
					t.Error("read", err)
				}
				if _, err := f.other.BatchNotificationRecords(ctx, f.workspace, f.viewer.ID, domain.NotificationBatchInput{Action: "archive", IDs: []string{f.notice(3)}}, nil); err != nil {
					t.Error("archive", err)
				}
				if err := f.store(ctx); err != nil {
					t.Error("store", err)
				}
				if writer.name == "comment_action_write" {
					// This callback runs under the row locks of its short
					// transaction. The removal may wait for the commit.
					erased = make(chan error, 1)
					go func() {
						ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
						defer cancel()
						erased <- f.other.ErasePersonFromWorkspace(ctx, f.workspace, "p21-person")
					}()
				} else if err := f.other.ErasePersonFromWorkspace(ctx, f.workspace, "p21-person"); err != nil {
					t.Error("erase", err)
				}
			}
			ctx, callback := f.context(t), during
			if writer.name == "triage_suggestion_history/sync" {
				callback = func(*domain.Bootstrap) {}
				ctx = WithSQLStatementArgsObserverForTesting(ctx, func(query string, args []any) {
					if strings.HasPrefix(query, "SELECT resource_id,id,data FROM workspace_content_records") && len(args) > 1 && args[1] == "comment" {
						during(nil)
					}
				})
			}
			err := writer.run(t, f, ctx, callback)
			if erased != nil {
				if err := <-erased; err != nil {
					t.Error("erase", err)
				}
			}
			if err != nil {
				t.Fatalf("write: %v", err)
			}
			if calls != 1 {
				t.Errorf("expected one pass over unchanged rows, got %d", calls)
			}
			var issue domain.Issue
			var read, archived, added domain.Notification
			f.row(t, "notification", f.notice(2), &read)
			f.row(t, "notification", f.notice(3), &archived)
			if raw, err := f.other.IssueRecord(t.Context(), f.workspace, f.issue.ID); err != nil {
				t.Fatal(err)
			} else {
				issue = raw
			}
			t.Logf("stored: title=%q sent=%d chat=%s read=%t archived=%t", issue.Title, sent, f.status(t, 0, "chat"), read.ReadAt != nil, archived.ArchivedAt != nil)
			if err := f.send(t.Context(), f.other, &sent); err != nil {
				t.Fatal(err)
			}
			if sent != 1 {
				t.Errorf("SENT: the message was sent %d times", sent)
			}
			var failed domain.NotificationDelivery
			f.row(t, "delivery", f.delivery(0, "email"), &failed)
			if failed.Status != "failed" || failed.NextAttemptAt == nil || failed.Attempts != 1 {
				t.Errorf("STUCK: the failed email is %q after %d attempts and is not tried again", failed.Status, failed.Attempts)
			}
			if read.ReadAt == nil {
				t.Error("READ: the notification is unread")
			}
			if archived.ArchivedAt == nil {
				t.Error("ARCHIVED: the notification is in the inbox")
			}
			if !f.row(t, "notification", f.issue.ID+"-stored", &added) {
				t.Error("STORED: the notification is gone")
			}
			if f.row(t, "notification", f.notice(4), &added) {
				t.Error("ERASED: the notification of the person is back")
			}
			if status := f.status(t, 4, "chat"); status != "" {
				t.Errorf("ERASED: a delivery to the person is back and %s", status)
			}
		})
	}
}

// An edit that sends a notification again while its message is delivered runs
// at most twice more: once for each step of the dispatcher.
func TestIssueEditAttemptsWhileAMessageIsSent(t *testing.T) {
	externalIssueRows(t)
	for _, writer := range issueRowsWriters() {
		if !slices.Contains([]string{"issue_record_mutation", "issue_scope_mutation/discussion", "scoped_mutation"}, writer.name) {
			continue
		}
		t.Run(fmt.Sprintf("%s/bounded=%t", writer.name, writer.bounded), func(t *testing.T) {
			f := issueRows(t, writer.bounded, 2)
			id, calls := f.delivery(0, "chat"), 0
			if err := writer.run(t, f, f.context(t), func(data *domain.Bootstrap) {
				if calls++; calls <= 2 {
					if err := f.other.MutateNotificationDelivery(t.Context(), f.workspace, id, func(item *domain.NotificationDelivery) error {
						if item.UpdatedAt = time.Now().UTC(); calls == 1 {
							item.Status = "delivering"
						} else {
							item.Status, item.Attempts = "delivered", item.Attempts+1
						}
						return nil
					}); err != nil {
						t.Error("deliver", err)
					}
				}
				index := slices.IndexFunc(data.NotificationDeliveries, func(item domain.NotificationDelivery) bool { return item.ID == id })
				if index < 0 {
					t.Error("the edit has no delivery")
					return
				}
				data.NotificationDeliveries[index].Status, data.NotificationDeliveries[index].UpdatedAt = "pending", time.Now().UTC()
			}); err != nil {
				t.Fatalf("write: %v", err)
			}
			var stored domain.NotificationDelivery
			f.row(t, "delivery", id, &stored)
			t.Logf("the callback ran %d times, stored %s after %d attempts", calls, stored.Status, stored.Attempts)
			if calls != 3 || stored.Status != "pending" || stored.Attempts != 1 {
				t.Error("ATTEMPTS: the edit did not run once more for each step of the dispatcher")
			}
		})
	}
}

// Commit both inbox changes after the edit reads the rows and before it stores the title.
func TestIssueEditOnOneServerKeepsRows(t *testing.T) {
	externalIssueRows(t)
	f := issueRows(t, true, 3)
	initial, err := f.other.IssueRecord(t.Context(), f.workspace, f.issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	value, sent, calls := "Edited", 0, 0
	now := time.Now().UTC()
	edited, err := f.edit.UpdateIssueRecord(f.context(t), f.workspace, f.issue.ID, &initial.Version, IssueMutationScope{Payload: domain.IssueUpdateInput{Title: &value}}, func(_ *domain.Bootstrap, issue *domain.Issue) error {
		if calls++; calls == 1 {
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			if err := f.send(ctx, f.edit, &sent); err != nil {
				return err
			}
			if _, err := f.edit.UpdateNotificationRecord(ContextWithActor(ctx, f.viewer), f.workspace, f.viewer.ID, f.notice(2), "notification.updated", nil, func(item *domain.Notification) { item.ReadAt = &now }); err != nil {
				return err
			}
		}
		issue.Title = value
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	stored, err := f.other.IssueRecord(t.Context(), f.workspace, f.issue.ID)
	if err != nil || edited.Title != value || edited.Version != initial.Version+1 || stored.Title != value || stored.Version != edited.Version {
		t.Fatalf("issue versions %d -> %d -> %d, stored title %q, err=%v", initial.Version, edited.Version, stored.Version, stored.Title, err)
	}
	var read domain.Notification
	if !f.row(t, "notification", f.notice(2), &read) || read.ReadAt == nil || !read.ReadAt.Equal(now) {
		t.Error("missing notification read time")
	}
	if err := f.send(t.Context(), f.edit, &sent); err != nil {
		t.Fatal(err)
	}
	if status := f.status(t, 0, "chat"); sent != 1 || status != "delivered" {
		t.Errorf("message sent %d times, status %q", sent, status)
	}
}

// A new occurrence of a notification of the issue waits for the edit.
func TestIssueOccurrenceWaitsForTheEdit(t *testing.T) {
	externalIssueRows(t)
	f := issueRows(t, true, 1)
	var sent int
	if err := f.send(t.Context(), f.other, &sent); err != nil || sent != 1 {
		t.Fatal(sent, err)
	}
	value, calls := "Edited", 0
	occurrence := WithIssueDiscussionMutation(context.WithoutCancel(f.context(t)), f.issue.ID, f.issue.ID+"-root")
	done := make(chan error, 1)
	if _, err := f.edit.UpdateIssueRecord(f.context(t), f.workspace, f.issue.ID, nil, IssueMutationScope{Payload: domain.IssueUpdateInput{Title: &value}}, func(_ *domain.Bootstrap, issue *domain.Issue) error {
		if calls++; calls == 1 {
			go func() {
				done <- f.other.MutateWorkspace(occurrence, f.workspace, "comment.updated", f.issue.ID, nil, func(data *domain.Bootstrap) error {
					now := time.Now().UTC()
					data.Comments[f.issue.ID][0].Body = "Again"
					data.Notifications[0].OccurrenceCount++
					data.Notifications[0].UpdatedAt = now
					for index := range data.NotificationDeliveries {
						if data.NotificationDeliveries[index].Channel == "chat" {
							data.NotificationDeliveries[index].Status, data.NotificationDeliveries[index].UpdatedAt = "pending", now
						}
					}
					return nil
				})
			}()
			select {
			case err := <-done:
				t.Error("the occurrence did not wait for the edit", err)
				done <- err
			case <-time.After(time.Second):
			}
		}
		issue.Title = value
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	var notification domain.Notification
	if !f.row(t, "notification", f.notice(0), &notification) || notification.OccurrenceCount != 2 {
		t.Errorf("expected two occurrences, got %d", notification.OccurrenceCount)
	}
	if status := f.status(t, 0, "chat"); status != "pending" {
		t.Errorf("OCCURRENCE: the delivery is %s", status)
	}
}

// The writes that store notifications of an issue, or send one again, from
// outside an edit of the issue wait for the edit.
func TestIssueNoticesWaitForTheEdit(t *testing.T) {
	externalIssueRows(t)
	writers := issueRowsWriters()
	for _, writer := range []issueRowsWriter{writers[0], writers[4]} {
		for _, kind := range []string{"approval", "retry"} {
			t.Run(writer.name+"/"+kind, func(t *testing.T) {
				f := issueRows(t, writer.bounded, 2)
				done, calls := make(chan error, 1), 0
				if err := writer.run(t, f, f.context(t), func(*domain.Bootstrap) {
					if calls++; calls > 1 {
						return
					}
					go func() {
						if kind == "retry" {
							done <- f.retry(context.WithoutCancel(t.Context()))
						} else {
							done <- f.add(context.WithoutCancel(t.Context()))
						}
					}()
					select {
					case err := <-done:
						t.Error("the write did not wait for the edit", err)
						done <- err
					case <-time.After(1500 * time.Millisecond):
					}
				}); err != nil {
					t.Fatal(err)
				}
				if err := <-done; err != nil {
					t.Fatal(err)
				}
				var added domain.Notification
				if kind == "approval" && !f.row(t, "notification", f.issue.ID+"-approval", &added) {
					t.Error("the notification is gone")
				}
				if status := f.status(t, 1, "email"); kind == "retry" && status != "pending" {
					t.Errorf("the delivery is %s", status)
				}
			})
		}
	}
}

func TestIssueEditRemovesOnlySelectedRows(t *testing.T) {
	for _, writer := range issueRowsWriters() {
		switch writer.name {
		case "issue_record_mutation", "bounded_discussion_write", "issue_scope_mutation/discussion", "issue_scope_mutation/issue", "scoped_mutation", "issue_batch_write":
		default:
			continue
		}
		t.Run(fmt.Sprintf("%s/bounded=%t", writer.name, writer.bounded), func(t *testing.T) {
			f := issueRows(t, writer.bounded, 2)
			if err := writer.run(t, f, f.context(t), func(data *domain.Bootstrap) {
				data.Notifications = slices.DeleteFunc(data.Notifications, func(n domain.Notification) bool { return n.ID == f.notice(1) })
				data.NotificationDeliveries = slices.DeleteFunc(data.NotificationDeliveries, func(d domain.NotificationDelivery) bool {
					return d.NotificationID == f.notice(1) || d.ID == f.delivery(0, "email")
				})
			}); err != nil {
				t.Fatal(err)
			}
			var n domain.Notification
			if !f.row(t, "notification", f.notice(0), &n) || f.status(t, 0, "chat") != "pending" {
				t.Error("the other notification or its chat delivery is gone")
			}
			if f.row(t, "notification", f.notice(1), &n) || f.status(t, 1, "chat") != "" || f.status(t, 1, "email") != "" || f.status(t, 0, "email") != "" {
				t.Error("a removed notification or delivery is still stored")
			}
		})
	}
}

func TestIssueEditRechecksRemovedNotification(t *testing.T) {
	externalIssueRows(t)
	f := issueRows(t, true, 1)
	calls := 0
	if err := issueRowsWriters()[0].run(t, f, f.context(t), func(data *domain.Bootstrap) {
		calls++
		if calls == 1 {
			now := time.Now().UTC()
			if _, err := f.other.UpdateNotificationRecord(t.Context(), f.workspace, f.viewer.ID, f.notice(0), "notification.updated", nil, func(n *domain.Notification) { n.ReadAt = &now }); err != nil {
				t.Fatal(err)
			}
		}
		if data.Notifications[0].ReadAt == nil {
			data.Notifications, data.NotificationDeliveries = nil, nil
		}
	}); err != nil {
		t.Fatal(err)
	}
	var n domain.Notification
	if calls != 2 || !f.row(t, "notification", f.notice(0), &n) || n.ReadAt == nil || f.status(t, 0, "chat") != "pending" {
		t.Errorf("expected one retry to keep the read notification and its delivery, got %d attempts", calls)
	}
}

func TestIssueEditRechecksErasedRecipient(t *testing.T) {
	externalIssueRows(t)
	f := issueRows(t, true, 5)
	calls := 0
	if err := issueRowsWriters()[0].run(t, f, f.context(t), func(data *domain.Bootstrap) {
		if calls++; calls == 1 {
			if err := f.other.ErasePersonFromWorkspace(t.Context(), f.workspace, "p21-person"); err != nil {
				t.Fatal(err)
			}
		}
		for i := range data.Notifications {
			if data.Notifications[i].ID == f.notice(4) {
				data.Notifications[i].OccurrenceCount++
			}
		}
	}); err != nil {
		t.Fatal(err)
	}
	var n domain.Notification
	if calls != 2 || f.row(t, "notification", f.notice(4), &n) || f.status(t, 4, "chat") != "" {
		t.Errorf("expected one retry without the erased recipient, got %d attempts", calls)
	}
}

// What an edit costs with 0, 50 and 500 notifications of the issue.
func TestIssueWriteStatementsPerNotification(t *testing.T) {
	// Total statements on main with 0, 50 and 500 notifications, measured on MySQL.
	limits := map[string][3]int{
		"issue_record_mutation":           {49, 345, 3045},
		"bounded_discussion_write":        {53, 205, 1597},
		"comment_action_write":            {53, 205, 1597},
		"issue_batch_write":               {82, 284, 2126},
		"issue_reaction_write":            {83, 285, 2127},
		"issue_scope_mutation/discussion": {54, 206, 1598},
		"issue_scope_mutation/issue":      {53, 152, 1052},
		"scoped_mutation":                 {56, 155, 1055},
		"triage_suggestion_write":         {83, 285, 2127},
		"triage_suggestion_history":       {100, 306, 2190},
	}
	for _, writer := range issueRowsWriters() {
		t.Run(fmt.Sprintf("%s/bounded=%t", writer.name, writer.bounded), func(t *testing.T) {
			for index, count := range []int{0, 50, 500} {
				f := issueRows(t, writer.bounded, count)
				total, content, writes := 0, 0, 0
				ctx := WithSQLStatementObserver(f.context(t), func(query string) {
					total++
					if strings.Contains(query, "workspace_content_records") {
						if content++; !strings.HasPrefix(strings.TrimSpace(query), "SELECT") {
							writes++
						}
					}
				})
				if err := writer.run(t, f, ctx, func(*domain.Bootstrap) {}); err != nil {
					t.Fatalf("write with %d: %v", count, err)
				}
				t.Logf("STATEMENTS %s bounded=%t notifications=%d deliveries=%d total=%d content=%d writes=%d", writer.name, writer.bounded, count, 2*count, total, content, writes)
				if limit := limits[writer.name][index]; total > limit {
					t.Errorf("%d notifications took %d statements, limit %d", count, total, limit)
				}
			}
		})
	}
}

func TestIssueInboxDeliveryAcrossChunks(t *testing.T) {
	for _, bounded := range []bool{false, true} {
		t.Run(fmt.Sprintf("bounded=%t", bounded), func(t *testing.T) {
			f := issueRows(t, bounded, 1)
			ctx := f.context(t)
			tx, err := f.edit.db.BeginTx(ctx, f.edit.recordTxOptions())
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			tx.beginIssueInbox()
			notifications := make([]domain.Notification, 501)
			for i := range notifications {
				notifications[i] = domain.Notification{ID: f.notice(i), IssueID: f.issue.ID}
			}
			notifications[500] = domain.Notification{ID: f.notice(0), IssueID: "other"}
			var deliveries []domain.NotificationDelivery
			if bounded {
				rows := f.edit.newIssueMutationRows(tx, f.workspace)
				defer rows.Close()
				deliveries, err = rows.issueNotificationDeliveries(ctx, notifications)
			} else {
				deliveries, err = issueNotificationDeliveries(ctx, tx, f.workspace, notifications)
			}
			if err != nil {
				t.Fatal(err)
			}
			data := domain.Bootstrap{NotificationDeliveries: deliveries}
			_, err = tx.mutateWithIssueInbox(&data, func(data *domain.Bootstrap) (string, error) {
				seen := map[string]int{}
				for i, d := range data.NotificationDeliveries {
					seen[d.Channel]++
					if d.Channel == "chat" && seen[d.Channel] == 1 || d.Channel == "email" && seen[d.Channel] == 2 {
						data.NotificationDeliveries[i].Status = "delivered"
					}
				}
				if seen["chat"] != 2 || seen["email"] != 2 {
					t.Fatalf("deliveries across chunks: %v", seen)
				}
				return f.issue.ID, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := tx.writeIssueInbox(ctx, f.workspace, data); err != nil {
				t.Fatal(err)
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			if chat, email := f.status(t, 0, "chat"), f.status(t, 0, "email"); chat != "pending" || email != "delivered" {
				t.Fatalf("last values: chat %s, email %s", chat, email)
			}
		})
	}
}

func TestIssueInboxRechecksRepeatedNotification(t *testing.T) {
	externalIssueRows(t)
	f := issueRows(t, true, 1)
	calls := 0
	err := issueRowsWriters()[0].run(t, f, f.context(t), func(data *domain.Bootstrap) {
		calls++
		if calls == 1 {
			now := time.Now().UTC()
			if _, err := f.other.UpdateNotificationRecord(t.Context(), f.workspace, f.viewer.ID, f.notice(0), "notification.updated", nil, func(n *domain.Notification) { n.ReadAt = &now }); err != nil {
				t.Fatal(err)
			}
		}
		next := data.Notifications[0]
		next.OccurrenceCount++
		data.Notifications = append(data.Notifications, next)
	})
	if err != nil {
		t.Fatal(err)
	}
	var n domain.Notification
	if calls != 2 || !f.row(t, "notification", f.notice(0), &n) || n.ReadAt == nil || n.OccurrenceCount != 2 {
		t.Fatalf("want one retry with the read notification, got %d attempts and %+v", calls, n)
	}
}
