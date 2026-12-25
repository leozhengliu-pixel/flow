package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"flow/api/internal/coding"
	appconfig "flow/api/internal/config"
	"flow/api/internal/domain"
)

// POST /api/coding/sessions/{id}/prompt answers without waiting on a slow
// scope model; the runner's inbox holds the turn until its scope is settled
// and then delivers it with the model's answer.
func TestCodingTurnScopePromptDoesNotWaitOnTheModel(t *testing.T) {
	e := newCodingE2E(t)
	ctx := context.Background()
	e.installGitHubApp()
	environment, err := e.s.codingStore().CreateCodingEnvironment(ctx, domain.CodingEnvironment{
		WorkspaceKey: "test-workspace", Name: "Web", CodeHost: domain.CodeHostGitHub, HostName: "github.com", Repository: "acme/web", DefaultBranch: "main", SandboxSize: domain.CodingSizeMedium,
	})
	if err != nil {
		t.Fatal(err)
	}
	issue := e.createIssue("Checkout returns 500")
	agentUser := e.s.builtinAgentUserID(ctx, "test-workspace")
	issue = requestJSON[domain.Issue](t, e.handler, http.MethodPatch, "/api/issue-records/"+issue.ID, map[string]any{"delegateId": agentUser}, http.StatusOK)
	var started coding.TriggerResult
	e.decode(e.do(http.MethodPost, "/api/issues/"+issue.ID+"/coding-session", map[string]any{"environmentId": environment.ID}, "", nil), http.StatusCreated, &started)
	if started.Session == nil {
		t.Fatalf("started: %+v", started)
	}
	sessionID := started.Session.ID
	session := e.drive(sessionID, domain.CodingPhaseStarting)
	token := e.provider.token(session.SandboxID)
	var boot coding.BootstrapResponse
	e.decode(e.do(http.MethodGet, "/internal/coding-runtime/bootstrap", nil, token, nil), http.StatusOK, &boot)
	if boot.Turn == nil {
		t.Fatalf("bootstrap: %+v", boot)
	}
	e.decode(e.do(http.MethodPost, "/internal/coding-runtime/heartbeat", coding.HeartbeatRequest{Phase: "running"}, token, nil), http.StatusOK, nil)
	e.decode(e.do(http.MethodPost, "/internal/coding-runtime/turns/"+url.PathEscape(boot.Turn.ID)+"/complete", coding.TurnCompleteRequest{Status: coding.TurnAwaitingInput, Summary: "Which test framework should I use?"}, token, nil), http.StatusOK, nil)

	release := make(chan struct{})
	defer close(release)
	e.s.coding.service.TurnScopeModel = coding.TurnScopeModelFunc(func(ctx context.Context, _ string) (string, error) {
		select {
		case <-release:
			return coding.TurnScopeNoPublish, nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	})
	began := time.Now()
	e.decode(e.do(http.MethodPost, "/api/coding/sessions/"+sessionID+"/prompt", map[string]any{"prompt": "Use vitest"}, "", nil), http.StatusOK, nil)
	if elapsed := time.Since(began); elapsed > 2*time.Second {
		t.Fatalf("the prompt POST waited %s on the scope model", elapsed)
	}
	var inbox coding.InboxResponse
	e.decode(e.do(http.MethodGet, "/internal/coding-runtime/inbox?after=0&wait=0", nil, token, nil), http.StatusOK, &inbox)
	for _, item := range inbox.Items {
		if item.Turn != nil && item.Turn.Prompt == "Use vitest" {
			t.Fatalf("a turn with a pending scope was delivered: %+v", item.Turn)
		}
	}
	const inboxRoute, ordinary = "/internal/coding-runtime/inbox", "/api/issues/{id}"
	log := newSlowRequestLog(t, 1500*time.Millisecond, inboxRoute, ordinary)
	log.request(ctx, inboxRoute, http.MethodGet, func(ctx context.Context) {
		start := time.Now()
		if held, err := e.s.coding.service.Inbox(ctx, token, 1<<40, 2*time.Second); err != nil || len(held.Items) != 0 || time.Since(start) < 1900*time.Millisecond {
			t.Errorf("the inbox did not wait: %+v %v after %s", held, err, time.Since(start))
		}
	})
	log.request(ctx, ordinary, http.MethodGet, func(context.Context) { time.Sleep(1600 * time.Millisecond) })
	if !log.has(t, ordinary) || log.has(t, inboxRoute) {
		t.Error("a waiting inbox was reported as slow, or an ordinary slow request was not")
	}
	release <- struct{}{}
	e.decode(e.do(http.MethodGet, "/internal/coding-runtime/inbox?after=0&wait="+strconv.Itoa(10), nil, token, nil), http.StatusOK, &inbox)
	var delivered *coding.Turn
	for _, item := range inbox.Items {
		if item.Turn != nil && item.Turn.Prompt == "Use vitest" {
			delivered = item.Turn
		}
	}
	if delivered == nil || delivered.Scope != coding.TurnScopeNoPublish || delivered.ScopeSource != coding.TurnScopeSourceModel || delivered.ScopePendingSince != 0 {
		t.Fatalf("delivered after the model answered: %+v (%+v)", delivered, inbox.Items)
	}
}

// The follow-up scope model is the configured Flow Agent model; a provider
// failure or an unusable answer leaves the parser's decision in place.
func TestCodingTurnScopeModelWithFakeProvider(t *testing.T) {
	reply, status, calls := "readOnly", http.StatusOK, 0
	var system, user string
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		var body struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		system, user = body.Messages[0].Content, body.Messages[len(body.Messages)-1].Content
		if status != http.StatusOK {
			http.Error(w, `{"error":{"message":"overloaded"}}`, status)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": reply}, "finish_reason": "stop"}}})
	}))
	defer provider.Close()
	s := &server{agent: appconfig.AgentConfig{Enabled: true, BaseURL: provider.URL, Model: "model", MaxOutputTokens: 200}, agentClient: provider.Client()}
	model := coding.TurnScopeModelFunc(s.classifyCodingTurnScope)
	ctx := context.Background()
	const unsure = "Why does the build fail on CI?"

	if got := coding.ResolveTurnScope(ctx, coding.TurnFollowUp, "", unsure, model); got.Scope != coding.TurnScopeReadOnly || got.Source != coding.TurnScopeSourceModel {
		t.Fatalf("model answer: %+v", got)
	}
	if !strings.Contains(system, "Reply with exactly one word") || !strings.Contains(user, unsure) {
		t.Fatalf("prompt: %q / %q", system, user)
	}
	reply = "**noPublish**."
	if got := coding.ResolveTurnScope(ctx, coding.TurnFollowUp, "", unsure, model); got.Scope != coding.TurnScopeNoPublish {
		t.Fatalf("decorated answer: %+v", got)
	}
	// Sure requests and explicit scopes never reach the provider.
	before := calls
	coding.ResolveTurnScope(ctx, coding.TurnFollowUp, "", "先改一下，但不要提交。", model)
	coding.ResolveTurnScope(ctx, coding.TurnFollowUp, "write", unsure, model)
	if calls != before {
		t.Fatalf("provider called for a sure or explicit scope: %d calls", calls-before)
	}
	// Failures fall back to the parser.
	reply = "It depends on what you want."
	if got := coding.ResolveTurnScope(ctx, coding.TurnFollowUp, "", unsure, model); got.Scope != coding.TurnScopeWrite || got.Source != coding.TurnScopeSourceRules {
		t.Fatalf("unusable answer: %+v", got)
	}
	status = http.StatusServiceUnavailable
	if got := coding.ResolveTurnScope(ctx, coding.TurnFollowUp, "", "Just check the README and fix the typos.", model); got.Scope != coding.TurnScopeNoPublish || got.Source != coding.TurnScopeSourceRules {
		t.Fatalf("provider error: %+v", got)
	}
	// No Flow Agent model: no call at all.
	off := &server{}
	if got := coding.ResolveTurnScope(ctx, coding.TurnFollowUp, "", unsure, coding.TurnScopeModelFunc(off.classifyCodingTurnScope)); got.Source != coding.TurnScopeSourceRules {
		t.Fatalf("agent off: %+v", got)
	}
}
