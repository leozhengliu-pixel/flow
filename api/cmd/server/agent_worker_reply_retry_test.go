package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"testing"

	"flow/api/internal/store"
)

func boundedWorkerReply(t *testing.T, h workerLoopHarness, key, owner string) (*server, store.AgentRun, workerChatRunInfo) {
	t.Helper()
	repo := h.s.store
	view, err := repo.BoundedMetadataViewForWorkspacesForTesting(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	claim := claimedWorkerChat(t, h, key, owner)
	run, err := repo.AgentRun(t.Context(), claim.ID)
	if err != nil {
		t.Fatal(err)
	}
	info, ok := workerChatInfo(run)
	if !ok {
		t.Fatal("missing worker reply")
	}
	if err := view.ReloadWorkspaceFromSQLForTesting(t.Context(), key); err != nil {
		t.Fatal(err)
	}
	return &server{store: view}, run, info
}

func postWorkerAnswer(t *testing.T, s *server, run store.AgentRun, info workerChatRunInfo, complete bool, want int) {
	t.Helper()
	var body any = workerChatActivity{Seq: 1, ActivityID: "end", Type: "response", Body: "Ready."}
	path := "/activities"
	if complete {
		path, body = "/complete", map[string]string{"status": "done"}
	}
	code, data, header := runtimeDo(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if complete {
			s.completeAgentRun(w, r, agentRuntimeCaller{worker: run.LeaseOwner}, run)
		} else {
			s.postWorkerChatActivity(w, r, run, info)
		}
	}), runtimeCall{method: http.MethodPost, path: path, body: body})
	if code != want || code == 503 && header.Get("Retry-After") == "" {
		t.Fatalf("%s returned %d, want %d with retry advice on refusal: %s", path, code, want, data)
	}
}

func TestWorkerChatReplyReadRetries(t *testing.T) {
	for _, complete := range []bool{false, true} {
		for _, refusals := range []int{1, 3} {
			t.Run(fmt.Sprintf("complete=%t/refusals=%d", complete, refusals), func(t *testing.T) {
				repo := openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t))
				h, data := workerRunFixture(t, repo)
				owner := data.Viewer.ID
				s, run, info := boundedWorkerReply(t, h, data.Workspace.URLKey, owner)
				ctx := t.Context()
				if complete {
					// Completion must apply the durable response even if no draft update ran.
					raw, err := json.Marshal(workerChatStoredActivity{workerChatActivity: workerChatActivity{Seq: 1, ActivityID: "end", Type: "response", Body: "Ready."}, End: "complete", Answer: "Ready."})
					if err != nil {
						t.Fatal(err)
					}
					if fresh, err := repo.SaveAgentRunActivity(ctx, run, run.Attempts, 1, raw); err != nil || !fresh {
						t.Fatalf("save response: fresh=%t err=%v", fresh, err)
					}
				}
				reply, err := s.workerChatReplyFor(ctx, run, info)
				if err != nil {
					t.Fatal(err)
				}
				restore := s.store.SetMetadataWorkLimitForTesting(1)
				defer restore()
				if finished, err := reply.updateOnce(ctx, true, nil); finished || !errors.Is(err, store.ErrMetadataWorkBudget) {
					t.Fatalf("refused update finished=%t err=%v", finished, err)
				}
				for range refusals {
					postWorkerAnswer(t, s, run, info, complete, 503)
				}
				restore()
				if !complete {
					for range 2 {
						postWorkerAnswer(t, s, run, info, false, 200)
					}
				}
				postWorkerAnswer(t, s, run, info, true, 200)
				if rows, err := repo.AgentRunActivities(ctx, run.ID, run.Attempts, 0); err != nil || len(rows) != 1 {
					t.Fatalf("response count=%d err=%v", len(rows), err)
				}
				checkWorkerChatAnswer(t, repo, run, owner, "Ready.")
			})
		}
	}
}
