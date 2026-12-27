package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestSyncManifestStatusSnapshot(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo := openScaleServerTestStore(t, config)
	f := resourceAccessScaleFixture(t, repo)
	workspace := f.data.Workspace.URLKey
	for _, kind := range []string{"projects", "initiatives"} {
		if _, err := repo.BackfillMetadataCatalog(t.Context(), workspace, kind); err != nil {
			t.Fatal(err)
		}
	}
	db := rtSQL(t, config)
	defer db.Close()
	setPair := func(revision string) {
		t.Helper()
		query := `UPDATE metadata_catalog_collections SET revision=? WHERE workspace_key=? AND field IN ('projects','initiatives')`
		if _, err := db.ExecContext(t.Context(), pinnedRequestRebind(config.Driver, query), revision, workspace); err != nil {
			t.Fatal(err)
		}
	}
	setPair("before")
	// The installed handler starts one access transaction. The two
	// catalog statements used to run outside it without a second start.
	const oldStarts, oldCatalogReads = 1, 2
	var starts atomic.Int64
	ctx := store.WithSQLTransactionCountForTesting(scaleRequest(workspace, f.data.Viewer).Context(), &starts)
	reads, changed := 0, false
	ctx = store.WithSQLStatementObserver(ctx, func(query string) {
		if reads == 1 && !changed {
			setPair("after")
			changed = true
		}
		if strings.Contains(query, "FROM metadata_catalog_collections") {
			reads++
		}
	})
	w := httptest.NewRecorder()
	f.service.syncManifest(w, scaleSmallReadRequest(f, "/api/sync/manifest").WithContext(ctx))
	got := decodeRecorder[syncManifestResponse](t, w, http.StatusOK)
	if !changed || starts.Load() != oldStarts || reads != oldCatalogReads-1 || got.Collections["projects"].Revision != "before" || got.Collections["initiatives"].Revision != "before" {
		t.Fatalf("starts=%d catalog reads=%d, collections=%v", starts.Load(), reads, got.Collections)
	}

	w = httptest.NewRecorder()
	f.host.Config.Handler.ServeHTTP(w, scaleSmallReadRequest(f, "/api/sync/manifest"))
	got = decodeRecorder[syncManifestResponse](t, w, http.StatusOK)
	if got.Collections["projects"].Revision != "after" || got.Collections["initiatives"].Revision != "after" {
		t.Fatal("expected the new catalog pair on the next request")
	}

	// A held reader must still see the versions at its own snapshot.
	access, err := repo.ResolveAccess(t.Context(), workspace, f.data.Viewer.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	read, err := repo.BeginIssueReadSnapshot(t.Context(), workspace, &store.WriteCollections{})
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	setPair("later")
	project, initiative, err := repo.ReadManifestStatuses(read.Context(), access)
	if err != nil || project.Revision != "after" || initiative.Revision != "after" {
		t.Fatalf("held revisions %q and %q: %v", project.Revision, initiative.Revision, err)
	}
}

func TestSyncManifestWithUncoveredWriter(t *testing.T) {
	scaleOptions(t)
	for driver, repo := range scaleServerTestStores(t) {
		t.Run(driver, func(t *testing.T) {
			f := resourceAccessScaleFixture(t, repo)
			workspace := f.data.Workspace.URLKey
			read := func(path string) *httptest.ResponseRecorder {
				return resourceAccessScaleRead(t, f, f.admin, "", http.MethodGet, path, workspace)
			}
			manifestPath := "/api/sync/manifest"
			var before syncManifestResponse
			response := read(manifestPath)
			if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &before) != nil || before.AuthzEpoch == "" {
				t.Fatalf("manifest before the journal gap: %d %.500s", response.Code, response.Body)
			}
			if count, err := repo.ScheduleRecordJournalResync(t.Context(), workspace); err != nil || count != 1 {
				t.Fatalf("schedule uncovered writer: count=%d err=%v", count, err)
			}
			for path, want := range map[string]int{
				manifestPath:                            http.StatusServiceUnavailable,
				manifestPath + "?surface=projects-page": http.StatusServiceUnavailable,
				"/api/sync/records?kind=projects":       http.StatusServiceUnavailable,
				"/api/sync/records?kind=documents":      http.StatusServiceUnavailable,
			} {
				if got := read(path); got.Code != want || strings.Contains(got.Body.String(), `"capabilities"`) {
					t.Fatalf("%s status=%d, want %d without a manifest: %.500s", path, got.Code, want, got.Body)
				}
			}
			if remaining, err := repo.RepairRecordJournal(t.Context(), f.data.Workspace.ID); err != nil || remaining {
				t.Fatalf("repair uncovered writer: remaining=%t err=%v", remaining, err)
			}
			var after syncManifestResponse
			response = read(manifestPath)
			if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &after) != nil ||
				after.WorkspaceID != before.WorkspaceID || after.ViewerID != before.ViewerID ||
				after.AuthzEpoch == "" || after.AuthzEpoch == before.AuthzEpoch || after.Head == "" {
				t.Fatalf("manifest after journal repair: %d %.500s", response.Code, response.Body)
			}
			if got := read("/api/sync/records?kind=documents"); got.Code != http.StatusBadRequest {
				t.Fatalf("unsupported kind after journal repair: %d %.500s", got.Code, got.Body)
			}
		})
	}
}

func TestSyncManifestWithUnreadyCatalog(t *testing.T) {
	for driver, repo := range scaleServerTestStores(t) {
		t.Run(driver, func(t *testing.T) {
			f := resourceAccessScaleFixture(t, repo)
			workspace := f.data.Workspace.URLKey
			read := func(path string) *httptest.ResponseRecorder {
				return resourceAccessScaleRead(t, f, f.admin, "", http.MethodGet, path, workspace)
			}
			t.Setenv("FLOW_LOCAL_STORE", "off")
			for _, path := range []string{
				"/api/sync/manifest?surface=local-store",
				"/api/sync/manifest?surface=local-store&mode=issues",
			} {
				request := scaleSmallReadRequest(f, path)
				request.Header.Set(localStoreHeader, f.data.Viewer.ID)
				got := httptest.NewRecorder()
				f.host.Config.Handler.ServeHTTP(got, request)
				if got.Code != http.StatusNotFound || got.Header().Get(localStoreHeader) != localStoreDisabledValue {
					t.Fatalf("disabled local-store probe: %d", got.Code)
				}
			}
			if !f.service.notificationStateReadRequest(httptest.NewRequest(http.MethodGet, "/api/notifications/state", nil)) {
				state, missing := read("/api/notifications/state"), read("/api/notifications/p10-missing")
				if state.Code != missing.Code || !bytes.Equal(state.Body.Bytes(), missing.Body.Bytes()) {
					t.Fatal("absent notification-state package changed the legacy notification route")
				}
			}
			w := read("/api/sync/manifest")
			if w.Code != http.StatusOK {
				t.Fatal("manifest unavailable", w.Code, w.Body)
			}
			var result syncManifestResponse
			if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
				t.Fatal(err)
			}
			if result.Schema != 2 || result.WorkspaceID != f.data.Workspace.ID || result.ViewerID != f.data.Viewer.ID || result.AuthzEpoch == "" || result.Head == "" {
				t.Fatal("manifest identity contract missing")
			}
			if result.Capabilities == nil || slices.Contains(result.Capabilities, "sync-v2") || result.Collections["projects"].Ready {
				t.Fatal("unready dependencies advertised sync-v2")
			}
			if !slices.Contains(result.Core.Omitted, "favorites") || !slices.Contains(result.Core.Omitted, "teams") {
				t.Fatal("unloaded core fields were not marked omitted")
			}
			if w.Body.Len() > 256<<10 || w.Header().Get("Cache-Control") != "private, no-store" {
				t.Fatal("manifest byte/cache budget violated")
			}
			if got := read("/api/sync/records?kind=projects"); got.Code != http.StatusServiceUnavailable || strings.Contains(got.Body.String(), "p10-hidden") {
				t.Fatal("unready index was served", got.Code)
			}
			for _, query := range []string{"limit=101", "limit=bad", "maxBytes=1", "maxBytes=262145"} {
				if got := read("/api/sync/records?kind=projects&" + query); got.Code != http.StatusBadRequest {
					t.Fatal("invalid page budget accepted", query, got.Code)
				}
			}
			t.Logf("manifest bytes=%d", w.Body.Len())
			for _, kind := range []string{"projects", "initiatives"} {
				for range 10 {
					progress, err := repo.BackfillMetadataCatalog(t.Context(), workspace, kind)
					if err != nil {
						t.Fatal(err)
					}
					if progress.Complete {
						break
					}
				}
			}
			if got := read("/api/sync/records?kind=projects"); got.Code != http.StatusServiceUnavailable {
				t.Fatal("a complete backfill pass was treated as writer coverage")
			}
			request := scaleSmallReadRequest(f, "/api/sync/manifest")
			statements := []string{}
			request = request.WithContext(store.WithSQLStatementObserver(request.Context(), func(query string) { statements = append(statements, query) }))
			w = httptest.NewRecorder()
			f.host.Config.Handler.ServeHTTP(w, request)
			if w.Code != http.StatusOK {
				t.Fatal("observed manifest failed", w.Code)
			}
			for _, statement := range statements {
				if strings.Contains(statement, "SELECT data FROM workspace_metadata_records") && !strings.Contains(statement, "field='teams'") || strings.Contains(statement, "FROM issue_records") {
					t.Fatal("manifest read a canonical body", statement)
				}
			}
			t.Logf("manifest SQL/request=%d bytes=%d", len(statements), w.Body.Len())
		})
	}
}

func TestScaleBatchReadScopeAndBounds(t *testing.T) {
	for driver, repo := range scaleServerTestStores(t) {
		t.Run(driver, func(t *testing.T) {
			f := resourceAccessScaleFixture(t, repo)
			secret := scaleKey(t, f, []string{"read"}, nil)
			for _, test := range []struct {
				body string
				code int
			}{
				{`{"keys":[],"projection":"detail"}`, http.StatusOK},
				{`{"keys":[{"kind":"projects","id":"hidden"}]}`, http.StatusServiceUnavailable},
				{`{"keys":[],"unexpected":true}`, http.StatusBadRequest},
				{`{"keys":[]} {}`, http.StatusBadRequest},
				{`{"keys":[],"projection":"invalid"}`, http.StatusBadRequest},
				{`{"keys":[` + strings.TrimSuffix(strings.Repeat(`{"kind":"projects","id":"x"},`, 51), ",") + `]}`, http.StatusBadRequest},
				{strings.Repeat(" ", 33<<10) + `{}`, http.StatusBadRequest},
			} {
				var w *httptest.ResponseRecorder
				for attempt := 0; attempt < 3; attempt++ {
					r := httptest.NewRequest(http.MethodPost, "/api/sync/batch", strings.NewReader(test.body))
					r.Header.Set("Authorization", "Bearer "+secret)
					w = httptest.NewRecorder()
					f.host.Config.Handler.ServeHTTP(w, r)
					if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "Sync access changed") {
						break
					}
					// resource access binds epochs to the complete metadata revision. The
					// first credential-use telemetry write can invalidate this
					// read too; clients retry the entire batch with fresh access.
					time.Sleep(10 * time.Millisecond)
				}
				if w.Code != test.code {
					t.Fatalf("read-scoped POST batch: status=%d want=%d body=%s", w.Code, test.code, w.Body)
				}
			}
		})
	}
}

func TestProjectDirectoryConnectionsAndTokens(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo, err := store.OpenDatabase(config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	f := resourceAccessScaleFixture(t, repo)
	workspace := f.data.Workspace.URLKey
	created := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "test.project_directory", "", nil, func(data *domain.Bootstrap) error {
		data.Projects = []domain.Project{}
		for i, id := range []string{"directory-a", "directory-b", "directory-c"} {
			data.Projects = append(data.Projects, domain.Project{
				ID: id, Name: id, TeamIDs: []string{data.Teams[0].ID}, PreviousSlugIDs: []string{"old-" + id},
				CreatedAt: created.Add(time.Duration(i) * time.Hour), UpdatedAt: created.Add(time.Duration(2-i) * time.Hour),
			})
		}
		data.Favorites = append(data.Favorites, domain.Favorite{ID: "directory-favorite", UserID: f.data.Viewer.ID, ResourceType: "project", ResourceID: "directory-a"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var offset string
	verify := func(t *testing.T, f scalePlatformFixture) {
		read := func(path string, value any) {
			t.Helper()
			w := resourceAccessScaleRead(t, f, f.admin, "", http.MethodGet, path, workspace)
			if err := json.Unmarshal(w.Body.Bytes(), value); w.Code != http.StatusOK || err != nil {
				t.Fatalf("%s: status=%d, decode=%v", path, w.Code, err)
			}
		}
		for _, order := range []struct{ field, first, last string }{
			{"createdAt", "directory-c", "directory-a"}, {"updatedAt", "directory-a", "directory-c"},
		} {
			path := "/api/projects?orderBy=" + order.field
			page := func(query string, ids []string, previous, next bool) connection[domain.Project] {
				t.Helper()
				var result connection[domain.Project]
				read(path+query, &result)
				got := make([]string, len(result.Nodes))
				for i, node := range result.Nodes {
					got[i] = node.ID
				}
				if !slices.Equal(got, ids) || result.PageInfo.HasPreviousPage != previous || result.PageInfo.HasNextPage != next {
					t.Fatalf("%s%s: nodes=%v info=%+v", path, query, got, result.PageInfo)
				}
				return result
			}
			first := page("&first=1", []string{order.first}, false, true)
			if first.PageInfo.EndCursor == nil {
				t.Fatal("missing forward cursor")
			}
			last := page("&first=2&after="+url.QueryEscape(*first.PageInfo.EndCursor), []string{"directory-b", order.last}, true, false)
			if last.PageInfo.StartCursor == nil {
				t.Fatal("missing backward cursor")
			}
			page("&last=1&before="+url.QueryEscape(*last.PageInfo.StartCursor), []string{order.first}, false, true)
			page("&first=1&filter="+url.QueryEscape(`{"id":{"eq":"directory-b"}}`), []string{"directory-b"}, false, false)
		}
		var page projectCustomerPage
		read("/api/projects?limit=1&includeTotal=true", &page)
		if page.Total != 3 || !page.HasMore || len(page.Items) != 1 || page.Items[0].ID != "directory-a" || page.NextCursor == "" {
			t.Fatalf("first directory page: %+v", page.ProjectRecordPage)
		}
		if offset == "" {
			offset = page.NextCursor
		} else if page.NextCursor != offset {
			t.Fatal("reopen changed the offset token")
		}
		read("/api/projects?limit=1&includeTotal=true&cursor="+url.QueryEscape(offset), &page)
		if page.Total != 3 || !page.HasMore || len(page.Items) != 1 || page.Items[0].ID != "directory-b" {
			t.Fatalf("directory continuation: %+v", page.ProjectRecordPage)
		}
		var project domain.Project
		read("/api/projects/old-directory-a", &project)
		if project.ID != "directory-a" || project.Name != "directory-a" {
			t.Fatal("project alias selected a different record", project.ID)
		}
		var bootstrap domain.Bootstrap
		read("/api/bootstrap?projection=project-list", &bootstrap)
		if !slices.ContainsFunc(bootstrap.Favorites, func(favorite domain.Favorite) bool {
			return favorite.ID == "directory-favorite" && favorite.ResourceID == "directory-a"
		}) {
			t.Fatal("project favorite missing from bootstrap")
		}
	}
	t.Run("warm", func(t *testing.T) { verify(t, f) })
	t.Run("reopened", func(t *testing.T) {
		reopened, err := store.OpenDatabase(config)
		if err != nil {
			t.Fatal(err)
		}
		defer reopened.Close()
		f.host = httptest.NewServer(newTestHandler(t, &server{store: reopened, uploadPath: t.TempDir()}))
		defer f.host.Close()
		verify(t, f)
	})
}

func TestScaleSyncResponseBudget(t *testing.T) {
	w := httptest.NewRecorder()
	(&server{}).writeSyncJSON(w, httptest.NewRequest(http.MethodGet, "/", nil), map[string]string{"title": strings.Repeat("<>&", 50000)}, 256<<10)
	if w.Code != http.StatusServiceUnavailable || w.Body.Len() > 256<<10 {
		t.Fatal("escaped JSON escaped the wire budget")
	}
}

func TestScaleSyncResponseEncodingAdmission(t *testing.T) {
	peers, _, _, _ := scaleActivationHTTPPeers(t)
	s := peers[0].service
	body := map[string]string{"title": strings.Repeat("x", 128<<10)}
	request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil)
	inUse := s.store.MetadataWorkUsedForTesting()
	release := holdLoadErrorsWork(t, s.store, 512<<10)
	pressed := s.store.MetadataWorkUsedForTesting()
	w := httptest.NewRecorder()
	s.writeSyncJSON(w, request, body, 256<<10)
	if w.Code != http.StatusServiceUnavailable || s.store.MetadataWorkUsedForTesting() != pressed {
		t.Fatalf("response under work pressure: status=%d, work=%d", w.Code, s.store.MetadataWorkUsedForTesting()-pressed)
	}
	release()
	w = httptest.NewRecorder()
	s.writeSyncJSON(w, request, body, 256<<10)
	want, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	if w.Code != http.StatusOK || !bytes.Equal(w.Body.Bytes(), append(want, '\n')) || s.store.MetadataWorkUsedForTesting() != inUse {
		t.Fatalf("response after release: status=%d, work=%d", w.Code, s.store.MetadataWorkUsedForTesting()-inUse)
	}
}

func TestScaleManifestAllocationWithBodyGrowth(t *testing.T) {
	for _, scale := range []int{1, 10} {
		for driver, repo := range scaleServerTestStores(t) {
			t.Run(fmt.Sprintf("%s/body%d", driver, scale), func(t *testing.T) {
				f := scaleSmallReadFixture(t, repo, scale)
				result := testing.Benchmark(func(b *testing.B) {
					for range b.N {
						w := httptest.NewRecorder()
						f.host.Config.Handler.ServeHTTP(w, scaleSmallReadRequest(f, "/api/sync/manifest"))
						if w.Code != http.StatusOK || w.Body.Len() > 256<<10 {
							b.Fatalf("manifest: status=%d bytes=%d", w.Code, w.Body.Len())
						}
					}
				})
				t.Logf("body_scale=%d %s %s", scale, result.String(), result.MemString())
				if result.N == 0 || result.AllocedBytesPerOp() > 2<<20 {
					t.Fatalf("manifest allocated %d bytes/op", result.AllocedBytesPerOp())
				}
			})
		}
	}
}
