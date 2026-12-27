package store

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

type schemaColumn struct {
	name, kind string
}

// sqliteSchema lists every table of the store's SQLite database with its
// columns.
func sqliteSchema(t *testing.T, repo *SQLiteStore) map[string][]schemaColumn {
	t.Helper()
	tables, err := repo.workspaceStrings(context.Background(), `SELECT name FROM sqlite_master WHERE type='table' AND name<>?`, "")
	if err != nil {
		t.Fatal(err)
	}
	schema := map[string][]schemaColumn{}
	for _, table := range tables {
		rows, err := repo.db.QueryContext(context.Background(), `SELECT name,type FROM pragma_table_info(?)`, table)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var column schemaColumn
			if err := rows.Scan(&column.name, &column.kind); err != nil {
				t.Fatal(err)
			}
			schema[table] = append(schema[table], column)
		}
		rows.Close()
	}
	return schema
}

func hasColumn(columns []schemaColumn, name string) bool {
	return slices.ContainsFunc(columns, func(column schemaColumn) bool { return column.name == name })
}

// TestWorkspacePurgeCoversEverySchemaTable fails when a table is added
// without saying how a workspace purge treats it: every table that has a
// workspace_key or workspace_id column must be in workspacePurgeTables, and
// every other table must be listed as indirect or exempt with a reason.
func TestWorkspacePurgeCoversEverySchemaTable(t *testing.T) {
	repo, err := OpenSQLite(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	schema := sqliteSchema(t, repo)
	direct := map[string]workspacePurgeTable{}
	for _, table := range workspacePurgeTables {
		if _, dup := direct[table.table]; dup {
			t.Errorf("%s is listed twice in workspacePurgeTables", table.table)
		}
		direct[table.table] = table
		columns, ok := schema[table.table]
		if !ok {
			t.Errorf("workspacePurgeTables lists %s, which the schema does not have", table.table)
			continue
		}
		if !hasColumn(columns, table.column) {
			t.Errorf("%s has no column %s", table.table, table.column)
		}
		if want := table.column == "workspace_id"; table.byID != want {
			t.Errorf("%s: byID=%v for column %s", table.table, table.byID, table.column)
		}
	}
	for table, columns := range schema {
		if _, ok := direct[table]; ok {
			continue
		}
		if _, ok := workspacePurgeKept[table]; ok {
			continue
		}
		reason, indirect := workspacePurgeIndirect[table]
		if !indirect {
			reason = workspacePurgeExempt[table]
		}
		if hasColumn(columns, "workspace_key") || hasColumn(columns, "workspace_id") {
			t.Errorf("table %s has a workspace column but is not in workspacePurgeTables (listed as %q)", table, reason)
			continue
		}
		if reason == "" {
			t.Errorf("table %s is not classified for workspace purges: add it to workspacePurgeTables, workspacePurgeIndirect or workspacePurgeExempt", table)
		}
	}
	for table := range workspacePurgeIndirect {
		if _, ok := workspacePurgeExempt[table]; ok {
			t.Errorf("%s is both indirect and exempt", table)
		}
	}
}

// insertSyntheticRow inserts a row whose workspace column is value and whose
// other columns hold placeholder values of their type (ignored when the
// primary key already exists).
func insertSyntheticRow(t *testing.T, repo *SQLiteStore, table string, columns []schemaColumn, column, value, userID string, serial int) {
	t.Helper()
	insert := func(realUser bool) error {
		names, marks, args := []string{}, []string{}, []any{}
		for _, item := range columns {
			names = append(names, item.name)
			marks = append(marks, "?")
			kind := strings.ToUpper(item.kind)
			switch {
			case item.name == column:
				args = append(args, value)
			case realUser && (item.name == "user_id" || item.name == "inviter_id"):
				// These user columns reference auth_users.
				args = append(args, userID)
			case strings.Contains(kind, "INT"):
				args = append(args, serial)
			case strings.Contains(kind, "BLOB"):
				args = append(args, []byte(`{}`))
			default:
				args = append(args, fmt.Sprintf("purge-%s-%d", item.name, serial))
			}
		}
		_, err := repo.db.ExecContext(context.Background(), `INSERT OR IGNORE INTO `+table+`(`+strings.Join(names, ",")+`) VALUES(`+strings.Join(marks, ",")+`)`, args...)
		return err
	}
	err := insert(false)
	if err != nil && strings.Contains(err.Error(), "FOREIGN KEY") {
		err = insert(true)
	}
	if err != nil {
		t.Fatalf("insert into %s: %v", table, err)
	}
}

func countWhere(t *testing.T, repo *SQLiteStore, table, column, value string) int {
	t.Helper()
	var count int
	if err := repo.db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM `+table+` WHERE `+column+`=?`, value).Scan(&count); err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	return count
}

// TestDeleteWorkspaceRemovesEveryWorkspaceRow puts a row of the workspace in
// every table that holds workspace rows (and one of another workspace),
// deletes the workspace and checks that only the other workspace's rows are
// left.
func TestDeleteWorkspaceRemovesEveryWorkspaceRow(t *testing.T) {
	ctx := context.Background()
	repo, err := OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	data, ok := repo.BootstrapFor("test-workspace")
	if !ok {
		t.Fatal("fixture workspace missing")
	}
	target := WorkspacePurgeTarget{Key: "test-workspace", ID: data.Workspace.ID}
	other := WorkspacePurgeTarget{Key: "purge-other", ID: "purge-other-id"}
	schema := sqliteSchema(t, repo)
	var userID string
	if err := repo.db.QueryRowContext(ctx, `SELECT id FROM auth_users ORDER BY id LIMIT 1`).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	for index, table := range workspacePurgeTables {
		for ownerIndex, owner := range []WorkspacePurgeTarget{target, other} {
			value := owner.Key
			if table.byID {
				value = owner.ID
			}
			insertSyntheticRow(t, repo, table.table, schema[table.table], table.column, value, userID, index*2+ownerIndex)
		}
	}
	// More rows than one delete batch.
	for i := 0; i < workspacePurgeBatch+20; i++ {
		if _, err := repo.db.ExecContext(ctx, `INSERT INTO domain_events(id,event_type,aggregate_id,payload,created_at,workspace_id) VALUES(?,?,?,?,?,?)`, fmt.Sprintf("evt_purge_%d", i), "test.event", "agg", []byte(`{}`), time.Now().UTC().Format(time.RFC3339Nano), target.ID); err != nil {
			t.Fatal(err)
		}
	}
	// Rows found through other columns.
	for _, statement := range []struct {
		query string
		args  []any
	}{
		{`INSERT INTO code_host_accounts(id,user_id,code_host,host_name,base_url,external_user_id,login,email,auth_type,scopes,status,status_reason,workspace_key,connection_id,linked_at,updated_at) VALUES('cha_purge','usr','github','github.com','','1','login','','oauth','','active','',?,'','','')`, []any{target.Key}},
		{`INSERT INTO connector_secrets(id,ciphertext,expires_at) VALUES(?,?,?)`, []any{CodeHostAccountSecretID("cha_purge"), []byte("sealed"), "2999-01-01T00:00:00Z"}},
		{`INSERT INTO connector_secrets(id,ciphertext,expires_at) VALUES(?,?,?)`, []any{"unrelated-secret", []byte("sealed"), "2999-01-01T00:00:00Z"}},
		{`INSERT INTO application_agent_tasks(id,workspace_key,issue_id,app_user_id,status,version,data,created_at) VALUES('task_purge',?,'issue','app','open',1,?,0)`, []any{target.Key, []byte(`{}`)}},
		{`INSERT INTO application_agent_activities(session_id,id,data,created_at) VALUES('task_purge','act_1',?,'2026-01-01')`, []any{[]byte(`{}`)}},
		{`INSERT INTO oauth_refresh_tokens(token_hash,data,expires_at,created_at) VALUES('rt_purge',?,'2999-01-01','2026-01-01')`, []any{[]byte(`{"workspaceKey":"test-workspace","userId":"usr"}`)}},
		{`INSERT INTO oauth_refresh_tokens(token_hash,data,expires_at,created_at) VALUES('rt_other',?,'2999-01-01','2026-01-01')`, []any{[]byte(`{"workspaceKey":"purge-other","userId":"usr"}`)}},
		{`INSERT INTO oauth_authorization_codes(code_hash,data,expires_at,created_at) VALUES('code_purge',?,'2999-01-01','2026-01-01')`, []any{[]byte(`{"workspaceKey":"test-workspace"}`)}},
		{`INSERT OR REPLACE INTO workspace_state(id,data,updated_at) VALUES(1,?,'2026-01-01')`, []any{[]byte(`{"workspace":{"id":"` + target.ID + `","urlKey":"test-workspace"}}`)}},
	} {
		if _, err := repo.db.ExecContext(ctx, statement.query, statement.args...); err != nil {
			t.Fatalf("%s: %v", statement.query, err)
		}
	}
	for _, table := range workspacePurgeTables {
		value := target.Key
		if table.byID {
			value = target.ID
		}
		if countWhere(t, repo, table.table, table.column, value) == 0 {
			t.Fatalf("setup left %s without a row of the workspace", table.table)
		}
	}

	if err := repo.DeleteWorkspace(ctx, target.Key); err != nil {
		t.Fatal(err)
	}
	if _, ok := repo.BootstrapFor(target.Key); ok {
		t.Fatal("workspace still in the catalog")
	}
	for _, table := range workspacePurgeTables {
		value, otherValue := target.Key, other.Key
		if table.byID {
			value, otherValue = target.ID, other.ID
		}
		if got := countWhere(t, repo, table.table, table.column, value); got != 0 {
			t.Errorf("%s keeps %d rows of the deleted workspace", table.table, got)
		}
		if got := countWhere(t, repo, table.table, table.column, otherValue); got == 0 {
			t.Errorf("%s lost the other workspace's row", table.table)
		}
	}
	for table, check := range map[string][2]string{
		"connector_secrets (code host)":   {`SELECT COUNT(*) FROM connector_secrets WHERE id=?`, CodeHostAccountSecretID("cha_purge")},
		"application_agent_activities":    {`SELECT COUNT(*) FROM application_agent_activities WHERE session_id=?`, "task_purge"},
		"oauth_refresh_tokens":            {`SELECT COUNT(*) FROM oauth_refresh_tokens WHERE token_hash=?`, "rt_purge"},
		"oauth_authorization_codes":       {`SELECT COUNT(*) FROM oauth_authorization_codes WHERE code_hash=?`, "code_purge"},
		"workspace_state (legacy)":        {`SELECT COUNT(*) FROM workspace_state WHERE id=1 AND ?<>''`, "x"},
		"issue_search_fts (via triggers)": {`SELECT COUNT(*) FROM issue_search_documents WHERE workspace_key=?`, target.Key},
	} {
		var count int
		if err := repo.db.QueryRowContext(ctx, check[0], check[1]).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 0 {
			t.Errorf("%s keeps %d rows of the deleted workspace", table, count)
		}
	}
	for table, check := range map[string][2]string{
		"connector_secrets (unrelated)": {`SELECT COUNT(*) FROM connector_secrets WHERE id=?`, "unrelated-secret"},
		"oauth_refresh_tokens (other)":  {`SELECT COUNT(*) FROM oauth_refresh_tokens WHERE token_hash=?`, "rt_other"},
	} {
		var count int
		if err := repo.db.QueryRowContext(ctx, check[0], check[1]).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 1 {
			t.Errorf("%s: %d rows, want 1", table, count)
		}
	}
	// Running the purge again finds nothing left.
	counts := map[string]int64{}
	if err := repo.PurgeWorkspaceRows(ctx, target, counts); err != nil {
		t.Fatal(err)
	}
	if len(counts) != 0 {
		t.Fatalf("second purge deleted %v", counts)
	}
}

func TestWorkspacePurgeReceiptsAndCancellation(t *testing.T) {
	ctx := context.Background()
	repo, err := OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	if _, _, err := repo.BeginWorkspacePurge(ctx, "test-workspace", time.Now()); err != nil {
		t.Fatal(err)
	}
	if receipts, _ := repo.WorkspaceDeletionReceipts(ctx, "", 10); len(receipts) != 0 {
		t.Fatalf("a workspace without a deletion request got a receipt: %#v", receipts)
	}
	scheduled, err := repo.ScheduleWorkspaceDeletion(ctx, "test-workspace")
	if err != nil {
		t.Fatal(err)
	}
	if due := repo.WorkspacesDueForDeletion(scheduled.DeletionRequestedAt.Add(-time.Second)); len(due) != 0 {
		t.Fatalf("due before its grace period: %#v", due)
	}
	if due := repo.WorkspacesDueForDeletion(time.Now()); len(due) != 1 || due[0].ID != scheduled.ID {
		t.Fatalf("due = %#v", due)
	}
	// A purge that waits for a later cutoff does not start.
	if _, started, err := repo.BeginWorkspacePurge(ctx, "test-workspace", scheduled.DeletionRequestedAt.Add(-time.Second)); err != nil || started {
		t.Fatalf("early purge started=%v err=%v", started, err)
	}
	receipt, started, err := repo.BeginWorkspacePurge(ctx, "test-workspace", time.Now())
	if err != nil || !started {
		t.Fatalf("purge started=%v err=%v", started, err)
	}
	if receipt.Status != WorkspacePurgePurging || receipt.WorkspaceID != scheduled.ID || receipt.RequestRef == "" || !receipt.RequestedAt.Equal(scheduled.DeletionRequestedAt.UTC()) {
		t.Fatalf("receipt = %#v", receipt)
	}
	if _, err := repo.CancelWorkspaceDeletion(ctx, "test-workspace"); !errors.Is(err, ErrWorkspacePurging) {
		t.Fatalf("cancel after the purge started: %v", err)
	}
	again, started, err := repo.BeginWorkspacePurge(ctx, "test-workspace", time.Now())
	if err != nil || !started || again.StartedAt != receipt.StartedAt {
		t.Fatalf("second begin = %#v started=%v err=%v", again, started, err)
	}
	receipt.AddCount("issue_records", 3)
	now := time.Now().UTC()
	receipt.Status, receipt.CompletedAt = WorkspacePurgeCompleted, &now
	if err := repo.SaveWorkspaceDeletionReceipt(ctx, receipt); err != nil {
		t.Fatal(err)
	}
	stored, found, err := repo.WorkspaceDeletionReceipt(ctx, scheduled.ID)
	if err != nil || !found || stored.Status != WorkspacePurgeCompleted || stored.Counts["issue_records"] != 3 || stored.CompletedAt == nil {
		t.Fatalf("stored receipt = %#v found=%v err=%v", stored, found, err)
	}
	if pending, _ := repo.WorkspaceDeletionReceipts(ctx, WorkspacePurgePurging, 10); len(pending) != 0 {
		t.Fatalf("pending after completion: %#v", pending)
	}
}

func TestWorkspaceDeletionCanBeCanceledDuringTheGracePeriod(t *testing.T) {
	ctx := context.Background()
	repo, err := OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	if _, err := repo.ScheduleWorkspaceDeletion(ctx, "test-workspace"); err != nil {
		t.Fatal(err)
	}
	canceled, err := repo.CancelWorkspaceDeletion(ctx, "test-workspace")
	if err != nil || canceled.DeletionRequestedAt != nil {
		t.Fatalf("cancel = %#v, %v", canceled, err)
	}
	if due := repo.WorkspacesDueForDeletion(time.Now().Add(time.Hour)); len(due) != 0 {
		t.Fatalf("canceled workspace still due: %#v", due)
	}
	if _, started, err := repo.BeginWorkspacePurge(ctx, "test-workspace", time.Now().Add(time.Hour)); err != nil || started {
		t.Fatalf("purge of a canceled deletion started=%v err=%v", started, err)
	}
}

func TestPurgeWorkspaceRowsRefusesALiveOrReusedKey(t *testing.T) {
	ctx := context.Background()
	repo, err := OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	data, _ := repo.BootstrapFor("test-workspace")
	if err := repo.PurgeWorkspaceRows(ctx, WorkspacePurgeTarget{Key: "test-workspace", ID: data.Workspace.ID}, map[string]int64{}); err == nil {
		t.Fatal("purged the rows of a workspace still in the catalog")
	}
	if err := repo.PurgeWorkspaceRows(ctx, WorkspacePurgeTarget{Key: "test-workspace", ID: "ws_gone"}, map[string]int64{}); !errors.Is(err, ErrWorkspaceKeyReused) {
		t.Fatalf("reused key: %v", err)
	}
	if countWhere(t, repo, "workspace_states", "workspace_key", "test-workspace") != 1 {
		t.Fatal("the live workspace lost its state")
	}
}

func TestAttachmentUploadsAndObjectReferences(t *testing.T) {
	raw := []byte(`{"attachments":[{"url":"/uploads/attachment_1_Report Q1.pdf"},{"url":"https://example.com/uploads/x.png"}],"description":"see ![a](/uploads/asset_2.png) and [b](/uploads/asset%203.txt)","pulseSummary":{"text":"Week in review"}}`)
	if got, want := AttachmentUploads(raw), []string{"attachment_1_Report Q1.pdf"}; !slices.Equal(got, want) {
		t.Fatalf("attachment uploads = %v, want %v", got, want)
	}
	collector := newObjectCollector()
	collector.add(raw)
	for _, name := range []string{"attachment_1_Report Q1.pdf", "asset_2.png", "asset 3.txt"} {
		if !collector.uploads[name] {
			t.Errorf("reference %q not found in %v", name, collector.uploads)
		}
	}
	if collector.uploads["x.png"] {
		t.Error("an external site's /uploads/ path was taken for a local upload")
	}
	if !collector.pulseTexts["Week in review"] {
		t.Error("pulse summary text not collected")
	}
	collector = newObjectCollector()
	collector.add(gzipBody([]byte(`{"body":"![x](/uploads/inside_gzip.png)"}`)))
	if !collector.uploads["inside_gzip.png"] {
		t.Error("gzipped body not scanned")
	}
	if validUploadName("../etc/passwd") || validUploadName("a/b") || !validUploadName("ok.txt") {
		t.Error("upload name validation")
	}
}

func TestWorkspaceObjectReferencesSkipsFilesOtherWorkspacesUse(t *testing.T) {
	ctx := context.Background()
	repo, err := OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	data, _ := repo.BootstrapFor("test-workspace")
	target := WorkspacePurgeTarget{Key: "test-workspace", ID: data.Workspace.ID}
	for _, statement := range []struct {
		query string
		args  []any
	}{
		{`INSERT INTO workspace_content_records(workspace_key,kind,resource_id,id,created_at,data) VALUES(?,?,?,?,?,?)`, []any{target.Key, "comment", "issue_1", "c1", "2026", []byte(`{"body":"![a](/uploads/mine.png) ![b](/uploads/theirs.png)"}`)}},
		{`INSERT INTO file_uploads(id,workspace_key,user_id,object_key,filename,content_type,expected_size,actual_size,purpose,title,subtitle,status,expires_at,created_at,updated_at) VALUES('up1','elsewhere','usr','theirs.png','theirs.png','image/png',0,0,'asset','','','completed','','','')`, nil},
		{`INSERT INTO file_uploads(id,workspace_key,user_id,object_key,filename,content_type,expected_size,actual_size,purpose,title,subtitle,status,expires_at,created_at,updated_at) VALUES('up2',?,'usr','logo.png','logo.png','image/png',0,0,'workspace_logo','','','completed','','','')`, []any{target.Key}},
		{`INSERT INTO coding_session_artifacts(id,session_id,workspace_key,object_key,data,created_at) VALUES('art1','cs1',?,'coding-artifact_cs1_art1.txt',?,0)`, []any{target.Key, []byte(`{}`)}},
	} {
		if _, err := repo.db.ExecContext(ctx, statement.query, statement.args...); err != nil {
			t.Fatalf("%s: %v", statement.query, err)
		}
	}
	objects, err := repo.WorkspaceObjectReferences(ctx, target)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(objects.Uploads, "mine.png") || !slices.Contains(objects.Uploads, "logo.png") || slices.Contains(objects.Uploads, "theirs.png") {
		t.Fatalf("uploads = %v", objects.Uploads)
	}
	if !slices.Contains(objects.CodingObjects, "coding-artifact_cs1_art1.txt") {
		t.Fatalf("coding objects = %v", objects.CodingObjects)
	}
}

func TestPurgeTargetAfterPeerKeyReuse(t *testing.T) {
	config := journalScaleDatabaseConfig(t)
	f := openJournalScaleDatabase(t, config)
	ctx := ContextWithActor(t.Context(), f.data.Viewer)
	key := idgen.New("purge-")
	old, err := f.CreateWorkspace(ctx, "First", key, "us")
	if err != nil {
		t.Fatal(err)
	}
	target := WorkspacePurgeTarget{Key: key, ID: old.Workspace.ID}
	peer, err := OpenDatabaseContext(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	if err := f.DeleteWorkspace(ctx, key); err != nil {
		t.Fatal(err)
	}
	next, err := f.CreateWorkspace(ctx, "Next", key, "us")
	if err != nil {
		t.Fatal(err)
	}
	defer f.DeleteWorkspace(ctx, key)
	if _, err := peer.WorkspaceObjectReferences(ctx, target); !errors.Is(err, ErrWorkspaceKeyReused) {
		t.Errorf("objects: %v", err)
	}
	if err := peer.PurgeWorkspaceRows(ctx, target, map[string]int64{}); !errors.Is(err, ErrWorkspaceKeyReused) {
		t.Errorf("rows: %v", err)
	}
	peer.coordinator = deletionCoordinator{}
	if err := peer.RemoveWorkspaceFromCatalog(ctx, target, nil); !errors.Is(err, ErrWorkspaceKeyReused) {
		t.Errorf("catalog: %v", err)
	}
	if id, err := f.WorkspaceIDForKey(ctx, key); err != nil || id != next.Workspace.ID {
		t.Fatalf("replacement: %s %v", id, err)
	}
}

func TestPendingPurgeReservesWorkspaceKey(t *testing.T) {
	config := journalScaleDatabaseConfig(t)
	f := openJournalScaleDatabase(t, config)
	ctx := WithColdWork(ContextWithActor(t.Context(), f.data.Viewer), "rename workspace")
	peer, err := OpenDatabaseContext(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	key := idgen.New("pending-")
	if _, err := f.CreateWorkspace(ctx, "Pending", key, "us"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.ScheduleWorkspaceDeletion(ctx, key); err != nil {
		t.Fatal(err)
	}
	receipt, started, err := f.BeginWorkspacePurge(ctx, key, time.Now().Add(time.Minute))
	if err != nil || !started {
		t.Fatal("begin purge", err)
	}
	defer func() {
		receipt.Status = WorkspacePurgeCompleted
		if err := f.SaveWorkspaceDeletionReceipt(ctx, receipt); err != nil {
			t.Error(err)
		}
	}()
	if err := f.DeleteWorkspace(ctx, key); err != nil {
		t.Fatal(err)
	}
	rename := f.data.Workspace
	rename.URLKey = key
	if _, err := peer.UpdateWorkspace(ctx, f.data.Workspace.URLKey, rename); !errors.Is(err, ErrWorkspaceKeyTaken) {
		t.Fatalf("rename: %v", err)
	}
	receipt.Status = WorkspacePurgeCompleted
	if err := f.SaveWorkspaceDeletionReceipt(ctx, receipt); err != nil {
		t.Fatal(err)
	}
	_, err = peer.CreateWorkspaceWith(ctx, "New", key, "us", func(*domain.Bootstrap) error {
		// Install a new reservation between the preflight and the insert.
		receipt.WorkspaceID = idgen.New("pending-")
		_, err := f.db.ExecContext(ctx, `INSERT INTO workspace_deletion_receipts(`+workspaceReceiptColumns+`) VALUES(?,?,?,?,?,'',?,'{}',NULL)`, receipt.WorkspaceID, key, receipt.RequestRef, formatStoredTime(receipt.RequestedAt), formatStoredTime(receipt.StartedAt), WorkspacePurgePurging)
		return err
	})
	if !errors.Is(err, ErrWorkspaceKeyTaken) {
		t.Fatalf("create: %v", err)
	}
}

func TestWorkspacePurgePeerFinishesDuringRows(t *testing.T) {
	t.Run("after entry", func(t *testing.T) { testPurgePeerFinishes(t, 0) })
	t.Run("between batches", func(t *testing.T) { testPurgePeerFinishes(t, workspacePurgeBatch) })
}

func testPurgePeerFinishes(t *testing.T, beforePause int) {
	config := journalScaleDatabaseConfig(t)
	f := openJournalScaleDatabase(t, config)
	ctx := ContextWithActor(t.Context(), f.data.Viewer)
	key := idgen.New("batches-")
	if _, err := f.CreateWorkspace(ctx, "First", key, "us"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.ScheduleWorkspaceDeletion(ctx, key); err != nil {
		t.Fatal(err)
	}
	receipt, started, err := f.BeginWorkspacePurge(ctx, key, time.Now().Add(time.Minute))
	if err != nil || !started {
		t.Fatal("begin purge", err)
	}
	peer, err := OpenDatabaseContext(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	target := receipt.Target()
	seed := func(n int) {
		t.Helper()
		for n > 0 {
			var values []string
			var args []any
			for range min(n, 100) {
				values = append(values, "(?,'comment','parent',?,'',?,1)")
				args = append(args, key, fmt.Sprint(n), []byte(`{}`))
				n--
			}
			if _, err := f.db.ExecContext(ctx, `INSERT INTO workspace_content_records(workspace_key,kind,resource_id,id,created_at,data,record_version) VALUES`+strings.Join(values, ","), args...); err != nil {
				t.Fatal(err)
			}
		}
	}
	seed(beforePause + 1)
	if err := f.RemoveWorkspaceFromCatalog(ctx, target, nil); err != nil {
		t.Fatal(err)
	}
	var nextID string
	var metadata [32]byte
	finish := func() {
		done := receipt
		done.Counts = map[string]int64{}
		if err := f.PurgeWorkspaceRows(ctx, target, done.Counts); err != nil || done.Counts["workspace_content_records"] < 1 {
			t.Fatal("resume rows", done.Counts["workspace_content_records"], err)
		}
		now := time.Now().UTC()
		done.Status, done.CompletedAt = WorkspacePurgeCompleted, &now
		if err := f.SaveWorkspaceDeletionReceipt(ctx, done); err != nil {
			t.Fatal(err)
		}
		next, err := f.CreateWorkspace(ctx, "Replacement", key, "us")
		if err != nil {
			t.Fatal(err)
		}
		nextID = next.Workspace.ID
		seed(1)
		metadata = metadataHash(t, f.SQLiteStore, key)
	}
	batch := false
	paused := WithSQLStatementObserver(ctx, func(query string) {
		if nextID != "" && strings.HasPrefix(query, "DELETE FROM ") {
			t.Error("peer attempted another delete after completion")
		}
		if strings.HasPrefix(query, "SELECT workspace_key,status FROM workspace_deletion_receipts") && !strings.HasSuffix(query, peer.documentBodyReadLock()) {
			t.Fatal("receipt read without the shared lock")
		}
		if strings.HasPrefix(query, "DELETE FROM workspace_content_records ") {
			batch = true
		}
	})
	if beforePause == 0 {
		// The peer has checked the catalog and dropped its local copy.
		peer.SetRealtimeSink(func(workspace string, event domain.RealtimeEvent) {
			if workspace == key && event.Type == "workspace.deleted" {
				finish()
			}
		})
		defer peer.SetRealtimeSink(nil)
	} else {
		peer.db.commitHooks.Store(&commitHooks{afterCommit: func(tx *sqlTx) {
			if tx.ctx.Value(sqlStatementObserverKey{}) != nil && batch && nextID == "" {
				finish()
			}
		}})
		defer peer.db.commitHooks.Store(nil)
	}
	counts := map[string]int64{}
	err = peer.PurgeWorkspaceRows(paused, target, counts)
	if nextID == "" {
		t.Fatal("peer did not reach the pause", err)
	}
	defer f.DeleteWorkspace(ctx, key)
	if !errors.Is(err, ErrWorkspacePurgeCompleted) || counts["workspace_content_records"] != int64(beforePause) {
		t.Errorf("expected to stop after completion, deleted %d rows, err=%v", counts["workspace_content_records"], err)
	}
	if id, err := f.WorkspaceIDForKey(ctx, key); err != nil || id != nextID || metadataHash(t, f.SQLiteStore, key) != metadata {
		t.Error("replacement catalog or metadata changed", err)
	}
	var n int
	if err := f.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM workspace_content_records WHERE workspace_key=? AND kind='comment' AND resource_id='parent' AND id='1'`, key).Scan(&n); err != nil || n != 1 {
		t.Error("replacement content", n, err)
	}
	receipt.LastError = "interrupted"
	if err := peer.SaveWorkspaceDeletionReceipt(ctx, receipt); err != nil {
		t.Fatal(err)
	}
	if saved, found, err := f.WorkspaceDeletionReceipt(ctx, target.ID); err != nil || !found || saved.Status != WorkspacePurgeCompleted || saved.LastError != "" || saved.Counts["workspace_content_records"] < 1 {
		t.Fatal("completed receipt changed", saved.Status, err)
	}
}

func TestWorkspacePurgeOverlappingPostgresBatches(t *testing.T) {
	config := journalScaleDatabaseConfig(t)
	if normalizeDatabaseDriver(config.Driver) != "postgres" {
		t.Skip("PostgreSQL ctid batches")
	}
	f := openJournalScaleDatabase(t, config)
	ctx := ContextWithActor(t.Context(), f.data.Viewer)
	// A ctid names a tuple within one physical relation.
	for _, table := range workspacePurgeTables {
		var single bool
		err := f.db.QueryRowContext(ctx, `SELECT relkind='r' AND NOT relispartition
			AND NOT EXISTS (SELECT 1 FROM pg_inherits WHERE inhparent=c.oid)
			FROM pg_class c WHERE oid=to_regclass(?)`, table.table).Scan(&single)
		if err != nil || !single {
			t.Fatalf("%s needs a single table for ctid batches: %v", table.table, err)
		}
	}
	key := idgen.New("overlap-")
	if _, err := f.CreateWorkspace(ctx, "Overlap", key, "us"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.ScheduleWorkspaceDeletion(ctx, key); err != nil {
		t.Fatal(err)
	}
	r, started, err := f.BeginWorkspacePurge(ctx, key, time.Now().Add(time.Minute))
	if err != nil || !started {
		t.Fatal("begin", err)
	}
	peer, err := OpenDatabaseContext(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	if err := f.RemoveWorkspaceFromCatalog(ctx, r.Target(), nil); err != nil {
		t.Fatal(err)
	}
	const extra = 17
	if _, err := f.db.ExecContext(ctx, `INSERT INTO file_uploads(`+fileUploadColumns+`,updated_at)
		SELECT ?::text || n,?,?,'','file','',0,0,'','','','completed','','',''
		FROM generate_series(1,?::int) n`, key, key, f.data.Viewer.ID, workspacePurgeBatch+extra); err != nil {
		t.Fatal(err)
	}
	// Hold the first batch through the second server's selection. Let the
	// second server finish its pass before the first asks for more rows.
	done, selecting := make(chan struct{}), make(chan struct{}, 1)
	counts := map[string]int64{}
	var peerErr error
	second := WithSQLStatementObserver(ctx, func(q string) {
		if strings.HasPrefix(q, "DELETE FROM file_uploads ") {
			select {
			case selecting <- struct{}{}:
			default:
			}
		}
	})
	first := WithSQLStatementObserver(ctx, func(string) {})
	f.db.commitHooks.Store(&commitHooks{
		beforeCommit: func(tx *sqlTx) {
			if tx.ctx != first {
				return
			}
			go func() {
				defer close(done)
				peerErr = peer.PurgeWorkspaceRows(second, r.Target(), counts)
			}()
			select {
			case <-selecting:
			case <-done:
				t.Fatal("peer did not reach the batch", peerErr)
			}
			if !awaitRowLockWait(t, f.SQLiteStore, done) {
				t.Fatal("peer did not wait for the first batch", peerErr)
			}
		},
		afterCommit: func(tx *sqlTx) {
			if tx.ctx != first {
				return
			}
			f.db.commitHooks.Store(nil)
			<-done
			if peerErr != nil {
				t.Fatal(peerErr)
			}
			var left int
			if err := peer.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM file_uploads WHERE workspace_key=?", key).Scan(&left); err != nil || left != 0 || counts["file_uploads"] != extra {
				t.Fatalf("before completion: %d left, peer deleted %d: %v", left, counts["file_uploads"], err)
			}
			now := time.Now().UTC()
			r.Status, r.CompletedAt = WorkspacePurgeCompleted, &now
			if err := peer.SaveWorkspaceDeletionReceipt(ctx, r); err != nil {
				t.Fatal(err)
			}
		},
	})
	defer f.db.commitHooks.Store(nil)
	n, err := f.deleteWorkspaceRows(first, r.Target(), "file_uploads", "workspace_key", key)
	if n != workspacePurgeBatch || !errors.Is(err, ErrWorkspacePurgeCompleted) {
		t.Fatal("first peer", n, err)
	}
}

func TestWorkspacePurgeAndRenameOrder(t *testing.T) {
	for _, winner := range []string{"rename", "purge"} {
		t.Run(winner, func(t *testing.T) {
			config := journalScaleDatabaseConfig(t)
			f := openJournalScaleDatabase(t, config)
			ctx := WithColdWork(ContextWithActor(t.Context(), f.data.Viewer), "rename workspace")
			old := idgen.New("scheduled-")
			if _, err := f.CreateWorkspace(ctx, "Scheduled", old, "us"); err != nil {
				t.Fatal(err)
			}
			renamed, err := f.ScheduleWorkspaceDeletion(ctx, old)
			if err != nil {
				t.Fatal(err)
			}
			renamed.URLKey = idgen.New("moved-")
			peer, err := OpenDatabaseContext(ctx, config)
			if err != nil {
				t.Fatal(err)
			}
			defer peer.Close()
			var started bool
			run := func(ctx context.Context, repo *SQLiteStore, rename bool) error {
				if rename {
					_, err := repo.UpdateWorkspace(ctx, old, renamed)
					return err
				}
				_, began, err := repo.BeginWorkspacePurge(ctx, old, time.Now().Add(time.Minute))
				started = began
				return err
			}

			// Pause the second writer after its initial receipt check. Release
			// it inside the first writer's transaction, just before commit.
			renameFirst := winner == "rename"
			stopAt := "SELECT COUNT(*) FROM workspace_deletion_receipts WHERE workspace_key=?"
			if renameFirst {
				stopAt = "SELECT id,created_at FROM domain_events WHERE workspace_id=?"
			}
			ready, resume, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
			release := sync.OnceFunc(func() { close(resume) })
			defer release()
			pause := sync.OnceFunc(func() {
				close(ready)
				<-resume
			})
			second := WithSQLStatementObserver(ctx, func(q string) {
				if strings.HasPrefix(q, stopAt) {
					pause()
				}
			})
			var secondErr error
			go func() {
				defer close(done)
				secondErr = run(second, peer, !renameFirst)
			}()
			select {
			case <-ready:
			case <-done:
				t.Fatal("second writer missed preflight", secondErr)
			}
			inserting, hooked := false, false
			first := WithSQLStatementObserver(ctx, func(q string) {
				if strings.HasPrefix(q, "INSERT INTO workspace_deletion_receipts") {
					inserting = true
				}
			})
			f.db.commitHooks.Store(&commitHooks{beforeCommit: func(tx *sqlTx) {
				if tx.ctx.Value(sqlStatementObserverKey{}) == nil || (tx.retiredWorkspaceKey != old && !inserting) {
					return
				}
				hooked = true
				release()
				if tx.dialect != "sqlite" && !awaitRowLockWait(t, f.SQLiteStore, done) {
					t.Error("second writer did not wait for the workspace")
				}
			}})
			defer f.db.commitHooks.Store(nil)
			firstErr := run(first, f.SQLiteStore, renameFirst)
			release()
			<-done
			f.db.commitHooks.Store(nil)
			if firstErr != nil || !hooked {
				t.Fatal("first transaction", firstErr, hooked)
			}
			receipt, found, err := f.WorkspaceDeletionReceipt(ctx, renamed.ID)
			if err != nil {
				t.Fatal(err)
			}
			if !renameFirst {
				if !errors.Is(secondErr, ErrWorkspacePurging) || !started || !found || receipt.WorkspaceKey != old {
					t.Fatal("rename during purge", secondErr, started, found)
				}
				if err := f.DeleteWorkspace(ctx, old); err != nil {
					t.Fatal(err)
				}
				receipt.Status = WorkspacePurgeCompleted
				if err := f.SaveWorkspaceDeletionReceipt(ctx, receipt); err != nil {
					t.Fatal(err)
				}
				return
			}
			defer f.DeleteWorkspace(ctx, renamed.URLKey)
			if secondErr != nil || started || found {
				t.Fatal("purge after rename", secondErr, started, found)
			}

			// A historical receipt can still name the previous key.
			now := formatStoredTime(time.Now())
			if _, err := f.db.ExecContext(ctx, `INSERT INTO workspace_deletion_receipts(`+workspaceReceiptColumns+`) VALUES(?,?,'',?,?,'',?,'{}',NULL)`, renamed.ID, old, now, now, WorkspacePurgePurging); err != nil {
				t.Fatal(err)
			}
			defer f.db.ExecContext(ctx, "DELETE FROM workspace_deletion_receipts WHERE workspace_id=?", renamed.ID)
			stale, found, err := peer.WorkspaceDeletionReceipt(ctx, renamed.ID)
			if err != nil || !found {
				t.Fatal("historical receipt", err)
			}
			before := metadataHash(t, f.SQLiteStore, renamed.URLKey)
			head, err := f.RecordJournalHead(ctx, renamed.ID)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := peer.WorkspaceObjectReferences(ctx, stale.Target()); !errors.Is(err, ErrWorkspaceKeyReused) {
				t.Errorf("object scan: %v", err)
			}
			if err := peer.PurgeWorkspaceRows(ctx, stale.Target(), map[string]int64{}); !errors.Is(err, ErrWorkspaceKeyReused) {
				t.Errorf("rows: %v", err)
			}
			if after, err := f.RecordJournalHead(ctx, renamed.ID); err != nil || after != head || before != metadataHash(t, f.SQLiteStore, renamed.URLKey) {
				t.Fatal("live workspace changed", err)
			}
			var members int
			if err := f.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM workspace_memberships WHERE workspace_id=?", renamed.ID).Scan(&members); err != nil || members != 1 {
				t.Fatal("live membership", members, err)
			}
		})
	}
}

func TestWorkspacePurgePostgresUpdatedRow(t *testing.T) {
	config := journalScaleDatabaseConfig(t)
	if normalizeDatabaseDriver(config.Driver) != "postgres" {
		t.Skip("PostgreSQL ctid batches")
	}
	f := openJournalScaleDatabase(t, config)
	ctx := t.Context()
	target := WorkspacePurgeTarget{Key: f.data.Workspace.URLKey, ID: f.data.Workspace.ID}
	upload := FileUpload{ID: idgen.New("row-"), WorkspaceKey: target.Key, UserID: f.data.Viewer.ID, ObjectKey: idgen.New("file-")}
	if err := f.RecordStoredUpload(ctx, upload, time.Now()); err != nil {
		t.Fatal(err)
	}
	tx, err := f.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	var id string
	if err := tx.QueryRowContext(ctx, "SELECT id FROM file_uploads WHERE id=? FOR UPDATE", upload.ID).Scan(&id); err != nil {
		t.Fatal(err)
	}

	// Change the tuple after the delete has selected it and is waiting for its lock.
	done := make(chan struct{})
	var deleted int64
	var purgeErr error
	go func() {
		defer close(done)
		deleted, purgeErr = f.deleteWorkspaceRows(ctx, target, "file_uploads", "workspace_key", target.Key)
	}()
	if !awaitRowLockWait(t, f.SQLiteStore, done) {
		t.Fatal("delete did not wait for the upload", purgeErr)
	}
	if _, err := tx.ExecContext(ctx, "UPDATE file_uploads SET title='updated' WHERE id=?", id); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	<-done
	if purgeErr != nil || deleted != 1 {
		t.Fatalf("deleted %d uploads: %v", deleted, purgeErr)
	}
	if _, err := f.FileUpload(ctx, id); !errors.Is(err, ErrFileUploadNotFound) {
		t.Fatal("updated upload still present", err)
	}
}

func TestWorkspacePurgeMetadataRecovery(t *testing.T) {
	repo, data := notificationStateScaleStore(t)
	ctx, ws := t.Context(), data.Workspace.URLKey
	if err := repo.MutateWorkspace(WithColdWork(ctx, "fixture"), ws, "test.connection", "", nil, func(b *domain.Bootstrap) error {
		b.IntegrationConnections = append(b.IntegrationConnections, domain.IntegrationConnection{ID: "connection", Provider: "test"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FLOW_CONNECTOR_SECRET_KEY", testSecretKey('p'))
	id := ConnectorSecretID(ws, "provider", "connection")
	if err := repo.PutConnectorSecret(ctx, id, []byte("fixture"), time.Now().Add(time.Hour)); err != nil {
		t.Fatal("seed credential")
	}
	t.Cleanup(func() { _ = repo.DeleteConnectorSecret(context.Background(), id) })
	if _, err := repo.ScheduleWorkspaceDeletion(ctx, ws); err != nil {
		t.Fatal(err)
	}
	receipt, started, err := repo.BeginWorkspacePurge(ctx, ws, time.Now())
	if err != nil || !started {
		t.Fatalf("start purge: %v", err)
	}
	t.Cleanup(func() {
		if _, err := repo.db.ExecContext(context.Background(), "DELETE FROM workspace_deletion_receipts WHERE workspace_id=?", data.Workspace.ID); err != nil {
			t.Error(err)
		}
	})
	view, err := repo.BoundedMetadataViewForWorkspacesForTesting(ctx, ws)
	if err != nil {
		t.Fatal(err)
	}
	r := view.metadataResidency
	r.requireCoverage = true
	// Keep the installed identity. Restore the source as soon as the
	// legacy read is refused, so a subsequent write can still run.
	withoutSource := func(run func()) {
		r.mu.Lock()
		source := r.logical[ws]
		delete(r.logical, ws)
		r.mu.Unlock()
		var once sync.Once
		restore := func() {
			once.Do(func() {
				r.mu.Lock()
				r.logical[ws] = source
				r.mu.Unlock()
			})
		}
		view.SetSkeletalReadObserverForTesting(func(string) { restore() })
		defer view.SetSkeletalReadObserverForTesting(nil)
		defer restore()
		run()
	}
	checkCancel := func() {
		if _, err := view.CancelWorkspaceDeletion(ctx, ws); !errors.Is(err, ErrWorkspacePurging) {
			t.Errorf("cancel during purge: %v", err)
		}
	}
	withoutSource(checkCancel)
	checkCancel()
	withoutSource(func() {
		if _, err := view.WorkspaceCredentialSecretIDs(ctx, ws); err == nil {
			t.Error("credential enumeration succeeded without a source")
		}
	})
	ids, err := view.WorkspaceCredentialSecretIDs(ctx, ws)
	if err != nil || !slices.Contains(ids, id) || len(slices.Compact(ids)) != len(ids) {
		t.Fatal("expected unique connector IDs after recovery")
	}
	for _, want := range []int64{1, 0} {
		if n, err := repo.DeleteConnectorSecrets(ctx, receipt.Target(), ids); err != nil || n != want {
			t.Fatalf("deleted %d, want %d", n, want)
		}
	}
	again, started, err := repo.BeginWorkspacePurge(ctx, ws, time.Now())
	if err != nil || !started || again.RequestRef != receipt.RequestRef || again.Status != WorkspacePurgePurging {
		t.Fatal("expected the original purge to resume")
	}
}
