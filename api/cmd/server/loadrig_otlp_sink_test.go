//go:build loadtest

package main

import (
	"bufio"
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"sync"
	"testing"

	logservice "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	common "go.opentelemetry.io/proto/otlp/common/v1"
	"google.golang.org/protobuf/proto"
)

// TestLoadRigOTLPSink receives a replica's OTLP export on
// FLOW_LOADRIG_OTLP_ADDR and appends each log record (slow request events
// with their stage timings) to FLOW_LOADRIG_OTLP_OUT as one JSON object per
// line. Metrics and traces are accepted and dropped. Point a replica at it
// with FLOW_TELEMETRY_ENABLED=true OTEL_EXPORTER_OTLP_ENDPOINT=http://<addr>.
func TestLoadRigOTLPSink(t *testing.T) {
	addr, out := os.Getenv("FLOW_LOADRIG_OTLP_ADDR"), os.Getenv("FLOW_LOADRIG_OTLP_OUT")
	if addr == "" || out == "" {
		t.Skip("set FLOW_LOADRIG_OTLP_ADDR and FLOW_LOADRIG_OTLP_OUT")
	}
	file, err := os.OpenFile(out, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	writer := bufio.NewWriter(file)
	var mu sync.Mutex
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/logs", func(w http.ResponseWriter, r *http.Request) {
		var body io.Reader = io.LimitReader(r.Body, 64<<20)
		if r.Header.Get("Content-Encoding") == "gzip" {
			reader, err := gzip.NewReader(body)
			if err != nil {
				http.Error(w, "gzip", http.StatusBadRequest)
				return
			}
			body = reader
		}
		raw, err := io.ReadAll(body)
		var request logservice.ExportLogsServiceRequest
		if err != nil || proto.Unmarshal(raw, &request) != nil {
			http.Error(w, "decode", http.StatusBadRequest)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		for _, resource := range request.ResourceLogs {
			for _, scope := range resource.ScopeLogs {
				for _, record := range scope.LogRecords {
					line := map[string]any{"event": record.EventName, "time": record.TimeUnixNano}
					for _, attr := range record.Attributes {
						if _, integer := attr.Value.GetValue().(*common.AnyValue_IntValue); integer {
							line[attr.Key] = attr.Value.GetIntValue()
						} else {
							line[attr.Key] = attr.Value.GetStringValue()
						}
					}
					if raw, err := json.Marshal(line); err == nil {
						writer.Write(append(raw, '\n'))
					}
				}
			}
		}
		writer.Flush()
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusOK)
	})
	if err := http.ListenAndServe(addr, mux); err != nil {
		t.Fatal(err)
	}
}
