package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"

	"golang.org/x/crypto/bcrypt"
)

type scaleFixture struct {
	*SQLiteStore
	data domain.Bootstrap
}

func journalScaleDatabase(t *testing.T) scaleFixture {
	t.Helper()
	return openJournalScaleDatabase(t, journalScaleDatabaseConfig(t))
}

func journalScaleDatabaseConfig(t *testing.T) DatabaseConfig {
	t.Helper()
	driver, databaseURL := os.Getenv("FLOW_TEST_DATABASE_DRIVER"), os.Getenv("FLOW_TEST_DATABASE_URL")
	if (driver == "") != (databaseURL == "") {
		t.Fatal("P09 requires both FLOW_TEST_DATABASE_DRIVER and FLOW_TEST_DATABASE_URL")
	}
	config := DatabaseConfig{Driver: driver, URL: databaseURL, MaxOpenConns: 4}
	if driver == "" {
		config.Driver, config.Path = "sqlite", filepath.Join(t.TempDir(), "p09.db")
	} else if driver == "sqlite" {
		config.Path = databaseURL
	}
	return config
}

func openJournalScaleDatabase(t *testing.T, config DatabaseConfig) scaleFixture {
	t.Helper()
	repo, err := OpenDatabaseContext(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	return seedJournalScaleDatabase(t, repo)
}

// Only the fixed test password's full-cost derivation is process-wide.
var journalOwnerHash = sync.OnceValues(func() (string, error) {
	hash, err := bcrypt.GenerateFromPassword([]byte("p09-fixture-password"), bcrypt.DefaultCost)
	return string(hash), err
})

func registerJournalOwner(ctx context.Context, repo *SQLiteStore) (domain.User, string, error) {
	const name = "P09 owner"
	email := normalizeEmail(idgen.New("scale-p09-") + "@example.test")
	if err := checkTextFields(textField{"name", name, domain.UserNameMaxLength}, textField{"email", email, domain.EmailMaxLength}); err != nil {
		return domain.User{}, "", err
	}
	hash, err := journalOwnerHash()
	if err != nil {
		return domain.User{}, "", err
	}
	user := domain.User{ID: idgen.New("usr_"), Name: name, DisplayName: name, Email: email, Active: true}
	now := formatStoredTime(time.Now().UTC())
	if _, err := repo.db.ExecContext(ctx, `INSERT INTO auth_users(id,email,name,display_name,password_hash,active,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?)`,
		user.ID, user.Email, user.Name, user.DisplayName, hash, 1, now, now); err != nil {
		return domain.User{}, "", err
	}
	token, err := repo.createAuthToken(ctx, user.ID, "verify", 24*time.Hour)
	return user, token, err
}

func seedJournalScaleDatabase(t *testing.T, repo *SQLiteStore) scaleFixture {
	t.Helper()
	t.Cleanup(func() { _ = repo.Close() })
	user, token, err := registerJournalOwner(t.Context(), repo)
	if err != nil {
		t.Fatal(err)
	}
	workspace := ""
	t.Cleanup(func() {
		if workspace != "" {
			// Large fixtures, including 300,000 release links, purge many
			// batches under -race. Give account cleanup its own deadline.
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
			err := repo.DeleteWorkspace(ctx, workspace)
			cancel()
			if err != nil {
				t.Errorf("clean up owned workspace: %v", err)
			}
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := repo.EraseAccount(ctx, user.ID); err != nil {
			t.Errorf("clean up owned account: %v", err)
		}
	})
	if err := repo.VerifyEmail(t.Context(), token); err != nil {
		t.Fatal(err)
	}
	user.EmailVerified = true
	data, err := repo.CreateWorkspace(ContextWithActor(t.Context(), user), "P09 isolated", idgen.New("scale-p09-"), "us")
	if err != nil {
		t.Fatal(err)
	}
	workspace = data.Workspace.URLKey
	return scaleFixture{repo, data}
}

func TestJournalFixtureOwnerIsolation(t *testing.T) {
	config := journalScaleDatabaseConfig(t)
	first := openJournalScaleDatabase(t, config)
	owner := first.data.Viewer
	var other domain.User
	t.Run("second", func(t *testing.T) {
		second := openJournalScaleDatabase(t, config)
		other = second.data.Viewer
		if owner.ID == other.ID || owner.Email == other.Email || first.data.Workspace.ID == second.data.Workspace.ID {
			t.Fatal("fixtures share an identity or workspace")
		}
		var matches int
		if err := first.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM auth_users a JOIN auth_users b ON a.password_hash=b.password_hash WHERE a.id=? AND b.id=?`, owner.ID, other.ID).Scan(&matches); err != nil || matches != 1 {
			t.Fatalf("expected one shared fixture password derivation, matches=%d err=%v", matches, err)
		}
		for _, user := range []domain.User{owner, other} {
			var used int
			if err := first.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM auth_tokens WHERE user_id=? AND kind='verify' AND used_at IS NOT NULL`, user.ID).Scan(&used); err != nil || used != 1 {
				t.Fatalf("owner verification count=%d err=%v", used, err)
			}
			if session, _, err := first.Login(t.Context(), user.Email, "p09-fixture-password"); err != nil || session.User.ID != user.ID {
				t.Fatalf("owner login: %v", err)
			}
		}
	})
	if other.ID == "" {
		return
	}
	if _, _, err := first.Login(t.Context(), other.Email, "p09-fixture-password"); !errors.Is(err, ErrAuthInvalid) {
		t.Fatalf("removed owner login: %v", err)
	}
	if session, _, err := first.Login(t.Context(), owner.Email, "p09-fixture-password"); err != nil || session.User.ID != owner.ID {
		t.Fatalf("remaining owner login: %v", err)
	}
}

func scaleHead(t *testing.T, f scaleFixture) string {
	t.Helper()
	head, err := f.RecordJournalHead(t.Context(), f.data.Workspace.ID)
	if err != nil {
		t.Fatal(err)
	}
	return head
}

func journalScalePut(t *testing.T, tx *sqlTx, workspace, kind, id string, value any) {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(t.Context(), `INSERT INTO workspace_metadata_records(workspace_key,field,record_key,collection_order,data) VALUES(?,?,?,0,?) ON CONFLICT(workspace_key,field,record_key) DO UPDATE SET data=excluded.data`, workspace, kind, id, raw); err != nil {
		t.Fatal(err)
	}
}

func scaleEvent(t *testing.T, f scaleFixture, tx *sqlTx, payload []byte) string {
	t.Helper()
	id := idgen.New("p09-event-")
	if _, err := insertDomainEvent(t.Context(), tx, domainEventRow{ID: id, Type: "project.updated", WorkspaceKey: f.data.Workspace.URLKey, WorkspaceID: f.data.Workspace.ID, AggregateID: "p09-project", Payload: payload, CreatedAt: time.Now().UTC().Format(time.RFC3339Nano)}); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestScaleTransactionalJournal(t *testing.T) {
	f := journalScaleDatabase(t)
	workspace := f.data.Workspace.URLKey
	after := scaleHead(t, f)
	tx, err := f.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	project := domain.Project{ID: "p09-project", Name: "First", Description: "private full body"}
	raw, _ := json.Marshal(project)
	if err := writeMetadataRecordRow(t.Context(), tx, workspace, metadataRecordKey{"projects", project.ID}, metadataRecord{data: raw}, nil); err != nil {
		t.Fatal(err)
	}
	// The separate team/bulk helper must share the same journal.
	if err := writeMetadataRecordUpserts(t.Context(), tx, workspace, []metadataRecordChange{{field: "teamSettings", key: "p09-team", raw: json.RawMessage(`{"teamId":"p09-team","timezone":"UTC"}`)}}); err != nil {
		t.Fatal(err)
	}
	payload := []byte(`{"name":"First","legacy":null}`)
	event := scaleEvent(t, f, tx, payload)
	second := scaleEvent(t, f, tx, []byte(`{"second":true}`))
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	page, err := f.ReadCommittedChanges(t.Context(), f.data.Workspace.ID, after, 100, 256<<10)
	if err != nil || len(page.Transactions) != 1 || page.ResyncRequired || page.HasMore {
		t.Fatalf("transaction page: %+v %v", page, err)
	}
	change := page.Transactions[0]
	secondCursor, cursorErr := f.RecordJournalEventSeq(t.Context(), second)
	if cursorErr != nil || len(change.Records) != 2 || change.Seq != secondCursor || page.Next != change.Seq || change.AuthzEpoch != page.AuthzEpoch {
		t.Fatalf("journal contract: %+v", page)
	}
	encoded, _ := json.Marshal(change)
	if len(encoded) > 2048 || bytes.Contains(encoded, []byte("private full body")) {
		t.Fatalf("journal copied full row or exceeded small-write budget: %d bytes", len(encoded))
	}
	var canonical, eventRaw, summary []byte
	if err := f.db.QueryRowContext(t.Context(), `SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND record_key=?`, workspace, project.ID).Scan(&canonical); err != nil {
		t.Fatal(err)
	}
	if err := f.db.QueryRowContext(t.Context(), `SELECT payload FROM domain_events WHERE id=?`, event).Scan(&eventRaw); err != nil {
		t.Fatal(err)
	}
	if err := f.db.QueryRowContext(t.Context(), `SELECT summary FROM metadata_catalog WHERE workspace_key=? AND field='projects' AND record_key=?`, workspace, project.ID).Scan(&summary); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(canonical, raw) || !bytes.Equal(payload, eventRaw) || bytes.Contains(summary, []byte("private full body")) || !bytes.Contains(summary, []byte("First")) {
		t.Fatal("canonical/event payload changed or summary is not bounded")
	}
	t.Logf("small_write_journal_bytes=%d records=%d", len(encoded), len(change.Records))
}

func TestScaleRollbackIsAtomic(t *testing.T) {
	f := journalScaleDatabase(t)
	workspace := f.data.Workspace.URLKey
	after := scaleHead(t, f)
	epoch, err := f.AuthzEpoch(t.Context(), f.data.Workspace.ID)
	if err != nil {
		t.Fatal(err)
	}
	injected := errors.New("p09 precommit fault")
	hook := recordJournalCommitHook(func(context.Context, *sqlTx, string, []RecordDelta) error { return injected })
	f.db.journalCommitHook.Store(&hook)
	t.Cleanup(func() { f.db.journalCommitHook.Store(nil) })
	tx, err := f.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	journalScalePut(t, tx, workspace, "projects", "p09-rollback", domain.Project{ID: "p09-rollback", Name: "Must vanish"})
	event := scaleEvent(t, f, tx, []byte(`{}`))
	if err := tx.Commit(); !errors.Is(err, injected) {
		t.Fatalf("injected failure = %v", err)
	}
	f.db.journalCommitHook.Store(nil)
	for _, table := range []string{"workspace_metadata_records", "metadata_catalog", "record_versions"} {
		var n int
		if err := f.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM `+table+` WHERE workspace_key=? AND field='projects' AND record_key='p09-rollback'`, workspace).Scan(&n); err != nil || n != 0 {
			t.Fatalf("%s survived rollback: %d %v", table, n, err)
		}
	}
	var events int
	if err := f.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM domain_events WHERE id=?`, event).Scan(&events); err != nil || events != 0 {
		t.Fatalf("event survived rollback: %d %v", events, err)
	}
	got, err := f.AuthzEpoch(t.Context(), f.data.Workspace.ID)
	if err != nil || got != epoch || scaleHead(t, f) != after {
		t.Fatalf("epoch/head survived rollback: %s -> %s: %v", epoch, got, err)
	}
}

func TestScaleDirectSQLVersionsAndTombstones(t *testing.T) {
	f := journalScaleDatabase(t)
	workspace := f.data.Workspace.URLKey
	after := scaleHead(t, f)
	key := RecordKey{"projects", "p09-recreate"}
	for index, query := range []string{
		`INSERT INTO workspace_metadata_records(workspace_key,field,record_key,collection_order,data) VALUES(?,'projects','p09-recreate',0,'{"id":"p09-recreate","name":"one"}')`,
		`DELETE FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND record_key='p09-recreate'`,
		`INSERT INTO workspace_metadata_records(workspace_key,field,record_key,collection_order,data) VALUES(?,'projects','p09-recreate',0,'{"id":"p09-recreate","name":"three"}')`,
	} {
		if _, err := f.db.ExecContext(t.Context(), query, workspace); err != nil {
			t.Fatal(err)
		}
		version, deleted, err := f.RecordVersion(t.Context(), workspace, key)
		if err != nil || version != strconv.Itoa(index+1) || deleted != (index == 1) {
			t.Fatalf("version %d: %s %t %v", index, version, deleted, err)
		}
		page, err := f.ReadCommittedChanges(t.Context(), f.data.Workspace.ID, after, 1, 1024)
		if err != nil || len(page.Transactions) != 1 || len(page.Transactions[0].Records) != 1 || page.Transactions[0].Records[0].Deleted != deleted {
			t.Fatalf("direct SQL journal: %+v %v", page, err)
		}
		after = page.Next
	}
	if version, _, err := f.RecordVersion(t.Context(), workspace+"-other", key); err != nil || version != "" {
		t.Fatalf("cross-workspace version leaked: %s %v", version, err)
	}
}

func TestScaleOldWritersFailCoverageAndRevokeAccess(t *testing.T) {
	f := journalScaleDatabase(t)
	access, err := f.ResolveAccess(t.Context(), f.data.Workspace.URLKey, f.data.Viewer.ID, nil)
	if err != nil || strings.HasPrefix(access.AuthzEpoch, "p03:") {
		t.Fatalf("authoritative epoch missing: %+v %v", access, err)
	}
	after := scaleHead(t, f)
	// Bypass sqlDatabase exactly as an old replica or direct SQL tool does.
	if _, err := f.db.DB.ExecContext(t.Context(), rewriteSQL(`UPDATE workspace_memberships SET role='member' WHERE workspace_id=? AND user_id=?`, f.dialect), f.data.Workspace.ID, f.data.Viewer.ID); err != nil {
		t.Fatal(err)
	}
	if f.RecordJournalCapture() == RecordJournalCaptureApplication {
		// No trigger sees SQL outside the application. The documented
		// step after such a change schedules the same resync.
		if count, err := f.ScheduleRecordJournalResync(t.Context(), f.data.Workspace.URLKey); err != nil || count != 1 {
			t.Fatalf("schedule resync: %d %v", count, err)
		}
	}
	for _, batch := range []string{"queued", "replay"} {
		t.Run(batch, func(t *testing.T) {
			if err := f.ValidateAccess(t.Context(), access); !errors.Is(err, ErrAuthForbidden) {
				t.Fatalf("old writer did not invalidate access: %v", err)
			}
		})
	}
	page, err := f.ReadCommittedChanges(t.Context(), f.data.Workspace.ID, after, 100, 4096)
	if !errors.Is(err, ErrRecordJournalCoverage) || !page.ResyncRequired || len(page.Transactions) != 0 {
		t.Fatalf("uncovered writer silently served: %+v %v", page, err)
	}
	remaining, err := f.RepairRecordJournal(t.Context(), f.data.Workspace.ID)
	if err != nil || remaining {
		t.Fatalf("bounded old-writer repair: remaining=%t %v", remaining, err)
	}
	page, err = f.ReadCommittedChanges(t.Context(), f.data.Workspace.ID, after, 100, 4096)
	if err != nil || len(page.Transactions) != 1 || len(page.Transactions[0].Records) != 0 || !slices.Contains(page.Transactions[0].Invalidations, "workspace") {
		t.Fatalf("repair published partial records or failed recovery: %+v %v", page, err)
	}
}

func TestScaleAuthorizationWriters(t *testing.T) {
	f := journalScaleDatabase(t)
	workspace, workspaceID, user := f.data.Workspace.URLKey, f.data.Workspace.ID, f.data.Viewer.ID
	checkWrite := func(name string, advance bool, query string, args ...any) {
		t.Run(name, func(t *testing.T) {
			before, err := f.AuthzEpoch(t.Context(), workspaceID)
			if err != nil {
				t.Fatal(err)
			}
			after := scaleHead(t, f)
			if _, err := f.db.ExecContext(t.Context(), query, args...); err != nil {
				t.Fatal(err)
			}
			current, err := f.AuthzEpoch(t.Context(), workspaceID)
			if err != nil || (before != current) != advance {
				t.Fatalf("epoch %s -> %s, want advance=%t: %v", before, current, advance, err)
			}
			page, err := f.ReadCommittedChanges(t.Context(), workspaceID, after, 100, 4096)
			if err != nil || len(page.Transactions) != 1 || page.Transactions[0].AuthzEpoch != current {
				t.Fatalf("writer not journaled atomically: %+v %v", page, err)
			}
		})
	}
	// Enumerate ACL, key, membership and account writers. Use one identity
	// with its own workspace; never assume a seeded admin exists in CI.
	writes := []struct {
		name, query string
		args        []any
	}{
		{"workspace-role", `UPDATE workspace_memberships SET role='admin' WHERE workspace_id=? AND user_id=?`, []any{workspaceID, user}},
		{"workspace-status", `UPDATE workspace_memberships SET status='suspended' WHERE workspace_id=? AND user_id=?`, []any{workspaceID, user}},
		{"workspace-resume", `UPDATE workspace_memberships SET status='active' WHERE workspace_id=? AND user_id=?`, []any{workspaceID, user}},
		{"workspace-delete", `DELETE FROM workspace_memberships WHERE workspace_id=? AND user_id=?`, []any{workspaceID, user}},
		{"workspace-insert", `INSERT INTO workspace_memberships(workspace_id,user_id,role,status,joined_at,last_seen_at) VALUES(?,?,'admin','active','','')`, []any{workspaceID, user}},
		{"team-insert", `INSERT INTO team_memberships(workspace_id,team_id,user_id,role,joined_at) VALUES(?,'p09-private',?,'member','')`, []any{workspaceID, user}},
		{"team-role", `UPDATE team_memberships SET role='owner' WHERE workspace_id=? AND team_id='p09-private' AND user_id=?`, []any{workspaceID, user}},
		{"team-origin", `UPDATE team_memberships SET origin='scim' WHERE workspace_id=? AND team_id='p09-private' AND user_id=?`, []any{workspaceID, user}},
		{"team-delete", `DELETE FROM team_memberships WHERE workspace_id=? AND team_id='p09-private' AND user_id=?`, []any{workspaceID, user}},
		{"account-deactivate", `UPDATE auth_users SET active=0 WHERE id=?`, []any{user}},
		{"account-activate", `UPDATE auth_users SET active=1 WHERE id=?`, []any{user}},
		{"key-create", `INSERT INTO workspace_metadata_records(workspace_key,field,record_key,collection_order,data) VALUES(?,'apiKeys','p09-key',0,'{"id":"p09-key","scopes":["read"],"teamRestriction":"selected","teamIds":[]}')`, []any{workspace}},
		{"key-scope", `UPDATE workspace_metadata_records SET data='{"id":"p09-key","scopes":["read","write"],"teamRestriction":"selected","teamIds":["p09-private"]}' WHERE workspace_key=? AND field='apiKeys' AND record_key='p09-key'`, []any{workspace}},
		{"key-revoke", `UPDATE workspace_metadata_records SET data='{"id":"p09-key","revokedAt":"2026-11-11T00:00:00Z"}' WHERE workspace_key=? AND field='apiKeys' AND record_key='p09-key'`, []any{workspace}},
		{"key-delete", `DELETE FROM workspace_metadata_records WHERE workspace_key=? AND field='apiKeys' AND record_key='p09-key'`, []any{workspace}},
		{"issue-acl-insert", `INSERT INTO issue_permission_records(workspace_key,issue_id,subject_type,subject_id,role) VALUES(?,'p09-issue','user','guest','viewer')`, []any{workspace}},
		{"issue-acl-update", `UPDATE issue_permission_records SET role='editor' WHERE workspace_key=? AND issue_id='p09-issue'`, []any{workspace}},
		{"issue-acl-delete", `DELETE FROM issue_permission_records WHERE workspace_key=? AND issue_id='p09-issue'`, []any{workspace}},
	}
	for _, write := range writes {
		checkWrite(write.name, true, write.query, write.args...)
	}
	const insertDocument = `INSERT INTO workspace_metadata_records(workspace_key,field,record_key,collection_order,data) VALUES(?,'documents',?,0,?)`
	const document = `{"id":"p09-document","permissions":[{"subjectType":"user","subjectId":"guest","role":"viewer"}]}`
	checkWrite("document-first-insert", false, insertDocument, workspace, "p09-document", []byte(document))
	checkWrite("document-acl-update", true, `UPDATE workspace_metadata_records SET data='{"id":"p09-document","permissions":[]}' WHERE workspace_key=? AND field='documents' AND record_key='p09-document'`, workspace)
	checkWrite("document-delete", true, `DELETE FROM workspace_metadata_records WHERE workspace_key=? AND field='documents' AND record_key='p09-document'`, workspace)
	checkWrite("document-reinsert", true, insertDocument, workspace, "p09-document", []byte(document))

	var rootBytes []byte
	var root map[string]json.RawMessage
	if err := f.db.QueryRowContext(t.Context(), `SELECT data FROM workspace_states WHERE workspace_key=?`, workspace).Scan(&rootBytes); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(rootBytes, &root); err != nil {
		t.Fatal(err)
	}
	root["documents"] = json.RawMessage(`[{"id":"p09-inline-document","permissions":[]}]`)
	inline, err := json.Marshal(root)
	if err != nil {
		t.Fatal(err)
	}
	const updateRoot = `UPDATE workspace_states SET data=? WHERE workspace_key=?`
	checkWrite("document-inline-insert", true, updateRoot, inline, workspace)
	checkWrite("document-split-over-inline", true, insertDocument, workspace, "p09-inline-document",
		[]byte(`{"id":"p09-inline-document","permissions":[{"subjectType":"user","subjectId":"guest","role":"viewer"}]}`))
	checkWrite("document-inline-remove", true, updateRoot, rootBytes, workspace)

	before, _ := f.AuthzEpoch(t.Context(), workspaceID)
	if _, err := f.db.ExecContext(t.Context(), `UPDATE workspace_memberships SET last_seen_at=? WHERE workspace_id=? AND user_id=?`, time.Now().UTC().Format(time.RFC3339Nano), workspaceID, user); err != nil {
		t.Fatal(err)
	}
	if after, _ := f.AuthzEpoch(t.Context(), workspaceID); before != after {
		t.Fatal("activity telemetry changed authorization")
	}
}

func TestScalePulseCursorKeepsAuthorization(t *testing.T) {
	f := journalScaleDatabase(t)
	workspace, id := f.data.Workspace.URLKey, f.data.Workspace.ID
	epoch, err := f.AuthzEpoch(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{
		`INSERT INTO workspace_metadata_records(workspace_key,field,record_key,collection_order,data) VALUES(?,'settings','pulseDeliveryCursors',0,'{}')`,
		`UPDATE workspace_metadata_records SET data='{"user":"2026-11-23T06:00:00Z"}' WHERE workspace_key=? AND field='settings' AND record_key='pulseDeliveryCursors'`,
		`DELETE FROM workspace_metadata_records WHERE workspace_key=? AND field='settings' AND record_key='pulseDeliveryCursors'`,
	} {
		head := scaleHead(t, f)
		if _, err := f.db.ExecContext(t.Context(), query, workspace); err != nil {
			t.Fatal(err)
		}
		page, err := f.ReadCommittedChanges(t.Context(), id, head, 100, 4096)
		if err != nil || page.AuthzEpoch != epoch || len(page.Transactions) != 1 {
			t.Fatalf("cursor changed authorization or was not journaled: %+v %v", page, err)
		}
		records := page.Transactions[0].Records
		if len(records) != 1 || records[0].Key != (RecordKey{Kind: "settings", ID: "pulseDeliveryCursors"}) {
			t.Fatalf("unexpected cursor records: %+v", records)
		}
	}
}

func TestScaleBoundedTransactions(t *testing.T) {
	f := journalScaleDatabase(t)
	observed := 0
	f.setRecordJournalCommitHook(func(_ context.Context, _ *sqlTx, _ string, records []RecordDelta) error {
		observed += len(records)
		return nil
	})
	t.Cleanup(func() { f.setRecordJournalCommitHook(nil) })
	after := scaleHead(t, f)
	tx, err := f.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for i := range 700 {
		journalScalePut(t, tx, f.data.Workspace.URLKey, "projects", fmt.Sprintf("p09-bulk-%04d", i), domain.Project{ID: fmt.Sprintf("p09-bulk-%04d", i), Name: strings.Repeat("title", 20)})
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	f.setRecordJournalCommitHook(nil)
	if observed != 700 {
		t.Fatalf("commit participant missed bulk records: %d", observed)
	}
	page, err := f.ReadCommittedChanges(t.Context(), f.data.Workspace.ID, after, 100, 1024)
	if err != nil || len(page.Transactions) != 1 || len(page.Transactions[0].Records) != 0 || !slices.Contains(page.Transactions[0].Invalidations, "workspace") || page.HasMore {
		t.Fatalf("oversized transaction was split or unbounded: %+v %v", page, err)
	}
	raw, _ := json.Marshal(page)
	if len(raw) > 1024 {
		t.Fatalf("bounded page = %d bytes", len(raw))
	}
}

func TestScaleJournalPersistsPolicyWriteAndCursor(t *testing.T) {
	f := journalScaleDatabase(t)
	after := scaleHead(t, f)
	beforeEpoch, err := f.AuthzEpoch(t.Context(), f.data.Workspace.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(t.Context(), `UPDATE workspace_memberships SET role='admin' WHERE workspace_id=? AND user_id=?`, f.data.Workspace.ID, f.data.Viewer.ID); err != nil {
		t.Fatal(err)
	}
	page, err := f.ReadCommittedChanges(t.Context(), f.data.Workspace.ID, after, 100, 4096)
	if err != nil || page.HasMore || page.ResyncRequired || len(page.Transactions) != 1 || page.Next == after ||
		page.AuthzEpoch == beforeEpoch || page.Transactions[0].AuthzEpoch != page.AuthzEpoch || page.Transactions[0].Seq != page.Next {
		t.Fatalf("membership policy write did not publish exactly once: %+v, %v", page, err)
	}
	var role string
	if err := f.db.QueryRowContext(t.Context(), `SELECT role FROM workspace_memberships WHERE workspace_id=? AND user_id=?`, f.data.Workspace.ID, f.data.Viewer.ID).Scan(&role); err != nil || role != "admin" {
		t.Fatalf("persisted membership role = %q, %v", role, err)
	}
}

func TestScaleCommitBeforeNotificationRecovery(t *testing.T) {
	f := journalScaleDatabase(t)
	after := scaleHead(t, f)
	// Simulate losing the writer after durable commit, before sequencing and
	// notification. The reader's existing stale-sequencing rescue must finish it.
	f.db.commitHooks.Store(&commitHooks{afterCommit: func(tx *sqlTx) { tx.sequencing = nil }})
	t.Cleanup(func() { f.db.commitHooks.Store(nil) })
	tx, err := f.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	journalScalePut(t, tx, f.data.Workspace.URLKey, "projects", "p09-recover", domain.Project{ID: "p09-recover", Name: "Durable"})
	event := scaleEvent(t, f, tx, []byte(`{"name":"Durable"}`))
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	f.db.commitHooks.Store(nil)
	if _, err := f.db.ExecContext(t.Context(), `UPDATE domain_event_sequencing SET created_ms=0 WHERE workspace_id=?`, f.data.Workspace.ID); err != nil {
		t.Fatal(err)
	}
	page, err := f.ReadCommittedChanges(t.Context(), f.data.Workspace.ID, after, 100, 4096)
	if err != nil || len(page.Transactions) != 1 || f.DomainEventSeq(t.Context(), event) == 0 {
		t.Fatalf("committed journal not recoverable: %+v %v", page, err)
	}
}

func TestScaleLegacySequencesRemainGapFree(t *testing.T) {
	f := journalScaleDatabase(t)
	legacy, err := f.WorkspaceChangeHead(t.Context(), f.data.Workspace.URLKey)
	if err != nil {
		t.Fatal(err)
	}
	after := scaleHead(t, f)
	if _, err := f.db.ExecContext(t.Context(), `UPDATE workspace_memberships SET role='admin' WHERE workspace_id=? AND user_id=?`, f.data.Workspace.ID, f.data.Viewer.ID); err != nil {
		t.Fatal(err)
	}
	current, err := f.WorkspaceChangeHead(t.Context(), f.data.Workspace.URLKey)
	if err != nil || current != legacy {
		t.Fatalf("journal-only write changed legacy head: %d -> %d %v", legacy, current, err)
	}
	tx, err := f.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	event := scaleEvent(t, f, tx, []byte(`{"name":"Existing payload"}`))
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if seq := f.DomainEventSeq(t.Context(), event); seq != legacy+1 {
		t.Fatalf("legacy event sequence has a gap: got %d after %d", seq, legacy)
	}
	page, err := f.ReadCommittedChanges(t.Context(), f.data.Workspace.ID, after, 100, 4096)
	if err != nil || len(page.Transactions) != 2 {
		t.Fatalf("journal stream lost an eventless transaction: %+v %v", page, err)
	}
	if !slices.Contains(page.Transactions[1].Invalidations, "workspace") {
		t.Fatal("event-only side effects were acknowledged as an empty change")
	}
	var raw []byte
	if err := f.db.QueryRowContext(t.Context(), "SELECT payload FROM record_journal WHERE workspace_id=? AND seq=?", f.data.Workspace.ID, page.Transactions[1].Seq).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var change CommittedChange
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&change); err != nil || !slices.Contains(change.Invalidations, "workspace") {
		t.Fatalf("stored workspace invalidation: %v, %v", change.Invalidations, err)
	}
}

func TestScaleOrderedPagesAndRetention(t *testing.T) {
	f := journalScaleDatabase(t)
	workspace := f.data.Workspace.URLKey
	after := scaleHead(t, f)
	for i := range 3 {
		tx, err := f.db.BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		journalScalePut(t, tx, workspace, "projects", "p09-versioned", domain.Project{ID: "p09-versioned", Name: fmt.Sprintf("Version %d", i)})
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	batch, err := f.ReadCanonicalRecords(t.Context(), workspace, []RecordKey{{"projects", "p09-versioned"}}, "detail")
	if err != nil || len(batch.Items) != 1 || batch.Items[0].Version != "3" {
		t.Fatalf("canonical page has no ordered version: %+v %v", batch, err)
	}
	for {
		progress, err := f.BackfillMetadataCatalog(t.Context(), workspace, "projects")
		if err != nil {
			t.Fatal(err)
		}
		if progress.Complete {
			break
		}
	}
	page, err := f.ReadMetadataCatalogPage(t.Context(), workspace, PageRequest{Kind: "projects"})
	if err != nil || len(page.Items) != 1 || page.Items[0].Version != "3" {
		t.Fatalf("catalog page has no ordered version: %+v %v", page, err)
	}
	if n, err := f.PruneRecordJournal(t.Context(), f.data.Workspace.ID, time.Now().Add(time.Hour), 1024); err != nil || n == 0 || n > 128 {
		t.Fatalf("bounded journal retention: %d %v", n, err)
	}
	changes, err := f.ReadCommittedChanges(t.Context(), f.data.Workspace.ID, after, 100, 4096)
	if err != nil || !changes.ResyncRequired || len(changes.Transactions) != 0 {
		t.Fatalf("expired journal cursor accepted: %+v %v", changes, err)
	}
	version, deleted, err := f.RecordVersion(t.Context(), workspace, RecordKey{"projects", "p09-versioned"})
	if err != nil || version != "3" || deleted {
		t.Fatalf("journal pruning removed version state: %s %t %v", version, deleted, err)
	}
}

func TestScaleUsageTelemetryDoesNotRevoke(t *testing.T) {
	f := journalScaleDatabase(t)
	tx, err := f.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	journalScalePut(t, tx, f.data.Workspace.URLKey, "apiKeys", "p09-use", domain.APIKey{ID: "p09-use", Scopes: []string{"read"}})
	journalScalePut(t, tx, f.data.Workspace.URLKey, "projects", "p09-use-project", domain.Project{ID: "p09-use-project", Name: "Still authorized"})
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	before, err := f.AuthzEpoch(t.Context(), f.data.Workspace.ID)
	if err != nil {
		t.Fatal(err)
	}
	access, err := f.ResolveAccess(t.Context(), f.data.Workspace.URLKey, f.data.Viewer.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.writeAPIKeyUse(t.Context(), apiKeyUse{workspace: f.data.Workspace.URLKey, keyID: "p09-use", at: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	after, err := f.AuthzEpoch(t.Context(), f.data.Workspace.ID)
	if err != nil || before != after {
		t.Fatalf("credential usage revoked policy: %s -> %s %v", before, after, err)
	}
	read, err := f.BeginResourceRead(t.Context(), access, "projects", "p09-use-project")
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	if !read.Allowed || len(read.Data.Projects) != 1 || read.Data.Projects[0].Name != "Still authorized" {
		t.Fatal("usage-only metadata revision changed the authorized project read")
	}
}

func TestScaleRepairStrandedJournal(t *testing.T) {
	config := journalScaleDatabaseConfig(t)
	f := openJournalScaleDatabase(t, config)
	workspaceID := f.data.Workspace.ID
	member, _, err := f.Register(t.Context(), "Repair member", idgen.New("repair-member-")+"@example.test", "p09-fixture-password")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := f.ErasePersonFromWorkspace(ctx, f.data.Workspace.URLKey, member.ID); err != nil {
			t.Errorf("remove repair member from workspace: %v", err)
			return
		}
		if err := f.EraseAccount(ctx, member.ID); err != nil {
			t.Errorf("clean up repair member: %v", err)
		}
	})
	if err := f.EnsureWorkspaceMembership(t.Context(), workspaceID, member.ID); err != nil {
		t.Fatal(err)
	}
	after := scaleHead(t, f)
	if _, err := f.db.ExecContext(t.Context(), `UPDATE workspace_memberships SET role='admin' WHERE workspace_id=? AND user_id=?`, workspaceID, member.ID); err != nil {
		t.Fatal(err)
	}
	epoch, err := f.AuthzEpoch(t.Context(), workspaceID)
	if err != nil {
		t.Fatal(err)
	}
	// An old sequencer discarded the journal marker, while the original
	// transaction and its event association remained durable.
	if _, err := f.db.ExecContext(t.Context(), `UPDATE record_journal SET seq=NULL WHERE workspace_id=? AND seq=(SELECT head FROM workspace_record_journal_heads WHERE workspace_id=?)`, workspaceID, workspaceID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.ReadCommittedChanges(t.Context(), workspaceID, after, 100, 4096); !errors.Is(err, ErrRecordJournalCoverage) {
		t.Fatalf("stranded journal silently skipped: %v", err)
	}
	status, err := f.RecordJournalCaptureStatus(t.Context())
	if err != nil || status.UncoveredWorkspaces != 1 {
		t.Fatalf("stranded journal was not reported: %+v %v", status, err)
	}
	for range 2 {
		reopened, err := OpenDatabaseContext(t.Context(), config)
		if err != nil {
			t.Fatal(err)
		}
		checkRepaired := func() {
			defer reopened.Close()
			status, err := reopened.RecordJournalCaptureStatus(t.Context())
			if err != nil || status.UncoveredWorkspaces != 0 {
				t.Fatalf("startup did not clear the stranded journal: %+v %v", status, err)
			}
			page, err := reopened.ReadCommittedChanges(t.Context(), workspaceID, after, 100, 4096)
			if err != nil || len(page.Transactions) != 1 || page.Next == after || page.HasMore || len(page.Transactions[0].Records) != 0 ||
				!slices.Equal(page.Transactions[0].Invalidations, []string{"workspace"}) || page.Transactions[0].AuthzEpoch != epoch {
				t.Fatalf("stranded journal did not become one complete invalidation: %+v %v", page, err)
			}
			var role string
			if err := reopened.db.QueryRowContext(t.Context(), `SELECT role FROM workspace_memberships WHERE workspace_id=? AND user_id=?`, workspaceID, member.ID).Scan(&role); err != nil || role != "admin" {
				t.Fatalf("persisted membership after repair = %q, %v", role, err)
			}
		}
		checkRepaired()
	}
}

func TestScaleContentKeysRetainParentScope(t *testing.T) {
	f := journalScaleDatabase(t)
	after := scaleHead(t, f)
	tx, err := f.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for _, pair := range [][2]string{{"p:a", "b"}, {"p", "a:b"}} {
		if err := writeContentRecord(t.Context(), tx, f.data.Workspace.URLKey, "comment", pair[0], domain.Comment{ID: pair[1], Body: "Full comment body"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	page, err := f.ReadCommittedChanges(t.Context(), f.data.Workspace.ID, after, 100, 4096)
	if err != nil || len(page.Transactions) != 1 || len(page.Transactions[0].Records) != 2 {
		t.Fatalf("content journal lost a scoped key: %+v %v", page, err)
	}
	keys := map[string]bool{}
	for _, record := range page.Transactions[0].Records {
		var pair []string
		if err := json.Unmarshal([]byte(record.Key.ID), &pair); err != nil || len(pair) != 2 || record.Key.Kind != "comments" || record.Version != "1" {
			t.Fatalf("content key contract: %+v %v", record, err)
		}
		keys[record.Key.ID] = true
	}
	if len(keys) != 2 {
		t.Fatal("different parent/ID pairs collide")
	}
}

func TestScaleMySQLStaleSessionToken(t *testing.T) {
	if os.Getenv("FLOW_TEST_DATABASE_DRIVER") != "mysql" {
		t.Skip("requires the shared CI MySQL database")
	}
	f := journalScaleDatabase(t)
	if f.RecordJournalCapture() == RecordJournalCaptureApplication && !f.db.captureTriggers.Load() {
		t.Skip("application capture without triggers sets no session token")
	}
	const teamID, projectID = "p09-session-team", "p09-session-project"
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), f.data.Workspace.URLKey, "scale_p09.seeded", projectID, nil, func(data *domain.Bootstrap) error {
		data.Teams = append(data.Teams, domain.Team{ID: teamID, Key: "P9S", Name: "Session policy"})
		data.TeamSettings[teamID] = domain.TeamSettings{TeamID: teamID, Access: "public"}
		data.Projects = append(data.Projects, domain.Project{ID: projectID, TeamIDs: []string{teamID}})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	access, err := f.ResolveAccess(t.Context(), f.data.Workspace.URLKey, f.data.Viewer.ID, nil)
	if err != nil || !access.policy.teams.Content[teamID] {
		t.Fatalf("public team setup: %v", err)
	}
	after := scaleHead(t, f)
	conn, err := f.db.DB.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	// A canceled transaction can return a pooled connection before its
	// nontransactional session variable is cleared. A raw/disabled writer
	// must still invalidate installed policy when it reuses that connection.
	if _, err := conn.ExecContext(t.Context(), `SET @flow_record_tx='p09_aborted'`); err != nil {
		t.Fatal(err)
	}
	defer conn.ExecContext(context.WithoutCancel(t.Context()), `SET @flow_record_tx=''`)
	team, _ := json.Marshal(domain.Team{ID: teamID, Key: "P9S", Name: "Session policy", Private: true})
	settings, _ := json.Marshal(domain.TeamSettings{TeamID: teamID, Access: "private"})
	for kind, raw := range map[string][]byte{"teams": team, "teamSettings": settings} {
		if _, err := conn.ExecContext(t.Context(), `UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field=? AND record_key=?`, raw, f.data.Workspace.URLKey, kind, teamID); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := conn.ExecContext(t.Context(), `SET @flow_record_tx=''`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.ResolveAccess(t.Context(), f.data.Workspace.URLKey, f.data.Viewer.ID, nil); !errors.Is(err, ErrRecordJournalCoverage) {
		t.Fatalf("uncovered write with a stale session token served policy: %v", err)
	}
	if err := f.ValidateAccess(t.Context(), access); !errors.Is(err, ErrAuthForbidden) {
		t.Fatalf("access installed before the untracked write remains valid: %v", err)
	}
	if remaining, err := f.RepairRecordJournal(t.Context(), f.data.Workspace.ID); err != nil || remaining {
		t.Fatalf("repair untracked session write: remaining=%v err=%v", remaining, err)
	}
	fresh, err := f.ResolveAccess(t.Context(), f.data.Workspace.URLKey, f.data.Viewer.ID, nil)
	if err != nil || fresh.policy.teams.Content[teamID] || fresh.AuthzEpoch == access.AuthzEpoch {
		t.Fatalf("stale session token retained old installed policy: %v", err)
	}
	page, err := f.ReadCommittedChanges(t.Context(), f.data.Workspace.ID, after, 100, 4096)
	if err != nil || page.ResyncRequired || page.Next != page.Head || page.Next == after || page.AuthzEpoch != fresh.AuthzEpoch ||
		len(page.Transactions) != 1 || !slices.Equal(page.Transactions[0].Invalidations, []string{"workspace"}) {
		t.Fatalf("repair did not advance the journal and publish the new epoch: %+v %v", page, err)
	}
}

func TestScaleRetentionWorkerStops(t *testing.T) {
	f := journalScaleDatabase(t)
	if f.db.journalStop == nil {
		t.Fatal("journal retention worker was not started")
	}
	f.db.journalStop()
	done := make(chan struct{})
	go func() {
		f.db.journalWorkers.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("journal retention worker outlived cancellation")
	}
}

func TestScaleJournalPreservesLegacyWriteBudget(t *testing.T) {
	for _, phase := range []string{"journal", "audit"} {
		t.Run(phase, func(t *testing.T) {
			f := journalScaleDatabase(t)
			workspace := f.data.Workspace.URLKey
			tx, err := f.db.BeginTx(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			journalScalePut(t, tx, workspace, "projects", "p09-budget", map[string]string{"id": "p09-budget", "name": "Before"})
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			for {
				progress, err := f.BackfillMetadataCatalog(t.Context(), workspace, "projects")
				if err != nil {
					t.Fatal(err)
				}
				if progress.Complete {
					break
				}
			}
			after := scaleHead(t, f)
			eventID, auditID := idgen.New("p09-budget-event-"), idgen.New("p09-budget-audit-")
			countKey := issueStatsKey{Scope: "team", ID: "p09-budget-count"}
			prepare := func() *sqlTx {
				tx, err := f.db.BeginTx(t.Context(), nil)
				if err != nil {
					t.Fatal(err)
				}
				journalScalePut(t, tx, workspace, "projects", "p09-budget", map[string]string{"id": "p09-budget", "name": "Committed"})
				if _, err := insertDomainEvent(t.Context(), tx, domainEventRow{ID: eventID, Type: "project.updated", WorkspaceID: f.data.Workspace.ID, Payload: []byte(`{"name":"Committed"}`), CreatedAt: time.Now().UTC().Format(time.RFC3339Nano)}); err != nil {
					t.Fatal(err)
				}
				if phase == "audit" {
					tx.audit = &auditCollector{workspaceID: f.data.Workspace.ID, pending: []domain.AuditLogEntry{{ID: auditID, Action: "project.updated", ResourceType: "project", ResourceID: "p09-budget", Metadata: map[string]any{"padding": strings.Repeat("x", 8192)}}}}
					if err := writeIssueStats(t.Context(), tx, workspace, map[issueStatsKey]int64{countKey: 1}); err != nil {
						t.Fatal(err)
					}
				}
				return tx
			}
			// Measure the legacy transaction's actual deferred work, then roll
			// it back. The real write gets that budget plus a small margin.
			probe := prepare()
			if err := probe.flushAudit(); err != nil {
				t.Fatal(err)
			}
			if err := probe.flushIssueCounts(); err != nil {
				t.Fatal(err)
			}
			budget := probe.writtenBytes + 128
			if err := probe.Rollback(); err != nil {
				t.Fatal(err)
			}
			queued, reset := 0, 0
			f.setRecordJournalCommitHook(func(context.Context, *sqlTx, string, []RecordDelta) error { queued++; return nil })
			f.setRecordJournalRollbackHook(func(*sqlTx) { queued = 0; reset++ })
			t.Cleanup(func() { f.setRecordJournalCommitHook(nil); f.setRecordJournalRollbackHook(nil) })
			tx = prepare()
			tx.maxTransactionBytes = budget
			if err := tx.Commit(); err != nil {
				t.Fatalf("derived work rejected a legacy-valid business write: %v", err)
			}
			f.setRecordJournalCommitHook(nil)
			f.setRecordJournalRollbackHook(nil)
			if queued != 0 || reset != 1 {
				t.Fatalf("participant kept rolled-back publication state: queued=%d resets=%d", queued, reset)
			}
			var raw []byte
			if err := f.db.QueryRowContext(t.Context(), `SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND record_key='p09-budget'`, workspace).Scan(&raw); err != nil || !bytes.Contains(raw, []byte("Committed")) {
				t.Fatalf("canonical write did not commit: %s %v", raw, err)
			}
			if _, err := f.ReadCommittedChanges(t.Context(), f.data.Workspace.ID, after, 100, 4096); !errors.Is(err, ErrRecordJournalCoverage) {
				t.Fatalf("deferred sidecars falsely claimed complete coverage: %v", err)
			}
			status, err := f.MetadataCatalogStatus(t.Context(), workspace, "projects")
			if err != nil || status.Complete {
				t.Fatalf("deferred catalog checkpoint is still complete: %+v %v", status, err)
			}
			page, err := f.ReadMetadataCatalogPage(t.Context(), workspace, PageRequest{Kind: "projects"})
			if len(page.Items) != 0 || !errors.Is(err, ErrRecordJournalCoverage) && !errors.Is(err, ErrMetadataCatalogGap) {
				t.Fatalf("deferred catalog served a stale summary: %v", err)
			}
			if f.DomainEventSeq(t.Context(), eventID) == 0 {
				t.Fatal("legacy event was lost while deferring the journal")
			}
			if phase == "audit" {
				var audits, total int
				if err := f.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM audit_events WHERE workspace_id=? AND id=?`, f.data.Workspace.ID, auditID).Scan(&audits); err != nil || audits != 1 {
					t.Fatalf("legacy audit was lost or duplicated: %d %v", audits, err)
				}
				if err := f.db.QueryRowContext(t.Context(), `SELECT total FROM issue_scope_counts WHERE workspace_key=? AND scope_type='team' AND scope_id=?`, workspace, countKey.ID).Scan(&total); err != nil || total != 1 {
					t.Fatalf("legacy counter was lost or duplicated: %d %v", total, err)
				}
			}
		})
	}
}

func TestCatalogSeedsVersionsBeforeCheckpoint(t *testing.T) {
	f, _, ws := coldIncrementalFixture(t)
	if f.dialect == "sqlite" {
		t.Skip("SQLite reserves the writer with the checkpoint")
	}
	if _, err := f.db.ExecContext(t.Context(), "DELETE FROM metadata_catalog_collections WHERE workspace_key=? AND field='projects'", ws); err != nil {
		t.Fatal(err)
	}
	seeded, claimed := false, false
	ctx := WithSQLStatementObserver(t.Context(), func(q string) {
		if strings.HasPrefix(q, "INSERT INTO record_versions") {
			seeded = true
		}
		if strings.HasPrefix(q, "INSERT INTO metadata_catalog_collections") {
			claimed = true
			if !seeded {
				t.Error("claimed checkpoint before versions")
			}
		}
	})
	progress, err := f.BackfillMetadataCatalog(ctx, ws, "projects")
	if err != nil || !claimed || !seeded || progress.Processed == 0 {
		t.Fatalf("seeded=%v claimed=%v processed=%d err=%v", seeded, claimed, progress.Processed, err)
	}
}
