package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"

	appconfig "flow/api/internal/config"
	"flow/api/internal/coordination"
	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestScaleQueuedTriageRefresh(t *testing.T) {
	documentReadAuthorityEnv(t)

	for _, repo := range scaleServerTestStores(t) {
		f := seedExtendedPointFixture(t, repo)
		workspace := f.data.Workspace.URLKey
		team := f.policyDifferentialFixture.public
		authRequest[domain.TeamSettings](t, f.admin, http.MethodPatch, f.host.URL+"/api/teams/"+team+"/settings", map[string]bool{"triageEnabled": true}, workspace, http.StatusOK)
		if err := repo.ReloadWorkspace(t.Context(), workspace); err != nil {
			t.Fatal(err)
		}
		if err := f.probe.RefreshInstalledMetadataViewForTesting(t.Context(), repo, workspace); err != nil {
			t.Fatal(err)
		}
		owner, admin := f.principals[0].user, f.principals[1].user
		point, err := f.probe.BeginPointAuthorization(t.Context(), workspace, admin.ID, nil, "issueSuggestions", "projects")
		if err != nil {
			t.Fatal(err)
		}
		issue, metadata, err := point.TriageIssue(t.Context(), f.issue, true)
		point.Close()
		if err != nil || issue.Team.ID != team || !triageIntelligenceEnabled(metadata.WorkspaceSettings) || !isTriageIssue(&metadata, &issue) {
			settings, found := repo.TeamSettingsFor(workspace, team)
			t.Fatalf("triage fixture: team=%q (want %q), stored=%t/%t, projected=%t, state=%q, already triaged=%t, error=%v", issue.Team.ID, team, found, settings.TriageEnabled, metadata.TeamSettings[issue.Team.ID].TriageEnabled, issue.State.Type, issue.TriagedAt != nil, err)
		}
		modelStarted, modelRelease := make(chan struct{}, 1), make(chan struct{}, 1)
		provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			modelStarted <- struct{}{}
			select {
			case <-modelRelease:
				writeJSON(w, http.StatusOK, map[string]any{"choices": []any{map[string]any{"message": map[string]string{"role": "assistant", "content": `{"thinking":"Checked the issue."}`}, "finish_reason": "stop"}}})
			case <-r.Context().Done():
			}
		}))
		t.Cleanup(provider.Close)
		service := &server{store: f.probe, agent: appconfig.AgentConfig{Enabled: true, BaseURL: provider.URL, Model: "fixture", Timeout: 3 * time.Second}, agentClient: provider.Client()}
		handler := newTestHandler(t, service)
		path := "/api/issue-records/" + f.issue + "/suggestions"
		type status struct {
			Pending, Failed        bool
			SuggestionsGeneratedAt *time.Time
		}
		serve := func(method, path, userID string) *httptest.ResponseRecorder {
			r := httptest.NewRequest(method, path, nil)
			r.Header.Set("X-Workspace-Key", workspace)
			r.Header.Set("X-Flow-Issue-Collection", "paged")
			r.AddCookie(&http.Cookie{Name: sessionCookieName, Value: f.sessions[userID]})
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)
			return w
		}
		decode := func(w *httptest.ResponseRecorder, method, path string, want int) status {
			t.Helper()
			var got status
			if w.Code != want || json.Unmarshal(w.Body.Bytes(), &got) != nil {
				t.Fatalf("%s %s: %d (want %d): %s", method, path, w.Code, want, w.Body)
			}
			return got
		}
		request := func(method, path, userID string, want int) status {
			t.Helper()
			return decode(serve(method, path, userID), method, path, want)
		}
		awaitModel := func() {
			t.Helper()
			select {
			case <-modelStarted:
			case <-time.After(4 * time.Second):
				t.Fatal("worker did not call model")
			}
		}
		awaitResult := func() status {
			t.Helper()
			for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(15 * time.Millisecond) {
				w := serve(http.MethodGet, path, owner.ID)
				if w.Code == http.StatusServiceUnavailable && w.Header().Get("Retry-After") != "" {
					continue
				}
				if got := decode(w, http.MethodGet, path, http.StatusOK); !got.Pending {
					return got
				}
			}
			t.Fatal("refresh stayed pending")
			return status{}
		}
		if !request(http.MethodPost, path+"/refresh", admin.ID, http.StatusAccepted).Pending {
			t.Fatal("refresh was not queued")
		}
		awaitModel()
		pending := request(http.MethodGet, path, owner.ID, http.StatusOK)
		if !pending.Pending || pending.SuggestionsGeneratedAt == nil {
			t.Fatalf("pending response=%+v", pending)
		}
		if !request(http.MethodPost, path+"/refresh", owner.ID, http.StatusAccepted).Pending {
			t.Fatal("duplicate refresh did not join the job")
		}
		if err := repo.Logout(t.Context(), f.sessions[admin.ID]); err != nil {
			t.Fatal(err)
		}
		modelRelease <- struct{}{}
		failed := awaitResult()
		if !failed.Failed || failed.SuggestionsGeneratedAt == nil || !failed.SuggestionsGeneratedAt.Equal(*pending.SuggestionsGeneratedAt) {
			t.Fatalf("revoked run changed suggestions: %+v", failed)
		}
		if !request(http.MethodPost, path+"/refresh", owner.ID, http.StatusAccepted).Pending {
			t.Fatal("retry was not queued")
		}
		awaitModel()
		modelRelease <- struct{}{}
		done := awaitResult()
		if done.Failed || done.SuggestionsGeneratedAt == nil || !done.SuggestionsGeneratedAt.After(*pending.SuggestionsGeneratedAt) {
			t.Fatalf("retry did not publish new suggestions: %+v", done)
		}
	}
}

func TestPointTriageSuggestionsConcurrentCompletion(t *testing.T) {
	documentReadAuthorityEnv(t)

	for name, repo := range scaleServerTestStores(t) {
		t.Run(name, func(t *testing.T) {
			f := seedExtendedPointFixture(t, repo)
			workspace := f.data.Workspace.URLKey
			team := f.policyDifferentialFixture.public
			authRequest[domain.TeamSettings](t, f.admin, http.MethodPatch, f.host.URL+"/api/teams/"+team+"/settings", map[string]bool{"triageEnabled": true}, workspace, http.StatusOK)
			if err := repo.ReloadWorkspace(t.Context(), workspace); err != nil {
				t.Fatal(err)
			}
			if err := f.probe.RefreshInstalledMetadataViewForTesting(t.Context(), repo, workspace); err != nil {
				t.Fatal(err)
			}
			owner, admin, member := f.principals[0].user, f.principals[1].user, f.principals[2].user

			var replyMu sync.Mutex
			replyThinking := "Checked retry after failure."
			setThinking := func(text string) {
				replyMu.Lock()
				replyThinking = text
				replyMu.Unlock()
			}
			modelStarted, modelRelease := make(chan struct{}, 2), make(chan struct{}, 2)
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				modelStarted <- struct{}{}
				select {
				case <-modelRelease:
					replyMu.Lock()
					thinking := replyThinking
					replyMu.Unlock()
					content, _ := json.Marshal(map[string]string{"thinking": thinking})
					writeJSON(w, http.StatusOK, map[string]any{
						"choices": []any{map[string]any{
							"message":       map[string]string{"role": "assistant", "content": string(content)},
							"finish_reason": "stop",
						}},
					})
				case <-r.Context().Done():
				}
			}))
			t.Cleanup(provider.Close)

			service := &server{
				store:       f.probe,
				agent:       appconfig.AgentConfig{Enabled: true, BaseURL: provider.URL, Model: "fixture", Timeout: 3 * time.Second},
				agentClient: provider.Client(),
			}
			handler := newTestHandler(t, service)
			// Keep async webhook dispatch to the fixture's example.test endpoint
			// from holding unrelated metadata work while asserting work release.
			f.probe.SetWebhookSink(nil)
			f.probe.SetRealtimeSink(nil)
			path := "/api/issue-records/" + f.issue + "/suggestions"

			type suggestionStatus struct {
				Pending                bool       `json:"pending"`
				Failed                 bool       `json:"failed"`
				SuggestionsGeneratedAt *time.Time `json:"suggestionsGeneratedAt"`
				Source                 string     `json:"source"`
				Thinking               string     `json:"thinking"`
			}
			newReq := func(method, reqPath, sessionToken string) *http.Request {
				r := httptest.NewRequest(method, reqPath, nil)
				r.Header.Set("X-Workspace-Key", workspace)
				r.Header.Set("X-Flow-Issue-Collection", "paged")
				r.AddCookie(&http.Cookie{Name: sessionCookieName, Value: sessionToken})
				return r
			}
			decodeStatus := func(w *httptest.ResponseRecorder, want int) suggestionStatus {
				t.Helper()
				var got suggestionStatus
				if w.Code != want || json.Unmarshal(w.Body.Bytes(), &got) != nil {
					t.Fatalf("status=%d (want %d): %s", w.Code, want, w.Body)
				}
				return got
			}
			awaitModel := func() {
				t.Helper()
				select {
				case <-modelStarted:
				case <-time.After(4 * time.Second):
					t.Fatal("worker did not call model")
				}
			}
			awaitIdle := func(svc *server) {
				t.Helper()
				for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
					if !svc.triageRunActive(workspace, f.issue) {
						return
					}
				}
				t.Fatal("triage worker did not finish")
			}
			serveBetweenAuthAndHandler := func(svc *server, path, sessionToken string, between func(read *triagePointRead)) *httptest.ResponseRecorder {
				t.Helper()
				w := httptest.NewRecorder()
				r := newReq(http.MethodGet, path, sessionToken)
				entered := false
				svc.authenticate(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					entered = true
					read, ok := r.Context().Value(triagePointReadKey{}).(*triagePointRead)
					if !ok || read == nil {
						t.Fatal("triagePointRead missing from request context")
					}
					if between != nil {
						between(read)
					}
					svc.listIssueSuggestions(w, r)
				})).ServeHTTP(w, r)
				if !entered {
					t.Fatalf("request failed before handler: %d %s", w.Code, w.Body)
				}
				return w
			}

			// 0. Post-commit model run (post_commit.go: runCommittedTriageModel) completing
			//    between middleware and handler must trigger a fresh re-read.
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, newReq(http.MethodGet, path, f.sessions[owner.ID]))
			initial := decodeStatus(w, http.StatusOK)
			if initial.Pending || initial.Failed || initial.SuggestionsGeneratedAt == nil {
				t.Fatalf("expected seeded baseline, got %+v", initial)
			}
			initialStamp := *initial.SuggestionsGeneratedAt

			setThinking("Post-commit model run.")
			postCommitErr := make(chan error, 1)
			go func() {
				ctx, release := beginIndependentMetadataOutputReads(t.Context())
				defer release()
				postCommitErr <- service.runCommittedTriageModel(ctx, mcpActor{WorkspaceKey: workspace, User: owner}, store.PostCommitJob{
					Kind:      store.PostCommitTriage,
					Workspace: workspace,
					Subject:   f.issue,
					UserID:    owner.ID,
					UseModel:  true,
				})
			}()
			awaitModel()
			w = serveBetweenAuthAndHandler(service, path, f.sessions[owner.ID], func(read *triagePointRead) {
				if read.issue.SuggestionsGeneratedAt == nil || !read.issue.SuggestionsGeneratedAt.Equal(initialStamp) {
					t.Fatalf("middleware read unexpected initial timestamp: %v (want %v)", read.issue.SuggestionsGeneratedAt, initialStamp)
				}
				modelRelease <- struct{}{}
				if err := <-postCommitErr; err != nil {
					t.Fatalf("runCommittedTriageModel failed: %v", err)
				}
				awaitIdle(service)
			})
			postCommitGot := decodeStatus(w, http.StatusOK)
			if postCommitGot.Pending || postCommitGot.Failed || postCommitGot.SuggestionsGeneratedAt == nil || !postCommitGot.SuggestionsGeneratedAt.After(initialStamp) || postCommitGot.Thinking != "Post-commit model run." {
				t.Fatalf("concurrent post-commit completion returned stale status: %+v (before=%v)", postCommitGot, initialStamp)
			}
			if used := f.probe.MetadataWorkUsedForTesting(); used != 0 {
				t.Fatalf("post-commit re-read leaked %d work bytes", used)
			}

			// 1. Reproduce the exact CI TOCTOU window: a failing run records a failure,
			//    then a retry is queued, GET reads the pre-commit snapshot in middleware,
			//    the retry commits and clears triageRuns/triageRefreshFailures before
			//    listPointTriageSuggestions executes.
			w = httptest.NewRecorder()
			handler.ServeHTTP(w, newReq(http.MethodPost, path+"/refresh", f.sessions[admin.ID]))
			if !decodeStatus(w, http.StatusAccepted).Pending {
				t.Fatal("initial refresh was not queued")
			}
			awaitModel()
			if err := repo.Logout(t.Context(), f.sessions[admin.ID]); err != nil {
				t.Fatal(err)
			}
			modelRelease <- struct{}{}
			awaitIdle(service)

			// Verify pre-retry baseline has failed=true and initial timestamp.
			w = httptest.NewRecorder()
			handler.ServeHTTP(w, newReq(http.MethodGet, path, f.sessions[owner.ID]))
			failedBaseline := decodeStatus(w, http.StatusOK)
			if failedBaseline.Pending || !failedBaseline.Failed || failedBaseline.SuggestionsGeneratedAt == nil {
				t.Fatalf("expected failed baseline, got %+v", failedBaseline)
			}
			beforeStamp := *failedBaseline.SuggestionsGeneratedAt

			// Enqueue retry and force completion right between auth middleware and handler.
			setThinking("Checked retry after failure.")
			w = httptest.NewRecorder()
			handler.ServeHTTP(w, newReq(http.MethodPost, path+"/refresh", f.sessions[owner.ID]))
			if !decodeStatus(w, http.StatusAccepted).Pending {
				t.Fatal("retry was not queued")
			}
			awaitModel()
			w = serveBetweenAuthAndHandler(service, path, f.sessions[owner.ID], func(read *triagePointRead) {
				if read.issue.SuggestionsGeneratedAt == nil || !read.issue.SuggestionsGeneratedAt.Equal(beforeStamp) {
					t.Fatalf("middleware read unexpected timestamp: %v (want %v)", read.issue.SuggestionsGeneratedAt, beforeStamp)
				}
				modelRelease <- struct{}{}
				awaitIdle(service)
			})
			got := decodeStatus(w, http.StatusOK)
			if got.Pending || got.Failed || got.SuggestionsGeneratedAt == nil || !got.SuggestionsGeneratedAt.After(beforeStamp) || got.Source != triageSourceAI || got.Thinking != "Checked retry after failure." {
				t.Fatalf("concurrent retry completion returned stale/inconsistent status: %+v (before=%v)", got, beforeStamp)
			}
			if used := f.probe.MetadataWorkUsedForTesting(); used != 0 {
				t.Fatalf("retry re-read leaked %d work bytes", used)
			}
			afterRetryStamp := *got.SuggestionsGeneratedAt

			// 2. Concurrent failure between middleware and handler must not return
			//    Pending:false, Failed:false (inverted load/store ordering).
			_, freshAdminToken, err := repo.Login(t.Context(), admin.Email, "p03-fixture-password")
			if err != nil {
				t.Fatal(err)
			}
			w = httptest.NewRecorder()
			handler.ServeHTTP(w, newReq(http.MethodPost, path+"/refresh", freshAdminToken))
			if !decodeStatus(w, http.StatusAccepted).Pending {
				t.Fatal("second refresh was not queued")
			}
			awaitModel()
			if err := repo.Logout(t.Context(), freshAdminToken); err != nil {
				t.Fatal(err)
			}
			w = serveBetweenAuthAndHandler(service, path, f.sessions[owner.ID], func(read *triagePointRead) {
				modelRelease <- struct{}{}
				awaitIdle(service)
			})
			failed := decodeStatus(w, http.StatusOK)
			if failed.Pending || !failed.Failed || failed.SuggestionsGeneratedAt == nil || !failed.SuggestionsGeneratedAt.Equal(afterRetryStamp) {
				t.Fatalf("concurrent failure returned inconsistent status: %+v (want failed at %v)", failed, afterRetryStamp)
			}
			if used := f.probe.MetadataWorkUsedForTesting(); used != 0 {
				t.Fatalf("failure re-read leaked %d work bytes", used)
			}

			// 3. Non-manual background run (startTriageIntelligenceRun) completing in the
			//    middleware-to-handler window must also trigger a fresh re-read.
			setThinking("Background AI run completed.")
			if !service.startTriageIntelligenceRun(t.Context(), mcpActor{WorkspaceKey: workspace, User: owner}, f.issue, triageRunAlways) {
				t.Fatal("startTriageIntelligenceRun did not start")
			}
			awaitModel()
			w = serveBetweenAuthAndHandler(service, path, f.sessions[owner.ID], func(read *triagePointRead) {
				modelRelease <- struct{}{}
				awaitIdle(service)
			})
			bg := decodeStatus(w, http.StatusOK)
			if bg.Pending || bg.Failed || bg.SuggestionsGeneratedAt == nil || !bg.SuggestionsGeneratedAt.After(afterRetryStamp) || bg.Thinking != "Background AI run completed." {
				t.Fatalf("concurrent background run completion returned stale status: %+v (before=%v)", bg, afterRetryStamp)
			}
			if used := f.probe.MetadataWorkUsedForTesting(); used != 0 {
				t.Fatalf("background re-read leaked %d work bytes", used)
			}
			afterBGStamp := *bg.SuggestionsGeneratedAt

			// 4. Re-read must still enforce live credential revocation.
			_, ephemeralMemberToken, err := repo.Login(t.Context(), member.Email, "p03-fixture-password")
			if err != nil {
				t.Fatal(err)
			}
			setThinking("Post-revocation run.")
			w = httptest.NewRecorder()
			handler.ServeHTTP(w, newReq(http.MethodPost, path+"/refresh", f.sessions[owner.ID]))
			if !decodeStatus(w, http.StatusAccepted).Pending {
				t.Fatal("revocation-check refresh was not queued")
			}
			awaitModel()
			w = serveBetweenAuthAndHandler(service, path, ephemeralMemberToken, func(read *triagePointRead) {
				modelRelease <- struct{}{}
				awaitIdle(service)
				if err := repo.Logout(t.Context(), ephemeralMemberToken); err != nil {
					t.Fatal(err)
				}
			})
			if w.Code != http.StatusForbidden {
				t.Fatalf("revoked session during re-read got %d (want 403): %s", w.Code, w.Body)
			}
			if used := f.probe.MetadataWorkUsedForTesting(); used != 0 {
				t.Fatalf("revoked re-read leaked %d work bytes", used)
			}

			// 5. Cross-replica coordinator completion between middleware and handler.
			redisServer := miniredis.RunT(t)
			coordinator, err := coordination.Open(t.Context(), coordination.Config{
				Mode: "standalone", Addrs: []string{redisServer.Addr()},
				Prefix:         fmt.Sprintf("triage-point-%d", time.Now().UnixNano()),
				ConnectTimeout: time.Second, LockTTL: 5 * time.Second, LockWait: 5 * time.Second,
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = coordinator.Close() })
			readerView, err := repo.BoundedMetadataViewForTesting(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if err := readerView.ReloadWorkspace(t.Context(), workspace); err != nil {
				t.Fatal(err)
			}
			writerSvc := &server{
				store:       f.probe,
				coordinator: coordinator,
				agent:       appconfig.AgentConfig{Enabled: true, BaseURL: provider.URL, Model: "fixture", Timeout: 3 * time.Second},
				agentClient: provider.Client(),
			}
			writerHandler := newTestHandler(t, writerSvc)
			f.probe.SetWebhookSink(nil)
			f.probe.SetRealtimeSink(nil)
			readerSvc := &server{
				store:       readerView,
				coordinator: coordinator,
			}
			cleanupTestServer(t, readerSvc)

			// Capture the latest timestamp before cross-replica refresh.
			w = httptest.NewRecorder()
			handler.ServeHTTP(w, newReq(http.MethodGet, path, f.sessions[owner.ID]))
			beforeCross := decodeStatus(w, http.StatusOK)
			if beforeCross.SuggestionsGeneratedAt == nil || !beforeCross.SuggestionsGeneratedAt.After(afterBGStamp) {
				t.Fatalf("unexpected pre-cross-replica status: %+v", beforeCross)
			}
			otherIssueStamp := func() string {
				t.Helper()
				var stamp string
				other := "/api/issue-records/" + f.privateIssue + "/suggestions"
				got := serveBetweenAuthAndHandler(readerSvc, other, f.sessions[f.principals[4].user.ID], func(read *triagePointRead) {
					if !read.hasSharedSeq || read.issue.ID != f.privateIssue {
						t.Fatal("missing peer refresh stamp for the other issue")
					}
					stamp = fmt.Sprint(read.sharedSeq)
				})
				decodeStatus(got, http.StatusOK)
				return stamp
			}
			beforeOther := otherIssueStamp()
			setThinking("Cross-replica completion.")
			w = httptest.NewRecorder()
			writerHandler.ServeHTTP(w, newReq(http.MethodPost, path+"/refresh", f.sessions[owner.ID]))
			if !decodeStatus(w, http.StatusAccepted).Pending {
				t.Fatal("cross-replica refresh was not queued")
			}
			awaitModel()
			w = serveBetweenAuthAndHandler(readerSvc, path, f.sessions[owner.ID], func(read *triagePointRead) {
				modelRelease <- struct{}{}
				awaitIdle(writerSvc)
			})
			cross := decodeStatus(w, http.StatusOK)
			if cross.Pending || cross.Failed || cross.SuggestionsGeneratedAt == nil || !cross.SuggestionsGeneratedAt.After(*beforeCross.SuggestionsGeneratedAt) || cross.Thinking != "Cross-replica completion." {
				t.Fatalf("cross-replica concurrent completion returned stale status: %+v (before=%v)", cross, *beforeCross.SuggestionsGeneratedAt)
			}
			if otherIssueStamp() != beforeOther {
				t.Fatal("another issue's refresh invalidated this poll")
			}
			if used := readerView.MetadataWorkUsedForTesting(); used != 0 {
				t.Fatalf("cross-replica re-read leaked %d work bytes", used)
			}
		})
	}
}
