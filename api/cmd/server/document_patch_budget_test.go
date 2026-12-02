package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// documentPatchCost is what one document PATCH cost through the API.
type documentPatchCost struct {
	statements int
	elapsed    time.Duration
	reads      store.MetadataReadCounts
	imageBuilt int64
	// resident is the edits the resident document write made, fallbacks
	// those it left to the scoped writer.
	resident, fallbacks int64
}

// documentPatchBudgetSizes are the workspace sizes the budget compares
// (FLOW_DOCUMENT_PATCH_BUDGET_SIZES overrides them, for example "1,400").
func documentPatchBudgetSizes(t *testing.T) []int {
	t.Helper()
	value := os.Getenv("FLOW_DOCUMENT_PATCH_BUDGET_SIZES")
	if value == "" {
		return []int{1, 400, 2000}
	}
	var sizes []int
	for _, part := range strings.Split(value, ",") {
		size, err := strconv.Atoi(strings.TrimSpace(part))
		if err != nil || size < 1 {
			t.Fatalf("FLOW_DOCUMENT_PATCH_BUDGET_SIZES: %q", value)
		}
		sizes = append(sizes, size)
	}
	return sizes
}

func documentPatchResidentStats() (made, fallbacks int64) {
	for key, value := range store.ResidentWriteStatsForTesting() {
		if key == "made" {
			made = value
		} else if strings.HasPrefix(key, "fallback:") {
			fallbacks += value
		}
	}
	return made, fallbacks
}

// TestScaleDocumentPatchHTTPBudget saves a team document's body, renames it,
// links it to a project and unlinks it through the authenticated API, with
// bounded metadata on and off, in workspaces holding 1, 400 and 2,000
// projects with 300-point progress and scope histories. Before each PATCH the
// decoded image of the workspace is dropped, as it is for a generation
// another write installed: each PATCH issues the same SQL statements, decodes
// no more metadata and takes about the same time at every size, and no PATCH
// builds the image (it reads the document's and the linked project's rows).
// Before, a PATCH waited up to 2 s for the image of the whole generation to
// decode, then wrote through the scoped writer (about 10 s with a few
// thousand projects in production, #284).
func TestScaleDocumentPatchHTTPBudget(t *testing.T) {
	for _, bounded := range []string{"on", "off"} {
		t.Run("bounded-"+bounded, func(t *testing.T) {
			testDocumentPatchHTTPBudget(t, bounded == "on")
		})
	}
}

func testDocumentPatchHTTPBudget(t *testing.T, bounded bool) {
	for _, name := range []string{"FLOW_RECORD_HYDRATION", "FLOW_RECORD_JOURNAL", "FLOW_SYNC_V2", "FLOW_INDEXED_READS", "FLOW_SYNC_MANIFEST", "FLOW_METADATA_CATALOG"} {
		t.Setenv(name, "on")
	}
	// The budget measures the production path, not the reference run the
	// tests otherwise make of every resident write.
	t.Cleanup(store.SetResidentWriteVerifyForTesting(false))
	counts := store.CountMetadataReadsForTesting()
	steps := []string{"body save", "title edit", "project link", "project unlink"}
	measure := func(t *testing.T, size int) map[string]documentPatchCost {
		t.Setenv("FLOW_BOUNDED_METADATA", "off")
		db := newScaleDatabase(t)
		team := ""
		at := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
		for start := 0; start < size; start += 100 {
			if err := db.repo.MutateWorkspace(t.Context(), db.key, "seed.projects", "", nil, func(data *domain.Bootstrap) error {
				team = data.Teams[0].ID
				for index := start; index < min(size, start+100); index++ {
					id := fmt.Sprintf("patch-project-%05d", index)
					history := make([]domain.ProjectProgressHistoryPoint, 300)
					for point := range history {
						history[point] = domain.ProjectProgressHistoryPoint{Date: at.AddDate(0, 0, point), Value: float64(point)}
					}
					data.Projects = append(data.Projects, domain.Project{ID: id, Name: "Project " + id, Description: strings.Repeat("Unrelated description. ", 40),
						TeamIDs: []string{team}, Status: data.ProjectStatuses[0], ProgressHistory: history, ScopeHistory: history,
						Resources: []domain.ProjectResource{{ID: id + "-link", ProjectID: id, Type: "link", Title: "Link", URL: "https://example.com/" + id, PinnedTeamIDs: []string{}}}})
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
		target := "patch-project-00000"
		t.Setenv("FLOW_BOUNDED_METADATA", map[bool]string{true: "on", false: "off"}[bounded])
		db.reopen(t)
		if db.repo.BoundedMetadataEnabled() != bounded {
			t.Fatalf("bounded metadata is %v", db.repo.BoundedMetadataEnabled())
		}
		handler := db.handler(t, true)
		call := func(method, path string, input any, output any) documentPatchCost {
			t.Helper()
			var body []byte
			if input != nil {
				body, _ = json.Marshal(input)
			}
			r := httptest.NewRequest(method, path, bytes.NewReader(body))
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("X-Workspace-Key", db.key)
			var cost documentPatchCost
			r = r.WithContext(store.WithSQLStatementObserver(r.Context(), func(string) { cost.statements++ }))
			w := httptest.NewRecorder()
			reads, images := counts(), store.ResidentImageStatsForTesting()["builds"]
			made, fallbacks := documentPatchResidentStats()
			began := time.Now()
			handler.ServeHTTP(w, r)
			cost.elapsed = time.Since(began)
			after := counts()
			cost.reads = store.MetadataReadCounts{SpoolReads: after.SpoolReads - reads.SpoolReads, SpoolBytes: after.SpoolBytes - reads.SpoolBytes, DecodedBytes: after.DecodedBytes - reads.DecodedBytes}
			cost.imageBuilt = store.ResidentImageStatsForTesting()["builds"] - images
			madeAfter, fallbacksAfter := documentPatchResidentStats()
			cost.resident, cost.fallbacks = madeAfter-made, fallbacksAfter-fallbacks
			if w.Code/100 != 2 {
				t.Fatalf("%s %s: status %d: %.300s", method, path, w.Code, w.Body.String())
			}
			if output != nil {
				if err := json.Unmarshal(w.Body.Bytes(), output); err != nil {
					t.Fatal(err)
				}
			}
			return cost
		}
		rich := func(text string) map[string]any {
			return map[string]any{"type": "doc", "content": []any{map[string]any{"type": "paragraph", "content": []any{map[string]any{"type": "text", "text": text}}}}}
		}
		patches := func(round int) []map[string]any {
			body := fmt.Sprintf("Saved body %d", round)
			return []map[string]any{
				{"content": body, "contentData": rich(body)},
				{"title": fmt.Sprintf("Renamed %d", round)},
				{"projectIds": []string{target}},
				{"projectIds": []string{}},
			}
		}
		// A document created and edited first warms every PATCH shape.
		var warm, document domain.Document
		call(http.MethodPost, "/api/documents", map[string]any{"title": "Warm", "teamIds": []string{team}}, &warm)
		for _, patch := range patches(0) {
			call(http.MethodPatch, "/api/documents/"+warm.ID, patch, nil)
		}
		call(http.MethodPost, "/api/documents", map[string]any{"title": "Measured", "teamIds": []string{team}}, &document)
		costs := map[string]documentPatchCost{}
		for index, patch := range patches(1) {
			// The generation's image is not decoded, as after another
			// server's write or a reload.
			db.repo.ForgetResidentImageForTesting(db.key)
			var saved domain.Document
			costs[steps[index]] = call(http.MethodPatch, "/api/documents/"+document.ID, patch, &saved)
			switch steps[index] {
			case "body save":
				if saved.Content != "Saved body 1" {
					t.Fatalf("the body save answered %q", saved.Content)
				}
			case "title edit":
				if saved.Title != "Renamed 1" {
					t.Fatalf("the title edit answered %q", saved.Title)
				}
			case "project link":
				if !slices.Equal(saved.ProjectIDs, []string{target}) {
					t.Fatalf("the link answered %v", saved.ProjectIDs)
				}
			case "project unlink":
				if len(saved.ProjectIDs) != 0 {
					t.Fatalf("the unlink answered %v", saved.ProjectIDs)
				}
			}
		}
		var project domain.Project
		call(http.MethodGet, "/api/projects/"+target, nil, &project)
		if slices.ContainsFunc(project.Resources, func(resource domain.ProjectResource) bool { return resource.ID == document.ID }) {
			t.Fatal("the unlinked document is still a resource of its project")
		}
		return costs
	}
	sizes := documentPatchBudgetSizes(t)
	results := make([]map[string]documentPatchCost, len(sizes))
	for index, size := range sizes {
		// Each size's database is released before the next one is seeded.
		t.Run(fmt.Sprintf("%d-projects", size), func(t *testing.T) { results[index] = measure(t, size) })
	}
	if t.Failed() {
		return
	}
	for _, step := range steps {
		var line strings.Builder
		for index, size := range sizes {
			cost := results[index][step]
			fmt.Fprintf(&line, " | %d projects: SQL %d, %s, spool %d reads %d bytes, decoded %d bytes, image builds %d, resident %d, fallbacks %d",
				size, cost.statements, cost.elapsed.Round(time.Millisecond), cost.reads.SpoolReads, cost.reads.SpoolBytes, cost.reads.DecodedBytes, cost.imageBuilt, cost.resident, cost.fallbacks)
		}
		t.Logf("%s%s", step, line.String())
		small := results[0][step]
		for index := range sizes {
			cost := results[index][step]
			if bounded && (cost.resident != 1 || cost.fallbacks != 0) {
				t.Errorf("%s with %d projects: resident writes %d, fallbacks %d", step, sizes[index], cost.resident, cost.fallbacks)
			}
			if cost.imageBuilt != 0 {
				t.Errorf("%s built the workspace image %d times with %d projects", step, cost.imageBuilt, sizes[index])
			}
			if index == 0 {
				continue
			}
			if cost.statements != small.statements {
				t.Errorf("%s issued %d SQL statements with %d projects, %d with %d", step, cost.statements, sizes[index], small.statements, sizes[0])
			}
			// The unrelated projects are walked by their frame headers and
			// IDs; their records (descriptions, histories) are never decoded.
			if cost.reads.DecodedBytes > small.reads.DecodedBytes+16<<10 {
				t.Errorf("%s decoded %d bytes with %d projects, %d with %d", step, cost.reads.DecodedBytes, sizes[index], small.reads.DecodedBytes, sizes[0])
			}
			if limit := 3*small.elapsed + 300*time.Millisecond; cost.elapsed > limit {
				t.Errorf("%s took %s with %d projects, %s with %d", step, cost.elapsed, sizes[index], small.elapsed, sizes[0])
			}
		}
	}
}
