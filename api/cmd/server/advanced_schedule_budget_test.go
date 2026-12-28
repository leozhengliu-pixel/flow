package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func scheduleBudgetFixture(t *testing.T, members int, maintenance bool) (*server, string, time.Time, string) {
	t.Helper()
	f := scaleNewServerFixture(t, scaleServerStore(t))
	workspace, team := f.data.Workspace.URLKey, f.data.Teams[0].ID
	now := time.Now().UTC().Truncate(time.Minute)
	var issue domain.Issue
	if maintenance {
		issue = authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records",
			domain.IssueCreateInput{Title: "Scheduled SLA", TeamID: team}, workspace, http.StatusCreated)
	}
	if err := f.repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "test.schedule_budget", "", nil, func(data *domain.Bootstrap) error {
		if data.Settings == nil {
			data.Settings = map[string]any{}
		}
		data.Settings["projectUpdates"] = map[string]any{"cadenceDays": 0}
		project := deliveryMaintenanceProject("scheduled", f.data.Viewer, now.AddDate(0, 0, -8))
		project.UpdateCadence, project.TeamIDs = "weekly", []string{team}
		// Admission counts every member occurrence.
		project.MemberIDs = slices.Repeat([]string{f.data.Viewer.ID}, members)
		data.Projects = append(data.Projects, project)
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
	return &server{store: view, uploadPath: t.TempDir()}, workspace, now, f.data.Viewer.ID
}

func TestAdvancedScheduleContention(t *testing.T) {
	svc, workspace, now, _ := scheduleBudgetFixture(t, 6144, true)
	defer store.SetMetadataWorkRetryWaitForTesting(0)()
	// The reminder attempt rolls back. The SLA pass commits and numbers
	// its event in a separate transaction on MySQL and PostgreSQL.
	writerStarts := int64(2)
	if platformDatabaseFixtureScaleDatabaseConfig(t).Driver != "sqlite" {
		writerStarts++
	}
	for _, tc := range []struct {
		name   string
		room   int
		starts int64
		status string
	}{{"preflight", 0, 0, "active"}, {"writer", 8 << 20, writerStarts, "breached"}} {
		t.Run(tc.name, func(t *testing.T) {
			// Leave the write reserve intact. The reminders fit an idle budget.
			release, err := svc.store.HoldMetadataReadWorkForTesting(svc.store.MetadataWorkReadRoomForTesting() - tc.room)
			if err != nil {
				t.Fatal(err)
			}
			release = sync.OnceFunc(release)
			defer release()
			var starts atomic.Int64
			ctx := store.WithSQLTransactionCountForTesting(store.WithColdWork(t.Context(), "delivery-scheduler"), &starts)
			err = svc.maintainAdvancedSchedulesAt(ctx, workspace, now)
			if !store.MetadataWorkContended(err) || starts.Load() != tc.starts {
				t.Fatalf("got %v (contended=%t) and %d transactions, want contention and %d", err, store.MetadataWorkContended(err), starts.Load(), tc.starts)
			}
			release()
			if got := advancedScheduleNative(t, svc.store, workspace).IssueSLAs[0].Status; got != tc.status {
				t.Fatalf("SLA status = %s, want %s", got, tc.status)
			}
		})
	}
}

func TestAdvancedScheduleRefusedReminderMaintenance(t *testing.T) {
	svc, workspace, now, viewer := scheduleBudgetFixture(t, 8192, true)
	// Even before ID bytes the candidates require over 96 MiB.
	store.LowerMetadataOperationWorkForTesting(t, 96<<20)
	ctx := store.WithColdWork(t.Context(), "delivery-scheduler")
	if err := svc.maintainAdvancedSchedulesAt(ctx, workspace, now); !errors.Is(err, store.ErrMetadataWorkBudget) {
		t.Fatalf("expected the refused reminders in the result, got %v", err)
	}
	data := advancedScheduleNative(t, svc.store, workspace)
	if len(data.IssueSLAs) != 1 || data.IssueSLAs[0].Status != "breached" || len(data.SLAEvents) != 1 || data.SLAEvents[0].Type != "breached" {
		t.Errorf("SLAs %+v, events %+v", data.IssueSLAs, data.SLAEvents)
	}
	if !slices.ContainsFunc(data.Projects, func(p domain.Project) bool { return p.ID == "scheduled" && p.Health == "onTrack" }) {
		t.Error("SLA pass changed project health")
	}
	page, err := svc.store.QueryNotifications(ctx, store.NotificationQuery{Workspace: workspace, UserID: viewer, IncludeArchived: true, IncludeDeleted: true})
	if err != nil || slices.ContainsFunc(page.Notifications, projectUpdateReminder) {
		t.Fatalf("expected no project reminder, got %v, %v", page.Notifications, err)
	}
	var starts atomic.Int64
	err = svc.maintainAdvancedSchedulesAt(store.WithSQLTransactionCountForTesting(ctx, &starts), workspace, now.Add(time.Minute))
	if !errors.Is(err, store.ErrMetadataWorkBudget) || store.MetadataWorkContended(err) || starts.Load() != 1 {
		t.Fatalf("without due SLA got %v and %d transactions, want one size refusal", err, starts.Load())
	}
}

func TestAdvancedScheduleTrashWithoutProjects(t *testing.T) {
	svc, workspace, now, _ := scheduleBudgetFixture(t, 8192, true)
	store.LowerMetadataOperationWorkForTesting(t, 96<<20)
	if count, err := svc.purgeExpiredTrash(store.WithColdWork(t.Context(), "storage-maintenance"), workspace, now); err != nil || count != 1 {
		t.Fatalf("purged %d entries, want one: %v", count, err)
	}
	data := advancedScheduleNative(t, svc.store, workspace)
	if len(data.Trash) != 0 || data.IssueSLAs[0].Status != "active" {
		t.Fatal("expected empty Trash and an unchanged SLA")
	}
}

func TestAdvancedScheduleSmallStatements(t *testing.T) {
	var writeTotal int64
	for _, members := range []int{1, 2} {
		svc, workspace, now, _ := scheduleBudgetFixture(t, members, false)
		for _, tc := range []struct {
			name  string
			at    time.Time
			reads int64
			write bool
		}{
			{"future", now.AddDate(0, 0, -2), 1, false},
			// Active reminders, dismissals, membership presence and former members.
			{"due", now, 4, true},
			{"settled", now.Add(time.Minute), 1, false},
		} {
			var starts, reads, total, lookups atomic.Int64
			ctx := store.WithSQLTransactionCountForTesting(store.WithColdWork(t.Context(), "delivery-scheduler"), &starts)
			ctx = store.WithSQLStatementObserver(ctx, func(query string) {
				total.Add(1)
				if strings.Contains(query, "SELECT resource_id,data FROM workspace_content_records") && strings.Contains(query, "kind='notification'") {
					lookups.Add(1)
				}
				if starts.Load() == 0 {
					reads.Add(1)
				}
			})
			if err := svc.maintainAdvancedSchedulesAt(ctx, workspace, tc.at); err != nil {
				t.Fatal(err)
			}
			if tc.write {
				if lookups.Load() != 2 {
					t.Errorf("got %d reminder lookups, want one active and one dismissal query", lookups.Load())
				}
				if writeTotal == 0 {
					writeTotal = total.Load()
				} else if total.Load() != writeTotal {
					t.Errorf("duplicate member changed write statements from %d to %d", writeTotal, total.Load())
				}
			}
			if reads.Load() != tc.reads || (starts.Load() != 0) != tc.write {
				t.Errorf("%s: got %d preflight statements and %d transactions, want %d reads and write=%t", tc.name, reads.Load(), starts.Load(), tc.reads, tc.write)
			}
		}
	}
}

func TestAdvancedSchedulePreflightWithoutDueSLA(t *testing.T) {
	svc, workspace, now, _ := scheduleBudgetFixture(t, 8192, false)
	store.LowerMetadataOperationWorkForTesting(t, 256<<10)
	ctx := store.WithColdWork(t.Context(), "delivery-scheduler")
	read, found, err := svc.store.BeginAdvancedScheduleRead(ctx, workspace)
	read.Close()
	if !found || !errors.Is(err, store.ErrMetadataWorkBudget) || store.MetadataWorkContended(err) {
		t.Fatalf("expected schedule headers to exceed the operation limit, got %v", err)
	}
	var starts atomic.Int64
	err = svc.maintainAdvancedSchedulesAt(store.WithSQLTransactionCountForTesting(ctx, &starts), workspace, now)
	if !errors.Is(err, store.ErrMetadataWorkBudget) || store.MetadataWorkContended(err) || starts.Load() != 0 {
		t.Fatalf("preflight got %v and %d transactions, want the original refusal without a write", err, starts.Load())
	}
}

func TestAdvancedScheduleUnknownCommit(t *testing.T) {
	svc, workspace, now, _ := scheduleBudgetFixture(t, 1, true)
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
