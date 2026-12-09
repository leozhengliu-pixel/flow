package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strconv"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestScalePulseSummaryWriterServerPolicyOutcomes(t *testing.T) {
	previousDefaults := domain.CurrentCreationDefaults()
	defer domain.SetCreationDefaults(previousDefaults)
	email, desktop, format := false, true, "immediate"
	operator := previousDefaults
	operator.User.EmailNotifications, operator.User.DesktopNotifications, operator.User.EmailFormat = &email, &desktop, &format
	domain.SetCreationDefaults(operator)
	database := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo, err := store.OpenDatabaseContext(t.Context(), database)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	{
		enabled := domain.NotificationChannelPreferences{Enabled: true}
		empty := domain.NotificationChannelPreferences{Enabled: true, Categories: map[string]bool{}}
		pulseOff := domain.NotificationChannelPreferences{Enabled: true, Categories: map[string]bool{"pulse": false}}
		for index, scenario := range []struct {
			name     string
			prefs    *domain.NotificationPreferences
			push     bool
			disabled bool
			schedule string
			seen     bool
			eligible bool
			total    int
			channels []string
			skip     bool
		}{
			{name: "operator-defaults-missing", eligible: true, total: 2, channels: []string{"desktop"}},
			{name: "nil-categories-digest", prefs: &domain.NotificationPreferences{UserID: "different-map-key", Inbox: enabled, Email: enabled, Desktop: enabled, EmailFormat: "digest", DelayLowPriority: true}, eligible: true, total: 2, channels: []string{"desktop", "email"}},
			{name: "empty-categories-chat-push", prefs: &domain.NotificationPreferences{Inbox: empty, Email: empty, Desktop: empty, Chat: &empty, EmailFormat: "immediate"}, push: true, eligible: true, total: 2, channels: []string{"chat", "desktop", "email", "push"}},
			{name: "explicit-pulse-category-off", prefs: &domain.NotificationPreferences{Inbox: pulseOff, Email: enabled, Desktop: enabled}, eligible: true, total: 2},
			{name: "present-zero-preferences", prefs: &domain.NotificationPreferences{}, eligible: true, total: 2},
			{name: "disabled-feature", disabled: true, eligible: true, total: 2, skip: true},
			{name: "queued-schedule-changed", schedule: "weekly", eligible: true, total: 2, skip: true},
			{name: "already-delivered-cursor", seen: true, eligible: true, total: 2, skip: true},
			{name: "ineligible-cursor-only", eligible: false, total: 2},
			{name: "no-updates-cursor-only", eligible: true, total: 0},
		} {
			t.Run(scenario.name, func(t *testing.T) {
				// Each case starts with its own workspace and canonical preferences.
				f := resourceAccessScaleFixture(t, repo)
				if err := f.service.stopDeliveryScheduler(t.Context()); err != nil {
					t.Fatal(err)
				}
				workspace, user := f.data.Workspace.URLKey, f.data.Viewer
				end := time.Date(2026, 11, 20+index, 6, 0, 0, 0, time.UTC)
				now := end.Add(17*time.Hour + 30*time.Minute)
				due := []pulseDue{{user: user, schedule: "daily", start: end.Add(-24 * time.Hour), end: end, eligible: scenario.eligible, total: scenario.total,
					refs: []domain.PulseUpdateRef{{ID: "complete-update", Kind: "project", SourceID: "source", Source: "Complete source", At: end.Add(-time.Hour)}}}}
				notification := newPulseSummaryNotification(due[0], now)
				for _, phase := range []string{"warm", "reopened"} {
					t.Run(phase, func(t *testing.T) {
						repo.SetWebhookSink(nil)
						repo.SetRealtimeSink(nil)
						if err := repo.ReloadWorkspace(t.Context(), workspace); err != nil {
							t.Fatal(err)
						}
						if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "scale_p21.pulse_fixture", "", nil, func(data *domain.Bootstrap) error {
							data.WorkspaceSettings.FeatureFlags["pulse"] = !scenario.disabled
							data.WorkspaceSettings.FeatureSettings.PulseWorkspaceSchedule = "daily"
							cursor := end.Add(-24 * time.Hour)
							if scenario.seen {
								cursor = end
							}
							data.Settings["pulseDeliveryCursors"] = map[string]time.Time{user.ID: cursor}
							settings := data.UserSettings[user.ID]
							settings.PulseSchedule = scenario.schedule
							data.UserSettings[user.ID] = settings
							data.PushSubscriptions = slices.DeleteFunc(data.PushSubscriptions, func(item domain.PushSubscription) bool { return item.UserID == user.ID })
							if scenario.push {
								data.PushSubscriptions = append(data.PushSubscriptions, domain.PushSubscription{ID: "summary-policy-push", UserID: user.ID, Enabled: true, Endpoint: "https://example.test/push"})
							}
							data.Notifications = slices.DeleteFunc(data.Notifications, func(item domain.Notification) bool { return item.ID == notification.ID })
							data.NotificationDeliveries = slices.DeleteFunc(data.NotificationDeliveries, func(item domain.NotificationDelivery) bool { return item.NotificationID == notification.ID })
							return nil
						}); err != nil {
							t.Fatal(err)
						}
						// A whole-workspace callback synthesizes default preferences.
						// Write just the preference field to stage a missing row.
						ctx := store.ContextWithActor(t.Context(), user)
						scope := store.MetadataRecordScope{Write: []store.RecordKey{{Kind: "notificationPreferences", ID: user.ID}}}
						if err := repo.MutateWorkspaceScoped(ctx, workspace, "notification_preferences.updated", user.ID, nil, scope, func(data *domain.Bootstrap) error {
							delete(data.NotificationPreferences, user.ID)
							if scenario.prefs != nil {
								data.NotificationPreferences[user.ID] = *scenario.prefs
							}
							return nil
						}); err != nil {
							t.Fatal(err)
						}
						policy, policyErr := repo.ReadCanonicalRecords(t.Context(), workspace, []store.RecordKey{{Kind: "notificationPreferences", ID: user.ID}}, "detail")
						if policyErr != nil || len(policy.Items) != 1 || policy.Items[0].Omitted || policy.Items[0].Missing != (scenario.prefs == nil) {
							t.Fatal("fixture did not stage canonical preferences", policy, policyErr)
						}
						if scenario.prefs != nil {
							var canonical domain.NotificationPreferences
							if err := json.Unmarshal(policy.Items[0].Data, &canonical); err != nil || !reflect.DeepEqual(canonical, *scenario.prefs) {
								t.Fatal("canonical preferences differ from native preimage", canonical, err)
							}
						}
						source := repo
						if phase == "reopened" {
							var err error
							source, err = store.OpenDatabaseContext(t.Context(), database)
							if err != nil {
								t.Fatal(err)
							}
							t.Cleanup(func() { _ = source.Close() })
						}
						head := issueGoldenHead(t, repo, workspace)
						journal, err := repo.RecordJournalHead(t.Context(), f.data.Workspace.ID)
						if err != nil {
							t.Fatal(err)
						}
						var events []string
						source.SetRealtimeSink(func(key string, event domain.RealtimeEvent) {
							if key == workspace {
								events = append(events, event.Type)
							}
						})
						defer source.SetRealtimeSink(nil)
						candidate := store.PulseSummaryCandidate{UserID: user.ID, Schedule: "daily", End: end}
						if scenario.eligible && scenario.total > 0 {
							candidate.Notification = &notification
						}
						if err := source.CommitPulseSummaries(t.Context(), workspace, []store.PulseSummaryCandidate{candidate}, pulseSummaryDispatch); err != nil {
							t.Fatal("summary policy write failed", err)
						}
						stored, recordErr := repo.NotificationRecord(t.Context(), workspace, user.ID, notification.ID)
						if len(scenario.channels) > 0 {
							if recordErr != nil || stored.ID != notification.ID || stored.Payload == nil || !slices.Equal(stored.Payload.UpdateIDs, []string{"complete-update"}) {
								t.Fatalf("persisted summary %+v (%v)", stored, recordErr)
							}
						} else if !errors.Is(recordErr, sql.ErrNoRows) {
							t.Fatalf("expected no durable summary, got %s (%v)", stored.ID, recordErr)
						}
						items := pulseSummaryDeliveryRows(t, repo, workspace, notification.ID, now)
						if len(items) != len(scenario.channels) {
							t.Fatalf("%d deliveries, want %v", len(items), scenario.channels)
						}
						for i, channel := range scenario.channels {
							item := items[i]
							status := "pending"
							if channel == "email" && scenario.prefs.EmailFormat == "digest" {
								status = "digest"
								// This case starts on Saturday evening.
								deadline := time.Date(2026, 11, 23, 9, 0, 0, 0, time.UTC)
								if item.NextAttemptAt == nil || !item.NextAttemptAt.Equal(deadline) {
									t.Fatalf("digest due %v, want %s", item.NextAttemptAt, deadline)
								}
							} else if item.NextAttemptAt != nil {
								t.Fatalf("pending %s has a retry deadline %v", channel, item.NextAttemptAt)
							}
							if item.ID != "delivery_"+notification.ID+"_"+channel || item.Channel != channel || item.Status != status || item.RecipientID != user.ID || item.Attempts != 0 {
								t.Fatalf("delivery %d: %+v, want %s %s", i, item, channel, status)
							}
						}
						batch, err := repo.ReadCanonicalRecords(t.Context(), workspace, []store.RecordKey{{Kind: "settings", ID: "pulseDeliveryCursors"}}, "detail")
						wantCursor := end
						if scenario.skip && !scenario.seen {
							wantCursor = end.Add(-24 * time.Hour)
						}
						var cursors map[string]time.Time
						if err != nil || len(batch.Items) != 1 || batch.Items[0].Omitted || json.Unmarshal(batch.Items[0].Data, &cursors) != nil || !cursors[user.ID].Equal(wantCursor) {
							t.Fatalf("persisted cursor %v, want %s (%v)", cursors[user.ID], wantCursor, err)
						}
						var wantEvents []string
						wantHead := head
						if len(scenario.channels) != 0 {
							wantEvents = []string{"notification.created", "pulse.summary_scheduled"}
							wantHead++
						}
						if !slices.Equal(events, wantEvents) || issueGoldenHead(t, repo, workspace) != wantHead {
							t.Fatalf("pulse policy events %v, want %v at %d", events, wantEvents, wantHead)
						}
						page, err := repo.ReadCommittedChanges(t.Context(), f.data.Workspace.ID, journal, 10, syncV2DeltaBytes)
						wantTransactions := 1
						if scenario.skip {
							wantTransactions = 0
						}
						if err != nil || page.ResyncRequired || page.HasMore || len(page.Transactions) != wantTransactions || (page.Head == journal) != scenario.skip {
							t.Fatalf("unexpected pulse journal after %s: head %s, %d transactions (%v)", journal, page.Head, len(page.Transactions), err)
						}
						if source.MetadataWorkUsedForTesting() != 0 || source.WorkspaceMetadataDecodes() != 0 {
							t.Fatal("typed policy writer leaked work or decoded full metadata")
						}
					})
				}
			})
		}
	}
}

func TestScalePulseSummaryWriterSchedulerOutcomes(t *testing.T) {
	database := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo, err := store.OpenDatabaseContext(t.Context(), database)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	{
		f := resourceAccessScaleFixture(t, repo)
		if err := f.service.stopDeliveryScheduler(t.Context()); err != nil {
			t.Fatal(err)
		}
		workspace, user := f.data.Workspace.URLKey, f.data.Viewer
		if len(f.data.Teams) == 0 {
			t.Fatal("scheduler fixture has no team")
		}
		now := time.Date(2026, 11, 16, 10, 0, 0, 0, time.UTC)
		end := time.Date(2026, 11, 16, 6, 0, 0, 0, time.UTC)
		notificationID := "pulse_" + user.ID + "_" + strconv.FormatInt(end.Unix(), 10)
		projectID := "pulse-scheduler-" + user.ID
		if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "scale_p21.pulse_fixture", "", nil, func(data *domain.Bootstrap) error {
			data.WorkspaceSettings.FeatureFlags["pulse"] = true
			data.WorkspaceSettings.FeatureSettings.PulseWorkspaceSchedule = "daily"
			settings := data.UserSettings[user.ID]
			settings.PulseSchedule, settings.Timezone = "daily", "UTC"
			data.UserSettings[user.ID] = settings
			data.Projects = append(data.Projects, domain.Project{
				ID: projectID, Name: "Scheduler project", TeamIDs: []string{f.data.Teams[0].ID}, MemberIDs: []string{user.ID},
			})
			data.ProjectUpdates[projectID] = []domain.ProjectUpdate{{
				ID: "scheduler-update", ProjectID: projectID, Body: "Complete scheduler update",
				User: domain.User{ID: "pulse-scheduler-writer", Name: "Writer", DisplayName: "Writer"}, CreatedAt: now.Add(-5 * time.Hour),
			}}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		for _, phase := range []string{"warm", "reopened"} {
			t.Run(phase, func(t *testing.T) {
				if err := repo.ReloadWorkspace(t.Context(), workspace); err != nil {
					t.Fatal(err)
				}
				if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "scale_p21.pulse_fixture", "", nil, func(data *domain.Bootstrap) error {
					data.Settings["pulseDeliveryCursors"] = map[string]time.Time{user.ID: end.Add(-24 * time.Hour)}
					data.Notifications = slices.DeleteFunc(data.Notifications, func(item domain.Notification) bool { return item.ID == notificationID })
					data.NotificationDeliveries = slices.DeleteFunc(data.NotificationDeliveries, func(item domain.NotificationDelivery) bool { return item.NotificationID == notificationID })
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				source := repo
				if phase == "reopened" {
					var err error
					source, err = store.OpenDatabaseContext(t.Context(), database)
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = source.Close() })
				}
				head := issueGoldenHead(t, repo, workspace)
				var events []domain.RealtimeEvent
				source.SetRealtimeSink(func(key string, event domain.RealtimeEvent) {
					if key == workspace {
						events = append(events, event)
					}
				})
				defer source.SetRealtimeSink(nil)
				scheduler := &server{store: source}
				if err := scheduler.preparePulseSummaries(t.Context(), workspace, now); err != nil {
					t.Fatal("scheduler write failed", err)
				}
				if err := scheduler.preparePulseSummaries(t.Context(), workspace, now); err != nil || len(events) != 2 {
					t.Fatal("scheduler did not publish one summary and one recipient signal", err, events)
				}
				if events[0].Type != "notification.created" || events[0].AggregateID != notificationID || events[1].Type != "pulse.summary_scheduled" {
					t.Fatalf("publication order or recipient signal changed: %+v", events)
				}
				changes, err := repo.WorkspaceChanges(t.Context(), f.data.Workspace.ID, head, 10)
				if err != nil || changes.HasMore || changes.ResyncRequired || len(changes.Records) != 1 || changes.Head != head+1 ||
					changes.Records[0].Seq != head+1 || changes.Records[0].Event.Type != "pulse.summary_scheduled" {
					t.Fatalf("unexpected schedule replay after %d: %+v (%v)", head, changes, err)
				}
				notification, err := repo.NotificationRecord(t.Context(), workspace, user.ID, notificationID)
				if err != nil || notification.RecipientID != user.ID || notification.Type != "pulseSummary" || !notification.CreatedAt.Equal(now) ||
					notification.Payload == nil || notification.Payload.Schedule != "daily" || notification.Payload.Total != 1 ||
					notification.Payload.WindowEnd == nil || !notification.Payload.WindowEnd.Equal(end) || !slices.Equal(notification.Payload.UpdateIDs, []string{"scheduler-update"}) {
					t.Fatal("scheduler summary is incomplete", notification, err)
				}
				items := pulseSummaryDeliveryRows(t, repo, workspace, notificationID, now)
				if len(items) != 2 || items[0].Channel != "desktop" || items[0].Status != "pending" || items[0].NextAttemptAt != nil ||
					items[1].Channel != "email" || items[1].Status != "digest" || items[1].NextAttemptAt == nil || !items[1].NextAttemptAt.Equal(now.Add(time.Hour)) {
					t.Fatalf("scheduled delivery order, status or retry time changed: %+v", items)
				}
				cursor, err := repo.ReadCanonicalRecords(t.Context(), workspace, []store.RecordKey{{Kind: "settings", ID: "pulseDeliveryCursors"}}, "detail")
				var cursors map[string]time.Time
				if err != nil || len(cursor.Items) != 1 || cursor.Items[0].Omitted || json.Unmarshal(cursor.Items[0].Data, &cursors) != nil || !cursors[user.ID].Equal(end) {
					t.Fatalf("scheduler cursor %v, want %s (%v)", cursors[user.ID], end, err)
				}
				if source.MetadataWorkUsedForTesting() != 0 || source.WorkspaceMetadataDecodes() != 0 {
					t.Fatal("scheduler writer leaked work or decoded full metadata")
				}
			})
		}
	}
}

func pulseSummaryDeliveryRows(t *testing.T, repo *store.SQLiteStore, workspace, notification string, now time.Time) []domain.NotificationDelivery {
	t.Helper()
	read, err := repo.BeginDueNotificationDeliveryRead(t.Context(), workspace, store.NotificationDeliverySelection{Statuses: []string{"pending", "digest"}}, now.AddDate(0, 0, 8))
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	var rows []domain.NotificationDelivery
	for _, item := range read.Deliveries {
		if item.NotificationID == notification {
			rows = append(rows, item)
		}
	}
	return rows
}
