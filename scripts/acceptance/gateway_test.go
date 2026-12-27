//go:build loadtest

package main

import (
	"compress/gzip"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	logs "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	metrics "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	traces "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	common "go.opentelemetry.io/proto/otlp/common/v1"
	"google.golang.org/protobuf/proto"
)

const upstreamTimeout = 30 * time.Second

type acceptanceResponse struct {
	http.ResponseWriter
	status int
	bytes  int
	first  time.Time
}

func (w *acceptanceResponse) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *acceptanceResponse) WriteHeader(status int) {
	if status >= 200 || status == http.StatusSwitchingProtocols {
		w.status, w.first = status, time.Now()
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *acceptanceResponse) Write(data []byte) (int, error) {
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	n, err := w.ResponseWriter.Write(data)
	w.bytes += n
	return n, err
}

func TestAcceptanceGateway(t *testing.T) {
	dir := os.Getenv("ACCEPTANCE_GATEWAY_DIR")
	if dir == "" {
		t.Skip("run through scripts/acceptance/run.sh")
	}
	appendJSON := func(name string) *json.Encoder {
		t.Helper()
		file, err := os.OpenFile(filepath.Join(dir, name), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = file.Close() })
		return json.NewEncoder(file)
	}
	access := appendJSON("gateway.jsonl")
	telemetry := appendJSON("stage.jsonl")
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	collector, err := net.Listen("tcp4", os.Getenv("ACCEPTANCE_OTLP_BIND")+":0")
	if err != nil {
		listener.Close()
		t.Fatal(err)
	}
	token := os.Getenv("ACCEPTANCE_OTLP_PREFIX")
	if len(token) < 24 {
		listener.Close()
		collector.Close()
		t.Fatal("missing telemetry path prefix")
	}
	// The API port is published after the gateway chooses its public port.
	var target *url.URL
	readTarget := func() (*url.URL, error) {
		raw, err := os.ReadFile(filepath.Join(dir, "upstream"))
		if err != nil {
			return nil, err
		}
		address, err := url.Parse(strings.TrimSpace(string(raw)))
		if err != nil || address.Scheme != "http" || address.Hostname() != "127.0.0.1" {
			return nil, errors.New("gateway requires a loopback upstream")
		}
		return address, nil
	}
	journey := os.Getenv("ACCEPTANCE_JOURNEY")
	followRestarts := journey == "startup" || journey == "refresh"
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.ResponseHeaderTimeout = upstreamTimeout
	transport.MaxIdleConnsPerHost = 64
	proxy := &httputil.ReverseProxy{
		Transport: transport,
		Rewrite: func(r *httputil.ProxyRequest) {
			address := target
			if followRestarts {
				if updated, err := readTarget(); err == nil {
					address = updated
				}
			}
			r.SetURL(address)
			r.Out.Host = r.In.Host
			r.SetXForwarded()
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			var timeout net.Error
			status := http.StatusBadGateway
			if errors.Is(err, context.DeadlineExceeded) || errors.As(err, &timeout) && timeout.Timeout() {
				status = http.StatusGatewayTimeout
			}
			if r.Context().Err() != context.Canceled {
				http.Error(w, http.StatusText(status), status)
			}
		},
	}
	var accessLock = make(chan struct{}, 1)
	receiver := &http.Server{ReadHeaderTimeout: 5 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path, ok := strings.CutPrefix(r.URL.Path, "/"+token+"/v1/")
		if !ok || r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		if err := acceptOTLP(path, r, telemetry); err != nil {
			http.Error(w, "invalid telemetry batch", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/x-protobuf")
		w.WriteHeader(http.StatusOK)
	})}
	defer receiver.Close()
	go func() { _ = receiver.Serve(collector) }()
	if err := loadRigWriteJSON(filepath.Join(dir, "ports.json"), []int{listener.Addr().(*net.TCPAddr).Port, collector.Addr().(*net.TCPAddr).Port}, 0o600); err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	for target == nil {
		select {
		case <-t.Context().Done():
			return
		case <-time.After(100 * time.Millisecond):
			var err error
			target, err = readTarget()
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Fatal(err)
			}
		}
	}
	server := &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		w := &acceptanceResponse{ResponseWriter: writer}
		start := time.Now()
		stream := strings.EqualFold(request.Header.Get("Upgrade"), "websocket") || request.URL.Path == "/api/realtime/events"
		if !stream {
			ctx, cancel := context.WithTimeout(request.Context(), upstreamTimeout)
			defer cancel()
			request = request.WithContext(ctx)
		}
		defer func() {
			if !strings.HasPrefix(request.URL.Path, "/api/") {
				return
			}
			status := w.status
			if errors.Is(request.Context().Err(), context.Canceled) {
				status = 499
			}
			var firstByte any
			if !w.first.IsZero() {
				firstByte = w.first.Sub(start).Milliseconds()
			}
			accessLock <- struct{}{}
			defer func() { <-accessLock }()
			_ = access.Encode(map[string]any{"at": start.UnixMilli(), "method": request.Method, "path": request.URL.Path, "status": status,
				"stream": stream, "ms": time.Since(start).Milliseconds(), "firstByteMs": firstByte, "bytes": w.bytes,
				"hasSession": request.Header.Get("Cookie") != "" || request.Header.Get("Authorization") != "",
				"requestId":  w.Header().Get("X-Request-ID"), "timing": w.Header().Get("Server-Timing"),
				"retryAfter": w.Header().Get("Retry-After"), "client": request.Header.Get("X-Acceptance-Client")})
		}()
		proxy.ServeHTTP(w, request)
	})}
	if err := server.Serve(listener); err != nil && err != http.ErrServerClosed {
		t.Fatal(err)
	}
}

func acceptanceAttrs(values []*common.KeyValue) map[string]any {
	attrs := make(map[string]any)
	for _, value := range values {
		switch v := value.Value.Value.(type) {
		case *common.AnyValue_StringValue:
			attrs[value.Key] = v.StringValue
		case *common.AnyValue_IntValue:
			attrs[value.Key] = v.IntValue
		}
	}
	return attrs
}

func acceptOTLP(path string, r *http.Request, records *json.Encoder) error {
	var reader io.Reader = r.Body
	if r.Header.Get("Content-Encoding") == "gzip" {
		zipped, err := gzip.NewReader(reader)
		if err != nil {
			return err
		}
		defer zipped.Close()
		reader = zipped
	}
	const maxBatch = 16 << 20
	raw, err := io.ReadAll(io.LimitReader(reader, maxBatch+1))
	if err != nil || len(raw) > maxBatch {
		return errors.New("telemetry batch exceeded read budget")
	}
	switch path {
	case "traces":
		var batch traces.ExportTraceServiceRequest
		if err := proto.Unmarshal(raw, &batch); err != nil {
			return err
		}
		for _, resource := range batch.ResourceSpans {
			for _, scope := range resource.ScopeSpans {
				for _, span := range scope.Spans {
					if err := records.Encode(map[string]any{"kind": "span", "id": hex.EncodeToString(span.TraceId), "root": len(span.ParentSpanId) == 0,
						"name": span.Name, "at": span.StartTimeUnixNano / 1e6, "end": span.EndTimeUnixNano / 1e6,
						"durationMs": float64(span.EndTimeUnixNano-span.StartTimeUnixNano) / 1e6, "fields": acceptanceAttrs(span.Attributes)}); err != nil {
						return err
					}
				}
			}
		}
	case "logs":
		var batch logs.ExportLogsServiceRequest
		if err := proto.Unmarshal(raw, &batch); err != nil {
			return err
		}
		for _, resource := range batch.ResourceLogs {
			for _, scope := range resource.ScopeLogs {
				for _, entry := range scope.LogRecords {
					if err := records.Encode(map[string]any{"kind": "log", "id": hex.EncodeToString(entry.TraceId), "name": entry.EventName,
						"at": entry.TimeUnixNano / 1e6, "fields": acceptanceAttrs(entry.Attributes)}); err != nil {
						return err
					}
				}
			}
		}
	case "metrics":
		var batch metrics.ExportMetricsServiceRequest
		if err := proto.Unmarshal(raw, &batch); err != nil {
			return err
		}
		for _, resource := range batch.ResourceMetrics {
			for _, scope := range resource.ScopeMetrics {
				for _, metric := range scope.Metrics {
					if strings.HasPrefix(metric.Name, "flow.startup.") && metric.GetGauge() != nil {
						for _, point := range metric.GetGauge().DataPoints {
							if err := records.Encode(map[string]any{"kind": "startup-metric", "name": metric.Name, "at": point.TimeUnixNano / 1e6,
								"fields": acceptanceAttrs(point.Attributes), "value": point.GetAsInt()}); err != nil {
								return err
							}
						}
					}
					if metric.Name == "flow.document.collaboration.ack.duration" && metric.GetHistogram() != nil {
						for _, point := range metric.GetHistogram().DataPoints {
							if err := records.Encode(map[string]any{"kind": "document-body-ack", "at": point.TimeUnixNano / 1e6,
								"count": point.Count, "bounds": point.ExplicitBounds, "buckets": point.BucketCounts}); err != nil {
								return err
							}
						}
					}
					if metric.Name == "flow.document.point_write.fallbacks" && metric.GetSum() != nil {
						for _, point := range metric.GetSum().DataPoints {
							if err := records.Encode(map[string]any{"kind": "document-fallback", "at": point.TimeUnixNano / 1e6,
								"fields": acceptanceAttrs(point.Attributes), "count": point.GetAsInt()}); err != nil {
								return err
							}
						}
					}
					if metric.Name == "flow.document.save.workspace_lock_held" && metric.GetHistogram() != nil {
						for _, point := range metric.GetHistogram().DataPoints {
							if err := records.Encode(map[string]any{"kind": "document-lock", "at": point.TimeUnixNano / 1e6,
								"fields": acceptanceAttrs(point.Attributes), "count": point.Count, "heldMs": point.GetSum() * 1e3}); err != nil {
								return err
							}
						}
					}
					if metric.Name != "flow.process.rss_bytes" || metric.GetGauge() == nil {
						continue
					}
					for _, point := range metric.GetGauge().DataPoints {
						if err := records.Encode(map[string]any{"kind": "rss", "at": point.TimeUnixNano / 1e6, "bytes": point.GetAsInt()}); err != nil {
							return err
						}
					}
				}
			}
		}
	default:
		return errors.New("unknown telemetry signal")
	}
	return nil
}
