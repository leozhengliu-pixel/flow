package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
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
		stage := func(name string) int64 {
			t.Helper()
			elapsed, ok := event["flow.stage."+name+"_us"]
			if !ok {
				t.Errorf("the slow log has no %s", name)
			}
			return elapsed
		}
		write := stage("project.write")
		if write < w.elapsed.Microseconds() {
			t.Errorf("recorded %d us for %v of response writes", write, w.elapsed)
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
		if total := event["flow.duration_ms"] * 1000; accounted < total*9/10 || accounted > total+1000 {
			t.Errorf("the stages account for %d of %d us", accounted, total)
		}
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
