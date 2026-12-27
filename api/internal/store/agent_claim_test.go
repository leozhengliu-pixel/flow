package store

import (
	"strings"
	"testing"
	"time"
)

// Claims select due runs across all workspaces.
func agentClaimFixture(t *testing.T) scaleFixture {
	t.Helper()
	config := journalScaleDatabaseConfig(t)
	if config.Driver != "sqlite" {
		config = preparationDatabase(t)
	}
	return openJournalScaleDatabase(t, config)
}

func TestAgentClaimReadbackLease(t *testing.T) {
	f := agentClaimFixture(t)
	for _, change := range []string{"lease_owner='other'", "lease_until=lease_until+1"} {
		run := enqueueTestRun(t, f.SQLiteStore, f.data.Workspace.URLKey, "chat", AgentRunKindChat)
		changed := false
		ctx := WithSQLStatementObserver(t.Context(), func(q string) {
			if strings.Contains(q, "FROM agent_runs WHERE id IN") {
				result, err := f.db.ExecContext(t.Context(), "UPDATE agent_runs SET "+change+" WHERE id=? AND status='leased'", run.ID)
				if err != nil || rowsAffected(result) != 1 {
					t.Fatal("change lease", err)
				}
				changed = true
			}
		})
		got, err := f.ClaimAgentRuns(ctx, AgentRunClaim{Owner: "worker", Free: map[int]int{0: 1}})
		if err != nil || !changed || len(got) != 0 {
			t.Fatalf("%s: changed=%v claims=%d err=%v", change, changed, len(got), err)
		}
	}
}

func TestAgentClaimRechecksCandidate(t *testing.T) {
	f := agentClaimFixture(t)
	now := time.Now().Add(time.Minute)
	for _, change := range []string{"next_attempt_at=lease_until,attempts=0", "attempts=1"} {
		run := enqueueTestRun(t, f.SQLiteStore, f.data.Workspace.URLKey, "chat", AgentRunKindChat)
		// Replay the exact write a second reader would have prepared before the first claim.
		var statement string
		var values []any
		ctx := WithSQLStatementArgsObserverForTesting(t.Context(), func(q string, args []any) {
			if strings.HasPrefix(q, "UPDATE agent_runs SET status='leased'") {
				statement, values = q, append([]any(nil), args...)
			}
		})
		got, err := f.ClaimAgentRuns(ctx, AgentRunClaim{Owner: "worker", Free: map[int]int{0: 1}, Now: now})
		if err != nil || len(got) != 1 || got[0].ID != run.ID || statement == "" {
			t.Fatal("initial claim", err)
		}
		if _, err := f.db.ExecContext(t.Context(), "UPDATE agent_runs SET status='queued',"+change+",lease_owner='',lease_until=0 WHERE id=?", run.ID); err != nil {
			t.Fatal(err)
		}
		result, err := f.db.ExecContext(t.Context(), statement, values...)
		if err != nil || rowsAffected(result) != 0 {
			t.Fatalf("stale claim after %s: %v", change, err)
		}
	}
}
