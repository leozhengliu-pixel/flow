package store

import (
	"bytes"
	"context"
	"strconv"
	"strings"
	"testing"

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

func TestBootstrapSessionImagePatch(t *testing.T) {
	ctx := WithPagedBootstrapBodiesOmitted(t.Context())
	const ws = "bootstrap"
	for _, test := range []string{"order", "budget", "growth", "reuse", "behind", "unknown"} {
		t.Run(test, func(t *testing.T) {
			data := domain.Bootstrap{Projects: []domain.Project{{ID: "edit"}, {ID: "stable"}}}
			stamp := copyStamp{workspaceID: ws, revision: 1}
			if test == "reuse" {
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
			installed, err := reader(base).findResidentImage(ctx, ws)
			if err != nil || installed == nil {
				t.Fatalf("installed image: %v", err)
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
			if test == "budget" {
				t.Setenv("FLOW_COLD_DECODE_CACHE_BYTES", strconv.FormatInt(installed.bytes*3/2, 10))
			}
			name := "new"
			if test == "growth" {
				name = strings.Repeat("n", 2<<20)
			}
			newer := fork(3, name)
			image := reader(newer).sessionSnapshotImage(ctx, ws, newer.Stamp(), installed, true)
			if test == "budget" || test == "growth" {
				if image != nil || r.cachedImage(coldDecodeCacheKey{workspace: ws, stripped: true}) != installed || r.coldImages.bytes > coldDecodeCacheBudget() {
					t.Fatal("expected bounded fallback with the installed image retained")
				}
				return
			}
			if image == nil || image.data.Projects[0].Name != name || image.data.Projects[1].Summary != data.Projects[1].Summary {
				t.Fatal("small edit did not reuse the unchanged records")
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
			// Finish the older request with the candidate it took before
			// revision 3 was cached, including the final publication check.
			if _, err := r.residentImageFrom(ctx, ws, reader(older).residentImageRequest(), installed, true); err != nil {
				t.Fatal(err)
			}
			if got, _ := reader(base).sessionImageCandidate(ctx, ws); got != image {
				t.Error("late session displaced the newer revision")
			}
		})
	}
}
