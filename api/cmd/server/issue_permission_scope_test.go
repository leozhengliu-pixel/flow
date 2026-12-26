package main

import (
	"bytes"
	"database/sql"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

type permissionScopeRead struct {
	query string
	args  []any
}

// Only the target changes. Replay after the response without taking locks,
// counting each unrelated row once even if several columns contain its ID.
func (read permissionScopeRead) unrelated(t *testing.T, db *sql.DB, driver, marker string) int {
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
	dest := make([]any, len(values))
	for i := range values {
		dest[i] = &values[i]
	}
	count := 0
	for rows.Next() {
		if err := rows.Scan(dest...); err != nil {
			t.Fatal(err)
		}
		for _, value := range values {
			if bytes.Contains(value, []byte(marker)) {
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

func TestIssuePermissionWritesSkipUnrelatedRows(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo := openScaleServerTestStore(t, config)
	f := resourceAccessScaleFixture(t, repo)
	db := openOutageVerificationDB(t, config)
	ws, team := f.data.Workspace.URLKey, f.data.Teams[0]
	client, member := resourceAccessScaleJoin(t, f, "Editor", idgen.New("editor-")+"@example.test", "member", team.ID)
	owner := outageCookie(ws, sessionTokenOf(t, f.admin, f.host.URL))
	editor := outageCookie(ws, sessionTokenOf(t, client, f.host.URL))
	target := authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records",
		map[string]string{"title": "Permission target", "teamId": team.ID}, ws, http.StatusCreated)
	const size = 300
	marker := idgen.New("unrelated-")
	if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.permission_scope", "", nil, func(data *domain.Bootstrap) error {
		now := time.Now().UTC()
		for i := range size {
			id := fmt.Sprintf("%s-%d", marker, i)
			data.Issues = append(data.Issues, domain.Issue{ID: id, Identifier: fmt.Sprintf("UNR-%d", i+1),
				Title: id, Team: team, State: target.State, Creator: f.data.Viewer, Version: 1, CreatedAt: now, UpdatedAt: now})
			data.Comments[id] = []domain.Comment{{ID: id + "-comment", Body: id, User: f.data.Viewer, Version: 1, CreatedAt: now}}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"issue_records WHERE", "workspace_content_records WHERE kind='comment' AND"} {
		read := permissionScopeRead{"SELECT id FROM " + table + " workspace_key=?", []any{ws}}
		if n := read.unrelated(t, db, config.Driver, marker); n != size {
			t.Fatalf("seeded %d unrelated rows in %s, want %d", n, table, size)
		}
	}

	for _, family := range []string{"issues", "issue-records"} {
		t.Run(family, func(t *testing.T) {
			path := "/api/" + family + "/" + target.ID + "/permissions"
			grant := path + "/issue_permission_user_" + member.ID
			for _, action := range []struct {
				method, path, body string
				status             int
			}{
				{http.MethodPut, path, fmt.Sprintf(`{"permissions":[{"subjectType":"user","subjectId":%q,"role":"editor"}]}`, member.ID), http.StatusOK},
				{http.MethodPatch, grant, `{"role":"commenter"}`, http.StatusOK},
				{http.MethodDelete, grant, "", http.StatusNoContent},
			} {
				for _, actor := range []struct {
					name   string
					cookie func(*http.Request)
					status int
				}{{"member", editor, http.StatusForbidden}, {"owner", owner, action.status}} {
					var mu sync.Mutex
					var reads []permissionScopeRead
					ctx := store.WithSQLStatementArgsObserverForTesting(t.Context(), func(q string, args []any) {
						q = strings.TrimSpace(q)
						if (strings.HasPrefix(q, "SELECT ") || strings.HasPrefix(q, "WITH ")) &&
							(strings.Contains(q, " issue_records ") || strings.Contains(q, " workspace_content_records ")) {
							mu.Lock()
							reads = append(reads, permissionScopeRead{q, slices.Clone(args)})
							mu.Unlock()
						}
					})
					r := outageRequest{action.method, action.path, action.body, actor.cookie}
					w := r.serve(ctx, f.host.Config.Handler)
					if w.Code != actor.status {
						t.Fatalf("%s %s status=%d want=%d: %s", action.method, actor.name, w.Code, actor.status, w.Body)
					}
					mu.Lock()
					observed := slices.Clone(reads)
					mu.Unlock()
					var issues, content, locked int
					for _, read := range observed {
						n := read.unrelated(t, db, config.Driver, marker)
						if strings.Contains(read.query, " workspace_content_records ") {
							content += n
						} else {
							issues += n
						}
						if strings.Contains(read.query, " FOR UPDATE") || strings.Contains(read.query, " FOR SHARE") {
							locked += n
						}
					}
					t.Logf("%s %s reads=%d unrelated issues=%d content=%d locked=%d", action.method, actor.name, len(observed), issues, content, locked)
					if len(observed) == 0 || issues+content != 0 || locked != 0 {
						t.Errorf("%s %s expected observed reads with zero unrelated rows read or locked", action.method, actor.name)
					}
				}
			}
		})
	}
}
