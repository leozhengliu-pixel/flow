package main

import (
	"context"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// Exercise the serving store and scheduler, without any HTTP request to advance time.
func TestDeliverySweepMaintainsAdvancedSchedules(t *testing.T) {
	for _, bounded := range []bool{false, true} {
		t.Run(fmt.Sprintf("bounded=%t", bounded), func(t *testing.T) {
			now := time.Now().UTC().Truncate(time.Minute)
			previousBreach := now.Add(-time.Hour)
			var workspace, other, viewer string
			repo := deliveryMaintenanceStore(t, bounded, func(seed *store.SQLiteStore) {
				initial := seed.Bootstrap()
				workspace, other, viewer = initial.Workspace.URLKey, "other-scheduled", initial.Viewer.ID
				if _, err := seed.CreateWorkspaceWith(store.ContextWithActor(t.Context(), initial.Viewer), "Other scheduled", other, "us", func(data *domain.Bootstrap) error {
					data.Projects = append(data.Projects, deliveryMaintenanceProject("due-project", data.Viewer, now.Add(-12*time.Hour)))
					data.Settings["projectUpdates"] = map[string]any{"cadenceDays": 1, "reminders": true}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				if err := seed.MutateWorkspace(t.Context(), workspace, "test.advanced_sweep_seed", "", nil, func(data *domain.Bootstrap) error {
					data.Settings["projectUpdates"] = map[string]any{"cadenceDays": 1}
					data.Settings["sla"] = map[string]any{"enabled": true}
					data.Projects = append(data.Projects, deliveryMaintenanceProject("missing-project", data.Viewer, now.Add(-48*time.Hour)))
					data.SLARules = []domain.SLARule{{ID: "sweep-rule", Enabled: true, TargetMinutes: 60}}
					issue := data.Issues[0]
					resumed := issue
					resumed.ID, resumed.Identifier, resumed.Number = "resumed-issue", issue.Team.Key+"-1000", 1000
					data.Issues = append(data.Issues, resumed)
					data.IssueSLAs = []domain.IssueSLA{
						{ID: "due-sla", IssueID: issue.ID, RuleID: "sweep-rule", Status: "active", DueAt: now.Add(-time.Minute)},
						{ID: "resumed-sla", IssueID: resumed.ID, RuleID: "sweep-rule", Status: "active", DueAt: now.Add(-time.Minute), BreachedAt: &previousBreach},
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			})
			svc := &server{store: repo, uploadPath: t.TempDir(), authDisabled: true}
			handler := newHandler(svc)
			for _, path := range []string{"/api/bootstrap", "/api/issue-records/bootstrap"} {
				requestJSON[domain.Bootstrap](t, handler, http.MethodGet, path+"?workspace="+workspace, nil, http.StatusOK)
				if got := advancedScheduleNative(t, repo, workspace).IssueSLAs[0].Status; got != "active" {
					t.Fatalf("GET %s changed SLA status to %s", path, got)
				}
			}
			ctx := store.WithColdWork(t.Context(), "delivery-scheduler")
			for i := range 2 {
				if err := svc.processDueDeliveries(ctx, now.Add(time.Duration(i)*time.Minute)); err != nil {
					t.Fatal(err)
				}
				data := advancedScheduleNative(t, repo, workspace)
				if got := data.IssueSLAs[0]; got.Status != "breached" || got.BreachedAt == nil || !got.BreachedAt.Equal(now) || len(data.IssueSLAs) != 2 {
					t.Fatalf("sweep %d: expected the due SLA to breach at %v, got %+v", i, now, data.IssueSLAs)
				}
				if got := data.IssueSLAs[1]; got.Status != "breached" || got.BreachedAt == nil || !got.BreachedAt.Equal(previousBreach) || len(data.SLAEvents) != 1 {
					t.Errorf("sweep %d: resumed SLA should keep its breach without emitting another event, got %+v", i, got)
				}
				if !slices.ContainsFunc(data.Projects, func(p domain.Project) bool { return p.ID == "missing-project" && p.Health == "noUpdate" }) {
					t.Errorf("sweep %d: missing project update did not change health", i)
				}
				for _, want := range []struct{ workspace, project, kind string }{
					{workspace, "missing-project", "projectUpdateReminder"},
					{other, "due-project", "projectUpdateDueReminder"},
				} {
					page, err := repo.QueryNotifications(ctx, store.NotificationQuery{Workspace: want.workspace, UserID: viewer, IncludeArchived: true, IncludeDeleted: true})
					if err != nil {
						t.Fatal(err)
					}
					count := 0
					for _, n := range page.Notifications {
						if n.ProjectID == want.project && n.Type == want.kind && n.ArchivedAt == nil {
							count++
							if !n.CreatedAt.Equal(now) {
								t.Errorf("sweep %d: reminder was recreated at %v", i, n.CreatedAt)
							}
						}
					}
					if count != 1 {
						t.Errorf("sweep %d: found %d %s reminders for %s, want one", i, count, want.kind, want.workspace)
					}
				}
				if t.Failed() {
					break
				}
			}
		})
	}
}

func TestStorageSweepPurgesTrashWithoutReads(t *testing.T) {
	for _, bounded := range []bool{false, true} {
		t.Run(fmt.Sprintf("bounded=%t", bounded), func(t *testing.T) {
			now := time.Now().UTC()
			var workspace string
			repo := deliveryMaintenanceStore(t, bounded, func(seed *store.SQLiteStore) {
				workspace = seed.Bootstrap().Workspace.URLKey
				if err := seed.MutateWorkspace(t.Context(), workspace, "test.expired_trash", "", nil, func(data *domain.Bootstrap) error {
					data.Trash = append(data.Trash,
						domain.TrashEntry{ID: "expired", DeletedAt: now.Add(-2 * trashRetention), ExpiresAt: now.Add(-trashRetention)},
						domain.TrashEntry{ID: "retained", DeletedAt: now, ExpiresAt: now.Add(trashRetention)},
					)
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			})
			svc := &server{store: repo, uploadPath: t.TempDir()}
			ctx := store.WithColdWork(t.Context(), "storage-maintenance")
			for _, want := range []int{1, 0} {
				if purged, err := svc.purgeExpiredTrash(ctx, workspace, now); err != nil || purged != want {
					t.Fatalf("storage sweep purged %d trash entries, want %d: %v", purged, want, err)
				}
			}
			if data := advancedScheduleNative(t, repo, workspace); len(data.Trash) != 1 || data.Trash[0].ID != "retained" {
				t.Fatal("storage sweep did not keep restorable trash")
			}
		})
	}
}

func deliveryMaintenanceProject(id string, lead domain.User, created time.Time) domain.Project {
	return domain.Project{ID: id, Name: id, Status: domain.ProjectStatus{Type: "started"}, Lead: &lead, Health: "onTrack", CreatedAt: created}
}

func TestDeliverySweepMaintainsTeamSettings(t *testing.T) {
	for _, bounded := range []bool{false, true} {
		t.Run(fmt.Sprintf("bounded=%t", bounded), func(t *testing.T) {
			now := time.Now().UTC().Truncate(time.Minute)
			old := now.AddDate(0, -3, 0)
			var workspace string
			repo := deliveryMaintenanceStore(t, bounded, func(seed *store.SQLiteStore) {
				workspace = seed.Bootstrap().Workspace.URLKey
				if err := seed.MutateWorkspace(t.Context(), workspace, "test.team_maintenance", "", nil, func(data *domain.Bootstrap) error {
					team := data.Teams[0]
					settings := teamSettings(data, team.ID)
					settings.AutoCloseStale, settings.StaleMonths, settings.AutoArchiveMonths = true, 1, 2
					settings.StaleStatusID = stateForTeamByType(data, team.ID, "canceled").ID
					data.TeamSettings[team.ID] = settings
					for i, status := range []string{"started", "completed"} {
						data.Issues = append(data.Issues, domain.Issue{ID: "sweep-" + status, Identifier: fmt.Sprintf("MAINT-%d", i+1000), Number: i + 1000, Version: 1,
							Title: "Maintenance candidate", Team: team, Creator: data.Viewer, State: *stateForTeamByType(data, team.ID, status), CreatedAt: old, UpdatedAt: old})
					}
					project := deliveryMaintenanceProject("sweep-completed-project", data.Viewer, old)
					project.Status.Type, project.TeamIDs, project.UpdatedAt = "completed", []string{team.ID}, old
					data.Projects = append(data.Projects, project)
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			})
			svc := &server{store: repo, uploadPath: t.TempDir(), authDisabled: true}
			ctx := store.WithColdWork(t.Context(), "delivery-scheduler")
			for i := range 2 {
				if err := svc.processDueDeliveries(ctx, now.Add(time.Duration(i)*time.Minute)); err != nil {
					t.Fatal(err)
				}
				closed, err := repo.IssueRecord(ctx, workspace, "sweep-started")
				if err != nil || !closed.AutoClosed || closed.AutoClosedAt == nil || !closed.AutoClosedAt.Equal(now) || closed.State.Type != "canceled" || closed.CanceledAt == nil || !closed.CanceledAt.Equal(now) || closed.ArchivedAt != nil {
					t.Fatalf("sweep %d: automatic closure failed: status=%s canceled=%v archived=%v, %v", i, closed.State.Type, closed.CanceledAt, closed.ArchivedAt, err)
				}
				archived, err := repo.IssueRecord(ctx, workspace, "sweep-completed")
				if err != nil || archived.ArchivedAt == nil || !archived.ArchivedAt.Equal(now) {
					t.Fatalf("sweep %d: issue was not archived: %+v, %v", i, archived.ArchivedAt, err)
				}
				data, found := repo.BootstrapFor(workspace)
				if !found || !slices.ContainsFunc(data.Projects, func(p domain.Project) bool {
					return p.ID == "sweep-completed-project" && p.ArchivedAt != nil && p.ArchivedAt.Equal(now)
				}) {
					t.Fatalf("sweep %d: completed project was not archived on the first tick", i)
				}
			}
		})
	}
}

func TestPersonalRemindersBecomeVisibleAtTheirDeadline(t *testing.T) {
	for _, bounded := range []bool{false, true} {
		t.Run(fmt.Sprintf("bounded=%t", bounded), func(t *testing.T) {
			now := time.Now().UTC()
			var workspace, user string
			repo := deliveryMaintenanceStore(t, bounded, func(seed *store.SQLiteStore) {
				initial := seed.Bootstrap()
				workspace, user = initial.Workspace.URLKey, initial.Viewer.ID
				if err := seed.MutateWorkspace(t.Context(), workspace, "test.reminder_schedule", "", nil, func(data *domain.Bootstrap) error {
					for i, at := range []time.Time{now.Add(-time.Minute), now.Add(time.Hour)} {
						data.Notifications = append(data.Notifications, domain.Notification{ID: fmt.Sprintf("reminder-%d", i),
							RecipientID: user, IssueID: data.Issues[0].ID, Type: "issueReminder", SnoozedUntil: &at, CreatedAt: now})
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			})
			for i, id := range []string{"reminder-0", "reminder-1"} {
				page, err := repo.QueryNotifications(t.Context(), store.NotificationQuery{Workspace: workspace, UserID: user, ID: id})
				if err != nil || len(page.Notifications) != 1-i {
					t.Fatalf("reminder %s visibility: count=%d, %v", id, len(page.Notifications), err)
				}
			}
		})
	}
}

func TestRecurringSweepRunsWithoutReads(t *testing.T) {
	for _, bounded := range []bool{false, true} {
		t.Run(fmt.Sprintf("bounded=%t", bounded), func(t *testing.T) {
			now := time.Date(2026, 12, 1, 1, 0, 0, 0, time.UTC)
			var workspace, sourceID string
			repo := deliveryMaintenanceStore(t, bounded, func(seed *store.SQLiteStore) {
				workspace = seed.Bootstrap().Workspace.URLKey
				if err := seed.MutateWorkspace(t.Context(), workspace, "test.recurring_sweep", "", nil, func(data *domain.Bootstrap) error {
					source := &data.Issues[0]
					sourceID = source.ID
					due := "2026-11-30"
					next := recurrenceCreationInstant(day(due), time.UTC)
					source.DueDate, source.NextOccurrenceAt, source.Recurrence = &due, &next, "FREQ=WEEKLY;BYDAY=MO"
					settings := teamSettings(data, source.Team.ID)
					settings.Timezone = "Etc/UTC"
					data.TeamSettings[source.Team.ID] = settings
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			})
			svc := &server{store: repo, uploadPath: t.TempDir(), authDisabled: true}
			for range 2 {
				if err := svc.generateRecurringIssues(t.Context(), now); err != nil {
					t.Fatal(err)
				}
			}
			old, err := repo.IssueRecord(t.Context(), workspace, sourceID)
			if err != nil || old.Recurrence != "" || old.NextOccurrenceAt != nil {
				t.Fatalf("old occurrence still owns the schedule: %+v, %v", old.NextOccurrenceAt, err)
			}
			ids, err := repo.RecurringIssueIDs(t.Context(), workspace, time.Time{}, 10)
			if err != nil || len(ids) != 1 || ids[0] == sourceID {
				t.Fatalf("recurring schedules after two sweeps: %v, %v", ids, err)
			}
			issue, err := repo.IssueRecord(t.Context(), workspace, ids[0])
			if err != nil || issue.RecurrenceSeriesID != sourceID || issue.DueDate == nil || *issue.DueDate != "2026-12-07" {
				t.Fatalf("next occurrence: due %v, series %q, %v", issue.DueDate, issue.RecurrenceSeriesID, err)
			}
		})
	}
}

func deliveryMaintenanceStore(t *testing.T, bounded bool, seed func(*store.SQLiteStore)) *store.SQLiteStore {
	t.Helper()
	t.Setenv("FLOW_BOUNDED_METADATA", "off")
	t.Setenv("FLOW_RECORD_HYDRATION", "on")
	t.Setenv("FLOW_RECORD_JOURNAL", "on")
	path := filepath.Join(t.TempDir(), "delivery.db")
	repo, err := store.OpenSQLiteTestFixture(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	seed(repo)
	if !bounded {
		return repo
	}
	if report, err := repo.PrepareBoundedMetadata(context.Background()); err != nil || !report.Ready {
		t.Fatalf("prepare bounded metadata: %+v, %v", report, err)
	}
	if err := repo.Close(); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FLOW_BOUNDED_METADATA", "on")
	serving, err := store.OpenSQLiteTestFixture(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = serving.Close() })
	if !serving.BoundedMetadataEnabled() {
		t.Fatal("bounded metadata is off")
	}
	return serving
}
