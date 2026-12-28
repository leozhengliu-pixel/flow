package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// credentialIDForTest is the server's connector credential id formula,
// spelled out so the test does not depend on the store's copy of it.
func credentialIDForTest(workspace, owner, id string) string {
	return fmt.Sprintf("credential_%x", sha256.Sum256([]byte(workspace+"\x00"+owner+"\x00"+id)))
}

// renameFixture opens a store whose offloaded bodies live in object storage
// and gives the fixture workspace a long agent reply (an offloaded body), an
// integration connection with a stored credential, an app developer token
// and an OAuth refresh grant.
func renameFixture(t *testing.T) (*SQLiteStore, *memoryObjects, domain.AgentSession, string) {
	t.Helper()
	ctx := context.Background()
	objects := &memoryObjects{objects: map[string][]byte{}}
	config := DatabaseConfig{Driver: "sqlite", Path: filepath.Join(t.TempDir(), "flow.db"), FixtureProfile: "test", FixturePassword: "test-password", MaxOpenConns: 1, ContentStore: objects, AgentOffloadBytes: 4096}
	repo, err := OpenDatabase(config)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	reply := strings.Repeat("The rename keeps this answer. ", 400)
	session := domain.AgentSession{ID: "agent_session_rename", SlugID: "rename", UserID: "usr_admin", Title: "Chat", Location: "agent", IssueIDs: []string{}, SkillIDs: []string{}, CreatedAt: now, UpdatedAt: now, Messages: []domain.AgentMessage{
		{ID: "message_user", Role: "user", Content: "Summarise", CreatedAt: now},
		{ID: "message_reply", Role: "assistant", Content: reply, CreatedAt: now},
	}}
	if err := repo.MutateWorkspace(WithColdWork(ctx, "rename fixture"), "test-workspace", "agent.session_created", session.ID, nil, func(data *domain.Bootstrap) error {
		data.AgentSessions = append(data.AgentSessions, session)
		data.IntegrationConnections = append(data.IntegrationConnections, domain.IntegrationConnection{ID: "integration_rename", Provider: "gitlab", Name: "GitLab", Status: "connected"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(objects.objects) == 0 {
		t.Fatal("the reply was not offloaded to object storage")
	}
	// Credentials are sealed with their id as associated data.
	t.Setenv("FLOW_CONNECTOR_SECRET_KEY", base64.StdEncoding.EncodeToString([]byte(strings.Repeat("k", 32))))
	if err := repo.PutConnectorSecret(ctx, credentialIDForTest("test-workspace", "provider", "integration_rename"), []byte(`{"token":"provider"}`), time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	// The integration's OAuth tokens, sealed under a key that is retired
	// (FLOW_CONNECTOR_SECRET_PREVIOUS_KEYS) by the time of the rename.
	retired := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("r", 32)))
	t.Setenv("FLOW_CONNECTOR_SECRET_KEY", retired)
	if err := repo.PutIntegrationOAuthTokens(ctx, "test-workspace", "integration_rename", IntegrationOAuthTokens{AccessToken: "glpat-rename", RefreshToken: "gl-refresh-rename"}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FLOW_CONNECTOR_SECRET_KEY", base64.StdEncoding.EncodeToString([]byte(strings.Repeat("k", 32))))
	t.Setenv("FLOW_CONNECTOR_SECRET_PREVIOUS_KEYS", retired)
	for _, statement := range []struct {
		query string
		args  []any
	}{
		{`INSERT INTO webhook_signing_secrets(ref,workspace_key,secret,created_at) VALUES(?,?,?,?)`, []any{"devtoken:test-workspace:client_rename", "test-workspace", "sealed", 1}},
		{`INSERT INTO oauth_refresh_tokens(token_hash,data,expires_at,created_at) VALUES(?,?,?,?)`, []any{"rt_rename", []byte(`{"workspaceKey":"test-workspace","userId":"usr_admin"}`), "2999-01-01", "2026-01-01"}},
		{`INSERT INTO application_agent_tasks(id,workspace_key,issue_id,app_user_id,status,version,data,created_at) VALUES(?,?,?,?,?,1,?,?)`, []any{"task_rename", "test-workspace", "issue", "app", "pending", []byte(`{"id":"task_rename","workspaceKey":"test-workspace"}`), "2026-01-01"}},
	} {
		if _, err := repo.db.ExecContext(ctx, statement.query, statement.args...); err != nil {
			t.Fatalf("%s: %v", statement.query, err)
		}
	}
	// Reopen: a loaded workspace holds references, not the offloaded bodies.
	if err := repo.Close(); err != nil {
		t.Fatal(err)
	}
	if repo, err = OpenDatabase(config); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { repo.Close() })
	return repo, objects, session, reply
}

// TestExternalDatabaseWorkspaceRenameJournal exercises these tables with real
// pending work and catalog entries tied to canonical rows.
func workspaceRenameReadinessTable(table string) bool {
	switch table {
	case "record_journal_coverage", "record_journal_dirty", "metadata_catalog", "metadata_catalog_collections":
		return true
	default:
		return false
	}
}

// TestWorkspaceRenameMovesEveryKeyedRowAndObject checks rows, an offloaded
// body, a credential, a developer token and an OAuth grant at the new key.
func TestWorkspaceRenameMovesEveryKeyedRowAndObject(t *testing.T) {
	ctx := context.Background()
	repo, objects, session, reply := renameFixture(t)
	const oldKey, newKey, otherKey = "test-workspace", "renamed-workspace", "rename-other"
	schema := sqliteSchema(t, repo)
	var userID string
	if err := repo.db.QueryRowContext(ctx, `SELECT id FROM auth_users ORDER BY id LIMIT 1`).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	keyed := []string{}
	for index, table := range workspacePurgeTables {
		if table.byID || table.table == "workspace_states" {
			continue
		}
		keyed = append(keyed, table.table)
		if workspaceRenameReadinessTable(table.table) {
			continue
		}
		for ownerIndex, owner := range []string{oldKey, otherKey} {
			if table.table == "workspace_metadata_records" && owner == oldKey {
				// The fixture already has canonical rows in its collection manifest.
				continue
			}
			insertSyntheticRow(t, repo, table.table, schema[table.table], "workspace_key", owner, userID, 7000+index*2+ownerIndex)
		}
	}
	// A chat job names its workspace in its payload.
	if _, err := repo.db.ExecContext(ctx, `UPDATE chat_jobs SET payload=? WHERE workspace_key=?`, []byte(`{"workspace":"`+oldKey+`","kind":"dm"}`), oldKey); err != nil {
		t.Fatal(err)
	}
	data, _ := repo.BootstrapFor(oldKey)
	workspace := data.Workspace
	workspace.URLKey = newKey
	if _, err := repo.UpdateWorkspace(ctx, oldKey, workspace); err != nil {
		t.Fatal(err)
	}
	for _, table := range keyed {
		if got := countWhere(t, repo, table, "workspace_key", oldKey); got != 0 {
			t.Errorf("%s keeps %d rows under the old key", table, got)
		}
		if workspaceRenameReadinessTable(table) {
			continue
		}
		if got := countWhere(t, repo, table, "workspace_key", newKey); got == 0 {
			t.Errorf("%s has no row under the new key", table)
		}
		if got := countWhere(t, repo, table, "workspace_key", otherKey); got == 0 {
			t.Errorf("%s lost another workspace's row", table)
		}
	}
	// The offloaded reply reads under the new key, from objects named after it.
	checkRenamedAgentReply(t, repo, newKey, session.ID, reply)
	for key := range objects.objects {
		if strings.HasPrefix(key, oldKey+"/") {
			t.Errorf("object %s is still named after the old key", key)
		}
	}
	// Credentials, references and JSON naming the workspace.
	for name, check := range map[string][2]string{
		"developer token":       {`SELECT COUNT(*) FROM webhook_signing_secrets WHERE ref=?`, "devtoken:" + newKey + ":client_rename"},
		"oauth refresh grant":   {`SELECT COUNT(*) FROM oauth_refresh_tokens WHERE token_hash='rt_rename' AND instr(data,?)>0`, `"workspaceKey":"` + newKey + `"`},
		"application agent job": {`SELECT COUNT(*) FROM application_agent_tasks WHERE id='task_rename' AND instr(data,?)>0`, `"workspaceKey":"` + newKey + `"`},
		"account state":         {`SELECT COUNT(*) FROM account_state WHERE last_workspace_key=?`, newKey},
		"chat job payload":      {`SELECT COUNT(*) FROM chat_jobs WHERE instr(payload,?)>0`, `"workspace":"` + newKey + `"`},
	} {
		var count int
		if err := repo.db.QueryRowContext(ctx, check[0], check[1]).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 1 {
			t.Errorf("%s: %d rows under the new key, want 1", name, count)
		}
	}
	if secret, err := repo.ReadConnectorSecret(ctx, credentialIDForTest(newKey, "provider", "integration_rename"), false); err != nil || string(secret) != `{"token":"provider"}` {
		t.Errorf("provider credential under the new key: %q (%v)", secret, err)
	}
	if tokens, found, err := repo.IntegrationOAuthTokens(ctx, newKey, "integration_rename"); err != nil || !found || tokens.AccessToken != "glpat-rename" || tokens.RefreshToken != "gl-refresh-rename" {
		t.Errorf("integration OAuth tokens under the new key: found=%v err=%v", found, err)
	}
	if _, found, _ := repo.IntegrationOAuthTokens(ctx, oldKey, "integration_rename"); found {
		t.Error("integration OAuth tokens left under the old key")
	}
	var stale int
	if err := repo.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM connector_secrets WHERE id=?`, credentialIDForTest(oldKey, "provider", "integration_rename")).Scan(&stale); err != nil || stale != 0 {
		t.Errorf("credential under the old key: %d (%v)", stale, err)
	}
	// The old key is free: a new workspace can take it and starts empty.
	created, err := repo.CreateWorkspace(ctx, "Reused key", oldKey, "us")
	if err != nil {
		t.Fatalf("create a workspace with the previous key: %v", err)
	}
	if len(created.AgentSessions) != 0 {
		t.Fatalf("the new workspace shows %d conversations of the renamed one", len(created.AgentSessions))
	}
}

// A rename to a key that still holds rows (here: a deleted workspace's that
// were never purged) is refused, so they do not appear in this workspace.
func TestWorkspaceRenameRefusesAKeyThatStillHoldsRows(t *testing.T) {
	ctx := context.Background()
	repo, err := OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	schema := sqliteSchema(t, repo)
	insertSyntheticRow(t, repo, "loop_run_records", schema["loop_run_records"], "workspace_key", "left-behind", "", 1)
	data, _ := repo.BootstrapFor("test-workspace")
	workspace := data.Workspace
	workspace.URLKey = "left-behind"
	if _, err := repo.UpdateWorkspace(ctx, "test-workspace", workspace); err != ErrWorkspaceKeyTaken {
		t.Fatalf("rename onto a key with rows: %v, want ErrWorkspaceKeyTaken", err)
	}
	if _, err := repo.CreateWorkspace(ctx, "Left behind", "left-behind", "us"); err != ErrWorkspaceKeyTaken {
		t.Fatalf("create on a key with rows: %v, want ErrWorkspaceKeyTaken", err)
	}
	if _, ok := repo.BootstrapFor("test-workspace"); !ok {
		t.Fatal("the refused rename changed the catalog")
	}
}

// Renaming back to the original key brings everything back with it.
func TestWorkspaceRenameRoundTrip(t *testing.T) {
	ctx := context.Background()
	repo, _, session, reply := renameFixture(t)
	data, _ := repo.BootstrapFor("test-workspace")
	for _, step := range [][2]string{{"test-workspace", "round-trip"}, {"round-trip", "test-workspace"}} {
		workspace := data.Workspace
		workspace.URLKey = step[1]
		updated, err := repo.UpdateWorkspace(ctx, step[0], workspace)
		if err != nil {
			t.Fatalf("rename %s → %s: %v", step[0], step[1], err)
		}
		data = updated
	}
	checkRenamedAgentReply(t, repo, "test-workspace", session.ID, reply)
	var leftover int
	if err := repo.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM metadata_blobs WHERE workspace_key='round-trip'`).Scan(&leftover); err != nil || leftover != 0 {
		t.Fatalf("bodies left under the intermediate key: %d (%v)", leftover, err)
	}
	raw, _ := json.Marshal(data.Workspace)
	if !strings.Contains(string(raw), `"urlKey":"test-workspace"`) {
		t.Fatalf("workspace after the round trip: %s", raw)
	}
}

func checkRenamedAgentReply(t *testing.T, repo *SQLiteStore, workspace, sessionID, reply string) {
	t.Helper()
	var raw []byte
	if err := repo.db.QueryRowContext(t.Context(), `SELECT data FROM workspace_metadata_records
		WHERE workspace_key=? AND field='agentSessions' AND record_key=?`, workspace, sessionID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var session domain.AgentSession
	if err := json.Unmarshal(raw, &session); err != nil {
		t.Fatal(err)
	}
	full, err := repo.LoadAgentSessionBodies(t.Context(), workspace, session)
	if err != nil || len(full.Messages) != 2 || full.Messages[1].Content != reply {
		t.Fatalf("offloaded reply missing after workspace rename: %v", err)
	}
}

func TestWorkspaceUpdateRetryStartsFromOriginalTeam(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, next := WithColdWork(t.Context(), "workspace fixture"), f.data.Workspace
	ws := next.URLKey
	view, release, _, err := f.coldAccessorViewKept(ctx, "workspace fixture", ws, nil, false, false)
	if err != nil || view == nil {
		t.Fatalf("workspace view: %v", err)
	}
	defer release()
	original := f.data.Teams[0]
	put := func(team domain.Team) {
		t.Helper()
		tx := beginFenceTx(t, f.SQLiteStore)
		journalScalePut(t, tx, ws, "teams", team.ID, team)
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	peer := original
	peer.Color = "#123456"
	put(peer)
	// Roll back the first merge. The peer then restores the original color
	// before the next attempt takes its first lock.
	rolledBack, restored := false, false
	prior := f.db.commitHooks.Swap(&commitHooks{beforeCommit: func(tx *sqlTx) {
		if !rolledBack {
			rolledBack = true
			tx.writeErr = ErrConcurrentWrite
		}
	}})
	defer f.db.commitHooks.Store(prior)
	ctx = WithSQLStatementObserver(ctx, func(q string) {
		if rolledBack && !restored && q == "SELECT workspace_id FROM workspace_states WHERE workspace_key=?"+view.lockClause() {
			restored = true
			put(original)
		}
	})
	next.Name += " renamed"
	got, err := view.updateWorkspace(ctx, ws, next)
	if err != nil || !restored || len(got.Teams) != 1 || got.Teams[0].Color != original.Color || got.Teams[0].Name != next.Name {
		t.Fatalf("restored=%t teams=%v err=%v", restored, got.Teams, err)
	}
}

func TestWorkspaceRenameRetryDropsRetiredBlob(t *testing.T) {
	config := journalScaleDatabaseConfig(t)
	objects := &memoryObjects{objects: map[string][]byte{}}
	config.ContentStore = objects
	f := openJournalScaleDatabase(t, config)
	ctx := t.Context()
	old, next := f.data.Workspace.URLKey+"-old", f.data.Workspace.URLKey+"-new"
	move := &workspaceKeyMove{WorkspaceKeyMove: WorkspaceKeyMove{OldKey: old, NewKey: next},
		plans: []workspaceKeyTablePlan{{table: "metadata_blobs"}}, copied: map[string]bool{}}
	defer func() {
		if _, err := f.db.ExecContext(ctx, "DELETE FROM metadata_blobs WHERE workspace_key IN (?,?)", old, next); err != nil {
			t.Error(err)
		}
	}()
	for _, key := range []string{"live", "retired"} {
		if _, err := objects.Put(ctx, offloadedObjectKey(old, key), strings.NewReader(key), "application/gzip"); err != nil {
			t.Fatal(err)
		}
		if _, err := f.db.ExecContext(ctx, "INSERT INTO metadata_blobs(workspace_key,blob_key,size,created_at) VALUES(?,?,?,0)", old, key, len(key)); err != nil {
			t.Fatal(err)
		}
	}
	first := beginFenceTx(t, f.SQLiteStore)
	if _, err := f.applyWorkspaceKeyMove(ctx, first, move); err != nil {
		t.Fatal(err)
	}
	if err := first.Rollback(); err != nil || objects.objects[offloadedObjectKey(next, "retired")] == nil {
		t.Fatalf("expected a copied object after rollback: %v", err)
	}
	if _, err := f.db.ExecContext(ctx, "DELETE FROM metadata_blobs WHERE workspace_key=? AND blob_key='retired'", old); err != nil {
		t.Fatal(err)
	}
	second := beginFenceTx(t, f.SQLiteStore)
	if _, err := f.applyWorkspaceKeyMove(ctx, second, move); err != nil {
		t.Fatal(err)
	}
	if err := commitWorkspaceKeyMove(ctx, second, move); err != nil {
		t.Fatal(err)
	}
	f.finishWorkspaceKeyMove(ctx, move, true)
	if objects.objects[offloadedObjectKey(next, "retired")] != nil || string(objects.objects[offloadedObjectKey(next, "live")]) != "live" {
		t.Error("destination objects differ from the committed rows")
	}
}

func TestWorkspaceKeyFieldCounters(t *testing.T) {
	for _, action := range []string{"create", "rename"} {
		t.Run(action, func(t *testing.T) {
			f := journalScaleDatabase(t)
			ctx := WithColdWork(ContextWithActor(t.Context(), f.data.Viewer), "workspace fixture")
			old := f.data.Workspace
			next := old
			next.URLKey += "-reuse"
			key := next.URLKey
			if _, err := f.db.ExecContext(ctx, "INSERT INTO metadata_field_versions(workspace_key,field,version) VALUES(?,?,?)", key, "teams", 9000); err != nil {
				t.Fatal(err)
			}
			defer func() {
				if _, err := f.db.ExecContext(ctx, "DELETE FROM metadata_field_versions WHERE workspace_key=?", key); err != nil {
					t.Error(err)
				}
			}()
			if action == "create" {
				if _, err := f.CreateWorkspace(ctx, "Reuse", key, "us"); err != nil {
					t.Fatal(err)
				}
				defer func() {
					if err := f.DeleteWorkspace(ctx, key); err != nil {
						t.Error(err)
					}
				}()
			} else {
				if _, err := f.UpdateWorkspace(ctx, old.URLKey, next); err != nil {
					t.Fatal(err)
				}
				defer func() {
					if _, err := f.UpdateWorkspace(ctx, key, old); err != nil {
						t.Error(err)
					}
				}()
			}
			var counter int64
			if err := f.db.QueryRowContext(ctx, "SELECT version FROM metadata_field_versions WHERE workspace_key=? AND field='teams'", key).Scan(&counter); err != nil || counter < 9000 {
				t.Fatalf("counter %d: %v", counter, err)
			}
		})
	}
}

func TestWorkspaceAdoptionActivityParameters(t *testing.T) {
	// Generate IDs in memory. Observe each dialect's bindings before the
	// update reaches the driver, without storing any activities.
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	repo := &SQLiteStore{db: &sqlDatabase{DB: db, dialect: "sqlite"}}
	tx := beginFenceTx(t, repo)
	if _, err := tx.ExecContext(t.Context(), `CREATE TEMP VIEW workspace_content_records AS
		WITH RECURSIVE ids(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM ids WHERE n<65536)
		SELECT 'old' AS workspace_key, 'activity' AS kind, CAST(n AS TEXT) AS id FROM ids`); err != nil {
		t.Fatal(err)
	}
	for dialect, want := range map[string]int{"sqlite": 3, "postgres": 3, "mysql": 2} {
		repo.dialect = dialect
		ctx, cancel := context.WithCancel(t.Context())
		params := 0
		ctx = WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
			if strings.HasPrefix(q, "UPDATE workspace_content_records SET workspace_key=") {
				params = len(args)
				cancel()
			}
		})
		_, err := repo.moveWorkspaceKeyRows(ctx, tx, []workspaceKeyTablePlan{{table: "workspace_content_records"}}, "old", "new", true)
		cancel()
		if params != want {
			t.Errorf("%s: activity update bound %d parameters, want %d, err=%v", dialect, params, want, err)
		}
	}
}
