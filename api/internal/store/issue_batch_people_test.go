package store

import (
	"reflect"
	"testing"

	"flow/api/internal/domain"
)

func TestIssueBatchPeopleInputs(t *testing.T) {
	creator := domain.User{ID: "creator", DisplayName: "Original", Email: "creator@example.test"}
	subscriber := domain.User{ID: "subscriber"}
	stored := domain.Bootstrap{
		Users:   []domain.User{creator, subscriber},
		Members: []domain.WorkspaceMember{{User: creator, Status: "active"}, {User: subscriber, Status: "suspended"}},
		NotificationPreferences: map[string]domain.NotificationPreferences{
			creator.ID: defaultNotificationPreferences(creator.ID), subscriber.ID: defaultNotificationPreferences(subscriber.ID),
		},
		PushSubscriptions: []domain.PushSubscription{{UserID: creator.ID, Enabled: true}, {UserID: subscriber.ID, Enabled: true}},
	}
	view := scaleHotLogoStore(t, map[string]domain.Bootstrap{"batch": stored})
	source, err := view.retainMetadataLogicalSource(t.Context(), "batch")
	if err != nil {
		t.Fatal(err)
	}
	defer source.Release()
	priority, description, state := 2, "@creator@example.test", "done"
	for _, tc := range []struct {
		name   string
		update domain.IssueUpdateInput
		both   bool
	}{
		{"display", domain.IssueUpdateInput{Priority: &priority}, false},
		{"family", domain.IssueUpdateInput{StateID: &state}, false},
		{"assigned", domain.IssueUpdateInput{AssigneeID: &creator.ID}, true},
		{"mentioned", domain.IssueUpdateInput{Description: &description}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := domain.Bootstrap{Viewer: domain.User{ID: "actor"}, Issues: []domain.Issue{{ID: "issue", Creator: creator, SubscriberIDs: []string{subscriber.ID}}}}
			if tc.update.StateID != nil {
				data.Issues[0].SubscriberIDs = nil
				data.Issues = append(data.Issues, domain.Issue{ID: "child", ParentID: &data.Issues[0].ID, Creator: creator, SubscriberIDs: []string{subscriber.ID}})
			}
			base := view.MetadataWorkUsedForTesting()
			ctx := ContextWithIssueBatchUpdate(t.Context(), tc.update)
			read, err := view.loadIssueBatchInputs(ctx, source, &data, data.Issues[:1], tc.update)
			if err != nil {
				t.Fatal(err)
			}
			defer read.close()
			got := read.data
			first := 1
			if tc.both {
				first = 0
			}
			if !reflect.DeepEqual(got.Users, stored.Users) || !reflect.DeepEqual(got.Members, stored.Members[first:]) || !reflect.DeepEqual(got.PushSubscriptions, stored.PushSubscriptions[first:]) || len(got.NotificationPreferences) != 2-first {
				t.Fatal("wrong display or notification inputs")
			}
			for _, user := range stored.Users[first:] {
				if !reflect.DeepEqual(got.NotificationPreferences[user.ID], stored.NotificationPreferences[user.ID]) {
					t.Fatal("changed preferences", user.ID)
				}
			}
			read.close()
			if view.MetadataWorkUsedForTesting() != base {
				t.Fatal("retained work after batch close")
			}
		})
	}
}
