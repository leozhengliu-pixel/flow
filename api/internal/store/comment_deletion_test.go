package store

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

func TestCommentDeletionReads(t *testing.T) {
	useProductionAggregateLookups(t)
	t.Setenv("FLOW_COLD_DECODE_CACHE_BYTES", "0")
	t.Run("admitted", func(t *testing.T) { checkCommentDeletionReads(t, true) })
	t.Run("ordinary", func(t *testing.T) { checkCommentDeletionReads(t, false) })
}

func repairDiscussionJournal(t *testing.T, f *discussionWriteFixture) {
	t.Helper()
	for {
		more, err := f.RepairRecordJournal(t.Context(), f.data.Workspace.ID)
		if err != nil {
			t.Fatal(err)
		}
		if !more {
			break
		}
	}
}

func checkCommentDeletionReads(t *testing.T, admitted bool) {
	t.Helper()
	f := newDiscussionWriteFixture(t)
	type cost struct {
		records, reserved int
		decodedBytes      int64
	}
	remove := func(issue domain.Issue) cost {
		t.Helper()
		defer f.view.SetMetadataWorkLimitForTesting(64 << 20)()
		var got cost
		ops := f.operations(issue)
		op := ops[len(ops)-1]
		edit := op.edit
		op.edit = func(data *domain.Bootstrap, target domain.Issue) error {
			got.records = len(data.Issues) + len(data.Comments[target.ID]) + len(data.Users) + len(data.Teams) + len(data.States) + len(data.Labels) + len(data.Projects) + len(data.TeamSettings) + len(data.ThreadSubscriptions)
			if len(data.Comments[target.ID]) != 1 || data.Comments[target.ID][0].ID != op.comment ||
				len(data.ThreadSubscriptions) != 1 || data.ThreadSubscriptions[0].CommentID != op.comment ||
				len(data.NotificationPreferences)+len(data.PushSubscriptions)+len(data.IssueSLAs)+len(data.Notifications)+len(data.NotificationDeliveries) != 0 {
				t.Fatal("unexpected deletion inputs")
			}
			return edit(data, target)
		}
		defer metadataLogicalSpoolCounting.Store(metadataLogicalSpoolCounting.Load())
		count := CountMetadataReadsForTesting()
		start := count()
		stop := f.view.ObserveMetadataWorkForTesting(func(_, requested int, refused bool) {
			if !refused {
				got.reserved += requested
			}
		})
		ctx := WithSQLStatementObserver(scaleResourceOutputContext(t), func(q string) {
			if strings.Contains(q, "kind='notification' AND resource_id=? AND status='unread'") {
				t.Error("delete read the issue inbox")
			}
		})
		err := f.run(t, ctx, issue, op, admitted)
		stop()
		got.decodedBytes = count().DecodedBytes - start.DecodedBytes
		if err != nil || got.records == 0 || got.reserved == 0 || f.view.WorkspaceMetadataDecodes() != 0 {
			t.Fatalf("delete %+v: %v", got, err)
		}
		comments, err := readContentRecords[domain.Comment](t.Context(), f.view, f.ws, "comment", &issue.ID)
		if err != nil || len(comments[issue.ID]) != 0 {
			t.Fatalf("comments left after deletion=%d: %v", len(comments[issue.ID]), err)
		}
		activities, err := readContentRecords[domain.ActivityEvent](t.Context(), f.view, f.ws, "activity", &issue.ID)
		if err != nil || !slices.ContainsFunc(activities[issue.ID], func(a domain.ActivityEvent) bool {
			return a.Type == op.event && a.Metadata["commentId"] == op.comment && a.Actor.ID == f.actor.ID
		}) {
			t.Fatalf("missing deletion activity: %v", err)
		}
		return got
	}
	small := remove(f.issues[0])
	target := f.issues[1]
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "discussion directory"), f.ws, "test.discussion_directory", "", nil, func(data *domain.Bootstrap) error {
		for i := range 500 {
			id := fmt.Sprintf("person-%04d", i)
			data.Users = append(data.Users, domain.User{ID: id, Name: id, DisplayName: id, Email: id + "@example.test", Active: true})
			data.NotificationPreferences[id] = defaultNotificationPreferences(id)
			// Settings filled in by a load carry the time of that load.
			settings := defaultUserSettings(id)
			settings.UpdatedAt = f.at
			data.UserSettings[id] = settings
			data.PushSubscriptions = append(data.PushSubscriptions, domain.PushSubscription{ID: "push-" + id, UserID: id, Enabled: true})
			for j := range 4 {
				root := fmt.Sprintf("other-%d", j)
				data.ThreadSubscriptions = append(data.ThreadSubscriptions, domain.ThreadSubscription{ID: root + "-" + id, IssueID: target.ID, CommentID: root, UserID: id, State: "subscribed", CreatedAt: f.at, UpdatedAt: f.at})
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// The large fixture write leaves its journal to the bounded repair.
	repairDiscussionJournal(t, f)
	f.view = coldIncrementalReloadedView(t, f.scaleFixture, f.ws)
	if large := remove(target); large != small {
		t.Fatalf("small %+v large %+v", small, large)
	}
	if subscriptions, err := f.view.subscriptionsOf(t.Context(), f.ws, target.ID); err != nil || len(subscriptions) != 2000 {
		t.Fatalf("other subscriptions=%d: %v", len(subscriptions), err)
	}
	coldIncrementalAssertExact(t, f.scaleFixture, f.view, f.ws, "after deleting one thread")
}

// Compare the recipients selected from full and admitted inputs using the
// same mention matching and transaction-local issue reader checks.
func TestCommentWriteAudience(t *testing.T) {
	f := newDiscussionWriteFixture(t)
	f.SeedAgentBudgetMembersForTesting(t, f.ws, f.data.Workspace.ID, 3)
	a, b, subscriber := f.ws+"-member0", f.ws+"-member1", f.ws+"-member2"
	for _, id := range []string{a, b, subscriber} {
		if _, err := f.db.ExecContext(t.Context(), "INSERT INTO team_memberships(workspace_id,team_id,user_id,role,joined_at,origin) VALUES(?,?,?,?,?,?)",
			f.data.Workspace.ID, f.issues[0].Team.ID, id, "member", formatStoredTime(f.at), domain.TeamMemberOriginInvitation); err != nil {
			t.Fatal(err)
		}
	}
	repairDiscussionJournal(t, f)
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "discussion audience"), f.ws, "test.discussion_audience", "", nil, func(data *domain.Bootstrap) error {
		for _, id := range []string{a, b, subscriber} {
			name := "Morgan"
			if id == subscriber {
				name = "Subscriber"
			}
			data.Users = append(data.Users, domain.User{ID: id, Name: name, DisplayName: name, Email: id + "@example.test", Active: true})
			data.NotificationPreferences[id] = defaultNotificationPreferences(id)
		}
		data.Users = append(data.Users, domain.User{ID: "erased", Deleted: true})
		data.NotificationPreferences["erased"] = defaultNotificationPreferences("erased")
		for i := range data.Issues {
			data.Issues[i].SubscriberIDs = []string{subscriber, "erased"}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	f.view = coldIncrementalReloadedView(t, f.scaleFixture, f.ws)
	for i, issue := range f.issues {
		ops := f.operations(issue)
		for _, op := range ops[2:5] {
			const text = "Hello @Morgan"
			var want []string
			switch op.event {
			case "comment.updated":
				op.write.Text, op.write.MentionsOnly = text, true
				want = []string{a, b}
			case "comment.resolved":
				want = []string{a, b, subscriber}
			}
			var got []string
			edit := op.edit
			op.edit = func(data *domain.Bootstrap, target domain.Issue) error {
				got = nil
				if i == 1 && op.event == "comment.updated" {
					if _, loaded := data.NotificationPreferences[subscriber]; loaded || len(data.ThreadSubscriptions) != 0 {
						t.Error("edit loaded subscriber inputs without a mention")
					}
				}
				if op.event == "comment.reaction_toggled" {
					if len(data.Comments[target.ID]) != 1 || len(data.ThreadSubscriptions)+len(data.NotificationPreferences)+len(data.PushSubscriptions)+len(data.Notifications)+len(data.NotificationDeliveries) != 0 {
						t.Error("unexpected reaction inputs")
					}
					return edit(data, target)
				}
				c := &data.Comments[target.ID][0]
				if op.event == "comment.updated" {
					c.Body = text
				} else {
					c.Resolved = true
				}
				c.Version++
				var candidates []domain.User
				for _, u := range data.Users {
					if domain.UserMatchesTextMention(strings.ToLower(c.Body), u) || op.event == "comment.resolved" && slices.Contains(target.SubscriberIDs, u.ID) {
						candidates = append(candidates, u)
					}
				}
				readers := data.IssueReaders(target, candidates)
				for _, u := range candidates {
					if readers[u.ID] && u.ID != data.Viewer.ID && data.NotificationPreferences[u.ID].Inbox.Enabled {
						got = append(got, u.ID)
					}
				}
				slices.Sort(got)
				return nil
			}
			if err := f.run(t, scaleResourceOutputContext(t), issue, op, i == 1); err != nil || !slices.Equal(got, want) {
				t.Fatalf("%s admitted=%t recipients=%v want %v: %v", op.event, i == 1, got, want, err)
			}
		}
	}
}
