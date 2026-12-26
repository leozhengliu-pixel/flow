package store

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"maps"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestBootstrapSessionImageReaders(t *testing.T) {
	// Only the full image is warm. Keep the peer edit uninstalled.
	view, ws, viewer := staleGenerationView(t)
	view.writeMu.Lock()
	defer view.writeMu.Unlock()
	ctx := WithPagedBootstrapBodiesOmitted(t.Context())
	var opened map[string]int64
	ctx = WithBootstrapSnapshotObserverForTesting(ctx, func(_ context.Context, open bool) {
		if open {
			if opened != nil {
				t.Error("unfinished session snapshot")
			}
			opened = ResidentImageStatsForTesting()
			return
		}
		if d := residentVerdictDelta(opened); d["builds"] != d["incrementalBuilds"] || d["incrementalBuilds"] > 1 || d["refusals"] != 0 {
			t.Errorf("unexpected image work inside SQL: %v", d)
		}
		opened = nil
	})
	session := func(context.Context, *IssueBootstrapRead) error { return nil }
	load := func(resident, keyed bool) *IssueBootstrapRead {
		t.Helper()
		c := ctx
		if resident {
			c = WithResidentBootstrap(c)
		}
		var key *domain.APIKey
		project := []func(context.Context, *IssueBootstrapRead) error{session}
		if keyed {
			key = &domain.APIKey{ID: "bootstrap-reader", Scopes: []string{"read"}}
			project = nil
		}
		read, err := view.BeginIssueBootstrapRead(c, ws, viewer, key, project...)
		if err != nil {
			t.Fatal(err)
		}
		if opened != nil {
			t.Fatal("session snapshot remained open")
		}
		staleGenerationAssertProject(t, read.Data)
		return read
	}
	encode := func(read *IssueBootstrapRead) []byte {
		t.Helper()
		defer read.Close()
		if read.Resident() {
			if err := PagedIssueBootstrapBodies(ctx, &read.Data, nil); err != nil {
				t.Fatal(err)
			}
			return bootstrapProjectionReadEncode(t, read.Data)
		}
		var body bytes.Buffer
		if err := read.WriteJSON(ctx, &body); err != nil {
			t.Fatal(err)
		}
		return body.Bytes()
	}
	want := encode(load(false, false))
	before := ResidentImageStatsForTesting()
	if !bytes.Equal(encode(load(true, false)), want) {
		t.Fatal("warm full image changed first response")
	}
	read := load(true, false)
	generation, ok := read.EncodingGeneration("projects")
	delta := residentVerdictDelta(before)
	if !bytes.Equal(encode(read), want) || !ok || delta["builds"]-delta["incrementalBuilds"] > 1 {
		t.Fatalf("warm full image did not yield a reusable paged image: %v", delta)
	}
	keyWant := encode(load(false, true))
	for range 2 {
		before = ResidentImageStatsForTesting()
		if !bytes.Equal(encode(load(true, true)), keyWant) {
			t.Fatal("keyed projection changed")
		}
		if d := residentVerdictDelta(before); d["builds"] != d["incrementalBuilds"] {
			t.Errorf("keyed read rebuilt the installed image: %v", d)
		}
		before = ResidentImageStatsForTesting()
		recovery := SnapshotRecoveryStatsForTesting()
		read = load(true, false)
		got, ok := read.EncodingGeneration("projects")
		if !bytes.Equal(encode(read), want) || !ok || got != generation || residentVerdictDelta(before)["builds"] != 0 {
			t.Fatal("session image changed after keyed read")
		}
		after := SnapshotRecoveryStatsForTesting()
		if after["derived"] != recovery["derived"] || after["fullReads"] != recovery["fullReads"] {
			t.Errorf("session hit recovered a source: %v -> %v", recovery, after)
		}
	}

	// Force the second reservation in admitBootstrapView to fail after
	// admitting the containers. The bounded retry needs this snapshot's source.
	source := coldDecodeInstalled(t, view, ws)
	defer source.Release()
	probe := &IssueBootstrapRead{owner: &ResourceRead{store: view, source: source}, principal: viewer, sessionSQL: true}
	image, _ := probe.sessionImageCandidate(ctx, ws)
	if image == nil || image.sessionStamp.workspaceID == "" || image.bootstrapWork.copyBytes == 0 {
		t.Fatal("expected a measured session image")
	}
	work := image.bootstrapWork
	work.sharedBytes = uint64(view.MetadataWorkLimitForTesting()) + 1
	held := view.MetadataWorkUsedForTesting()
	read = load(true, false)
	resident := read.Resident()
	if !bytes.Equal(encode(read), want) || resident || view.MetadataWorkUsedForTesting() != held {
		t.Fatal("view refusal did not release work and recover the bounded response")
	}
}

func TestBootstrapSessionImageLateHit(t *testing.T) {
	f := journalScaleDatabase(t)
	ws := f.data.Workspace.URLKey
	view := coldIncrementalReloadedView(t, f, ws)
	ctx := WithPagedBootstrapBodiesOmitted(WithResidentBootstrap(t.Context()))
	if warm := residentVerdictBootstrap(ctx, view, ws, f.data.Viewer.ID); warm.err != nil || !warm.resident {
		t.Fatalf("warm image: %v", warm.err)
	}
	// Make the warm image available only once the snapshot opens.
	budget := coldDecodeCacheBudget()
	t.Setenv("FLOW_COLD_DECODE_CACHE_BYTES", "0")
	ctx = WithBootstrapSnapshotObserverForTesting(ctx, func(_ context.Context, open bool) {
		if open {
			t.Setenv("FLOW_COLD_DECODE_CACHE_BYTES", strconv.FormatInt(budget, 10))
		}
	})
	before := ResidentImageStatsForTesting()
	read, err := view.BeginIssueBootstrapRead(ctx, ws, f.data.Viewer.ID, nil, func(context.Context, *IssueBootstrapRead) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	if d := residentVerdictDelta(before); !read.Resident() || d["hits"] != 1 || d["builds"] != 0 {
		t.Fatalf("expected a matching image after a missing candidate: %v", d)
	}
}

func TestBootstrapSessionImagePatch(t *testing.T) {
	ctx := WithPagedBootstrapBodiesOmitted(t.Context())
	const ws = "bootstrap"
	for _, test := range []string{"order", "budget", "cold", "small", "userSettings", "teamSettings", "importJobs", "growth", "reuse", "behind", "unknown",
		"keyed", "containers", "busy", "busyLarge", "short", "expiry", "crossing", "caught", "ahead", "evicted", "work", "occupied", "occupiedBusy", "lookup", "full"} {
		t.Run(test, func(t *testing.T) {
			data := domain.Bootstrap{Projects: []domain.Project{{ID: "edit"}, {ID: "stable"}}}
			stamp := copyStamp{workspaceID: ws, revision: 1}
			if test == "small" {
				data.States = make([]domain.WorkflowState, 250)
				data.Labels = make([]domain.IssueLabel, 160)
			}
			switch test {
			case "crossing":
				data.Projects[1].Summary = strings.Repeat("s", 256<<10)
			case "userSettings":
				data.UserSettings = make(map[string]domain.UserSettings)
				for i := range 89 {
					id := strconv.Itoa(i)
					data.UserSettings[id] = domain.UserSettings{UserID: id, Language: "en", Timezone: "America/Los_Angeles"}
				}
			case "teamSettings":
				data.TeamSettings = make(map[string]domain.TeamSettings)
				for i := range 78 {
					id := strconv.Itoa(i)
					data.TeamSettings[id] = domain.TeamSettings{
						TeamID: id, Timezone: "America/Los_Angeles", TriageActionUserIDs: []string{"owner", "member"},
					}
				}
			case "importJobs":
				rows := make([]map[string]string, 2300)
				for i := range rows {
					rows[i] = map[string]string{}
				}
				data.ImportJobs = []domain.ImportJob{{ID: "job", Rows: rows}}
			}
			if test == "containers" {
				for i := range residentImageIncrementalBytes / int(reflect.TypeFor[domain.Project]().Size()) {
					data.Projects = append(data.Projects, domain.Project{ID: strconv.Itoa(i)})
				}
			}
			if test == "reuse" || test == "keyed" || test == "busyLarge" {
				data.Projects[1].Summary = strings.Repeat("s", 2<<20)
			}
			if test == "unknown" {
				stamp.revision = -1
			}
			base, err := captureMetadataLogicalSource(ctx, data, stamp)
			if err != nil {
				t.Fatal(err)
			}
			defer base.Release()
			r := &metadataResidency{logical: map[string]*metadataLogicalSource{ws: base}}
			defer r.closeColdImages()
			store := &SQLiteStore{metadataResidency: r}
			reader := func(source *metadataLogicalSource) *IssueBootstrapRead {
				return &IssueBootstrapRead{owner: &ResourceRead{source: source, store: store}, principal: "viewer", sessionSQL: true}
			}
			if test == "behind" || test == "unknown" {
				base.behind.Store(test == "behind")
				before := ResidentImageStatsForTesting()
				if got, _ := reader(base).sessionImageCandidate(ctx, ws); got != nil || residentVerdictDelta(before)["builds"] != 0 {
					t.Error("looked up an image without an exact installed revision")
				}
				return
			}
			warm := ctx
			if test == "full" {
				warm = t.Context()
			}
			installed, hit := reader(base).sessionImageCandidate(warm, ws)
			if installed == nil || hit {
				t.Fatal("expected one cold installed image")
			}
			fork := func(rev int64, name string) *metadataLogicalSource {
				t.Helper()
				next := domain.Bootstrap{Projects: []domain.Project{{ID: "edit", Name: name, Description: strings.Repeat("d", 2<<20)}}}
				source, err := base.Fork(ctx, data, next, MetadataRecordScope{Write: []RecordKey{{Kind: "projects", ID: "edit"}}}, copyStamp{workspaceID: ws, revision: rev})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(source.Release)
				return source
			}
			setBudget := func(bytes int64) {
				t.Setenv("FLOW_COLD_DECODE_CACHE_BYTES", strconv.FormatInt(bytes, 10))
			}
			beforeWork := ColdDecodeCacheStatsForTesting()
			checkWork := func(builds, records, evictions int64) {
				t.Helper()
				after := ColdDecodeCacheStatsForTesting()
				for key, want := range map[string]int64{"imageBuilds": builds, "elementDecodes": records, "evictions": evictions} {
					if got := after[key] - beforeWork[key]; got != want {
						t.Errorf("%s = %d, want %d", key, got, want)
					}
				}
			}
			switch test {
			case "userSettings", "teamSettings", "importJobs":
				next := data
				switch test {
				case "userSettings":
					next.UserSettings = maps.Clone(data.UserSettings)
					setting := next.UserSettings["0"]
					setting.Language = "fr"
					next.UserSettings["0"] = setting
				case "teamSettings":
					next.TeamSettings = maps.Clone(data.TeamSettings)
					setting := next.TeamSettings["0"]
					setting.Description = "Team"
					next.TeamSettings["0"] = setting
				case "importJobs":
					next.ImportJobs = append([]domain.ImportJob(nil), data.ImportJobs...)
					next.ImportJobs[0].Progress = 1
				}
				newer, err := base.Fork(ctx, data, next, MetadataRecordScope{Fields: []string{test}}, copyStamp{workspaceID: ws, revision: 2})
				if err != nil {
					t.Fatal(err)
				}
				defer newer.Release()
				i, _, _ := metadataLogicalField(test)
				node, prior := newer.fields[i], installed.fields[i]
				got := reader(newer).sessionSnapshotImage(ctx, ws, newer.Stamp(), installed, true)
				if test == "importJobs" {
					if node.size >= coldDecodeElementMinBytes || prior.bytes <= residentImageIncrementalBytes {
						t.Fatal("expected a compact field with a large decoded map charge")
					}
					if got != nil || ColdDecodeCacheStatsForTesting()["fieldDecodes"] != beforeWork["fieldDecodes"] {
						t.Error("decoded a whole collection above the work limit")
					}
					checkWork(0, 0, 0)
					return
				}
				if node.size < coldDecodeElementMinBytes || node.cost <= residentImageIncrementalBytes || prior.bytes > residentImageIncrementalBytes {
					t.Fatalf("expected small decoded settings, got frame %d, logical cost %d, decoded %d", node.size, node.cost, prior.bytes)
				}
				if got == nil || got.sessionStamp != newer.Stamp() || !reflect.DeepEqual(got.fields[i].value.Interface(), reflect.ValueOf(next).Field(i).Interface()) {
					t.Fatal("expected the updated settings in a shared patch")
				}
				if n := ColdDecodeCacheStatsForTesting()["fieldDecodes"] - beforeWork["fieldDecodes"]; n != 1 {
					t.Errorf("decoded %d fields, want one", n)
				}
				checkWork(1, 0, 0)
				return
			case "small":
				next := data
				next.States = append([]domain.WorkflowState(nil), data.States...)
				next.Labels = append([]domain.IssueLabel(nil), data.Labels...)
				next.States[0].Name, next.Labels[0].Name = "open", "bug"
				scope := MetadataRecordScope{Fields: []string{"states", "labels"}}
				newer, err := base.Fork(ctx, data, next, scope, copyStamp{workspaceID: ws, revision: 2})
				if err != nil {
					t.Fatal(err)
				}
				defer newer.Release()
				var logical uint64
				var changed int64
				for _, name := range scope.Fields {
					i, _, _ := metadataLogicalField(name)
					node := newer.fields[i]
					if node.size >= coldDecodeElementMinBytes {
						t.Fatalf("%s should decode whole", name)
					}
					logical += node.cost
					changed += installed.fields[i].bytes
				}
				if logical <= residentImageIncrementalBytes || changed > residentImageIncrementalBytes {
					t.Fatalf("expected small decoded fields, got %d bytes and %d logical cost", changed, logical)
				}
				got := reader(newer).sessionSnapshotImage(ctx, ws, newer.Stamp(), installed, true)
				if got == nil || got.sessionStamp != newer.Stamp() || !reflect.DeepEqual(got.data.States, next.States) || !reflect.DeepEqual(got.data.Labels, next.Labels) {
					t.Fatal("small collections did not patch together")
				}
				for _, name := range []string{"states", "labels", "projects"} {
					i, _, _ := metadataLogicalField(name)
					f := got.fields[i]
					if f.ordinals != nil || installed.fields[i].ordinals == nil {
						t.Errorf("%s should keep ordinals only on the installed image", name)
					}
					if name != "projects" && f.bytes != decodedValueBytes(f.value)+coldBoxedValueBytes(f.value) {
						t.Errorf("%s charged more than its decoded value", name)
					}
				}
				if n := ColdDecodeCacheStatsForTesting()["fieldDecodes"] - beforeWork["fieldDecodes"]; n != 2 {
					t.Errorf("decoded %d fields, want two", n)
				}
				checkWork(1, 0, 0)
				return
			case "full":
				setBudget(installed.bytes)
				for range 2 {
					got, _ := reader(base).sessionImageCandidate(ctx, ws)
					if got != installed || r.cachedResidentImage(ws) != installed {
						t.Error("paged read did not keep the matching full image")
					}
				}
				checkWork(0, 0, 0)
				setBudget(2 * (installed.bytes + residentImageIncrementalBytes))
				candidate, patch := reader(base).sessionImageCandidate(ctx, ws)
				newer := fork(2, "new")
				if got := reader(newer).sessionSnapshotImage(ctx, ws, newer.Stamp(), candidate, patch); got == nil || got.data.Projects[0].Name != "new" {
					t.Fatal("full image did not supply the unchanged records")
				}
				checkWork(1, 1, 0)
				return
			case "lookup":
				setBudget(installed.bytes)
				if got := reader(base).sessionSnapshotImage(ctx, ws, stamp, installed, true); got != installed {
					t.Error("missed matching frames above the patch budget")
				}
				checkWork(0, 0, 0)
				return
			case "occupied", "occupiedBusy":
				if test == "occupiedBusy" {
					unlock, err := r.residentBuilds.lockContext(ctx, ws)
					if err != nil {
						t.Fatal(err)
					}
					defer unlock()
				}
				newer := fork(2, "new")
				r.work = newMetadataWorkBudget(4 << 20)
				release, err := store.HoldMetadataWorkForTesting(r.work.limit)
				if err != nil {
					t.Fatal(err)
				}
				before := ResidentImageStatsForTesting()
				got := reader(newer).sessionSnapshotImage(ctx, ws, newer.Stamp(), installed, true)
				release()
				if got != nil || residentVerdictDelta(before)["refusals"] != 0 {
					t.Error("expected a temporary fallback without a size verdict")
				}
				checkWork(0, 0, 0)
				got = reader(newer).sessionSnapshotImage(ctx, ws, newer.Stamp(), installed, true)
				if got == nil || (got.sessionStamp == newer.Stamp()) != (test == "occupied") {
					t.Error("expected the same patch after release, shared only with a free slot")
				}
				checkWork(1, 1, 0)
				return
			case "crossing", "caught", "ahead", "evicted":
				name := strings.Repeat("n", 96<<10)
				newer := fork(2, name)
				switch test {
				case "crossing":
					setBudget(2 * (installed.bytes + 1024))
				case "caught", "ahead":
					current := newer.Stamp()
					if test == "ahead" {
						current.revision++
					}
					r.coldImages.installed(ws, current)
				case "evicted":
					r.forgetColdImage(ws)
				}
				before := ResidentImageStatsForTesting()
				held := r.coldImages.bytes
				for range 2 {
					got := reader(newer).sessionSnapshotImage(ctx, ws, newer.Stamp(), installed, true)
					if got == nil || got.sessionStamp != (copyStamp{}) || got.data.Projects[0].Name != name || got.data.Projects[1].ID != "stable" {
						t.Fatal("expected the snapshot edit in a request-local image")
					}
					if test == "crossing" && (got.bytes <= coldDecodeCacheBudget()/2 || got.bytes > coldDecodeCacheBudget()) {
						t.Fatal("expected the patch to cross only the shared limit")
					}
				}
				if d := residentVerdictDelta(before); d["refusals"] != 0 || d["oversizeSkips"] != 0 || installed.refused != (sessionPatchRefusal{}) || r.coldImages.bytes != held {
					t.Errorf("local work changed cache or size verdicts: %v", d)
				}
				checkWork(2, 2, 0)
				if test == "crossing" {
					setBudget(2 * (installed.bytes + residentImageIncrementalBytes))
					if got := reader(newer).sessionSnapshotImage(ctx, ws, newer.Stamp(), installed, true); got == nil || got.sessionStamp != newer.Stamp() {
						t.Fatal("expected a shared patch with room in the cache")
					}
					checkWork(3, 3, 0)
				}
				return
			case "work":
				newer := fork(2, strings.Repeat("n", 16<<10))
				r.work = newMetadataWorkBudget(1024)
				before := ResidentImageStatsForTesting()
				for range 2 {
					if reader(newer).sessionSnapshotImage(ctx, ws, newer.Stamp(), installed, true) != nil {
						t.Fatal("accepted an image above the work budget")
					}
				}
				checkWork(0, 0, 0)
				if d := residentVerdictDelta(before); d["refusals"] != 1 || d["oversizeSkips"] != 1 {
					t.Errorf("want one refusal and one remembered decision: %v", d)
				}
				return
			case "short":
				req := residentImageRequest{source: base, scope: residentImageAuthenticatedBootstrap}
				previous := &coldDecodedImage{}
				before := ResidentImageStatsForTesting()
				if got, err := r.residentImageFrom(ctx, ws, req, previous, false); err != nil || got != installed {
					t.Errorf("expected the current image before checking previous fields: %v", err)
				}
				req.source = fork(2, "new")
				if got, err := r.residentImageFrom(ctx, ws, req, previous, false); err != nil || got != nil {
					t.Errorf("expected bounded projection for missing fields: %v", err)
				}
				if d := residentVerdictDelta(before); d["hits"] != 1 || d["refusals"] != 0 {
					t.Errorf("unexpected lookup counts: %v", d)
				}
				checkWork(0, 0, 0)
				return
			case "busy", "busyLarge":
				newer := fork(2, "new")
				unlock, err := r.residentBuilds.lockContext(ctx, ws)
				if err != nil {
					t.Fatal(err)
				}
				defer unlock()
				local := reader(newer).sessionSnapshotImage(ctx, ws, newer.Stamp(), installed, true)
				if local == nil || local.data.Projects[0].Name != "new" || local.sessionStamp != (copyStamp{}) || r.coldImages.bytes != installed.bytes || installed.refused != (sessionPatchRefusal{}) {
					t.Error("expected a request-local session patch while the slot was occupied")
				}
				checkWork(1, 1, 0)
				if test == "busyLarge" {
					i, _, _ := metadataLogicalField("projects")
					if installed.fields[i].bytes <= residentImageIncrementalBytes || local == nil || local.data.Projects[1].Summary != data.Projects[1].Summary {
						t.Fatal("expected the large unchanged project to be reused")
					}
					return
				}
				beforeWork = ColdDecodeCacheStatsForTesting()
				before := ResidentImageStatsForTesting()
				req := residentImageRequest{source: newer, scope: residentImageAuthenticatedBootstrap}
				got, err := r.residentImageFrom(ctx, ws, req, installed, false)
				if err != nil || got == nil || len(got.data.Projects) != 2 || got.data.Projects[0].Name != "new" || got.data.Projects[1].ID != "stable" {
					t.Errorf("expected the ordinary read to patch its snapshot: %v", err)
				}
				if d := residentVerdictDelta(before); d["builds"] != 1 || d["incrementalBuilds"] != 1 || d["refusals"] != 0 {
					t.Errorf("unexpected ordinary patch counts: %v", d)
				}
				checkWork(1, 1, 0)
				return
			case "keyed", "containers":
				newer := fork(2, "new")
				req := residentImageRequest{source: newer, scope: residentImageAuthenticatedBootstrap}
				if test == "containers" {
					if reader(newer).sessionSnapshotImage(ctx, ws, newer.Stamp(), installed, true) != nil {
						t.Error("accepted a patch with more than 1 MiB of project slots")
					}
				} else {
					if got, err := r.residentImageFrom(ctx, ws, req, installed, false); err != nil || got != nil {
						t.Errorf("unexpected keyed patch: image=%t err=%v", got != nil, err)
					}
				}
				checkWork(0, 0, 0)
				return
			case "budget", "cold":
				if test == "budget" {
					setBudget(installed.bytes * 3 / 2)
					installed, hit = reader(base).sessionImageCandidate(ctx, ws)
					if !hit {
						t.Fatal("expected a warm base above half the budget")
					}
				}
				newer := fork(2, "new")
				got := reader(newer).sessionSnapshotImage(ctx, ws, newer.Stamp(), installed, hit)
				if got == nil || got.data.Projects[0].Name != "new" || got.sessionStamp.workspaceID != "" {
					t.Fatal("expected an uncached snapshot patch")
				}
				if r.cachedImage(coldDecodeCacheKey{workspace: ws, stripped: true}) != installed || r.coldImages.bytes != installed.bytes || r.coldImages.bytes > coldDecodeCacheBudget() {
					t.Error("snapshot patch changed the installed cache")
				}
				checkWork(1, 1, 0)
				return
			}
			name := "new"
			if test == "growth" {
				name = strings.Repeat("n", 2<<20)
			}
			newer := fork(3, name)
			image := reader(newer).sessionSnapshotImage(ctx, ws, newer.Stamp(), installed, true)
			if test == "growth" {
				if image != nil || r.cachedImage(coldDecodeCacheKey{workspace: ws, stripped: true}) != installed || r.coldImages.bytes > coldDecodeCacheBudget() {
					t.Fatal("expected bounded fallback with the installed image retained")
				}
				return
			}
			if image == nil || image.data.Projects[0].Name != name || image.data.Projects[1].Summary != data.Projects[1].Summary {
				t.Fatal("small edit did not reuse the unchanged records")
			}
			if test == "expiry" {
				cache := &r.coldImages
				image.usedMu.Lock()
				image.used = time.Time{}
				image.usedMu.Unlock()
				if got, _ := reader(base).sessionImageCandidate(ctx, ws); got != image {
					t.Fatal("missing session candidate")
				}
				if !image.lastUsed().IsZero() {
					t.Error("candidate lookup changed recency before the SQL match")
				}
				r.work = newMetadataWorkBudget(4 << 20)
				if err := base.Retain(); err != nil {
					t.Fatal(err)
				}
				read := reader(base)
				read.sessionImageHit = true
				defer read.Close()
				if err := read.useResidentImage(ctx, image); err != nil || image.lastUsed().IsZero() {
					t.Fatalf("matched session did not refresh recency: %v", err)
				}
				if old := store.swapLogicalCandidate(ws, newer, base, nil, swapExact); old != base {
					t.Fatal("did not install the session revision")
				}
				if r.cachedImage(coldDecodeCacheKey{workspace: ws, stripped: true, session: true}) != nil || cache.bytes != installed.bytes {
					t.Error("caught-up workspace retained a session charge")
				}
				checkWork(1, 1, 1)
				return
			}
			if test == "reuse" {
				i, _, _ := metadataLogicalField("projects")
				f := image.fields[i]
				if f.ordinals != nil {
					t.Error("session patch retained a project index")
				}
				// Rebuilding the same containers needs scratch space only during the build.
				patch := coldPatchBytes{work: residentImageIncrementalBytes, space: f.bytes}
				if err := patch.field(ctx, newer.fields[i], f, true); err != nil || patch.space != 0 {
					t.Errorf("expected exactly the retained project charge, remaining %d: %v", patch.space, err)
				}
				checkWork(1, 1, 0)
			}
			if test != "order" {
				return
			}
			if r.cachedImage(coldDecodeCacheKey{workspace: ws, stripped: true}) != installed || r.coldImages.bytes != installed.bytes+image.bytes {
				t.Error("installed and session images must share the cache budget")
			}
			older := fork(2, "old")
			before := ResidentImageStatsForTesting()
			reader(older).sessionSnapshotImage(ctx, ws, older.Stamp(), image, true)
			if residentVerdictDelta(before)["builds"] != 0 {
				t.Error("patched a newer session image backwards")
			}
			// A late snapshot can patch the installed base for its own use.
			local := reader(older).sessionSnapshotImage(ctx, ws, older.Stamp(), installed, true)
			if local == nil || local.data.Projects[0].Name != "old" || local.sessionStamp != (copyStamp{}) || installed.refused != (sessionPatchRefusal{}) {
				t.Fatal("expected the older snapshot without a shared patch")
			}
			checkWork(2, 2, 0)
			late := &coldDecodedImage{sessionStamp: older.Stamp(), bytes: image.bytes}
			r.cacheColdImage(coldDecodeCacheKey{workspace: ws, stripped: true, session: true}, late, coldDecodeCacheBudget(), installed)
			if got, _ := reader(base).sessionImageCandidate(ctx, ws); got != image {
				t.Error("late session displaced the newer revision")
			}
		})
	}
}

func TestBootstrapSessionImageEviction(t *testing.T) {
	const budget = 100
	full := coldDecodeCacheKey{workspace: "a"}
	paged := coldDecodeCacheKey{workspace: "a", stripped: true}
	other := coldDecodeCacheKey{workspace: "b"}
	session := coldDecodeCacheKey{workspace: "a", stripped: true, session: true}
	for _, test := range []string{"stale", "room", "base", "replace", "remove"} {
		t.Run(test, func(t *testing.T) {
			r := &metadataResidency{}
			defer r.closeColdImages()
			now := time.Now()
			put := func(key coldDecodeCacheKey, revision, size int64, age time.Duration) *coldDecodedImage {
				stamp := copyStamp{workspaceID: key.workspace, revision: revision}
				image := &coldDecodedImage{installedStamp: stamp, bytes: size, used: now.Add(-age)}
				r.cacheColdImage(key, image, budget, nil)
				return image
			}
			size := int64(70)
			if test == "room" {
				size = 85
			}
			put(full, 1, size, 2*time.Second)
			r.coldImages.installed("a", copyStamp{workspaceID: "a", revision: 2})
			base := put(paged, 2, 10, time.Second)
			switch test {
			case "replace", "remove":
				if test == "replace" {
					r.coldImages.installed("a", copyStamp{workspaceID: "new", revision: 1})
				} else {
					store := &SQLiteStore{metadataResidency: r}
					store.forgetCatalogWorkspaceLocked("a", nil, "")
				}
				if r.cachedImage(full) != nil || r.cachedImage(paged) != nil || r.coldImages.bytes != 0 {
					t.Error("retained images for the prior workspace")
				}
				return
			case "base":
				// The patch base is oldest. Only the other entry can go.
				r.forgetColdImage("a")
				base = put(paged, 2, 10, time.Second)
				put(other, 1, 90, 0)
			case "stale":
				put(other, 1, 20, 0)
			}
			before := ColdDecodeCacheStatsForTesting()
			patch := &coldDecodedImage{sessionStamp: copyStamp{workspaceID: "a", revision: 3}, bytes: 10, used: now}
			r.cacheColdImage(session, patch, budget, base)
			if r.cachedImage(session) != patch || r.cachedImage(paged) != base || r.cachedImage(full) != nil ||
				(r.cachedImage(other) != nil) != (test == "stale") || r.coldImages.bytes > budget {
				t.Error("expected the patch and its base to survive ordinary LRU eviction")
			}
			if n := ColdDecodeCacheStatsForTesting()["evictions"] - before["evictions"]; n != 1 {
				t.Errorf("got %d evictions, want one", n)
			}
		})
	}
}

func TestBootstrapSessionImageContentData(t *testing.T) {
	ctx := t.Context()
	builder, err := newMetadataLogicalBuilder(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer builder.Close()
	store := &SQLiteStore{}
	defer metadataLogicalSpoolCounting.Store(metadataLogicalSpoolCounting.Load())
	counts := CountMetadataReadsForTesting()
	for _, raw := range []string{"null", "{}", "{ }", `{ "doc":[{"text":"` + strings.Repeat("x", 2<<20) + `"}]}`} {
		node, err := builder.writeCheckpointJSON(store, func(out io.Writer) error {
			_, err := io.WriteString(out, raw)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		want := domain.Bootstrap{Documents: []domain.Document{{}}}
		if err := json.Unmarshal([]byte(raw), &want.Documents[0].ContentData); err != nil {
			t.Fatal(err)
		}
		if err := PagedIssueBootstrapBodies(ctx, &want, nil); err != nil {
			t.Fatal(err)
		}
		got := domain.Bootstrap{Documents: []domain.Document{{}}}
		body := omittedResourceBody{textField: "Content"}
		before := counts()
		if err := body.note(ctx, "ContentData", node); err != nil {
			t.Fatal(err)
		}
		if err := body.mark(ctx, reflect.ValueOf(&got.Documents[0]).Elem()); err != nil {
			t.Fatal(err)
		}
		if n := counts().SpoolBytes - before.SpoolBytes; n > 256 {
			t.Errorf("read %d bytes for the omission marker, want at most one scanner buffer", n)
		}
		if !bytes.Equal(bootstrapProjectionReadEncode(t, got), bootstrapProjectionReadEncode(t, want)) {
			t.Errorf("omission changed for %d bytes of content data", len(raw))
		}
	}
}

func TestBootstrapSessionImageFieldGrowth(t *testing.T) {
	for _, tc := range []struct{ prior, size, want int64 }{
		{100, 90, 500}, {100, 100, 500}, {100, 110, 580}, {0, 110, 900},
	} {
		before := coldDecodedField{keyed: tc.prior > 0, key: coldFrameKey{size: tc.prior}, bytes: 500}
		node := metadataLogicalNode{typ: reflect.TypeFor[map[string]string](), size: tc.size, cost: 900}
		patch := coldPatchBytes{work: tc.want, space: tc.want}
		if err := patch.field(t.Context(), node, before, false); err != nil || patch.work != 0 || patch.space != 0 {
			t.Errorf("frame %d to %d, expected %d bytes, remaining %+v: %v", tc.prior, tc.size, tc.want, patch, err)
		}
	}
}

func TestBootstrapSessionImageContentDataPrefix(t *testing.T) {
	builder, err := newMetadataLogicalBuilder(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer builder.Close()
	for _, tc := range []struct {
		raw  string
		want error
	}{
		{"", io.ErrUnexpectedEOF}, {"{", io.ErrUnexpectedEOF}, {"{ ", io.ErrUnexpectedEOF},
		{"nu", io.ErrUnexpectedEOF}, {"none", errMetadataCollectionJSON}, {"nullx", errMetadataCollectionJSON},
		{`["a"]`, errMetadataCollectionJSON}, {` {"a":1}`, errMetadataCollectionJSON},
		{"123", errMetadataCollectionJSON}, {`"a"`, errMetadataCollectionJSON},
		{"{x}", errMetadataCollectionJSON}, {"{ 1}", errMetadataCollectionJSON},
	} {
		part := legacySessionJSONPart{strings.NewReader(tc.raw), 0, int64(len(tc.raw))}
		node, err := builder.writeGenericJSONPart(reflect.TypeFor[map[string]any](), part, 512)
		if err != nil {
			t.Fatal(err)
		}
		body := omittedResourceBody{textField: "Content"}
		if err := body.note(t.Context(), "ContentData", node); err != tc.want || body.present {
			t.Errorf("input %q: present=%t err=%v, want %v", tc.raw, body.present, err, tc.want)
		}
	}
}
