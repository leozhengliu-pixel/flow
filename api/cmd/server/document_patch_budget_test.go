package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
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

type documentPatchBudgetWorkspace struct {
	key, team, project string
}

func TestDocumentPatchDefersSessionActivity(t *testing.T) {
	database := newScaleDatabase(t)
	handler := database.handler(t, true)
	call := func(ctx context.Context, method, path, input string, want int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(input))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s returned %d, want %d: %.300s", method, path, w.Code, want, w.Body.String())
		}
		return w
	}
	created := call(t.Context(), http.MethodPost, "/api/documents", `{"title":"Activity test"}`, http.StatusCreated)
	var document domain.Document
	if err := json.Unmarshal(created.Body.Bytes(), &document); err != nil || document.ID == "" {
		t.Fatalf("document creation returned no ID: %v", err)
	}
	lastSeen := func() string {
		rows := database.query(t, `SELECT last_seen_at FROM auth_sessions WHERE user_id=?`, database.users[0].ID)
		defer rows.Close()
		var seen string
		if !rows.Next() {
			t.Fatalf("no session for document editor: %v", rows.Err())
		}
		if err := rows.Scan(&seen); err != nil {
			t.Fatal(err)
		}
		return seen
	}
	before := lastSeen()
	t.Setenv("FLOW_SESSION_TOUCH_INTERVAL", "0")
	var touches atomic.Int32
	ctx := store.WithSQLStatementObserver(t.Context(), func(statement string) {
		if strings.HasPrefix(statement, "UPDATE auth_sessions SET last_seen_at=") {
			touches.Add(1)
		}
	})
	call(ctx, http.MethodPatch, "/api/documents/"+document.ID, `{"title":"Edited"}`, http.StatusOK)
	if got := touches.Load(); got != 0 {
		t.Fatalf("document PATCH issued %d session activity writes", got)
	}
	waitForCondition(t, func() bool { return lastSeen() != before })
}

// TestScaleDocumentPatchHTTPBudget saves a team document's body, renames it,
// links it to a project and unlinks it through the authenticated API, with
// bounded metadata on and off, in workspaces holding 1, 400 and 2,000
// projects with 300-point progress and scope histories. Before each PATCH the
// decoded image of the workspace is dropped, as it is for a generation
// another write installed: each PATCH issues the same SQL statements, reads
// and decodes no more metadata and takes about the same time at every size.
// No PATCH builds the image (it reads the document's and linked project's rows).
// Before, a PATCH waited up to 2 s for the image of the whole generation to
// decode, then wrote through the scoped writer (about 10 s with a few
// thousand projects in production, #284).
func TestScaleDocumentPatchHTTPBudget(t *testing.T) {
	for _, name := range []string{"FLOW_RECORD_HYDRATION", "FLOW_RECORD_JOURNAL", "FLOW_METADATA_CATALOG"} {
		t.Setenv(name, "on")
	}
	// The budget measures the production path, not the reference run the
	// tests otherwise make of every resident write.

	config := httpAllocationDatabaseFixtureScaleDatabaseConfig(t)
	open := func(mode string) *store.SQLiteStore {
		t.Setenv("FLOW_BOUNDED_METADATA", mode)
		repo, err := store.OpenDatabase(config)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = repo.Close() })
		if repo.BoundedMetadataEnabled() != (mode == "on") {
			t.Fatalf("bounded metadata is %v with mode %s", repo.BoundedMetadataEnabled(), mode)
		}
		return repo
	}
	// Open both stores before importing the shared SQL fixtures. The legacy
	// store reloads each workspace after the bounded requests finish.
	bounded, legacy := open("on"), open("off")
	owner := (&scaleDatabase{repo: bounded}).register(t, "Document budget owner")
	sharedDatabase := os.Getenv("FLOW_TEST_DATABASE_DRIVER") != ""
	if sharedDatabase {
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			if err := bounded.EraseAccount(ctx, owner.ID); err != nil {
				t.Errorf("clean up fixture owner: %v", err)
			}
		})
	}
	sizes := documentPatchBudgetSizes(t)
	workspaces := make([]documentPatchBudgetWorkspace, len(sizes))
	at := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	history := make([]domain.ProjectProgressHistoryPoint, 300)
	for point := range history {
		history[point] = domain.ProjectProgressHistoryPoint{Date: at.AddDate(0, 0, point), Value: float64(point)}
	}
	workspace := func(test *testing.T, index int) documentPatchBudgetWorkspace {
		if fixture := workspaces[index]; fixture.key != "" {
			return fixture
		}
		key := idgen.New("patch-budget-")
		data, err := bounded.CreateWorkspace(store.ContextWithActor(test.Context(), owner), "Document budget", key, "us")
		if err != nil {
			test.Fatal(err)
		}
		if sharedDatabase {
			t.Cleanup(func() {
				ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
				defer cancel()
				if err := bounded.DeleteWorkspace(ctx, key); err != nil {
					t.Errorf("clean up fixture workspace: %v", err)
				}
			})
		}
		team := data.Teams[0].ID
		projects := make([]domain.Project, sizes[index])
		for index := range projects {
			id := fmt.Sprintf("patch-project-%05d", index)
			projects[index] = domain.Project{ID: id, Name: "Project " + id, Description: strings.Repeat("Unrelated description. ", 40),
				TeamIDs: []string{team}, Status: data.ProjectStatuses[0], ProgressHistory: history, ScopeHistory: history,
				Resources: []domain.ProjectResource{{ID: id + "-link", ProjectID: id, Type: "link", Title: "Link", URL: "https://example.com/" + id, PinnedTeamIDs: []string{}}}}
		}
		seedStarted := time.Now()
		if err := bounded.SeedDocumentBudgetProjectsForTesting(test.Context(), key, projects); err != nil {
			test.Fatal(err)
		}
		test.Logf("project fixture imported in %s", time.Since(seedStarted).Round(time.Millisecond))
		workspaces[index] = documentPatchBudgetWorkspace{key, team, projects[0].ID}
		return workspaces[index]
	}
	for _, mode := range []struct {
		name string
		repo *store.SQLiteStore
	}{{"on", bounded}, {"off", legacy}} {
		t.Run("bounded-"+mode.name, func(t *testing.T) {
			t.Setenv("FLOW_BOUNDED_METADATA", mode.name)
			handler := (&scaleDatabase{repo: mode.repo, users: []domain.User{owner}}).handler(t, true)
			testDocumentPatchHTTPBudget(t, mode.repo, handler, sizes, workspace)
		})
	}
}

func testDocumentPatchHTTPBudget(t *testing.T, repo *store.SQLiteStore, handler http.Handler, sizes []int, workspace func(*testing.T, int) documentPatchBudgetWorkspace) {
	bounded := repo.BoundedMetadataEnabled()
	counts := store.CountMetadataReadsForTesting()
	steps := []string{"body save", "title edit", "project link", "project unlink"}
	// Check deterministic counts on every sample and compare median times.
	const samples = 3
	measure := func(t *testing.T, index int) map[string][]documentPatchCost {
		fixture := workspace(t, index)
		if !bounded {
			if err := repo.ReloadWorkspace(t.Context(), fixture.key); err != nil {
				t.Fatal(err)
			}
		}
		target := fixture.project
		call := func(method, path string, input any, output any) documentPatchCost {
			t.Helper()
			var body []byte
			if input != nil {
				body, _ = json.Marshal(input)
			}
			r := httptest.NewRequest(method, path, bytes.NewReader(body))
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("X-Workspace-Key", fixture.key)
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
		call(http.MethodPost, "/api/documents", map[string]any{"title": "Warm", "teamIds": []string{fixture.team}}, &warm)
		for _, patch := range patches(0) {
			call(http.MethodPatch, "/api/documents/"+warm.ID, patch, nil)
		}
		call(http.MethodPost, "/api/documents", map[string]any{"title": "Measured", "teamIds": []string{fixture.team}}, &document)
		// Collect temporary fixture and warmup allocations before timing a
		// request, especially the first one on the largest workspace.
		runtime.GC()
		costs := map[string][]documentPatchCost{}
		for round := range samples {
			for index, patch := range patches(round + 1) {
				// The generation's image is not decoded, as after another
				// server's write or a reload.
				repo.ForgetResidentImageForTesting(fixture.key)
				var saved domain.Document
				step := steps[index]
				costs[step] = append(costs[step], call(http.MethodPatch, "/api/documents/"+document.ID, patch, &saved))
				switch step {
				case "body save":
					if saved.Content != patch["content"] {
						t.Fatalf("the body save answered %q", saved.Content)
					}
				case "title edit":
					if saved.Title != patch["title"] {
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
		}
		var project domain.Project
		call(http.MethodGet, "/api/projects/"+target, nil, &project)
		if slices.ContainsFunc(project.Resources, func(resource domain.ProjectResource) bool { return resource.ID == document.ID }) {
			t.Fatal("the unlinked document is still a resource of its project")
		}
		return costs
	}
	results := make([]map[string][]documentPatchCost, len(sizes))
	for index, size := range sizes {
		// Each size owns its workspace and document warmups.
		t.Run(fmt.Sprintf("%d-projects", size), func(t *testing.T) { results[index] = measure(t, index) })
	}
	if t.Failed() {
		return
	}
	for _, step := range steps {
		var line strings.Builder
		medians := make([]time.Duration, len(sizes))
		for index, size := range sizes {
			measurements := results[index][step]
			var elapsed [samples]time.Duration
			for sample, cost := range measurements {
				elapsed[sample] = cost.elapsed
			}
			slices.Sort(elapsed[:])
			medians[index] = elapsed[samples/2]
			cost := measurements[0]
			fmt.Fprintf(&line, " | %d projects: SQL %d, median %s, spool %d reads %d bytes, decoded %d bytes, image builds %d, resident %d, fallbacks %d",
				size, cost.statements, medians[index].Round(time.Millisecond), cost.reads.SpoolReads, cost.reads.SpoolBytes, cost.reads.DecodedBytes, cost.imageBuilt, cost.resident, cost.fallbacks)
		}
		t.Logf("%s%s", step, line.String())
		for index, size := range sizes {
			for sample, cost := range results[index][step] {
				if bounded && (cost.resident != 1 || cost.fallbacks != 0) {
					t.Errorf("%s sample %d with %d projects: resident writes %d, fallbacks %d", step, sample+1, size, cost.resident, cost.fallbacks)
				}
				if cost.imageBuilt != 0 {
					t.Errorf("%s sample %d built the workspace image %d times with %d projects", step, sample+1, cost.imageBuilt, size)
				}
				if index == 0 {
					continue
				}
				small := results[0][step][sample]
				if cost.statements != small.statements {
					t.Errorf("%s sample %d issued %d SQL statements with %d projects, %d with %d", step, sample+1, cost.statements, size, small.statements, sizes[0])
				}
				if cost.reads.DecodedBytes > small.reads.DecodedBytes+16<<10 {
					t.Errorf("%s sample %d decoded %d bytes with %d projects, %d with %d", step, sample+1, cost.reads.DecodedBytes, size, small.reads.DecodedBytes, sizes[0])
				}
				if cost.reads.SpoolBytes > small.reads.SpoolBytes+4<<10 {
					t.Errorf("%s sample %d read %d spool bytes with %d projects, %d with %d", step, sample+1, cost.reads.SpoolBytes, size, small.reads.SpoolBytes, sizes[0])
				}
			}
			if limit := 3*medians[0] + 300*time.Millisecond; medians[index] > limit {
				t.Errorf("%s median %s with %d projects, %s with %d", step, medians[index], size, medians[0], sizes[0])
			}
		}
	}
}
