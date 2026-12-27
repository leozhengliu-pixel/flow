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

	"flow/api/internal/coding"
	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func codingStartFixture(t *testing.T, config store.DatabaseConfig) scalePlatformFixture {
	t.Helper()
	f := resourceAccessScaleFixture(t, openScaleServerTestStore(t, config))
	f.service.coding = &codingServices{}
	f.service.coding.config.Enabled = true
	previous := codingTriggerStore
	fake := newFakeCodingStore(githubEnvironment("web", "acme/web"))
	codingTriggerStore = func(*server) any { return fake }
	t.Cleanup(func() { codingTriggerStore = previous })
	return f
}

const codingUnrelated = "coding-unrelated-"

type codingStartRead struct {
	query string
	args  []any
}

// Replay after the response. The unrelated issues and comments are immutable
// and carry the marker in both the row ID and the stored body.
func (read codingStartRead) count(t *testing.T, db *sql.DB, driver string) int {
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
	n := 0
	for rows.Next() {
		if err := rows.Scan(dest...); err != nil {
			t.Fatal(err)
		}
		if slices.ContainsFunc(values, func(v sql.RawBytes) bool { return bytes.Contains(v, []byte(codingUnrelated)) }) {
			n++
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestCodingStartSkipsUnrelatedIssues(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	f := codingStartFixture(t, config)
	ws, owner := f.data.Workspace.URLKey, f.data.Viewer
	const size = 300
	if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.coding_start", "", nil, func(data *domain.Bootstrap) error {
		now := time.Now().UTC()
		if data.Comments == nil {
			data.Comments = map[string][]domain.Comment{}
		}
		for i := range size + 1 {
			id := fmt.Sprintf("%s%d", codingUnrelated, i)
			if i == size {
				id = "coding-anchor"
			}
			data.Issues = append(data.Issues, domain.Issue{ID: id, Identifier: fmt.Sprintf("CODE-%d", i+1), Number: i + 1,
				Title: id, Team: data.Teams[0], State: data.States[0], Creator: owner, Version: 1, CreatedAt: now, UpdatedAt: now})
			data.Comments[id] = []domain.Comment{{ID: id + "-comment", Body: id, User: owner, Version: 1, CreatedAt: now}}
		}
		data.Reviews = append(data.Reviews, domain.CodeReview{ID: "coding-review", Title: "Fix", Status: "open", IssueIDs: []string{"coding-anchor"},
			Provider: "github", RepositoryOwner: "acme", RepositoryName: "web", Number: 12, HeadBranch: "feature", BaseBranch: "main"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	db := openOutageVerificationDB(t, config)
	for _, table := range []string{"issue_records WHERE", "workspace_content_records WHERE kind='comment' AND"} {
		control := codingStartRead{"SELECT id FROM " + table + " workspace_key=?", []any{ws}}
		if got := control.count(t, db, config.Driver); got != size {
			t.Fatalf("%s: seeded %d unrelated rows, want %d", table, got, size)
		}
	}
	cookie := outageCookie(ws, sessionTokenOf(t, f.admin, f.host.URL))
	for _, tc := range []struct {
		name, path, body string
		enabled          bool
	}{
		{"issue disabled", "/api/issues/coding-anchor/coding-session", "{}", false},
		{"review disabled", "/api/reviews/coding-review/coding-session", "{}", false},
		{"issue", "/api/issues/coding-anchor/coding-session", "{}", true},
		{"review", "/api/reviews/coding-review/coding-session", `{"kind":"fix"}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f.service.coding.config.Enabled = tc.enabled
			var mu sync.Mutex
			var reads []codingStartRead
			var statements int
			ctx := store.WithSQLStatementArgsObserverForTesting(t.Context(), func(query string, args []any) {
				mu.Lock()
				defer mu.Unlock()
				statements++
				query = strings.TrimSpace(query)
				if (strings.HasPrefix(query, "SELECT ") || strings.HasPrefix(query, "WITH ")) &&
					(strings.Contains(query, " issue_records ") || strings.Contains(query, " workspace_content_records ")) {
					reads = append(reads, codingStartRead{query, slices.Clone(args)})
				}
			})
			w := (outageRequest{http.MethodPost, tc.path, tc.body, cookie}).serve(ctx, f.host.Config.Handler)
			mu.Lock()
			total, observed := statements, slices.Clone(reads)
			mu.Unlock()
			var result coding.TriggerResult
			if tc.enabled {
				if w.Code != http.StatusCreated || json.Unmarshal(w.Body.Bytes(), &result) != nil || result.Session == nil || result.Session.IssueID != "coding-anchor" {
					t.Fatalf("expected a session linked to the issue, status %d", w.Code)
				}
			} else if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "sandboxDisabled") {
				t.Fatalf("expected disabled response, status %d", w.Code)
			}
			var issues, content, locked int
			for _, read := range observed {
				n := read.count(t, db, config.Driver)
				if strings.Contains(read.query, " workspace_content_records ") {
					content += n
				} else {
					issues += n
				}
				if strings.Contains(read.query, " FOR UPDATE") || strings.Contains(read.query, " FOR SHARE") {
					locked += n
				}
			}
			t.Logf("%s statements=%d issue/content selects=%d unrelated issues=%d content=%d locked=%d", config.Driver, total, len(observed), issues, content, locked)
			if len(observed) == 0 || issues+content != 0 || locked != 0 {
				t.Error("want observed reads with zero unrelated rows read or locked")
			}
		})
	}
}
