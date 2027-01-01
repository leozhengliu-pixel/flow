package main

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
	"flow/api/internal/telemetry"

	logs "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	"google.golang.org/protobuf/proto"
)

type projectStageWriter struct {
	*httptest.ResponseRecorder
	elapsed time.Duration
}

func (w *projectStageWriter) Write(p []byte) (int, error) {
	start := time.Now()
	defer func() { w.elapsed += time.Since(start) }()
	time.Sleep(100 * time.Millisecond)
	return w.ResponseRecorder.Write(p)
}

// The slow log of a project list names the step its time went to. Every
// statement is slowed here, so an untimed step would leave a gap.
func TestProjectListSlowLogAccountsForItsTime(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo, err := store.OpenDatabaseContext(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	f := resourceAccessScaleFixture(t, repo)
	if err := f.service.stopDeliveryScheduler(t.Context()); err != nil {
		t.Fatal(err)
	}
	project, customer := idgen.New("list-stage-project-"), idgen.New("list-stage-customer-")
	if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), f.data.Workspace.URLKey, "test.project_list_stages", project, nil, func(data *domain.Bootstrap) error {
		data.Projects = append(data.Projects, domain.Project{ID: project, Name: "Timed project", TeamIDs: []string{f.data.Teams[0].ID}})
		data.Customers = append(data.Customers, domain.Customer{ID: customer, Name: "Timed customer"})
		data.CustomerRequests = append(data.CustomerRequests, domain.CustomerRequest{ID: idgen.New("list-stage-request-"), ProjectID: project, CustomerID: customer})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	events := make(chan map[string]int64, 4)
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		batch := &logs.ExportLogsServiceRequest{}
		if raw, err := io.ReadAll(r.Body); err != nil || proto.Unmarshal(raw, batch) != nil {
			t.Error("could not decode the slow request log")
			return
		}
		for _, resource := range batch.ResourceLogs {
			for _, scope := range resource.ScopeLogs {
				for _, record := range scope.LogRecords {
					if record.EventName != "flow.request.slow" {
						continue
					}
					event := map[string]int64{}
					for _, attr := range record.Attributes {
						event[attr.Key] = attr.Value.GetIntValue()
					}
					events <- event
				}
			}
		}
	}))
	defer collector.Close()
	rec, err := telemetry.New(telemetry.Options{Enabled: true, SlowRequest: time.Millisecond, Routes: []string{"/api/projects", "/api/projects/{id}"},
		Targets: [3]telemetry.Target{{}, {}, {URL: collector.URL + "/v1/logs", Interval: 20 * time.Millisecond}}})
	if err != nil {
		t.Fatal(err)
	}
	rec.Start()
	defer rec.Close(t.Context())
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/projects", f.service.listProjectRecords)
	peer := projectDetailPeer(t, config, f.data.Workspace.URLKey)
	detailMux := http.NewServeMux()
	detailMux.HandleFunc("GET /api/projects/{id}", peer.getProjectRecord)
	detailHandler := telemetryHandler(rec, detailMux, peer.withColdMetadataRouteMux(detailMux, peer.authenticate(detailMux)), false)
	handler := telemetryHandler(rec, mux, f.service.withColdMetadataRouteMux(mux, f.service.authenticate(mux)), false)
	filter := url.QueryEscape(`[{"field":"customers","operator":"is","values":["customer:` + customer + `"]}]`)
	for _, path := range []string{"/api/projects?includeTotal=true", "/api/projects?filter=" + filter, "/api/projects/" + project} {
		r := scaleSmallReadRequest(f, path)
		r = r.WithContext(store.WithSQLStatementObserver(r.Context(), func(string) { time.Sleep(20 * time.Millisecond) }))
		w := &projectStageWriter{ResponseRecorder: httptest.NewRecorder()}
		detail := path == "/api/projects/"+project
		if detail {
			detailHandler.ServeHTTP(w, r)
		} else {
			handler.ServeHTTP(w, r)
		}
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "Timed project") || !detail && !strings.Contains(w.Body.String(), "Timed customer") {
			t.Fatalf("project request returned %d: %.300s", w.Code, w.Body)
		}
		var event map[string]int64
		select {
		case event = <-events:
		case <-time.After(5 * time.Second):
			t.Fatal("the slow project request was not logged")
		}
		t.Logf("%s %v", path, event)
		checkProjectStages(t, event, detail, w.elapsed)
	}
	for _, refused := range []bool{false, true} {
		mux := http.NewServeMux()
		mux.HandleFunc("GET /api/projects/{id}", func(w http.ResponseWriter, r *http.Request) {
			stage, status := telemetry.ProjectDetailEncode, http.StatusOK
			if refused {
				stage, status = telemetry.Authorization, http.StatusForbidden
			}
			defer telemetry.Begin(r.Context(), stage).End()
			time.Sleep(20 * time.Millisecond)
			writeJSON(w, status, map[string]bool{"ok": !refused})
		})
		r := scaleSmallReadRequest(f, "/api/projects/"+project)
		if !refused {
			r.Header.Set("Accept-Encoding", "gzip")
		}
		w := &projectStageWriter{ResponseRecorder: httptest.NewRecorder()}
		telemetryHandler(rec, mux, compressAPIResponses(mux), false).ServeHTTP(w, r)
		if !refused && w.Header().Get("Content-Encoding") != "gzip" {
			t.Fatal("expected compressed response")
		}
		select {
		case event := <-events:
			stage := "project.detail.encode"
			if refused {
				stage = "project.policy"
			}
			work := event["flow.stage."+stage+"_us"]
			covered := work + event["flow.stage.project.write_us"]
			total := event["flow.duration_ms"] * 1000
			if work < 20000 || covered < total*9/10 || covered > total+1000 {
				t.Errorf("%s took %d us, accounted for %d of %d us with writes", stage, work, covered, total)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("missing project response timings")
		}
	}
}

func checkProjectStages(t *testing.T, event map[string]int64, detail bool, elapsed time.Duration) {
	t.Helper()
	stage := func(name string) int64 {
		t.Helper()
		elapsed, ok := event["flow.stage."+name+"_us"]
		if !ok {
			t.Errorf("the slow log has no %s", name)
		}
		return elapsed
	}
	write := stage("project.write")
	if write < elapsed.Microseconds() {
		t.Errorf("recorded %d us for %v of response writes", write, elapsed)
	}
	// Freshness and selection occur inside authorization. The issue count
	// is part of the page. Count each outer interval exactly once.
	auth := stage("authorization")
	policy := stage("project.policy") + event["flow.stage.authorization.workspace_freshness_us"]
	accounted := stage("authentication") + write
	if detail {
		if read := stage("project.detail.point_read"); read <= 0 || read > auth {
			t.Errorf("detail selection took %d us of %d us authorization", read, auth)
		}
		policy += stage("project.detail.point_read")
		accounted += stage("resource.credential_check") + stage("project.detail.access_check") + stage("project.detail.encode")
	} else {
		if counts, page := stage("project.list.issue_counts"), stage("project.list.page"); counts > page {
			t.Errorf("issue counts took %d us of a page of %d us", counts, page)
		}
		for _, name := range []string{"access", "page", "customers", "access_check", "encode"} {
			accounted += stage("project.list." + name)
		}
	}
	if policy > auth || auth-policy > 3 {
		t.Errorf("policy steps cover %d of %d us", policy, auth)
	}
	accounted += policy
	// A busy machine can pause a short request between two stages.
	if total := event["flow.duration_ms"] * 1000; total <= 0 || total-accounted > max(total/10, 10_000) || accounted > total+1000 {
		t.Errorf("the stages account for %d of %d us", accounted, total)
	}
}

// Detached server work can inherit the statement observer. Count all SQL
// on the request, including retries, even when it uses the same tables.
func projectBackgroundStatement() bool {
	var pcs [64]uintptr
	frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs[:])])
	for {
		frame, more := frames.Next()
		if strings.Contains(frame.Function, "(*serverBackground).launch.func") {
			return true
		}
		if !more {
			return false
		}
	}
}

// Keep the page full at both sizes. An edit commits while both requests
// are reading the workspace and the peer cannot install either change.
func TestProjectReadsDuringPeerEdits(t *testing.T) {
	t.Setenv("FLOW_RECORD_PEER_SYNC", "off")
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	writer := openScaleServerTestStore(t, config)
	f := resourceAccessScaleFixture(t, writer)
	ws, team := f.data.Workspace.URLKey, f.data.Teams[0].ID
	base := f.host.URL + "/api/issue-records"
	issue := authRequest[domain.Issue](t, f.admin, http.MethodPost, base, map[string]string{"teamId": team, "title": "Before"}, ws, http.StatusCreated)
	peer := projectDetailPeer(t, config, ws)
	holdRouteRefresh(t, peer, ws)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/projects", peer.listProjectRecords)
	mux.HandleFunc("GET /api/projects/{id}", peer.getProjectRecord)
	handler := peer.withColdMetadataRouteMux(mux, peer.authenticate(mux))
	var baseline [2]int64
	var origins [2]string
	var coldMisses, policyCount int64
	var policySites string
	for _, size := range []int{150, 2500} {
		title := fmt.Sprintf("Visible at %d", size)
		if err := writer.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.peer_projects", "", nil, func(data *domain.Bootstrap) error {
			for i := len(data.Projects); i < size; i++ {
				data.Projects = append(data.Projects, domain.Project{ID: fmt.Sprintf("peer-%04d", i), Name: "Peer", TeamIDs: []string{team}})
			}
			data.Projects[0].Name = "Before installation"
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		// The bulk insert needs the record reader. The short fixture rows
		// fit inline, with a maximum-key probe and 128 locators per page.
		for _, path := range []string{"fullReads", "installed"} {
			if path == "installed" {
				if err := peer.store.ReloadWorkspaceFromSQLForTesting(t.Context(), ws); err != nil {
					t.Fatal(err)
				}
			}
			log := newSlowRequestLog(t, time.Nanosecond, "/api/projects")
			r := scaleSmallReadRequest(f, "/api/projects?includeTotal=true")
			var records atomic.Int64
			ctx := store.WithSQLStatementObserver(r.Context(), func(string) {
				if calledFrom("queryRecords") {
					records.Add(1)
				}
			})
			w := httptest.NewRecorder()
			telemetryHandler(log.rec, mux, handler, false).ServeHTTP(w, r.WithContext(ctx))
			want := int64(0)
			if path == "fullReads" {
				want = 1 + int64(size/128+1)
			}
			event := mcpSlowValues(t, log)
			if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "Before installation") ||
				event["flow.stage.project.list."+path+"_count"].GetIntValue() != 1 || records.Load() != want {
				t.Fatalf("%s at %d: status %d, record statements %d want %d, log %v", path, size, w.Code, records.Load(), want, event)
			}
		}
		if err := writer.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.peer_project_edit", "peer-0000", nil, func(data *domain.Bootstrap) error {
			data.Projects[0].Name = title
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := peer.coordinator.CacheIncr(t.Context(), peer.workspaceVersionKey(ws)); err != nil {
			t.Fatal(err)
		}
		// scanCheckedResidentField fetches missing policy bodies per field
		// and revision. Either concurrent request can populate the other's
		// cache. Warm only policy and verify exactly which statements go away.
		var policy [2]requestStatementCounts
		var misses [2]atomic.Int64
		for pass := range policy {
			ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
				if calledFrom("scanCheckedResidentField") && strings.Contains(q, "THEN data ELSE NULL END") {
					misses[pass].Add(1)
					return
				}
				policy[pass].observe(q)
			})
			snapshot, err := peer.store.BeginIssueReadSnapshot(ctx, ws, &store.WriteCollections{})
			if err != nil {
				t.Fatal(err)
			}
			snapshot.Close()
		}
		cold, first := policy[0].snapshot()
		warm, second := policy[1].snapshot()
		t.Logf("%d projects: policy body reads cold=%d warm=%d", size, misses[0].Load(), misses[1].Load())
		if size == 150 {
			coldMisses, policyCount, policySites = misses[0].Load(), cold, first
		} else if misses[0].Load() != coldMisses || cold != policyCount || first != policySites {
			t.Errorf("policy SQL changed with project count: %d misses and %s, then %d and %s", coldMisses, policySites, misses[0].Load(), first)
		}
		if cold != warm || first != second || misses[0].Load() == 0 || misses[1].Load() != 0 {
			t.Fatalf("unexpected policy SQL: %s then %s", first, second)
		}
		release := make(chan struct{})
		var counts [2]requestStatementCounts
		var snapshots, records, background [2]atomic.Int64
		var logs [2]*slowRequestLog
		var responses [2]*httptest.ResponseRecorder
		ready, done := make(chan bool, 2), make(chan struct{}, 2)
		for i, route := range []string{"/api/projects", "/api/projects/{id}"} {
			logs[i] = newSlowRequestLog(t, time.Nanosecond, route)
			serve := telemetryHandler(logs[i].rec, mux, handler, false)
			r := scaleSmallReadRequest(f, strings.ReplaceAll(route, "{id}", "peer-0000"))
			w := httptest.NewRecorder()
			responses[i] = w
			go func() {
				var paused atomic.Bool
				ctx := store.WithSQLStatementObserver(r.Context(), func(q string) {
					if projectBackgroundStatement() {
						background[i].Add(1)
						return
					}
					counts[i].observe(q)
					if calledFrom("queryRecords") {
						records[i].Add(1)
					}
					if calledFrom("BeginIssueReadSnapshot") && calledFrom("readAccessStampForWrite") {
						snapshots[i].Add(1)
					}
					// The stamp SELECT must already have fixed the snapshot
					// before the issue changes a dependency of the project patch.
					if calledFrom("BeginIssueReadSnapshot") && calledFrom("readSelectedWorkspacePolicy") && paused.CompareAndSwap(false, true) {
						ready <- true
						<-release
					}
				})
				serve.ServeHTTP(w, r.WithContext(ctx))
				if !paused.Load() {
					ready <- false
				}
				done <- struct{}{}
			}()
		}
		func() {
			defer func() {
				close(release)
				<-done
				<-done
			}()
			for range 2 {
				if !<-ready {
					t.Fatal("project read ended before reaching the workspace snapshot")
				}
			}
			edit := authRequest[domain.Issue](t, f.admin, http.MethodPatch, base+"/"+issue.ID, map[string]string{"title": title}, ws, http.StatusOK)
			if edit.Title != title || edit.Version <= issue.Version {
				t.Fatal("issue edit did not advance")
			}
			issue = edit
		}()
		for i, w := range responses {
			if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), title) {
				t.Fatalf("size %d route %d: expected committed project, got %d", size, i, w.Code)
			}
			n, sites := counts[i].snapshot()
			t.Logf("size %d route %d: %d statements, %d background, %s", size, i, n, background[i].Load(), sites)
			if snapshots[i].Load() != 1 || records[i].Load() != 0 {
				t.Errorf("route %d: %d snapshots and %d record statements", i, snapshots[i].Load(), records[i].Load())
			}
			if size == 150 {
				baseline[i], origins[i] = n, sites
			} else if n != baseline[i] || sites != origins[i] {
				t.Errorf("route %d statements at 150 and 2500 projects: %d %s and %d %s", i, baseline[i], origins[i], n, sites)
			}
			event := map[string]int64{}
			for k, v := range mcpSlowValues(t, logs[i]) {
				event[k] = v.GetIntValue()
			}
			checkProjectStages(t, event, i == 1, 0)
			if i == 0 && (event["flow.stage.project.list.derived_count"] != 1 || event["flow.stage.project.list.fullReads_count"] != 0) {
				t.Errorf("expected a derived page at %d: %v", size, event)
			}
		}
		if state, err := peer.store.WorkspacePeerState(t.Context(), ws); err != nil || state.Current {
			t.Fatalf("expected pending installation, current=%t err=%v", state.Current, err)
		}
	}
}
