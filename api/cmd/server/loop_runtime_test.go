package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	appconfig "flow/api/internal/config"
	"flow/api/internal/domain"

	"flow/api/internal/store"
)

// fakeLoopProvider answers each Responses request with the next scripted reply.
type fakeLoopProvider struct {
	mu      sync.Mutex
	replies []string
	tools   [][]string
	inputs  []string
	// wait, when set, runs before request n (0-based) is answered.
	wait func(n int)
	// aborted counts "block" requests the client cancelled.
	aborted int
	// contracts answer output contract extractions (a server with
	// loopContractLive), in order; when none is left the extraction gets
	// the instructions' fixture. extractions are those requests, apart
	// from inputs.
	contracts     []string
	extractions   []string
	matchReplies  []string
	matchRequests []map[string]any
}

// fakeContractReply answers an extraction request: its scripted reply, else
// the fixture contract of the instructions in it.
func (p *fakeLoopProvider) fakeContractReply(raw string) string {
	if len(p.contracts) > 0 {
		reply := p.contracts[0]
		p.contracts = p.contracts[1:]
		return reply
	}
	var payload []any
	_ = json.Unmarshal([]byte(raw), &payload)
	input, _ := json.Marshal(payload[1])
	text := string(input)
	var items []map[string]any
	if json.Unmarshal(input, &items) == nil {
		for _, item := range items {
			if content, ok := item["content"].(string); ok && strings.Contains(content, "Instructions:\n") {
				text = content
			}
		}
	}
	_, instructions, _ := strings.Cut(text, "Instructions:\n")
	contract, _ := json.Marshal(loopFixtureContract(instructions))
	return "tool:" + loopContractToolName + " " + string(contract)
}

func (p *fakeLoopProvider) serve(w http.ResponseWriter, r *http.Request) {
	var payload map[string]any
	_ = json.NewDecoder(r.Body).Decode(&payload)
	names := []string{}
	if tools, ok := payload["tools"].([]any); ok {
		for _, tool := range tools {
			if item, ok := tool.(map[string]any); ok {
				names = append(names, item["name"].(string))
			}
		}
	}
	raw, _ := json.Marshal([]any{payload["instructions"], payload["input"]})
	p.mu.Lock()
	index := len(p.inputs)
	var reply string
	var wait func(int)
	if slices.Contains(names, loopContractToolName) {
		p.extractions = append(p.extractions, string(raw))
		reply = p.fakeContractReply(string(raw))
	} else if slices.Contains(names, loopIssueMatchToolName) {
		p.matchRequests = append(p.matchRequests, payload)
		reply = `tool:record_issue_match {"matches":true,"reason":"The issue satisfies the target."}`
		if len(p.matchReplies) > 0 {
			reply, p.matchReplies = p.matchReplies[0], p.matchReplies[1:]
		}
	} else {
		p.tools, p.inputs = append(p.tools, names), append(p.inputs, string(raw))
		reply = "Nothing to do."
		if len(p.replies) > 0 {
			reply, p.replies = p.replies[0], p.replies[1:]
		}
		wait = p.wait
	}
	p.mu.Unlock()
	if wait != nil {
		wait(index)
	}
	// "block" holds the request until the client gives up (a cancelled run).
	if reply == "block" {
		<-r.Context().Done()
		p.mu.Lock()
		p.aborted++
		p.mu.Unlock()
		return
	}
	// "status:503" fails the request with that status.
	if code, ok := strings.CutPrefix(reply, "status:"); ok {
		status, _ := strconv.Atoi(code)
		http.Error(w, `{"error":{"message":"upstream unavailable"}}`, status)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	// "say:TEXT\n#tool:NAME ARGS" writes narration text before the tool call.
	if say, rest, ok := strings.Cut(reply, "\n#"); ok && strings.HasPrefix(say, "say:") {
		quotedSay, _ := json.Marshal(strings.TrimPrefix(say, "say:"))
		_, _ = w.Write([]byte("event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":" + string(quotedSay) + "}\n\n"))
		reply = rest
	}
	if strings.HasPrefix(reply, "tool:") {
		name, args, _ := strings.Cut(strings.TrimPrefix(reply, "tool:"), " ")
		quoted, _ := json.Marshal(args)
		_, _ = w.Write([]byte("event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"item\":{\"id\":\"item_1\",\"call_id\":\"call_" + strconv.Itoa(index) + "\",\"type\":\"function_call\",\"name\":\"" + name + "\",\"arguments\":\"\"}}\n\n" +
			"event: response.function_call_arguments.done\ndata: {\"type\":\"response.function_call_arguments.done\",\"item_id\":\"item_1\",\"arguments\":" + string(quoted) + "}\n\n" +
			"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\"}}\n\n"))
		return
	}
	quoted, _ := json.Marshal(reply)
	_, _ = w.Write([]byte("event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":" + string(quoted) + "}\n\n" +
		"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\"}}\n\n"))
}

func newLoopTestServer(t *testing.T, provider *fakeLoopProvider) (*server, http.Handler) {
	t.Helper()
	return newLoopTestServerWithProvider(t, provider.serve)
}

func newLoopTestServerWithProvider(t *testing.T, provider http.HandlerFunc) (*server, http.Handler) {
	t.Helper()
	upstream := httptest.NewServer(provider)
	t.Cleanup(upstream.Close)
	repository, err := store.OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { repository.Close() })
	srv := &server{store: repository, uploadPath: t.TempDir(), authDisabled: true, agent: appconfig.AgentConfig{Enabled: true, Protocol: "openai-responses", BaseURL: upstream.URL, Model: "flow-test", MaxOutputTokens: 256, ToolsEnabled: true, WriteTools: true}, agentClient: upstream.Client()}
	return srv, newTestHandler(t, srv)
}

func waitForLoopRun(t *testing.T, handler http.Handler, loopID string) domain.LoopRun {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		runs := requestJSON[[]domain.LoopRun](t, handler, http.MethodGet, "/api/loops/"+loopID+"/runs", nil, http.StatusOK)
		if len(runs) > 0 && runs[0].Status != "running" {
			return runs[0]
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("loop run did not finish")
	return domain.LoopRun{}
}

func TestScheduledLoopRunsNowAndRecordsOutput(t *testing.T) {
	provider := &fakeLoopProvider{replies: []string{`tool:finish_run {"status":"done","summary":"Posted the weekly summary."}`}}
	_, handler := newLoopTestServer(t, provider)
	loop := requestJSON[domain.Loop](t, handler, http.MethodPost, "/api/loops", map[string]any{"name": "Weekly summary", "instructions": "Summarize open bugs.", "status": "published"}, http.StatusCreated)
	run := requestJSON[domain.LoopRun](t, handler, http.MethodPost, "/api/loops/"+loop.ID+"/runs", nil, http.StatusAccepted)
	if run.Status != "running" || run.Trigger != "manual" {
		t.Fatalf("started run = %#v", run)
	}
	finished := waitForLoopRun(t, handler, loop.ID)
	if finished.Status != "completed" || finished.Output != "Posted the weekly summary." {
		t.Fatalf("finished run = %#v", finished)
	}
	provider.mu.Lock()
	defer provider.mu.Unlock()
	if !strings.Contains(provider.inputs[0], "Summarize open bugs.") {
		t.Fatalf("loop instructions missing from prompt: %s", provider.inputs[0])
	}
	for _, name := range provider.tools[0] {
		if strings.Contains(name, "diff") {
			t.Fatalf("code intelligence tool %s offered while disabled", name)
		}
	}
	if bootstrap := requestJSON[map[string]any](t, handler, http.MethodGet, "/api/bootstrap", nil, http.StatusOK); bootstrap["loopRuns"] != nil {
		t.Fatal("loop runs must not be sent in the bootstrap")
	}
}

func TestIssueLoopTriggersAndStaysOnTriggeringIssue(t *testing.T) {
	provider := &fakeLoopProvider{}
	_, handler := newLoopTestServer(t, provider)
	bootstrap := requestJSON[domain.Bootstrap](t, handler, http.MethodGet, "/api/bootstrap", nil, http.StatusOK)
	teamID := bootstrap.Teams[0].ID
	other := requestJSON[domain.Issue](t, handler, http.MethodPost, "/api/issues", map[string]any{"title": "Unrelated", "teamId": teamID}, http.StatusCreated)
	loop := requestJSON[domain.Loop](t, handler, http.MethodPost, "/api/loops", map[string]any{
		"name": "Triage bugs", "instructions": "Comment on new bugs.", "triggerType": "issue",
		"triggerConfig": map[string]any{"action": "created"}, "allowChangesOutsideTrigger": false, "status": "published",
	}, http.StatusCreated)
	provider.mu.Lock()
	provider.replies = []string{"tool:save_comment " + `{"issueId":"` + other.ID + `","body":"hi"}`, "Done."}
	provider.mu.Unlock()
	issue := requestJSON[domain.Issue](t, handler, http.MethodPost, "/api/issues", map[string]any{"title": "Crash on save", "teamId": teamID}, http.StatusCreated)
	run := waitForLoopRun(t, handler, loop.ID)
	if run.Trigger != "event" || run.EntityID != issue.ID || run.EntityIdentifier != issue.Identifier {
		t.Fatalf("run = %#v", run)
	}
	if len(run.ToolCalls) != 1 || run.ToolCalls[0].Status != "blocked" || !strings.Contains(run.ToolCalls[0].Error, "only change the issue") {
		t.Fatalf("write outside the trigger was not blocked: %#v", run.ToolCalls)
	}
	// Updates do not match a created-only trigger.
	requestJSON[domain.Issue](t, handler, http.MethodPatch, "/api/issues/"+issue.ID, map[string]any{"priority": 2}, http.StatusOK)
	time.Sleep(100 * time.Millisecond)
	if runs := requestJSON[[]domain.LoopRun](t, handler, http.MethodGet, "/api/loops/"+loop.ID+"/runs", nil, http.StatusOK); len(runs) != 1 {
		t.Fatalf("created-only loop ran %d times", len(runs))
	}
	requestJSON[any](t, handler, http.MethodPost, "/api/loops/"+loop.ID+"/runs", nil, http.StatusBadRequest)
}

func TestLoopRunNeedsConfiguredAgent(t *testing.T) {
	repository, err := store.OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repository.Close()
	handler := newHandler(&server{store: repository, uploadPath: t.TempDir(), authDisabled: true})
	loop := requestJSON[domain.Loop](t, handler, http.MethodPost, "/api/loops", map[string]any{"name": "No agent", "instructions": "Say hi.", "status": "published"}, http.StatusCreated)
	requestJSON[any](t, handler, http.MethodPost, "/api/loops/"+loop.ID+"/runs", nil, http.StatusConflict)
}

func TestNextLoopRun(t *testing.T) {
	created := time.Date(2026, 9, 1, 8, 0, 0, 0, time.UTC)
	cases := []struct {
		config map[string]any
		after  time.Time
		want   time.Time
	}{
		{map[string]any{"interval": float64(1), "unit": "day", "time": "10:00"}, time.Date(2026, 9, 3, 9, 0, 0, 0, time.UTC), time.Date(2026, 9, 3, 10, 0, 0, 0, time.UTC)},
		{map[string]any{"interval": float64(1), "unit": "day", "time": "10:00"}, time.Date(2026, 9, 3, 10, 0, 0, 0, time.UTC), time.Date(2026, 9, 4, 10, 0, 0, 0, time.UTC)},
		{map[string]any{"interval": float64(2), "unit": "week", "time": "09:30", "starting": "2026-09-07"}, time.Date(2026, 9, 10, 0, 0, 0, 0, time.UTC), time.Date(2026, 9, 21, 9, 30, 0, 0, time.UTC)},
		{map[string]any{"interval": float64(1), "unit": "month", "time": "10:00", "starting": "2026-01-15"}, time.Date(2026, 9, 20, 0, 0, 0, 0, time.UTC), time.Date(2026, 10, 15, 10, 0, 0, 0, time.UTC)},
		{map[string]any{"interval": float64(1), "unit": "day", "time": "10:00", "timezone": "Asia/Shanghai"}, time.Date(2026, 9, 3, 3, 0, 0, 0, time.UTC), time.Date(2026, 9, 4, 2, 0, 0, 0, time.UTC)},
		{map[string]any{"interval": float64(1), "unit": "day", "time": "10:00", "starting": "2026-12-01"}, time.Date(2026, 9, 3, 0, 0, 0, 0, time.UTC), time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)},
	}
	for index, item := range cases {
		if got := nextLoopRun(item.config, created, item.after); !got.Equal(item.want) {
			t.Errorf("case %d: next = %s, want %s", index, got, item.want)
		}
	}
}

func TestLoopSourceTrust(t *testing.T) {
	loop := domain.Loop{TrustedSourceKeys: []string{"integration:slack"}}
	if loopSourceTrusted(domain.WorkspaceSettings{}, loop, "integration:slack") {
		t.Fatal("external triggers must be off unless the workspace allows them")
	}
	settings := domain.WorkspaceSettings{ExternalLoopTriggers: true}
	if !loopSourceTrusted(settings, loop, "integration:slack") || loopSourceTrusted(settings, loop, "integration:email") {
		t.Fatal("loop trusted sources were not applied")
	}
	settings.TrustedSourcesMode, settings.TrustedSourcesAllowlist = "allowlist", []string{"integration:email"}
	if !loopSourceTrusted(settings, loop, "integration:email") {
		t.Fatal("workspace allowlist was not applied")
	}
}

func TestLoopRunOutputDropsNarrationWrittenWithToolCalls(t *testing.T) {
	provider := &fakeLoopProvider{replies: []string{
		"say:I'll start by checking the open bugs.\n#tool:list_teams {}",
		"say:Checking is done, writing the report.\n#tool:finish_run {\"status\":\"done\",\"summary\":\"Three bugs are open.\"}",
	}}
	_, handler := newLoopTestServer(t, provider)
	loop := requestJSON[domain.Loop](t, handler, http.MethodPost, "/api/loops", map[string]any{"name": "Bug count", "instructions": "Report open bugs.", "status": "published"}, http.StatusCreated)
	requestJSON[domain.LoopRun](t, handler, http.MethodPost, "/api/loops/"+loop.ID+"/runs", nil, http.StatusAccepted)
	finished := waitForLoopRun(t, handler, loop.ID)
	if finished.Status != "completed" || finished.Output != "Three bugs are open." {
		t.Fatalf("output should be the finish_run report only, got %q (%s)", finished.Output, finished.Status)
	}
}
