package main

import (
	"bytes"
	"context"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestImportMultipartSourceHold(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		f := resourceAccessScaleFixture(t, repo)
		var upload bytes.Buffer
		form := multipart.NewWriter(&upload)
		file, err := form.CreateFormFile("file", "accepted.csv")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := file.Write([]byte("title\x00field\nvalue\x00text\n")); err != nil {
			t.Fatal(err)
		}
		if err := form.Close(); err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, f.host.URL+"/api/imports/preview", &upload)
		r.Header.Set("Content-Type", form.FormDataContentType())
		r.Header.Set("X-Workspace-Key", f.data.Workspace.URLKey)
		for _, cookie := range f.admin.Jar.Cookies(r.URL) {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		f.host.Config.Handler.ServeHTTP(w, r)
		var created domain.ImportJob
		if w.Code != http.StatusCreated || json.Unmarshal(w.Body.Bytes(), &created) != nil || created.ID == "" {
			t.Fatalf("ordinary multipart preview status=%d body=%s", w.Code, w.Body.String())
		}
		if len(created.Headers) != 1 || created.Headers[0] != "title\x00field" ||
			len(created.Rows) != 1 || created.Rows[0]["title\x00field"] != "valuetext" {
			t.Fatal("multipart producer did not preserve the header/key and strip only the value", created.Headers, created.Rows)
		}
		probe, err := repo.BoundedMetadataViewForTesting(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		hydrated, err := probe.HydrateWorkspaceMetadata(t.Context(), f.data.Workspace.URLKey,
			store.MetadataRecordScope{Read: []store.RecordKey{{Kind: "importJobs", ID: created.ID}}})
		if err != nil || len(hydrated.Data.ImportJobs) != 1 {
			t.Fatal("canonical point control", err)
		}
		canonical := hydrated.Data.ImportJobs[0]
		if len(canonical.Headers) != 1 || canonical.Headers[0] != "titlefield" || canonical.Rows != nil {
			t.Fatalf("canonical control no longer exercises stripped headers and compacted rows: %+v", canonical)
		}
		for range 2 {
			for _, list := range []bool{false, true} {
				path := "/api/imports"
				if !list {
					path += "/" + url.PathEscape(created.ID)
				}
				response := resourceAccessScaleRead(t, f, f.admin, "", http.MethodGet, path, f.data.Workspace.URLKey)
				var jobs []domain.ImportJob
				if list {
					if json.Unmarshal(response.Body.Bytes(), &jobs) != nil {
						t.Fatal("decode import list", response.Body.String())
					}
				} else {
					jobs = make([]domain.ImportJob, 1)
					if json.Unmarshal(response.Body.Bytes(), &jobs[0]) != nil {
						t.Fatal("decode import point", response.Body.String())
					}
				}
				if response.Code != http.StatusOK || len(jobs) != 1 || jobs[0].ID != created.ID ||
					len(jobs[0].Headers) != 1 || jobs[0].Headers[0] != "titlefield" ||
					jobs[0].Rows != nil || jobs[0].RowsTotal != 1 {
					t.Fatalf("import monitor changed list=%v status=%d jobs=%+v", list, response.Code, jobs)
				}
				if list && response.Header().Get("X-Total-Count") != "1" {
					t.Fatal("import monitor total changed")
				}
			}
		}
	}
}

func TestImportHandoffSource(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		f := resourceAccessScaleFixture(t, repo)
		service := &server{store: repo}
		for _, list := range []bool{false, true} {
			r := httptest.NewRequest(http.MethodGet, "/api/imports", nil)
			r.Header.Set("X-Workspace-Key", f.data.Workspace.URLKey)
			r.SetPathValue("id", "request-snapshot")
			r = r.WithContext(context.WithValue(r.Context(), authUserContextKey{}, f.data.Viewer))
			data := domain.Bootstrap{Workspace: f.data.Workspace, ImportJobs: []domain.ImportJob{{
				ID: "request-snapshot", UserID: f.data.Viewer.ID, Filename: "earlier snapshot", Status: "mapping",
				Headers: []string{}, Errors: []string{},
			}}}
			handOffPagedMetadata(r, f.data.Workspace.URLKey, f.data.Viewer.ID, data)
			w := httptest.NewRecorder()
			if list {
				service.listImports(w, r)
			} else {
				service.getImport(w, r)
			}
			if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"id":"request-snapshot"`) {
				t.Fatalf("request handoff source changed list=%v status=%d body=%s", list, w.Code, w.Body.String())
			}
			if _, found := takePagedMetadata(r, f.data.Workspace.URLKey, f.data.Viewer.ID); found {
				t.Fatal("monitor did not consume its one-shot handoff")
			}
		}
	}
}

func TestImportRecoveryAfterRestart(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	f := resourceAccessScaleFixture(t, openScaleServerTestStore(t, config))
	key := f.data.Workspace.URLKey
	now := time.Now().UTC().Truncate(10 * time.Minute).Add(5 * time.Minute)
	old := now.Add(-31 * time.Minute)
	ctx := workspaceFixtureContext(t.Context())
	if err := f.repository.MutateWorkspace(ctx, key, "test.imports", "", nil, func(data *domain.Bootstrap) error {
		for _, id := range []string{"old", "fresh", "cancelled", "startup"} {
			job := domain.ImportJob{ID: id, UserID: f.data.Viewer.ID, Status: "running", CreatedAt: old, UpdatedAt: old,
				Rows: []map[string]string{{"title": id}}, RowsTotal: 1}
			if id == "startup" {
				job.CreatedAt = now.Add(-time.Hour)
				job.UpdatedAt = job.CreatedAt
			}
			if id == "fresh" {
				job.UpdatedAt = now
			}
			if id == "cancelled" {
				job.Status = "cancelled"
			}
			data.ImportJobs = append(data.ImportJobs, job)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.service.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	s := exportScheduler(t, openScaleServerTestStore(t, config), key)
	for _, tick := range []struct {
		at     time.Time
		status string
	}{
		{now, "running"},
		{now.Add(4 * time.Minute), "running"},
		{now.Add(5 * time.Minute), "failed"},
	} {
		if err := s.processDueDeliveries(store.WithColdWork(t.Context(), "delivery-scheduler"), tick.at); err != nil {
			t.Fatal(err)
		}
		for id, want := range map[string]string{"old": tick.status, "fresh": "running", "cancelled": "cancelled", "startup": "failed"} {
			read, err := s.store.HydrateWorkspaceMetadata(ctx, key, store.MetadataRecordScope{Read: []store.RecordKey{{Kind: "importJobs", ID: id}}})
			if err != nil || len(read.Data.ImportJobs) != 1 {
				t.Fatalf("read %s: %v", id, err)
			}
			if got := read.Data.ImportJobs[0]; got.Status != want || (want == "failed" && got.Error == "") {
				t.Fatalf("import %s: status %q, error %q", id, got.Status, got.Error)
			}
		}
	}
	r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/imports/old/retry", nil)
	r.Header.Set("X-Workspace-Key", key)
	r.SetPathValue("id", "old")
	w := httptest.NewRecorder()
	s.retryImport(w, r)
	var retried domain.ImportJob
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &retried) != nil || retried.Status != "mapping" {
		t.Fatalf("retry returned HTTP %d, status %q", w.Code, retried.Status)
	}
	var input domain.ImportJob
	err := s.store.WalkContentRecordsForResources(ctx, key, "import_input", []string{"old"}, func(_ string, body json.RawMessage) error {
		return json.Unmarshal(body, &input)
	})
	if err != nil || len(input.Rows) != 1 || input.Rows[0]["title"] != "old" {
		t.Fatal("retry lost the uploaded rows", err)
	}
}

func TestImportWorkerAttempt(t *testing.T) {
	repo := openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t))
	f := resourceAccessScaleFixture(t, repo)
	key := f.data.Workspace.URLKey
	ctx := workspaceFixtureContext(store.ContextWithActor(t.Context(), f.data.Viewer))
	input := importCommitInput{TeamID: f.data.Teams[0].ID, Mapping: map[string]string{"title": "title"}}
	started := time.Now().UTC()
	previous := started.Add(-time.Hour)
	if err := repo.MutateWorkspace(ctx, key, "test.imports", "", nil, func(data *domain.Bootstrap) error {
		for _, id := range []string{"retry", "timeout"} {
			data.ImportJobs = append(data.ImportJobs, domain.ImportJob{
				ID: id, UserID: f.data.Viewer.ID, Status: "running", CreatedAt: previous, UpdatedAt: started,
				Rows: []map[string]string{{"title": id}}, RowsTotal: 1,
			})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	check := func(id, status string, imported int) {
		t.Helper()
		read, err := repo.HydrateWorkspaceMetadata(ctx, key, store.MetadataRecordScope{Read: []store.RecordKey{{Kind: "importJobs", ID: id}}})
		if err != nil || len(read.Data.ImportJobs) != 1 {
			t.Fatalf("read %s: %v", id, err)
		}
		got := read.Data.ImportJobs[0]
		if got.Status != status || got.Imported != imported || (got.Error != "") != (status == "failed") {
			t.Fatalf("%s: status %q, imported %d, error %q", id, got.Status, got.Imported, got.Error)
		}
	}
	f.service.commitImportSync(ctx, key, "retry", input, previous)
	check("retry", "running", 0)
	f.service.commitImportSync(ctx, key, "retry", importCommitInput{TeamID: "missing"}, previous)
	check("retry", "running", 0)
	f.service.commitImportSync(ctx, key, "retry", input, started)
	check("retry", "completed", 1)

	expired, cancel := context.WithDeadline(ctx, time.Now().Add(-time.Minute))
	defer cancel()
	f.service.commitImportSync(expired, key, "timeout", input, started)
	check("timeout", "failed", 0)
}
