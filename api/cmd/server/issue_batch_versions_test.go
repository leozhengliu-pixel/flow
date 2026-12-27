package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func batchConflictRows(t *testing.T, w *httptest.ResponseRecorder, ids ...string) []domain.Issue {
	t.Helper()
	var result struct {
		Code     string
		StaleIDs []string
		Current  []domain.Issue
	}
	if w.Code != http.StatusConflict || json.Unmarshal(w.Body.Bytes(), &result) != nil || result.Code != "VERSION_CONFLICT" ||
		!slices.Equal(result.StaleIDs, ids) || len(result.Current) != len(ids) {
		t.Fatalf("expected %d conflicts, got status %d: %.300s", len(ids), w.Code, w.Body.String())
	}
	for i, issue := range result.Current {
		if issue.ID != ids[i] {
			t.Fatalf("current[%d]=%s, want %s", i, issue.ID, ids[i])
		}
	}
	return result.Current
}

func TestBatchVersionsAtomic(t *testing.T) {
	f := scaleIssueUpdateSetup(t)
	ids := scaleIssueBatchBulk(t, f, 12)[2:]
	last := ids[9]
	ws := f.data.Workspace.URLKey
	f.editBaseline = func(data *domain.Bootstrap) {
		for i := range data.Issues {
			data.Issues[i].SubscriberIDs = nil
		}
	}
	for _, source := range []string{"installed", "warm"} {
		t.Run(source, func(t *testing.T) {
			s := f.reset(t, source)
			viewer := f.data.Viewer
			seen := map[string]int64{}
			for _, id := range ids {
				seen[id] = 1
			}
			if w := f.patch(s, viewer, nil, last, map[string]any{"title": "Live title"}, false); w.Code != http.StatusOK {
				t.Fatal(w.Body.String())
			}
			before := f.state(t)
			var hooks []domain.DomainEvent
			var browser []domain.RealtimeEvent
			s.store.SetWebhookSink(func(_ string, e domain.DomainEvent) { hooks = append(hooks, e) })
			s.store.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) { browser = append(browser, e) })
			send := func(update map[string]any, versions map[string]int64) *httptest.ResponseRecorder {
				return f.batchRequest(t.Context(), s, viewer, nil, ids, update, versions, false)
			}
			title := map[string]any{"title": "Live title"}
			stale := batchConflictRows(t, send(title, seen), last)[0]
			if stale.Title != "Live title" || stale.Version != 2 {
				t.Fatalf("current title=%q version=%d", stale.Title, stale.Version)
			}
			seen["unknown"] = 1
			if w := send(title, seen); w.Code != 400 {
				t.Fatalf("unselected ID: %d", w.Code)
			}
			delete(seen, "unknown")
			delete(seen, last)
			if w := send(title, seen); w.Code != 400 {
				t.Fatalf("missing version: %d", w.Code)
			}
			seen[last] = 0
			if w := send(title, seen); w.Code != 400 {
				t.Fatalf("zero version: %d", w.Code)
			}
			seen[last] = 2
			batchConflictRows(t, send(map[string]any{"priority": 2, "expectedDocumentVersion": 99}, seen), ids...)
			seen[last] = 3
			seen[ids[2]] = 2
			batchConflictRows(t, send(title, seen), ids[2], last)
			seen[last], seen[ids[2]] = 1, 1
			if len(browser) != 0 || len(hooks) != 0 || !reflect.DeepEqual(before, f.state(t)) {
				t.Fatal("refused batch changed rows or published an event")
			}

			head := issueGoldenHead(t, s.store, ws)
			w := send(map[string]any{"priority": 2}, seen)
			var rows []domain.Issue
			if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &rows) != nil || len(rows) != 10 || rows[9].Title != "Live title" || rows[9].Version != 3 {
				t.Fatalf("merge status=%d: %.300s", w.Code, w.Body.String())
			}
			for _, issue := range rows {
				if issue.Priority != 2 {
					t.Fatal("missing priority change", issue.ID)
				}
				seen[issue.ID] = issue.Version
			}
			page, err := s.store.WorkspaceChanges(t.Context(), f.data.Workspace.ID, head, 10)
			if err != nil || len(page.Records) != 1 || len(browser) != 1 || len(hooks) != 1 {
				t.Fatalf("events=%d browser=%d hooks=%d err=%v", len(page.Records), len(browser), len(hooks), err)
			}
			for _, raw := range []json.RawMessage{page.Records[0].Event.Payload, hooks[0].Payload, hooks[0].Snapshot, browser[0].Payload} {
				if bytes.Contains(raw, []byte("expectedVersions")) {
					t.Fatal("request preconditions in event")
				}
			}
			f.exec(t, `DELETE FROM workspace_content_records WHERE workspace_key=? AND kind='issue_field_history' AND resource_id=?`, ws, last)
			// Model an issue with no field checkpoint and complete journal coverage.
			repairFixtureJournal(t, f.repository)
			seen[last]--
			current := batchConflictRows(t, send(map[string]any{"title": "Next"}, seen), last)[0]
			w = f.patch(s, viewer, nil, last, map[string]any{"title": "Next", "expectedVersion": seen[last]}, false)
			var single struct {
				Code    string
				Current domain.Issue
			}
			if w.Code != http.StatusConflict || json.Unmarshal(w.Body.Bytes(), &single) != nil || single.Code != "VERSION_CONFLICT" ||
				single.Current.ID != last || single.Current.Version != current.Version {
				t.Fatalf("single edit without field history: status=%d: %.300s", w.Code, w.Body.String())
			}
			if w := send(map[string]any{"title": "Next"}, nil); w.Code != 200 {
				t.Fatalf("unchecked status=%d", w.Code)
			}
			if used := s.store.MetadataWorkUsedForTesting(); used != 0 {
				t.Fatalf("retained work: %d", used)
			}
		})
	}
}

func TestBatchVersionsRenamedLabel(t *testing.T) {
	f := scaleIssueUpdateSetup(t)
	id := scaleIssueBatchBulk(t, f, 3)[2]
	label := domain.IssueLabel{ID: "label_batch", Name: "Original", Scope: "workspace"}
	f.editBaseline = func(data *domain.Bootstrap) {
		issue, err := issueByID(data, id)
		if err != nil {
			t.Fatal(err)
		}
		data.Labels = append(data.Labels, label)
		issue.Labels = []domain.IssueLabel{label}
	}
	s := f.reset(t, "installed")
	if err := s.store.MutateWorkspace(workspaceFixtureContext(t.Context()), f.data.Workspace.URLKey, "label.updated", label.ID, nil, func(data *domain.Bootstrap) error {
		for i := range data.Labels {
			if data.Labels[i].ID == label.ID {
				data.Labels[i].Name = "Renamed"
				return nil
			}
		}
		return errNotFound
	}); err != nil {
		t.Fatal(err)
	}
	w := f.batchRequest(t.Context(), s, f.data.Viewer, nil, []string{id}, map[string]any{"priority": 2}, map[string]int64{id: 99}, false)
	row := batchConflictRows(t, w, id)[0]
	if len(row.Labels) != 1 || row.Labels[0].ID != label.ID || row.Labels[0].Name != "Renamed" {
		t.Fatalf("current labels = %+v", row.Labels)
	}
}

func TestBatchVersionsProjection(t *testing.T) {
	f := scaleIssueUpdateSetup(t)
	id := scaleIssueBatchBulk(t, f, 3)[2]
	f.editBaseline = func(data *domain.Bootstrap) {
		issue, err := issueByID(data, id)
		if err != nil {
			t.Fatal(err)
		}
		issue.ParentID = &f.hidden.ID
		issue.Project = &domain.ProjectSummary{ID: "batch-private-project"}
		data.Projects = append(data.Projects, domain.Project{ID: issue.Project.ID, Name: "Private project", TeamIDs: []string{f.private}})
	}
	key := &domain.APIKey{ID: "m2-key", Scopes: []string{"read", "write"}, TeamRestriction: "selected", TeamIDs: []string{f.public}}
	var first []byte
	for _, source := range []string{"installed", "warm"} {
		s := f.reset(t, source)
		full := f.batchRequest(t.Context(), s, f.principals[1].user, nil, []string{id}, map[string]any{"priority": 2}, map[string]int64{id: 99}, false)
		if row := batchConflictRows(t, full, id)[0]; row.ParentID == nil || *row.ParentID != f.hidden.ID || row.Project == nil || row.Project.ID != "batch-private-project" {
			t.Fatal("authorized viewer missing references")
		}
		hidden := f.batchRequest(t.Context(), s, f.data.Viewer, key, []string{f.hidden.ID}, map[string]any{"priority": 2}, map[string]int64{f.hidden.ID: 99}, false)
		if hidden.Code != http.StatusForbidden || strings.Contains(hidden.Body.String(), f.hidden.ID) {
			t.Fatalf("out-of-scope conflict status=%d", hidden.Code)
		}
		w := f.batchRequest(t.Context(), s, f.data.Viewer, key, []string{id}, map[string]any{"priority": 2}, map[string]int64{id: 99}, false)
		row := batchConflictRows(t, w, id)[0]
		if row.ParentID != nil || row.Project != nil || strings.Contains(w.Body.String(), f.hidden.ID) || strings.Contains(w.Body.String(), "batch-private-project") {
			t.Fatal("conflict contains a hidden reference")
		}
		if first != nil && !bytes.Equal(first, w.Body.Bytes()) {
			t.Fatal("installed and warm conflict responses differ")
		}
		first = bytes.Clone(w.Body.Bytes())
	}
}

func TestBatchVersionsStatements(t *testing.T) {
	f := scaleIssueUpdateSetup(t)
	ids := scaleIssueBatchBulk(t, f, 1000)
	f.editBaseline = func(data *domain.Bootstrap) {
		for i := range data.Issues {
			data.Issues[i].SubscriberIDs = nil
			data.Issues[i].Priority = 2
		}
	}
	for _, source := range []string{"installed", "warm"} {
		t.Run(source, func(t *testing.T) {
			s := f.reset(t, source)
			update := map[string]any{"title": "Current title"}
			w := f.batch(s, f.data.Viewer, nil, ids, update, false)
			var live []domain.Issue
			if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &live) != nil || len(live) != 1000 {
				t.Fatalf("seed status=%d", w.Code)
			}
			versions := map[string]int64{}
			for _, row := range live {
				versions[row.ID] = row.Version
			}
			count := func(expected map[string]int64, different int, conflict bool) int {
				t.Helper()
				total, history := 0, 0
				ctx := store.WithSQLStatementArgsObserverForTesting(t.Context(), func(sql string, args []any) {
					total++
					if strings.HasPrefix(sql, "SELECT") && len(args) > 1 && args[1] == "issue_field_history" {
						history++
						if len(args) > 502 {
							t.Fatal("history read exceeds 500 issues")
						}
					}
				})
				w := f.batchRequest(ctx, s, f.data.Viewer, nil, ids, update, expected, false)
				if conflict {
					batchConflictRows(t, w, ids[:different]...)
				} else if w.Code != 200 {
					t.Fatalf("status=%d: %.300s", w.Code, w.Body.String())
				}
				if history != (different+499)/500 {
					t.Fatalf("%d differing rows: %d history reads", different, history)
				}
				if used := s.store.MetadataWorkUsedForTesting(); used != 0 {
					t.Fatalf("retained work: %d", used)
				}
				return total
			}
			base := count(nil, 0, false)
			if n := count(versions, 0, false); n != base || n == 0 {
				t.Fatalf("matching=%d unchecked=%d statements", n, base)
			}
			for i, id := range ids {
				versions[id]--
				if i == 499 || i == 999 {
					count(versions, i+1, true)
				}
			}
			// A different field can still merge. Keep the edit a no-op to
			// count every extra statement independently of the write path.
			update = map[string]any{"priority": 2}
			base = count(nil, 0, false)
			if n := count(versions, 1000, false); n != base+2 {
				t.Fatalf("merge=%d unchecked=%d statements", n, base)
			}
		})
	}
}

func TestBatchVersionsRevoked(t *testing.T) {
	f := scaleIssueUpdateSetup(t)
	s := f.reset(t, "warm")
	viewer, id := f.principals[4].user, f.hidden.ID
	r := f.literalRequest(viewer, nil, nil)
	_, query, err := s.issueRecordsQuery(r)
	if err != nil {
		t.Fatal(err)
	}
	ids := []string{id}
	if visible, err := s.store.VisibleIssueRecordIDs(r.Context(), query, ids); err != nil || !visible[id] {
		t.Fatalf("expected private team access at admission: %v", err)
	}
	f.triageMemberSnapshotsTeamMember(t, f.private, viewer.ID, false)
	const title = "Revised private title"
	peer := &server{store: f.repository}
	if w := f.patch(peer, f.principals[1].user, nil, id, map[string]any{"title": title}, false); w.Code != http.StatusOK {
		t.Fatalf("peer edit status=%d", w.Code)
	}
	versions := map[string]int64{id: f.hidden.Version}
	update := map[string]any{"title": "Requested change"}
	batchConflictRows(t, f.batchRequest(t.Context(), s, f.principals[1].user, nil, ids, update, versions, false), id)
	w := f.batchRequest(r.Context(), s, viewer, nil, ids, update, versions, false)
	if w.Code != http.StatusForbidden || strings.Contains(w.Body.String(), id) || strings.Contains(w.Body.String(), title) ||
		strings.Contains(w.Body.String(), "staleIds") || strings.Contains(w.Body.String(), "current") {
		t.Fatalf("expected a refusal without issue data, status=%d", w.Code)
	}
}

func TestBatchVersionsRouter(t *testing.T) {
	f := scaleIssueUpdateSetup(t)
	client := f.principalClients[f.principals[2].user.ID]
	url := f.host.URL + "/api/issue-records/batch"
	id := f.visible.ID
	for _, test := range []struct {
		name, selected, versions string
		want                     int
	}{
		{"unknown map key", id, `,"expectedVersions":{"unknown":1}`, 400},
		{"inaccessible issue", f.hidden.ID, fmt.Sprintf(`,"expectedVersions":{%q:1}`, f.hidden.ID), 403},
		{"unknown issue", "unknown", `,"expectedVersions":{"unknown":1}`, 403},
		{"null", id, `,"expectedVersions":null`, 400},
		{"duplicate map", id, fmt.Sprintf(`,"expectedVersions":{%q:1},"expectedVersions":{%q:1}`, id, id), 400},
		{"valid map", id, fmt.Sprintf(`,"expectedVersions":{%q:99}`, id), 409},
		{"omitted", id, "", 200},
	} {
		t.Run(test.name, func(t *testing.T) {
			body := fmt.Sprintf(`{"issueIds":[%q],"update":{"title":"Edited"}%s}`, test.selected, test.versions)
			if got := authRequestStatus(t, client, http.MethodPost, url, json.RawMessage(body), f.data.Workspace.URLKey); got != test.want {
				t.Fatalf("status=%d want=%d", got, test.want)
			}
		})
	}
}

func TestBatchVersionsVisibilityFailure(t *testing.T) {
	f := scaleIssueUpdateSetup(t)
	s := f.reset(t, "warm")
	id := f.visible.ID
	fault := &failingDatabase{Context: t.Context(), done: make(chan struct{})}
	fired := false
	ctx := store.WithSQLStatementObserver(fault, func(string) {
		if !fired && calledFrom(".visibleIssueRecordIDsFrom") {
			fired = true
			close(fault.done)
		}
	})
	w := f.batchRequest(ctx, s, f.data.Viewer, nil, []string{id}, map[string]any{"title": "Edit"}, map[string]int64{id: 99}, false)
	if !fired || w.Code != http.StatusServiceUnavailable || strings.Contains(w.Body.String(), id) {
		t.Fatalf("visibility fault=%t status=%d", fired, w.Code)
	}
}

func TestBatchVersionsRetryPatch(t *testing.T) {
	f := scaleIssueUpdateSetup(t)
	ids := scaleIssueBatchBulk(t, f, 4)[2:]
	f.editBaseline = func(data *domain.Bootstrap) {
		for i := range data.Issues {
			data.Issues[i].SubscriberIDs = nil
		}
	}
	for _, field := range []string{"title", "priority"} {
		t.Run(field, func(t *testing.T) {
			s := f.reset(t, "reopened")
			peer := &server{store: f.repository}
			var rolledBack atomic.Bool
			s.store.SetWriteCommitForTesting(t, false, func() error {
				if calledFrom(".mutateBoundedIssueBatch") && rolledBack.CompareAndSwap(false, true) {
					return store.ErrConcurrentWrite
				}
				return nil
			}, nil, false)
			// The retry checks the actor before opening its new transaction.
			patched := false
			ctx := store.WithSQLStatementObserver(t.Context(), func(string) {
				if !rolledBack.Load() || patched || !calledFrom(".mutationWorkspaceRole") {
					return
				}
				patched = true
				done := make(chan *httptest.ResponseRecorder, 1)
				go func() {
					done <- f.patch(peer, f.data.Viewer, nil, ids[1], map[string]any{"title": "Peer title"}, false)
				}()
				if w := <-done; w.Code != 200 {
					t.Fatalf("peer edit status=%d", w.Code)
				}
			})
			update := map[string]any{"title": "Batch title"}
			if field == "priority" {
				update = map[string]any{"priority": 2}
			}
			w := f.batchRequest(ctx, s, f.data.Viewer, nil, ids, update, map[string]int64{ids[0]: 1, ids[1]: 1}, false)
			if !patched {
				t.Fatalf("missed retry, status=%d", w.Code)
			}
			if field == "title" {
				row := batchConflictRows(t, w, ids[1])[0]
				first, err := s.store.IssueRecord(t.Context(), f.data.Workspace.URLKey, ids[0])
				if err != nil || first.Version != 1 || row.Version != 2 || row.Title != "Peer title" {
					t.Fatalf("unexpected rows: first=%d stale=%d err=%v", first.Version, row.Version, err)
				}
				return
			}
			var rows []domain.Issue
			if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &rows) != nil || len(rows) != 2 ||
				rows[0].Priority != 2 || rows[0].Version != 2 || rows[1].Priority != 2 || rows[1].Version != 3 || rows[1].Title != "Peer title" {
				t.Fatalf("expected merged priority after retry, status=%d", w.Code)
			}
		})
	}
}
