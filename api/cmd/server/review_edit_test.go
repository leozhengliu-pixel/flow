package main

import (
	"bytes"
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

const unrelatedReviewPrefix = "review-unrelated-"

type reviewEditRead struct {
	query string
	args  []any
}

// The observer runs before execution. Replay the observed selects outside
// the timed request without row locks. Unrelated rows never change during
// the test and carry the marker in both the primary key and the JSON.
func (read reviewEditRead) unrelatedRows(t *testing.T, db *sql.DB, driver string) int {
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
			if bytes.Contains(value, []byte(unrelatedReviewPrefix)) {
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

func TestReviewEditSkipsUnrelatedIssues(t *testing.T) {
	const large = false
	const samples = 5
	size := 300
	if large {
		size = 5_000
	}
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo := openScaleServerTestStore(t, config)
	f := resourceAccessScaleFixture(t, repo)
	db := openOutageVerificationDB(t, config)
	ws, owner := f.data.Workspace.URLKey, f.data.Viewer
	cookie := outageCookie(ws, sessionTokenOf(t, f.admin, f.host.URL))
	const anchor, extra = "review-anchor", "review-extra"
	if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.review_edits", "", nil, func(data *domain.Bootstrap) error {
		now := time.Now().UTC()
		for i := range size + 2 {
			id := fmt.Sprintf("%s%d", unrelatedReviewPrefix, i)
			switch i {
			case size:
				id = anchor
			case size + 1:
				id = extra
			}
			data.Issues = append(data.Issues, domain.Issue{ID: id, Identifier: fmt.Sprintf("REV-%d", i+1),
				Title: id, Team: data.Teams[0], State: data.States[0], Creator: owner, Version: 1, CreatedAt: now, UpdatedAt: now})
			data.Comments[id] = []domain.Comment{{ID: id + "-comment", Body: id, User: owner, Version: 1, CreatedAt: now}}
		}
		for i := range samples {
			data.Reviews = append(data.Reviews, domain.CodeReview{ID: fmt.Sprintf("edit-%d", i), Title: "Original", Status: "open", IssueIDs: []string{anchor}})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"issue_records", "workspace_content_records"} {
		read := reviewEditRead{"SELECT id FROM " + table + " WHERE workspace_key=?", []any{ws}}
		if n := read.unrelatedRows(t, db, config.Driver); n != size {
			t.Fatalf("seeded %d unrelated %s rows, want %d", n, table, size)
		}
	}

	for _, edit := range []struct {
		name, body string
	}{
		{"title", `{"title":"Edited"}`},
		{"reviewer", fmt.Sprintf(`{"reviewerIds":[%q]}`, owner.ID)},
		{"link", fmt.Sprintf(`{"issueIds":[%q,%q]}`, anchor, extra)},
		{"unlink", fmt.Sprintf(`{"issueIds":[%q]}`, anchor)},
	} {
		t.Run(edit.name, func(t *testing.T) {
			var elapsed [samples]time.Duration
			for i := range samples {
				id := fmt.Sprintf("edit-%d", i)
				r := outageRequest{http.MethodPatch, "/api/reviews/" + id, edit.body, cookie}
				var mu sync.Mutex
				var statements int
				var reads []reviewEditRead
				ctx := store.WithSQLStatementArgsObserverForTesting(t.Context(), func(q string, args []any) {
					mu.Lock()
					defer mu.Unlock()
					statements++
					q = strings.TrimSpace(q)
					if (strings.HasPrefix(q, "SELECT ") || strings.HasPrefix(q, "WITH ")) &&
						(strings.Contains(q, " issue_records ") || strings.Contains(q, " workspace_content_records ")) {
						reads = append(reads, reviewEditRead{q, slices.Clone(args)})
					}
				})
				start := time.Now()
				w := r.serve(ctx, f.host.Config.Handler)
				elapsed[i] = time.Since(start)
				var got domain.CodeReview
				want := []string{anchor}
				if edit.name == "link" {
					want = append(want, extra)
				}
				if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &got) != nil || got.ID != id || got.Title != "Edited" ||
					!slices.Equal(got.IssueIDs, want) || edit.name != "title" && !slices.Equal(got.ReviewerIDs, []string{owner.ID}) {
					t.Fatalf("sample %d: unexpected review response (HTTP %d)", i, w.Code)
				}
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
				t.Logf("%s size=%d sample=%d statements=%d issue/content selects=%d unrelated issue rows=%d content rows=%d locked=%d wall=%v",
					config.Driver, size, i, total, len(observed), issues, content, locked, elapsed[i])
				if len(observed) == 0 || issues+content != 0 {
					t.Errorf("sample %d: want observed reads with zero unrelated rows", i)
				}
			}
			slices.Sort(elapsed[:])
			t.Logf("median of %d requests: %v", samples, elapsed[samples/2])
		})
	}
	data, ok := repo.BootstrapFor(ws)
	history := data.Activities[extra]
	if !ok || len(history) != 2*samples {
		t.Fatalf("got %d link activities, want %d", len(history), 2*samples)
	}
	for i, event := range history {
		want := "issue.review_linked"
		if i >= samples {
			want = "issue.review_unlinked"
		}
		if event.Type != want || event.Metadata["reviewId"] != fmt.Sprintf("edit-%d", i%samples) {
			t.Errorf("unexpected activity at %d", i)
		}
	}
}
