package main

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

// Keep this serial. The HTTP fixture stops the delivery scheduler. Each round
// enters the real cookie-authenticated alias and inspects committed SQL from a
// separate connection. The existing authority fixture checks the response,
// timeline and event. Here the recipients diverge across the same three posts.
func TestIssueCommentCreationHTTPMultiAudience(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo := openScaleServerTestStore(t, config)
	f := resourceAccessScaleFixture(t, repo)
	if !repo.BoundedMetadataEnabled() || !repo.RecordJournalReady() {
		t.Fatal("expected a covered serving store")
	}
	ws, wid, actor, team := f.data.Workspace.URLKey, f.data.Workspace.ID, f.data.Viewer.ID, f.data.Teams[0].ID
	join := func(name string) (*http.Client, domain.User) {
		t.Helper()
		return resourceAccessScaleJoin(t, f, name, idgen.New("discussion-")+"@example.test", "member", team)
	}
	_, digest := join("Digest")
	inbox, desktop := join("Desktop")
	_, muted := join("Muted")
	issue := authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records",
		map[string]string{"title": "Plain comments with several subscribers", "teamId": team}, ws, http.StatusCreated)
	if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.discussion_subscribers", "", nil, func(data *domain.Bootstrap) error {
		target, err := issueByID(data, issue.ID)
		if err != nil {
			return err
		}
		target.SubscriberIDs = []string{actor, digest.ID, desktop.ID, muted.ID}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, user := range []domain.User{digest, desktop, muted} {
		scope := store.MetadataRecordScope{Write: []store.RecordKey{{Kind: "notificationPreferences", ID: user.ID}}}
		err := repo.MutateWorkspaceScoped(t.Context(), ws, "notification_preferences.updated", user.ID, nil, scope, func(data *domain.Bootstrap) error {
			if data.NotificationPreferences == nil {
				data.NotificationPreferences = map[string]domain.NotificationPreferences{}
			}
			on := domain.NotificationChannelPreferences{Enabled: true, Categories: map[string]bool{"comments": true}}
			prefs := domain.NotificationPreferences{UserID: user.ID, Inbox: on, Desktop: on, EmailFormat: "digest", UpdatedAt: time.Now().UTC()}
			if user.ID == digest.ID {
				prefs.Email = on
			}
			if user.ID == muted.ID {
				prefs.Inbox = domain.NotificationChannelPreferences{Enabled: true, Categories: map[string]bool{"comments": false}}
			}
			data.NotificationPreferences[user.ID] = prefs
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	db := &scaleDatabase{config: config}
	t.Cleanup(func() {
		if db.reader != nil {
			_ = db.reader.Close()
		}
	})
	read := func() commentAuthorityState {
		return readCommentAuthorityState(t, db, ws, wid, issue.ID)
	}
	markRead := func(id string, value bool) {
		t.Helper()
		item := authRequest[domain.Notification](t, inbox, http.MethodPatch, f.host.URL+"/api/notifications/"+id,
			map[string]bool{"read": value}, ws, http.StatusOK)
		if item.ID != id || item.RecipientID != desktop.ID || (item.ReadAt != nil) != value {
			t.Fatal("failed to change the selected subscriber's read state")
		}
	}
	var digestID, firstDesktopID, secondDesktopID string
	for index, body := range []string{"First note", "Split groups", "Reopen old group"} {
		switch index {
		case 1:
			markRead(firstDesktopID, true)
			err := repo.MutateNotificationDelivery(t.Context(), ws, "delivery_"+digestID+"_desktop", func(d *domain.NotificationDelivery) error {
				d.Attempts, d.Status = 2, "sent"
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
		case 2:
			markRead(secondDesktopID, true)
			markRead(firstDesktopID, false)
		}
		before := read()
		holds := commentAuthorityDiscussionHolds()
		saved := authRequest[domain.Comment](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records/"+issue.ID+"/comments",
			map[string]string{"body": body}, ws, http.StatusCreated)
		if delta := commentAuthorityDiscussionHolds() - holds; delta != 0 {
			t.Fatalf("driver=%s round=%d discussion holds=%d, want zero", config.Driver, index+1, delta)
		}
		if saved.ID == "" || saved.Body != body || saved.ParentID != nil || saved.User.ID != actor {
			t.Fatal("unexpected native comment response")
		}
		after := read()
		// Remove only the expected changed rows before the shared helper
		// compares everything else, including the actor, muted and read groups.
		check := func(user string, previous string, count int) string {
			t.Helper()
			var item domain.Notification
			found := false
			for k, raw := range after.notices {
				var n domain.Notification
				if err := json.Unmarshal([]byte(raw), &n); err != nil {
					t.Fatal(err)
				}
				if n.RecipientID != user || n.CommentID != saved.ID {
					continue
				}
				if found || n.ID == "" || k != issue.ID+"\x00"+n.ID || n.IssueID != issue.ID || n.GroupKey != user+":"+issue.ID+":comments" ||
					n.Category != "comments" || n.Type != "comment" || n.Actor.ID != actor || n.SourceType != "comment" ||
					n.SourceID != saved.ID || n.OccurrenceCount != count || n.ReadAt != nil || n.ArchivedAt != nil || n.DeletedAt != nil {
					t.Fatal("wrong or duplicated comment notification")
				}
				var event domain.ActivityEvent
				if err := json.Unmarshal([]byte(after.activities[n.ActivityID]), &event); err != nil || event.Metadata["commentId"] != saved.ID || event.ID != n.ActivityID {
					t.Fatal("notification does not refer to the committed activity")
				}
				if previous == "" {
					if _, exists := before.notices[k]; exists || n.ID != "notification_"+event.ID+"_"+user+"_comments" {
						t.Fatal("fresh group reused an old notification")
					}
				} else {
					var old domain.Notification
					if err := json.Unmarshal([]byte(before.notices[k]), &old); err != nil || n.ID != previous ||
						old.OccurrenceCount+1 != n.OccurrenceCount || !old.CreatedAt.Equal(n.CreatedAt) {
						t.Fatal("unread group did not retain its identity")
					}
				}
				item, found = n, true
				delete(before.notices, k)
				delete(after.notices, k)
			}
			if !found {
				t.Fatal("missing subscriber notification")
			}
			channels := []string{"desktop"}
			if user == digest.ID {
				channels = append(channels, "email")
			}
			for _, channel := range channels {
				id := "delivery_" + item.ID + "_" + channel
				key := "\x00" + id
				var d domain.NotificationDelivery
				if err := json.Unmarshal([]byte(after.deliveries[key]), &d); err != nil || d.ID != id || d.NotificationID != item.ID ||
					d.RecipientID != user || d.Channel != channel || !d.UpdatedAt.Equal(item.UpdatedAt) {
					t.Fatalf("missing or misrouted %s delivery", channel)
				}
				attempts := 0
				if channel == "desktop" && user == digest.ID && index > 0 {
					attempts = 2
				}
				if d.Attempts != attempts || channel == "desktop" && d.Status != "pending" ||
					channel == "email" && (d.Status != "digest" || d.NextAttemptAt == nil || !d.NextAttemptAt.Equal(item.UpdatedAt.Add(time.Hour))) {
					t.Fatalf("incorrect %s retry count, status or digest deadline", channel)
				}
				if previous != "" {
					var old domain.NotificationDelivery
					if err := json.Unmarshal([]byte(before.deliveries[key]), &old); err != nil || !old.CreatedAt.Equal(d.CreatedAt) {
						t.Fatal("aggregated delivery lost its creation time")
					}
				} else if _, exists := before.deliveries[key]; exists {
					t.Fatal("fresh group overwrote an existing delivery")
				}
				delete(before.deliveries, key)
				delete(after.deliveries, key)
			}
			return item.ID
		}
		digestID = check(digest.ID, digestID, index+1)
		switch index {
		case 0:
			firstDesktopID = check(desktop.ID, "", 1)
		case 1:
			secondDesktopID = check(desktop.ID, "", 1)
		case 2:
			check(desktop.ID, firstDesktopID, 2)
		}
		checkCommentAuthorityDelta(t, before, after, actor, saved, 1)
	}
}
