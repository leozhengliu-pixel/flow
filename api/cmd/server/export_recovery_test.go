package main

import (
	"context"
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
