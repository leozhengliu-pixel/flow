package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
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
	return map[string]string{"document": f.document, "project update": f.projectUpdate, "initiative update": f.initiativeUpdate}
}

func (f commentToolFixture) commentBodyData() map[string]any {
	mention := map[string]any{"type": "mention", "attrs": map[string]any{"mentionType": "user", "id": f.people["author"].ID}}
	return map[string]any{"type": "doc", "content": []any{map[string]any{"type": "paragraph", "content": []any{mention}}}}
}

// Save's usual catalog omits documents and updates. Exercise its writer
// with those parents already visible. Delete resolves the target itself.
func (f commentToolFixture) changeComment(ctx context.Context, actor mcpActor, data domain.Bootstrap, kind, operation, id string) (any, error) {
	ctx = mcpRouteContext(ctx, actor)
	if operation == "delete" {
		return f.service.callFlowTool(ctx, actor, "delete_comment", map[string]any{"id": id})
	}
	ctx, finish := beginMetadataOutputReads(store.WithColdTool(ctx))
	defer finish()
	ctx = withToolWriteAccess(ctx, actor, data)
	args := map[string]any{"body": "Changed", "bodyData": f.commentBodyData()}
	switch operation {
	case "create":
		field := map[string]string{"document": "documentId", "project update": "statusUpdateId", "initiative update": "statusUpdateId"}[kind]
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
				if total == 0 || kind == "document" && len(observed) == 0 || issues+content+locked != 0 {
					t.Error("want observed statements with zero unrelated rows read or locked")
				}
				if err != nil || result == nil {
					t.Fatalf("comment write failed: %v", err)
				}
			})
		}
	}
}

// Write the expected thread directly, without tool dispatch or a scope.
// A fixture has one update per parent. The event names and owners below
// are independent of the tool's resolution of the comment ID.
func (f commentToolFixture) referenceComment(t *testing.T, user domain.User, kind, op, id string) any {
	t.Helper()
	owner, update := f.document, ""
	event := "document.comment_" + map[string]string{"create": "created", "reply": "created", "update": "updated", "delete": "deleted"}[op]
	if kind != "document" {
		prefix, _, _ := strings.Cut(kind, " ")
		owner, update = f.project, f.projectUpdate
		if kind == "initiative update" {
			owner, update = f.initiative, f.initiativeUpdate
		}
		event = prefix + ".update_" + map[string]string{"create": "commented", "reply": "commented", "update": "comment_updated", "delete": "comment_deleted"}[op]
	}
	payload := &commentEventPayload{CommentID: id, UpdateID: update}
	var result any
	ctx := store.ContextWithActor(workspaceFixtureContext(t.Context()), user)
	err := f.repository.MutateWorkspace(ctx, f.key, event, owner, payload, func(data *domain.Bootstrap) error {
		var list store.CommentList
		switch kind {
		case "document":
			items := data.Comments[owner]
			list = store.CommentsOf(&items)
			defer func() { data.Comments[owner] = items }()
		case "project update":
			if len(data.ProjectUpdates[owner]) != 1 || data.ProjectUpdates[owner][0].ID != update {
				return errNotFound
			}
			list = store.CommentsOf(&data.ProjectUpdates[owner][0].Comments)
		case "initiative update":
			if len(data.InitiativeUpdates[owner]) != 1 || data.InitiativeUpdates[owner][0].ID != update {
				return errNotFound
			}
			list = store.CommentsOf(&data.InitiativeUpdates[owner][0].Comments)
		}
		if op != "create" && list.Comment(id) == nil {
			return errNotFound
		}
		if op == "delete" {
			list.DeleteComment(id)
			result = map[string]any{"id": id, "deleted": true}
			return nil
		}
		payload.Body = "Changed"
		if op == "update" {
			item := list.Comment(id)
			now := time.Now().UTC()
			item.Body, item.BodyData, item.EditedAt, item.Version = payload.Body, f.commentBodyData(), &now, 2
			result = *item
			return nil
		}
		if op == "reply" {
			payload.ParentID = &id
		}
		item := newMCPComment(data.Viewer, payload.Body, f.commentBodyData(), payload.ParentID)
		list.AddComment(item)
		payload.CommentID, result = item.ID, item
		return nil
	})
	if err != nil {
		t.Fatalf("reference %s %s: %v", kind, op, err)
	}
	return result
}

// Restore the original threads before each run so both writes use the
// same identities, parents and existing comment IDs.
func TestCommentToolScopeDifferential(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo := openScaleServerTestStore(t, config)
	f := commentToolFixtureWithStore(t, repo)
	reader := scaleTriageWriterFixture{reader: &scaleDatabase{config: config, reader: openOutageVerificationDB(t, config)}}
	id := f.write(t, f.data.Viewer, []string{"reply", "update", "delete", "refused", "application"})
	parents := []string{"document", "project update", "initiative update"}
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
	run := func(reference bool) string {
		t.Helper()
		if err := repo.MutateWorkspace(ctx, f.key, "test.comment_reset", "", nil, func(data *domain.Bootstrap) error {
			f.lists(data, func(kind string, items *[]domain.Comment) { *items = slices.Clone(lists[kind]) })
			data.Webhooks = []domain.Webhook{{ID: "comment-hook", Enabled: true, URL: "https://example.invalid/hook"}}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		call := t.Context()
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
		app := mcpActor{WorkspaceKey: f.key, User: f.app, APIKey: f.appKey, AuthorizationUserID: f.data.Viewer.ID}
		for _, kind := range parents {
			for _, op := range []string{"create", "reply", "update", "delete", "application"} {
				target := id(kind, op)
				var result any
				var err error
				switch {
				case reference && op == "application":
					result = f.referenceComment(t, app.User, kind, "delete", target)
				case reference:
					result = f.referenceComment(t, actor.User, kind, op, target)
				case op == "application":
					result, err = f.changeComment(call, app, baseline, kind, "delete", target)
				case op == "delete":
					// The public save catalog omits these edits. Another member
					// cannot delete the administrator's thread.
					if got := f.withTool(t, "admin", "edit", id(kind, "refused")); got != "comment not found" {
						t.Fatalf("%s edit: %q", kind, got)
					}
					if got := f.withTool(t, "colleague", "delete", id(kind, "refused")); got != mcpForbidden().Error() {
						t.Fatalf("%s delete: %q", kind, got)
					}
					tool, args := commentToolCall("delete", target)
					status, body := f.send(t, "admin", http.MethodPost, "/mcp", map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": tool, "arguments": args}})
					var response struct{ Result map[string]any }
					if status != http.StatusOK || json.Unmarshal([]byte(body), &response) != nil || response.Result["isError"] != false {
						t.Fatalf("%s unexpected deletion result (HTTP %d)", kind, status)
					}
					replies = append(replies, response.Result)
					continue
				default:
					result, err = f.changeComment(call, actor, baseline, kind, op, target)
				}
				if err != nil {
					t.Fatalf("%s %s: %v", kind, op, err)
				}
				if op != "delete" && op != "application" {
					comment, ok := result.(domain.Comment)
					if !ok || comment.User.ID != actor.User.ID || !slices.Equal(mentionKinds(comment.BodyData), []string{"user:" + f.people["author"].ID}) ||
						op == "reply" && optionalID(comment.ParentID) != target || op == "update" && (comment.ID != target || comment.Version != 2) {
						t.Fatalf("reference=%t %s %s: unexpected comment identity, parent, version or mention", reference, kind, op)
					}
				}
				answer, _ := mcpToolCallResult(result, nil, nil)
				replies = append(replies, answer)
			}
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
				checkCommentTool(t, fmt.Sprintf("reference=%t %s %s", reference, kind, name), "delete", text, id(kind, name), name != "refused")
			}
		})
		rows := func(query string) [][]any { return reader.rows(t, query, f.key) }
		written := events()[before:]
		mu.Lock()
		defer mu.Unlock()
		if len(written) != 15 || len(written) != len(hooks) || len(hooks) != len(live) {
			t.Fatalf("reference=%t events=%d webhooks=%d realtime=%d", reference, len(written), len(hooks), len(live))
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
