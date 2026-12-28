package store

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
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
