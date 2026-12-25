package store

import (
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/telemetry"
)

// residentStrippedRows is what the paged bootstrap sends of each project and
// document row's body: its marker and preview.
func residentStrippedRows(t *testing.T, data domain.Bootstrap) string {
	t.Helper()
	if err := PagedIssueBootstrapBodies(t.Context(), &data, nil); err != nil {
		t.Fatal(err)
	}
	type row struct {
		ID, Name, Body, Preview string
		Omitted                 bool
		Revisions               int
	}
	var rows []row
	for _, project := range data.Projects {
		rows = append(rows, row{project.ID, project.Name, project.Description, project.DescriptionPreview, project.DescriptionOmitted, len(project.DescriptionRevisions)})
	}
	for _, document := range data.Documents {
		rows = append(rows, row{document.ID, document.Title, document.Content, document.ContentPreview, document.ContentOmitted, len(document.Revisions)})
	}
	encoded, err := json.Marshal(rows)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

// When the complete bootstrap image does not fit the cache budget, a paged
// bootstrap (which sends no project descriptions or document bodies) is served
// from an image whose projects and documents leave the bodies out, and sends
// what the complete image and the bounded projection send. Readers that need
// the bodies never take that image.
func TestResidentStrippedBootstrapImage(t *testing.T) {
	SetResidentImageWaitCapForTesting(t, time.Minute)
	f, view, workspace := residentVerdictFixture(t, true)
	user := f.data.Viewer.ID
	residentVerdictWrite(t, view, workspace, func(data *domain.Bootstrap) {
		for i := range 16 {
			data.Documents = append(data.Documents, domain.Document{
				ID: fmt.Sprintf("stripped-document-%02d", i), Title: fmt.Sprintf("Document %d", i), Content: "é" + strings.Repeat("d", 24<<10),
				Creator: data.Viewer, CreatedAt: time.Unix(1700000000, 0).UTC(), UpdatedAt: time.Unix(1700000000, 0).UTC(),
			})
		}
		data.Projects[0].Summary = "A summary keeps the preview empty"
	})
	read := func(label, budget string, omits bool) (residentVerdictRead, string, map[string]int64) {
		t.Helper()
		t.Setenv("FLOW_COLD_DECODE_CACHE_BYTES", budget)
		before := ResidentImageStatsForTesting()
		ctx, trace := telemetry.WithBootstrapImage(WithResidentBootstrap(t.Context()))
		if omits {
			ctx = WithPagedBootstrapBodiesOmitted(ctx)
		}
		bootstrap, err := view.BeginIssueBootstrapRead(ctx, workspace, user, nil)
		if err != nil {
			t.Fatalf("%s: %v", label, err)
		}
		got := residentVerdictRead{resident: bootstrap.Resident(), sample: trace.Sample()}
		rows := residentStrippedRows(t, bootstrap.Data)
		bootstrap.Close()
		if used := view.MetadataWorkUsedForTesting(); used != 0 {
			t.Fatalf("%s: bootstrap retained %d bytes of work", label, used)
		}
		t.Logf("%s: resident=%v %s", label, got.resident, got.sample.ServerTiming())
		return got, rows, residentVerdictDelta(before)
	}
	small := strconv.Itoa(1 << 20)
	bounded := func() string {
		_, rows, _ := read("bounded", "0", true)
		return rows
	}()
	if !strings.Contains(bounded, `"Omitted":true`) {
		t.Fatal("fixture has no omitted bodies")
	}

	// A reader that needs the bodies refuses the complete image and stays
	// bounded; the stripped image is not offered to it.
	// (Its bounded rows hold body tokens, which only the read can stream.)
	got, _, delta := read("complete oversize", small, false)
	if got.resident || delta["refusals"] != 1 {
		t.Fatalf("complete oversize: resident=%v %v", got.resident, delta)
	}
	var rows string
	// A paged reader builds only the stripped image.
	got, rows, delta = read("stripped build", small, true)
	if !got.resident || delta["builds"] != 1 || got.sample.BuildScope != "bootstrap_stripped" || got.sample.ImageBytes > 1<<20 {
		t.Fatalf("stripped build: resident=%v %v %+v", got.resident, delta, got.sample)
	}
	if rows != bounded {
		t.Fatalf("stripped image rows differ\nbounded=%s\nstripped=%s", bounded, rows)
	}
	got, rows, delta = read("stripped hit", small, true)
	if !got.resident || delta["builds"] != 0 || got.sample.Lookup != "hit" || rows != bounded {
		t.Fatalf("stripped hit: resident=%v %v %+v", got.resident, delta, got.sample)
	}
	// Readers that need complete values do not take the stripped image.
	got, _, delta = read("complete after stripped", small, false)
	if got.resident || delta["builds"] != 0 {
		t.Fatalf("complete reader took the stripped image: resident=%v %v", got.resident, delta)
	}
	if cached, err := view.ResidentImageCheckForTesting(WithResidentBootstrap(t.Context()), workspace); err != nil || cached {
		t.Fatalf("a complete bootstrap check matched the stripped image: cached=%v err=%v", cached, err)
	}
	if image := view.metadataResidency.cachedImage(coldDecodeCacheKey{workspace: workspace, stripped: true}); image == nil {
		t.Fatal("no stripped image cached")
	} else {
		index, _, _ := metadataLogicalField("projects")
		source, err := view.retainMetadataLogicalSource(metadataLogicalUnpinnedContext(t.Context()), workspace)
		if err != nil {
			t.Fatal(err)
		}
		if image.matchingField("projects", source.fields[index]) != nil {
			source.Release()
			t.Fatal("a point reader matched a stripped field")
		}
		source.Release()
	}

	// A write outside the bootstrap keeps the stripped image.
	residentVerdictWrite(t, view, workspace, residentVerdictUpdates)
	if got, rows, delta = read("omitted write", small, true); !got.resident || delta["builds"] != 0 || rows != bounded {
		t.Fatalf("omitted write: resident=%v %v", got.resident, delta)
	}
	// A project write rebuilds it from the previous stripped records.
	residentVerdictWrite(t, view, workspace, func(data *domain.Bootstrap) { data.Projects[1].Name = "Renamed project" })
	cache := ColdDecodeCacheStatsForTesting()
	got, rows, delta = read("project write", small, true)
	reused := ColdDecodeCacheStatsForTesting()["elementReuses"] - cache["elementReuses"]
	if !got.resident || delta["builds"] != 1 || got.sample.BuildScope != "bootstrap_stripped" || !strings.Contains(rows, "Renamed project") || reused == 0 {
		t.Fatalf("project write: resident=%v %v reused=%d", got.resident, delta, reused)
	}
	if want := func() string { _, rows, _ := read("bounded after write", "0", true); return rows }(); rows != want {
		t.Fatalf("stripped rebuild differs from the bounded projection\nbounded=%s\nstripped=%s", want, rows)
	}
	// A paged reader builds the stripped image even when the complete image
	// would fit, since its response omits project and document bodies.
	view.ForgetResidentImageForTesting(workspace)
	got, complete, _ := read("stripped fits", strconv.Itoa(64<<20), true)
	if !got.resident || got.sample.BuildScope != "bootstrap_stripped" || complete != rows {
		t.Fatalf("stripped image: resident=%v %+v", got.resident, got.sample)
	}
	// Like the complete bootstrap image, the stripped one decodes only the
	// bootstrap projection's collections; the acceptance evidence counts its
	// builds as bootstrap builds, not full workspace decodes.
	image := view.metadataResidency.cachedImage(coldDecodeCacheKey{workspace: workspace, stripped: true})
	if image == nil {
		t.Fatal("no stripped image cached")
	}
	source, err := view.retainMetadataLogicalSource(metadataLogicalUnpinnedContext(t.Context()), workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Release()
	var decoded, outside []string
	index := 0
	if err := source.VisitFields(t.Context(), func(name string, _ metadataLogicalNode) error {
		defer func() { index++ }()
		if index < len(image.fields) && image.fields[index].value.IsValid() {
			decoded = append(decoded, name)
			if name != "workspace" && !slices.Contains(residentBootstrapFields, name) {
				outside = append(outside, name)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(outside) != 0 || index <= len(decoded) {
		t.Fatalf("stripped image decoded %d of %d fields, outside the bootstrap projection: %v", len(decoded), index, outside)
	}
}
