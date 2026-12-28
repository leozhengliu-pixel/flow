package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"

	"github.com/Deln0r/ygo"
)

func checkDocumentSaveBudgetIdle(t *testing.T, service *server, key string) {
	t.Helper()
	// This fixture has no periodic workers. A refresh can close its done
	// channel before starting a successor, but stays counted until it returns.
	background := service.backgroundWork()
	streamWait(t, "document save catch-up", func() bool {
		background.mu.Lock()
		defer background.mu.Unlock()
		return background.running == 0
	})
	if personalStreamRefresh(service, key) != nil {
		t.Fatal("save catch-up still running at the budget check")
	}
}

func TestDocumentSaveBudgetAfterRefresh(t *testing.T) {
	f, d := repairFixture(t)
	f.repository.SetSaveCatchUpSink(func(string) {}, nil)
	defer f.repository.SetSaveCatchUpSink(f.service.startSaveCatchUp, f.service.copyFollowsPeers)
	defer missRepairSave(t, f, d, 1)()

	synctest.Test(t, func(t *testing.T) {
		// Keep the test clock local. The held install lock keeps attempts out of SQL.
		service := &server{}
		defer service.backgroundWork().stop()
		service.store = f.repository
		service.startSaveCatchUp(d.workspace)
		synctest.Wait()
		load := personalStreamRefresh(service, d.workspace)
		if load == nil {
			t.Fatal("expected a pending save catch-up")
		}
		// Let this worker finish its attempts without scheduling another round.
		service.backgroundWork().stopServing()
		checkDocumentSaveBudgetIdle(t, service, d.workspace)
		select {
		case <-load.done:
		default:
			t.Fatal("budget sampled before save catch-up finished")
		}
	})
}

func TestScaleLegacyCollaborativeDocumentSaveBudget(t *testing.T) {

	config := httpAllocationDatabaseFixtureScaleDatabaseConfig(t)
	legacy, err := store.OpenDatabase(config)
	if err != nil {
		t.Fatal(err)
	}
	defer legacy.Close()
	user := (&scaleDatabase{repo: legacy}).register(t, "Legacy document owner")
	key := idgen.New("legacy-save-")
	data, err := legacy.CreateWorkspace(store.ContextWithActor(t.Context(), user), "Legacy documents", key, "us")
	if err != nil {
		t.Fatal(err)
	}
	if config.Driver != "sqlite" {
		defer func() {
			if err := legacy.DeleteWorkspace(t.Context(), key); err != nil {
				t.Error(err)
			}
			if err := legacy.EraseAccount(t.Context(), user.ID); err != nil {
				t.Error(err)
			}
		}()
	}
	team := data.Teams[0].ID
	project := "seed-project-0"
	const writers, saves, documents = 3, 8, 3000
	ids := make([]string, writers)
	if err := legacy.MutateWorkspace(workspaceFixtureContext(t.Context()), key, "document.test.seed", "", nil, func(data *domain.Bootstrap) error {
		for i := range documents {
			id := fmt.Sprintf("seed-doc-%d", i)
			if i >= documents-writers {
				ids[i-(documents-writers)] = id
			}
			item := domain.Document{ID: id, SlugID: id, Title: "Legacy", Content: "Before upgrade", Creator: user, Version: 1, TeamIDs: []string{team}}
			if i == documents-writers {
				item.ProjectIDs = []string{project}
				item.InheritedTeamIDs = []string{team}
			}
			data.Documents = append(data.Documents, item)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	repo, err := store.OpenDatabase(config)
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	if !repo.BoundedMetadataEnabled() {
		t.Fatal("expected a bounded store")
	}
	datapoints := make([]domain.ProjectProgressHistoryPoint, 300)
	for i := range datapoints {
		datapoints[i] = domain.ProjectProgressHistoryPoint{Date: time.Date(2025, 1, i+1, 0, 0, 0, 0, time.UTC), Value: float64(i)}
	}
	projects := make([]domain.Project, 2000)
	for i := range projects {
		id := fmt.Sprintf("seed-project-%d", i)
		projects[i] = domain.Project{ID: id, Name: id, Status: data.ProjectStatuses[0], TeamIDs: []string{team}, ProgressHistory: datapoints, ScopeHistory: datapoints}
	}
	projects[0].Resources = []domain.ProjectResource{{ID: ids[0], ProjectID: project, Type: "document", Title: "Legacy", URL: "/" + key + "/document/" + ids[0]}}
	if err := repo.SeedDocumentBudgetProjectsForTesting(t.Context(), key, projects); err != nil {
		t.Fatal(err)
	}
	var locks atomic.Int64
	repo.SetWorkspaceCoordinator(integrationOwnershipCoordinator(func(_ context.Context, _ string, apply func() error) error {
		locks.Add(1)
		return apply()
	}))
	service := &server{store: repo, uploadPath: t.TempDir()}
	database := &scaleDatabase{repo: repo, config: config, key: key, users: []domain.User{user}}
	handler := database.handlerFor(t, service, true)
	reader := database.sqlDB(t)
	defer reader.Close()
	// Count committed changes, independent of scheduling and rolled-back
	// attempts. Only the final rename also changes a project resource.
	versions := func() (docs, linked, other int64) {
		t.Helper()
		query := pinnedRequestRebind(config.Driver, `SELECT
			SUM(CASE WHEN field='documents' THEN version ELSE 0 END),
			SUM(CASE WHEN field='projects' AND record_key=? THEN version ELSE 0 END),
			SUM(CASE WHEN field='projects' AND record_key<>? THEN version ELSE 0 END)
			FROM record_versions WHERE workspace_key=? AND field IN ('documents','projects')`)
		if err := reader.QueryRowContext(t.Context(), query, project, project, key).Scan(&docs, &linked, &other); err != nil {
			t.Fatal(err)
		}
		return
	}
	docsBefore, linkedBefore, otherBefore := versions()
	clones := store.WorkspaceMetadataClonesForTesting()
	made, reasonsBefore := scaleResidentStats()
	decodes, images := repo.WorkspaceMetadataDecodes(), store.ResidentImageStatsForTesting()["builds"]
	type sample struct {
		elapsed time.Duration
		failure string
	}
	var refused atomic.Int64
	results := make(chan sample, writers*saves)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for writer, id := range ids {
		wg.Go(func() {
			doc := ygo.NewDoc()
			text := checkpointTestParagraph(doc)
			var version int64
			<-start
			for n := range saves {
				line := fmt.Sprintf("writer %d edit %d\n", writer, n)
				tx := doc.WriteTxn()
				insertErr := text.Insert(tx, 0, line)
				tx.Commit()
				if insertErr != nil {
					results <- sample{failure: insertErr.Error()}
					return
				}
				content := checkpointTestText(doc)
				rich := map[string]any{"type": "doc", "content": []any{map[string]any{"type": "paragraph", "content": []any{map[string]any{"type": "text", "text": content}}}}}
				state := ygo.EncodeStateAsUpdate(doc)
				update := store.DocumentCollaborationUpdate{ID: idgen.New("upd_"), DocumentID: id, Data: state, CreatedAt: time.Now().UTC()}
				if inserted, err := repo.AppendDocumentCollaborationUpdate(t.Context(), key, update); err != nil || !inserted {
					results <- sample{failure: fmt.Sprintf("append collaboration update: %v", err)}
					return
				}
				input := map[string]any{"content": content, "contentData": rich, "contentState": base64.StdEncoding.EncodeToString(state), "expectedContentVersion": version, "documentUpdateIds": []string{update.ID}}
				if n == saves-1 {
					input["title"] = fmt.Sprintf("Saved by writer %d", writer)
				}
				raw, _ := json.Marshal(input)
				save := func() *httptest.ResponseRecorder {
					r := httptest.NewRequestWithContext(t.Context(), http.MethodPatch, "/api/documents/"+id, bytes.NewReader(raw))
					r.Header.Set("Content-Type", "application/json")
					w := httptest.NewRecorder()
					handler.ServeHTTP(w, r)
					return w
				}
				began := time.Now()
				w := save()
				if w.Code == http.StatusServiceUnavailable && w.Header().Get("Retry-After") != "" {
					// A slow disk can hold the row past the write deadline.
					// The browser sends a refused save again.
					refused.Add(1)
					w = save()
				}
				elapsed := time.Since(began)
				var updated domain.Document
				if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &updated) != nil || updated.ContentVersion != version+1 || updated.Content != content {
					results <- sample{elapsed, fmt.Sprintf("%s save %d: %d %.300s", id, n, w.Code, w.Body.String())}
					return
				}
				version = updated.ContentVersion
				results <- sample{elapsed: elapsed}
			}
		})
	}
	close(start)
	wg.Wait()
	close(results)
	var timings []time.Duration
	for result := range results {
		if result.failure != "" {
			t.Error(result.failure)
		}
		timings = append(timings, result.elapsed)
	}
	slices.Sort(timings)
	after, reasons := scaleResidentStats()
	for reason, count := range reasonsBefore {
		reasons[reason] -= count
	}
	if len(timings) != writers*saves {
		t.Fatalf("got %d saves, point writes=%d, locks=%d, reasons=%v", len(timings), after-made, locks.Load(), reasons)
	}
	if refused.Load() > 2 {
		t.Errorf("%d of %d saves were refused as busy, want at most 2", refused.Load(), writers*saves)
	}
	p50, p95 := timings[(len(timings)-1)/2], timings[(95*len(timings)+99)/100-1]
	t.Logf("%s %d saves: p50=%s p95=%s point writes=%d workspace locks=%d fallback attempts=%v", config.Driver, len(timings), p50, p95, after-made, locks.Load(), reasons)
	if measureServerLatency(t) && p50 >= 500*time.Millisecond {
		t.Errorf("document save p50 = %s, want below 500ms", p50)
	}
	checkDocumentSaveBudgetIdle(t, service, key)
	docs, linked, other := versions()
	if docs-docsBefore != writers*saves || linked-linkedBefore != 1 || other != otherBefore {
		t.Errorf("committed changes: documents=%d linked project=%d unrelated projects=%d, want %d/1/0",
			docs-docsBefore, linked-linkedBefore, other-otherBefore, writers*saves)
	}
	if after-made != writers*saves || locks.Load() != 0 || store.WorkspaceMetadataClonesForTesting() != clones ||
		repo.WorkspaceMetadataDecodes() != decodes || store.ResidentImageStatsForTesting()["builds"] != images || repo.MetadataWorkUsedForTesting() != 0 {
		t.Fatalf("point save budget exceeded: workspace clones=%d decodes=%d image builds=%d retained work=%d",
			store.WorkspaceMetadataClonesForTesting()-clones, repo.WorkspaceMetadataDecodes()-decodes, store.ResidentImageStatsForTesting()["builds"]-images, repo.MetadataWorkUsedForTesting())
	}
	drainPostCommitJobs(t, &server{store: repo})
	for _, id := range ids {
		updates, err := repo.DocumentCollaborationUpdates(t.Context(), key, id)
		if err != nil || len(updates) != 0 {
			t.Errorf("document %s retained %d compacted updates: %v", id, len(updates), err)
		}
		entries, err := repo.ListAuditEntries(t.Context(), data.Workspace.ID, store.AuditQuery{ResourceID: id, ResourceTypes: []string{"document"}})
		if err != nil || len(entries) != saves {
			t.Errorf("document %s has %d audit entries, want %d: %v", id, len(entries), saves, err)
		}
	}
}
