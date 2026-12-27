package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func scheduleBatchFixture(t *testing.T, projects, members int, maintenance bool) (*server, string, time.Time, []string) {
	t.Helper()
	t.Setenv("FLOW_DEV_AUTH_TOKENS", "true")
	f := scaleNewServerFixture(t, scaleServerStore(t))
	workspace, team := f.data.Workspace.URLKey, f.data.Teams[0].ID
	_, member := f.join(t, "Project member", "member", team)
	now := time.Now().UTC().Truncate(time.Minute)
	var issue domain.Issue
	if maintenance {
		issue = authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records",
			domain.IssueCreateInput{Title: "Scheduled SLA", TeamID: team}, workspace, http.StatusCreated)
	}
	if err := f.repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "test.schedule_batch", "", nil, func(data *domain.Bootstrap) error {
		if data.Settings == nil {
			data.Settings = map[string]any{}
		}
		data.Settings["projectUpdates"] = map[string]any{"cadenceDays": 0}
		if projects > 1 {
			p := deliveryMaintenanceProject("dismissed", f.data.Viewer, now.AddDate(0, 0, -8))
			p.UpdateCadence, p.Health = "weekly", "noUpdate"
			data.Projects = append(data.Projects, p)
			data.Notifications = append(data.Notifications, domain.Notification{
				ID: "dismissed-reminder", RecipientID: p.Lead.ID, ProjectID: p.ID, SourceID: p.ID, SourceType: "project",
				Type: notificationProjectUpdateOverdue, Actor: f.data.Viewer, CreatedAt: now, UpdatedAt: now, ArchivedAt: &now,
				GroupKey: fmt.Sprintf("%s:project:%s:update-missing:%d", p.Lead.ID, p.ID, now.AddDate(0, 0, -1).Unix()),
			})
		}
		for i := range projects {
			p := deliveryMaintenanceProject(fmt.Sprintf("scheduled-%d", i), f.data.Viewer, now.AddDate(0, 0, -8))
			p.UpdateCadence, p.TeamIDs = "weekly", []string{team}
			// Admission counts every occurrence. Delivery counts each recipient once.
			p.MemberIDs = slices.Repeat([]string{member.ID}, members)
			data.Projects = append(data.Projects, p)
		}
		if maintenance {
			data.Settings["sla"] = map[string]any{"enabled": true}
			data.SLARules = []domain.SLARule{{ID: "rule", Enabled: true, TargetMinutes: 60}}
			data.IssueSLAs = []domain.IssueSLA{{ID: "sla", IssueID: issue.ID, RuleID: "rule", Status: "active", StartedAt: now.Add(-2 * time.Hour), DueAt: now.Add(-time.Hour)}}
			payload, err := json.Marshal(domain.Document{ID: "expired-doc"})
			if err != nil {
				return err
			}
			data.Trash = append(data.Trash, domain.TrashEntry{ID: "expired", ResourceType: "document", ResourceID: "expired-doc", Payload: payload, DeletedAt: now.Add(-2 * trashRetention), ExpiresAt: now.Add(-time.Hour)})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	view, err := f.repo.BoundedMetadataViewForWorkspacesForTesting(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	return &server{store: view, uploadPath: t.TempDir()}, workspace, now, []string{f.data.Viewer.ID, member.ID}
}

func TestAdvancedScheduleReminderBatches(t *testing.T) {
	const projects = 8
	svc, workspace, now, recipients := scheduleBatchFixture(t, projects, 1024, false)
	// Even before ID bytes, 8,192 candidates require over 96 MiB.
	store.LowerMetadataOperationWorkForTesting(t, 96<<20)
	ctx := store.WithColdWork(t.Context(), "delivery-scheduler")
	seen := map[string]time.Time{}
	for pass := range projects + 1 {
		at := now.Add(time.Duration(pass) * time.Minute)
		if err := svc.maintainAdvancedSchedulesAt(ctx, workspace, at); err != nil {
			t.Fatalf("pass %d: %v", pass, err)
		}
		previous := len(seen)
		current := map[string]time.Time{}
		archived := 0
		for _, id := range recipients {
			page, err := svc.store.QueryNotifications(ctx, store.NotificationQuery{Workspace: workspace, UserID: id, IncludeArchived: true, IncludeDeleted: true, Limit: 100})
			if err != nil {
				t.Fatal(err)
			}
			for _, item := range page.Notifications {
				if !projectUpdateReminder(item) {
					continue
				}
				if item.ID == "dismissed-reminder" && item.ArchivedAt != nil && item.ArchivedAt.Equal(now) {
					archived++
					continue
				}
				want := fmt.Sprintf("%s:project:%s:update-missing:%d", id, item.ProjectID, now.AddDate(0, 0, -1).Unix())
				if item.Type != notificationProjectUpdateOverdue || item.OccurrenceCount != 1 || item.GroupKey != want || item.ArchivedAt != nil || item.DeletedAt != nil || !current[want].IsZero() {
					t.Fatalf("pass %d: unexpected reminder %q", pass, item.GroupKey)
				}
				first, ok := seen[want]
				if !ok {
					first = at
				}
				if !item.CreatedAt.Equal(first) {
					t.Fatalf("pass %d: %s created at %v, want %v", pass, want, item.CreatedAt, first)
				}
				current[want] = first
			}
		}
		if archived != 1 {
			t.Fatalf("pass %d: got %d archived reminders, want one", pass, archived)
		}
		seen = current
		if previous == projects*len(recipients) {
			break
		}
		if len(seen) <= previous || pass == 0 && len(seen) == projects*len(recipients) {
			t.Fatalf("pass %d: reminder count went from %d to %d", pass, previous, len(seen))
		}
	}
	for i := range projects {
		for _, id := range recipients {
			key := fmt.Sprintf("%s:project:scheduled-%d:update-missing:%d", id, i, now.AddDate(0, 0, -1).Unix())
			if seen[key].IsZero() {
				t.Errorf("missing %s", key)
			}
		}
	}
	checkReminderPassesIdle(t, svc, workspace, now.Add(time.Hour))
}

func TestAdvancedScheduleRefusedReminderMaintenance(t *testing.T) {
	svc, workspace, now, recipients := scheduleBatchFixture(t, 1, 8192, true)
	store.LowerMetadataOperationWorkForTesting(t, 96<<20)
	ctx := store.WithColdWork(t.Context(), "delivery-scheduler")
	if err := svc.maintainAdvancedSchedulesAt(ctx, workspace, now); err != nil {
		t.Errorf("SLA pass: %v", err)
	}
	if count, err := svc.purgeExpiredTrash(store.WithColdWork(t.Context(), "storage-maintenance"), workspace, now); err != nil || count != 1 {
		t.Errorf("purged %d entries, want one: %v", count, err)
	}
	data := advancedScheduleNative(t, svc.store, workspace)
	if len(data.IssueSLAs) != 1 || data.IssueSLAs[0].Status != "breached" || len(data.SLAEvents) != 1 || len(data.Trash) != 0 {
		t.Errorf("SLAs %+v, events %d, trash %d", data.IssueSLAs, len(data.SLAEvents), len(data.Trash))
	}
	for _, id := range recipients {
		page, err := svc.store.QueryNotifications(ctx, store.NotificationQuery{Workspace: workspace, UserID: id})
		if err != nil || slices.ContainsFunc(page.Notifications, projectUpdateReminder) {
			t.Fatalf("refused reminder group for %s: %v", id, err)
		}
	}
}

func TestAdvancedScheduleSmallStatements(t *testing.T) {
	var baseline int64
	for _, members := range []int{1, 2} {
		svc, workspace, now, _ := scheduleBatchFixture(t, 1, members, false)
		for pass := range 2 {
			var statements, starts, lookups atomic.Int64
			ctx := store.WithSQLTransactionCountForTesting(store.WithColdWork(t.Context(), "delivery-scheduler"), &starts)
			ctx = store.WithSQLStatementObserver(ctx, func(query string) {
				statements.Add(1)
				if strings.Contains(query, "SELECT resource_id,data FROM workspace_content_records") && strings.Contains(query, "kind='notification'") {
					lookups.Add(1)
				}
			})
			if err := svc.maintainAdvancedSchedulesAt(ctx, workspace, now.Add(time.Duration(pass)*time.Minute)); err != nil {
				t.Fatal(err)
			}
			if pass == 0 {
				if lookups.Load() != 2 {
					t.Errorf("got %d reminder reads, want one active and one dismissal query", lookups.Load())
				}
				t.Logf("small write used %d statements", statements.Load())
				if baseline == 0 {
					baseline = statements.Load()
				}
				if starts.Load() == 0 || statements.Load() != baseline {
					t.Errorf("small write used %d statements, want %d and a transaction", statements.Load(), baseline)
				}
			} else if statements.Load() != 1 || starts.Load() != 0 {
				t.Errorf("settled pass used %d statements and %d transactions, want one read", statements.Load(), starts.Load())
			}
		}
	}
}

func TestAdvancedScheduleUnknownCommit(t *testing.T) {
	svc, workspace, now, _ := scheduleBatchFixture(t, 2, 1, false)
	commits := 0
	svc.store.SetWriteCommitForTesting(t, false, nil, func(tx *sql.Tx) error {
		commits++
		if err := tx.Commit(); err != nil {
			return err
		}
		return store.ErrMetadataWorkBudget
	}, false)
	err := svc.maintainAdvancedSchedulesAt(store.WithColdWork(t.Context(), "delivery-scheduler"), workspace, now)
	if !errors.Is(err, store.ErrCommitOutcomeUnknown) || commits != 1 {
		t.Fatalf("got %d commits and %v, want a single unknown result", commits, err)
	}
}
