package main

import (
	"errors"
	"net/http"
	"strconv"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func claimedWorkerLoop(t *testing.T, repo *store.SQLiteStore) (workerLoopHarness, store.AgentRun) {
	t.Helper()
	h, data := workerRunFixture(t, repo)
	loop := domain.Loop{ID: idgen.New("loop-"), OwnerID: data.Viewer.ID}
	record := domain.LoopRun{ID: idgen.New("run-"), LoopID: loop.ID, Status: "running", StartedAt: time.Now().UTC()}
	if _, err := h.s.queueLoopRunOnWorker(t.Context(), data.Workspace.URLKey, loop, loopTrigger{}, record, h.s.loopLimits()); err != nil {
		t.Fatal(err)
	}
	return h, h.claim(t)
}

func reclaimWorkerLoop(t *testing.T, repo *store.SQLiteStore, run store.AgentRun) store.AgentRun {
	t.Helper()
	now := time.UnixMilli(run.LeaseUntil + 1)
	if _, _, err := repo.ReleaseExpiredAgentRuns(t.Context(), now, 2); err != nil {
		t.Fatal(err)
	}
	claims, err := repo.ClaimAgentRuns(t.Context(), store.AgentRunClaim{Owner: run.LeaseOwner, Free: map[int]int{run.Priority: 1}, Now: now})
	if err != nil || len(claims) != 1 || claims[0].ID != run.ID || claims[0].Attempts != run.Attempts+1 {
		t.Fatalf("reclaim: %v, got %d runs", err, len(claims))
	}
	return claims[0]
}

func TestWorkerRunChecksClaimAttempt(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		h, first := claimedWorkerLoop(t, repo)
		grant, err := repo.AgentRun(t.Context(), first.ID)
		if err != nil {
			t.Fatal(err)
		}
		current := reclaimWorkerLoop(t, repo, first)
		if _, _, err := h.s.mintAgentRunToken(t.Context(), grant); !errors.Is(err, store.ErrAgentRunLeaseLost) {
			t.Errorf("mint for previous attempt: %v", err)
		}
		path := "/internal/agent-runtime/runs/" + first.ID
		call := func(method, route string, attempt int, body any, want int) {
			t.Helper()
			headers := map[string]string{"Flow-Run-Attempt": strconv.Itoa(attempt)}
			status, _, _ := runtimeDo(t, h.handler, runtimeCall{method: method, path: path + route, worker: first.LeaseOwner, bearer: testWorkerSecret, body: body, headers: headers})
			if status != want {
				t.Errorf("%s %s attempt %d: got %d want %d", method, route, attempt, status, want)
			}
		}
		activity := map[string]any{"seq": 1, "type": "text.delta", "body": "current"}
		call("PUT", "/state", current.Attempts, []byte("current"), http.StatusNoContent)
		call("POST", "/activities", first.Attempts, activity, 409)
		call("PUT", "/state", first.Attempts, []byte("old"), 409)
		call("DELETE", "/state", first.Attempts, nil, 409)
		call("POST", "/token", first.Attempts, nil, 409)
		call("POST", "/heartbeat", first.Attempts, nil, 409)
		call("POST", "/complete", first.Attempts, map[string]string{"status": "canceled"}, 409)
		state, err := repo.AgentSessionStateFor(t.Context(), first.WorkspaceKey, first.SessionID)
		if err != nil || string(state.Data) != "current" || h.s.workerLoopStateOf(t.Context(), first.ID).Sequence != 0 {
			t.Fatalf("state or activity changed: %v", err)
		}
		held, err := repo.AgentRun(t.Context(), first.ID)
		if err != nil || held.Status != store.AgentRunLeased || held.LeaseUntil != current.LeaseUntil {
			t.Fatalf("claim changed: %s %v", held.Status, err)
		}
		call("POST", "/activities", current.Attempts, activity, 200)
		if h.s.workerLoopStateOf(t.Context(), first.ID).Draft != "current" {
			t.Fatal("current activity missing")
		}
		h.call(t, current, "/heartbeat", nil, 200) // Older workers omit the attempt.
		call("POST", "/complete", current.Attempts, map[string]string{"status": "done"}, 200)
	}
}
