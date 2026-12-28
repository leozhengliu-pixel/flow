package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// Compare the response, events and persisted rows on warm and reloaded stores.
// A refusal must also leave the preimage intact on each store independently.
func checkIssueGroupRefusal(t *testing.T, f scaleIssueUpdateFixture, want int, call func(*server) *httptest.ResponseRecorder) {
	t.Helper()
	f.differential(t, t.Name(), func(s *server) *httptest.ResponseRecorder {
		before := f.state(t)
		w := call(s)
		if w.Code != want || !reflect.DeepEqual(before, f.state(t)) {
			t.Fatalf("expected HTTP %d and unchanged rows, got HTTP %d", want, w.Code)
		}
		return w
	})
}

func TestBulkStatusReadDifferential(t *testing.T) {
	f := scaleIssueUpdateSetup(t)
	ids := scaleIssueBatchBulk(t, f, 12)[2:]
	f.editBaseline = func(d *domain.Bootstrap) {
		for i := range d.Issues {
			row := &d.Issues[i]
			row.SubscriberIDs = nil
			if row.ID == ids[2] || row.ID == ids[3] {
				row.ParentID = &ids[0]
			}
			if row.ID == ids[0] {
				row.SubIssueIDs = []string{ids[2], ids[3]}
			}
		}
	}
	update := map[string]any{"stateId": "state_todo"}
	member := f.principals[2].user
	for _, id := range []string{f.hidden.ID, "missing-status-row"} {
		body := map[string]any{"issueIds": []string{ids[0], id}, "update": update}
		before := f.state(t)
		status := authRequestStatus(t, f.principalClients[member.ID], http.MethodPost, f.host.URL+"/api/issue-records/batch", body, f.data.Workspace.URLKey)
		if status != http.StatusForbidden || !reflect.DeepEqual(before, f.state(t)) {
			t.Fatalf("mixed selection HTTP %d", status)
		}
	}
	versions := map[string]int64{}
	for _, id := range ids {
		versions[id] = 1
	}
	versions[ids[4]] = 99
	checkIssueGroupRefusal(t, f, http.StatusConflict, func(s *server) *httptest.ResponseRecorder {
		w := f.batchRequest(t.Context(), s, member, nil, ids, update, versions, false)
		batchConflictRows(t, w, ids[4])
		return w
	})
	checkIssueGroupRefusal(t, f, http.StatusRequestTimeout, func(s *server) *httptest.ResponseRecorder {
		return f.batch(s, member, nil, ids, update, true)
	})
	f.differential(t, "status with siblings", func(s *server) *httptest.ResponseRecorder {
		trace := &issueGroupTrace{counts: map[string]int{}}
		ctx := store.WithSQLStatementArgsObserverForTesting(t.Context(), trace.observe)
		w := f.batchRequest(ctx, s, member, nil, ids, update, nil, false)
		if w.Code != http.StatusOK || trace.counts["recheck"] != 1 {
			t.Fatalf("status HTTP %d, want one family recheck, got %v", w.Code, trace.counts)
		}
		return w
	})
}

// Count only persistence work. Admission, discovery and result projection can
// read the same tables, including the selected issue and permissions.
func checkIssueGroupStatements(t *testing.T, action string) {
	t.Helper()
	const n = 10
	f := issueGroupFixture(t, action, n, n)
	key := f.data.Workspace.URLKey
	head := issueGoldenHead(t, f.repository, key)
	snapshot := func() []string {
		var result []string
		for _, q := range []string{
			"SELECT data FROM issue_records WHERE workspace_key=? ORDER BY id",
			"SELECT data FROM workspace_content_records WHERE workspace_key=? ORDER BY kind,resource_id,id",
			"SELECT last_number FROM issue_number_sequences WHERE workspace_key=?",
		} {
			rows, err := f.db.Query(q, key)
			if err != nil {
				t.Fatal(err)
			}
			for rows.Next() {
				var value string
				if err := rows.Scan(&value); err != nil {
					rows.Close()
					t.Fatal(err)
				}
				result = append(result, value)
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
		}
		return result
	}
	before := snapshot()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var reached atomic.Bool
	ctx = store.WithSQLStatementObserver(ctx, func(q string) {
		if strings.HasPrefix(q, "INSERT INTO issue_records(") {
			reached.Store(true)
			cancel()
		}
	})
	r, _ := issueGroupRequest(t, f, action, n, 0)
	w := httptest.NewRecorder()
	f.host.Config.Handler.ServeHTTP(w, r.WithContext(ctx))
	if !reached.Load() || w.Code < 400 || !reflect.DeepEqual(before, snapshot()) || issueGoldenHead(t, f.repository, key) != head {
		t.Fatalf("cancellation at upsert reached=%t HTTP=%d", reached.Load(), w.Code)
	}
	trace := &issueGroupTrace{counts: map[string]int{}}
	ctx = store.WithSQLStatementArgsObserverForTesting(t.Context(), func(q string, args []any) {
		if calledFrom(".writeIssueRecordLocked") || calledFrom(".writeIssueRecordBatch") || calledFrom(".recordIssueFieldHistory") {
			trace.observe(q, args)
		}
	})
	r, ids := issueGroupRequest(t, f, action, n, 0)
	w = httptest.NewRecorder()
	f.host.Config.Handler.ServeHTTP(w, r.WithContext(ctx))
	checkIssueGroup(t, f, action, n, ids, w)
	counts := trace.counts
	if counts["upsert"] != 1 || counts["indexRead"] != 6 || counts["historyRead"] != 1 || counts["historyWrite"] != 1 || counts["discovery"]+counts["prior"] > 1 {
		t.Fatalf("expected one group of at most ten statements for issue rows, history and index reads, got %v", counts)
	}
}

func TestTemplateCreateDifferential(t *testing.T) {
	t.Run("statements", func(t *testing.T) { checkIssueGroupStatements(t, "template") })
	f := scaleIssueUpdateSetup(t)
	f.scaleTriageWriterFixture.prepare = f.prepare(scaleIssueUpdateCase{})
	f.editBaseline = func(d *domain.Bootstrap) {
		existing := f.visible
		existing.ID, existing.Number, existing.Identifier, existing.Version = "issue_90001", 90001, "STEPS-90001", 4
		d.Issues = append(d.Issues, existing)
		d.IssueTemplates = []domain.IssueTemplate{{ID: "steps", Name: "Steps", TeamID: f.public, SubIssues: []domain.TemplateSubIssue{{ID: "first", Title: "First"}, {ID: "last", Title: "Last"}}}}
	}
	create := func(s *server, parent string, stop bool) *httptest.ResponseRecorder {
		body := map[string]any{"teamId": f.public, "templateId": "steps"}
		if parent != "" {
			body["parentId"] = parent
		}
		return issueCreationCreate(t, f, s, f.data.Viewer, nil, body, false, stop)
	}
	for _, parent := range []string{"missing-issue", f.hidden.ID} {
		checkIssueGroupRefusal(t, f, http.StatusForbidden, func(s *server) *httptest.ResponseRecorder {
			return create(s, parent, false)
		})
	}
	checkIssueGroupRefusal(t, f, http.StatusRequestTimeout, func(s *server) *httptest.ResponseRecorder {
		return create(s, "", true)
	})
	for _, stale := range []bool{false, true} {
		f.differential(t, "checklist", func(s *server) *httptest.ResponseRecorder {
			if stale {
				f.exec(t, "UPDATE issue_number_sequences SET last_number=90000 WHERE workspace_key=?", f.data.Workspace.URLKey)
			}
			w := create(s, "", false)
			var root domain.Issue
			if w.Code != http.StatusCreated || json.Unmarshal(w.Body.Bytes(), &root) != nil || len(root.SubIssueIDs) != 2 || stale && root.Number != 90001 {
				t.Fatalf("checklist stale=%t HTTP=%d number=%d children=%d", stale, w.Code, root.Number, len(root.SubIssueIDs))
			}
			return w
		})
	}
}
