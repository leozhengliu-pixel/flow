package store

import (
	"strings"
	"testing"
)

func requireExclusiveAgentRun(t *testing.T, f scaleFixture, id string) {
	t.Helper()
	peer := beginFenceTx(t, f.SQLiteStore)
	defer peer.Rollback()
	var one int
	err := peer.QueryRowContext(t.Context(), "SELECT 1 FROM agent_runs WHERE id=? FOR SHARE NOWAIT", id).Scan(&one)
	if code := DatabaseErrorCode(err); code != "mysql_3572" && code != "postgres_55P03" {
		t.Errorf("expected an exclusive run lock, competing shared read returned %v", err)
	}
}

func TestWorkspaceRenameLocksRunBeforeChildren(t *testing.T) {
	if journalScaleDatabaseConfig(t).Driver == "sqlite" {
		t.Skip("row locks")
	}
	f := journalScaleDatabase(t)
	ws := f.data.Workspace.URLKey
	run := enqueueTestRun(t, f.SQLiteStore, ws, "approval", AgentRunKindChat)
	if err := f.SaveAgentSessionState(t.Context(), AgentSessionState{WorkspaceKey: ws, SessionID: run.SessionID, RunID: run.ID}); err != nil {
		t.Fatal(err)
	}

	// Try a worker read just before the first child moves.
	probed := false
	ctx := WithSQLStatementObserver(t.Context(), func(q string) {
		if !probed && (strings.HasPrefix(q, "UPDATE agent_run_") || strings.HasPrefix(q, "UPDATE agent_session_states ")) {
			probed = true
			requireExclusiveAgentRun(t, f, run.ID)
		}
	})
	next := f.data.Workspace
	next.URLKey += "-moved"
	if _, err := f.UpdateWorkspace(ctx, ws, next); err != nil {
		t.Fatal(err)
	}
	if !probed {
		t.Error("rename did not move run children")
	}
	if _, err := f.UpdateWorkspace(t.Context(), next.URLKey, f.data.Workspace); err != nil {
		t.Fatal(err)
	}
}
