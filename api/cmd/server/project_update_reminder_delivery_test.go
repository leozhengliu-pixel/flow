package main

import (
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

// remindProject adds a project whose update is overdue, or due soon, and lets
// the app write the reminders itself.
func remindProject(t *testing.T, service *server, workspace, team string, overdue bool, people ...string) domain.Project {
	t.Helper()
	id, age := idgen.New("reminder_project_"), 12*time.Hour
	if overdue {
		age = 72 * time.Hour
	}
	project := domain.Project{ID: id, SlugID: id, Name: noticeMarker + " " + id, TeamIDs: []string{team}, Lead: &domain.User{ID: people[0]}, MemberIDs: people, CreatedAt: time.Now().UTC().Add(-age)}
	if err := service.store.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "test.reminder_seed", "", nil, func(data *domain.Bootstrap) error {
		if data.Settings == nil {
			data.Settings = map[string]any{}
		}
		data.Settings["projectUpdates"] = map[string]any{"cadenceDays": 1, "reminders": true}
		data.Projects = append(data.Projects, project)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := service.maintainAdvancedSchedulesAt(store.WithColdWork(t.Context(), "delivery-scheduler"), workspace, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	return project
}

func (p *noticePeers) reminderDeliveries(t *testing.T, project string) map[string]domain.NotificationDelivery {
	t.Helper()
	found := map[string]domain.NotificationDelivery{}
	p.seed(t, func(data *domain.Bootstrap) {
		for _, item := range data.NotificationDeliveries {
			if item.Channel == "email" && strings.Contains(item.NotificationID, project) {
				found[item.RecipientID] = item
			}
		}
	})
	return found
}

// The app's reminders about project updates reach their readers by mail and
// digest with the project's name and page, and nobody else.
func TestProjectUpdateReminderIsMailed(t *testing.T) {
	p := newNoticePeers(t)
	service := p.peers.servers[0]
	team := p.issue(t, "Reminder issue", "private", p.data.Viewer).Team.ID
	people := map[string]domain.User{}
	for _, name := range []string{"immediate", "digest", "leaver"} {
		var client *http.Client
		client, people[name] = resourceAccessScaleJoin(t, p.scalePlatformFixture, "Reminder "+name, idgen.New("reminder-"+name)+"@example.com", "member")
		format := "immediate"
		if name == "digest" {
			format = "digest"
		}
		on := map[string]any{"enabled": true}
		authRequest[any](t, client, http.MethodPatch, p.peers.first.URL+"/api/notification-preferences", map[string]any{"inbox": on, "email": on, "desktop": on, "emailFormat": format}, p.workspace, http.StatusOK)
		if name != "leaver" {
			if err := p.peers.stores[0].SetTeamMembership(t.Context(), p.data.Workspace.ID, team, people[name].ID, "member", true); err != nil {
				t.Fatal(err)
			}
		}
	}
	send := func(t *testing.T, name string) []parsedMail {
		t.Helper()
		if name == "digest" {
			// A digest waits for the next working morning.
			service.dispatchNotificationDigests(t.Context(), p.workspace, time.Now().UTC().Add(96*time.Hour))
		} else {
			service.dispatchNotificationEmails(t.Context(), p.workspace)
		}
		mails := []parsedMail{}
		for _, mail := range p.sinks[0].take() {
			if strings.Contains(mail.header.Get("To"), people[name].Email) && strings.Contains(mail.text, "unread notification") {
				mails = append(mails, mail)
			}
		}
		return mails
	}
	for line, overdue := range map[string]bool{"A project update is overdue": true, "A project update is due soon": false} {
		for name, user := range people {
			t.Run(name+"/"+line, func(t *testing.T) {
				project := remindProject(t, service, p.workspace, team, overdue, user.ID)
				if _, queued := p.reminderDeliveries(t, project.ID)[user.ID]; !queued {
					t.Fatal("the app queued no mail")
				}
				mails := send(t, name)
				if name == "leaver" {
					if delivery := p.reminderDeliveries(t, project.ID)[user.ID]; len(mails) != 0 || delivery.Status != "failed" || delivery.NextAttemptAt != nil {
						t.Fatalf("%d mails to a person without access, delivery %+v", len(mails), delivery)
					}
					return
				}
				if len(mails) != 1 {
					t.Fatalf("%d mails, delivery %+v", len(mails), p.reminderDeliveries(t, project.ID)[user.ID])
				}
				for _, want := range []string{project.Name, line, "/" + p.workspace + "/project/" + project.ID + "/overview"} {
					if !strings.Contains(mails[0].text, want) || !strings.Contains(mails[0].html, want) {
						t.Errorf("the mail does not say %q: %s", want, mails[0].text)
					}
				}
				if strings.Contains(mails[0].text, "projectUpdate") {
					t.Errorf("the mail shows an internal name: %s", mails[0].text)
				}
			})
		}
	}

	// A reminder that was answered, removed or waited too long ends unsent.
	user := people["immediate"]
	now := time.Now().UTC()
	for name, change := range map[string]func(*domain.Notification){
		"archived": func(item *domain.Notification) { item.ArchivedAt = &now },
		"deleted":  func(item *domain.Notification) { item.DeletedAt = &now },
		"old":      func(item *domain.Notification) { item.CreatedAt = now.Add(-projectUpdateReminderAge - time.Minute) },
	} {
		t.Run(name, func(t *testing.T) {
			project := remindProject(t, service, p.workspace, team, true, user.ID)
			p.seed(t, func(data *domain.Bootstrap) {
				for index := range data.Notifications {
					if data.Notifications[index].ProjectID == project.ID {
						change(&data.Notifications[index])
					}
				}
			})
			mails := slices.DeleteFunc(send(t, "immediate"), func(mail parsedMail) bool { return !strings.Contains(mail.text, project.ID) })
			if delivery := p.reminderDeliveries(t, project.ID)[user.ID]; len(mails) != 0 || delivery.Status != "failed" || delivery.NextAttemptAt != nil {
				t.Fatalf("%d mails, delivery %+v", len(mails), delivery)
			}
		})
	}

	// The name comes with the headers that the access check reads anyway.
	project := remindProject(t, service, p.workspace, team, true, user.ID)
	statements := func(kind string) int {
		count := 0
		ctx := store.WithSQLStatementObserver(t.Context(), func(string) { count++ })
		notices := []domain.Notification{{ID: "notice", Type: kind, SourceType: "project", SourceID: project.ID, ProjectID: project.ID, CreatedAt: now}}
		deliverable, err := service.deliverableNotifications(ctx, p.workspace, user.ID, notices)
		if err != nil || !deliverable["notice"] {
			t.Fatalf("%s: %v %v", kind, deliverable, err)
		}
		return count
	}
	statements("projectReminder")
	plain, reminder := statements("projectReminder"), statements("projectUpdateReminder")
	t.Logf("access statements: %d, with the reminder's name %d", plain, reminder)
	if reminder != plain {
		t.Errorf("the reminder takes %d statements, want %d", reminder, plain)
	}
}

func TestProjectUpdateReminderArchivedBeforeMail(t *testing.T) {
	for mode, kind := range map[string]string{"single": notificationProjectUpdateOverdue, "digest": notificationProjectUpdateDue} {
		t.Run(mode, func(t *testing.T) {
			p := newNoticePeers(t)
			p.peers.deafen[1]()
			viewer := p.data.Viewer
			team := p.issue(t, "Reminder issue", "public", viewer).Team.ID
			project := idgen.New("project_")
			p.seed(t, func(data *domain.Bootstrap) {
				data.Projects = append(data.Projects, domain.Project{ID: project, SlugID: project, Name: noticeMarker, TeamIDs: []string{team}})
			})
			reminder := p.queueNotice(t, viewer, mode, domain.Notification{Type: kind, ProjectID: project, SourceID: project, SourceType: "project"})
			other := p.queueNotice(t, viewer, mode, domain.Notification{Type: "announcement", Title: "Other notice"})
			if err := p.peers.stores[1].ReloadWorkspace(t.Context(), p.workspace); err != nil {
				t.Fatal(err)
			}
			// Both notices were in the page before the first recipient check.
			archived := false
			ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
				if archived || !strings.Contains(q, "FROM workspace_memberships m JOIN auth_users") {
					return
				}
				archived = true
				now := time.Now().UTC()
				p.seed(t, func(data *domain.Bootstrap) {
					for i := range data.Notifications {
						n := &data.Notifications[i]
						if n.ID == reminder.ID || n.ID == other.ID {
							n.ArchivedAt = &now
						}
					}
				})
			})
			sender := p.peers.servers[1]
			if mode == "digest" {
				sender.dispatchNotificationDigests(ctx, p.workspace, time.Now().UTC())
			} else {
				sender.dispatchNotificationEmails(ctx, p.workspace)
			}
			if !archived {
				t.Fatal("recipient check did not run")
			}
			mail := p.sent(1)
			if len(mail) != 1 || !strings.Contains(mail[0].text, other.Title) || strings.Contains(mail[0].text+mail[0].html, noticeMarker) {
				t.Fatalf("expected only the announcement, got %v", mail)
			}
			if d := p.delivery(t, reminder.ID); d.Status != "failed" || d.NextAttemptAt != nil {
				t.Errorf("archived reminder = %+v", d)
			}
		})
	}
}

// The same reminders as personal chat messages, in the member's language.
func TestProjectUpdateReminderIsSentToChat(t *testing.T) {
	f, p, user := newNoticeChat(t)
	team := p.issue(t, "Reminder issue", "public", p.data.Viewer).Team.ID
	chatPersonalPreferences(t, f, user.ID, &domain.NotificationChannelPreferences{Enabled: true})
	// The app writes these reminders for people whose inbox is on.
	viewer := user.ID
	scope := store.MetadataRecordScope{Write: []store.RecordKey{{Kind: "notificationPreferences", ID: viewer}}}
	if err := f.s.store.MutateWorkspaceScoped(t.Context(), f.record.WorkspaceKey, "notification_preferences.updated", viewer, nil, scope, func(next *domain.Bootstrap) error {
		preferences := next.NotificationPreferences[viewer]
		preferences.Inbox.Enabled = true
		next.NotificationPreferences[viewer] = preferences
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for line, overdue := range map[string]bool{"A project update is overdue": true, "A project update is due soon": false} {
		before := len(f.sent)
		project := remindProject(t, f.s, p.workspace, team, overdue, user.ID)
		chatPersonalRun(t, f)
		found := false
		for _, message := range f.sent[before:] {
			content, _ := message["content"].(string)
			found = found || strings.Contains(content, project.Name) && strings.Contains(content, line) && strings.Contains(content, "/project/"+project.ID+"/overview")
		}
		if !found {
			t.Errorf("%s: no such message in %v", line, f.sent[before:])
		}
	}
}

func TestDeletedProjectUpdateReminderStaysDeleted(t *testing.T) {
	p := newNoticePeers(t)
	user := p.data.Viewer.ID
	on := map[string]any{"enabled": true}
	authRequest[any](t, p.admin, http.MethodPatch, p.host.URL+"/api/notification-preferences", map[string]any{"inbox": on, "email": on, "emailFormat": "immediate"}, p.workspace, http.StatusOK)
	for _, overdue := range []bool{true, false} {
		project := remindProject(t, p.service, p.workspace, p.data.Teams[0].ID, overdue, user)
		mails := func() int {
			p.service.dispatchNotificationEmails(t.Context(), p.workspace)
			n := 0
			for _, mail := range p.sinks[0].take() {
				if strings.Contains(mail.text, project.ID) {
					n++
				}
			}
			return n
		}
		if n := mails(); n != 1 {
			t.Fatalf("initial mails = %d", n)
		}
		id := p.reminderDeliveries(t, project.ID)[user].NotificationID
		authRequest[domain.Notification](t, p.admin, http.MethodPatch, p.host.URL+"/api/notifications/"+id, map[string]bool{"deleted": true}, p.workspace, http.StatusOK)
		now := time.Now().UTC()
		for _, at := range []time.Time{now, now.Add(24 * time.Hour)} {
			if err := p.service.maintainAdvancedSchedulesAt(store.WithColdWork(t.Context(), "delivery-scheduler"), p.workspace, at); err != nil {
				t.Fatal(err)
			}
			p.seed(t, func(data *domain.Bootstrap) {
				for _, item := range data.Notifications {
					if item.ProjectID == project.ID && item.RecipientID == user && item.DeletedAt == nil {
						t.Errorf("active reminder after deletion: %s", item.ID)
					}
				}
			})
			if n := mails(); n != 0 {
				t.Errorf("repeat mails = %d", n)
			}
		}
	}
}
