package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

const unrelatedToolPrefix = "tool-unrelated-"

type commentToolRead struct {
	query string
	args  []any
}

// Replay outside the tool call. The marked issues and their comments never
// change, so the same rows match without taking the writer's locks again.
func (read commentToolRead) unrelatedRows(t *testing.T, db *sql.DB, driver string) int {
	t.Helper()
	query := strings.TrimSuffix(strings.TrimSuffix(read.query, " FOR UPDATE"), " FOR SHARE")
	rows, err := db.QueryContext(t.Context(), pinnedRequestRebind(driver, query), read.args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}
	values := make([]sql.RawBytes, len(columns))
	dest := make([]any, len(columns))
	for i := range values {
		dest[i] = &values[i]
	}
	count := 0
	for rows.Next() {
		if err := rows.Scan(dest...); err != nil {
			t.Fatal(err)
		}
		for _, value := range values {
			if bytes.Contains(value, []byte(unrelatedToolPrefix)) {
				count++
				break
			}
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return count
}

func (f commentToolFixture) scopedParents() map[string]string {
	return map[string]string{"document": f.document, "milestone": f.milestone, "project update": f.projectUpdate, "initiative update": f.initiativeUpdate}
}

// Save's usual catalog omits documents and updates. Exercise its writer
// with those parents already visible, including milestone replies that the
// issue argument resolver doesn't hydrate. Use the public delete tool where
// it can resolve the target itself.
func (f commentToolFixture) changeComment(ctx context.Context, actor mcpActor, data domain.Bootstrap, kind, operation, id string) (any, error) {
	ctx = mcpRouteContext(ctx, actor)
	if operation == "delete" && kind != "milestone" {
		return f.service.callFlowTool(ctx, actor, "delete_comment", map[string]any{"id": id})
	}
	ctx, finish := beginMetadataOutputReads(store.WithColdTool(ctx))
	defer finish()
	ctx = withToolWriteAccess(ctx, actor, data)
	if operation == "delete" {
		return f.service.mutateAnyComment(ctx, actor, data, id, "", nil, operation)
	}
	mention := map[string]any{"type": "mention", "attrs": map[string]any{"mentionType": "user", "id": f.people["author"].ID}}
	args := map[string]any{"body": "Changed", "bodyData": map[string]any{"type": "doc", "content": []any{map[string]any{"type": "paragraph", "content": []any{mention}}}}}
	switch operation {
	case "create":
		field := map[string]string{"document": "documentId", "milestone": "milestoneId", "project update": "statusUpdateId", "initiative update": "statusUpdateId"}[kind]
		args[field] = f.scopedParents()[kind]
	case "reply":
		args["parentId"] = id
	case "update":
		args["id"] = id
	}
	return f.service.saveMCPComment(ctx, actor, data, args)
}

func TestCommentToolSkipsUnrelatedIssues(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo := openScaleServerTestStore(t, config)
	f := commentToolFixtureWithStore(t, repo)
	db := openOutageVerificationDB(t, config)
	actor := mcpActor{WorkspaceKey: f.key, User: f.data.Viewer, APIKey: domain.APIKey{Scopes: []string{"read", "write", "initiative:write"}}}
	operations := []string{"create", "reply", "update", "delete"}
	id := f.write(t, actor.User, operations)
	const size = 300
	if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), f.key, "test.comment_scope", "", nil, func(data *domain.Bootstrap) error {
		now := time.Now().UTC()
		for i := range size {
			key := fmt.Sprintf("%s%d", unrelatedToolPrefix, i)
			data.Issues = append(data.Issues, domain.Issue{ID: key, Identifier: fmt.Sprintf("CMT-%d", i+1),
				Title: key, Team: data.Teams[0], State: data.States[0], Creator: actor.User, Version: 1, CreatedAt: now, UpdatedAt: now})
			data.Comments[key] = []domain.Comment{{ID: key + "-comment", Body: key, User: actor.User, Version: 1, CreatedAt: now}}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"issue_records WHERE", "workspace_content_records WHERE kind='comment' AND"} {
		read := commentToolRead{"SELECT id FROM " + table + " workspace_key=?", []any{f.key}}
		if n := read.unrelatedRows(t, db, config.Driver); n != size {
			t.Fatalf("seeded %d unrelated rows in %s, want %d", n, table, size)
		}
	}
	data, ok := repo.BootstrapForContext(workspaceFixtureContext(t.Context()), f.key)
	if !ok {
		t.Fatal("missing fixture")
	}
	for kind := range f.scopedParents() {
		for _, op := range operations {
			t.Run(kind+"/"+op, func(t *testing.T) {
				var mu sync.Mutex
				var statements int
				var reads []commentToolRead
				ctx := store.WithSQLStatementArgsObserverForTesting(t.Context(), func(q string, args []any) {
					mu.Lock()
					defer mu.Unlock()
					statements++
					q = strings.TrimSpace(q)
					if (strings.HasPrefix(q, "SELECT ") || strings.HasPrefix(q, "WITH ")) &&
						(strings.Contains(q, " issue_records ") || strings.Contains(q, " workspace_content_records ")) {
						reads = append(reads, commentToolRead{q, slices.Clone(args)})
					}
				})
				result, err := f.changeComment(ctx, actor, data, kind, op, id(kind, op))
				mu.Lock()
				total, observed := statements, slices.Clone(reads)
				mu.Unlock()
				var issues, content, locked int
				for _, read := range observed {
					n := read.unrelatedRows(t, db, config.Driver)
					if strings.Contains(read.query, " workspace_content_records ") {
						content += n
					} else {
						issues += n
					}
					if strings.Contains(read.query, " FOR UPDATE") || strings.Contains(read.query, " FOR SHARE") {
						locked += n
					}
				}
				t.Logf("%s statements=%d selects=%d unrelated issues=%d content=%d locked=%d", config.Driver, total, len(observed), issues, content, locked)
				if total == 0 || (kind == "milestone" || kind == "document") && len(observed) == 0 || issues+content+locked != 0 {
					t.Error("want observed statements with zero unrelated rows read or locked")
				}
				if kind == "milestone" {
					// The issue writer has no milestone grant for a post and
					// no issue version for an edit or deletion.
					if op == "create" || op == "reply" {
						if fmt.Sprint(err) != mcpForbidden().Error() {
							t.Fatalf("expected refused post, got %v", err)
						}
					} else if !errors.Is(err, store.ErrConcurrentWrite) {
						t.Fatalf("expected missing issue conflict, got %v", err)
					}
				} else if err != nil || result == nil {
					t.Fatalf("comment write failed: %v", err)
				}
			})
		}
	}
}

// Run both dispatches against the same identities, parents and comment IDs.
// Restore the lists between runs so even the deleted threads are identical.
func TestCommentToolScopeDifferential(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo := openScaleServerTestStore(t, config)
	f := commentToolFixtureWithStore(t, repo)
	reader := scaleTriageWriterFixture{reader: &scaleDatabase{config: config, reader: openOutageVerificationDB(t, config)}}
	id := f.write(t, f.data.Viewer, []string{"reply", "update", "delete", "refused", "application"})
	parents := []string{"document", "milestone", "project update", "initiative update"}
	ctx := workspaceFixtureContext(t.Context())
	baseline, ok := repo.BootstrapForContext(ctx, f.key)
	if !ok {
		t.Fatal("missing comment parents")
	}
	lists := map[string][]domain.Comment{}
	f.lists(&baseline, func(kind string, items *[]domain.Comment) {
		// The administrator edits their own comment and moderates another
		// author's threads, both directly and through an application.
		for i, item := range *items {
			if item.ID == id(kind, "delete") || item.ID == id(kind, "application") {
				(*items)[i].User = f.people["author"]
			}
		}
		lists[kind] = slices.Clone(*items)
	})
	repo.SetWebhookSink(nil)
	repo.SetRealtimeSink(nil)
	run := func(legacy bool) string {
		t.Helper()
		if err := repo.MutateWorkspace(ctx, f.key, "test.comment_reset", "", nil, func(data *domain.Bootstrap) error {
			f.lists(data, func(kind string, items *[]domain.Comment) { *items = slices.Clone(lists[kind]) })
			data.Webhooks = []domain.Webhook{{ID: "comment-hook", Enabled: true, URL: "https://example.invalid/hook"}}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		call := t.Context()
		if legacy {
			call = store.WithUnscopedCommentForTesting(call)
		}
		started := time.Now().UTC()
		ws := f.data.Workspace.ID
		events := func() [][]any {
			return reader.rows(t, "SELECT id,event_type,aggregate_id,payload,previous_values FROM domain_events WHERE workspace_id=? ORDER BY created_at,id", ws)
		}
		before := len(events())
		audit := func() [][]any {
			return reader.rows(t, "SELECT actor_type,actor_id,user_id,actor,action,resource_type,resource_id,result,metadata FROM audit_events WHERE workspace_id=? ORDER BY seq", ws)
		}
		priorAudit := len(audit())
		var hooks, live []json.RawMessage
		var mu sync.Mutex
		repo.SetWebhookSink(func(_ string, e domain.DomainEvent) {
			mu.Lock()
			defer mu.Unlock()
			hooks = append(hooks, discussionRoutesEnvelope(t, []any{e, e.ActorID, e.Snapshot}))
		})
		repo.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) {
			mu.Lock()
			defer mu.Unlock()
			live = append(live, discussionRoutesEnvelope(t, e))
		})
		defer repo.SetWebhookSink(nil)
		defer repo.SetRealtimeSink(nil)
		var replies []any
		actor := mcpActor{WorkspaceKey: f.key, User: f.data.Viewer, APIKey: domain.APIKey{Scopes: []string{"read", "write", "initiative:write"}}}
		for _, kind := range parents {
			for _, op := range []string{"create", "reply", "update"} {
				result, err := f.changeComment(call, actor, baseline, kind, op, id(kind, op))
				if (err == nil) != (kind != "milestone") {
					t.Fatalf("legacy=%t %s %s: %v", legacy, kind, op, err)
				}
				if err == nil {
					comment, ok := result.(domain.Comment)
					if !ok || comment.User.ID != actor.User.ID || !slices.Equal(mentionKinds(comment.BodyData), []string{"user:" + f.people["author"].ID}) ||
						op == "reply" && optionalID(comment.ParentID) != id(kind, op) || op == "update" && (comment.ID != id(kind, op) || comment.Version != 2) {
						t.Fatalf("legacy=%t %s %s: unexpected comment identity, parent, version or mention", legacy, kind, op)
					}
				}
				answer, _ := mcpToolCallResult(result, publicToolError(call, "save_comment", err), nil)
				replies = append(replies, answer)
			}
			if kind == "milestone" {
				result, err := f.changeComment(call, actor, baseline, kind, "delete", id(kind, "delete"))
				if !errors.Is(err, store.ErrConcurrentWrite) {
					t.Fatalf("legacy=%t milestone deletion: %v", legacy, err)
				}
				answer, _ := mcpToolCallResult(result, publicToolError(call, "delete_comment", err), nil)
				replies = append(replies, answer)
			}
			// Exercise the actual protocol for a moderator and another member.
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				r.Header.Set("X-Workspace-Key", f.key)
				f.host.Config.Handler.ServeHTTP(w, r.WithContext(call))
			})
			// The ordinary save catalog omits these edits. A milestone post
			// reaches the discussion check with the caller's project grant.
			save := map[string]any{"id": id(kind, "refused"), "body": "Changed"}
			if kind == "milestone" {
				save = map[string]any{"milestoneId": f.milestone, "body": "Changed"}
			}
			saved := mcpProtocolRequest(t, handler, http.MethodPost, f.secrets["admin"], map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": "save_comment", "arguments": save}})
			if saved.Code != http.StatusOK || !json.Valid(saved.Body.Bytes()) {
				t.Fatalf("legacy=%t %s: unexpected save response (HTTP %d)", legacy, kind, saved.Code)
			}
			replies = append(replies, saved.Code, json.RawMessage(saved.Body.Bytes()))
			for _, who := range []string{"colleague", "admin"} {
				name := "delete"
				if who == "colleague" {
					name = "refused"
				}
				tool, args := commentToolCall("delete", id(kind, name))
				w := mcpProtocolRequest(t, handler, http.MethodPost, f.secrets[who], map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": tool, "arguments": args}})
				var answer struct{ Result struct{ IsError bool } }
				if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &answer) != nil || answer.Result.IsError != (kind == "milestone" || who == "colleague") {
					t.Fatalf("legacy=%t %s %s: unexpected deletion result (HTTP %d)", legacy, kind, who, w.Code)
				}
				replies = append(replies, w.Code, json.RawMessage(w.Body.Bytes()))
			}
			app := mcpActor{WorkspaceKey: f.key, User: f.app, APIKey: f.appKey, AuthorizationUserID: f.data.Viewer.ID}
			result, err := f.service.callFlowTool(mcpRouteContext(call, app), app, "delete_comment", map[string]any{"id": id(kind, "application")})
			if (err == nil) != (kind != "milestone") {
				t.Fatalf("legacy=%t %s delegated delete: %v", legacy, kind, err)
			}
			answer, _ := mcpToolCallResult(result, err, nil)
			replies = append(replies, answer)
		}
		state, ok := repo.BootstrapForContext(ctx, f.key)
		if !ok {
			t.Fatal("missing postimage")
		}
		f.lists(&state, func(kind string, items *[]domain.Comment) {
			if !slices.Contains(parents, kind) {
				return
			}
			text := map[string]string{}
			for _, item := range *items {
				text[item.ID] = item.Body
			}
			for _, name := range []string{"delete", "application", "refused"} {
				checkCommentTool(t, fmt.Sprintf("legacy=%t %s %s", legacy, kind, name), "delete", text, id(kind, name), kind != "milestone" && name != "refused")
			}
		})
		rows := func(query string) [][]any { return reader.rows(t, query, f.key) }
		written := events()[before:]
		mu.Lock()
		defer mu.Unlock()
		if len(written) != 15 || len(written) != len(hooks) || len(hooks) != len(live) {
			t.Fatalf("legacy=%t events=%d webhooks=%d realtime=%d", legacy, len(written), len(hooks), len(live))
		}
		output := discussionRoutesEnvelope(t, []any{
			replies, written, hooks, live, audit()[priorAudit:],
			state.Comments, state.ProjectUpdates, state.InitiativeUpdates, state.Notifications, state.NotificationDeliveries,
			rows("SELECT kind,resource_id,id,data FROM workspace_content_records WHERE workspace_key=? ORDER BY kind,resource_id,id"),
			rows("SELECT field,record_key,data FROM workspace_metadata_records WHERE workspace_key=? AND field IN ('projectUpdates','initiativeUpdates','projects','initiatives','documents') ORDER BY field,record_key"),
			rows("SELECT field,record_key,content FROM metadata_search_documents WHERE workspace_key=? ORDER BY field,record_key"),
			rows("SELECT issue_id,content FROM issue_search_documents WHERE workspace_key=? ORDER BY issue_id"),
		})
		// Normalize only new IDs. Keep the original users and parent IDs
		// distinct and keep every reference to the same new ID together.
		ids := map[string]string{}
		since := fmt.Sprint(started.UnixNano())
		text := scaleTriageStamp.ReplaceAllStringFunc(string(output), func(stamp string) string {
			if stamp < since {
				return stamp
			}
			if ids[stamp] == "" {
				ids[stamp] = fmt.Sprintf("new-%d", len(ids))
			}
			return ids[stamp]
		})
		return scaleTriageClock.ReplaceAllStringFunc(text, func(clock string) string {
			if at, err := time.Parse(time.RFC3339Nano, clock); err == nil && !at.Before(started) {
				return "<now>"
			}
			return clock
		})
	}
	want, got := run(true), run(false)
	if want != got {
		t.Fatalf("comment scope changed the result: %s", policyFirstDifference(want, got))
	}
}
