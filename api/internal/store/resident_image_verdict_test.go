package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/telemetry"
)

// residentVerdictFixture seeds 32 projects with updates (issue #283's
// fixture): the paged bootstrap discards the updates, but the full image
// decodes them, so it exceeds a small cache budget.
func residentVerdictFixture(t *testing.T) (scaleFixture, *SQLiteStore, string) {
	t.Helper()
	bootstrapProjectionReadSetup(t)
	f := journalScaleDatabase(t)
	workspace := f.data.Workspace.URLKey
	view, err := f.BoundedMetadataViewForWorkspacesForTesting(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(view.releaseMetadataLogicalSources)
	residentVerdictWrite(t, view, workspace, func(data *domain.Bootstrap) {
		for i := range 32 {
			id := fmt.Sprintf("verdict-project-%02d", i)
			data.Projects = append(data.Projects, domain.Project{ID: id, Name: "Verdict project " + strconv.Itoa(i)})
		}
		residentVerdictUpdates(data)
	})
	return f, view, workspace
}

func residentVerdictUpdates(data *domain.Bootstrap) {
	if data.ProjectUpdates == nil {
		data.ProjectUpdates = map[string][]domain.ProjectUpdate{}
	}
	for i := range 32 {
		id := fmt.Sprintf("verdict-project-%02d", i)
		for j := range 4 {
			data.ProjectUpdates[id] = append(data.ProjectUpdates[id], domain.ProjectUpdate{
				ID: fmt.Sprintf("%s-update-%d", id, j), ProjectID: id, Health: "onTrack",
				Body: strings.Repeat("u", 8<<10), CreatedAt: time.Unix(1700000000, 0).UTC(),
			})
		}
	}
}

func residentVerdictWrite(t *testing.T, view *SQLiteStore, workspace string, mutate func(*domain.Bootstrap)) {
	t.Helper()
	// The COLD legacy writer installs each write as a new generation.
	if err := view.MutateWorkspace(WithColdWork(t.Context(), "resident-verdict-test"), workspace, "test.resident_verdict", "", nil, func(data *domain.Bootstrap) error {
		mutate(data)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

type residentVerdictRead struct {
	resident bool
	sample   telemetry.BootstrapImageSample
	err      error
	elapsed  time.Duration
}

func residentVerdictBootstrap(ctx context.Context, view *SQLiteStore, workspace, user string) residentVerdictRead {
	ctx, trace := telemetry.WithBootstrapImage(WithResidentBootstrap(ctx))
	started := time.Now()
	read, err := view.BeginIssueBootstrapRead(ctx, workspace, user, nil)
	result := residentVerdictRead{err: err, elapsed: time.Since(started), sample: trace.Sample()}
	if err == nil {
		result.resident = read.Resident()
		read.Close()
	}
	return result
}

func residentVerdictDelta(before map[string]int64) map[string]int64 {
	after := ResidentImageStatsForTesting()
	delta := map[string]int64{}
	for key, value := range after {
		delta[key] = value - before[key]
	}
	return delta
}

// A workspace whose decoded image exceeds the cache budget is built (and
// refused) once per generation and budget; later reads go straight to the
// bounded projection. A generation that no longer exceeds it, or another
// budget, builds again; a disabled cache never builds.
func TestResidentImageOversizeVerdict(t *testing.T) {
	f, view, workspace := residentVerdictFixture(t)
	user := f.data.Viewer.ID
	small := strconv.Itoa(512 << 10)
	t.Setenv("FLOW_COLD_DECODE_CACHE_BYTES", small)
	read := func(label string) (residentVerdictRead, map[string]int64) {
		t.Helper()
		before := ResidentImageStatsForTesting()
		got := residentVerdictBootstrap(t.Context(), view, workspace, user)
		if got.err != nil {
			t.Fatalf("%s: bootstrap failed: %v", label, got.err)
		}
		if used := view.MetadataWorkUsedForTesting(); used != 0 {
			t.Fatalf("%s: bootstrap retained %d bytes of work", label, used)
		}
		t.Logf("%s: %s, %s", label, got.elapsed, got.sample.ServerTiming())
		return got, residentVerdictDelta(before)
	}

	got, delta := read("first oversize read")
	if got.resident || delta["builds"] != 1 || delta["refusals"] != 1 || delta["oversizeSkips"] != 0 {
		t.Fatalf("first oversize read: resident=%v %v, want one build and one refusal", got.resident, delta)
	}
	s := got.sample
	if s.Lookup != "miss" || s.Build != "built" || s.Refusal != "oversize" || s.Served != "bounded" ||
		s.ImageBytes <= 512<<10 || s.BudgetBytes != 512<<10 || s.Decode <= 0 || !strings.Contains(s.Collections, "projectUpdates=") {
		t.Fatalf("first oversize read telemetry: %+v", s)
	}

	got, delta = read("second oversize read")
	if got.resident || delta["builds"] != 0 || delta["oversizeSkips"] != 1 {
		t.Fatalf("second oversize read: resident=%v %v, want no build", got.resident, delta)
	}
	if s := got.sample; s.Lookup != "known_oversize" || s.Build != "skipped" || s.Refusal != "oversize" || s.Served != "bounded" || s.ImageBytes <= 512<<10 {
		t.Fatalf("oversize skip telemetry: %+v", s)
	}

	// A small write keeps the verdict: the unchanged collections alone
	// still exceed the budget.
	residentVerdictWrite(t, view, workspace, func(data *domain.Bootstrap) { data.Projects[0].Name = "Renamed verdict project" })
	got, delta = read("read after a small write")
	if got.resident || delta["builds"] != 0 || delta["oversizeSkips"] != 1 {
		t.Fatalf("read after a small write: resident=%v %v, want the verdict kept", got.resident, delta)
	}

	// A generation without the updates resets it: it builds and fits.
	residentVerdictWrite(t, view, workspace, func(data *domain.Bootstrap) { data.ProjectUpdates = map[string][]domain.ProjectUpdate{} })
	got, delta = read("read after the updates are removed")
	if !got.resident || delta["builds"] != 1 || delta["oversizeSkips"] != 0 {
		t.Fatalf("read after the updates are removed: resident=%v %v, want a build that fits", got.resident, delta)
	}
	if s := got.sample; s.Lookup != "miss" || s.Build != "built" || s.Refusal != "" || s.Served != "resident" || s.ImageBytes > 512<<10 {
		t.Fatalf("fitting build telemetry: %+v", s)
	}

	// The larger omitted collection leaves an admitted bootstrap usable.
	residentVerdictWrite(t, view, workspace, residentVerdictUpdates)
	if got, delta = read("larger omitted updates"); !got.resident || delta["builds"] != 0 || got.sample.Lookup != "hit" {
		t.Fatalf("larger omitted updates: resident=%v %v, want cached bootstrap", got.resident, delta)
	}
	if cached, err := view.ResidentImageCheckForTesting(t.Context(), workspace); err != nil || cached {
		t.Fatalf("whole workspace unexpectedly matched the older image: cached=%v err=%v", cached, err)
	}
	// After eviction a full build can exceed the budget again.
	view.ForgetResidentImageForTesting(workspace)
	if got, delta = read("oversize again"); got.resident || delta["builds"] != 1 || delta["refusals"] != 1 {
		t.Fatalf("oversize again: resident=%v %v", got.resident, delta)
	}
	t.Setenv("FLOW_COLD_DECODE_CACHE_BYTES", strconv.Itoa(32<<20))
	if got, delta = read("larger budget"); !got.resident || delta["builds"] != 1 || delta["refusals"] != 0 {
		t.Fatalf("larger budget: resident=%v %v, want a build that is cached", got.resident, delta)
	}
	got, delta = read("cached")
	if !got.resident || delta["builds"] != 0 || delta["hits"] < 1 {
		t.Fatalf("cached: resident=%v %v, want a hit", got.resident, delta)
	}
	if s := got.sample; s.Lookup != "hit" || s.Build != "skipped" || s.Served != "resident" || s.ImageBytes <= 512<<10 || s.BudgetBytes != 32<<20 {
		t.Fatalf("hit telemetry: %+v", s)
	}

	// A disabled cache goes straight to the projection.
	t.Setenv("FLOW_COLD_DECODE_CACHE_BYTES", "0")
	got, delta = read("disabled")
	if got.resident || delta["builds"] != 0 {
		t.Fatalf("disabled: resident=%v %v", got.resident, delta)
	}
	if s := got.sample; s.Lookup != "disabled" || s.Refusal != "disabled" || s.Served != "bounded" {
		t.Fatalf("disabled telemetry: %+v", s)
	}
}

// Parallel bootstraps of one generation share one build. A reader whose
// wait for an in-flight build ends (its deadline, its wait bound) reads the
// bounded projection at once; a cancelled reader returns promptly.
func TestResidentImageSharedBuild(t *testing.T) {
	f, view, workspace := residentVerdictFixture(t)
	user := f.data.Viewer.ID
	t.Setenv("FLOW_COLD_DECODE_CACHE_BYTES", strconv.Itoa(512<<10))
	previousCap := residentImageWaitCap
	residentImageWaitCap = time.Minute
	t.Cleanup(func() { residentImageWaitCap = previousCap })

	// Every reader joins the build that the held lock stalls.
	builds := &view.metadataResidency.residentBuilds
	unlock, err := builds.lockContext(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	before := ResidentImageStatsForTesting()
	const readers = 8
	results := make(chan residentVerdictRead, readers)
	var wait sync.WaitGroup
	for range readers {
		wait.Add(1)
		go func() {
			defer wait.Done()
			results <- residentVerdictBootstrap(t.Context(), view, workspace, user)
		}()
	}

	// While the build is stalled: a deadline-bound reader and a reader
	// with a wait bound fall back to the projection well before their
	// deadline; a cancelled reader returns its cancellation.
	time.Sleep(50 * time.Millisecond)
	bounded, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	got := residentVerdictBootstrap(bounded, view, workspace, user)
	cancel()
	if got.err != nil || got.resident || got.elapsed > 1500*time.Millisecond {
		t.Fatalf("deadline-bound reader: %v resident=%v after %s", got.err, got.resident, got.elapsed)
	}
	if s := got.sample; s.Lookup != "miss" || s.Build != "shared" || s.Refusal != "deadline" || s.Served != "bounded" || s.Wait <= 0 {
		t.Fatalf("deadline fallback telemetry: %+v", s)
	}
	got = residentVerdictBootstrap(WithResidentImageWait(t.Context(), time.Now().Add(100*time.Millisecond)), view, workspace, user)
	if got.err != nil || got.resident || got.elapsed > time.Second || got.sample.Refusal != "deadline" {
		t.Fatalf("wait-bound reader: %v resident=%v after %s: %+v", got.err, got.resident, got.elapsed, got.sample)
	}
	cancelled, cancel := context.WithCancel(t.Context())
	time.AfterFunc(100*time.Millisecond, cancel)
	got = residentVerdictBootstrap(cancelled, view, workspace, user)
	if !errors.Is(got.err, context.Canceled) || got.elapsed > time.Second {
		t.Fatalf("cancelled reader: %v after %s", got.err, got.elapsed)
	}
	if delta := residentVerdictDelta(before); delta["builds"] != 0 || delta["waitFallbacks"] < 2 {
		t.Fatalf("stalled build: %v", delta)
	}

	unlock()
	wait.Wait()
	close(results)
	for result := range results {
		if result.err != nil || result.resident {
			t.Fatalf("parallel reader: %v resident=%v", result.err, result.resident)
		}
	}
	delta := residentVerdictDelta(before)
	if delta["builds"] != 1 || delta["refusals"] != 1 || delta["sharedBuilds"] < readers {
		t.Fatalf("parallel readers of one generation: %v, want one shared build", delta)
	}
	if got := residentVerdictBootstrap(t.Context(), view, workspace, user); got.err != nil || got.sample.Lookup != "known_oversize" {
		t.Fatalf("after the shared build: %v %+v", got.err, got.sample)
	}
	if used := view.MetadataWorkUsedForTesting(); used != 0 {
		t.Fatalf("bootstraps retained %d bytes of work", used)
	}
}

// History-heavy projects fit the same decoded image budget as their headers.
func TestResidentImageProjectHistoryOversize(t *testing.T) {
	f, view, workspace := residentVerdictFixture(t)
	user := f.data.Viewer.ID
	t.Setenv("FLOW_COLD_DECODE_CACHE_BYTES", strconv.Itoa(512<<10))
	residentVerdictWrite(t, view, workspace, func(data *domain.Bootstrap) {
		data.ProjectUpdates = map[string][]domain.ProjectUpdate{}
	})
	body := func() string {
		t.Helper()
		ctx := WithResidentBootstrap(t.Context())
		read, err := view.BeginIssueBootstrapRead(ctx, workspace, user, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer read.Close()
		raw, err := json.Marshal(read.Data)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	baseline := residentVerdictBootstrap(t.Context(), view, workspace, user)
	if baseline.err != nil || !baseline.resident || baseline.sample.ImageBytes == 0 {
		t.Fatalf("baseline image: %v resident=%v %+v", baseline.err, baseline.resident, baseline.sample)
	}
	shortBody := body()
	var historyBytes int64
	residentVerdictWrite(t, view, workspace, func(data *domain.Bootstrap) {
		for i := range data.Projects {
			var series progressSeries
			for week := range 300 {
				series.append(time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC).AddDate(0, 0, 7*week), progressTotals{scope: week})
			}
			series.store(&data.Projects[i])
			for _, points := range [][]domain.ProjectProgressHistoryPoint{series.issueCount, series.scope, series.completed, series.started, series.progress} {
				historyBytes += decodedValueBytes(reflect.ValueOf(points))
			}
		}
	})
	got := residentVerdictBootstrap(t.Context(), view, workspace, user)
	if got.err != nil || !got.resident || got.sample.ImageBytes != baseline.sample.ImageBytes {
		t.Fatalf("history read: %v resident=%v %+v, baseline %+v", got.err, got.resident, got.sample, baseline.sample)
	}
	if longBody := body(); shortBody != longBody {
		t.Fatalf("adding only history changed bootstrap bytes: %d -> %d", len(shortBody), len(longBody))
	}
	t.Logf("resident bootstrap without and with long stored history: %d bytes each", len(shortBody))
	t.Logf("resident image bytes with short/long histories: %d/%d, excluded array backing bytes: %d", baseline.sample.ImageBytes, got.sample.ImageBytes, historyBytes)
	readHistory := func() domain.ProjectProgressHistory {
		t.Helper()
		read, err := view.BeginProjectProgressRead(t.Context(), workspace, user, nil, "verdict-project-03", ProjectProgressWindow{Limit: ProjectProgressMaxPage})
		if err != nil {
			t.Fatal(err)
		}
		defer read.Close()
		if peak := view.MetadataWorkUsedForTesting(); peak < 1 || peak > 4<<20 {
			t.Fatalf("history output work %d exceeds expected bound", peak)
		}
		return read.History
	}
	before := readHistory()
	if len(before.ProgressHistory) != ProjectProgressMaxPage || before.Before == "" {
		t.Fatal("history read did not return a bounded page")
	}
	residentVerdictWrite(t, view, workspace, func(data *domain.Bootstrap) {
		for i := range data.Projects {
			if data.Projects[i].ID == "verdict-project-03" {
				data.Projects[i].Name = "Renamed history project"
			}
		}
	})
	if !reflect.DeepEqual(readHistory(), before) || view.MetadataWorkUsedForTesting() != 0 {
		t.Fatal("cold project write lost history or retained history read work")
	}
}
