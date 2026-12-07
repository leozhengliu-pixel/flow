package store

import (
	"encoding/json"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

func TestWorkspaceAuthorizationEpochScope(t *testing.T) {
	t.Setenv("FLOW_RECORD_JOURNAL", "on")
	f := journalScaleDatabase(t)
	checkWorkspaceAuthorizationEpochScope(t, f.SQLiteStore, f.data.Workspace.URLKey, f.data.Workspace.ID, f.data.Viewer, "p09-fixture-password")
	if f.dialect == "mysql" {
		t.Run("application", func(t *testing.T) {
			schema := newCaptureSchema(t, false)
			repo := openCaptureStore(t, schema.restricted, RecordJournalCaptureApplication)
			defer repo.Close()
			ws := createCaptureWorkspace(t, repo)
			data, ok := repo.WorkspaceMetadata(ws.key)
			if !ok || data.Viewer.ID == "" {
				t.Fatal("missing fixture owner")
			}
			checkWorkspaceAuthorizationEpochScope(t, repo, ws.key, ws.id, data.Viewer, "capture-fixture-password")
		})
	}
}

func TestMySQLAuthorizationEpochTriggerUpgrade(t *testing.T) {
	t.Setenv("FLOW_RECORD_JOURNAL", "on")
	t.Setenv("FLOW_BOUNDED_METADATA", "off")
	for _, mode := range []string{RecordJournalCaptureTriggers, RecordJournalCaptureApplication} {
		t.Run(mode, func(t *testing.T) {
			schema := newCaptureSchema(t, false)
			ctx := t.Context()
			previous := openCaptureStore(t, schema.privileged, RecordJournalCaptureTriggers)
			defer previous.Close()
			ws := createCaptureWorkspace(t, previous)
			generation := func(repo *SQLiteStore) string {
				t.Helper()
				var value string
				if err := repo.db.QueryRowContext(ctx, `SELECT generation FROM record_journal_mode WHERE id=1 AND enabled=1`).Scan(&value); err != nil {
					t.Fatal(err)
				}
				return value
			}
			before := generation(previous)
			const trigger = "flow_rj_workspace_metadata_records_update"
			if _, err := previous.db.ExecContext(ctx, `DELETE FROM schema_migrations WHERE version=?`, recordJournalScopedPolicyVersion); err != nil {
				t.Fatal(err)
			}
			for _, query := range []string{
				`INSERT INTO workspace_metadata_records(workspace_key,field,record_key,collection_order,data) SELECT workspace_key,'documents','upgrade-doc',0,'{"id":"upgrade-doc","title":"Before"}' FROM workspace_states`,
				`DROP TRIGGER ` + trigger,
				`CREATE TRIGGER ` + trigger + ` AFTER UPDATE ON workspace_metadata_records FOR EACH ROW
				 BEGIN IF NEW.field='documents' AND NEW.data<>OLD.data THEN
				 INSERT INTO workspace_authz_epochs(workspace_id,epoch) SELECT workspace_id,1 FROM workspace_states WHERE workspace_key=NEW.workspace_key
				 ON DUPLICATE KEY UPDATE epoch=epoch+1; END IF; END`,
			} {
				if _, err := previous.db.ExecContext(ctx, query); err != nil {
					t.Fatal(err)
				}
			}
			checkTitle := func(repo *SQLiteStore, title string, bump bool) {
				t.Helper()
				before, err := repo.AuthzEpoch(ctx, ws.id)
				if err != nil {
					t.Fatal(err)
				}
				raw, err := json.Marshal(domain.Document{ID: "upgrade-doc", Title: title})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := repo.db.ExecContext(ctx, `UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field='documents' AND record_key='upgrade-doc'`, raw, ws.key); err != nil {
					t.Fatal(err)
				}
				if after, err := repo.AuthzEpoch(ctx, ws.id); err != nil || (before != after) != bump {
					t.Fatalf("epoch %q -> %q, want advance=%t, err=%v", before, after, bump, err)
				}
			}
			// Establish the full new projection before isolating the title edit.
			checkTitle(previous, "Old trigger", true)
			previous.Close()
			config := schema.privileged
			if mode == RecordJournalCaptureApplication {
				config = schema.restricted
			}
			upgraded := openCaptureStore(t, config, mode)
			defer func() { upgraded.Close() }()
			if got := generation(upgraded); got != before {
				t.Fatal("scoped policy upgrade changed the journal generation")
			}
			if mode == RecordJournalCaptureApplication {
				checkTitle(upgraded, "Old trigger alongside application capture", true)
				if applied, err := upgraded.migrationApplied(ctx, recordJournalScopedPolicyVersion); err != nil || applied {
					t.Fatalf("migration with old triggers installed = %t, %v", applied, err)
				}
				dropper := openCaptureStore(t, schema.privileged, mode)
				defer dropper.Close()
				if err := dropper.DropRecordJournalTriggers(ctx); err != nil {
					t.Fatal(err)
				}
				upgraded.Close()
				upgraded = openCaptureStore(t, config, mode)
			}
			checkTitle(upgraded, "Scoped policy", false)
			if applied, err := upgraded.migrationApplied(ctx, recordJournalScopedPolicyVersion); err != nil || !applied {
				t.Fatalf("scoped migration = %t, %v", applied, err)
			}
		})
	}
	t.Run("coverage", testMySQLTriggerUpgradePreservesCoverage)
	t.Run("interrupted-swap", testMySQLTriggerUpgradeResumesCapture)
	t.Run("inline-policy-keys", func(t *testing.T) {
		schema := newCaptureSchema(t, false)
		ctx := t.Context()
		previous := openCaptureStore(t, schema.privileged, RecordJournalCaptureTriggers)
		defer previous.Close()
		ws := createCaptureWorkspace(t, previous)
		installPre47MySQLJournalTrigger(t, previous)
		previous.Close()
		upgraded := openCaptureStore(t, schema.privileged, RecordJournalCaptureTriggers)
		defer upgraded.Close()
		if applied, err := upgraded.migrationApplied(ctx, mysqlJournalInlinePolicyVersion); err != nil || !applied {
			t.Fatalf("inline policy migration = %t, %v", applied, err)
		}
		key := `quoted."\` + strings.Repeat("x", 16<<10)
		for _, step := range []struct {
			access, timezone string
			advance          bool
		}{
			{"public", "UTC", true},
			{"public", "Europe/Paris", false},
			{"restricted", "Europe/Paris", true},
		} {
			before, err := upgraded.AuthzEpoch(ctx, ws.id)
			if err != nil {
				t.Fatal(err)
			}
			raw, err := json.Marshal(map[string]domain.TeamSettings{key: {Access: step.access, Timezone: step.timezone}})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := upgraded.db.ExecContext(ctx, `UPDATE workspace_states SET data=JSON_SET(CONVERT(data USING utf8mb4),'$.teamSettings',CAST(? AS JSON)) WHERE workspace_key=?`, string(raw), ws.key); err != nil {
				t.Fatal(err)
			}
			if after, err := upgraded.AuthzEpoch(ctx, ws.id); err != nil || (before != after) != step.advance {
				t.Fatalf("epoch %q -> %q, want advance=%t, err=%v", before, after, step.advance, err)
			}
		}
	})
}

func checkWorkspaceAuthorizationEpochScope(t *testing.T, repo *SQLiteStore, workspace, workspaceID string, owner domain.User, password string) {
	t.Helper()
	ctx := t.Context()
	epoch := func(t *testing.T) string {
		t.Helper()
		value, err := repo.AuthzEpoch(ctx, workspaceID)
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	check := func(t *testing.T, bump bool, write func() error) {
		t.Helper()
		before := epoch(t)
		if err := write(); err != nil {
			t.Fatal(err)
		}
		if after := epoch(t); (after != before) != bump {
			t.Fatalf("epoch %q -> %q, want advance=%t", before, after, bump)
		}
	}
	put := func(field, key, raw string, order int) error {
		_, err := repo.db.ExecContext(ctx, `INSERT INTO workspace_metadata_records(workspace_key,field,record_key,collection_order,data) VALUES(?,?,?,?,?) ON CONFLICT(workspace_key,field,record_key) DO UPDATE SET data=excluded.data,collection_order=excluded.collection_order`, workspace, field, key, order, []byte(raw))
		return err
	}
	for _, test := range []struct {
		field, key, initial, edit, policy string
	}{
		{"documents", "epoch-doc", `{"id":"epoch-doc","title":"Before","content":"a","teamIds":["open"]}`, `{"id":"epoch-doc","title":"After","content":"b","teamIds":["open"]}`, `{"id":"epoch-doc","title":"After","content":"b","teamIds":["private"]}`},
		{"teams", "epoch-team", `{"id":"epoch-team","name":"Before"}`, `{"id":"epoch-team","name":"After"}`, `{"id":"epoch-team","name":"After","private":true}`},
		{"teamSettings", "epoch-team", `{"teamId":"epoch-team","access":"public","timezone":"UTC"}`, `{"teamId":"epoch-team","access":"public","timezone":"Europe/Paris"}`, `{"teamId":"epoch-team","access":"restricted","timezone":"Europe/Paris"}`},
		{"projects", "epoch-project", `{"id":"epoch-project","name":"Before","teamIds":["open"]}`, `{"id":"epoch-project","name":"After","teamIds":["open"]}`, `{"id":"epoch-project","name":"After","teamIds":["private"]}`},
		{"cycles", "epoch-cycle", `{"id":"epoch-cycle","name":"Before","teamId":"open"}`, `{"id":"epoch-cycle","name":"After","teamId":"open"}`, `{"id":"epoch-cycle","name":"After","teamId":"private"}`},
		{"apiKeys", "epoch-key", `{"id":"epoch-key","scopes":["read"],"name":"Before"}`, `{"id":"epoch-key","scopes":["read"],"name":"After","lastUsedAt":"2026-01-01T00:00:00Z"}`, `{"id":"epoch-key","scopes":[],"name":"After","lastUsedAt":"2026-01-01T00:00:00Z"}`},
		{"workspaceSettings", "requireTwoFactor", `false`, `false`, `true`},
		{"workspaceSettings", "fiscalMonth", `"January"`, `"February"`, ""},
		{"settings", "pulseDeliveryCursors", `{}`, `{"count":1}`, ""},
		{"labels", "epoch-label", `{"id":"epoch-label","name":"Before"}`, `{"id":"epoch-label","name":"After"}`, ""},
	} {
		t.Run(test.field+"/"+test.key, func(t *testing.T) {
			if test.field == "documents" {
				check(t, false, func() error { return put(test.field, test.key, test.initial, 0) })
			} else if err := put(test.field, test.key, test.initial, 0); err != nil {
				t.Fatal(err)
			}
			check(t, false, func() error { return put(test.field, test.key, test.edit, 1) })
			if test.policy != "" {
				check(t, true, func() error { return put(test.field, test.key, test.policy, 1) })
			}
		})
	}
	if version, _, err := repo.RecordVersion(ctx, workspace, RecordKey{"documents", "epoch-doc"}); err != nil || version != "3" {
		t.Fatalf("document version = %s, want 3, err=%v", version, err)
	}
	t.Run("restore document with an existing version", func(t *testing.T) {
		check(t, true, func() error {
			_, err := repo.db.ExecContext(ctx, `DELETE FROM workspace_metadata_records WHERE workspace_key=? AND field='documents' AND record_key='epoch-doc'`, workspace)
			return err
		})
		check(t, true, func() error {
			return put("documents", "epoch-doc", `{"id":"epoch-doc","title":"Restored","teamIds":["private"]}`, 0)
		})
	})
	t.Run("legacy inline document", func(t *testing.T) {
		var original []byte
		if err := repo.db.QueryRowContext(ctx, `SELECT data FROM workspace_states WHERE workspace_key=?`, workspace).Scan(&original); err != nil {
			t.Fatal(err)
		}
		var root map[string]json.RawMessage
		if err := json.Unmarshal(original, &root); err != nil {
			t.Fatal(err)
		}
		write := func(field, raw string) error {
			root[field] = json.RawMessage(raw)
			data, err := json.Marshal(root)
			if err != nil {
				return err
			}
			_, err = repo.db.ExecContext(ctx, `UPDATE workspace_states SET data=? WHERE workspace_key=?`, data, workspace)
			return err
		}
		check(t, true, func() error { return write("documents", `[{"id":"inline","title":"Before","teamIds":["open"]}]`) })
		check(t, false, func() error {
			return write("documents", `[{"id":"inline","title":"After","content":"edited","teamIds":["open"]}]`)
		})
		check(t, true, func() error {
			return write("documents", `[{"id":"inline","title":"After","restricted":true,"teamIds":["open"]}]`)
		})
		check(t, true, func() error {
			return put("documents", "inline", `{"id":"inline","title":"Split","teamIds":["private"]}`, 0)
		})
		if _, err := repo.db.ExecContext(ctx, `UPDATE workspace_states SET data=? WHERE workspace_key=?`, original, workspace); err != nil {
			t.Fatal(err)
		}
	})
	var token string
	check(t, true, func() error {
		var err error
		_, token, err = repo.Login(ctx, owner.Email, password)
		return err
	})
	hash := tokenHash(token)
	check(t, false, func() error {
		_, err := repo.db.ExecContext(ctx, `UPDATE auth_sessions SET last_seen_at=? WHERE token_hash=?`, "2026-01-01T00:00:00Z", hash)
		return err
	})
	check(t, true, func() error {
		_, err := repo.db.ExecContext(ctx, `UPDATE auth_session_security SET provider=? WHERE token_hash=?`, "saml", hash)
		return err
	})
	check(t, true, func() error {
		_, err := repo.db.ExecContext(ctx, `DELETE FROM auth_sessions WHERE token_hash=?`, hash)
		return err
	})
}
