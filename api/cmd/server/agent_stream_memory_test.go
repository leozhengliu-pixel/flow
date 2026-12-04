package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	appconfig "flow/api/internal/config"
	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func TestScaleAgentFollowupMemory(t *testing.T) {
	repo, owner, token := agentStreamMemoryFixture(t)
	var providerWork atomic.Int64
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		providerWork.Store(int64(repo.MetadataWorkUsedForTesting()))
		w.Header().Set("Content-Type", "text/event-stream")
		writeAgentTestDelta(w, "Hi.")
		finishAgentTestTurn(w)
	}))
	t.Cleanup(provider.Close)
	handler := agentStreamTestHandler(t, repo, provider, false)
	const mib = 1 << 20
	var smallPeak, smallHeap uint64
	for _, size := range []struct{ users, projects, issues int }{{1, 1, 1}, {300, 2000, 40000}} {
		t.Run(fmt.Sprintf("%d-projects", size.projects), func(t *testing.T) {
			data := seedAgentFollowup(t, repo, owner)
			key := data.Workspace.URLKey
			sessionID := data.AgentSessions[0].ID
			at := data.AgentSessions[0].CreatedAt
			repo.SeedAgentBudgetMembersForTesting(t, key, data.Workspace.ID, size.users-1)
			team := data.Teams[0]
			projects := make([]domain.Project, size.projects)
			history := []domain.ProjectProgressHistoryPoint{{Date: at, Value: 20}}
			for i := range projects {
				projects[i] = domain.Project{ID: fmt.Sprintf("project-%d", i), Name: fmt.Sprintf("Project %d", i), TeamIDs: []string{team.ID},
					Description: strings.Repeat("Unrelated project details. ", 300), ProgressHistory: history, ScopeHistory: history, CreatedAt: at, UpdatedAt: at}
			}
			if err := repo.SeedDocumentBudgetProjectsForTesting(t.Context(), key, projects); err != nil {
				t.Fatal(err)
			}
			for start := 0; start < size.issues; start += 1000 {
				batch := make([]domain.Issue, min(1000, size.issues-start))
				for i := range batch {
					n := start + i + 1
					batch[i] = domain.Issue{ID: fmt.Sprintf("issue-%d", n), Identifier: fmt.Sprintf("%s-%d", team.Key, n), Number: n,
						Title: "Issue for the agent follow-up budget", Team: team, Project: &domain.ProjectSummary{ID: projects[0].ID, Name: projects[0].Name}, CreatedAt: at, UpdatedAt: at}
				}
				if err := repo.ImportIssues(t.Context(), key, batch); err != nil {
					t.Fatal(err)
				}
			}
			measure := func(t *testing.T) (uint64, uint64) {
				t.Helper()
				var appendPeak, appendEnd, replyPeak, replyInputsEnd int
				var appendObserved, replyObserved bool
				ctx := context.WithValue(t.Context(), agentWorkPhaseKey{}, func(phase string) {
					switch phase {
					case "append_released":
						appendEnd, appendPeak = repo.MetadataWorkUsedForTesting(), repo.MetadataWorkPeakForTesting()
						appendObserved = true
					case "reply_inputs_released":
						replyInputsEnd, replyPeak = repo.MetadataWorkUsedForTesting(), repo.MetadataWorkPeakForTesting()
						replyObserved = true
					}
				})
				r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/agent/sessions/"+sessionID+"/messages/stream",
					strings.NewReader(`{"message":"How is this going?","issueIds":["issue-1"],"projectIds":["project-0"]}`))
				setAgentStreamTestHeaders(r, key, token)
				w := httptest.NewRecorder()
				runtime.GC()
				var before, after runtime.MemStats
				runtime.ReadMemStats(&before)
				var peakHeap atomic.Uint64
				peakHeap.Store(before.HeapAlloc)
				stop, done := make(chan struct{}), make(chan struct{})
				go func() {
					defer close(done)
					ticker := time.NewTicker(time.Millisecond)
					defer ticker.Stop()
					var mem runtime.MemStats
					for {
						select {
						case <-stop:
							return
						case <-ticker.C:
							runtime.ReadMemStats(&mem)
							peakHeap.Store(max(peakHeap.Load(), mem.HeapAlloc))
						}
					}
				}()
				decodes, used := agentWorkspaceImageBuilds(repo), repo.MetadataWorkUsedForTesting()
				repo.MetadataWorkPeakForTesting()
				providerWork.Store(0)
				handler.ServeHTTP(w, r)
				runtime.ReadMemStats(&after)
				close(stop)
				<-done
				completionPeak := repo.MetadataWorkPeakForTesting()
				peak := uint64(max(appendPeak, replyPeak, completionPeak) - used)
				heap := max(peakHeap.Load(), after.HeapAlloc) - before.HeapAlloc
				endHeap := after.HeapAlloc - min(after.HeapAlloc, before.HeapAlloc)
				t.Logf("%d users, %d projects, %d issues: charged peak %.2f MiB, heap delta %.2f MiB, sampled heap peak delta %.2f MiB, allocated %.2f MiB, workspace decodes %d", size.users, size.projects, size.issues,
					float64(peak)/mib, float64(endHeap)/mib, float64(heap)/mib, float64(after.TotalAlloc-before.TotalAlloc)/mib, agentWorkspaceImageBuilds(repo)-decodes)
				if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `event: session.completed`) {
					t.Fatalf("follow-up status %d: %.600s", w.Code, w.Body.String())
				}
				atProvider := int(providerWork.Load())
				t.Logf("work baseline %.2f MiB, append peak/end %.2f/%.2f MiB, reply peak/at provider/after input release %.2f/%.2f/%.2f MiB, completion peak/end %.2f/%.2f MiB above baseline",
					float64(used)/mib, float64(appendPeak-used)/mib, float64(appendEnd-used)/mib, float64(replyPeak-used)/mib,
					float64(atProvider-used)/mib, float64(replyInputsEnd-used)/mib, float64(completionPeak-used)/mib, float64(repo.MetadataWorkUsedForTesting()-used)/mib)
				if !appendObserved || !replyObserved || appendPeak <= used || atProvider <= used || appendEnd != used || replyInputsEnd != used {
					t.Error("append and reply inputs did not charge and release their work at the expected boundaries")
				}
				if agentWorkspaceImageBuilds(repo) != decodes || repo.MetadataWorkUsedForTesting() != used {
					t.Error("follow-up decoded a workspace image or leaked work")
				}
				return peak, heap
			}
			checkBudget := func(t *testing.T, peak, heap uint64) {
				t.Helper()
				if peak >= 32*mib || heap >= 32*mib || peak > smallPeak+4*mib || heap > smallHeap+8*mib {
					t.Error("follow-up grew beyond its workspace-independent memory budget")
				}
			}
			repo.ForgetResidentImageForTesting(key)
			peak, heap := measure(t)
			if size.projects == 1 {
				smallPeak, smallHeap = peak, heap
			}
			checkBudget(t, peak, heap)
			if size.projects > 1 {
				t.Run("concurrent-bootstrap", func(t *testing.T) {
					withAgentBootstrapHeld(t, handler, key, token, func() {
						if repo.MetadataWorkUsedForTesting() == 0 {
							t.Fatal("paged bootstrap is not holding metadata work")
						}
						peak, heap := measure(t)
						checkBudget(t, peak, heap)
					})
				})
			}
		})
	}
}

func agentWorkspaceImageBuilds(repo *store.SQLiteStore) int64 {
	return repo.WorkspaceMetadataDecodes() + store.ColdDecodeCacheStatsForTesting()["imageBuilds"]
}

func withAgentBootstrapHeld(t *testing.T, handler http.Handler, workspace, token string, followup func()) {
	t.Helper()
	entered, resume := make(chan struct{}), make(chan struct{})
	var once sync.Once
	ctx := store.WithSQLStatementObserver(t.Context(), func(query string) {
		// The paged projection already holds its work while reading favorites.
		if strings.Contains(query, "FROM team_default_favorite_overrides WHERE workspace_key=") {
			once.Do(func() {
				close(entered)
				<-resume
			})
		}
	})
	r := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/issue-records/bootstrap", nil)
	setAgentStreamTestHeaders(r, workspace, token)
	w := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		handler.ServeHTTP(w, r)
	}()
	defer func() {
		close(resume)
		<-done
		if w.Code != http.StatusOK {
			t.Errorf("paged bootstrap status %d: %.300s", w.Code, w.Body.String())
		}
	}()
	select {
	case <-entered:
		followup()
	case <-done:
		t.Fatal("paged bootstrap completed without reaching the projection read")
	case <-time.After(20 * time.Second):
		t.Fatal("paged bootstrap did not reach the projection read")
	}
}

func agentStreamMemoryFixture(t *testing.T) (*store.SQLiteStore, domain.User, string) {
	t.Helper()
	t.Setenv("FLOW_BOUNDED_METADATA", "on")
	for _, flag := range []string{"FLOW_RECORD_JOURNAL", "FLOW_RECORD_HYDRATION", "FLOW_METADATA_CATALOG"} {
		t.Setenv(flag, "on")
	}
	config := httpAllocationDatabaseFixtureScaleDatabaseConfig(t)
	repo, err := store.OpenDatabase(config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	owner := (&scaleDatabase{repo: repo}).register(t, "Agent memory owner")
	t.Cleanup(func() { _ = repo.EraseAccount(context.Background(), owner.ID) })
	_, token, err := repo.Login(t.Context(), owner.Email, scalePassword)
	if err != nil {
		t.Fatal(err)
	}
	return repo, owner, token
}

func agentStreamTestHandler(t *testing.T, repo *store.SQLiteStore, provider *httptest.Server, tools bool) http.Handler {
	t.Helper()
	service := &server{store: repo, uploadPath: t.TempDir(), agent: appconfig.AgentConfig{
		Enabled: true, Protocol: "openai-responses", BaseURL: provider.URL, Model: "flow-test", MaxOutputTokens: 256, ToolsEnabled: tools, WriteTools: tools,
	}, agentClient: provider.Client()}
	handler := newHandler(service)
	if err := service.stopDeliveryScheduler(t.Context()); err != nil {
		t.Fatal(err)
	}
	return handler
}

func seedAgentFollowup(t *testing.T, repo *store.SQLiteStore, owner domain.User) domain.Bootstrap {
	t.Helper()
	key := idgen.New("agent-memory-")
	at := time.Now().UTC()
	data, err := repo.CreateWorkspaceWith(store.ContextWithActor(t.Context(), owner), "Agent memory", key, "us", func(data *domain.Bootstrap) error {
		data.AgentSessions = []domain.AgentSession{{ID: "agent_session_budget", SlugID: "agent-memory-chat", UserID: owner.ID, Title: "Budget", Location: "page",
			Messages:  []domain.AgentMessage{{ID: "first", Role: "user", Content: "Hello", CreatedAt: at}, {ID: "reply", Role: "assistant", Content: "Hello there", CreatedAt: at}},
			CreatedAt: at, UpdatedAt: at}}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := repo.DeleteWorkspace(context.Background(), key); err != nil {
			t.Error(err)
		}
	})
	return data
}

func setAgentStreamTestHeaders(r *http.Request, workspace, token string) {
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-Workspace-Key", workspace)
	r.AddCookie(&http.Cookie{Name: sessionCookieName, Value: token})
}

func writeAgentTestDelta(w http.ResponseWriter, delta string) {
	raw, _ := json.Marshal(map[string]string{"type": "response.output_text.delta", "delta": delta})
	_, _ = fmt.Fprintf(w, "event: response.output_text.delta\ndata: %s\n\n", raw)
}

func finishAgentTestTurn(w http.ResponseWriter) {
	_, _ = io.WriteString(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\"}}\n\n")
}

func TestAgentStreamToolReleasesProjection(t *testing.T) {
	repo, owner, token := agentStreamMemoryFixture(t)
	data := seedAgentFollowup(t, repo, owner)
	key := data.Workspace.URLKey
	history := []domain.ProjectProgressHistoryPoint{{Date: data.AgentSessions[0].CreatedAt, Value: 20}}
	project := domain.Project{ID: "project_tool", Name: "Launch review", Description: "Original plan", TeamIDs: []string{data.Teams[0].ID}, ProgressHistory: history, ScopeHistory: history}
	if err := repo.SeedDocumentBudgetProjectsForTesting(t.Context(), key, []domain.Project{project}); err != nil {
		t.Fatal(err)
	}
	var beforeTool, afterTool atomic.Int64
	var calls atomic.Int32
	provider := scriptedAgentProvider(t, func() []scriptedAgentCall {
		if calls.Add(1) == 1 {
			beforeTool.Store(agentWorkspaceImageBuilds(repo))
		} else {
			afterTool.Store(agentWorkspaceImageBuilds(repo))
			return nil
		}
		return []scriptedAgentCall{{"save_project", map[string]any{"id": project.ID, "description": "Updated plan"}}}
	})
	t.Cleanup(provider.Close)
	handler := agentStreamTestHandler(t, repo, provider, true)
	used := repo.MetadataWorkUsedForTesting()
	decodes := agentWorkspaceImageBuilds(repo)
	path := "/api/agent/sessions/" + data.AgentSessions[0].ID
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, path+"/messages/stream", strings.NewReader(`{"message":"Update the Launch review project","projectIds":["project_tool"]}`))
	setAgentStreamTestHeaders(r, key, token)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "event: session.completed") {
		t.Fatalf("stream status %d: %.600s", w.Code, w.Body.String())
	}
	if first, last := beforeTool.Load(), afterTool.Load(); first != decodes || last <= first || agentWorkspaceImageBuilds(repo) != last {
		t.Fatalf("workspace decodes before request=%d, before tool=%d, after tool=%d, after request=%d", decodes, first, last, agentWorkspaceImageBuilds(repo))
	}
	if repo.MetadataWorkUsedForTesting() != used {
		t.Fatal("agent tool or reply retained its work")
	}
	r = httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)
	setAgentStreamTestHeaders(r, key, token)
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	var session domain.AgentSession
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &session) != nil || len(session.Messages) == 0 {
		t.Fatalf("reload status %d: %.600s", w.Code, w.Body.String())
	}
	change := findAgentChangePart(t, session.Messages[len(session.Messages)-1], "updated", "project").ToolCall.Change
	if !change.Undoable || string(change.Before) != `{"description":"Original plan"}` || string(change.After) != `{"description":"Updated plan"}` {
		t.Fatalf("unexpected recorded change: %+v", change)
	}
}

func TestAgentPromptRecordAccess(t *testing.T) {
	repo, owner, _ := agentStreamMemoryFixture(t)
	key := idgen.New("agent-prompt-")
	data, err := repo.CreateWorkspaceWith(store.ContextWithActor(t.Context(), owner), "Agent prompt access", key, "us", func(data *domain.Bootstrap) error {
		public := data.Teams[0].ID
		data.Teams = append(data.Teams, domain.Team{ID: "team_private_prompt", Key: "PRV", Name: "Private team", Private: true},
			domain.Team{ID: "team_other_prompt", Key: "OTH", Name: "Other team"})
		data.Documents = []domain.Document{
			{ID: "doc_public", SlugID: "visible-brief", Title: "Visible brief", TeamIDs: []string{public}, Content: "Visible document contents"},
			{ID: "doc_private", SlugID: "private-brief", Title: "Private brief", TeamIDs: []string{"team_private_prompt"}, Content: "Private document contents"},
			{ID: "doc_other", SlugID: "other-brief", Title: "Other brief", TeamIDs: []string{"team_other_prompt"}, Content: "Other document contents"},
		}
		data.Projects = []domain.Project{{ID: "project_other", Name: "Other project", TeamIDs: []string{"team_other_prompt"}}}
		data.Initiatives = []domain.Initiative{{ID: "initiative_other", Name: "Other initiative", ProjectIDs: []string{"project_other"}}}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := repo.DeleteWorkspace(context.Background(), key); err != nil {
			t.Error(err)
		}
	})
	service := &server{store: repo}
	for _, restricted := range []bool{false, true} {
		ctx := context.WithValue(t.Context(), authUserContextKey{}, owner)
		if restricted {
			ctx = context.WithValue(ctx, apiKeyContextKey{}, domain.APIKey{TeamRestriction: "selected", TeamIDs: []string{data.Teams[0].ID}})
		}
		r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/agent/sessions/stream", nil)
		r.Header.Set("X-Workspace-Key", key)
		policy, query, err := service.agentConversationPolicy(r)
		if err != nil {
			t.Fatal(err)
		}
		prompt, read, err := service.buildAgentChatPrompt(r, policy, query, domain.AgentSession{
			UserID: owner.ID, DocumentIDs: []string{"doc_public"}, InitiativeIDs: []string{"initiative_other"},
			Messages: []domain.AgentMessage{{Role: "user", Content: "Compare /document/private-brief and /document/other-brief"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		read.Close()
		if !strings.Contains(prompt.system, "Visible document contents") || strings.Contains(prompt.system, "Private document contents") {
			t.Errorf("restricted=%v returned incorrect document visibility", restricted)
		}
		for _, text := range []string{"Other document contents", "Other initiative", "Other project"} {
			if strings.Contains(prompt.system, text) == restricted {
				t.Errorf("restricted=%v returned incorrect visibility for %q", restricted, text)
			}
		}
	}
}

func TestAgentFollowupPersistsAfterDisconnect(t *testing.T) {
	repo, owner, token := agentStreamMemoryFixture(t)
	data := seedAgentFollowup(t, repo, owner)
	key, sessionID := data.Workspace.URLKey, data.AgentSessions[0].ID
	release := make(chan struct{})
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		writeAgentTestDelta(w, "Follow-up ")
		w.(http.Flusher).Flush()
		select {
		case <-release:
			writeAgentTestDelta(w, "finished")
			finishAgentTestTurn(w)
		case <-r.Context().Done():
		case <-time.After(10 * time.Second):
		}
	}))
	t.Cleanup(provider.Close)
	disconnected := make(chan struct{})
	handler := agentStreamTestHandler(t, repo, provider, false)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			context.AfterFunc(r.Context(), func() { close(disconnected) })
		}
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(api.Close)
	client := api.Client()
	client.Timeout = 12 * time.Second
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	path := api.URL + "/api/agent/sessions/" + sessionID
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, path+"/messages/stream", strings.NewReader(`{"message":"Please continue"}`))
	if err != nil {
		t.Fatal(err)
	}
	setAgentStreamTestHeaders(r, key, token)
	response, err := client.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	scanner := bufio.NewScanner(response.Body)
	seenDelta := false
	for scanner.Scan() {
		if strings.HasPrefix(scanner.Text(), "data: ") && strings.Contains(scanner.Text(), `"delta":"Follow-up "`) {
			seenDelta = true
			break
		}
	}
	if !seenDelta || response.StatusCode != http.StatusOK {
		t.Fatalf("follow-up did not stream before disconnect: status %d, stream error %v", response.StatusCode, scanner.Err())
	}
	cancel()
	response.Body.Close()
	select {
	case <-disconnected:
	case <-time.After(5 * time.Second):
		t.Fatal("server did not observe the client disconnect")
	}
	close(release)
	for deadline := time.Now().Add(8 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		r, err := http.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)
		if err != nil {
			t.Fatal(err)
		}
		setAgentStreamTestHeaders(r, key, token)
		response, err := client.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		var stored domain.AgentSession
		err = json.NewDecoder(response.Body).Decode(&stored)
		response.Body.Close()
		if err != nil || response.StatusCode != http.StatusOK {
			t.Fatalf("reload returned %d: %v", response.StatusCode, err)
		}
		if len(stored.Messages) == 4 && stored.Messages[3].Status != agentMessageStreaming {
			reply := stored.Messages[3]
			if stored.Messages[2].Content != "Please continue" || reply.Content != "Follow-up finished" || reply.Outcome == nil || reply.Outcome.Status != agentOutcomeCompleted {
				t.Fatalf("reloaded follow-up did not complete: %+v", reply)
			}
			return
		}
	}
	t.Fatal("completed follow-up did not persist after disconnect")
}
