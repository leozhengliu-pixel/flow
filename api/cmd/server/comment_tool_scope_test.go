package main

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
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
	args := map[string]any{"body": "Changed", "bodyData": map[string]any{"type": "doc"}}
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
				if total == 0 || issues+content+locked != 0 {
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
