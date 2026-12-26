package store

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

type identityPlanFixture struct {
	*SQLiteStore
	key, id, user, token, event, epoch, queued string
}

// Bulk-load independent workspaces. The last event in the first 2,000
// workspaces awaits numbering. The single-workspace control puts the same
// 50,000 events in one settled workspace instead.
func seedIdentityPlans(t *testing.T, ctx context.Context, s *SQLiteStore, single bool) identityPlanFixture {
	t.Helper()
	prefix := strings.ReplaceAll(idgen.New("plan-"), "_", "-") + "-"
	w := prefix + "4999"
	f := identityPlanFixture{s, w, w + "-id", w + "-user", idgen.New("session-"), w + "-10", "", prefix + "0999"}
	if single {
		f.queued = ""
	}
	db := s.db.DB
	if err := s.EnsureChatIntegrationsSchema(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		// Remove the inputs first. Their delete triggers can recreate the
		// version, dirty and epoch rows below.
		for _, pair := range []string{
			"webhook_deliveries workspace_key", "post_commit_jobs workspace_key", "chat_jobs workspace_key", "chat_integrations workspace_key", "domain_event_sequencing workspace_id",
			"record_journal_events workspace_id", "record_journal workspace_id", "domain_events workspace_id",
			"record_journal_event_pending workspace_id", "workspace_content_records workspace_key",
			"workspace_metadata_records workspace_key", "metadata_search_documents workspace_key",
			"metadata_catalog_relations workspace_key", "metadata_catalog_collections workspace_key",
			"workspace_memberships workspace_id", "auth_sessions user_id", "auth_users id", "workspace_states workspace_key",
			"workspace_cache_revisions workspace_key", "record_versions workspace_key", "metadata_field_versions workspace_key", "record_journal_dirty workspace_key",
			"workspace_authz_epochs workspace_id", "workspace_event_seq workspace_id", "workspace_record_journal_heads workspace_id",
		} {
			table, key, _ := strings.Cut(pair, " ")
			if _, err := db.ExecContext(cleanup, "DELETE FROM "+table+" WHERE "+key+" LIKE ?", prefix+"%"); err != nil {
				t.Errorf("cleanup %s: %v", table, err)
			}
		}
	})
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := tx.ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	const digits = "(SELECT 0 n UNION ALL SELECT 1 UNION ALL SELECT 2 UNION ALL SELECT 3 UNION ALL SELECT 4 UNION ALL SELECT 5 UNION ALL SELECT 6 UNION ALL SELECT 7 UNION ALL SELECT 8 UNION ALL SELECT 9)"
	keysSQL := " FROM (SELECT CONCAT(CONVERT(? USING utf8mb4),a.n,b.n,c.n,d.n) k FROM " + digits + " a CROSS JOIN " + digits + " b CROSS JOIN " + digits + " c CROSS JOIN " + digits + " d WHERE a.n<5) plan_keys"
	eventsSQL := digits
	headSQL := "IF(RIGHT(k,4)<'2000',9,10)"
	workspaces, pending, queued, jobs := 5000, 4500, 2000, 20000
	if single {
		keysSQL = " FROM (SELECT CONCAT(CONVERT(? USING utf8mb4),'4999') k) plan_keys"
		eventsSQL = "(SELECT 10000*a.n+1000*b.n+100*c.n+10*d.n+e.n n FROM " + digits + " a CROSS JOIN " + digits + " b CROSS JOIN " + digits + " c CROSS JOIN " + digits + " d CROSS JOIN " + digits + " e WHERE a.n<5)"
		headSQL = "50000"
		workspaces, pending, queued, jobs = 1, 0, 0, 4
	}
	exec(`INSERT INTO auth_users(id,name,display_name,password_hash,created_at,updated_at)
 SELECT CONCAT(k,'-user'),'Plan','Plan','','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z'`+keysSQL, prefix)
	exec(`INSERT INTO auth_sessions(token_hash,user_id,expires_at,created_at,last_seen_at) VALUES(?,?,?,?,?)`,
		tokenHash(f.token), f.user, time.Now().UTC().Add(time.Hour).Format(time.RFC3339), "2026-01-01T00:00:00Z", "2026-01-01T00:00:00Z")
	exec(`INSERT INTO workspace_states(workspace_key,workspace_id,data,updated_at)
 SELECT k,CONCAT(k,'-id'),JSON_OBJECT('workspace',JSON_OBJECT('urlKey',k,'id',CONCAT(k,'-id')),
 '_flowCollections',JSON_OBJECT('projects','array','documents','array','users','array','webhooks','array','cycleSettings','map')),'2026-01-01T00:00:00Z'`+keysSQL, prefix)
	exec(`INSERT INTO workspace_memberships(workspace_id,user_id,role,joined_at)
 SELECT CONCAT(k,'-id'),CONCAT(k,'-user'),'admin','2026-01-01T00:00:00Z'`+keysSQL, prefix)
	for i, id := range []string{"project_one", "project_two", "project_three"} {
		raw, err := json.Marshal(domain.Project{ID: id})
		if err != nil {
			t.Fatal(err)
		}
		exec(`INSERT INTO workspace_metadata_records(workspace_key,field,record_key,collection_order,data)
  SELECT k,'projects',?,?,?`+keysSQL, id, i, raw, prefix)
	}
	exec(`INSERT INTO workspace_metadata_records(workspace_key,field,record_key,collection_order,data)
 VALUES (?,'users',?,0,JSON_OBJECT('id',CONVERT(? USING utf8mb4))),(?,'webhooks','hook',0,'{"id":"hook"}'),(?,'documents','doc',0,'{"id":"doc","title":"plan"}')`, w, f.user, f.user, w, w)
	exec(`INSERT INTO workspace_metadata_records(workspace_key,field,record_key,collection_order,data)
 VALUES (?,'cycleSettings','team',0,'{"enabled":true,"autoAddActive":true}')`, w)
	exec(`INSERT INTO workspace_content_records(workspace_key,kind,resource_id,id,created_at,data,owner_id)
 VALUES (?,'notification','','notice','2026-01-01T00:00:00Z',JSON_OBJECT('id','notice','recipientId',CONVERT(? USING utf8mb4),'actor',JSON_OBJECT('id',CONVERT(? USING utf8mb4))),?)`, w, f.user, f.user, f.user)
	exec(`INSERT INTO workspace_content_records(workspace_key,kind,resource_id,id,created_at,data,status)
 VALUES (?,'delivery','','delivery','2026-01-01T00:00:00Z','{"id":"delivery","notificationId":"notice","status":"pending"}','pending')`, w)
	exec(`INSERT INTO chat_integrations(connection_id,workspace_key,provider,app_id,tenant_key,payload) VALUES(?,?,'plan',?,?,'{}')`, w, w, w, w)
	// Both directory probes require complete collections, including the
	// projects in the workspace whose last event awaits numbering.
	exec(`INSERT INTO metadata_catalog_collections(workspace_key,field,last_record_key,started,phase,omissions,digest,revision)
 SELECT DISTINCT workspace_key,field,'',1,2,0,'','' FROM workspace_metadata_records WHERE workspace_key IN (?,NULLIF(?,''))`, w, f.queued)
	exec(`INSERT IGNORE INTO metadata_catalog_relations(workspace_key,field,record_key,relation,value_hash,value) VALUES(?,'documents','doc','id',?,'doc')`, w, metadataFingerprint([]byte("doc")))
	exec(`INSERT INTO metadata_search_documents(workspace_key,field,record_key,content) VALUES(?,'documents','doc','plan') ON DUPLICATE KEY UPDATE content='plan'`, w)
	// Populate sidecars also on servers configured for application capture.
	exec(`INSERT INTO workspace_authz_epochs(workspace_id,epoch) SELECT CONCAT(k,'-id'),1`+keysSQL+" WHERE 1=1 ON DUPLICATE KEY UPDATE epoch=1", prefix)
	exec(`INSERT INTO record_versions(workspace_key,field,record_key,version,deleted) SELECT k,'@core','root',1,0`+keysSQL+" WHERE 1=1 ON DUPLICATE KEY UPDATE version=1", prefix)
	exec(`INSERT INTO record_versions(workspace_key,field,record_key,version,deleted)
 SELECT workspace_key,field,record_key,1,0 FROM workspace_metadata_records WHERE workspace_key LIKE ? ON DUPLICATE KEY UPDATE version=1`, prefix+"%")
	for _, table := range []string{"workspace_event_seq", "workspace_record_journal_heads"} {
		exec("INSERT INTO "+table+"(workspace_id,head,pruned) SELECT CONCAT(k,'-id'),"+headSQL+",0"+keysSQL, prefix)
	}
	if err := tx.QueryRowContext(ctx, "SELECT CONCAT(generation,':1') FROM record_journal_mode WHERE id=1 AND enabled=1 AND capturing=1").Scan(&f.epoch); err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO domain_events(id,workspace_id,seq,event_type,aggregate_id,aggregate_field,actor_id,payload,created_at)
 SELECT CONCAT(k,'-',n+1),CONCAT(k,'-id'),IF(n=9 AND RIGHT(k,4)<'2000',NULL,n+1),'project.updated','project_one','projects',CONCAT(k,'-user'),'{}','2026-01-01T00:00:00Z'`+keysSQL+" CROSS JOIN "+eventsSQL+" events_per_key", prefix)
	exec(`INSERT INTO record_journal(id,workspace_id,seq,authz_epoch,payload,created_at) SELECT id,workspace_id,seq,?,payload,created_at FROM domain_events WHERE id LIKE ?`, f.epoch, prefix+"%")
	exec(`INSERT INTO record_journal_events(event_id,journal_id,workspace_id) SELECT id,id,workspace_id FROM record_journal WHERE id LIKE ?`, prefix+"%")
	exec(`INSERT INTO domain_event_sequencing(workspace_id,event_id,created_ms) SELECT workspace_id,id,1 FROM record_journal WHERE id LIKE ? AND seq IS NULL`, prefix+"%")
	exec(`INSERT INTO post_commit_jobs(id,workspace_key,kind,due_at,data)
 SELECT CONCAT('pg',SHA2(CONCAT(workspace_id,CHAR(0),'project_one'),256),':',id),LEFT(workspace_id,LENGTH(workspace_id)-3),?,1,
 JSON_OBJECT('subject',id,'ids',JSON_ARRAY('project_one')) FROM record_journal WHERE id LIKE ? AND (seq BETWEEN 7 AND 10 OR seq IS NULL)`, PostCommitProjectProgress, prefix+"%")
	exec("UPDATE post_commit_jobs SET claim_token='held' WHERE id=?", "pg"+progressJobKey(f.id, "project_one")+":"+f.event)
	exec("DELETE FROM record_journal_event_pending WHERE workspace_id LIKE ?", prefix+"%")
	// Every tenth workspace reaches the journal arm even if the optimizer
	// short-circuits on pending markers. Include both queued and settled rows.
	exec(`INSERT INTO record_journal_event_pending(tx_id,event_id,workspace_id)
 SELECT '',CONCAT(k,'-pending'),CONCAT(k,'-id')`+keysSQL+" WHERE RIGHT(k,1)<>'9'", prefix)
	exec("DELETE FROM record_journal_dirty WHERE workspace_key LIKE ?", prefix+"%")
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	for _, check := range []struct {
		table, column string
		n             int
	}{
		{"workspace_states", "workspace_key", workspaces}, {"workspace_memberships", "workspace_id", workspaces}, {"workspace_authz_epochs", "workspace_id", workspaces},
		{"workspace_event_seq", "workspace_id", workspaces}, {"workspace_record_journal_heads", "workspace_id", workspaces},
		{"domain_events", "id", 50000}, {"record_journal", "id", 50000}, {"record_journal_events", "event_id", 50000},
		{"record_journal_event_pending", "workspace_id", pending}, {"domain_event_sequencing", "workspace_id", queued}, {"post_commit_jobs", "workspace_key", jobs},
	} {
		var n int
		if err := db.QueryRowContext(ctx, fmt.Sprintf("SELECT COUNT(*) FROM %s WHERE %s LIKE ?", check.table, check.column), prefix+"%").Scan(&n); err != nil || n != check.n {
			t.Fatalf("%s: %d, want %d: %v", check.table, n, check.n, err)
		}
	}
	f.analyzeIdentityPlans(t, ctx)
	return f
}

func (f identityPlanFixture) analyzeIdentityPlans(t *testing.T, ctx context.Context) {
	t.Helper()
	rows, err := f.db.DB.QueryContext(ctx, `ANALYZE TABLE workspace_states,workspace_memberships,workspace_authz_epochs,workspace_event_seq,
 workspace_record_journal_heads,domain_events,record_journal,record_journal_events,record_journal_event_pending,domain_event_sequencing,
 post_commit_jobs,record_versions,workspace_metadata_records,auth_users,auth_sessions,metadata_search_documents`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var table, op, kind, msg string
		if err := rows.Scan(&table, &op, &kind, &msg); err != nil {
			t.Fatal(err)
		}
		if kind == "Error" || kind == "status" && msg != "OK" {
			t.Fatalf("%s: %s", table, msg)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
}

func (f identityPlanFixture) settleIdentityPlans(t *testing.T, ctx context.Context) {
	t.Helper()
	pattern := strings.TrimSuffix(f.key, "4999") + "%"
	for _, change := range []struct {
		sql  string
		want int64
	}{
		{"UPDATE domain_events SET seq=10 WHERE workspace_id LIKE ? AND seq IS NULL", 2000},
		{"UPDATE record_journal SET seq=10 WHERE workspace_id LIKE ? AND seq IS NULL", 2000},
		{"UPDATE workspace_event_seq SET head=10 WHERE workspace_id LIKE ? AND head=9", 2000},
		{"UPDATE workspace_record_journal_heads SET head=10 WHERE workspace_id LIKE ? AND head=9", 2000},
		{"DELETE FROM domain_event_sequencing WHERE workspace_id LIKE ?", 2000},
		{"DELETE FROM record_journal_event_pending WHERE workspace_id LIKE ?", 4500},
	} {
		result, err := f.db.DB.ExecContext(ctx, change.sql, pattern)
		if err != nil {
			t.Fatal(err)
		}
		if n, err := result.RowsAffected(); err != nil || n != change.want {
			t.Fatalf("%s: %d rows, want %d: %v", change.sql, n, change.want, err)
		}
	}
	var gaps int
	if err := f.db.DB.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM record_journal_event_pending)
		+(SELECT COUNT(*) FROM record_journal WHERE seq IS NULL)
		+(SELECT COUNT(*) FROM domain_event_sequencing)`).Scan(&gaps); err != nil || gaps != 0 {
		t.Fatalf("settled fixture: %d markers, want zero: %v", gaps, err)
	}
	f.analyzeIdentityPlans(t, ctx)
}

func seedIdentityRegistry(t *testing.T, ctx context.Context, base scaleFixture) string {
	t.Helper()
	home := base.data.Workspace.URLKey
	client := idgen.New("flow_client_plan-")
	if err := base.MutateWorkspace(WithMetadataFields(WithColdWork(ctx, "registry fixture"), "oauthApplications"), home, "test.app_registry", "", nil, func(data *domain.Bootstrap) error {
		data.OAuthApplications = []domain.OAuthApplication{{ID: "plan", ClientID: client, Name: "Registry", Scopes: []string{"read"}}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return scaleApplicationAccessRow(t, base, home, string(mustMarshalScaleApplication(t, domain.ApplicationInstallation{
		UserID: "app_plan", ClientID: client, WorkspaceKey: home, Active: true, AllPublicTeams: true, Scopes: []string{"read", "write"},
	})))
}
