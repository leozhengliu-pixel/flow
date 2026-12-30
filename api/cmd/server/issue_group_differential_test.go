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

func TestFamilyCloseDifferential(t *testing.T) {
	t.Run("statements", func(t *testing.T) { checkIssueGroupStatements(t, "family") })
	t.Run("refusals", func(t *testing.T) {
		f := scaleIssueUpdateSetup(t)
		for _, test := range []struct {
			id      string
			version int
			cancel  bool
			status  int
		}{
			{f.visible.ID, 99, false, http.StatusConflict},
			{"missing-parent", 1, false, http.StatusNotFound},
			{f.hidden.ID, 1, false, http.StatusNotFound},
			{f.visible.ID, 1, true, http.StatusRequestTimeout},
		} {
			checkIssueGroupRefusal(t, f, test.status, func(s *server) *httptest.ResponseRecorder {
				return f.patch(s, f.principals[2].user, nil, test.id, map[string]any{"stateId": "state_done", "expectedVersion": test.version}, test.cancel)
			})
		}
	})
	t.Run("mixed", func(t *testing.T) {
		p := newIssueUpdatePeers(t)
		db := replayLimitDB(t, &scaleDatabase{config: p.config})
		defer db.Close()
		run := func(side string, handler http.Handler) []any {
			parent := "parent-" + side
			p.column = "todo"
			p.seed(t, "edit-team", [2]string{parent}, [2]string{"first-" + side, parent}, [2]string{"last-" + side, parent})
			p.column = "done"
			p.seed(t, "edit-team", [2]string{"closed-" + side, parent})
			w := p.patch(t, handler, p.admin, parent, `{"stateId":"edit-team-done","expectedVersion":1}`, nil)
			if w.Code != http.StatusOK {
				t.Fatalf("%s HTTP %d", side, w.Code)
			}
			event, ok := p.edited.Load(parent)
			if !ok {
				t.Fatal("missing family event")
			}
			args := event.([]any)
			got := []any{comparableEdit(t, side, argumentBytes(args[3])), comparableEdit(t, side, argumentBytes(args[4]))}
			for _, prefix := range []string{"parent", "first", "last", "closed"} {
				id := prefix + "-" + side
				var raw, history []byte
				if err := db.QueryRow("SELECT i.data,h.data FROM issue_records i JOIN workspace_content_records h ON h.workspace_key=i.workspace_key AND h.resource_id=i.id AND h.kind='issue_field_history' WHERE i.workspace_key=? AND i.id=?", p.workspace, id).Scan(&raw, &history); err != nil {
					t.Fatal(err)
				}
				var row domain.Issue
				var checkpoint struct {
					Version int64
					Fields  map[string]int64
				}
				want := int64(2)
				if prefix == "closed" {
					want = 1
				}
				if json.Unmarshal(raw, &row) != nil || row.Version != want || row.State.Type != "completed" || json.Unmarshal(history, &checkpoint) != nil || checkpoint.Version != want || want == 2 && checkpoint.Fields["stateId"] != 2 {
					t.Fatalf("%s version=%d history=%d state=%s", id, row.Version, checkpoint.Version, row.State.Type)
				}
				values := comparableEdit(t, side, raw).(map[string]any)
				// Each parent enters above the previous completed row.
				if prefix == "parent" {
					delete(values, "sortOrder")
				}
				got = append(got, values, checkpoint)
			}
			return got
		}
		want := run("installed", p.host.Config.Handler)
		got := run("snapshot", p.peer)
		if !reflect.DeepEqual(got, want) || p.refreshes.Load() != 0 {
			t.Fatalf("family differs on peer, refreshes=%d: %v", p.refreshes.Load(), editDifferences("", got, want))
		}
	})
}

func TestIssueGroupSecondPartRollback(t *testing.T) {
	for _, action := range []string{"family", "template"} {
		t.Run(action, func(t *testing.T) {
			const n = 101
			f := issueGroupFixture(t, action, n, n)
			key := f.data.Workspace.URLKey
			snapshot := func() []any {
				reader := scaleTriageWriterFixture{reader: &scaleDatabase{config: f.config, reader: f.db.DB}}
				return []any{
					f.syncState(t),
					reader.rows(t, "SELECT last_number FROM issue_number_sequences WHERE workspace_key=?", key),
					reader.rows(t, "SELECT resource_id,id,data FROM workspace_content_records WHERE workspace_key=? ORDER BY kind,resource_id,id", key),
					issueGoldenHead(t, f.repository, key),
				}
			}
			before := snapshot()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var parts []int
			ctx = store.WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
				if strings.HasPrefix(q, "INSERT INTO issue_records(") {
					parts = append(parts, len(args))
					if len(parts) == 2 {
						cancel()
					}
				}
			})
			r, _ := issueGroupRequest(t, f, action, n, 0)
			w := httptest.NewRecorder()
			f.host.Config.Handler.ServeHTTP(w, r.WithContext(ctx))
			// Each issue upsert binds twenty columns.
			if !reflect.DeepEqual(parts, []int{100 * 20, 20}) || w.Code < 400 {
				t.Fatalf("upsert argument counts %v, HTTP %d", parts, w.Code)
			}
			if !reflect.DeepEqual(before, snapshot()) {
				t.Fatal("second part refusal changed issue rows, history, counters, sequence or events")
			}
		})
	}
}

// A title edit forces the single-row path. Roll it back after measuring the
// child's columns and old row so the status-only PATCH sees the same family.
func peerFamilyRowPeak(t *testing.T, p *issueUpdatePeers, parent string) int {
	t.Helper()
	var columns, decode, writes int
	stop := p.installed.ObserveMetadataWorkForTesting(func(_, requested int, refused bool) {
		if refused || !calledFrom(".writeIssueRecordLocked") {
			return
		}
		if calledFrom(".reserveIssueRecordColumns") {
			columns = max(columns, requested)
		}
		if calledFrom(".reserveIssueRecordDecoding") {
			decode = max(decode, requested)
		}
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	w := p.send(ctx, p.peer, p.admin, "/api/issue-records/", parent, `{"stateId":"edit-next-done","expectedVersion":1,"title":"Closing"}`, func(q string) {
		if strings.HasPrefix(q, "INSERT INTO issue_records(") {
			writes++
			if writes == 2 {
				cancel()
			}
		}
	})
	stop()
	// The old detail alone needs 16 copies of the escaped description.
	// Only one decode remains after both columns and the first decode.
	const descriptionWork = 16 * (1400*31 + 2)
	if w.Code < 400 || writes != 2 || columns < descriptionWork || decode == 0 || decode >= descriptionWork {
		t.Fatalf("single-row probe HTTP %d, writes %d, columns %d, decode %d", w.Code, writes, columns, decode)
	}
	return columns + 2*decode
}

func TestFamilyClosePeerScratch(t *testing.T) {
	for _, mode := range []string{"held", "free"} {
		t.Run(mode, func(t *testing.T) {
			const child, parent = "a-child", "z-parent"
			p := newIssueUpdatePeers(t)
			p.childText = strings.Repeat("<p>OK</p>\n", 1400)
			p.seed(t, "edit-next", [2]string{parent}, [2]string{child, parent})
			peak := peerFamilyRowPeak(t, p, parent)
			reader := replayLimitDB(t, &scaleDatabase{config: p.config})
			defer reader.Close()
			var raw []byte
			if err := reader.QueryRow("SELECT data FROM issue_records WHERE workspace_key=? AND id=?", p.workspace, child).Scan(&raw); err != nil || len(raw) > 64<<10 {
				t.Fatalf("stored child %d bytes: %v", len(raw), err)
			}

			repo := p.installed
			limit := repo.MetadataWorkLimitForTesting()
			trace := &issueGroupTrace{counts: map[string]int{}}
			var release func()
			var widths []int
			var reserved, refused, full bool
			stop := repo.ObserveMetadataWorkForTesting(func(held, requested int, denied bool) {
				if requested > peak && calledFrom(".persistChanges") && !calledFrom(".writeIssueRecordBatch") {
					reserved, refused = !denied, denied
				}
				if !denied && held+requested == limit && calledFrom(".syncApplicationTask") {
					full = true
				}
			})
			p.statement = func(q string, args []any) {
				// The authority lock follows the callback and precedes history.
				if mode == "held" && release == nil && calledFrom(".lockWriteAuthority") && calledFrom(".(*issueRowWrite).apply") {
					var err error
					release, err = repo.HoldMetadataWorkForTesting(limit - repo.MetadataWorkUsedForTesting() - peak)
					if err != nil {
						t.Errorf("hold concurrent work: %v", err)
					}
				}
				if !calledFrom(".persistChanges") {
					// The issue rows and task checks precede activity publication.
					if release != nil && issueGroupSQL(q, args) == "activities" {
						release()
						release = nil
					}
					return
				}
				trace.observe(q, args)
				switch issueGroupSQL(q, args) {
				case "historyRead":
					if !reserved && !refused {
						t.Error("history read before scratch admission")
					}
				case "upsert":
					widths = append(widths, len(args))
				}
			}
			w := p.patch(t, p.peer, p.admin, parent, `{"stateId":"edit-next-done","expectedVersion":1}`, nil)
			stop()
			if release != nil {
				release()
			}
			if w.Code != http.StatusOK {
				t.Fatalf("close HTTP %d with single-row peak %d", w.Code, peak)
			}
			counts := trace.counts
			if mode == "held" {
				if !refused || !full || !reflect.DeepEqual(widths, []int{20, 20}) || counts["historyWrite"] != 2 {
					t.Fatalf("scratch refused %t, task reached limit %t, upserts %v, counts %v", refused, full, widths, counts)
				}
			} else if !reserved || !reflect.DeepEqual(widths, []int{40}) || counts["historyRead"] != 1 || counts["historyWrite"] != 1 || counts["indexRead"] != 6 {
				t.Fatalf("scratch admitted %t, upserts %v, counts %v", reserved, widths, counts)
			}
			for _, id := range []string{parent, child} {
				var issue domain.Issue
				if err := reader.QueryRow("SELECT data FROM issue_records WHERE workspace_key=? AND id=?", p.workspace, id).Scan(&raw); err != nil {
					t.Fatal(err)
				}
				if json.Unmarshal(raw, &issue) != nil || issue.State.ID != "edit-next-done" || issue.Version != 2 || id == child && issue.Description != p.childText {
					t.Fatalf("%s state %q version %d description length %d", id, issue.State.ID, issue.Version, len(issue.Description))
				}
			}
		})
	}
}

func TestFamilyCloseUsesLockedChild(t *testing.T) {
	p := newIssueUpdatePeers(t)
	const child, parent = "a-child", "z-parent"
	p.seed(t, "edit-next", [2]string{parent}, [2]string{child, parent})
	db := &scaleDatabase{config: p.config}
	reader := replayLimitDB(t, db)
	defer reader.Close()
	head := issueGoldenHead(t, p.writer, p.workspace)
	f := referenceFixture{scalePlatformFixture: p.scalePlatformFixture}
	edit := f.request(t, http.MethodPatch, "/api/issue-records/"+child, map[string]any{"title": "Revised", "expectedVersion": 1})
	closeParent := f.request(t, http.MethodPatch, "/api/issue-records/"+parent, map[string]any{"stateId": "edit-next-done", "expectedVersion": 1})
	edited, closed := httptest.NewRecorder(), httptest.NewRecorder()
	first := func(ctx context.Context) { p.host.Config.Handler.ServeHTTP(edited, edit.WithContext(ctx)) }
	second := func(ctx context.Context) { p.peer.ServeHTTP(closed, closeParent.WithContext(ctx)) }
	if reader.driver == "sqlite" {
		// The single writer serializes these edits before planning.
		first(t.Context())
		second(t.Context())
	} else {
		// Keep the title edit uncommitted until the close has planned its
		// family and is waiting on the child at the start of the lock pass.
		var editing, waiting, grouped atomic.Bool
		holdIssueReferenceWrite(t, db, first, second, func(q string) bool {
			// The next statement of the first handler closes this window.
			upsert := strings.HasPrefix(q, "INSERT INTO issue_records(")
			editing.Store(upsert)
			return upsert
		}, func(q string, args []any) {
			if strings.HasPrefix(q, "INSERT INTO issue_records(") && len(args) == 2*20 {
				grouped.Store(true)
			}
			if editing.Load() && strings.HasPrefix(q, "SELECT id,data FROM issue_records") && strings.HasSuffix(q, " FOR UPDATE") &&
				len(args) == 3 && args[1] == child && args[2] == parent {
				waiting.Store(true)
			}
		}, nil)
		if !waiting.Load() || !grouped.Load() {
			t.Fatalf("planned family lock=%t, grouped close=%t", waiting.Load(), grouped.Load())
		}
	}
	if edited.Code != http.StatusOK || closed.Code != http.StatusOK {
		t.Fatalf("child edit HTTP %d, parent close HTTP %d", edited.Code, closed.Code)
	}
	var raw, history []byte
	if err := reader.QueryRow("SELECT i.data,h.data FROM issue_records i JOIN workspace_content_records h ON h.workspace_key=i.workspace_key AND h.resource_id=i.id AND h.kind='issue_field_history' WHERE i.workspace_key=? AND i.id=?", p.workspace, child).Scan(&raw, &history); err != nil {
		t.Fatal(err)
	}
	var row domain.Issue
	var checkpoint struct {
		Version int64
		Fields  map[string]int64
	}
	if json.Unmarshal(raw, &row) != nil || row.Title != "Revised" || row.Version != 3 || row.State.ID != "edit-next-done" ||
		row.ParentID == nil || *row.ParentID != parent || json.Unmarshal(history, &checkpoint) != nil ||
		checkpoint.Version != 3 || checkpoint.Fields["title"] != 2 || checkpoint.Fields["stateId"] != 3 {
		t.Fatalf("child title %q v%d state %s, history %v", row.Title, row.Version, row.State.ID, checkpoint)
	}
	page, err := p.writer.WorkspaceChanges(t.Context(), p.data.Workspace.ID, head, 3)
	if err != nil || page.ResyncRequired || page.HasMore || len(page.Records) != 2 {
		t.Fatalf("expected one edit and one close event, got %d: %v", len(page.Records), err)
	}
	events := map[string]int{}
	for _, change := range page.Records {
		if change.Event.Type == "issue.updated" {
			events[change.Event.AggregateID]++
		}
	}
	if events[child] != 1 || events[parent] != 1 {
		t.Fatalf("unexpected issue updates %v", events)
	}
}
