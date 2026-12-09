package main

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func drainPostCommitJobs(t *testing.T, service *server) {
	t.Helper()
	ctx := service.coldWorkerContext(t.Context())
	for range 2000 {
		job, err := service.store.ClaimPostCommitJob(ctx, time.Now(), postCommitLease)
		if err != nil {
			t.Fatal(err)
		}
		if job.ID == "" {
			return
		}
		if err := service.runPostCommitJob(ctx, job); err != nil {
			t.Fatalf("run %s: %v", job.Kind, err)
		}
	}
	t.Fatal("post-commit queue did not drain")
}

func TestIssueWritesAcknowledgeBeforePostCommitWork(t *testing.T) {
	path := filepath.Join(t.TempDir(), "flow.db")
	config := rtConfig(path)
	repo, err := store.OpenDatabaseContext(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { repo.Close() })
	data, ok, err := repo.WorkspaceMetadataScoped(t.Context(), "", store.MetadataRecordScope{Fields: []string{"teams"}})
	if err != nil || !ok || len(data.Teams) == 0 {
		t.Fatalf("issue team fixture is missing: %v", err)
	}
	workspace, team := data.Workspace.URLKey, data.Teams[0].ID
	if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "test.issue_post_commit", team, nil, func(data *domain.Bootstrap) error {
		settings := teamSettings(data, team)
		settings.TriageEnabled = true
		data.TeamSettings[team] = settings
		data.WorkspaceSettings.FeatureFlags["triage-intelligence"] = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	service := &server{store: repo, authDisabled: true, uploadPath: t.TempDir()}
	handler := newHandler(service)
	blocked := make(chan struct{})
	entered, finished := make(chan store.PostCommitJob, 4), make(chan error, 4)
	service.goWorker(func(ctx context.Context) {
		service.runPostCommitWork(ctx, func(ctx context.Context, job store.PostCommitJob) error {
			entered <- job
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-blocked:
			}
			err := service.runPostCommitJob(ctx, job)
			finished <- err
			return err
		})
	})
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := service.Shutdown(ctx); err != nil {
			t.Error(err)
		}
	})
	selectJob := func() store.PostCommitJob {
		t.Helper()
		select {
		case job := <-entered:
			return job
		case <-time.After(5 * time.Second):
			t.Fatal("worker did not find the committed job")
			return store.PostCommitJob{}
		}
	}
	created := requestJSON[domain.Issue](t, handler, http.MethodPost, "/api/issue-records", map[string]any{
		"title": "Issue write receipt", "teamId": team, "stateId": "state_backlog",
	}, http.StatusCreated)
	createJob := selectJob()
	if createJob.Kind != store.PostCommitTriage || created.SuggestionsGeneratedAt != nil {
		t.Fatalf("unexpected create receipt or work kind %s", createJob.Kind)
	}
	docID := "document_content_" + created.ID
	for _, id := range []string{"folded", "unfolded"} {
		if _, err := repo.AppendDocumentCollaborationUpdate(t.Context(), workspace, store.DocumentCollaborationUpdate{ID: id, DocumentID: docID, Data: []byte{1, 2, 3}, CreatedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	updated := requestJSON[domain.Issue](t, handler, http.MethodPatch, "/api/issue-records/"+created.ID, map[string]any{
		"title": "Committed issue edit", "expectedVersion": created.Version, "description": "Saved", "descriptionData": map[string]any{"type": "doc"},
		"contentState": "AQID", "expectedDocumentVersion": 0, "documentUpdateIds": []string{"folded"},
	}, http.StatusOK)
	if updated.Title != "Committed issue edit" || updated.Version != created.Version+1 || updated.SuggestionsGeneratedAt != nil {
		t.Fatalf("PATCH did not return its committed record: %s, version %d", updated.Title, updated.Version)
	}
	if updates, err := repo.DocumentCollaborationUpdates(t.Context(), workspace, docID); err != nil || len(updates) != 2 {
		t.Fatalf("collaboration cleanup ran before the response: %v %v", updates, err)
	}
	close(blocked)
	for range 3 {
		select {
		case err := <-finished:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("committed work did not finish")
		}
	}
	if updates, err := repo.DocumentCollaborationUpdates(t.Context(), workspace, docID); err != nil || len(updates) != 1 || updates[0].ID != "unfolded" {
		t.Fatalf("cleanup must prune only the acknowledged update: %v %v", updates, err)
	}
	assertTriageEventCount(t, repo, data.Workspace.ID, 2)
	if err := service.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := repo.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := store.OpenDatabaseContext(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	stale := &server{store: reopened, authDisabled: true}
	if err := stale.runPostCommitJob(stale.coldWorkerContext(t.Context()), createJob); !errors.Is(err, store.ErrPostCommitLeaseLost) {
		t.Fatalf("replaying an acknowledged job: %v", err)
	}
	assertTriageEventCount(t, reopened, data.Workspace.ID, 2)
	if updates, err := reopened.DocumentCollaborationUpdates(t.Context(), workspace, docID); err != nil || len(updates) != 1 || updates[0].ID != "unfolded" {
		t.Fatalf("reopened collaboration updates = %v, %v", updates, err)
	}
	stale.uploadPath = t.TempDir()
	persisted := requestJSON[domain.Issue](t, newTestHandler(t, stale), http.MethodGet, "/api/issue-records/"+created.ID, nil, http.StatusOK)
	if persisted.Title != updated.Title || persisted.Version < updated.Version || persisted.SuggestionsGeneratedAt == nil {
		t.Fatalf("reopened issue title=%q version=%d suggestions=%v", persisted.Title, persisted.Version, persisted.SuggestionsGeneratedAt)
	}
}

func TestIssuePostCommitWorkRecoversAfterRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "flow.db")
	repo, err := store.OpenSQLiteTestFixture(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { repo.Close() })
	workspace := repo.Bootstrap().Workspace.URLKey
	service := &server{store: repo, authDisabled: true, uploadPath: t.TempDir()}
	handler := newHandler(service)
	issue := requestJSON[domain.Issue](t, handler, http.MethodPost, "/api/issue-records", map[string]any{"title": "Recover snapshot cleanup"}, http.StatusCreated)
	docID := "document_content_" + issue.ID
	if _, err := repo.AppendDocumentCollaborationUpdate(t.Context(), workspace, store.DocumentCollaborationUpdate{ID: "snapshot", DocumentID: docID, Data: []byte{1, 2, 3}, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	edit := map[string]any{"description": "Saved", "descriptionData": map[string]any{"type": "doc"}, "contentState": "AQID", "expectedDocumentVersion": 0, "documentUpdateIds": []string{"snapshot"}}
	requestJSON[domain.Issue](t, handler, http.MethodPatch, "/api/issue-records/"+issue.ID, edit, http.StatusOK)
	requestJSON[any](t, handler, http.MethodPatch, "/api/issue-records/"+issue.ID, edit, http.StatusConflict)
	// Claim without running, as if the process stopped after committing the edit.
	job, err := repo.ClaimPostCommitJob(t.Context(), time.Now(), time.Second)
	if err != nil || job.Kind != store.PostCommitCompact {
		t.Fatalf("committed compaction job missing: %v %v", job, err)
	}
	if err := repo.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := store.OpenSQLiteTestFixture(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	recovered, err := reopened.ClaimPostCommitJob(t.Context(), time.Now().Add(2*time.Second), postCommitLease)
	if err != nil || recovered.ID != job.ID || recovered.Attempts != 2 || recovered.Token == job.Token {
		t.Fatalf("could not reclaim the durable job: %v %v", recovered, err)
	}
	if err := reopened.FinishCollaborationJob(t.Context(), job); !errors.Is(err, store.ErrPostCommitLeaseLost) {
		t.Fatalf("previous worker could still delete updates: %v", err)
	}
	if err := reopened.FinishCollaborationJob(t.Context(), recovered); err != nil {
		t.Fatal(err)
	}
	if updates, err := reopened.DocumentCollaborationUpdates(t.Context(), workspace, docID); err != nil || len(updates) != 0 {
		t.Fatalf("recovered cleanup left acknowledged updates: %v %v", updates, err)
	}
	if next, err := reopened.ClaimPostCommitJob(t.Context(), time.Now().Add(time.Hour), postCommitLease); err != nil || next.ID != "" {
		t.Fatalf("recovered or failed write left an extra job: %v %v", next, err)
	}
}

func TestPostCommitWorkerRetries(t *testing.T) {
	repo, err := store.OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { repo.Close() })
	data := repo.Bootstrap()
	workspace := data.Workspace.URLKey
	service := &server{store: repo, authDisabled: true}
	ctx, plan := store.WithPostCommitPlan(workspaceFixtureContext(t.Context()), "test.post_commit")
	plan.Add(store.PostCommitJob{Kind: store.PostCommitDiscard, Workspace: workspace, IDs: []string{"retired"}})
	if _, err := repo.AppendDocumentCollaborationUpdate(t.Context(), workspace, store.DocumentCollaborationUpdate{ID: "update", DocumentID: "retired", Data: []byte{1}}); err != nil {
		t.Fatal(err)
	}
	if err := repo.MutateWorkspace(ctx, workspace, "test.post_commit", "retired", nil, func(*domain.Bootstrap) error { return nil }); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var attempts []int
	var result error
	service.runPostCommitWork(ctx, func(ctx context.Context, job store.PostCommitJob) error {
		attempts = append(attempts, job.Attempts)
		if len(attempts) == 1 {
			return errors.New("injected transient failure")
		}
		result = service.runPostCommitJob(ctx, job)
		cancel()
		return result
	})
	if len(attempts) != 2 || attempts[0] != 1 || attempts[1] != 2 || result != nil {
		t.Fatalf("attempts = %v, result = %v", attempts, result)
	}
	if next, err := repo.ClaimPostCommitJob(t.Context(), time.Now().Add(time.Hour), postCommitLease); err != nil || next.ID != "" {
		t.Fatalf("successful retry left a job: %v %v", next, err)
	}
	if updates, err := repo.DocumentCollaborationUpdates(t.Context(), workspace, "retired"); err != nil || len(updates) != 0 {
		t.Fatalf("successful retry left updates: %v %v", updates, err)
	}
}

func assertTriageEventCount(t *testing.T, repo *store.SQLiteStore, workspaceID string, want int) {
	t.Helper()
	page, err := repo.WorkspaceChanges(t.Context(), workspaceID, 0, 500)
	if err != nil {
		t.Fatal(err)
	}
	var count int
	for _, change := range page.Records {
		if change.Event.Type == "issue.suggestions_generated" {
			count++
		}
	}
	if count != want {
		t.Fatalf("%d committed suggestion events, want %d", count, want)
	}
}
