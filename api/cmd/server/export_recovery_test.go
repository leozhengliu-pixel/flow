package main

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func seedQueuedExports(t *testing.T, f scalePlatformFixture, owner string, jobs ...domain.ExportJob) {
	t.Helper()
	for i := range jobs {
		jobs[i].UserID, jobs[i].Format, jobs[i].Status = owner, "json", "queued"
	}
	ctx := store.WithMetadataFields(workspaceFixtureContext(t.Context()), "exportJobs")
	if err := f.repository.MutateWorkspace(ctx, f.data.Workspace.URLKey, "test.exports", "", nil, func(data *domain.Bootstrap) error {
		data.ExportJobs = jobs
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func storedExport(t *testing.T, f scalePlatformFixture, id string) domain.ExportJob {
	t.Helper()
	job, found, err := f.repository.ExportJobRecord(t.Context(), f.data.Workspace.URLKey, "", id, true)
	if err != nil || !found {
		t.Fatalf("read export %s: found=%t err=%v", id, found, err)
	}
	return job
}

func TestExportRecoveryWriteFailures(t *testing.T) {
	for _, failures := range []int{1, 2, 3} {
		t.Run(fmt.Sprintf("failures=%d", failures), func(t *testing.T) {
			repo := scaleServerStore(t)
			f := resourceAccessScaleFixture(t, repo)
			key, id := f.data.Workspace.URLKey, idgen.New("export_")
			seedQueuedExports(t, f, f.data.Viewer.ID, domain.ExportJob{ID: id, CreatedAt: time.Now().UTC()})
			writes := 0
			repo.SetWorkspaceCoordinator(integrationOwnershipCoordinator(func(_ context.Context, _ string, apply func() error) error {
				writes++
				// Completion, reserve the last attempt, completion, record failure.
				if writes == 1 || failures >= 2 && writes == 3 || failures == 3 && writes == 4 {
					return errors.New("injected write failure")
				}
				return apply()
			}))
			defer repo.SetWorkspaceCoordinator(nil)
			f.service.completeExport(key, id)
			job := storedExport(t, f, id)
			if failures == 1 {
				if writes != 3 || job.Status != "completed" || job.Filename == "" || job.Error != "" {
					t.Fatalf("writes=%d status=%s filename=%q error=%q", writes, job.Status, job.Filename, job.Error)
				}
				return
			}
			repo.SetWorkspaceCoordinator(nil)
			if failures == 3 {
				if job.Status != "queued" {
					t.Fatalf("before recovery: %s", job.Status)
				}
				// The last completion and the write of its failure both failed.
				// A fresh worker may only finish recording the failure.
				s := exportScheduler(t, repo, key)
				if err := s.processDueDeliveries(store.WithColdWork(t.Context(), "delivery-scheduler"), time.Now().UTC().Add(3*time.Minute)); err != nil {
					t.Fatal(err)
				}
				job = storedExport(t, f, id)
				reloadDeliveryWorkspace(t, repo, key)
			}
			if writes != 4 || job.Status != "failed" || job.CompletedAt == nil || job.Error == "" || strings.Contains(job.Error, "injected") {
				t.Fatalf("writes=%d status=%s error=%q", writes, job.Status, job.Error)
			}
			// A stopped server leaves the retry queued for a new worker.
			s := &server{store: repo, authDisabled: true}
			<-s.backgroundWork().stop()
			r := httptest.NewRequest(http.MethodPost, "/api/exports/"+id+"/retry", nil).WithContext(workspaceFixtureContext(t.Context()))
			r.Header.Set("X-Workspace-Key", key)
			r.SetPathValue("id", id)
			w := httptest.NewRecorder()
			s.retryExport(w, r)
			if retry := storedExport(t, f, id); w.Code != http.StatusAccepted || retry.Status != "queued" || retry.Error != "" || retry.CompletedAt != nil {
				t.Fatalf("retry: HTTP %d status=%s error=%q", w.Code, retry.Status, retry.Error)
			}
			f.service.completeExport(key, id)
			if got := storedExport(t, f, id); got.Status != "completed" || got.Filename == "" {
				t.Fatalf("retried export: %s", got.Status)
			}
		})
	}
}

func TestExportRecoveryUnconfirmedCommit(t *testing.T) {
	for _, recovery := range []bool{false, true} {
		t.Run(fmt.Sprintf("recovery=%t", recovery), func(t *testing.T) {
			repo := scaleServerStore(t)
			f := resourceAccessScaleFixture(t, repo)
			item := store.QueuedExport{Workspace: f.data.Workspace.URLKey, ID: idgen.New("export_")}
			seedQueuedExports(t, f, f.data.Viewer.ID, domain.ExportJob{ID: item.ID, CreatedAt: time.Now().UTC()})
			completion := 1
			if recovery {
				completion++ // Reserve the recovery attempt first.
			}
			writes, unknown := 0, false
			repo.SetWorkspaceCoordinator(integrationOwnershipCoordinator(func(_ context.Context, _ string, apply func() error) error {
				writes++
				if writes != completion {
					return apply()
				}
				defer repo.SetObservedCommitAnswerForTesting(func() error { return driver.ErrBadConn })()
				err := apply()
				unknown = errors.Is(err, store.ErrCommitOutcomeUnknown)
				return err
			}))
			defer repo.SetWorkspaceCoordinator(nil)
			ctx := store.WithSQLStatementObserver(t.Context(), func(string) {})
			f.service.runExport(f.service.coldWorkerContext(ctx), item, recovery)
			if got := storedExport(t, f, item.ID); !unknown || writes != completion || got.Status != "completed" {
				t.Fatalf("unconfirmed=%t writes=%d want=%d status=%s", unknown, writes, completion, got.Status)
			}
		})
	}
}

func exportScheduler(t *testing.T, repo *store.SQLiteStore, key string) *server {
	t.Helper()
	view, err := repo.BoundedMetadataViewForWorkspacesForTesting(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	s := &server{store: view, authDisabled: true}
	cleanupTestServer(t, s)
	return s
}

func TestExportRecoveryAfterRestart(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	f := resourceAccessScaleFixture(t, openScaleServerTestStore(t, config))
	now := time.Now().UTC()
	jobs := []domain.ExportJob{{ID: "fresh", CreatedAt: now}}
	for i := range 9 {
		jobs = append(jobs, domain.ExportJob{ID: fmt.Sprintf("old-%d", i), CreatedAt: now.Add(-time.Hour)})
	}
	seedQueuedExports(t, f, f.data.Viewer.ID, jobs...)
	if err := f.service.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	peer := openScaleServerTestStore(t, config)
	s := exportScheduler(t, peer, f.data.Workspace.URLKey)
	for i, want := range []int{8, 9} {
		if err := s.processDueDeliveries(store.WithColdWork(t.Context(), "delivery-scheduler"), now.Add(time.Duration(i)*time.Minute)); err != nil {
			t.Fatal(err)
		}
		done := 0
		for _, job := range jobs[1:] {
			if got := storedExport(t, f, job.ID); got.Status == "completed" && got.Filename != "" {
				done++
			}
		}
		if done != want || storedExport(t, f, "fresh").Status != "queued" {
			t.Fatalf("pass %d completed %d old jobs, want %d and the new job still queued", i, done, want)
		}
	}
}

func TestExportRecoveryConcurrentCompletion(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	f := resourceAccessScaleFixture(t, openScaleServerTestStore(t, config))
	key, id := f.data.Workspace.URLKey, idgen.New("export_")
	seedQueuedExports(t, f, f.data.Viewer.ID, domain.ExportJob{ID: id, CreatedAt: time.Now().UTC()})
	peer := &server{store: openScaleServerTestStore(t, config)}
	start := make(chan struct{})
	var wg sync.WaitGroup
	for _, s := range []*server{f.service, peer} {
		wg.Go(func() {
			<-start
			s.completeExport(key, id)
		})
	}
	close(start)
	wg.Wait()
	// A late worker observes the same terminal row as the winning server.
	peer.completeExport(key, id)
	counts, err := peer.store.AuditEntryTypeCounts(t.Context(), f.data.Workspace.ID)
	if err != nil {
		t.Fatal(err)
	}
	got := storedExport(t, f, id)
	if n := counts[[2]string{"export", "completed"}]; n != 1 || got.Status != "completed" || got.Filename == "" {
		t.Fatalf("completion audits=%d status=%s filename=%q", n, got.Status, got.Filename)
	}
}

func TestExportRecoveryRemoval(t *testing.T) {
	for _, deleting := range []bool{false, true} {
		t.Run(fmt.Sprintf("deleting=%t", deleting), func(t *testing.T) {
			repo := scaleServerStore(t)
			f := resourceAccessScaleFixture(t, repo)
			key, id := f.data.Workspace.URLKey, idgen.New("export_")
			_, user := resourceAccessScaleJoin(t, f, "Requester", idgen.New("requester-")+"@example.test", "member")
			seedQueuedExports(t, f, user.ID, domain.ExportJob{ID: id, CreatedAt: time.Now().UTC().Add(-time.Hour)})
			if deleting {
				if _, err := repo.ScheduleWorkspaceDeletion(t.Context(), key); err != nil {
					t.Fatal(err)
				}
			} else if err := repo.ErasePersonFromWorkspace(t.Context(), key, user.ID); err != nil {
				t.Fatal(err)
			}
			s := exportScheduler(t, repo, key)
			if err := s.processDueDeliveries(store.WithColdWork(t.Context(), "delivery-scheduler"), time.Now().UTC()); err != nil {
				t.Fatal(err)
			}
			f.service.completeExport(key, id)
			if got := storedExport(t, f, id); got.Status != "queued" || got.Filename != "" {
				t.Fatalf("status=%s filename=%q", got.Status, got.Filename)
			}
		})
	}
}

func TestExportRecoveryStalePeer(t *testing.T) {
	for _, coordinated := range []bool{false, true} {
		t.Run(fmt.Sprintf("coordinated=%t", coordinated), func(t *testing.T) {
			config := platformDatabaseFixtureScaleDatabaseConfig(t)
			f := resourceAccessScaleFixture(t, openScaleServerTestStore(t, config))
			key, owner := f.data.Workspace.URLKey, f.data.Viewer.ID
			old := time.Now().UTC().Add(-time.Hour)
			reserved := domain.ExportJob{ID: idgen.New("export_"), CreatedAt: old}
			seedQueuedExports(t, f, owner, reserved)
			peer := openScaleServerTestStore(t, config)
			if coordinated {
				peer.SetWorkspaceCoordinator(&deliveryOutcomesCoordinator{})
			}
			s := &server{store: peer}
			cleanupTestServer(t, s)
			reserved.RecoveryAt = old.Format(time.RFC3339Nano)
			missing := domain.ExportJob{ID: idgen.New("export_"), CreatedAt: old}
			seedQueuedExports(t, f, owner, missing, reserved)
			ctx := store.WithColdWork(t.Context(), "delivery-scheduler")
			jobs, _, err := peer.DueExports(ctx, []string{key}, old.Add(time.Minute), nil)
			if err != nil || len(jobs) != 2 {
				t.Fatalf("due=%v err=%v", jobs, err)
			}
			for _, job := range jobs {
				s.runExport(ctx, job, true)
			}
			for id, want := range map[string]string{missing.ID: "completed", reserved.ID: "failed"} {
				if got := storedExport(t, f, id); got.Status != want {
					t.Errorf("peer stored %s, want %s", got.Status, want)
				}
			}
		})
	}
}

func TestExportRecoveryRetryAge(t *testing.T) {
	repo := scaleServerStore(t)
	f := resourceAccessScaleFixture(t, repo)
	key, id := f.data.Workspace.URLKey, idgen.New("export_")
	old := time.Now().UTC().Add(-time.Hour)
	if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), key, "test.exports", "", nil, func(data *domain.Bootstrap) error {
		data.ExportJobs = []domain.ExportJob{{ID: id, Status: "failed", Format: "json", UserID: f.data.Viewer.ID, CreatedAt: old, CompletedAt: &old}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	s := &server{store: repo, authDisabled: true}
	<-s.backgroundWork().stop()
	r := httptest.NewRequest(http.MethodPost, "/api/exports/"+id+"/retry", nil).WithContext(workspaceFixtureContext(t.Context()))
	r.Header.Set("X-Workspace-Key", key)
	r.SetPathValue("id", id)
	w := httptest.NewRecorder()
	s.retryExport(w, r)
	if w.Code != http.StatusAccepted {
		t.Fatalf("retry returned %d", w.Code)
	}
	scheduler := exportScheduler(t, repo, key)
	now := time.Now().UTC()
	for i, want := range []string{"queued", "completed"} {
		at := now.Add(time.Duration(i*3) * time.Minute)
		if err := scheduler.processDueDeliveries(store.WithColdWork(t.Context(), "delivery-scheduler"), at); err != nil {
			t.Fatal(err)
		}
		if got := storedExport(t, f, id); got.Status != want || !got.CreatedAt.Equal(old) {
			t.Errorf("tick %d: got %s created %s, want %s created %s", i, got.Status, got.CreatedAt, want, old)
		}
	}
}

func exportReadPlan(t *testing.T, f *scaleDatabase, q string, args []any) string {
	t.Helper()
	driver := f.config.Driver
	if driver == "postgresql" {
		driver = "postgres"
	}
	db := scaleDB{f.sqlDB(t), driver}
	prefix := map[string]string{"sqlite": "EXPLAIN QUERY PLAN ", "mysql": "EXPLAIN FORMAT=TREE ", "postgres": "EXPLAIN (COSTS OFF) "}[driver]
	rows, err := db.QueryContext(t.Context(), prefix+db.rebind(q), args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var detail string
		var a, b, c int
		if driver == "sqlite" {
			err = rows.Scan(&a, &b, &c, &detail)
		} else {
			err = rows.Scan(&detail)
		}
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range strings.Split(detail, "\n") {
			if strings.Contains(line, "Filter:") || strings.Contains(line, "Index Cond:") {
				continue
			}
			if line = strings.TrimSpace(line); line != "" {
				plan = append(plan, line[:min(125, len(line))])
			}
		}
	}
	if rows.Err() != nil || len(plan) == 0 {
		t.Fatalf("export plan: %v", rows.Err())
	}
	return strings.Join(plan, " | ")
}

func TestExportRecoveryRecentPage(t *testing.T) {
	f := newScaleDatabase(t)
	now := time.Now().UTC()
	var history []domain.ExportJob
	for i := range 201 {
		job := domain.ExportJob{ID: idgen.New("export_"), UserID: f.users[0].ID, CreatedAt: now.Add(-time.Hour), Status: "completed", Format: "json"}
		if i == 200 {
			job.Status = "queued"
		}
		history = append([]domain.ExportJob{job}, history...)
	}
	save := func() {
		if err := f.repo.MutateWorkspace(workspaceFixtureContext(t.Context()), f.key, "test.exports", "", nil, func(data *domain.Bootstrap) error {
			data.ExportJobs = append([]domain.ExportJob(nil), history...)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	save()
	var plans []string
	ctx := store.WithSQLStatementArgsObserverForTesting(t.Context(), func(q string, args []any) {
		plans = append(plans, exportReadPlan(t, f, q, args))
	})
	if _, _, err := f.repo.DueExports(ctx, nil, now, nil); err != nil || len(plans) != 0 {
		t.Errorf("empty batch: %d queries, err=%v", len(plans), err)
	}
	plans = nil
	jobs, cursor, err := f.repo.DueExports(ctx, []string{f.key}, now, nil)
	if err != nil || len(jobs) != 1 || jobs[0].ID != history[0].ID {
		t.Errorf("first page: %v err=%v", jobs, err)
	}
	// While the cursor is in the older records, another job becomes due at the head.
	history[0].Status = "completed"
	history[160].Status = "queued"
	next := history[0]
	next.ID, next.Status = idgen.New("export_"), "queued"
	history = append([]domain.ExportJob{next}, history...)
	save()
	seen := map[string]bool{}
	for i := range 3 {
		plans = nil
		jobs, cursor, err = f.repo.DueExports(ctx, []string{f.key}, now, cursor)
		if err != nil || len(plans) > 2 {
			t.Fatalf("pass %d: queries=%d err=%v", i, len(plans), err)
		}
		for _, job := range jobs {
			seen[job.ID] = true
		}
		if i == 0 {
			t.Logf("%s export plans: %s", f.config.Driver, strings.Join(plans, " / "))
			if !seen[next.ID] {
				t.Error("new job missed while cursor was active")
			}
		}
	}
	if !seen[history[161].ID] {
		t.Error("older job missed")
	}
	// A busy workspace can fill both pages. The next pass still visits
	// the newest jobs in the other workspace.
	key := idgen.New("a-")
	_, err = f.repo.CreateWorkspace(store.ContextWithActor(t.Context(), f.users[0]), "Other exports", key, "us")
	if err != nil {
		t.Fatal(err)
	}
	f.workspaces = append(f.workspaces, key)
	next.ID = idgen.New("export_")
	if err := f.repo.MutateWorkspace(workspaceFixtureContext(t.Context()), key, "test.exports", "", nil, func(data *domain.Bootstrap) error {
		data.ExportJobs = []domain.ExportJob{next}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	cursor = nil
	for range 2 {
		jobs, cursor, err = f.repo.DueExports(t.Context(), []string{key, f.key}, now, cursor)
		if err != nil {
			t.Fatal(err)
		}
		for _, job := range jobs {
			seen[job.ID] = true
		}
	}
	if !seen[next.ID] {
		t.Error("the longer history hid another workspace")
	}
}
