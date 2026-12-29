package store

import (
	"encoding/base64"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// Read all keys and scores with the original scalar expressions, independently
// of the page projection, cursor predicate and sort used by the list.
func customerOrderReference(t *testing.T, f scaleFixture, q IssueRecordQuery) []issueRecordCursor {
	t.Helper()
	prefix, bindings, from, where, args, err := f.issueRecordSelection(t.Context(), q)
	if err != nil {
		t.Fatal(err)
	}
	score := customerSortExpression(q.Sort)
	statement := prefix + "SELECT i.id," + score + " FROM " + from + " WHERE " + where + " ORDER BY " + score + " " + q.Direction + ",i.id " + q.Direction
	rows, err := f.db.QueryContext(t.Context(), statement, append(bindings, args...)...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var keys []issueRecordCursor
	for rows.Next() {
		var key issueRecordCursor
		if err := rows.Scan(&key.ID, &key.Value); err != nil {
			t.Fatal(err)
		}
		keys = append(keys, key)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return keys
}

func customerOrderPageFixture(t *testing.T) (scaleFixture, IssueRecordQuery) {
	t.Helper()
	f, base := projectCustomerScopeFixture(t)
	now := time.Now()
	err := f.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), base.Workspace, "test.customer_order", "", nil, func(d *domain.Bootstrap) error {
		// Customers have status, requests have an archive timestamp.
		d.Customers = append(d.Customers, domain.Customer{ID: "a", Status: "archived", AnnualRevenue: 5.25}, domain.Customer{ID: "b", AnnualRevenue: 5.25})
		label := domain.IssueLabel{ID: "order-label", Name: "Order", Scope: "Workspace", ResourceType: "issue", Color: "#4EA7FC", CreatedAt: now}
		d.Labels = append(d.Labels, label)
		for i, issue := range d.Issues {
			if issue.ID == "child" || issue.ID == "hidden" {
				d.Issues[i].Labels = []domain.IssueLabel{label}
			}
		}
		parent := "burst-issue-0014"
		for n := range 5 {
			issue := labelBurstIssue(f, 10+n)
			issue.State = d.States[0]
			issue.Labels = []domain.IssueLabel{label}
			if n < 3 {
				issue.ParentID = &parent
			}
			d.Issues = append(d.Issues, issue)
		}
		d.CustomerRequests = append(d.CustomerRequests,
			domain.CustomerRequest{ID: "a1", IssueID: "burst-issue-0010", CustomerID: "a", Priority: 1},
			domain.CustomerRequest{ID: "a2", IssueID: "burst-issue-0010", CustomerID: "a", Priority: 1},
			domain.CustomerRequest{ID: "b1", IssueID: "burst-issue-0010", CustomerID: "b"},
			domain.CustomerRequest{ID: "a3", IssueID: "burst-issue-0011", CustomerID: "a"},
			domain.CustomerRequest{ID: "b2", IssueID: "burst-issue-0012", CustomerID: "b", Priority: 1, ArchivedAt: &now},
			domain.CustomerRequest{ID: "x", IssueID: "burst-issue-0013", CustomerID: "gone", Priority: 1},
			domain.CustomerRequest{ID: "y", IssueID: "burst-issue-0013", CustomerID: "gone-too", Priority: 1},
		)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	base.Limit, base.Cursors, base.Summary = 1, true, true
	return f, base
}

func TestCustomerOrderPages(t *testing.T) {
	f, base := customerOrderPageFixture(t)
	browser := base
	browser.Filter = IssueFilter{And: []IssueFilter{{And: []IssueFilter{}}}}
	board, filtered, nested, all := base, base, base, base
	board.GroupBy, board.GroupValue = "status", &f.data.States[0].ID
	board.CountCustomerRequests = true
	filtered.Filter = IssueFilter{Field: "id", Values: []string{"child", "hidden", "burst-issue-0010", "burst-issue-0011", "burst-issue-0012"}}
	filtered.Summary = false
	nested.Nested = true
	all.Archived, all.Access = "all", nil
	for _, order := range []string{"customerCount", "customerImportantCount", "customerRevenue"} {
		for _, direction := range []string{"asc", "desc"} {
			for name, q := range map[string]IssueRecordQuery{"member": base, "browser-empty": browser, "board": board, "filtered": filtered, "nested": nested, "all": all} {
				t.Run(order+"/"+direction+"/"+name, func(t *testing.T) {
					q.Sort, q.Direction = order, direction
					checkCustomerOrderPages(t, f, q)
				})
			}
		}
	}
}

func checkCustomerOrderPages(t *testing.T, f scaleFixture, q IssueRecordQuery) {
	keys := customerOrderReference(t, f, q)
	if len(keys) < 3 {
		t.Fatalf("incomplete reference: %d issues", len(keys))
	}
	for _, reverse := range []bool{false, true} {
		q.Reverse, q.Cursor = reverse, ""
		if reverse {
			slices.Reverse(keys)
		}
		for n, key := range keys {
			var statements []string
			ctx := WithSQLStatementObserver(t.Context(), func(sql string) { statements = append(statements, sql) })
			page, err := f.queryIssueRecordsSQL(ctx, q)
			if err != nil {
				t.Fatal(err)
			}
			want := 1
			if q.Nested {
				want++
			}
			if len(statements) != want {
				t.Fatalf("statements=%d want=%d", len(statements), want)
			}
			for _, sql := range statements {
				if f.dialect == "mysql" {
					scoped := q.Nested || q.GroupValue != nil || q.Filter.Field != ""
					if strings.Contains(sql, "STRAIGHT_JOIN customer_request_filter_records") != scoped {
						t.Fatal("wrong customer request scope")
					}
					if strings.Count(sql, "GROUP BY r.workspace_key,r.issue_id") != 1 || !strings.Contains(sql, "FORCE INDEX (customer_request_issue_idx)") || strings.Contains(sql, customerSortExpression(q.Sort)) {
						t.Fatal("expected one indexed customer aggregate for the page")
					}
				} else if !strings.Contains(sql, customerSortExpression(q.Sort)) {
					t.Fatal("expected scalar order")
				}
			}
			if len(page.Items) != 1 || page.Items[0].ID != key.ID || page.StartCursor == "" || page.StartCursor != page.EndCursor {
				t.Fatalf("reverse=%t page=%d want=%s", reverse, n, key.ID)
			}
			if q.Access != nil && key.ID == "hidden" || q.Archived != "all" && key.ID == "old" {
				t.Fatal("issue outside scope")
			}
			if q.Nested && key.ID == "shared-parent" && (len(page.Descendants) != 1 || page.Descendants[0].ID != "child") {
				t.Fatal("missing shared child")
			}
			raw, err := base64.RawURLEncoding.DecodeString(page.StartCursor)
			var got issueRecordCursor
			if err != nil || json.Unmarshal(raw, &got) != nil || got.ID != key.ID || got.Value != key.Value {
				t.Fatalf("%s cursor score=%s want=%s", key.ID, got.Value, key.Value)
			}
			more, previous := n+1 < len(keys), n > 0
			if reverse {
				more, previous = previous, more
			}
			if page.HasMore != more || page.HasPrevious != previous {
				t.Fatalf("page flags at %d reverse=%t", n, reverse)
			}
			q.Cursor = page.NextCursor
			if reverse {
				q.Cursor = page.StartCursor
			}
		}
	}
}

// Six matching issues span two pages. The shared child is visible, its
// unlabelled parent is filtered out and the labelled private issue stays hidden.
func TestCustomerOrderLabelPages(t *testing.T) {
	f, base := customerOrderPageFixture(t)
	base.Filter = IssueFilter{Field: "labels", Values: []string{"order-label"}}
	base.Limit, base.Reverse = 3, true
	for _, order := range []string{"customerCount", "customerImportantCount", "customerRevenue"} {
		for _, direction := range []string{"asc", "desc"} {
			t.Run(order+"/"+direction, func(t *testing.T) {
				q := base
				q.Sort, q.Direction = order, direction
				var ids, siblings []string
				for _, key := range customerOrderReference(t, f, q) {
					ids = append(ids, key.ID)
					switch key.ID {
					case "burst-issue-0010", "burst-issue-0011", "burst-issue-0012":
						siblings = append(siblings, key.ID)
					}
				}
				if len(ids) != 6 || len(siblings) != 3 || !slices.Contains(ids, "child") || slices.Contains(ids, "hidden") || slices.Contains(ids, "shared-parent") {
					t.Fatalf("unexpected labelled issues: %v", ids)
				}
				for _, start := range []int{3, 0} {
					var statements []string
					ctx := WithSQLStatementObserver(t.Context(), func(query string) { statements = append(statements, query) })
					page, err := f.queryIssueRecordsSQL(ctx, q)
					if err != nil {
						t.Fatal(err)
					}
					if len(statements) != 2 || !strings.Contains(statements[1], "shared_issues") || !strings.Contains(statements[1], "labels.issue_id") {
						t.Fatal("expected a label count and an access-scoped label page")
					}
					if f.dialect == "mysql" && (!strings.Contains(statements[1], "STRAIGHT_JOIN customer_request_filter_records") || strings.Count(statements[1], "GROUP BY r.workspace_key,r.issue_id") != 1) {
						t.Fatal("expected one customer aggregate over the matching labelled issues")
					}
					if got := issueIDs(page.Items); !slices.Equal(got, ids[start:start+q.Limit]) {
						t.Fatalf("reverse page at %d: got %v, reference %v", start, got, ids)
					}
					if page.HasPrevious != (start > 0) || page.HasMore != (start == 0) || page.StartCursor == "" || page.EndCursor == "" || page.EndCursor == page.StartCursor {
						t.Fatalf("reverse page boundaries at %d", start)
					}
					q.Cursor = page.StartCursor
				}
				// Reverse changes the root scan only. Siblings retain display order.
				q.Cursor, q.Nested = "", true
				page, err := f.queryIssueRecordsSQL(t.Context(), q)
				if err != nil {
					t.Fatal(err)
				}
				if got := issueIDs(page.Descendants); !slices.Equal(got, siblings) || page.DescendantsTruncated {
					t.Fatalf("siblings: got %v want %v", got, siblings)
				}
			})
		}
	}
}
