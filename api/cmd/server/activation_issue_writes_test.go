package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"flow/api/internal/coordination"
	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"

	"github.com/alicebob/miniredis/v2"
)

type activationHTTPPeer struct {
	*httptest.Server
	service *server
}

func scaleActivationHTTPPeers(t *testing.T) ([2]activationHTTPPeer, scalePlatformFixture, domain.Issue, string) {
	t.Helper()
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	open := func() *store.SQLiteStore {
		t.Helper()
		repo, err := store.OpenDatabaseContext(t.Context(), config)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = repo.Close() })
		if !repo.BoundedMetadataEnabled() || !repo.RecordJournalReady() {
			t.Fatal("activation fixture requires ready metadata and journal capture")
		}
		return repo
	}
	seed := open()
	f := resourceAccessScaleFixture(t, seed)
	workspace, team := f.data.Workspace.URLKey, f.data.Teams[0].ID
	project := idgen.New("activation-project-")
	if err := seed.MutateWorkspace(store.WithColdWork(t.Context(), "activation fixture"), workspace, "test.activation_seed", "", nil, func(data *domain.Bootstrap) error {
		data.Projects = append(data.Projects, domain.Project{ID: project, Name: "Activation project", TeamIDs: []string{team}})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	issue := authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records", map[string]any{
		"title": "Activation issue", "teamId": team, "projectId": project, "priority": 3,
	}, workspace, http.StatusCreated)
	f.host.Close()
	pinCreatedIssueAges(t, seed, workspace, false, issue.ID)
	redis := miniredis.RunT(t)
	var peers [2]activationHTTPPeer
	for index := range peers {
		repo := open()
		coordinator, err := coordination.Open(t.Context(), coordination.Config{
			Mode: "standalone", Addrs: []string{redis.Addr()}, Prefix: "activation-writes",
			ConnectTimeout: time.Second, LockTTL: 5 * time.Second, LockWait: 5 * time.Second,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = coordinator.Close() })
		repo.SetWorkspaceCoordinator(coordinator)
		ctx, cancel := context.WithCancel(t.Context())
		t.Cleanup(cancel)
		service := &server{store: repo, coordinator: coordinator, coordinationContext: ctx, uploadPath: t.TempDir()}
		peers[index] = activationHTTPPeer{httptest.NewServer(newHandler(service)), service}
		t.Cleanup(peers[index].Close)
		if err := service.stopDeliveryScheduler(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	return peers, f, issue, project
}

func activationRequest[T any](ctx context.Context, client *http.Client, method, url, workspace string, input any) (status int, result T, err error) {
	body, err := json.Marshal(input)
	if err != nil {
		return 0, result, err
	}
	req, err := http.NewRequestWithContext(ctx, method, url, bytes.NewReader(body))
	if err != nil {
		return 0, result, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Workspace-Key", workspace)
	res, err := client.Do(req)
	if err != nil {
		return 0, result, err
	}
	defer res.Body.Close()
	if res.StatusCode >= 200 && res.StatusCode < 300 {
		err = json.NewDecoder(res.Body).Decode(&result)
	}
	return res.StatusCode, result, err
}

func TestScaleActivationIssueWritesSurviveReload(t *testing.T) {
	peers, f, issue, _ := scaleActivationHTTPPeers(t)
	workspace := f.data.Workspace.URLKey
	route := "/api/issue-records/" + issue.ID
	var comments [2]domain.Comment
	var commentStatus [2]int
	var commentErr [2]error
	var updated domain.Issue
	var updateStatus int
	var updateErr error
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	start := make(chan struct{})
	var writers sync.WaitGroup
	for index := range peers {
		writers.Go(func() {
			<-start
			base := peers[index].URL + route
			commentStatus[index], comments[index], commentErr[index] = activationRequest[domain.Comment](ctx,
				f.admin, http.MethodPost, base+"/comments", workspace, map[string]string{"body": "Peer comment"})
			if index == 0 {
				updateStatus, updated, updateErr = activationRequest[domain.Issue](ctx,
					f.admin, http.MethodPatch, base, workspace, map[string]int{"priority": 2})
			}
		})
	}
	close(start)
	writers.Wait()
	for index := range comments {
		if commentStatus[index] != http.StatusCreated || commentErr[index] != nil {
			t.Fatalf("replica %d comment failed: status=%d error=%t", index, commentStatus[index], commentErr[index] != nil)
		}
	}
	if updateStatus != http.StatusOK || updateErr != nil {
		t.Fatalf("issue update failed: status=%d error=%t", updateStatus, updateErr != nil)
	}
	if updated.Priority != 2 || updated.Version <= issue.Version || comments[0].ID == "" || comments[1].ID == "" || comments[0].ID == comments[1].ID {
		t.Fatal("cross-replica writes did not return the committed issue and two distinct comments")
	}

	fresh := authRequest[domain.Issue](t, f.admin, http.MethodPost, peers[0].URL+"/api/issue-records", map[string]any{
		"title": "Fresh activation issue", "teamId": issue.Team.ID, "priority": 3,
	}, workspace, http.StatusCreated)
	freshRoute := "/api/issue-records/" + fresh.ID
	authRequest[domain.Issue](t, f.admin, http.MethodPatch, peers[0].URL+freshRoute, map[string]int{"priority": 2}, workspace, http.StatusOK)
	for index, peer := range peers {
		if index == 1 {
			if err := peer.service.store.ReloadWorkspace(t.Context(), workspace); err != nil {
				t.Fatal(err)
			}
		}
		reloaded := authRequest[domain.Issue](t, f.admin, http.MethodGet, peer.URL+route, nil, workspace, http.StatusOK)
		history := authRequest[store.IssueHistory](t, f.admin, http.MethodGet, peer.URL+route+"/history", nil, workspace, http.StatusOK)
		if reloaded.Priority != updated.Priority || reloaded.Version != updated.Version || len(history.Comments) != len(comments) {
			t.Fatal("peer did not return the final issue and both comments")
		}
		for _, comment := range comments {
			if !slices.ContainsFunc(history.Comments, func(stored domain.Comment) bool { return stored.ID == comment.ID && stored.Body == comment.Body }) {
				t.Fatalf("peer history lost comment %s", comment.ID)
			}
		}
		updates := 0
		for _, event := range history.Activities {
			if event.Type == "issue.updated" {
				updates++
			}
		}
		if updates != 1 {
			t.Fatalf("peer returned %d update activities, want 1", updates)
		}
		history = authRequest[store.IssueHistory](t, f.admin, http.MethodGet, peer.URL+freshRoute+"/history", nil, workspace, http.StatusOK)
		if slices.ContainsFunc(history.Activities, func(event domain.ActivityEvent) bool { return event.Type == "issue.updated" }) {
			t.Fatal("peer returned update activity for a fresh issue")
		}
	}
}

func TestScaleActivationIssueWriteBudget(t *testing.T) {
	peers, f, issue, project := scaleActivationHTTPPeers(t)
	service := peers[0].service
	repo, workspace := service.store, f.data.Workspace.URLKey
	actor := store.ContextWithActor(t.Context(), f.data.Viewer)
	writeCreate := func() *httptest.ResponseRecorder {
		input := domain.IssueCreateInput{Title: "Budget test issue", TeamID: issue.Team.ID, ProjectID: &project}
		body, err := json.Marshal(input)
		if err != nil {
			t.Fatal(err)
		}
		request := httptest.NewRequest(http.MethodPost, "/api/issue-records", bytes.NewReader(body))
		request.Header.Set("X-Workspace-Key", workspace)
		request.Header.Set("Content-Type", "application/json")
		ctx, closeOutput := beginMetadataOutputReads(store.WithIssueRecordMutations(actor))
		defer closeOutput()
		response := httptest.NewRecorder()
		service.createIssue(response, request.WithContext(ctx))
		return response
	}
	writeComment := func() *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodPost, "/api/issue-records/"+issue.ID+"/comments", strings.NewReader(`{"body":"Budget test comment"}`))
		request.Header.Set("X-Workspace-Key", workspace)
		request.SetPathValue("id", issue.ID)
		ctx, closeOutput := beginMetadataOutputReads(store.WithIssueDiscussionMutation(actor, issue.ID, ""))
		defer closeOutput()
		response := httptest.NewRecorder()
		service.createComment(response, request.WithContext(ctx))
		return response
	}
	writePriority := func() *httptest.ResponseRecorder {
		newPriority := 1
		scope := store.IssueMutationScope{Payload: domain.IssueUpdateInput{Priority: &newPriority}}
		result, err := repo.UpdateIssueRecord(actor, workspace, issue.ID, nil, scope, func(_ *domain.Bootstrap, issue *domain.Issue) error {
			issue.Priority = newPriority
			return nil
		})
		response := httptest.NewRecorder()
		respondMutation(response, err, http.StatusOK, result)
		return response
	}
	events := func() int64 {
		t.Helper()
		head, err := repo.WorkspaceChangeHead(t.Context(), workspace)
		if err != nil {
			t.Fatal(err)
		}
		return head
	}
	hold := func() func() {
		t.Helper()
		room := repo.MetadataWorkLimitForTesting() - repo.MetadataWorkUsedForTesting()
		release, err := repo.HoldMetadataWorkForTesting(room - 32<<10)
		if err != nil {
			t.Fatal("could not hold the issue writer's metadata budget")
		}
		t.Cleanup(release)
		return release
	}
	for _, write := range []struct {
		name string
		run  func() *httptest.ResponseRecorder
		want int
	}{
		{"create", writeCreate, http.StatusCreated},
		{"comment", writeComment, http.StatusCreated},
		{"priority", writePriority, http.StatusOK},
	} {
		t.Run(write.name, func(t *testing.T) {
			before := events()
			restore := store.SetMetadataWorkRetryWaitForTesting(50 * time.Millisecond)
			release := hold()
			started := time.Now()
			response := write.run()
			elapsed := time.Since(started)
			release()
			restore()
			switch {
			case response.Code == http.StatusServiceUnavailable && response.Header().Get("Retry-After") != "" && events() == before:
				if elapsed < 40*time.Millisecond || elapsed > 2*time.Second {
					t.Fatalf("admission refused outside the retry window after %s", elapsed)
				}
			case response.Code == write.want && events() == before+1:
				// A point write (MySQL and PostgreSQL issue edits) needs no
				// metadata work, so the held budget does not refuse it.
				before++
			default:
				t.Fatalf("held budget returned %d, want 503 with Retry-After and no write, or a complete point write", response.Code)
			}
			release = hold()
			timer := time.AfterFunc(150*time.Millisecond, release)
			defer timer.Stop()
			defer release()
			if response := write.run(); response.Code != write.want || events() != before+1 {
				t.Fatalf("write returned %d, want %d and one event", response.Code, write.want)
			}
		})
	}
}
