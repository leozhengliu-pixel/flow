package telemetry

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	logservice "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	logsv1 "go.opentelemetry.io/proto/otlp/logs/v1"
	"google.golang.org/protobuf/proto"
)

func recordSlowRequests(t *testing.T, r *Recorder, n int) {
	t.Helper()
	for range n {
		ctx := r.BeginRequest(t.Context(), "/api/issue-labels", "GET")
		ctx.Value(requestKey{}).(*request).start = time.Now().Add(-2 * time.Second)
		r.EndRequest(ctx, http.StatusOK, false, 0)
	}
}

func readSlowLogs(t *testing.T, req *http.Request) []*logsv1.LogRecord {
	t.Helper()
	body, err := io.ReadAll(req.Body)
	if err != nil {
		t.Error(err)
		return nil
	}
	var batch logservice.ExportLogsServiceRequest
	if err := proto.Unmarshal(body, &batch); err != nil {
		t.Error(err)
		return nil
	}
	return batch.ResourceLogs[0].ScopeLogs[0].LogRecords
}

func TestSlowLogAuthorizationRows(t *testing.T) {
	const route = "/api/projects"
	received := make(chan []*logsv1.LogRecord, 1)
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		received <- readSlowLogs(t, req)
	}))
	defer collector.Close()
	r, err := New(Options{Enabled: true, SlowRequest: time.Second, Routes: []string{route},
		Targets: [3]Target{logs: {URL: collector.URL}}})
	if err != nil {
		t.Fatal(err)
	}
	r.Start()
	defer r.Close(t.Context())
	ctx := r.BeginRequest(t.Context(), route, http.MethodGet)
	ctx.Value(requestKey{}).(*request).start = time.Now().Add(-2 * time.Second)
	Begin(ctx, AuthorizationPrincipal).EndAuthorizationRows(1, 150*time.Millisecond, func() (int64, bool) { return 3, true })
	Begin(ctx, AuthorizationPrincipal).EndAuthorizationRows(1, time.Millisecond, func() (int64, bool) {
		t.Error("probed an ordinary statement")
		return 0, false
	})
	r.EndRequest(ctx, http.StatusOK, false, 0)
	select {
	case batch := <-received:
		if len(batch) != 1 || batch[0].EventName != "flow.request.slow" {
			t.Fatalf("expected one slow request, got %v", batch)
		}
		const prefix = "flow.stage.authorization.sql.principal"
		want := map[string]int64{prefix + "_us": 151000, prefix + ".rows_scanned": 2, prefix + ".rows_examined": 3, prefix + ".rows_examined_samples": 1}
		var table string
		for _, attr := range batch[0].Attributes {
			if attr.Key == prefix+".table" {
				table = attr.Value.GetStringValue()
			}
			if expected, ok := want[attr.Key]; ok {
				if got := attr.Value.GetIntValue(); got != expected {
					t.Errorf("%s = %d, want %d", attr.Key, got, expected)
				}
				delete(want, attr.Key)
			}
		}
		if table != "workspace_memberships" || len(want) > 0 {
			t.Fatalf("table = %q, missing stage attributes %v", table, want)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("slow request was not exported")
	}
}

func TestSlowLogBurstFlushesAndAccountsForEveryRequest(t *testing.T) {
	received := make(chan []*logsv1.LogRecord, 2)
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		received <- readSlowLogs(t, req)
	}))
	defer collector.Close()
	r, err := New(Options{Enabled: true, SampleRate: 0, SlowRequest: time.Second, Routes: []string{"/api/issue-labels"},
		Targets: [3]Target{logs: {URL: collector.URL, Interval: time.Minute}}})
	if err != nil {
		t.Fatal(err)
	}
	const burst = 159
	recordSlowRequests(t, r, burst)
	r.Start()
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		r.Close(ctx)
	}()
	wantLoss := int64(burst - cap(r.eventQueue))
	select {
	case batch := <-received:
		var warnings, summarized int64
		for _, event := range batch {
			switch event.EventName {
			case "flow.request.slow":
				if event.SeverityNumber != logsv1.SeverityNumber_SEVERITY_NUMBER_WARN || event.Attributes[0].Value.GetStringValue() != "/api/issue-labels" {
					t.Fatalf("slow event lost its warning level or route: %v", event)
				}
				warnings++
			case "flow.request.slow_summary":
				for _, field := range event.Attributes {
					if field.Key == "flow.slow_request.queue_full" {
						summarized += field.Value.GetIntValue()
					}
				}
			}
		}
		if warnings+summarized != burst || summarized != wantLoss {
			t.Fatalf("got %d individual warnings and %d summarized for %d requests", warnings, summarized, burst)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("slow logs waited for the one-minute export interval")
	}
	metric := r.metricsBatch(time.Now(), extrema{}).byName["flow.telemetry.slow_request.dropped"]
	var overflow int64
	for _, point := range metric.GetSum().GetDataPoints() {
		if point.Attributes[0].Value.GetStringValue() == "queue_full" {
			overflow = point.GetAsInt()
		}
	}
	if overflow != wantLoss {
		t.Fatalf("queue_full counter = %d, want %d", overflow, wantLoss)
	}
	// An ordinary slow event below queue high water also gets an early flush.
	recordSlowRequests(t, r, 1)
	select {
	case batch := <-received:
		if len(batch) != 1 || batch[0].EventName != "flow.request.slow" {
			t.Fatalf("repeated summary or missing slow event: %v", batch)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("ordinary slow event did not flush early")
	}
}

func TestSlowLogLossReasonsSurviveBackoff(t *testing.T) {
	var status atomic.Int32
	status.Store(http.StatusTooManyRequests)
	received := make(chan []*logsv1.LogRecord, 1)
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch code := int(status.Load()); code {
		case -1:
			body, _ := proto.Marshal(&logservice.ExportLogsServiceResponse{PartialSuccess: &logservice.ExportLogsPartialSuccess{RejectedLogRecords: 1}})
			_, _ = w.Write(body)
		case http.StatusOK:
			received <- readSlowLogs(t, req)
		default:
			w.WriteHeader(code)
		}
	}))
	defer collector.Close()
	r, err := New(Options{Enabled: true, Targets: [3]Target{logs: {URL: collector.URL}}})
	if err != nil {
		t.Fatal(err)
	}
	recordSlowRequests(t, r, 3)
	r.flushSignal(t.Context(), logs, time.Now())
	recordSlowRequests(t, r, 2)
	r.flushSignal(t.Context(), logs, r.targets[logs].retryAt.Add(-time.Second))
	status.Store(http.StatusBadRequest)
	recordSlowRequests(t, r, 1)
	r.flushSignal(t.Context(), logs, r.targets[logs].retryAt)
	status.Store(-1)
	recordSlowRequests(t, r, 4)
	r.flushSignal(t.Context(), logs, r.targets[logs].retryAt)
	status.Store(http.StatusOK)
	r.flushSignal(t.Context(), logs, r.targets[logs].retryAt)
	want := slowLogCounts{slowExportFailed: 3, slowBackoff: 2, slowExportRejected: 1, slowExportPartial: 4}
	if got := r.slowLogs.counts(); got != want || r.slowLogs.summarized != want {
		t.Fatalf("loss = %v, summarized = %v, want %v", got, r.slowLogs.summarized, want)
	}
	select {
	case delivered := <-received:
		if len(delivered) != 1 || delivered[0].EventName != "flow.request.slow_summary" || len(delivered[0].Attributes) != 4 {
			t.Fatalf("expected the receiver to get a summary covering all loss reasons: %v", delivered)
		}
	default:
		t.Fatal("the receiver did not get the summary")
	}
}
