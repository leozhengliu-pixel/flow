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

const unrelatedMergePrefix = "merge-unrelated-"

type customerMergeRead struct {
	query string
	args  []any
}

// The observer sees bindings before execution. Replay without locks once
// the request ends. The marked rows keep their IDs and bodies throughout.
func (read customerMergeRead) unrelatedRows(t *testing.T, db *sql.DB, driver string) int {
	t.Helper()
	q := strings.TrimSuffix(strings.TrimSuffix(read.query, " FOR UPDATE"), " FOR SHARE")
	rows, err := db.QueryContext(t.Context(), pinnedRequestRebind(driver, q), read.args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}
	values := make([]sql.RawBytes, len(cols))
	dest := make([]any, len(cols))
	for i := range values {
		dest[i] = &values[i]
	}
	count := 0
	for rows.Next() {
		if err := rows.Scan(dest...); err != nil {
			t.Fatal(err)
		}
		for _, value := range values {
			if bytes.Contains(value, []byte(unrelatedMergePrefix)) {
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

func TestCustomerMergeSkipsUnrelatedRows(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo := openScaleServerTestStore(t, config)
	f := resourceAccessScaleFixture(t, repo)
	db := openOutageVerificationDB(t, config)
	ws, owner := f.data.Workspace.URLKey, f.data.Viewer
	const size = 300
	if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.customer_merge", "", nil, func(data *domain.Bootstrap) error {
		now, team := time.Now().UTC(), data.Teams[0]
		if data.Comments == nil {
			data.Comments = map[string][]domain.Comment{}
		}
		for i := range size {
			id := fmt.Sprintf("%s%d", unrelatedMergePrefix, i)
			n := 10000 + i
			data.Issues = append(data.Issues, domain.Issue{ID: id, Number: n, Identifier: fmt.Sprintf("%s-%d", team.Key, n),
				Title: id, Team: team, State: data.States[0], Creator: owner, Version: 1, CreatedAt: now, UpdatedAt: now})
			data.Comments[id] = []domain.Comment{{ID: id + "-comment", Body: id, User: owner, Version: 1, CreatedAt: now}}
		}
		const other = unrelatedMergePrefix + "customer"
		data.Customers = append(data.Customers, domain.Customer{ID: "customer_source", Name: "Source"}, domain.Customer{ID: "customer_target", Name: "Target"}, domain.Customer{ID: other, Name: other})
		data.Projects = append(data.Projects, domain.Project{ID: "project_link", Name: "Linked", TeamIDs: []string{team.ID}, Customers: []string{"customer_source"}},
			domain.Project{ID: unrelatedMergePrefix + "project", Name: unrelatedMergePrefix, TeamIDs: []string{team.ID}, Customers: []string{other}})
		data.CustomerRequests = append(data.CustomerRequests, domain.CustomerRequest{ID: "request_link", CustomerID: "customer_source", ProjectID: "project_link"},
			domain.CustomerRequest{ID: unrelatedMergePrefix + "request", CustomerID: other, IssueID: unrelatedMergePrefix + "0"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for q, want := range map[string]int{
		"SELECT id FROM issue_records WHERE workspace_key=?":                                                                               size,
		"SELECT id FROM workspace_content_records WHERE workspace_key=? AND kind='comment'":                                                size,
		"SELECT record_key FROM workspace_metadata_records WHERE workspace_key=? AND field IN ('customers','customerRequests','projects')": 3,
	} {
		read := customerMergeRead{q, []any{ws}}
		if n := read.unrelatedRows(t, db, config.Driver); n != want {
			t.Fatalf("%s: seeded %d unrelated rows, want %d", q, n, want)
		}
	}

	var mu sync.Mutex
	var reads []customerMergeRead
	ctx := store.WithSQLStatementArgsObserverForTesting(t.Context(), func(q string, args []any) {
		q = strings.TrimSpace(q)
		if !strings.HasPrefix(q, "SELECT ") && !strings.HasPrefix(q, "WITH ") {
			return
		}
		if strings.Contains(q, " issue_records ") || strings.Contains(q, " workspace_content_records ") ||
			strings.Contains(q, " workspace_metadata_records ") || strings.Contains(q, " customer_request_filter_records ") || strings.Contains(q, " customer_filter_records ") {
			mu.Lock()
			reads = append(reads, customerMergeRead{q, slices.Clone(args)})
			mu.Unlock()
		}
	})
	cookie := outageCookie(ws, sessionTokenOf(t, f.admin, f.host.URL))
	req := outageRequest{http.MethodPost, "/api/customers/customer_source/merge", `{"targetCustomerId":"customer_target"}`, cookie}
	w := req.serve(ctx, f.host.Config.Handler)
	var merged domain.Customer
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &merged) != nil || merged.ID != "customer_target" {
		t.Fatalf("unexpected customer merge response (HTTP %d)", w.Code)
	}
	mu.Lock()
	observed := slices.Clone(reads)
	mu.Unlock()
	var issues, content, metadata, locked int
	for _, read := range observed {
		n := read.unrelatedRows(t, db, config.Driver)
		switch {
		case strings.Contains(read.query, " issue_records "):
			issues += n
		case strings.Contains(read.query, " workspace_content_records "):
			content += n
		default:
			metadata += n
		}
		if strings.Contains(read.query, " FOR UPDATE") || strings.Contains(read.query, " FOR SHARE") {
			locked += n
		}
	}
	t.Logf("%s: selects=%d unrelated issues=%d content=%d metadata=%d locked=%d", config.Driver, len(observed), issues, content, metadata, locked)
	if len(observed) == 0 || issues+content+metadata != 0 || locked != 0 {
		t.Error("want observed merge reads with zero unrelated rows read or locked")
	}
}
