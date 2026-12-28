package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

type discussionWriteFixture struct {
	scaleFixture
	view    *SQLiteStore
	ws      string
	actor   domain.User
	session string
	watcher string
	issues  []domain.Issue
	at      time.Time
}

// newDiscussionWriteFixture seeds two issues that differ only in their IDs, so
// that the two writers can be compared on one workspace.
func newDiscussionWriteFixture(t *testing.T) *discussionWriteFixture {
	t.Helper()
	return newDiscussionThreadFixture(t, true)
}

func newDiscussionThreadFixture(t *testing.T, subscribed bool) *discussionWriteFixture {
	t.Helper()
	return seedDiscussionThread(t, journalScaleDatabase(t), subscribed)
}

func seedDiscussionThread(t *testing.T, database scaleFixture, subscribed bool) *discussionWriteFixture {
	t.Helper()
	f := &discussionWriteFixture{scaleFixture: database}
	f.ws, f.actor = f.data.Workspace.URLKey, f.data.Viewer
	f.at = time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	_, session, err := f.createSession(t.Context(), f.actor)
	if err != nil {
		t.Fatal(err)
	}
	f.session, f.watcher = session, idgen.New("user_")
	for i, letter := range []string{"a", "b"} {
		f.issues = append(f.issues, domain.Issue{ID: "issue_" + letter + strings.TrimPrefix(f.watcher, "user_"), Title: "Target", Version: 1, Number: i + 1,
			Identifier: fmt.Sprintf("DISC-%d", i+1), Team: f.data.Teams[0], State: f.data.States[0], Creator: f.actor, CreatedAt: f.at, UpdatedAt: f.at, SubscriberIDs: []string{f.actor.ID, f.watcher}})
	}
	if err := f.ImportIssues(t.Context(), f.ws, f.issues); err != nil {
		t.Fatal(err)
	}
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "discussion fixture"), f.ws, "test.discussion_fixture", "", nil, func(data *domain.Bootstrap) error {
		// Defaults filled in on load carry the time of that load.
		settings, preferences := defaultUserSettings(f.watcher), defaultNotificationPreferences(f.watcher)
		settings.UpdatedAt, preferences.UpdatedAt = f.at, f.at
		data.UserSettings[f.watcher], data.NotificationPreferences[f.watcher] = settings, preferences
		data.Users = append(data.Users, domain.User{ID: f.watcher, Name: "Watcher", DisplayName: "Watcher", Email: "watcher@example.test", Active: true})
		for _, issue := range f.issues {
			root := issue.ID + "-root"
			data.Comments[issue.ID] = []domain.Comment{
				{ID: root, Version: 1, Body: "Root", User: f.actor, CreatedAt: f.at, Reactions: map[string][]string{}},
				{ID: issue.ID + "-reply", Version: 1, Body: "Reply", ParentID: &root, User: f.actor, CreatedAt: f.at, Reactions: map[string][]string{}},
			}
			if !subscribed {
				continue
			}
			data.ThreadSubscriptions = append(data.ThreadSubscriptions, domain.ThreadSubscription{ID: issue.ID + "-watch", UserID: f.watcher, IssueID: issue.ID, CommentID: root, State: "subscribed", CreatedAt: f.at, UpdatedAt: f.at})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if report, err := f.PrepareBoundedMetadata(t.Context()); err != nil || !report.Ready {
		t.Fatalf("prepare: %+v %v", report, err)
	}
	f.view = coldIncrementalReloadedView(t, f.scaleFixture, f.ws)
	return f
}

func (f *discussionWriteFixture) admit(t *testing.T, ctx context.Context, write DiscussionWrite) context.Context {
	t.Helper()
	epoch, err := readAuthzEpoch(ctx, f.db, f.data.Workspace.ID)
	if err != nil {
		t.Fatal(err)
	}
	write.Session = f.session
	return WithDiscussionWrite(WithWriteAuthority(ctx, &WriteAuthority{workspace: f.ws, workspaceID: f.data.Workspace.ID, actor: f.actor.ID, epoch: epoch}), write)
}

type discussionOperation struct {
	event, comment string
	payload        map[string]any
	input          *domain.CommentCreateInput
	write          DiscussionWrite
	edit           func(*domain.Bootstrap, domain.Issue) error
}

// notify stands in for the handler's notification builder.
func (f *discussionWriteFixture) notify(data *domain.Bootstrap, issue domain.Issue, comment, activity string, at time.Time) {
	preferences := data.NotificationPreferences[f.watcher]
	if !slices.ContainsFunc(data.Users, func(user domain.User) bool { return user.ID == f.watcher }) || !preferences.Inbox.Enabled {
		return
	}
	group := f.watcher + ":" + issue.ID + ":comments"
	for i := range data.Notifications {
		if item := &data.Notifications[i]; item.GroupKey == group && item.ReadAt == nil {
			item.OccurrenceCount++
			item.CommentID, item.UpdatedAt = comment, at
			for j := range data.NotificationDeliveries {
				if data.NotificationDeliveries[j].NotificationID == item.ID {
					data.NotificationDeliveries[j].UpdatedAt = at
				}
			}
			return
		}
	}
	id := "notification_" + activity
	data.Notifications = append(data.Notifications, domain.Notification{ID: id, RecipientID: f.watcher, Type: "comment", Category: "comments", GroupKey: group,
		OccurrenceCount: 1, LatestActorIDs: []string{f.actor.ID}, SourceType: "comment", SourceID: comment, IssueID: issue.ID, CommentID: comment, ActivityID: activity,
		Actor: data.Viewer, CreatedAt: at, UpdatedAt: at})
	data.NotificationDeliveries = append(data.NotificationDeliveries, domain.NotificationDelivery{ID: "delivery_" + id + "_email", NotificationID: id, RecipientID: f.watcher,
		Channel: "email", Status: "digest", CreatedAt: at, UpdatedAt: at})
}

func (f *discussionWriteFixture) activity(data *domain.Bootstrap, issue domain.Issue, event, comment string, at time.Time) string {
	id := "activity_" + issue.ID + "_" + event + at.Format("150405")
	RecordIssueActivity(data, issue.ID, domain.ActivityEvent{ID: id, Type: event, Actor: data.Viewer, Metadata: map[string]string{"commentId": comment}, CreatedAt: at})
	return id
}

func (f *discussionWriteFixture) operations(issue domain.Issue) []discussionOperation {
	root := issue.ID + "-root"
	create := func(suffix string, parent *string, at time.Time) discussionOperation {
		id := issue.ID + suffix
		input := domain.CommentCreateInput{Body: "New" + suffix, ParentID: parent}
		return discussionOperation{event: "comment.created", input: &input, payload: map[string]any{"body": input.Body, "commentId": id}, edit: func(data *domain.Bootstrap, issue domain.Issue) error {
			data.Comments[issue.ID] = append(data.Comments[issue.ID], domain.Comment{ID: id, Version: 1, Body: input.Body, ParentID: parent, User: data.Viewer, CreatedAt: at, Reactions: map[string][]string{}})
			f.notify(data, issue, id, f.activity(data, issue, "comment.created", id, at), at)
			return nil
		}}
	}
	edit := func(event, comment string, at time.Time, change func(*domain.Comment)) discussionOperation {
		return discussionOperation{event: event, comment: comment, payload: map[string]any{"commentId": comment}, edit: func(data *domain.Bootstrap, issue domain.Issue) error {
			index := slices.IndexFunc(data.Comments[issue.ID], func(item domain.Comment) bool { return item.ID == comment })
			if index < 0 {
				return errors.New("comment is missing")
			}
			change(&data.Comments[issue.ID][index])
			if event != "comment.reaction_toggled" {
				f.notify(data, issue, comment, f.activity(data, issue, event, comment, at), at)
			}
			return nil
		}}
	}
	at := func(minute int) time.Time { return f.at.Add(time.Duration(minute) * time.Minute) }
	return []discussionOperation{
		create("-top", nil, at(1)),
		create("-answer", &root, at(2)),
		edit("comment.updated", root, at(3), func(c *domain.Comment) { c.Body, c.Version = "Edited", c.Version+1 }),
		edit("comment.resolved", root, at(4), func(c *domain.Comment) { c.Resolved, c.Version = true, c.Version+1 }),
		edit("comment.reaction_toggled", issue.ID+"-reply", at(5), func(c *domain.Comment) { c.Reactions = map[string][]string{"+1": {f.actor.ID}} }),
		{event: "comment.thread_subscription", comment: issue.ID + "-reply", payload: map[string]any{"commentId": root, "state": "muted"}, edit: func(data *domain.Bootstrap, issue domain.Issue) error {
			data.ThreadSubscriptions = append(data.ThreadSubscriptions, domain.ThreadSubscription{ID: issue.ID + "-own", UserID: f.actor.ID, IssueID: issue.ID, CommentID: root, State: "muted", CreatedAt: at(6), UpdatedAt: at(6)})
			return nil
		}},
		{event: "issue.reaction_toggled", payload: map[string]any{"emoji": "+1"}, edit: func(data *domain.Bootstrap, issue domain.Issue) error {
			data.Issues[0].Reactions = map[string][]string{"+1": {f.actor.ID}}
			data.Issues[0].Version++
			data.Issues[0].UpdatedAt = at(7)
			return nil
		}},
		{event: "comment.deleted", comment: root, payload: map[string]any{"commentId": root}, edit: func(data *domain.Bootstrap, issue domain.Issue) error {
			data.Comments[issue.ID] = slices.DeleteFunc(data.Comments[issue.ID], func(c domain.Comment) bool {
				return c.ID == root || c.ParentID != nil && *c.ParentID == root
			})
			data.ThreadSubscriptions = slices.DeleteFunc(data.ThreadSubscriptions, func(item domain.ThreadSubscription) bool {
				return item.IssueID == issue.ID && item.CommentID == root
			})
			f.activity(data, issue, "comment.deleted", root, at(8))
			return nil
		}},
	}
}

func (f *discussionWriteFixture) run(t *testing.T, ctx context.Context, issue domain.Issue, op discussionOperation, admitted bool) error {
	t.Helper()
	ctx = ContextWithActor(ctx, f.actor)
	mutate := func(data *domain.Bootstrap) error {
		if len(data.Issues) != 1 {
			return errors.New("issue is missing")
		}
		return op.edit(data, data.Issues[0])
	}
	if admitted {
		op.write.IssueID, op.write.CommentID = issue.ID, op.comment
		ctx = f.admit(t, ctx, op.write)
	}
	if op.input != nil {
		return f.view.MutateIssueCommentCreation(ctx, f.ws, issue.ID, *op.input, op.payload, mutate)
	}
	if !admitted {
		ctx = WithIssueRecordMutations(ctx, issue.ID)
		if op.event != "issue.reaction_toggled" {
			ctx = WithIssueDiscussionMutation(ctx, issue.ID, op.comment)
		}
	}
	return f.view.MutateWorkspace(ctx, f.ws, op.event, issue.ID, op.payload, mutate)
}

func TestDiscussionWriteChecksIssueReaders(t *testing.T) {
	f := newDiscussionWriteFixture(t)
	issue := f.issues[0]
	op := f.operations(issue)[0]
	edit := op.edit
	op.edit = func(data *domain.Bootstrap, target domain.Issue) error {
		if data.IssueReaders == nil {
			return errors.New("missing issue readers")
		}
		// Only the actor has a membership. The watcher is a directory entry.
		readers := data.IssueReaders(target, []domain.User{f.actor, {ID: f.watcher}})
		if !readers[f.actor.ID] || readers[f.watcher] {
			return fmt.Errorf("unexpected issue readers %v", readers)
		}
		return edit(data, target)
	}
	if err := f.run(t, scaleResourceOutputContext(t), issue, op, true); err != nil {
		t.Fatal(err)
	}
}

// Rows, events and realtime payloads are those of the ordinary writer.
func TestDiscussionWriteMatchesOrdinaryWriter(t *testing.T) {
	f := newDiscussionWriteFixture(t)
	var realtime []any
	f.view.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) {
		realtime = append(realtime, []any{event.Type, event.AggregateID, event.ActorID, event.Payload})
	})
	reference, admitted := f.operations(f.issues[0]), f.operations(f.issues[1])
	for i := range reference {
		var results [2]string
		for j, op := range []discussionOperation{reference[i], admitted[i]} {
			issue, seen := f.issues[j], eventIDs(t, f.view, f.ws)
			realtime = nil
			if err := f.run(t, scaleResourceOutputContext(t), issue, op, j == 1); err != nil {
				t.Fatalf("%s admitted=%v: %v", op.event, j == 1, err)
			}
			business := businessRows(t, f.view, f.ws, issue.ID)
			business.Content = slices.DeleteFunc(business.Content, func(row any) bool {
				raw, _ := json.Marshal(row)
				return !strings.Contains(string(raw), issue.ID)
			})
			threads, err := f.view.subscriptionsOf(t.Context(), f.ws, issue.ID)
			if err != nil {
				t.Fatal(err)
			}
			raw, err := json.Marshal([]any{business.IssueVersion, business.Issue, business.Content, threads, newEvents(t, f.view, f.ws, seen), realtime})
			if err != nil {
				t.Fatal(err)
			}
			results[j] = strings.NewReplacer(issue.ID, "issue", issue.Identifier, "identifier", fmt.Sprintf(`"number":%d`, issue.Number), `"number":0`).Replace(string(raw))
		}
		if results[0] != results[1] {
			t.Errorf("%s differs\nordinary %s\nadmitted %s", reference[i].event, results[0], results[1])
		}
	}
	// The one metadata change this replica could install is installed.
	coldIncrementalAssertExact(t, f.scaleFixture, f.view, f.ws, "after thread subscriptions")
}

func (s *SQLiteStore) subscriptionsOf(ctx context.Context, workspace, issue string) ([]domain.ThreadSubscription, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='threadSubscriptions' ORDER BY record_key`, workspace)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []domain.ThreadSubscription
	for rows.Next() {
		var raw []byte
		var item domain.ThreadSubscription
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(raw, &item); err != nil {
			return nil, err
		}
		if item.IssueID == issue {
			result = append(result, item)
		}
	}
	return result, rows.Err()
}

// A replica that is behind and stays behind serves the write from SQL, while
// another writer holds the process lock and the installed image never moves.
func TestDiscussionWriteOnReplicaBehind(t *testing.T) {
	f := newDiscussionWriteFixture(t)
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "peer rename"), f.ws, "test.peer_rename", "", nil, func(data *domain.Bootstrap) error {
		for i := range data.Teams {
			data.Teams[i].Name = "Renamed by a peer"
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	installed := f.view.metadataResidency.logical[f.ws]
	if stamp, err := readMetadataStamp(t.Context(), f.db, f.ws); err != nil || stamp == installed.Stamp() {
		t.Fatalf("the replica is not behind: %v", err)
	}
	var realtime []domain.RealtimeEvent
	f.view.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) { realtime = append(realtime, event) })
	f.view.writeMu.Lock()
	defer f.view.writeMu.Unlock()
	ctx, cancel := context.WithTimeout(scaleResourceOutputContext(t), 30*time.Second)
	defer cancel()
	operations := f.operations(f.issues[0])
	for _, op := range operations {
		if err := f.run(t, ctx, f.issues[0], op, true); err != nil {
			t.Fatalf("%s: %v", op.event, err)
		}
	}
	if f.view.metadataResidency.logical[f.ws] != installed {
		t.Fatal("the request replaced the installed image")
	}
	if len(realtime) != len(operations) {
		t.Fatalf("published %d events, want %d", len(realtime), len(operations))
	}
	for _, event := range realtime {
		if !strings.Contains(string(event.Payload), "Renamed by a peer") {
			t.Fatalf("%s carries the installed team name: %s", event.Type, event.Payload)
		}
	}
	for _, scope := range [][2]string{{"notification", f.issues[0].ID}, {"delivery", ""}} {
		var count int
		if err := f.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM workspace_content_records WHERE workspace_key=? AND kind=? AND resource_id=? AND owner_id=?`, f.ws, scope[0], scope[1], f.watcher).Scan(&count); err != nil || count != 1 {
			t.Fatalf("%s rows=%d: %v", scope[0], count, err)
		}
	}
}

// Losing access between the admission and the commit stores and publishes
// nothing, whichever record carried it.
func TestDiscussionWriteRevokedBeforeCommit(t *testing.T) {
	for _, during := range []bool{false, true} {
		for _, scenario := range []string{"epoch", "session"} {
			name := scenario + " after admission"
			if during {
				name = scenario + " during the write"
			}
			t.Run(name, func(t *testing.T) {
				f := newDiscussionWriteFixture(t)
				if during && (f.dialect == "sqlite" || scenario == "session") {
					t.Skip("the write already holds the row this revocation changes; see TestDiscussionWriteHoldsSession")
				}
				published := 0
				f.view.SetRealtimeSink(func(string, domain.RealtimeEvent) { published++ })
				issue := f.issues[0]
				revoke := func() {
					ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
					defer cancel()
					if scenario == "epoch" {
						advanceCommentEpoch(t, ctx, f.scaleFixture)
					} else if err := f.Logout(ctx, f.session); err != nil {
						t.Fatal(err)
					}
				}
				before, seen := businessRows(t, f.view, f.ws, issue.ID), eventIDs(t, f.view, f.ws)
				for _, op := range f.operations(issue)[:1] {
					calls := 0
					ctx := f.admit(t, ContextWithActor(scaleResourceOutputContext(t), f.actor), DiscussionWrite{IssueID: issue.ID, CommentID: op.comment})
					if !during {
						revoke()
					}
					err := f.view.MutateIssueCommentCreation(ctx, f.ws, issue.ID, *op.input, op.payload, func(data *domain.Bootstrap) error {
						calls++
						if during {
							revoke()
						}
						return op.edit(data, data.Issues[0])
					})
					if !errors.Is(err, ErrAuthForbidden) && !errors.Is(err, ErrResourceAccessChanged) {
						t.Fatalf("revoked write returned %v", err)
					}
					if during != (calls == 1) && scenario == "epoch" {
						t.Fatalf("callbacks=%d", calls)
					}
				}
				if after := businessRows(t, f.view, f.ws, issue.ID); !reflect.DeepEqual(before, after) || published != 0 || len(newEvents(t, f.view, f.ws, seen)) != 0 {
					t.Fatal("a refused write left something behind")
				}
			})
		}
	}
}

// A session that ends during the write: the logout waits for the commit, so
// the write counts as made before it, and the next write is refused.
func TestDiscussionWriteHoldsSession(t *testing.T) {
	f := newDiscussionWriteFixture(t)
	if f.dialect == "sqlite" {
		t.Skip("SQLite admits one writer at a time")
	}
	issue, operations := f.issues[0], f.operations(f.issues[0])
	seen := eventIDs(t, f.view, f.ws)
	loggedOut, overtook := make(chan error, 1), errors.New("the logout did not wait for the write")
	calls, edit := 0, operations[0].edit
	operations[0].edit = func(data *domain.Bootstrap, issue domain.Issue) error {
		if calls++; calls == 1 {
			go func() { loggedOut <- f.Logout(t.Context(), f.session) }()
		}
		select {
		case err := <-loggedOut:
			return errors.Join(overtook, err)
		case <-time.After(time.Second):
		}
		return edit(data, issue)
	}
	if err := f.run(t, scaleResourceOutputContext(t), issue, operations[0], true); err != nil {
		t.Fatal(err)
	}
	if err := <-loggedOut; err != nil {
		t.Fatal(err)
	}
	if events := newEvents(t, f.view, f.ws, seen); len(events) != 1 {
		t.Fatalf("the write stored %d events", len(events))
	}
	before, seen := businessRows(t, f.view, f.ws, issue.ID), eventIDs(t, f.view, f.ws)
	if err := f.run(t, scaleResourceOutputContext(t), issue, operations[1], true); !errors.Is(err, ErrAuthForbidden) {
		t.Fatalf("a write after the logout returned %v", err)
	}
	if after := businessRows(t, f.view, f.ws, issue.ID); !reflect.DeepEqual(before, after) || len(newEvents(t, f.view, f.ws, seen)) != 0 {
		t.Fatal("a refused write left something behind")
	}
}

// native binds a plain comment to its authorization snapshot.
func (f *discussionWriteFixture) native(t *testing.T, ctx context.Context, issue string, input domain.CommentCreateInput, merge func(*domain.Bootstrap)) context.Context {
	t.Helper()
	_, access, err := f.view.IssueQueryAccess(t.Context(), f.ws, f.actor.ID)
	if err != nil {
		t.Fatal(err)
	}
	read, err := f.view.BeginIssueWriteAuthorizationRead(ctx, f.actor.ID, nil, IssueWriteAuthorizationRequest{
		Query: IssueRecordQuery{Workspace: f.ws, Access: &access}, IDs: []string{issue}, CommentCreationIssueID: issue,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(read.Close)
	if ctx, err = read.Context(ctx); err != nil {
		t.Fatal(err)
	}
	if merge == nil {
		ctx = read.nativeCommentContext(ctx, f.session, issue, input, false)
	} else {
		ctx, _ = read.WithNativeCommentNotifications(ctx, f.session, issue, input, merge)
	}
	if ctx.Value(nativeCommentSessionKey{}) == nil {
		t.Fatal("the snapshot writer was not selected")
	}
	return ctx
}

// Both comment paths retry authorization when an unrelated policy changes.
func TestDiscussionWriteAuthorizesAgainAfterPolicyChange(t *testing.T) {
	for _, writer := range []string{"snapshot", "ordinary"} {
		t.Run(writer, func(t *testing.T) {
			f := newDiscussionWriteFixture(t)
			if f.dialect == "sqlite" && writer == "ordinary" {
				t.Skip("SQLite admits one writer at a time")
			}
			issue := f.issues[0]
			issue.ID, issue.Number, issue.Identifier = idgen.New("issue_"), 3, "DISC-3"
			if err := f.ImportIssues(t.Context(), f.ws, []domain.Issue{issue}); err != nil {
				t.Fatal(err)
			}
			if writer == "ordinary" {
				// More notifications than the snapshot path merges.
				tx, err := f.db.BeginTx(t.Context(), f.recordTxOptions())
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Rollback()
				for i := range commentHistoryLimit + 1 {
					id := fmt.Sprintf("%s-old-%03d", issue.ID, i)
					if err := writeContentRecord(t.Context(), tx, f.ws, "notification", issue.ID, domain.Notification{ID: id, RecipientID: f.watcher, Type: "comment", Category: "comments",
						GroupKey: id, IssueID: issue.ID, ReadAt: &f.at, ArchivedAt: &f.at, CreatedAt: f.at, UpdatedAt: f.at}); err != nil {
						t.Fatal(err)
					}
				}
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
			}
			before, seen := businessRows(t, f.view, f.ws, issue.ID), eventIDs(t, f.view, f.ws)
			input, id := domain.CommentCreateInput{Body: "Still allowed"}, issue.ID+"-new"
			calls := 0
			write := func(retry *NativeCommentRetry) error {
				activity := ""
				ctx := f.native(t, ContextWithActor(scaleResourceOutputContext(t), f.actor), issue.ID, input, func(data *domain.Bootstrap) {
					f.notify(data, data.Issues[0], id, activity, f.at)
				})
				if retry != nil {
					ctx = retry.Context(ctx)
				}
				return f.view.MutateIssueCommentCreation(ctx, f.ws, issue.ID, input, map[string]any{"body": input.Body, "commentId": id}, func(data *domain.Bootstrap) error {
					if calls++; calls == 1 {
						advanceCommentEpoch(t, t.Context(), f.scaleFixture)
					}
					data.Comments[issue.ID] = append(data.Comments[issue.ID], domain.Comment{ID: id, Version: 1, Body: input.Body, User: data.Viewer, CreatedAt: f.at, Reactions: map[string][]string{}})
					activity = f.activity(data, data.Issues[0], "comment.created", id, f.at)
					return nil
				})
			}
			err := write(nil)
			retry, ok := err.(*NativeCommentRetry)
			if !ok || calls != 1 {
				t.Fatalf("after %d callbacks: %T %v", calls, err, err)
			}
			if after := businessRows(t, f.view, f.ws, issue.ID); !reflect.DeepEqual(before, after) || len(newEvents(t, f.view, f.ws, seen)) != 0 {
				t.Fatal("the interrupted write left something behind")
			}
			if err := write(retry); err != nil || calls != 2 {
				t.Fatalf("after %d callbacks: %v", calls, err)
			}
			var stored int
			if err := f.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM workspace_content_records WHERE workspace_key=? AND kind='comment' AND resource_id=?`, f.ws, issue.ID).Scan(&stored); err != nil || stored != 1 || len(newEvents(t, f.view, f.ws, seen)) != 1 {
				t.Fatalf("stored %d comments: %v", stored, err)
			}
		})
	}
}

// A logout or a member's removal holds the session and then moves the epoch.
// Every comment writer waits for the session before it holds anything else, so
// the two never wait for each other.
func TestDiscussionWriteWaitsForRemoval(t *testing.T) {
	// The callbacks that run before the write needs the session.
	for writer, callbacks := range map[string]int{"record": 0, "snapshot": 1, "ordinary": 0} {
		t.Run(writer, func(t *testing.T) {
			f := newDiscussionWriteFixture(t)
			if f.dialect == "sqlite" {
				t.Skip("SQLite admits one writer at a time")
			}
			issue, op := f.issues[0], f.operations(f.issues[0])[0]
			ctx := ContextWithActor(scaleResourceOutputContext(t), f.actor)
			if writer == "record" {
				ctx = f.admit(t, ctx, DiscussionWrite{IssueID: issue.ID})
			} else {
				issue.ID, issue.Number, issue.Identifier, issue.SubscriberIDs = idgen.New("issue_"), 3, "DISC-3", []string{f.actor.ID}
				if err := f.ImportIssues(t.Context(), f.ws, []domain.Issue{issue}); err != nil {
					t.Fatal(err)
				}
				op = f.operations(issue)[0]
				ctx = f.native(t, ctx, issue.ID, *op.input, nil)
				if writer == "ordinary" {
					// A new subscriber sends the write to the ordinary writer.
					issue.SubscriberIDs = append(issue.SubscriberIDs, f.watcher)
					if err := f.ImportIssues(t.Context(), f.ws, []domain.Issue{issue}); err != nil {
						t.Fatal(err)
					}
				}
			}
			before, seen := businessRows(t, f.view, f.ws, issue.ID), eventIDs(t, f.view, f.ws)
			removal, err := f.db.BeginTx(t.Context(), f.recordTxOptions())
			if err != nil {
				t.Fatal(err)
			}
			defer removal.Rollback()
			var held string
			if err := removal.QueryRowContext(t.Context(), `SELECT user_id FROM auth_sessions WHERE token_hash=? FOR UPDATE`, tokenHash(f.session)).Scan(&held); err != nil {
				t.Fatal(err)
			}
			waiting, once := make(chan struct{}), sync.Once{}
			ctx = WithSQLStatementObserver(ctx, func(query string) {
				if strings.Contains(query, "FROM auth_sessions") {
					once.Do(func() { close(waiting) })
				}
			})
			calls, done := 0, make(chan error, 1)
			go func() {
				done <- f.view.MutateIssueCommentCreation(ctx, f.ws, issue.ID, *op.input, op.payload, func(data *domain.Bootstrap) error {
					calls++
					return op.edit(data, data.Issues[0])
				})
			}()
			select {
			case <-waiting:
			case err := <-done:
				t.Fatalf("the write did not ask for the session: %v", err)
			}
			select {
			case err := <-done:
				t.Fatalf("the write did not wait for the session: %v", err)
			case <-time.After(500 * time.Millisecond):
			}
			for _, statement := range []struct {
				query string
				args  []any
			}{
				{`DELETE FROM auth_sessions WHERE token_hash=?`, []any{tokenHash(f.session)}},
				{`DELETE FROM workspace_memberships WHERE workspace_id=? AND user_id=?`, []any{f.data.Workspace.ID, f.actor.ID}},
			} {
				if _, err := removal.ExecContext(t.Context(), statement.query, statement.args...); err != nil {
					t.Fatalf("the removal failed: %v", err)
				}
			}
			if err := removal.Commit(); err != nil {
				t.Fatal(err)
			}
			if err := <-done; !errors.Is(err, ErrAuthForbidden) || calls != callbacks {
				t.Fatalf("after %d callbacks: %v", calls, err)
			}
			if after := businessRows(t, f.view, f.ws, issue.ID); !reflect.DeepEqual(before, after) || len(newEvents(t, f.view, f.ws, seen)) != 0 {
				t.Fatal("a refused write left something behind")
			}
		})
	}
}

func TestDiscussionWriteKeepsUnchangedNotices(t *testing.T) {
	f := newDiscussionWriteFixture(t)
	issue := f.issues[0]
	ops := f.operations(issue)
	if err := f.run(t, scaleResourceOutputContext(t), issue, ops[0], true); err != nil {
		t.Fatal(err)
	}
	edit := ops[1].edit
	ops[1].edit = func(data *domain.Bootstrap, target domain.Issue) error {
		if len(data.Notifications) != 1 || len(data.NotificationDeliveries) != 1 {
			return errors.New("expected the existing notice and its delivery")
		}
		notices, deliveries := slices.Clone(data.Notifications), slices.Clone(data.NotificationDeliveries)
		err := edit(data, target)
		data.Notifications, data.NotificationDeliveries = notices, deliveries
		return err
	}
	ctx := WithSQLStatementArgsObserverForTesting(scaleResourceOutputContext(t), func(q string, args []any) {
		if strings.Contains(q, "SELECT data,record_version FROM workspace_content_records") && len(args) > 1 && (args[1] == "notification" || args[1] == "delivery") {
			t.Errorf("unchanged %s entered the content writer", args[1])
		}
	})
	if err := f.run(t, ctx, issue, ops[1], true); err != nil {
		t.Fatal(err)
	}
}

// The recipient and the delivery worker change their rows without the issue
// lock. Only that conflict is retried, on the current row.
func TestDiscussionWriteKeepsNotificationProgress(t *testing.T) {
	f := newDiscussionWriteFixture(t)
	if f.dialect == "sqlite" {
		t.Skip("SQLite admits one writer at a time")
	}
	issue, operations := f.issues[0], f.operations(f.issues[0])
	if err := f.run(t, scaleResourceOutputContext(t), issue, operations[0], true); err != nil {
		t.Fatal(err)
	}
	calls, edit := 0, operations[1].edit
	operations[1].edit = func(data *domain.Bootstrap, issue domain.Issue) error {
		if calls++; calls == 1 {
			delivery := data.NotificationDeliveries[0]
			delivery.Status, delivery.Attempts = "sent", 1
			raw, err := json.Marshal(delivery)
			if err != nil {
				return err
			}
			if _, err := f.db.ExecContext(t.Context(), `UPDATE workspace_content_records SET data=?,status='sent' WHERE workspace_key=? AND kind='delivery' AND id=?`, raw, f.ws, delivery.ID); err != nil {
				return err
			}
		} else if data.NotificationDeliveries[0].Status != "sent" {
			t.Error("the retry did not read the current delivery")
		}
		return edit(data, issue)
	}
	if err := f.run(t, scaleResourceOutputContext(t), issue, operations[1], true); err != nil || calls != 2 {
		t.Fatalf("calls=%d: %v", calls, err)
	}
}

// undeclareSubscriptions leaves the root as it is before the workspace's first
// subscription.
func (f *discussionWriteFixture) undeclareSubscriptions(t *testing.T) {
	t.Helper()
	var raw []byte
	if err := f.db.QueryRowContext(t.Context(), `SELECT data FROM workspace_states WHERE workspace_key=?`, f.ws).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var root map[string]json.RawMessage
	shapes := map[string]string{}
	if err := errors.Join(json.Unmarshal(raw, &root), json.Unmarshal(root[metadataCollectionsKey], &shapes)); err != nil {
		t.Fatal(err)
	}
	delete(root, "threadSubscriptions")
	delete(shapes, "threadSubscriptions")
	var err error
	if root[metadataCollectionsKey], err = json.Marshal(shapes); err != nil {
		t.Fatal(err)
	}
	if raw, err = json.Marshal(root); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(t.Context(), `UPDATE workspace_states SET data=? WHERE workspace_key=?`, raw, f.ws); err != nil {
		t.Fatal(err)
	}
}

// A deletion that read the root before the first subscription declared its
// collection must still remove that subscription.
func TestDiscussionDeletionFindsTheFirstSubscription(t *testing.T) {
	f := newDiscussionThreadFixture(t, false)
	if f.dialect == "sqlite" {
		t.Skip("SQLite admits one writer at a time")
	}
	issue := f.issues[0]
	f.undeclareSubscriptions(t)
	operations := map[string]discussionOperation{}
	for _, op := range f.operations(issue) {
		operations[op.event] = op
	}
	ctx, cancel := context.WithTimeout(scaleResourceOutputContext(t), 20*time.Second)
	defer cancel()
	subscribed := false
	deletion := WithSQLStatementObserver(ctx, func(query string) {
		if subscribed || !strings.HasPrefix(query, "SELECT id,parent_id,owner_id FROM workspace_content_records") {
			return
		}
		subscribed = true
		if err := f.run(t, ctx, issue, operations["comment.thread_subscription"], true); err != nil {
			t.Errorf("subscribe: %v", err)
		}
	})
	if err := f.run(t, deletion, issue, operations["comment.deleted"], true); err != nil {
		t.Fatal(err)
	}
	if !subscribed {
		t.Fatal("the deletion never read its thread")
	}
	if saved, err := f.view.subscriptionsOf(t.Context(), f.ws, issue.ID); err != nil || len(saved) != 0 {
		t.Fatalf("subscriptions of a deleted thread %+v: %v", saved, err)
	}
}

// The deepest reply of a thread shares the subscriptions of its root.
func TestDiscussionSubscriptionOfTheDeepestReply(t *testing.T) {
	f := newDiscussionThreadFixture(t, true)
	issue := f.issues[0]
	parent := issue.ID + "-reply"
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "deep thread"), f.ws, "test.deep_thread", "", nil, func(data *domain.Bootstrap) error {
		// The root and its reply come first.
		for depth := 2; depth < 16; depth++ {
			above := parent
			parent = fmt.Sprintf("%s-depth-%02d", issue.ID, depth)
			data.Comments[issue.ID] = append(data.Comments[issue.ID], domain.Comment{ID: parent, Version: 1, Body: "Reply", ParentID: &above, User: f.actor, CreatedAt: f.at, Reactions: map[string][]string{}})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	f.view = coldIncrementalReloadedView(t, f.scaleFixture, f.ws)
	op := discussionOperation{event: "comment.thread_subscription", comment: parent, payload: map[string]any{"commentId": issue.ID + "-root", "state": "none"}, edit: func(data *domain.Bootstrap, issue domain.Issue) error {
		data.ThreadSubscriptions = slices.DeleteFunc(data.ThreadSubscriptions, func(item domain.ThreadSubscription) bool { return item.CommentID == issue.ID+"-root" })
		return nil
	}}
	if err := f.run(t, scaleResourceOutputContext(t), issue, op, true); err != nil {
		t.Fatal(err)
	}
	if saved, err := f.view.subscriptionsOf(t.Context(), f.ws, issue.ID); err != nil || len(saved) != 0 {
		t.Fatalf("the subscription of the thread stayed: %+v %v", saved, err)
	}
}

// The first subscription of a workspace declares its collection in the root.
// It waits for the root before it holds the issue, or it would deadlock with
// a writer that holds the root and wants the issue.
func TestDiscussionFirstSubscriptionLocksRootBeforeIssue(t *testing.T) {
	f := newDiscussionThreadFixture(t, false)
	if f.dialect == "sqlite" {
		t.Skip("SQLite admits one writer at a time")
	}
	issue := f.issues[0]
	f.undeclareSubscriptions(t)
	holder, err := f.db.BeginTx(t.Context(), f.recordTxOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Rollback()
	var locked int
	if err := holder.QueryRowContext(t.Context(), `SELECT 1 FROM workspace_states WHERE workspace_key=? FOR UPDATE`, f.ws).Scan(&locked); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(scaleResourceOutputContext(t), 20*time.Second)
	defer cancel()
	waiting, done := make(chan struct{}, 8), make(chan error, 1)
	ctx = WithSQLStatementObserver(ctx, func(query string) {
		if strings.Contains(query, "FROM workspace_states WHERE") && strings.Contains(query, "FOR UPDATE") {
			select {
			case waiting <- struct{}{}:
			default:
			}
		}
	})
	var subscribe discussionOperation
	for _, op := range f.operations(issue) {
		if op.event == "comment.thread_subscription" {
			subscribe = op
		}
	}
	go func() { done <- f.run(t, ctx, issue, subscribe, true) }()
	select {
	case <-waiting:
	case err := <-done:
		t.Fatalf("the write did not wait for the root: %v", err)
	}
	if err := holder.QueryRowContext(t.Context(), `SELECT 1 FROM issue_records WHERE workspace_key=? AND id=? FOR UPDATE NOWAIT`, f.ws, issue.ID).Scan(&locked); err != nil {
		t.Fatalf("the write holds the issue while it waits for the root: %v", err)
	}
	if err := holder.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if saved, err := f.view.subscriptionsOf(t.Context(), f.ws, issue.ID); err != nil || len(saved) != 1 {
		t.Fatalf("saved %+v: %v", saved, err)
	}
}

func TestDiscussionSubscriptionRefreshAfterPeerWrite(t *testing.T) {
	f := newDiscussionWriteFixture(t)
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "peer rename"), f.ws, "test.peer_rename", "", nil, func(data *domain.Bootstrap) error {
		data.Teams[0].Name = "Renamed by a peer"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if f.view.WorkspaceNeedsRefresh(f.ws) {
		t.Fatal("peer write marked a local commit")
	}
	issue := f.issues[0]
	ops := f.operations(issue)
	i := slices.IndexFunc(ops, func(op discussionOperation) bool { return op.event == "comment.thread_subscription" })
	if err := f.run(t, scaleResourceOutputContext(t), issue, ops[i], true); err != nil {
		t.Fatal(err)
	}
	assertUnpublishedThenRefreshed(t, f.scaleFixture, f.view, f.ws)
	subs := scaleColdTeamNative(t, f.view, f.ws).ThreadSubscriptions
	if !slices.ContainsFunc(subs, func(sub domain.ThreadSubscription) bool {
		return sub.IssueID == issue.ID && sub.UserID == f.actor.ID && sub.State == "muted"
	}) {
		t.Fatal("missing committed mute after refresh")
	}
}

// A peer can update or insert another subscription on the same thread between
// smallRecordBase and lockSubscriptions under READ COMMITTED. persistSubscriptions
// must not apply the newer diff to the older installed image and fail with 500.
func TestDiscussionSubscriptionDeleteSurvivesPeerSubscriptionWrite(t *testing.T) {
	for _, scenario := range []string{"peer-update", "peer-insert"} {
		t.Run(scenario, func(t *testing.T) {
			f := newDiscussionWriteFixture(t)
			if f.dialect == "sqlite" {
				t.Skip("SQLite serializes transactions before reading the base stamp")
			}
			issue := f.issues[0]
			root := issue.ID + "-root"
			actorSub := issue.ID + "-actor"
			watchSub := issue.ID + "-watch"
			peerSub := issue.ID + "-peer"
			if err := f.MutateWorkspace(WithColdWork(t.Context(), "seed actor subscription"), f.ws, "test.seed_sub", "", nil, func(data *domain.Bootstrap) error {
				data.ThreadSubscriptions = append(data.ThreadSubscriptions, domain.ThreadSubscription{
					ID: actorSub, UserID: f.actor.ID, IssueID: issue.ID, CommentID: root, State: "subscribed", CreatedAt: f.at, UpdatedAt: f.at,
				})
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := f.view.ReloadWorkspace(t.Context(), f.ws); err != nil {
				t.Fatal(err)
			}
			raced := false
			ctx := WithSQLStatementObserver(scaleResourceOutputContext(t), func(q string) {
				if raced || !strings.Contains(q, metadataCollectionsKey) {
					return
				}
				raced = true
				if err := f.MutateWorkspace(WithColdWork(t.Context(), "peer subscription write"), f.ws, "test.peer_sub", "", nil, func(data *domain.Bootstrap) error {
					if scenario == "peer-update" {
						for i := range data.ThreadSubscriptions {
							if data.ThreadSubscriptions[i].ID == watchSub {
								data.ThreadSubscriptions[i].State = "muted"
								data.ThreadSubscriptions[i].UpdatedAt = f.at.Add(time.Minute)
								return nil
							}
						}
						return errors.New("missing watcher subscription")
					}
					data.ThreadSubscriptions = append(data.ThreadSubscriptions, domain.ThreadSubscription{
						ID: peerSub, UserID: "user_peer", IssueID: issue.ID, CommentID: root, State: "subscribed", CreatedAt: f.at, UpdatedAt: f.at,
					})
					return nil
				}); err != nil {
					t.Errorf("peer subscription write failed: %v", err)
				}
			})
			op := discussionOperation{
				event: "comment.thread_subscription", comment: root,
				payload: map[string]any{"commentId": root, "state": ""},
				edit: func(data *domain.Bootstrap, target domain.Issue) error {
					data.ThreadSubscriptions = slices.DeleteFunc(data.ThreadSubscriptions, func(item domain.ThreadSubscription) bool {
						return item.IssueID == target.ID && item.CommentID == root && item.UserID == f.actor.ID
					})
					return nil
				},
			}
			if err := f.run(t, ctx, issue, op, true); err != nil {
				t.Fatalf("delete subscription failed: %v", err)
			}
			if !raced {
				t.Fatal("peer subscription hook did not fire")
			}
			saved, err := f.view.subscriptionsOf(t.Context(), f.ws, issue.ID)
			if err != nil {
				t.Fatal(err)
			}
			if slices.ContainsFunc(saved, func(sub domain.ThreadSubscription) bool { return sub.ID == actorSub }) {
				t.Fatalf("deleted subscription still stored: %+v", saved)
			}
			if scenario == "peer-update" && !slices.ContainsFunc(saved, func(sub domain.ThreadSubscription) bool { return sub.ID == watchSub && sub.State == "muted" }) {
				t.Fatalf("peer mute missing: %+v", saved)
			}
			if scenario == "peer-insert" && !slices.ContainsFunc(saved, func(sub domain.ThreadSubscription) bool { return sub.ID == peerSub }) {
				t.Fatalf("peer insert missing: %+v", saved)
			}
			assertUnpublishedThenRefreshed(t, f.scaleFixture, f.view, f.ws)
		})
	}
}

// Notifying comments on a sub-team issue look up the team hierarchy during the
// READ COMMITTED write transaction. A concurrent commit that shrinks
// workspace_states.data must not make IssueReaders fail with unexpected EOF.
func TestDiscussionSubTeamIssueReadersSurviveConcurrentRootResize(t *testing.T) {
	f := newDiscussionWriteFixture(t)
	if f.dialect == "sqlite" {
		t.Skip("SQLite uses a fixed snapshot across transaction reads")
	}
	childTeam := domain.Team{ID: idgen.New("team_"), Key: "SUB", Name: "Sub-team"}
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "seed sub-team"), f.ws, "test.seed_subteam", "", nil, func(data *domain.Bootstrap) error {
		data.Workspace.Name = strings.Repeat("W", 2048)
		data.Teams = append(data.Teams, childTeam)
		if data.TeamSettings == nil {
			data.TeamSettings = map[string]domain.TeamSettings{}
		}
		data.TeamSettings[childTeam.ID] = domain.TeamSettings{TeamID: childTeam.ID, ParentTeamID: f.data.Teams[0].ID}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	issue := domain.Issue{
		ID: idgen.New("issue_"), Title: "Sub-team issue", Version: 1, Number: 10, Identifier: "SUB-1",
		Team: childTeam, State: f.data.States[0], Creator: f.actor, CreatedAt: f.at, UpdatedAt: f.at,
		SubscriberIDs: []string{f.actor.ID, f.watcher},
	}
	if err := f.ImportIssues(t.Context(), f.ws, []domain.Issue{issue}); err != nil {
		t.Fatal(err)
	}
	if err := f.view.ReloadWorkspace(t.Context(), f.ws); err != nil {
		t.Fatal(err)
	}
	shrunk := false
	shrinkRoot := func() {
		if shrunk {
			return
		}
		shrunk = true
		if err := f.MutateWorkspace(WithColdWork(t.Context(), "shrink workspace root"), f.ws, "test.shrink_root", "", nil, func(data *domain.Bootstrap) error {
			data.Workspace.Name = "Short"
			return nil
		}); err != nil {
			t.Errorf("shrink root failed: %v", err)
		}
	}
	ctx := WithSQLStatementObserver(scaleResourceOutputContext(t), func(q string) {
		if strings.Contains(q, "SELECT SUBSTR(data,") && strings.Contains(q, "FROM workspace_states") {
			shrinkRoot()
		}
	})
	op := f.operations(issue)[0]
	edit := op.edit
	op.edit = func(data *domain.Bootstrap, target domain.Issue) error {
		readers := data.IssueReaders(target, []domain.User{f.actor, {ID: f.watcher}})
		if !readers[f.actor.ID] || readers[f.watcher] {
			return fmt.Errorf("unexpected sub-team issue readers %v", readers)
		}
		return edit(data, target)
	}
	if err := f.run(t, ctx, issue, op, true); err != nil {
		t.Fatalf("sub-team comment write failed across root resize: %v", err)
	}
}

// Once the callback runs, its attempt lease is owned by the caller's output
// closer. A post-callback work refusal must not retry and accumulate leases.
func TestDiscussionWriteStopsWorkRetryAfterCallback(t *testing.T) {
	f := newDiscussionWriteFixture(t)
	issue := f.issues[0]
	before := f.view.MetadataWorkUsedForTesting()
	var closers []func()
	defer func() {
		for _, close := range closers {
			close()
		}
	}()
	ctx := WithMetadataOutputOwner(t.Context(), func(close func()) bool {
		closers = append(closers, close)
		return true
	})
	done := make(chan struct{})
	var release func()
	defer func() {
		if release != nil {
			release()
		}
	}()
	calls := 0
	op := f.operations(issue)[0]
	edit := op.edit
	op.edit = func(data *domain.Bootstrap, target domain.Issue) error {
		calls++
		if calls == 1 {
			held, err := f.view.HoldMetadataWorkForTesting(f.view.MetadataWorkLimitForTesting() - f.view.MetadataWorkUsedForTesting())
			if err != nil {
				return err
			}
			release = sync.OnceFunc(held)
			go func() {
				select {
				case <-done:
				case <-time.After(15 * time.Millisecond):
					release()
				}
			}()
		}
		return edit(data, target)
	}
	err := f.run(t, ctx, issue, op, true)
	close(done)
	if release != nil {
		release()
	}
	if !errors.Is(err, ErrMetadataWorkBudget) || calls != 1 || len(closers) != 1 {
		t.Fatalf("err=%v calls=%d closers=%d", err, calls, len(closers))
	}
	for _, close := range closers {
		close()
	}
	closers = nil
	if after := f.view.MetadataWorkUsedForTesting(); after != before {
		t.Fatalf("work leaked: %d -> %d", before, after)
	}
}

func TestDiscussionTargetLocks(t *testing.T) {
	if journalScaleDatabaseConfig(t).Driver == "sqlite" {
		t.Skip("requires row locks")
	}
	f := newDiscussionWriteFixture(t)
	for i, issue := range f.issues {
		op := f.operations(issue)[i+1] // Reply, then edit.
		probe := func(lock string, busy bool) {
			t.Helper()
			tx := beginFenceTx(t, f.SQLiteStore)
			defer tx.Rollback()
			var one int
			err := tx.QueryRowContext(t.Context(), "SELECT 1 FROM workspace_content_records WHERE workspace_key=? AND kind='comment' AND resource_id=? AND id=? "+lock+" NOWAIT", f.ws, issue.ID, issue.ID+"-root").Scan(&one)
			code := DatabaseErrorCode(err)
			if busy && code != "mysql_3572" && code != "postgres_55P03" || !busy && (err != nil || one != 1) {
				t.Fatalf("%s %s busy=%t err=%v", op.event, lock, busy, err)
			}
		}
		calls, edit := 0, op.edit
		op.edit = func(data *domain.Bootstrap, target domain.Issue) error {
			calls++
			probe("FOR SHARE", op.input == nil)
			probe("FOR UPDATE", true)
			return edit(data, target)
		}
		if err := f.run(t, scaleResourceOutputContext(t), issue, op, true); err != nil || calls != 1 {
			t.Fatalf("%s callbacks=%d err=%v", op.event, calls, err)
		}
		probe("FOR UPDATE", false)
	}
}
