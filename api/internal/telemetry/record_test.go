package telemetry

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	logsservice "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	traceservice "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	common "go.opentelemetry.io/proto/otlp/common/v1"
)

func TestDownloadStageTelemetry(t *testing.T) {
	const route = "/api/bootstrap"
	rec, err := New(Options{Enabled: true, SlowRequest: time.Hour, Routes: []string{route},
		Targets: [3]Target{traces: {URL: "http://127.0.0.1"}}})
	if err != nil {
		t.Fatal(err)
	}
	startedRecorders.Add(1)
	t.Cleanup(func() { startedRecorders.Add(-1) })
	for _, status := range []int{200, 503} {
		ctx := rec.BeginRequest(t.Context(), route, "GET")
		start := time.Now().Add(-5 * time.Millisecond)
		Record(ctx, DownloadAdmission, start, time.Millisecond)
		Record(ctx, FirstByte, start, 2*time.Millisecond)
		Record(ctx, ResponseBody, start.Add(2*time.Millisecond), 3*time.Millisecond)
		rec.EndRequest(ctx, status, status == 503, 32)
		for stage, want := range map[Stage]time.Duration{DownloadAdmission: time.Millisecond, FirstByte: 2 * time.Millisecond, ResponseBody: 3 * time.Millisecond} {
			key := seriesKey{downloadStageDuration, labels{route: route, method: "GET", status: statusClass(status), kind: stage.String()}}
			if got := rec.instruments.hist[key]; got == nil || got.count != 1 || got.sum != want.Seconds() {
				t.Fatalf("missing or incorrect histogram for status %d and stage %s", status, stage)
			}
		}
	}
	if len(rec.traceQueue) != 1 {
		t.Fatal("expected only the 503 to produce a trace at zero head sampling")
	}
	trace := <-rec.traceQueue
	for _, stage := range []Stage{DownloadAdmission, FirstByte, ResponseBody} {
		if trace.stages[stage].count != 1 {
			t.Fatalf("missing %s from the refusal trace", stage)
		}
	}
}

func TestTelemetryStreamsAreExcludedFromSlowEventsAndDashboard(t *testing.T) {
	streams := []string{"/api/events", "/api/realtime/events", "/api/realtime/socket",
		"/api/agent/sessions/stream", "/api/agent/sessions/{id}/messages/stream",
		"/api/agent/sessions/{id}/messages/{messageId}/stream", "/api/coding/environments/{id}/terminal"}
	ordinary := "/api/issues/{id}"
	r, err := New(Options{Enabled: true, SlowRequest: time.Millisecond, Routes: append(streams, ordinary),
		Targets: [3]Target{logs: {URL: "http://127.0.0.1"}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, route := range append(streams, ordinary) {
		ctx := r.BeginRequest(t.Context(), route, "GET")
		request := ctx.Value(requestKey{}).(*request)
		request.start = time.Now().Add(-time.Second)
		r.EndRequest(ctx, 200, false, 0)
		l := labels{route: route, method: "GET", status: "2xx"}
		if r.instruments.hist[seriesKey{httpDuration, l}].count != 1 {
			t.Fatalf("missing HTTP duration for %s", route)
		}
		if hasInteractive := r.instruments.hist[seriesKey{interactiveDuration, l}] != nil; hasInteractive != (route == ordinary) {
			t.Fatalf("unexpected interactive histogram membership for %s: %v", route, hasInteractive)
		}
	}
	if len(r.eventQueue) != 1 || (<-r.eventQueue).trace.route != ordinary {
		t.Fatal("healthy streams produced a slow event or an ordinary slow request was missed")
	}

	raw, err := os.ReadFile("../../../deploy/observability/grafana/dashboards/flow-performance.json")
	if err != nil {
		t.Fatal(err)
	}
	var dashboard struct {
		Panels []struct {
			ID      int
			Targets []struct{ Expr string }
		}
	}
	if err := json.Unmarshal(raw, &dashboard); err != nil {
		t.Fatal(err)
	}
	checked := 0
	for _, panel := range dashboard.Panels {
		if panel.ID != 1 && panel.ID != 2 {
			continue
		}
		if !strings.Contains(panel.Targets[0].Expr, "rate(flow_http_server_interactive_duration_seconds_bucket[5m])") {
			t.Fatalf("panel %d is missing the rolling interactive histogram", panel.ID)
		}
		checked++
	}
	if checked != 2 {
		t.Fatal("expected both p95 panels")
	}
}

func TestIdleTimeOfALongPollIsNotSlow(t *testing.T) {
	const route = "/internal/agent-runtime/claim"
	startedRecorders.Add(1)
	t.Cleanup(func() { startedRecorders.Add(-1) })
	for _, test := range []struct {
		name string
		work time.Duration
		slow int
	}{{"only waited", 0, 0}, {"worked for long as well", 2 * time.Second, 1}} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r, err := New(Options{Enabled: true, SlowRequest: time.Second, Routes: []string{route},
					Targets: [3]Target{traces: {URL: "http://127.0.0.1"}, logs: {URL: "http://127.0.0.1"}}})
				if err != nil {
					t.Fatal(err)
				}
				ctx := r.BeginRequest(t.Context(), route, "POST")
				for range 2 {
					resume := Idle(ctx)
					time.Sleep(10 * time.Second)
					resume()
				}
				time.Sleep(test.work)
				r.EndRequest(ctx, 200, false, 0)
				if len(r.eventQueue) != test.slow || len(r.traceQueue) != test.slow {
					t.Fatalf("%d slow events and %d traces, want %d", len(r.eventQueue), len(r.traceQueue), test.slow)
				}
				l := labels{route: route, method: "POST", status: "2xx"}
				if total, active := r.instruments.hist[seriesKey{httpDuration, l}].sum, r.instruments.hist[seriesKey{interactiveDuration, l}].sum; total != (20*time.Second+test.work).Seconds() || active != test.work.Seconds() {
					t.Fatalf("recorded %gs in total and %gs of work", total, active)
				}
			})
		})
	}
	Idle(t.Context())()
}

func TestBootstrapReadTelemetrySeparatesQueueAndService(t *testing.T) {
	const route = "/api/issue-records/bootstrap"
	r, err := New(Options{Enabled: true, SlowRequest: time.Millisecond, Routes: []string{route},
		Targets: [3]Target{traces: {URL: "http://127.0.0.1"}, logs: {URL: "http://127.0.0.1"}}})
	if err != nil {
		t.Fatal(err)
	}
	startedRecorders.Add(1)
	t.Cleanup(func() { startedRecorders.Add(-1) })
	ctx := r.BeginRequest(t.Context(), route, "GET")
	start := time.Now().Add(-3 * time.Second)
	ctx.Value(requestKey{}).(*request).start = start
	queue, read := 500*time.Millisecond, 2*time.Second
	Record(ctx, MetadataReadQueue, start, queue)
	Record(ctx, BootstrapRead, start.Add(queue), read)
	RecordDeadline(ctx, start, queue+read, BootstrapRead, queue)
	Record(ctx, MetadataReadService, start.Add(queue), read)
	r.EndRequest(ctx, 503, true, 0)

	trace := <-r.traceQueue
	spans := r.traceData([]traceRecord{trace}).(*traceservice.ExportTraceServiceRequest).ResourceSpans[0].ScopeSpans[0].Spans
	for stage, elapsed := range map[Stage]time.Duration{MetadataReadQueue: queue, BootstrapRead: read, MetadataReadService: read} {
		key := seriesKey{metadataReadDuration, labels{route: route, method: "GET", kind: stage.String()}}
		if h := r.instruments.hist[key]; h == nil || h.count != 1 || h.sum != elapsed.Seconds() {
			t.Errorf("%s histogram did not record %s", stage, elapsed)
		}
		var spanDuration time.Duration
		for _, span := range spans {
			if span.Name == stage.String() {
				spanDuration = time.Duration(span.EndTimeUnixNano - span.StartTimeUnixNano)
			}
		}
		if spanDuration != elapsed {
			t.Errorf("%s span duration = %s, want %s", stage, spanDuration, elapsed)
		}
	}
	checkDeadline := func(location string, attrs []*common.KeyValue) {
		t.Helper()
		var stage string
		var micros int64
		for _, attr := range attrs {
			switch attr.Key {
			case "flow.first_byte.pending_stage":
				stage = attr.Value.GetStringValue()
			case "flow.first_byte.queue_us":
				micros = attr.Value.GetIntValue()
			}
		}
		if stage != BootstrapRead.String() || micros != queue.Microseconds() {
			t.Errorf("%s deadline stage=%q queue_us=%d", location, stage, micros)
		}
	}
	checkDeadline("root", spans[0].Attributes)
	for _, span := range spans {
		if span.Name == FirstByteDeadline.String() {
			checkDeadline("deadline", span.Attributes)
		}
	}
	log := r.logData([]event{<-r.eventQueue}).(*logsservice.ExportLogsServiceRequest).ResourceLogs[0].ScopeLogs[0].LogRecords[0]
	checkDeadline("slow event", log.Attributes)
}

func TestDirectoryTelemetrySeparatesWaitAndRows(t *testing.T) {
	const route = "/api/users"
	r, err := New(Options{Enabled: true, SampleRate: 1, Routes: []string{route},
		Targets: [3]Target{traces: {URL: "http://127.0.0.1"}}})
	if err != nil {
		t.Fatal(err)
	}
	startedRecorders.Add(1)
	t.Cleanup(func() { startedRecorders.Add(-1) })
	ctx := r.BeginRequest(t.Context(), route, "GET")
	start := time.Now().Add(-time.Second)
	Record(ctx, DirectoryConnection, start, 3*time.Millisecond)
	Record(ctx, DirectoryTransaction, start, 5*time.Millisecond)
	Record(ctx, DirectoryProjection, start, 8*time.Millisecond)
	Begin(ctx, DirectoryRows).EndDirectoryRows(26)
	Begin(ctx, DirectoryRows).EndDirectoryRows(25)
	r.EndRequest(ctx, 200, false, 0)

	if len(r.traceQueue) != 1 {
		t.Fatal("expected one sampled directory trace")
	}
	trace := <-r.traceQueue
	spans := r.traceData([]traceRecord{trace}).(*traceservice.ExportTraceServiceRequest).ResourceSpans[0].ScopeSpans[0].Spans
	want := map[string]int64{
		DirectoryConnection.String(): 3000, DirectoryTransaction.String(): 5000, DirectoryProjection.String(): 8000,
	}
	var rows, passes int64
	for _, span := range spans {
		if elapsed, ok := want[span.Name]; ok {
			if got := int64(span.EndTimeUnixNano-span.StartTimeUnixNano) / int64(time.Microsecond); got != elapsed {
				t.Errorf("%s = %d us, want %d us", span.Name, got, elapsed)
			}
			delete(want, span.Name)
		}
		if span.Name == DirectoryRows.String() {
			for _, attr := range span.Attributes {
				switch attr.Key {
				case "flow.directory.rows_examined":
					rows = attr.Value.GetIntValue()
				case "flow.stage.count":
					passes = attr.Value.GetIntValue()
				}
			}
		}
	}
	if len(want) != 0 || rows != 51 || passes != 2 {
		t.Fatalf("missing stages=%v, rows=%d, passes=%d", want, rows, passes)
	}
}

func TestMCPSlowRequestAttributes(t *testing.T) {
	r, err := New(Options{Enabled: true, SlowRequest: time.Millisecond, Routes: []string{"/mcp"}, Tools: []string{"list_issues"},
		Targets: [3]Target{traces: {URL: "http://127.0.0.1"}, logs: {URL: "http://127.0.0.1"}}})
	if err != nil {
		t.Fatal(err)
	}
	startedRecorders.Add(1)
	t.Cleanup(func() { startedRecorders.Add(-1) })
	for _, tc := range []struct{ name, category, wantName, wantCategory string }{
		{"list_issues", "deadline", "list_issues", "deadline"},
		{"list_issues", "timeout", "list_issues", "timeout"},
		{"private_name", "private_error", "other", "other"},
	} {
		ctx := r.BeginRequest(t.Context(), "/mcp", "POST")
		req := fromContext(ctx)
		req.start = time.Now().Add(-time.Second)
		req.addStage(MCP, req.start, 200*time.Millisecond, tc.name, tc.category)
		req.addStage(MCP, req.start.Add(200*time.Millisecond), time.Millisecond, "list_issues", "none")
		r.EndRequest(ctx, 200, false, 0)
		log := r.logData([]event{<-r.eventQueue}).(*logsservice.ExportLogsServiceRequest).ResourceLogs[0].ScopeLogs[0].LogRecords[0]
		spans := r.traceData([]traceRecord{<-r.traceQueue}).(*traceservice.ExportTraceServiceRequest).ResourceSpans[0].ScopeSpans[0].Spans
		if len(spans) != 2 || spans[1].Name != "mcp.tool" {
			t.Fatal("expected a request span and one tool span")
		}
		for where, attrs := range map[string][]*common.KeyValue{"event": log.Attributes, "root": spans[0].Attributes, "tool": spans[1].Attributes} {
			values := map[string]*common.AnyValue{}
			for _, a := range attrs {
				if strings.Contains(a.Value.GetStringValue(), "private_") || values[a.Key] != nil {
					t.Fatalf("%s has an unsafe value or duplicate key for %s", where, a.Key)
				}
				values[a.Key] = a.Value
			}
			if values["flow.kind"].GetStringValue() != tc.wantName || values["flow.mcp.error"].GetStringValue() != tc.wantCategory ||
				values["flow.mcp.calls"].GetIntValue() != 2 {
				t.Errorf("%s lost the longest call or total count: %v", where, values)
			}
			if where == "event" && values["flow.stage.mcp.tool_us"].GetIntValue() != 201000 {
				t.Error("missing total tool duration")
			}
		}
	}
}

func TestMCPSlowRequestBeforeDispatch(t *testing.T) {
	r, err := New(Options{Enabled: true, SlowRequest: time.Millisecond, Routes: []string{"/mcp"},
		Targets: [3]Target{logs: {URL: "http://127.0.0.1"}}})
	if err != nil {
		t.Fatal(err)
	}
	startedRecorders.Add(1)
	t.Cleanup(func() { startedRecorders.Add(-1) })
	ctx := r.BeginRequest(t.Context(), "/mcp", "POST")
	fromContext(ctx).start = time.Now().Add(-time.Second)
	r.EndRequest(ctx, 429, false, 0)
	log := r.logData([]event{<-r.eventQueue}).(*logsservice.ExportLogsServiceRequest).ResourceLogs[0].ScopeLogs[0].LogRecords[0]
	values := map[string]*common.AnyValue{}
	for _, a := range log.Attributes {
		values[a.Key] = a.Value
	}
	if values["flow.kind"].GetStringValue() != "other" || values["flow.mcp.error"].GetStringValue() != "busy" ||
		values["flow.mcp.calls"] == nil || values["flow.mcp.calls"].GetIntValue() != 0 {
		t.Fatal("expected an admission refusal without a tool call")
	}
	ctx = r.BeginRequest(t.Context(), "/mcp", "POST")
	BeginOperation(ctx, MCP, "private_name").EndMCP("private_error")
	r.EndRequest(ctx, 200, false, 0)
	key := seriesKey{mcpDuration, labels{route: "/mcp", kind: "other"}}
	if h := r.instruments.hist[key]; h == nil || h.count != 1 {
		t.Fatal("expected one call outside the tool inventory")
	}
	for k := range r.instruments.hist {
		if k.measure == mcpDuration && k != key {
			t.Fatal("unexpected MCP metric labels")
		}
	}
}

func TestListReadSignalCounter(t *testing.T) {
	rec := &Recorder{instruments: newInstruments(1)}
	rec.RecordListReadSignal()
	rec.RecordListReadSignal()
	for key, count := range rec.instruments.count {
		if spec := measurements[key.measure]; spec.name == "flow.api.list_read.signals" && spec.form == counter && count == 2 && key.labels == (labels{}) {
			return
		}
	}
	t.Fatalf("unexpected counter %v", rec.instruments.count)
}
