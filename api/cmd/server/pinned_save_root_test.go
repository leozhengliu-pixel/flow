package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func TestPinnedSaveRoot(t *testing.T) {
	t.Run("local", func(t *testing.T) {
		f := pinnedRequestWorkspace(t, "redis", false)
		ws := f.data.Workspace.URLKey
		// A reload at the same revision may keep the creation overlay.
		bumpMetadataRevision(t, f.config, ws)
		if err := f.repository.ReloadWorkspaceFromSQLForTesting(t.Context(), ws); err != nil {
			t.Fatal(err)
		}
		trigger := f.repository.RecordJournalCapture() == store.RecordJournalCaptureTriggers
		version, title, content := f.doc.Version, f.doc.Title, f.doc.Content
		save := func(i int) {
			t.Helper()
			var sessions, stamps, roots atomic.Int32
			ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
				switch {
				case strings.Contains(q, "FROM auth_sessions CROSS JOIN workspace_states"):
					sessions.Add(1)
					for _, part := range []string{"record_journal_coverage", "metadata_catalog_relations", "document_checkpoints"} {
						if !strings.Contains(q, part) {
							t.Errorf("session query lost %s", part)
						}
					}
				case strings.Contains(q, "projects.live"):
					stamps.Add(1)
				}
				// Include any separate statement that reads these root fields.
				if strings.Contains(q, "workspace_states") && (strings.Contains(q, "_flowCollections") ||
					strings.Contains(q, "$.documents") || strings.Contains(q, "{documents}") ||
					strings.Contains(q, "$.projects") || strings.Contains(q, "{projects}")) {
					roots.Add(1)
				}
			})
			value := fmt.Sprintf("Saved %d", i)
			kind := pinnedSaveKind("title")
			if i%2 == 0 {
				title = value
			} else {
				kind, content = "text", value
			}
			got := decodeRecorder[domain.Document](t, f.patch(ctx, "/api/documents/"+f.doc.ID, kind.body(t, value)), http.StatusOK)
			version++
			if got.ID != f.doc.ID || got.Title != title || got.Content != content || got.Version != version {
				t.Fatalf("save %d returned %q version %d", i, got.Title, got.Version)
			}
			if trigger && (sessions.Load() != 1 || stamps.Load() != 1 || roots.Load() != 0) {
				t.Fatalf("save %d session=%d stamp=%d root checks=%d", i, sessions.Load(), stamps.Load(), roots.Load())
			}
		}
		for i := range 21 {
			save(i)
		}
		decodeRecorder[domain.Project](t, f.patch(t.Context(), "/api/projects/"+f.project.ID, `{"summary":"Edited project"}`), http.StatusOK)
		save(21)
		decodeRecorder[domain.Issue](t, f.patch(t.Context(), "/api/issue-records/"+f.issue.ID, `{"title":"Edited issue"}`), http.StatusOK)
		save(22)
		decodeRecorder[domain.TeamSettings](t, f.patch(t.Context(), "/api/teams/"+f.teamID+"/settings", `{"description":"Edited team"}`), http.StatusOK)
		// The team writer publishes from a new SQL snapshot.
		save(23)
		bumpMetadataRevision(t, f.config, ws)
		d := documentSaves{f.admin, f.host, ws, "/api/documents/" + f.doc.ID}
		_, token := d.session(f.admin)
		queries := 0
		ctx := store.WithSQLStatementObserver(t.Context(), func(string) { queries++ })
		if _, _, ok := f.repository.DocumentSaveSession(ctx, ws, f.doc.ID, f.data.Viewer.ID, token); ok || queries != 1 {
			t.Fatalf("stale session admission=%t statements=%d", ok, queries)
		}
	})
	t.Run("restore", func(t *testing.T) {
		f := pinnedRequestWorkspace(t, "redis", false)
		ws := f.data.Workspace.URLKey
		project := f.project
		project.SlugID = ""
		ids := [2]string{idgen.New("project_"), idgen.New("project_")}
		var entries [2]string
		if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.trash", "", nil, func(data *domain.Bootstrap) error {
			for i := range entries {
				project.ID, project.Name = ids[i], fmt.Sprintf("Restored %d", i)
				if err := appendTrash(data, "project", project.ID, project.Name, deletedProjectPayload{Project: project}); err != nil {
					return err
				}
				entries[i] = data.Trash[0].ID
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		path := "/api/documents/" + f.doc.ID
		d := documentSaves{f.admin, f.host, ws, path}
		_, token := d.session(f.admin)
		db := (&scaleDatabase{config: f.config}).sqlDB(t)
		defer db.Close()
		fixture := initiativeLinkFixture{scalePlatformFixture: f.scalePlatformFixture, key: ws}
		for i, entry := range entries {
			if i == 1 {
				// Keep the second restore inline independently of the restored IDs.
				inlineCollections(t, fixture, db, idgen.New("project_"), "projects")
			}
			restored := authRequest[domain.Project](t, f.admin, http.MethodPost, f.host.URL+"/api/trash/"+entry+"/restore", nil, ws, http.StatusOK)
			if restored.ID != ids[i] {
				t.Fatal("wrong project restored")
			}
			if i == 0 {
				bumpMetadataRevision(t, f.config, ws)
				if err := f.repository.ReloadWorkspaceFromSQLForTesting(t.Context(), ws); err != nil {
					t.Fatal(err)
				}
			}
			var queries, roots int
			ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
				queries++
				if strings.Contains(q, "_flowCollections") {
					roots++
				}
			})
			_, _, ok := f.repository.DocumentSaveSession(ctx, ws, f.doc.ID, f.data.Viewer.ID, token)
			if queries != 1 || ok != (i == 0) || (roots == 1) != (i == 1 || f.repository.RecordJournalCapture() == store.RecordJournalCaptureApplication) {
				t.Fatalf("restore %d session=%t queries=%d root checks=%d", i, ok, queries, roots)
			}
		}
		storedInline(t, fixture, db, "projects")
		head := f.maxJournalSeq(t)
		got := decodeRecorder[domain.Document](t, f.patch(t.Context(), path, `{"title":"After restore","content":"Stored text"}`), http.StatusOK)
		if got.ID != f.doc.ID || got.Title != "After restore" || got.Content != "Stored text" || got.Version != f.doc.Version+1 {
			t.Fatal("unexpected document after restore")
		}
		read := decodeRecorder[domain.Document](t, f.get(t.Context(), path), http.StatusOK)
		if read.Title != got.Title || read.Content != got.Content || read.Version != got.Version {
			t.Fatal("stored document differs")
		}
		rows, err := db.QueryContext(t.Context(), pinnedRequestRebind(f.config.Driver, "SELECT payload FROM record_journal WHERE workspace_id=? AND seq>?"), f.data.Workspace.ID, head)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		writes := 0
		for rows.Next() {
			var raw []byte
			var change store.CommittedChange
			if err := rows.Scan(&raw); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(raw, &change); err != nil {
				t.Fatal(err)
			}
			for _, record := range change.Records {
				if record.Key.Kind == "documents" && record.Key.ID == got.ID && !record.Deleted {
					writes++
				}
			}
		}
		if rows.Err() != nil || writes != 1 {
			t.Fatalf("journal document writes=%d err=%v", writes, rows.Err())
		}
	})
}

// The session, workspace and authorization epoch must come from one
// statement. Check the key access in that statement with a populated table.
func TestDocumentSaveSessionPlan(t *testing.T) {
	f := pinnedRequestWorkspace(t, "redis", false)
	ctx := t.Context()
	ws, id := f.data.Workspace.URLKey, f.data.Workspace.ID
	d := documentSaves{f.admin, f.host, ws, "/api/documents/" + f.doc.ID}
	_, token := d.session(f.admin)
	db := (&scaleDatabase{config: f.config}).sqlDB(t)
	defer db.Close()
	mysql := f.config.Driver == "mysql" && f.repository.RecordJournalCapture() == store.RecordJournalCaptureTriggers
	if mysql {
		prefix := strings.ReplaceAll(idgen.New("plan-"), "_", "-") + "-"
		defer func() {
			if _, err := db.ExecContext(ctx, "DELETE FROM workspace_authz_epochs WHERE workspace_id LIKE ?", prefix+"%"); err != nil {
				t.Error(err)
			}
		}()
		for start := 0; start < 4000; start += 200 {
			args := make([]any, 200)
			for i := range args {
				args[i] = fmt.Sprintf("%s%d", prefix, start+i)
			}
			if _, err := db.ExecContext(ctx, "INSERT INTO workspace_authz_epochs(workspace_id,epoch) VALUES "+strings.TrimSuffix(strings.Repeat("(?,1),", len(args)), ","), args...); err != nil {
				t.Fatal(err)
			}
		}
	}
	var query string
	var args []any
	calls := 0
	observe := store.WithSQLStatementArgsObserverForTesting(ctx, func(q string, values []any) {
		calls++
		query, args = q, values
	})
	policy, check, ok := f.repository.DocumentSaveSession(observe, ws, f.doc.ID, f.data.Viewer.ID, token)
	if !ok || policy.Workspace.ID != id || calls != 1 {
		t.Fatalf("session returned row=%t calls=%d", ok, calls)
	}
	if f.config.Driver != "sqlite" && f.repository.RecordJournalCapture() == store.RecordJournalCaptureTriggers {
		if epoch, err := f.repository.AuthzEpoch(ctx, id); err != nil || epoch == "" || epoch != check.Epoch {
			t.Fatalf("session epoch mismatch: %v", err)
		}
	}
	if !mysql {
		return
	}
	var plan []byte
	if err := db.QueryRowContext(ctx, "EXPLAIN FORMAT=JSON "+query, args...).Scan(&plan); err != nil {
		t.Fatal(err)
	}
	// Inspect only the epoch table. The plan can contain bound values.
	var result struct {
		Block struct {
			Subqueries []struct {
				Block struct {
					Table struct {
						Name   string `json:"table_name"`
						Access string `json:"access_type"`
						Key    string `json:"key"`
						Rows   int    `json:"rows_examined_per_scan"`
					} `json:"table"`
				} `json:"query_block"`
			} `json:"select_list_subqueries"`
		} `json:"query_block"`
	}
	if err := json.Unmarshal(plan, &result); err != nil {
		t.Fatal(err)
	}
	for _, sub := range result.Block.Subqueries {
		table := sub.Block.Table
		if table.Name == "a" {
			if table.Key != "PRIMARY" || table.Access != "const" && table.Access != "eq_ref" || table.Rows != 1 {
				t.Errorf("epoch key=%s access=%s rows=%d", table.Key, table.Access, table.Rows)
			}
			return
		}
	}
	t.Fatal("epoch lookup missing from session plan")
}
