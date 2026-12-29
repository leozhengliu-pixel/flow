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

// The fixture's updates exceed the cache budget but are outside the bootstrap
// projection. Large project descriptions exercise refusal of the projection itself.
func residentVerdictFixture(t *testing.T, largeProjects bool) (scaleFixture, *SQLiteStore, string) {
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
			project := domain.Project{ID: id, Name: "Verdict project " + strconv.Itoa(i)}
			if largeProjects {
				project.Description = strings.Repeat("p", 32<<10)
			}
			data.Projects = append(data.Projects, project)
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

// A bootstrap projection that exceeds the cache budget is built (and
// refused) once per generation and budget; later reads go straight to the
// bounded projection. A generation that no longer exceeds it, or another
// budget, builds again; a disabled cache never builds.
func TestResidentImageOversizeVerdict(t *testing.T) {
	SetResidentImageWaitCapForTesting(t, time.Minute)
	f, view, workspace := residentVerdictFixture(t, true)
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
		s.ImageBytes <= 512<<10 || s.BudgetBytes != 512<<10 || s.Decode <= 0 || !strings.Contains(s.Collections, "projects=") || s.BuildScope != "bootstrap" {
		t.Fatalf("first oversize read telemetry: %+v", s)
	}

	got, delta = read("second oversize read")
	if got.resident || delta["builds"] != 0 || delta["oversizeSkips"] != 1 {
		t.Fatalf("second oversize read: resident=%v %v, want no build", got.resident, delta)
	}
	if s := got.sample; s.Lookup != "known_oversize" || s.Build != "skipped" || s.Refusal != "oversize" || s.Served != "bounded" || s.ImageBytes <= 512<<10 {
		t.Fatalf("oversize skip telemetry: %+v", s)
	}

	// An omitted write keeps the verdict for the unchanged projection.
	residentVerdictWrite(t, view, workspace, residentVerdictUpdates)
	got, delta = read("read after an omitted write")
	if got.resident || delta["builds"] != 0 || delta["oversizeSkips"] != 1 {
		t.Fatalf("read after an omitted write: resident=%v %v, want the verdict kept", got.resident, delta)
	}

	// Shrinking the projected collection fits even with the large updates.
	residentVerdictWrite(t, view, workspace, func(data *domain.Bootstrap) {
		for i := range data.Projects {
			data.Projects[i].Description = ""
		}
	})
	got, delta = read("read after the descriptions are removed")
	if !got.resident || delta["builds"] != 1 || delta["oversizeSkips"] != 0 {
		t.Fatalf("read after the descriptions are removed: resident=%v %v, want a build that fits", got.resident, delta)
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
	// A cold bootstrap still fits without decoding the larger omitted updates.
	view.ForgetResidentImageForTesting(workspace)
	if got, delta = read("cold projection with large updates"); !got.resident || delta["builds"] != 1 || delta["refusals"] != 0 || got.sample.BuildCause != "cold" {
		t.Fatalf("cold projection: resident=%v %v, sample %+v", got.resident, delta, got.sample)
	}
	t.Setenv("FLOW_COLD_DECODE_CACHE_BYTES", strconv.Itoa(32<<20))
	got, delta = read("cached")
	if !got.resident || delta["builds"] != 0 || delta["hits"] < 1 {
		t.Fatalf("cached: resident=%v %v, want a hit", got.resident, delta)
	}
	if s := got.sample; s.Lookup != "hit" || s.Build != "skipped" || s.Served != "resident" || s.ImageBytes > 512<<10 || s.BudgetBytes != 32<<20 {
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

func TestScaleResidentBootstrapPublishesAcrossOmittedRevision(t *testing.T) {
	f, view, workspace := residentVerdictFixture(t, false)
	const budget = 32 << 20
	t.Setenv("FLOW_COLD_DECODE_CACHE_BYTES", strconv.Itoa(budget))
	ctx := t.Context()
	r := view.metadataResidency
	source := coldDecodeInstalled(t, view, workspace)
	defer source.Release()
	request := residentImageRequest{source: source, scope: residentImageAuthenticatedBootstrap}
	image, err := buildColdDecodedImage(ctx, source, nil, request.buildFields(), true)
	if err != nil {
		t.Fatal(err)
	}

	// The new generation installs after the build has pinned its input and
	// before the image can publish. Project updates are outside this route.
	residentVerdictWrite(t, view, workspace, residentVerdictUpdates)
	current := coldDecodeInstalled(t, view, workspace)
	defer current.Release()
	if current == source {
		t.Fatal("omitted write did not install a new source")
	}
	r.storeColdImage(ctx, workspace, image, request.matchFields(), false, budget)
	before := ResidentImageStatsForTesting()
	decoded := ColdDecodeCacheStatsForTesting()
	got := residentVerdictBootstrap(ctx, view, workspace, f.data.Viewer.ID)
	if delta := residentVerdictDelta(before); !got.resident || got.err != nil || got.sample.Lookup != "hit" || delta["builds"] != 0 {
		t.Fatalf("unrelated commit rebuilt the bootstrap: %v %v %+v", got.err, delta, got.sample)
	}
	if after := ColdDecodeCacheStatsForTesting(); after["fieldDecodes"] != decoded["fieldDecodes"] {
		t.Fatal("a cache hit decoded fields again")
	}

	// A read that pinned the older source can adopt the snapshot's source
	// without repeating the SQL snapshot or its authority queries.
	snapshotQueries := func(pinned *metadataLogicalSource) int {
		t.Helper()
		if err := pinned.Retain(); err != nil {
			t.Fatal(err)
		}
		read := &IssueBootstrapRead{owner: &ResourceRead{store: view, source: pinned}, principal: f.data.Viewer.ID}
		defer read.Close()
		var queries int
		observed := WithSQLStatementObserver(WithResidentBootstrap(ctx), func(string) { queries++ })
		tx, err := read.beginPolicySnapshot(observed, workspace)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if !read.Resident() || read.owner.source != current || read.epoch == "" {
			t.Fatal("resident read did not use the authorized snapshot's generation")
		}
		return queries
	}
	if fresh, raced := snapshotQueries(current), snapshotQueries(source); fresh == 0 || raced != fresh {
		t.Fatalf("snapshot SQL statements: current=%d, unrelated write=%d", fresh, raced)
	}

	// A change to the projected data still prevents obsolete publication.
	residentVerdictWrite(t, view, workspace, func(data *domain.Bootstrap) {
		data.Projects[0].Description = "changed project body"
	})
	r.forgetColdImage(workspace)
	r.storeColdImage(ctx, workspace, image, request.matchFields(), false, budget)
	if r.cachedResidentImage(workspace) != nil {
		t.Fatal("a changed projected field allowed a stale image to publish")
	}
}

// Parallel bootstraps of one generation share one build. A reader whose
// wait for an in-flight build ends (its deadline, its wait bound) reads the
// bounded projection at once; a cancelled reader returns promptly.
func TestResidentImageSharedBuild(t *testing.T) {
	f, view, workspace := residentVerdictFixture(t, true)
	user := f.data.Viewer.ID
	t.Setenv("FLOW_COLD_DECODE_CACHE_BYTES", strconv.Itoa(512<<10))
	SetResidentImageWaitCapForTesting(t, time.Minute)

	// Every reader joins the build that the held lock stalls.
	builds := &view.metadataResidency.residentBuilds
	unlock, err := builds.lockContext(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	unlock = sync.OnceFunc(unlock)
	defer unlock()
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

	// One reader starts the build and the rest must join it before the
	// deadline-bound reader can be expected to report a shared build.
	deadline := time.Now().Add(10 * time.Second)
	for residentVerdictDelta(before)["sharedBuilds"] < readers-1 {
		if time.Now().After(deadline) {
			t.Fatalf("readers did not join the stalled build: %v", residentVerdictDelta(before))
		}
		time.Sleep(time.Millisecond)
	}

	// While the build is stalled: a deadline-bound reader and a reader
	// with a wait bound fall back to the projection well before their
	// deadline; a cancelled reader returns its cancellation.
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
	SetResidentImageWaitCapForTesting(t, time.Minute)
	f, view, workspace := residentVerdictFixture(t, false)
	user := f.data.Viewer.ID
	t.Setenv("FLOW_COLD_DECODE_CACHE_BYTES", strconv.Itoa(512<<10))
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
