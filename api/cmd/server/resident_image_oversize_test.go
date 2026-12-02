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
	"time"

	"flow/api/internal/store"
	"flow/api/internal/telemetry"
	logs "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

// A workspace whose decoded image exceeds the cache budget (issue #283) is
// served by the bounded projection on every bootstrap: the image is built at
// most once, later bootstraps skip it, a stalled build ends the wait well
// before the first-byte bound, and the slow-request telemetry names the
// cache outcome, the build role, the refusal and the path that served.
func TestIssueBootstrapOversizeResidentImage(t *testing.T) {
	t.Setenv("FLOW_BOUNDED_METADATA", "off")
	t.Setenv("FLOW_RECORD_HYDRATION", "on")
	t.Setenv("FLOW_RECORD_JOURNAL", "on")
	t.Setenv("FLOW_METADATA_WORK_BYTES", strconv.FormatInt(256<<20, 10))
	t.Setenv("FLOW_DEV_AUTH_TOKENS", "true")
	// Any workspace image is larger than 4 KiB.
	t.Setenv("FLOW_COLD_DECODE_CACHE_BYTES", "4096")

	events := make(chan string, 256)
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
	awaitEvent := func(t *testing.T, want ...string) {
		t.Helper()
		deadline := time.After(5 * time.Second)
		for {
			select {
			case event := <-events:
				matched := strings.Contains(event, "flow.request.slow")
				for _, part := range want {
					matched = matched && strings.Contains(event, part)
				}
				if matched {
					return
				}
			case <-deadline:
				t.Fatalf("no slow-request event with %q", want)
			}
		}
	}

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

		bootstrap := func(t *testing.T) (int, time.Duration) {
			t.Helper()
			began := time.Now()
			request, _ := http.NewRequest(http.MethodGet, boundedServer.URL+"/api/issue-records/bootstrap", nil)
			request.Header.Set("X-Workspace-Key", workspace)
			response, err := admin.Do(request)
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			elapsed := time.Since(began)
			_, _ = io.Copy(io.Discard, response.Body)
			return response.StatusCode, elapsed
		}

		t.Run("repeated bootstraps skip the oversize build", func(t *testing.T) {
			before := store.ResidentImageStatsForTesting()
			if status, elapsed := bootstrap(t); status != http.StatusOK || elapsed > 3*time.Second {
				t.Fatalf("first bootstrap %d after %s", status, elapsed)
			}
			awaitEvent(t, "flow.bootstrap.image.lookup", `"miss"`, `"built"`, `"oversize"`, "flow.bootstrap.served", `"bounded"`,
				"flow.bootstrap.image.budget_bytes", "flow.bootstrap.image.collections", "flow.stage.bootstrap.image.decode_us", "flow.stage.bootstrap.projection_us")
			first := store.ResidentImageStatsForTesting()
			if first["builds"]-before["builds"] != 1 || first["refusals"]-before["refusals"] != 1 {
				t.Fatalf("first bootstrap: %v -> %v, want one refused build", before, first)
			}
			for round := range 5 {
				if status, elapsed := bootstrap(t); status != http.StatusOK || elapsed > 3*time.Second {
					t.Fatalf("bootstrap %d answered %d after %s", round, status, elapsed)
				}
			}
			after := store.ResidentImageStatsForTesting()
			if after["builds"] != first["builds"] || after["oversizeSkips"]-first["oversizeSkips"] != 5 {
				t.Fatalf("later bootstraps: %v -> %v, want five skips and no build", first, after)
			}
			awaitEvent(t, "flow.bootstrap.image.lookup", `"known_oversize"`, `"skipped"`, `"oversize"`, `"bounded"`)
		})

		t.Run("stalled build", func(t *testing.T) {
			// Another budget invalidates the verdict; the build it starts
			// stalls on the held lock. The bootstrap stops waiting halfway
			// to its first-byte bound and serves the bounded projection.
			t.Setenv("FLOW_COLD_DECODE_CACHE_BYTES", "8192")
			const budget = 2 * time.Second
			previous := issueBootstrapFirstByteBudget
			issueBootstrapFirstByteBudget = budget
			t.Cleanup(func() { issueBootstrapFirstByteBudget = previous })
			release, err := view.HoldResidentImageBuildForTesting(t.Context(), workspace)
			if err != nil {
				t.Fatal(err)
			}
			status, elapsed := bootstrap(t)
			release()
			if status != http.StatusOK || elapsed < budget/2 || elapsed > budget {
				t.Fatalf("stalled build: bootstrap %d after %s, want 200 after about %s", status, elapsed, budget/2)
			}
			awaitEvent(t, "flow.bootstrap.image.lookup", `"miss"`, `"built"`, `"deadline"`, `"bounded"`, "flow.stage.bootstrap.image.wait_us")
		})
	}
}
