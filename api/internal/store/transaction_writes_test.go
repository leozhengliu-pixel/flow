package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

func TestStatementMayDirtyDocumentsProof(t *testing.T) {
	safe := []struct {
		name  string
		query string
		args  []any
	}{
		{"issue_upsert", `INSERT INTO issue_records(workspace_key,id,title,data) VALUES(?,?,?,?) ON CONFLICT(workspace_key,id) DO UPDATE SET title=excluded.title`, []any{"ws", "i1", "t", []byte("{}")}},
		{"workspace_states_update", `UPDATE workspace_states SET data=? WHERE workspace_key=?`, []any{[]byte("{}"), "ws"}},
		{"agent_receipt", `INSERT INTO agent_run_keys(run_id,idem_key,workspace_key,result,created_at) VALUES(?,?,?,?,?)`, []any{"run", "key", "ws", []byte("{}"), 1}},
		{"project_patch_param", `UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field=? AND record_key=?`, []any{[]byte("{}"), "ws", "projects", "p1"}},
		{"project_patch_literal", `UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field='projects' AND record_key=?`, []any{[]byte("{}"), "ws", "p1"}},
		{"user_insert_param", `INSERT INTO workspace_metadata_records(workspace_key,field,record_key,collection_order,data) VALUES(?,?,?,?,?)`, []any{"ws", "users", "u1", 0, []byte("{}")}},
		{"user_insert_literal", `INSERT INTO workspace_metadata_records(workspace_key,field,record_key,collection_order,data) VALUES(?,'users',?,?,?) ON CONFLICT(workspace_key,field,record_key) DO UPDATE SET data=excluded.data`, []any{"ws", "u1", 0, []byte("{}")}},
		{"content_activity_insert", `INSERT INTO workspace_content_records(workspace_key,kind,resource_id,id,data) VALUES(?,?,?,?,?)`, []any{"ws", "activity", "i1", "a1", []byte("{}")}},
		{"content_issue_field_history_insert", `INSERT INTO workspace_content_records(workspace_key,kind,resource_id,id,created_at,data,owner_id,parent_id,status,next_attempt_at,record_version) VALUES (?,?,?,?,?,?,?,?,?,?,1) ON CONFLICT(workspace_key,kind,resource_id,id) DO UPDATE SET data=excluded.data`, []any{"ws", issueFieldHistoryKind, "i1", "i1", "2026-01-01T00:00:00Z", []byte("{}"), "", "", "", ""}},
		{"content_notification_update", `UPDATE workspace_content_records SET data=? WHERE workspace_key=? AND kind='notification' AND resource_id=? AND id=?`, []any{[]byte("{}"), "ws", "i1", "n1"}},
		{"delete_project_param", `DELETE FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND record_key=?`, []any{"ws", "projects", "p1"}},
		{"mysql_session_reset", `SET @flow_record_tx=''`, nil},
	}
	for _, tc := range safe {
		if statementMayDirtyDocuments(tc.query, tc.args) {
			t.Errorf("safe statement %s was conservatively flagged as dirtying documents", tc.name)
		}
	}

	unsafe := []struct {
		name  string
		query string
		args  []any
	}{
		{"doc_param", `UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field=? AND record_key=?`, []any{[]byte("{}"), "ws", "documents", "d1"}},
		{"doc_uppercase_mysql_collation", `UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field=? AND record_key=?`, []any{[]byte("{}"), "ws", "DOCUMENTS", "d1"}},
		{"doc_trailing_space_mysql_pad", `UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field=? AND record_key=?`, []any{[]byte("{}"), "ws", "documents ", "d1"}},
		{"doc_bytes_arg", `UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field=? AND record_key=?`, []any{[]byte("{}"), "ws", []byte("documents"), "d1"}},
		{"doc_literal", `UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field='documents' AND record_key=?`, []any{[]byte("{}"), "ws", "d1"}},
		{"metadata_no_field_predicate", `UPDATE workspace_metadata_records SET workspace_key=? WHERE workspace_key=?`, []any{"ws2", "ws1"}},
		{"metadata_updates_field_col", `UPDATE workspace_metadata_records SET field=? WHERE workspace_key=? AND field='projects' AND record_key=?`, []any{"documents", "ws", "p1"}},
		{"metadata_where_or", `UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field='projects' OR record_key=?`, []any{[]byte("{}"), "ws", "d1"}},
		{"metadata_insert_select", `INSERT INTO workspace_metadata_records(workspace_key,field,record_key,collection_order,data) SELECT workspace_key,field,record_key,collection_order,data FROM workspace_metadata_records`, nil},
		{"metadata_insert_multi_one_doc", `INSERT INTO workspace_metadata_records(workspace_key,field,record_key,collection_order,data) VALUES(?,?,?,?,?),(?,?,?,?,?)`, []any{"ws", "projects", "p1", 0, []byte("{}"), "ws", "documents", "d1", 0, []byte("{}")}},
		{"metadata_delete_all", `DELETE FROM workspace_metadata_records WHERE workspace_key=?`, []any{"ws"}},
		{"content_kind_documents", `INSERT INTO workspace_content_records(workspace_key,kind,resource_id,id,data) VALUES(?,?,?,?,?)`, []any{"ws", "documents", "", "d1", []byte("{}")}},
		{"content_unknown_kind", `INSERT INTO workspace_content_records(workspace_key,kind,resource_id,id,data) VALUES(?,?,?,?,?)`, []any{"ws", "custom", "", "c1", []byte("{}")}},
		{"raw_record_journal_dirty", `INSERT INTO record_journal_dirty(tx_id,workspace_key,field,record_key,source) VALUES(?,?,?,?,?)`, []any{"t", "ws", "documents", "d1", "workspace_metadata_records"}},
		{"raw_record_journal_context", `UPDATE record_journal_context SET keys=? WHERE id=1`, []any{"[]"}},
		{"multi_statement", `UPDATE issue_records SET title='a' WHERE id='1'; UPDATE workspace_metadata_records SET data='{}'`, nil},
		{"sql_comment", `UPDATE issue_records SET title='a' /* comment */ WHERE id='1'`, nil},
		{"cte_write", `WITH x AS (SELECT 1) UPDATE issue_records SET title='a' WHERE id='1'`, nil},
	}
	for _, tc := range unsafe {
		if !statementMayDirtyDocuments(tc.query, tc.args) {
			t.Errorf("unsafe statement %s was NOT flagged as possibly dirtying documents", tc.name)
		}
	}

	if statementTouchesAuthSession(`SET @flow_record_tx=''`) {
		t.Error("SET @flow_record_tx='' must not set touchedAuthSession")
	}
	if statementTouchesAuthSession(`DELETE d FROM record_journal_dirty d FORCE INDEX (PRIMARY) WHERE d.tx_id=?`) {
		t.Error("aliased DELETE FROM record_journal_dirty must not set touchedAuthSession")
	}
	if !statementTouchesAuthSession(`UPDATE auth_sessions SET expires_at=? WHERE token_hash=?`) {
		t.Error("UPDATE auth_sessions must set touchedAuthSession")
	}
	if !statementTouchesAuthSession(`UPDATE auth_users SET active=0 WHERE id=?`) {
		t.Error("UPDATE auth_users must set touchedAuthSession")
	}
	if statementMayAddJournalDirty(`DELETE d FROM record_journal_dirty d FORCE INDEX (PRIMARY) WHERE d.tx_id=?`) {
		t.Error("DELETE FROM record_journal_dirty must not count as adding dirty keys")
	}
	if statementMayAddJournalDirty(`DELETE d FROM record_journal_dirty d FORCE INDEX (PRIMARY) WHERE tx_id=? AND workspace_key=? AND field=? AND record_key IN (?)`) {
		t.Error("draining a group of dirty keys must not count as adding dirty keys")
	}
	if !statementMayAddJournalDirty(`DELETE d FROM record_journal_dirty d FORCE INDEX (PRIMARY) WHERE d.tx_id=?; UPDATE workspace_metadata_records SET data=?`) {
		t.Error("a second statement behind the drain must count as adding dirty keys")
	}
	if !statementMayAddJournalDirty(`INSERT INTO record_journal_dirty(tx_id,workspace_key,field,record_key,source) VALUES(?,?,?,?,?)`) {
		t.Error("INSERT INTO record_journal_dirty must count as adding dirty keys")
	}

	// lightRecipientActive: case-insensitive Go JSON semantics and strict fallback on non-objects/bad types.
	if active, ok := lightRecipientActive("webhooks", []byte(`{"Enabled":true,"URL":"https://example.test/ci"}`)); !ok || !active {
		t.Errorf("case-insensitive enabled webhook: active=%t ok=%t, want true/true", active, ok)
	}
	if active, ok := lightRecipientActive("webhooks", []byte(`{"Enabled":true,"URL":"   "}`)); !ok || active {
		t.Errorf("blank url webhook: active=%t ok=%t, want false/true", active, ok)
	}
	if _, ok := lightRecipientActive("webhooks", []byte(`null`)); ok {
		t.Error("null webhook row must fall back (ok=false)")
	}
	if _, ok := lightRecipientActive("webhooks", []byte(`{"enabled":"not-a-bool"}`)); ok {
		t.Error("invalid field type must fall back (ok=false)")
	}
	if active, ok := lightRecipientActive("loops", []byte(`{"Enabled":true,"Status":"active","TriggerType":"event"}`)); !ok || !active {
		t.Errorf("active event loop: active=%t ok=%t, want true/true", active, ok)
	}
	if active, ok := lightRecipientActive("integrationConnections", []byte(`{"Provider":"lark","Status":"connected"}`)); !ok || !active {
		t.Errorf("connected lark connection: active=%t ok=%t, want true/true", active, ok)
	}
}

func TestCheckpointAndJournalWrites(t *testing.T) {
	t.Run("checkpoint_raw_write_vs_non_doc_skip", func(t *testing.T) {

		f, view, ws := coldIncrementalFixture(t)
		ctx := t.Context()
		prevRecover := f.db.recoverDocumentCheckpoints.Swap(true)
		defer f.db.recoverDocumentCheckpoints.Store(prevRecover)
		prevViewRecover := view.db.recoverDocumentCheckpoints.Swap(true)
		defer view.db.recoverDocumentCheckpoints.Store(prevViewRecover)

		const docID = "ci-doc-0"
		now := time.Now().UnixMilli()
		if _, err := f.db.ExecContext(ctx, `INSERT INTO document_checkpoints(workspace_key,document_id,sequence_no,receipt,payload,total_bytes,first_at,updated_at) VALUES(?,?,1,?,?,?,?,?)`,
			ws, docID, idgen.New("rcpt_"), []byte(`{"delta":"test"}`), 16, now, now); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_, _ = f.db.ExecContext(context.Background(), `DELETE FROM document_checkpoints WHERE workspace_key=? AND document_id=?`, ws, docID)
		})

		// (a) Non-document project summary edit skips finishDocumentCheckpoint completely.
		cpQueries := 0
		obsCtx := WithSQLStatementObserver(ctx, func(q string) {
			if strings.Contains(q, "document_checkpoints") {
				cpQueries++
			}
		})
		if err := editSummary(summaryEditContext(obsCtx, f.data.Viewer), view, ws, "No doc touched", nil); err != nil {
			t.Fatalf("non-document project summary edit failed: %v", err)
		}
		if cpQueries != 0 {
			t.Fatalf("non-doc write ran %d document_checkpoints queries", cpQueries)
		}

		var docRaw []byte
		if err := f.db.QueryRowContext(ctx, `SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='documents' AND record_key=?`, ws, docID).Scan(&docRaw); err != nil {
			t.Fatal(err)
		}
		modifiedDoc := append(append([]byte(nil), docRaw...), ' ')

		// (b) Raw SQL write touching documents row STILL runs finishDocumentCheckpoint and refuses.
		for _, tc := range []struct {
			name  string
			query string
			args  []any
		}{
			{"explicit_documents_field", `UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field=? AND record_key=?`, []any{modifiedDoc, ws, "documents", docID}},
			{"no_field_predicate", `UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND record_key=?`, []any{modifiedDoc, ws, docID}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				tx, err := f.db.BeginTx(ctx, f.recordTxOptions())
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Rollback()
				if _, err := tx.ExecContext(ctx, tc.query, tc.args...); err != nil {
					t.Fatal(err)
				}
				if !tx.mayDirtyDocuments {
					t.Fatalf("%s did not set tx.mayDirtyDocuments", tc.name)
				}
				err = tx.Commit()
				if !errors.Is(err, ErrDocumentSavePendingCheckpoint) {
					t.Fatalf("%s commit err=%v, want ErrDocumentSavePendingCheckpoint", tc.name, err)
				}
			})
		}
	})

	t.Run("journal_hook_and_multipage", func(t *testing.T) {

		// (a) Hook adding a dirty key mid-flush disables short-page shortcut and drains everything.
		t.Run("commit_hook_adds_dirty_key", func(t *testing.T) {
			f, _, ws := coldIncrementalFixture(t)
			ctx := t.Context()
			extraID := idgen.New("hook-extra-")
			added := false
			var hook recordJournalCommitHook = func(hctx context.Context, tx *sqlTx, _ string, _ []RecordDelta) error {
				if added {
					return nil
				}
				added = true
				raw, _ := json.Marshal(domain.Favorite{ID: extraID, ResourceType: "project", ResourceID: "ci-project-05"})
				_, err := tx.ExecContext(hctx, `INSERT INTO workspace_metadata_records(workspace_key,field,record_key,collection_order,data) VALUES(?,'favorites',?,0,?) ON CONFLICT(workspace_key,field,record_key) DO UPDATE SET data=excluded.data`, ws, extraID, raw)
				return err
			}
			f.db.journalCommitHook.Store(&hook)
			defer f.db.journalCommitHook.Store(nil)

			firstID := idgen.New("hook-first-")
			raw, _ := json.Marshal(domain.Favorite{ID: firstID, ResourceType: "project", ResourceID: "ci-project-05"})
			tx, err := f.db.BeginTx(ctx, f.recordTxOptions())
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			if _, err := tx.ExecContext(ctx, `INSERT INTO workspace_metadata_records(workspace_key,field,record_key,collection_order,data) VALUES(?,'favorites',?,0,?)`, ws, firstID, raw); err != nil {
				t.Fatal(err)
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			if !added {
				t.Fatal("commit hook did not run")
			}
			var leftover int
			if err := f.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM record_journal_dirty WHERE workspace_key=?`, ws).Scan(&leftover); err != nil || leftover != 0 {
				t.Fatalf("leftover dirty rows=%d err=%v", leftover, err)
			}
			rows, err := f.db.QueryContext(ctx, `SELECT payload FROM record_journal WHERE workspace_id=?`, f.data.Workspace.ID)
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for rows.Next() {
				var payload []byte
				if err := rows.Scan(&payload); err != nil {
					rows.Close()
					t.Fatal(err)
				}
				if bytes.Contains(payload, []byte(extraID)) {
					found = true
				}
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
			if !found {
				t.Fatalf("hook-added key %s missing from record_journal", extraID)
			}
		})

		// (b) Multi-page (>128 dirty keys) flushes every page cleanly and leaves 0 dirty rows.
		t.Run("multipage_over_128", func(t *testing.T) {
			f, _, ws := coldIncrementalFixture(t)
			ctx := t.Context()
			const total = 135
			prefix := idgen.New("multipage-")
			tx, err := f.db.BeginTx(ctx, f.recordTxOptions())
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			for i := 0; i < total; i++ {
				id := fmt.Sprintf("%s-%03d", prefix, i)
				raw, _ := json.Marshal(domain.Favorite{ID: id, ResourceType: "project", ResourceID: "ci-project-05"})
				if _, err := tx.ExecContext(ctx, `INSERT INTO workspace_metadata_records(workspace_key,field,record_key,collection_order,data) VALUES(?,'favorites',?,?,?)`, ws, id, i, raw); err != nil {
					t.Fatal(err)
				}
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			var leftover int
			if err := f.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM record_journal_dirty WHERE workspace_key=?`, ws).Scan(&leftover); err != nil || leftover != 0 {
				t.Fatalf("leftover dirty rows=%d err=%v", leftover, err)
			}
			var versioned int
			if err := f.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM record_versions WHERE workspace_key=? AND field='favorites' AND record_key LIKE ? AND deleted=0`, ws, prefix+"%").Scan(&versioned); err != nil || versioned != total {
				t.Fatalf("versioned=%d want %d err=%v", versioned, total, err)
			}
		})

		// (c) Draining the page leaves later transactions free to mark their
		// own rows, also in MySQL's default isolation.
		t.Run("later_marks_do_not_wait", func(t *testing.T) {
			f, _, ws := coldIncrementalFixture(t)
			if f.dialect == "sqlite" {
				t.Skip("one writer at a time")
			}
			ctx := t.Context()
			for _, options := range []*sql.TxOptions{nil, f.recordTxOptions()} {
				tx, err := f.db.BeginTx(ctx, options)
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Rollback()
				id := idgen.New("drain-")
				raw, _ := json.Marshal(domain.Favorite{ID: id, ResourceType: "project", ResourceID: "ci-project-05"})
				if _, err := tx.ExecContext(ctx, `INSERT INTO workspace_metadata_records(workspace_key,field,record_key,collection_order,data) VALUES(?,'favorites',?,0,?)`, ws, id, raw); err != nil {
					t.Fatal(err)
				}
				if err := tx.flushRecordJournal(); err != nil {
					t.Fatal(err)
				}
				later, err := f.db.BeginTx(ctx, options)
				if err != nil {
					t.Fatal(err)
				}
				defer later.Rollback()
				wait, cancel := context.WithTimeout(ctx, 3*time.Second)
				_, err = later.ExecContext(wait, `INSERT INTO record_journal_dirty(tx_id,workspace_key,field,record_key,source) VALUES(?,?,'favorites',?,'workspace_metadata_records')`, idgen.New("rjt"), "other-"+ws, id)
				cancel()
				if err != nil {
					t.Fatalf("options=%+v: a later transaction waited for the drained page: %v", options, err)
				}
				if err := errors.Join(later.Rollback(), tx.Rollback()); err != nil {
					t.Fatal(err)
				}
			}
		})
	})
}
