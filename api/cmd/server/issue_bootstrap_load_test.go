//go:build loadtest

package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
	"flow/api/internal/telemetry"

	logs "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	common "go.opentelemetry.io/proto/otlp/common/v1"
	"google.golang.org/protobuf/proto"
)

const bootstrapLoadRoute = "/api/issue-records/bootstrap"

// TestLoadPagedIssueBootstrap measures the production HTTP path, including
// cookie authorization, the metadata gate, gzip and delivery to a client.
func TestLoadPagedIssueBootstrap(t *testing.T) {
	if os.Getenv("FLOW_TEST_DATABASE_DRIVER") != "mysql" {
		t.Skip("requires a scratch MySQL database")
	}
	t.Setenv("FLOW_BOUNDED_METADATA", "off")
	t.Setenv("FLOW_RECORD_HYDRATION", "on")
	t.Setenv("FLOW_RECORD_JOURNAL", "on")
	t.Setenv("FLOW_METADATA_WORK_BYTES", strconv.Itoa(1<<30))
	t.Setenv("FLOW_DEV_AUTH_TOKENS", "true")
	previousLevel := slog.SetLogLoggerLevel(slog.LevelWarn)
	t.Cleanup(func() { slog.SetLogLoggerLevel(previousLevel) })

	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	config.MaxOpenConns = 24
	repo, err := store.OpenDatabase(config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	seedService := &server{store: repo, uploadPath: t.TempDir()}
	seedHost := httptest.NewServer(newTestHandler(t, seedService))
	t.Cleanup(seedHost.Close)
	f := scaleCreateFixture(t, repo, seedService, seedHost)
	workspace := f.data.Workspace.URLKey
	team, state := f.data.Teams[0], f.data.States[0]
	spec := store.SyntheticMetadata{
		Projects: 2321, ProjectBytes: 12000, Trash: 210, TrashBytes: 41000,
		Documents: 78, DocumentBytes: 64000, Conversations: 400, ConversationBytes: 2000,
		TeamIDs: []string{team.ID},
	}
	if err := repo.SeedSyntheticMetadata(t.Context(), workspace, spec); err != nil {
		t.Fatal(err)
	}
	const issueCount = 12000
	at := time.Now().UTC()
	for start := 0; start < issueCount; start += 1000 {
		issues := make([]domain.Issue, 1000)
		for i := range issues {
			n := start + i + 1
			issues[i] = domain.Issue{ID: fmt.Sprintf("bootstrap-load-%d", n), Identifier: fmt.Sprintf("%s-%d", team.Key, n), Number: n,
				Title: "Bootstrap load issue", Description: strings.Repeat("Issue body. ", 20), Team: team, State: state,
				Creator: f.data.Viewer, Version: 1, CreatedAt: at, UpdatedAt: at}
		}
		if err := repo.ImportIssues(t.Context(), workspace, issues); err != nil {
			t.Fatal(err)
		}
	}
	sizes, err := repo.WorkspaceStateBytes(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("seed: %d issues, %d projects, %d documents, %d trash entries, %d conversations; serialized bytes %v",
		issueCount, spec.Projects, spec.Documents, spec.Trash, spec.Conversations, sizes)
	view, err := repo.BoundedMetadataViewForWorkspacesForTesting(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}

	samples := make(chan map[string]*common.AnyValue, 128)
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		batch := &logs.ExportLogsServiceRequest{}
		if err != nil || proto.Unmarshal(body, batch) != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		for _, resource := range batch.ResourceLogs {
			for _, scope := range resource.ScopeLogs {
				for _, record := range scope.LogRecords {
					if record.EventName != "flow.request.slow" {
						continue
					}
					attrs := make(map[string]*common.AnyValue, len(record.Attributes))
					for _, attr := range record.Attributes {
						attrs[attr.Key] = attr.Value
					}
					if attrs["http.route"].GetStringValue() == bootstrapLoadRoute {
						samples <- attrs
					}
				}
			}
		}
	}))
	t.Cleanup(collector.Close)
	recorder, err := telemetry.New(telemetry.Options{
		Enabled: true, SlowRequest: time.Nanosecond, Routes: []string{bootstrapLoadRoute}, DatabaseDriver: "mysql",
		Targets: [3]telemetry.Target{{}, {}, {URL: collector.URL + "/v1/logs"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	recorder.Start()
	t.Cleanup(func() { recorder.Close(context.Background()) })
	const readSlots, readers, writers = 8, 24, 3
	service := &server{store: view, telemetry: recorder, uploadPath: t.TempDir(),
		metadataGate: newMetadataReadGate(readSlots, 64, 20*time.Second, 2*time.Minute)}
	host := httptest.NewServer(newTestHandler(t, service))
	t.Cleanup(host.Close)
	if err := service.stopDeliveryScheduler(t.Context()); err != nil {
		t.Fatal(err)
	}
	transport := &http.Transport{MaxIdleConnsPerHost: readers + writers}
	t.Cleanup(transport.CloseIdleConnections)
	client := &http.Client{Jar: f.admin.Jar, Transport: transport, Timeout: 30 * time.Second}
	read := func() bootstrapLoadResponse {
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, host.URL+bootstrapLoadRoute, nil)
		req.Header.Set("X-Workspace-Key", workspace)
		var result bootstrapLoadResponse
		started := time.Now()
		req = req.WithContext(httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{GotFirstResponseByte: func() {
			result.first = time.Since(started)
		}}))
		resp, err := client.Do(req)
		if err != nil {
			result.err = err
			return result
		}
		defer resp.Body.Close()
		result.status = resp.StatusCode
		var one [1]byte
		_, result.err = io.ReadFull(resp.Body, one[:])
		result.bodyFirst = time.Since(started)
		if result.err == nil {
			result.bytes, result.err = io.Copy(io.Discard, resp.Body)
			result.bytes++
		}
		result.total = time.Since(started)
		return result
	}
	write := func(writer, wave int) (int, error) {
		path, payload := fmt.Sprintf("/api/issue-records/bootstrap-load-%d", writer+1), fmt.Sprintf(`{"title":"Writer %d wave %d"}`, writer, wave)
		if writer == 0 {
			path, payload = "/api/projects/lt-project-00000", fmt.Sprintf(`{"name":"Project wave %d"}`, wave)
		}
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodPatch, host.URL+path, strings.NewReader(payload))
		req.Header.Set("X-Workspace-Key", workspace)
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			return 0, err
		}
		defer resp.Body.Close()
		_, err = io.Copy(io.Discard, resp.Body)
		return resp.StatusCode, err
	}
	t.Logf("load: %d readers, %d writers, %d metadata read slots, %d DB connections", readers, writers, readSlots, config.MaxOpenConns)
	for i, scenario := range []struct {
		name   string
		budget int
		cold   bool
	}{
		{"cold-resident", 256 << 20, true},
		{"warm-resident", 256 << 20, false},
		{"cold-bounded", 16 << 20, true},
		{"warm-bounded", 16 << 20, false},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			t.Setenv("FLOW_COLD_DECODE_CACHE_BYTES", strconv.Itoa(scenario.budget))
			if scenario.cold {
				view.ForgetResidentImageForTesting(workspace)
			}
			service.metadataGate.service.Store(0)
			before := store.ResidentImageStatsForTesting()
			var wg sync.WaitGroup
			start := make(chan struct{})
			results := make([]bootstrapLoadResponse, readers)
			for n := range readers {
				wg.Go(func() { <-start; results[n] = read() })
			}
			for writer := range writers {
				wg.Go(func() {
					<-start
					status, err := write(writer, i+1)
					if status != http.StatusOK || err != nil {
						t.Errorf("writer %d: status=%d err=%v", writer, status, err)
					}
				})
			}
			close(start)
			wg.Wait()
			bootstrapLoadReport(t, results, samples)
			after := store.ResidentImageStatsForTesting()
			for key := range after {
				after[key] -= before[key]
			}
			t.Logf("resident counters: %v", after)
		})
	}
}

type bootstrapLoadResponse struct {
	status                  int
	bytes                   int64
	first, bodyFirst, total time.Duration
	err                     error
}

func bootstrapLoadReport(t *testing.T, results []bootstrapLoadResponse, samples <-chan map[string]*common.AnyValue) {
	t.Helper()
	stages := make(map[string][]time.Duration)
	statuses, outcomes, collections := map[int]int{}, map[string]int{}, map[string]int{}
	var bytes int64
	for _, result := range results {
		if result.err != nil {
			t.Fatalf("bootstrap transport: %v", result.err)
		}
		statuses[result.status]++
		if result.status != http.StatusOK {
			continue
		}
		bytes += result.bytes
		stages["client.first_byte"] = append(stages["client.first_byte"], result.first)
		stages["client.first_body_byte"] = append(stages["client.first_body_byte"], result.bodyFirst)
		stages["client.total"] = append(stages["client.total"], result.total)
	}
	if statuses[http.StatusOK] == 0 || statuses[http.StatusOK]+statuses[http.StatusServiceUnavailable] != len(results) {
		t.Errorf("unexpected statuses: %v", statuses)
	}
	t.Logf("responses: %v; successful decoded bytes=%d", statuses, bytes)
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	for range results {
		select {
		case attrs := <-samples:
			name := func(s string) string { return attrs["flow.bootstrap."+s].GetStringValue() }
			outcomes[fmt.Sprintf("%s/%s/%s/%s/%s/%s", name("served"), name("image.lookup"), name("image.build"), name("image.scope"), name("image.cause"), name("image.refusal"))]++
			if attrs["flow.status"].GetStringValue() != "2xx" {
				continue
			}
			if top := name("image.collections"); top != "" {
				collections[top]++
			}
			for _, stage := range []telemetry.Stage{telemetry.MetadataReadQueue, telemetry.MetadataReadService,
				telemetry.BootstrapRead, telemetry.BootstrapDecorate, telemetry.BootstrapPrepare, telemetry.BootstrapSnapshotRefresh,
				telemetry.BootstrapSnapshotRecover, telemetry.BootstrapImageWait, telemetry.BootstrapImageDecode,
				telemetry.WorkspaceImageDecode, telemetry.BootstrapProjection, telemetry.FirstByte} {
				if v := attrs["flow.stage."+stage.String()+"_us"]; v != nil {
					stages[stage.String()] = append(stages[stage.String()], time.Duration(v.GetIntValue())*time.Microsecond)
				}
			}
		case <-timer.C:
			t.Fatal("missing bootstrap telemetry")
		}
	}
	t.Logf("outcomes (served/lookup/build/scope/cause/refusal): %v; collections: %v", outcomes, collections)
	names := make([]string, 0, len(stages))
	for stage := range stages {
		names = append(names, stage)
	}
	slices.Sort(names)
	for _, stage := range names {
		values := stages[stage]
		t.Logf("%s n=%d p50=%.1fms p95=%.1fms max=%.1fms", stage, len(values),
			percentile(values, 0.50).Seconds()*1000, percentile(values, 0.95).Seconds()*1000, values[len(values)-1].Seconds()*1000)
	}
}
