package store

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestNestedLabelWorkspacePage(t *testing.T) {
	repo, err := OpenDatabase(journalScaleDatabaseConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	key, data := seedLabelEquivalenceWorkspace(t, repo, fmt.Sprintf("label-page-%d", time.Now().UnixNano()), false)
	defer repo.DeleteWorkspace(t.Context(), key)
	access := &IssueRecordAccess{UserID: data.Viewer.ID, WorkspaceID: data.Workspace.ID, VisibleTeamIDs: []string{"team_equiv_a"}, ArchivedTeamIDs: []string{"team_equiv_archived"}}
	all := "all"
	base := IssueRecordQuery{Workspace: key, Access: access, GroupBy: "none", GroupValue: &all, Limit: 4, Summary: true}
	and := func(nodes ...IssueFilter) IssueFilter { return IssueFilter{And: nodes} }
	leaf := func(id string) IssueFilter { return IssueFilter{Field: "labels", Operator: "in", Values: []string{id}} }
	read := func(q IssueRecordQuery, wantDriven bool) IssueRecordPage {
		t.Helper()
		driven := false
		ctx := WithSQLStatementObserver(t.Context(), func(sql string) {
			if strings.Contains(sql, "SELECT DISTINCT l.issue_id FROM issue_label_records") {
				driven = true
			}
		})
		page, err := repo.queryIssueRecordsSQL(ctx, q)
		if err != nil || driven != wantDriven {
			t.Fatalf("label source=%v want %v, query=%+v: %v", driven, wantDriven, q, err)
		}
		return page
	}
	decode := func(value string) issueRecordCursor {
		t.Helper()
		raw, err := base64.RawURLEncoding.DecodeString(value)
		var cursor issueRecordCursor
		if err != nil || json.Unmarshal(raw, &cursor) != nil || cursor.Scope == "" {
			t.Fatal("missing or invalid cursor")
		}
		return cursor
	}
	compare := func(id string, want []string) {
		t.Helper()
		flat, nested := base, base
		flat.Filter = and(leaf(id))
		nested.Filter = and(flat.Filter)
		for {
			a, b := read(flat, true), read(nested, repo.dialect == "mysql" && nested.Cursor == "")
			n := min(len(want), base.Limit)
			if !slices.Equal(issueIDs(a.Items), want[:n]) || !slices.Equal(issueIDs(b.Items), want[:n]) || a.HasMore != (len(want) > n) || a.HasMore != b.HasMore {
				t.Fatalf("label %s: flat=%v nested=%v want=%v", id, issueIDs(a.Items), issueIDs(b.Items), want[:n])
			}
			if !a.HasMore {
				if a.NextCursor != "" || b.NextCursor != "" {
					t.Fatal("unexpected continuation")
				}
				break
			}
			x, y := decode(a.NextCursor), decode(b.NextCursor)
			if x.Scope == y.Scope || x.ID != want[n-1] || x.ID != y.ID || x.Value != y.Value || x.Version != y.Version {
				t.Fatal("cursor position or filter scope changed")
			}
			flat.Cursor, nested.Cursor = a.NextCursor, b.NextCursor
			want = want[n:]
		}
	}
	// Every third issue has this label. Odd rows are private and multiples of ten archived.
	id := data.Labels[1].ID
	var want []string
	for _, i := range []int{6, 12, 18, 24, 36, 42, 48, 54} {
		want = append(want, fmt.Sprintf("%s_issue_%03d", key, i))
	}
	compare(id, want)
	compare("no-matches", nil)
	nested := and(and(leaf(id)))
	base.Filter = nested
	for _, change := range []func(*IssueRecordQuery){
		func(q *IssueRecordQuery) { q.GroupBy = "status"; q.GroupValue = nil },
		func(q *IssueRecordQuery) { q.Reverse = true },
		func(q *IssueRecordQuery) { q.TeamIDs = []string{"team_equiv_a"} },
		func(q *IssueRecordQuery) { q.ProjectIDs = []string{"project"} },
		func(q *IssueRecordQuery) { q.Filter = and(nested) },
		func(q *IssueRecordQuery) { q.Filter = and(and(leaf(id), leaf(id))) },
		func(q *IssueRecordQuery) { q.Filter.Or = []IssueFilter{leaf(id)} },
		func(q *IssueRecordQuery) { q.Filter.Not = &nested },
		func(q *IssueRecordQuery) {
			q.Filter = and(IssueFilter{And: nested.And[0].And, Field: "priority", Values: []string{"1"}})
		},
		func(q *IssueRecordQuery) {
			q.Filter = and(and(IssueFilter{Field: "labels", Operator: "notIn", Values: []string{id}}))
		},
	} {
		q := base
		change(&q)
		read(q, false)
	}
	if _, err := repo.db.ExecContext(t.Context(), "INSERT INTO issue_label_tombstones(workspace_key,label_id,first_label_value,suggested_field) VALUES(?,?,?,?)", key, id, indexKey(id), indexKey("suggestedLabel:"+id)); err != nil {
		t.Fatal(err)
	}
	compare(id, nil)
}

func TestLabelPageProbeCutoffs(t *testing.T) {
	repo, err := OpenDatabase(journalScaleDatabaseConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	key := fmt.Sprintf("label-probe-%d", time.Now().UnixNano())
	data, err := repo.CreateWorkspace(t.Context(), "Label probe", key, "us")
	if err != nil {
		t.Fatal(err)
	}
	defer repo.DeleteWorkspace(t.Context(), key)

	// The first label covers all issues, the second just over half, the third exactly half.
	issues := make([]domain.Issue, 2000)
	for i := range issues {
		issues[i] = perfIssue(data, i)
		issues[i].Labels = data.Labels[:1]
		if i <= 1000 {
			issues[i].Labels = data.Labels[:2]
		}
		if i < 1000 {
			issues[i].Labels = data.Labels[:3]
		}
	}
	importNestedCountIssues(t, repo, key, issues)
	const original = "SELECT COUNT(*) FROM (SELECT 1 FROM issue_label_records l WHERE l.workspace_key=? AND l.label_id IN (?) AND " + liveIssueLabelIndexRow + " LIMIT ?) capped"
	check := func(q IssueRecordQuery, capRows int, density, driven bool) {
		t.Helper()
		var statements []string
		var probeArgs []any
		ctx := WithSQLStatementArgsObserverForTesting(t.Context(), func(sql string, args []any) {
			statements = append(statements, sql)
			if strings.Contains(sql, ") capped") {
				probeArgs = args
			}
		})
		page, err := repo.queryIssueRecordsSQL(ctx, q)
		if err != nil || len(page.Items) != q.Limit || !page.HasMore || page.NextCursor == "" {
			t.Fatalf("limit %d, got %d rows, more=%v: %v", q.Limit, len(page.Items), page.HasMore, err)
		}
		if !slices.Equal(issueIDs(page.Items), issueIDs(issues[:q.Limit])) {
			t.Fatal("unexpected first page order")
		}
		if capRows == 0 {
			if len(statements) != 1 || probeArgs != nil {
				t.Fatal("unexpected label probe")
			}
		} else {
			if len(statements) != 2 || len(probeArgs) < 3 || probeArgs[2] != capRows {
				t.Fatalf("want one probe capped at %d, then one page, got %d statements with probe arguments %v", capRows, len(statements), probeArgs)
			}
			if density && !strings.Contains(statements[0], "issue_collection_counts") || !density && statements[0] != original {
				t.Fatalf("unexpected probe: %s", statements[0])
			}
		}
		if strings.Contains(statements[len(statements)-1], "SELECT DISTINCT l.issue_id FROM issue_label_records") != driven {
			t.Fatalf("wrong label source for limit %d, want driven=%v", q.Limit, driven)
		}
	}
	for _, limit := range []int{1, 50} {
		for i, label := range data.Labels[:3] {
			flat := IssueFilter{And: []IssueFilter{{Field: "labels", Operator: "in", Values: []string{label.ID}}}}
			q := IssueRecordQuery{Workspace: key, Filter: flat, Limit: limit, Summary: true}
			check(q, 2001, false, true)
			q.TeamIDs = []string{data.Teams[0].ID}
			check(q, 10001, false, true)
			q.TeamIDs = nil
			q.Filter = IssueFilter{And: []IssueFilter{flat}}
			if repo.dialect == "mysql" {
				check(q, 2001, true, i == 2)
			} else {
				check(q, 0, false, false)
			}
		}
	}
}

func TestLabelCustomerFilterScope(t *testing.T) {
	f, q := customerOrderPageFixture(t)
	q.Sort, q.Direction, q.IncludeTotal, q.Limit = "customerCount", "desc", true, 10
	label := IssueFilter{Field: "labels", Values: []string{"order-label"}}
	t.Run("nested", func(t *testing.T) {
		query := q
		query.Nested, query.Filter = true, label
		page, err := f.queryIssueRecordsSQL(t.Context(), query)
		if err != nil || page.Total != 3 || !slices.Contains(issueIDs(page.Items), "child") || len(page.Descendants) != 3 {
			t.Fatalf("roots %v total %d descendants %v err %v", issueIDs(page.Items), page.Total, issueIDs(page.Descendants), err)
		}
		assertLabelEquivalence(t, f.SQLiteStore, query)
	})
	t.Run("outer field", func(t *testing.T) {
		query := q
		query.Filter = IssueFilter{Field: "id", Values: []string{"child"}, And: []IssueFilter{label}}
		page, err := f.queryIssueRecordsSQL(t.Context(), query)
		if err != nil || page.Total != 1 || !slices.Equal(issueIDs(page.Items), []string{"child"}) {
			t.Fatalf("issues %v total %d err %v", issueIDs(page.Items), page.Total, err)
		}
		assertLabelEquivalence(t, f.SQLiteStore, query)
	})
}
