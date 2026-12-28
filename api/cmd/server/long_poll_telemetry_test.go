package main

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"flow/api/internal/telemetry"
)

// slowRequestLog counts the slow requests that a collector receives.
type slowRequestLog struct {
	rec   *telemetry.Recorder
	mu    sync.Mutex
	body  bytes.Buffer
	flush sync.Once
}

func newSlowRequestLog(t *testing.T, slow time.Duration, routes ...string) *slowRequestLog {
	t.Helper()
	l := &slowRequestLog{}
	collector := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		l.mu.Lock()
		defer l.mu.Unlock()
		_, _ = io.Copy(&l.body, r.Body)
	}))
	t.Cleanup(collector.Close)
	var err error
	var tools []string
	for _, tool := range flowToolContract() {
		tools = append(tools, tool.Name)
	}
	l.rec, err = telemetry.New(telemetry.Options{Enabled: true, SlowRequest: slow, Routes: routes, Tools: tools, Targets: [3]telemetry.Target{2: {URL: collector.URL + "/v1/logs"}}})
	if err != nil {
		t.Fatal(err)
	}
	// Stages are recorded only while some recorder runs. This one exports
	// nothing, so the log itself can start after the requests.
	idle, err := telemetry.New(telemetry.Options{Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	idle.Start()
	t.Cleanup(func() { idle.Close(context.Background()) })
	return l
}

func (l *slowRequestLog) request(ctx context.Context, route, method string, run func(context.Context)) {
	ctx = l.rec.BeginRequest(ctx, route, method)
	defer l.rec.EndRequest(ctx, http.StatusOK, false, 0)
	run(ctx)
}

// Start the exporter after the requests finish so Close cannot cancel
// a periodic send that has already drained the queue.
func (l *slowRequestLog) export(t *testing.T) {
	l.flush.Do(func() {
		l.rec.Start()
		l.rec.Close(t.Context())
	})
}

func (l *slowRequestLog) has(t *testing.T, route string) bool {
	t.Helper()
	l.export(t)
	l.mu.Lock()
	defer l.mu.Unlock()
	return bytes.Contains(l.body.Bytes(), []byte(route))
}

func TestLongPollsAreNotSlowRequests(t *testing.T) {
	f := newAgentAttributionFixture(t)
	f.s.agent.WorkerSecret = testWorkerSecret
	const claim, cancels, ordinary = "/internal/agent-runtime/claim", "/internal/agent-runtime/cancels", "/api/issues/{id}"
	const wait, slow = 2 * time.Second, 1500 * time.Millisecond
	log := newSlowRequestLog(t, slow, claim, cancels, ordinary)
	var polls sync.WaitGroup
	for route, body := range map[string]map[string]any{
		claim:   {"free": map[string]int{"chat": 1}, "waitMs": wait.Milliseconds()},
		cancels: {"waitMs": wait.Milliseconds()},
	} {
		polls.Go(func() {
			log.request(t.Context(), route, http.MethodPost, func(ctx context.Context) {
				handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { f.handler.ServeHTTP(w, r.WithContext(ctx)) })
				start := time.Now()
				status, raw, _ := runtimeDo(t, handler, runtimeCall{method: http.MethodPost, path: route, worker: "w1", bearer: testWorkerSecret, body: body})
				if status != http.StatusOK || time.Since(start) < wait {
					t.Errorf("%s answered %d after %s: %s", route, status, time.Since(start), raw)
				}
			})
		})
	}
	polls.Go(func() {
		log.request(t.Context(), ordinary, http.MethodGet, func(context.Context) { time.Sleep(wait) })
	})
	polls.Wait()
	if !log.has(t, ordinary) {
		t.Fatal("an ordinary slow request was not reported")
	}
	for _, route := range []string{claim, cancels} {
		if log.has(t, route) {
			t.Errorf("%s was reported as slow because it waited", route)
		}
	}
}
