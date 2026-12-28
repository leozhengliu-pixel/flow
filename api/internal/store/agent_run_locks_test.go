package store

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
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

func TestWorkspaceRenameRetriesDuringTerminalChatSave(t *testing.T) {
	config := journalScaleDatabaseConfig(t)
	f := sessionPointFixtureWithConfig(t, config, 1, false)
	ctx, ws := t.Context(), f.data.Workspace.URLKey
	run := enqueueTestRun(t, f.SQLiteStore, ws, "agent_session_000", AgentRunKindChat)
	peer, err := OpenDatabaseContext(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	if err := peer.ReloadWorkspace(ctx, ws); err != nil {
		t.Fatal(err)
	}
	save := func(ctx context.Context) error {
		return saveSessionPoint(WithTerminalChatRun(ctx, run), f, peer, run.SessionID, "complete", func(d *domain.Bootstrap) error {
			if len(d.AgentSessions) != 1 || len(d.AgentSessions[0].Messages) != 1 || d.AgentSessions[0].Messages[0].ID != "reply" {
				return errors.New("expected one selected reply")
			}
			msg := &d.AgentSessions[0].Messages[0]
			msg.Content, msg.Status, msg.UpdatedAt = "Ready.", "", nil
			msg.Outcome = &domain.AgentReplyOutcome{Status: "completed"}
			d.AgentActivities = append(d.AgentActivities, domain.AgentActivity{ID: "answer", SessionID: run.SessionID, Body: msg.Content})
			return nil
		})
	}
	next := f.data.Workspace
	next.URLKey += "-moved"
	if f.dialect == "sqlite" {
		// SQLite serializes writers.
		if err := save(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := f.UpdateWorkspace(ctx, ws, next); err != nil {
			t.Fatal(err)
		}
	} else {
		// Pause the save after its run lock until the move releases the session.
		move, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		locked, resume, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
		var saveErr error
		startSave := func() {
			defer close(done)
			locking, paused := false, false
			saveErr = save(WithSQLStatementObserver(move, func(q string) {
				if locking && !paused {
					paused = true
					close(locked)
					select {
					case <-resume:
					case <-move.Done():
					}
				}
				locking = strings.Contains(q, "FROM agent_runs WHERE id=") && strings.Contains(q, "FOR UPDATE")
			}))
		}
		attempts, checks := 0, 0
		started := false
		observed := WithSQLStatementObserver(move, func(q string) {
			switch {
			case strings.HasPrefix(q, "SELECT workspace_key FROM workspace_states WHERE workspace_id=") && strings.Contains(q, "FOR UPDATE"):
				attempts++
				if attempts == 2 && started {
					close(resume)
					<-done
				}
			case attempts == 1 && !started && strings.HasPrefix(q, "SELECT id FROM issue_records") && strings.Contains(q, "FOR UPDATE"):
				// The move holds the root and metadata, including the session.
				started = true
				go startSave()
				select {
				case <-locked:
				case <-done:
					cancel()
				}
			case strings.Contains(q, "FROM agent_runs ") && strings.Contains(q, "FOR UPDATE NOWAIT"):
				checks++
			case attempts == 1 && strings.HasPrefix(q, "UPDATE agent_runs "):
				t.Error("expected the first move to release the session before updating the busy run")
				cancel()
			}
		})
		_, err = f.UpdateWorkspace(observed, ws, next)
		cancel()
		if started {
			<-done
		}
		if !started || err != nil || saveErr != nil || attempts != 2 || checks != 2 {
			t.Fatalf("attempts=%d run checks=%d rename=%v save=%v", attempts, checks, err, saveErr)
		}
	}
	defer func() {
		if _, err := f.UpdateWorkspace(ctx, next.URLKey, f.data.Workspace); err != nil {
			t.Error(err)
		}
	}()
	if moved, err := f.AgentRun(ctx, run.ID); err != nil || moved.WorkspaceKey != next.URLKey {
		t.Fatalf("moved run key=%q err=%v", moved.WorkspaceKey, err)
	}
	read, err := f.ReadAgentConversation(ctx, next.URLKey, f.data.Viewer.ID, run.SessionID, true)
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	if messages := read.Session.Messages; len(messages) != 2 || messages[1].Status != "" || messages[1].Content != "Ready." {
		t.Fatal("expected the completed reply under the new key")
	}
}

func TestAgentResumeSaveLocksRunBeforeBackup(t *testing.T) {
	if journalScaleDatabaseConfig(t).Driver == "sqlite" {
		t.Skip("row locks")
	}
	f := journalScaleDatabase(t)
	ctx, ws := t.Context(), f.data.Workspace.URLKey
	parent := enqueueTestRun(t, f.SQLiteStore, ws, "approval", AgentRunKindChat)
	if _, err := f.db.ExecContext(ctx, "UPDATE agent_runs SET status='awaiting' WHERE id=?", parent.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.SaveAgentSessionState(ctx, AgentSessionState{
		WorkspaceKey: ws, SessionID: parent.SessionID, RunID: parent.ID, Data: []byte("first"),
	}); err != nil {
		t.Fatal(err)
	}
	run, created, err := f.EnqueueAgentRun(ctx, AgentRunInput{
		WorkspaceKey: ws, SessionID: parent.SessionID, Kind: AgentRunKindChat, IdempotencyKey: AgentChatResumePrefix + parent.ID,
	})
	if err != nil || !created {
		t.Fatalf("enqueue resume: created=%v err=%v", created, err)
	}
	run.LeaseOwner, run.Attempts = "worker", 1
	if _, err := f.db.ExecContext(ctx, "UPDATE agent_runs SET status='leased',lease_owner=?,attempts=? WHERE id=?", run.LeaseOwner, run.Attempts, run.ID); err != nil {
		t.Fatal(err)
	}

	// Check the run before copying the input, then the source row
	// after the copy but before the new suspension replaces it.
	backup, replace := false, false
	save := WithSQLStatementObserver(ctx, func(q string) {
		switch {
		case strings.HasPrefix(q, "INSERT INTO agent_run_keys"):
			requireExclusiveAgentRun(t, f, run.ID)
			backup = true
		case strings.HasPrefix(q, "INSERT INTO agent_session_states"):
			peer := beginFenceTx(t, f.SQLiteStore)
			defer peer.Rollback()
			var id string
			err := peer.QueryRowContext(ctx, "SELECT run_id FROM agent_session_states WHERE workspace_key=? AND session_id=? FOR UPDATE NOWAIT", ws, run.SessionID).Scan(&id)
			if err != nil || id != parent.ID {
				t.Errorf("parent after backup: id=%q err=%v", id, err)
			}
			replace = backup
		}
	})
	if err := f.UpdateAgentSessionStateForRun(save, run, &AgentSessionState{Data: []byte("next")}); err != nil {
		t.Fatal(err)
	}
	if got, err := f.AgentSessionStateForRun(ctx, run); !replace || err != nil || string(got.Data) != "first" {
		t.Fatalf("resume input after replacement: ordered=%v data=%q err=%v", replace, got.Data, err)
	}
}

func TestAgentStateSaveReservesSQLiteWriter(t *testing.T) {
	if journalScaleDatabaseConfig(t).Driver != "sqlite" {
		t.Skip("SQLite writer reservation")
	}
	repo := openAgentRunStore(t)
	ctx := t.Context()
	run := enqueueTestRun(t, repo, "acme", "approval", AgentRunKindChat)
	claimed, err := repo.ClaimAgentRuns(ctx, AgentRunClaim{Owner: "worker", Free: map[int]int{run.Priority: 1}})
	if err != nil || len(claimed) != 1 || claimed[0].ID != run.ID {
		t.Fatalf("claim: count=%d err=%v", len(claimed), err)
	}
	run = claimed[0]
	state := &AgentSessionState{Data: []byte("first")}
	// The default pool already serializes writers.
	var journal bool
	prior := repo.db.commitHooks.Swap(&commitHooks{beforeCommit: func(tx *sqlTx) {
		journal = tx.journalToken != ""
	}})
	err = repo.UpdateAgentSessionStateForRun(ctx, run, state)
	repo.db.commitHooks.Store(prior)
	if err != nil || journal {
		t.Fatalf("single connection: journal=%v err=%v", journal, err)
	}

	repo.db.SetMaxOpenConns(2)
	peer, err := repo.db.DB.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	if _, err := peer.ExecContext(ctx, "PRAGMA busy_timeout=0"); err != nil {
		t.Fatal(err)
	}
	// Try the heartbeat both before the lease read and after it.
	var probes int
	save := WithSQLStatementObserver(ctx, func(q string) {
		if strings.HasPrefix(q, "SELECT 1 FROM agent_runs") || strings.HasPrefix(q, "INSERT INTO agent_session_states") {
			probes++
			if _, err := peer.ExecContext(ctx, "UPDATE agent_runs SET heartbeat_at=heartbeat_at+1 WHERE id=?", run.ID); !sqliteBusy(err) {
				t.Errorf("heartbeat at step %d: want busy, got %v", probes, err)
			}
		}
	})
	state.Data = []byte("next")
	if err := repo.UpdateAgentSessionStateForRun(save, run, state); err != nil || probes != 2 {
		t.Fatalf("state save: probes=%d err=%v", probes, err)
	}
	if got, err := repo.AgentSessionStateFor(ctx, run.WorkspaceKey, run.SessionID); err != nil || string(got.Data) != "next" {
		t.Fatalf("saved state: data=%q err=%v", got.Data, err)
	}
}

func TestThreadActivityLocksRunBeforeSession(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, ws := t.Context(), f.data.Workspace.URLKey
	run := enqueueTestRun(t, f.SQLiteStore, ws, "mention_"+f.data.Workspace.ID, AgentRunKindThread)
	run.Status, run.LeaseOwner, run.Attempts = AgentRunLeased, "worker", 1
	if _, err := f.db.ExecContext(ctx, "UPDATE agent_runs SET status='leased',lease_owner=?,attempts=? WHERE id=?", run.LeaseOwner, run.Attempts, run.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.CreateMentionTask(ctx, domain.AgentTask{ID: run.SessionID, WorkspaceKey: ws, AppUserID: "agent", Trigger: "mention"}); err != nil {
		t.Fatal(err)
	}
	var probe func()
	if f.dialect == "sqlite" {
		f.db.SetMaxOpenConns(2)
		peer, err := f.db.DB.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer peer.Close()
		if _, err := peer.ExecContext(ctx, "PRAGMA busy_timeout=0"); err != nil {
			t.Fatal(err)
		}
		probe = func() {
			if _, err := peer.ExecContext(ctx, "UPDATE agent_runs SET heartbeat_at=heartbeat_at+1 WHERE id=?", run.ID); !sqliteBusy(err) {
				t.Errorf("expected a reserved writer, got %v", err)
			}
		}
	} else {
		probe = func() {
			reader := beginFenceTx(t, f.SQLiteStore)
			err := lockRows(ctx, reader, "SELECT id FROM agent_runs WHERE id=? FOR SHARE NOWAIT", run.ID)
			reader.Rollback()
			if err != nil {
				t.Errorf("concurrent shared read: %v", err)
			}
			writer := beginFenceTx(t, f.SQLiteStore)
			defer writer.Rollback()
			err = lockRows(ctx, writer, "SELECT id FROM agent_runs WHERE id=? FOR UPDATE NOWAIT", run.ID)
			if code := DatabaseErrorCode(err); code != "mysql_3572" && code != "postgres_55P03" {
				t.Errorf("expected a shared run lock before the session update, got %v", err)
			}
		}
	}
	var probes int
	save := WithSQLStatementObserver(ctx, func(q string) {
		if strings.HasPrefix(q, "UPDATE application_agent_tasks") {
			probes++
			probe()
		}
	})
	task, err := f.AppendAgentActivityForRun(save, ws, run.SessionID, 1, domain.AgentActivity{Type: "output", Body: "Progress"}, &run)
	if err != nil || task.Version != 2 || probes != 1 {
		t.Fatalf("session version=%d probes=%d err=%v", task.Version, probes, err)
	}
}

func TestLoopProgressLocksAgentBeforeRecord(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, ws := t.Context(), f.data.Workspace.URLKey
	run := enqueueTestRun(t, f.SQLiteStore, ws, "progress", AgentRunKindLoop)
	run.Status, run.LeaseOwner, run.Attempts = AgentRunLeased, "worker", 1
	if _, err := f.db.ExecContext(ctx, "UPDATE agent_runs SET status='leased',lease_owner=?,attempts=? WHERE id=?", run.LeaseOwner, run.Attempts, run.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.CreateLoopRun(ctx, ws, domain.LoopRun{ID: run.SessionID, LoopID: "loop", Status: "running"}, LoopRunLease{}); err != nil {
		t.Fatal(err)
	}
	save := func() error {
		_, err := f.UpdateLoopRunForAttempt(ctx, ws, run.SessionID, &run, nil, func(record *domain.LoopRun) error {
			record.Output = "Working"
			return nil
		})
		return err
	}
	if f.dialect == "sqlite" {
		if err := save(); err != nil {
			t.Fatal(err)
		}
		f.db.SetMaxOpenConns(2)
		peer, err := f.db.DB.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer peer.Close()
		if _, err := peer.ExecContext(ctx, "PRAGMA busy_timeout=0"); err != nil {
			t.Fatal(err)
		}
		probes := 0
		observed := WithSQLStatementObserver(ctx, func(q string) {
			if strings.HasPrefix(q, "SELECT 1 FROM agent_runs") || strings.Contains(q, " FROM agent_run_states ") {
				probes++
				if _, err := peer.ExecContext(ctx, "UPDATE agent_runs SET heartbeat_at=heartbeat_at+1 WHERE id=?", run.ID); !sqliteBusy(err) {
					t.Errorf("loop finish heartbeat at step %d: want busy, got %v", probes, err)
				}
			}
		})
		tx, err := f.BeginLoopFinish(observed, run, new(any))
		if tx != nil {
			tx.Rollback()
		}
		if err != nil || probes != 2 {
			t.Fatalf("loop finish: probes=%d err=%v", probes, err)
		}
	} else {
		requireLockOrder(t, f, rowLock{"SELECT id FROM agent_runs WHERE id=?", []any{run.ID}},
			rowLock{"SELECT id FROM loop_run_records WHERE workspace_key=? AND id=?", []any{ws, run.SessionID}}, save)
	}
	if record, err := f.LoopRun(ctx, ws, run.SessionID); err != nil || record.Output != "Working" {
		t.Fatalf("progress = %q, %v", record.Output, err)
	}
	// Even when a particular MySQL plan happens to read the agent first,
	// verify the lock is already held before issuing the loop query.
	if f.dialect == "mysql" {
		probed := false
		ctx = WithSQLStatementObserver(ctx, func(q string) {
			if strings.Contains(q, " FROM loop_run_records ") {
				probed = true
				peer := beginFenceTx(t, f.SQLiteStore)
				defer peer.Rollback()
				err := lockRows(t.Context(), peer, "SELECT id FROM agent_runs WHERE id=? FOR UPDATE NOWAIT", run.ID)
				if DatabaseErrorCode(err) != "mysql_3572" {
					t.Errorf("expected the agent lock before the loop read, got %v", err)
				}
			}
		})
		if err := save(); err != nil || !probed {
			t.Fatalf("agent lock probe=%v, %v", probed, err)
		}
	}
}

func TestAgentRunStateSwapLocksRunFirstMySQL(t *testing.T) {
	if journalScaleDatabaseConfig(t).Driver != "mysql" {
		t.Skip("MySQL update order")
	}
	f := journalScaleDatabase(t)
	ctx := t.Context()
	run := enqueueTestRun(t, f.SQLiteStore, f.data.Workspace.URLKey, "state", AgentRunKindLoop)
	run.Status, run.LeaseOwner, run.Attempts = AgentRunLeased, "worker", 1
	if _, err := f.db.ExecContext(ctx, "UPDATE agent_runs SET status='leased',lease_owner=?,attempts=? WHERE id=?", run.LeaseOwner, run.Attempts, run.ID); err != nil {
		t.Fatal(err)
	}
	if ok, err := f.SwapAgentRunState(ctx, run, AgentLoopStateKey, 0, []byte("first")); !ok || err != nil {
		t.Fatalf("insert: swapped=%v err=%v", ok, err)
	}
	var statements []string
	save := WithSQLStatementObserver(ctx, func(q string) { statements = append(statements, q) })
	requireLockOrder(t, f, rowLock{"SELECT id FROM agent_runs WHERE id=?", []any{run.ID}},
		rowLock{"SELECT run_id FROM agent_run_states WHERE run_id=? AND state_key=?", []any{run.ID, AgentLoopStateKey}}, func() error {
			ok, err := f.SwapAgentRunState(save, run, AgentLoopStateKey, 1, []byte("second"))
			if err == nil && !ok {
				err = errors.New("the current version was refused")
			}
			return err
		})
	if len(statements) != 1 || !strings.HasPrefix(statements[0], "UPDATE agent_runs r STRAIGHT_JOIN agent_run_states ") {
		t.Fatalf("expected one run-first update, got %v", statements)
	}
	if value, version, _, err := f.AgentRunState(ctx, run.ID, AgentLoopStateKey); err != nil || version != 2 || string(value) != "second" {
		t.Fatalf("state=%q version=%d err=%v", value, version, err)
	}
}
