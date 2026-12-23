package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"flow/api/internal/store"
	"flow/api/internal/telemetry"
	logs "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

func TestIssueBootstrapGateLeavesTimeForRead(t *testing.T) {
	for _, test := range []struct {
		name      string
		service   time.Duration
		remaining time.Duration
		wantWait  time.Duration
		wantRetry string
	}{
		{"predicted wait exceeds cap", 2750 * time.Millisecond, issueBootstrapFirstByteBudget, 0, "3"},
		{"retry interval is capped", 7 * time.Second, issueBootstrapFirstByteBudget, 0, "5"},
		{"wait capped when the slot stays full", 200 * time.Millisecond, issueBootstrapFirstByteBudget, bootstrapMaxQueueWait, "1"},
		{"read and response time reserved", 200 * time.Millisecond, time.Second, 300 * time.Millisecond, "1"},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				gate := newMetadataReadGate(1, 64, 20*time.Second, 0)
				handler := boundIssueBootstrapFirstByte(gate.wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					time.Sleep(test.service)
					w.WriteHeader(http.StatusOK)
				})))
				const path = "/api/issue-records/bootstrap"
				warmup := httptest.NewRecorder()
				handler.ServeHTTP(warmup, httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil))
				if warmup.Code != http.StatusOK || gate.serviceEstimate() != test.service {
					t.Fatalf("warmup status=%d service=%s", warmup.Code, gate.serviceEstimate())
				}
				gate.slots <- struct{}{}
				started := time.Now()
				ctx := context.WithValue(t.Context(), requestStartedKey{}, started.Add(test.remaining-issueBootstrapFirstByteBudget))
				busy := httptest.NewRecorder()
				handler.ServeHTTP(busy, httptest.NewRequestWithContext(ctx, http.MethodGet, path, nil))
				timing := strings.Join(busy.Header().Values("Server-Timing"), ",")
				if busy.Code != http.StatusServiceUnavailable || busy.Header().Get("Retry-After") != test.wantRetry ||
					!strings.HasPrefix(timing, "queue;dur=") || strings.Contains(timing, "first-byte-deadline") || time.Since(started) != test.wantWait {
					t.Fatalf("gate answered %d Retry-After=%q timing=%q after %s, want busy after %s", busy.Code, busy.Header().Get("Retry-After"), timing, time.Since(started), test.wantWait)
				}
				if gate.queued.Load() != 0 || gate.served.Load() != 1 || gate.rejected.Load() != 1 || len(gate.slots) != 1 {
					t.Fatal("refused request acquired or leaked a slot")
				}
				<-gate.slots
			})
		})
	}
}

func TestIssueBootstrapDeadlineDropsCursors(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		handler := boundIssueBootstrapFirstByte(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set(changeCursorHeader, "47")
			w.Header().Set(localStoreHeader, "journal-stamp")
			<-r.Context().Done()
			w.WriteHeader(http.StatusOK)
		}))
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/issue-records/bootstrap", nil))
		if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") != "3" ||
			w.Header().Get(changeCursorHeader) != "" || w.Header().Get(localStoreHeader) != "" {
			t.Fatalf("deadline must return a retryable refusal without either cursor, status=%d", w.Code)
		}
	})
}

func TestIssueBootstrapReadDeadlineIncludesPreviousQueue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := newMetadataReadGate(1, 64, 20*time.Second, 0)
		gate.slots <- struct{}{}
		go func() {
			time.Sleep(250 * time.Millisecond)
			<-gate.slots
		}()
		handler := boundIssueBootstrapFirstByte(gate.wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			enterIssueBootstrapStage(r.Context(), telemetry.BootstrapRead)
			<-r.Context().Done()
			w.WriteHeader(http.StatusOK)
		})))
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/issue-records/bootstrap", nil))
		timing := strings.Join(w.Header().Values("Server-Timing"), ",")
		if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") != "3" ||
			!strings.Contains(timing, `first-byte-deadline;desc="bootstrap.read"`) || !strings.Contains(timing, "first-byte-queue;dur=250.00") {
			t.Fatalf("deadline answered %d Retry-After=%q timing=%q", w.Code, w.Header().Get("Retry-After"), timing)
		}
	})
}

func TestIssueBootstrapGateSharesDeadlineWithProjectionBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := newMetadataReadGate(1, 64, 20*time.Second, 0)
		budget := newLegacyProjectionBudget(func(*http.Request) int64 { return 1 }, 1)
		gate.projectionBudget = budget
		if !budget.used.TryAcquire(1) {
			t.Fatal("could not occupy the projection budget")
		}
		defer budget.used.Release(1)
		gate.slots <- struct{}{}
		go func() {
			time.Sleep(time.Second)
			<-gate.slots
		}()
		handler := boundIssueBootstrapFirstByte(gate.wrap(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			t.Error("bootstrap reached the handler with no projection budget")
		})))
		started := time.Now()
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/issue-records/bootstrap", nil))
		if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") != "1" || time.Since(started) != bootstrapMaxQueueWait {
			t.Errorf("budget wait answered %d Retry-After=%q after %s, want gate refusal after %s", w.Code, w.Header().Get("Retry-After"), time.Since(started), bootstrapMaxQueueWait)
		}
		if len(gate.slots) != 0 || gate.queued.Load() != 0 || gate.served.Load() != 0 {
			t.Fatal("the refused request acquired or leaked a slot")
		}
	})
}

// The bounded issue bootstrap answers within its first-byte bound: a held
// metadata read gate or a slow metadata source ends in a retryable 503 well
// inside the browser's 30 s deadline, and the stage that delayed the first
// byte reaches the slow-request telemetry.
func TestIssueBootstrapFirstByteBound(t *testing.T) {
	t.Setenv("FLOW_METADATA_WORK_BYTES", strconv.FormatInt(256<<20, 10))
	t.Setenv("FLOW_DEV_AUTH_TOKENS", "true")
	const budget = 1500 * time.Millisecond
	previous := issueBootstrapFirstByteBudget
	issueBootstrapFirstByteBudget = budget
	t.Cleanup(func() { issueBootstrapFirstByteBudget = previous })

	events := make(chan string, 64)
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		request := &logs.ExportLogsServiceRequest{}
		if proto.Unmarshal(raw, request) == nil {
			text, _ := protojson.Marshal(request)
			select {
			case events <- string(text):
			default:
			}
		}
	}))
	t.Cleanup(collector.Close)
	recorder, err := telemetry.New(telemetry.Options{
		Enabled: true, Interval: 20 * time.Millisecond, SlowRequest: time.Millisecond,
		Targets: [3]telemetry.Target{{}, {}, {URL: collector.URL + "/v1/logs"}},
		Routes:  []string{"/api/issue-records/bootstrap"}, DatabaseDriver: "sqlite",
	})
	if err != nil {
		t.Fatal(err)
	}
	recorder.Start()
	t.Cleanup(func() { recorder.Close(context.Background()) })

	for _, repository := range scaleServerTestStores(t) {
		legacyService := &server{store: repository, uploadPath: t.TempDir()}
		legacyServer := httptest.NewServer(newTestHandler(t, legacyService))
		t.Cleanup(legacyServer.Close)
		fixture := scaleCreateFixture(t, repository, legacyService, legacyServer)
		admin, workspace := fixture.admin, fixture.data.Workspace.URLKey
		view, err := repository.BoundedMetadataViewForWorkspacesForTesting(t.Context(), workspace)
		if err != nil {
			t.Fatal(err)
		}
		service := &server{store: view, uploadPath: t.TempDir(), telemetry: recorder}
		boundedServer := httptest.NewServer(newTestHandler(t, service))
		t.Cleanup(boundedServer.Close)
		sourceURL, _ := url.Parse(legacyServer.URL)
		boundedURL, _ := url.Parse(boundedServer.URL)
		admin.Jar.SetCookies(boundedURL, admin.Jar.Cookies(sourceURL))

		type answer struct {
			status           int
			retryAfter, body string
			timing           string
			elapsed          time.Duration
		}
		bootstrap := func() answer {
			t.Helper()
			began := time.Now()
			request, _ := http.NewRequest(http.MethodGet, boundedServer.URL+"/api/issue-records/bootstrap", nil)
			request.Header.Set("X-Workspace-Key", workspace)
			response, err := admin.Do(request)
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			// The status line is the first byte; measure it before the body.
			elapsed := time.Since(began)
			body, _ := io.ReadAll(response.Body)
			return answer{response.StatusCode, response.Header.Get("Retry-After"), string(body), strings.Join(response.Header.Values("Server-Timing"), ","), elapsed}
		}
		if got := bootstrap(); got.status != http.StatusOK {
			t.Fatalf("unloaded bootstrap = %d %s", got.status, got.body)
		}

		t.Run("held read gate", func(t *testing.T) {
			// Every slot is taken. The gate answers before the bound with its own 503.
			gate := service.metadataGate
			if gate.wait < 10*time.Second {
				t.Fatalf("gate wait %s, want the production default", gate.wait)
			}
			for range cap(gate.slots) {
				gate.slots <- struct{}{}
			}
			rejected := gate.rejected.Load()
			got := bootstrap()
			for range cap(gate.slots) {
				<-gate.slots
			}
			if got.status != http.StatusServiceUnavailable || got.retryAfter == "" || got.elapsed >= budget {
				t.Fatalf("held gate answered %d Retry-After=%q after %s, want 503 + Retry-After within %s", got.status, got.retryAfter, got.elapsed, budget)
			}
			if gate.rejected.Load() != rejected+1 {
				t.Fatal("the gate did not answer its own busy refusal")
			}
		})

		t.Run("slow metadata source", func(t *testing.T) {
			// The store waits for room in the work budget far longer than the
			// bound. The first wait is the workspace authorization before the
			// route (its authentication policy admits metadata work): the
			// request is cancelled and answered at the bound, naming it.
			t.Cleanup(store.SetMetadataWorkRetryWaitForTesting(time.Minute))
			release := holdBudget(t, view)
			got := bootstrap()
			release()
			if got.status != http.StatusServiceUnavailable || got.retryAfter != "3" {
				t.Fatalf("slow source answered %d Retry-After=%q: %s", got.status, got.retryAfter, got.body)
			}
			if got.elapsed < budget || got.elapsed > budget+3*time.Second {
				t.Fatalf("slow source answered after %s, want the %s bound", got.elapsed, budget)
			}
			if !strings.Contains(got.timing, `first-byte-deadline;desc="authorization"`) {
				t.Fatalf("deadline answer does not name its stage: %q", got.timing)
			}
			if !strings.Contains(got.body, "error") {
				t.Fatalf("deadline answer has no error body: %s", got.body)
			}
			if used := view.MetadataWorkUsedForTesting(); used != 0 {
				t.Fatalf("cancelled bootstrap retained %d bytes of work", used)
			}
			deadline := time.After(5 * time.Second)
			for {
				select {
				case event := <-events:
					if strings.Contains(event, "flow.request.slow") && strings.Contains(event, "flow.stage.response.first_byte_deadline_us") &&
						strings.Contains(event, "flow.first_byte.pending_stage") && strings.Contains(event, `"authorization"`) &&
						strings.Contains(event, "flow.stage.authorization_us") {
						return
					}
				case <-deadline:
					t.Fatal("slow-request telemetry did not name the stage that reached the bound")
				}
			}
		})

		// Released, the same request is served again.
		if got := bootstrap(); got.status != http.StatusOK {
			t.Fatalf("bootstrap was not served after the source was released: %d %s", got.status, got.body)
		}
	}
}

// A detached bootstrap sends its status as soon as the producer writes it,
// while the body is still being spooled: the client does not wait for the
// whole body to be encoded before it sees a header.
func TestDetachedBootstrapSendsStatusBeforeBody(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	header := make(chan int, 1)
	writer := &statusProbeWriter{header: make(http.Header), status: header}
	proceed := make(chan struct{})
	finished := make(chan struct{})
	ctx := context.WithValue(t.Context(), legacyTransportBudgetKey{}, &realtimeBudget{limit: 2 << 20})
	request := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/issue-records/bootstrap", nil)
	go func() {
		defer close(finished)
		serveDetachedLegacyJSON(writer, request, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"teams":[`)
			<-proceed
			_, _ = io.WriteString(w, `]}`)
		}))
	}()
	select {
	case status := <-header:
		if status != http.StatusOK {
			t.Fatalf("status %d", status)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the status waited for the producer to finish")
	}
	if writer.body.Len() != 0 {
		t.Fatal("the body was sent before the producer finished")
	}
	close(proceed)
	<-finished
	if writer.body.String() != `{"teams":[]}` || writer.headers != 1 {
		t.Fatalf("body %q after %d headers", writer.body.String(), writer.headers)
	}
}

type statusProbeWriter struct {
	header  http.Header
	status  chan int
	headers int
	body    strings.Builder
}

func (w *statusProbeWriter) Header() http.Header { return w.header }
func (w *statusProbeWriter) WriteHeader(status int) {
	w.headers++
	w.status <- status
}
func (w *statusProbeWriter) Write(p []byte) (int, error) { return w.body.Write(p) }
