package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

const importTestBytes = 1 << 20

func importSizeFixture(t *testing.T) scalePlatformFixture {
	t.Helper()
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	config.MaxTransactionBytes = importTestBytes
	config.SearchIndexMaxChars = 0
	return resourceAccessScaleFixture(t, openScaleServerTestStore(t, config))
}

func sizePreview(t *testing.T, ctx context.Context, f scalePlatformFixture, path, name, body, key string) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	form := multipart.NewWriter(&buf)
	part, err := form.CreateFormFile("file", name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write([]byte(body)); err != nil {
		t.Fatal(err)
	}
	if err := form.Close(); err != nil {
		t.Fatal(err)
	}
	r := draftRequest(ctx, f, f.admin, http.MethodPost, path, buf.String())
	r.Header.Set("Content-Type", form.FormDataContentType())
	if key != "" {
		r.Header.Set("Idempotency-Key", key)
	}
	w := httptest.NewRecorder()
	f.host.Config.Handler.ServeHTTP(w, r)
	return w
}

func checkImportSizeRefusal(t *testing.T, status int, body apiErrorBody, bundle bool) {
	t.Helper()
	if status != http.StatusRequestEntityTooLarge || body.Code != apiErrorInvalidInput || body.Type != apiErrorInvalidInput || !strings.Contains(body.Error, "transaction limit") {
		t.Fatalf("expected size refusal, got HTTP %d %+v", status, body)
	}
	if bundle && (!strings.Contains(body.Error, "self-contained") || strings.Contains(body.Error, "row")) {
		t.Fatalf("expected bundle guidance, got %q", body.Error)
	}
}

func TestImportSizePreviewAndCreateKey(t *testing.T) {
	f := importSizeFixture(t)
	large := strings.Repeat("x", importTestBytes)
	for _, tc := range []struct{ path, name, large, small string }{
		{"/api/imports/preview", "issues.csv", "title,details\nA," + large, "title,details\nA,small"},
		{"/api/migrations/preview", "bundle.json", `{"workspace":{"id":"source"},"issues":[{"id":"a","title":"A","description":"` + large + `"}]}`, `{"workspace":{"id":"source"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, key := range []string{"", "preview"} {
				w := sizePreview(t, t.Context(), f, tc.path, tc.name, tc.large, key)
				var refusal apiErrorBody
				if err := json.Unmarshal(w.Body.Bytes(), &refusal); err != nil {
					t.Fatal(err)
				}
				checkImportSizeRefusal(t, w.Code, refusal, tc.name == "bundle.json")
			}
			if w := sizePreview(t, t.Context(), f, tc.path, tc.name, tc.small, "preview"); w.Code != http.StatusCreated {
				t.Fatalf("smaller preview with same key returned %d", w.Code)
			}
		})
	}
}

func TestImportSizeUncertainPreviewKeepsKey(t *testing.T) {
	f := importSizeFixture(t)
	var inserted, lost atomic.Bool
	ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
		if strings.Contains(q, "INSERT INTO domain_events(") {
			inserted.Store(true)
		}
	})
	restore := f.repository.SetObservedCommitAnswerForTesting(func() error {
		if inserted.Load() && !lost.Swap(true) {
			return store.ErrTransactionWriteBudget
		}
		return nil
	})
	preview := func(ctx context.Context) *httptest.ResponseRecorder {
		return sizePreview(t, ctx, f, "/api/imports/preview", "issues.csv", "title\nA", "uncertain")
	}
	first := preview(ctx)
	restore()
	if !lost.Load() || first.Code < 500 {
		t.Fatalf("lost=%v, HTTP %d", lost.Load(), first.Code)
	}
	if w := preview(t.Context()); w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), createPendingMessage) {
		t.Fatalf("expected pending receipt, HTTP %d", w.Code)
	}
}

func TestMigrationSizeExecute(t *testing.T) {
	f := importSizeFixture(t)
	bundle := domain.MigrationBundle{Workspace: domain.Workspace{ID: "source"}}
	for i := range 40 {
		bundle.Issues = append(bundle.Issues, domain.Issue{ID: fmt.Sprint(i), Title: "Imported", Description: strings.Repeat("a", 15000), State: f.data.States[0], Team: f.data.Teams[0]})
	}
	w := sizePreview(t, t.Context(), f, "/api/migrations/preview", "bundle.json", string(jsonSnapshot(bundle)), "")
	var job domain.MigrationJob
	if w.Code != http.StatusCreated || json.Unmarshal(w.Body.Bytes(), &job) != nil {
		t.Fatalf("preview HTTP %d", w.Code)
	}
	url := f.host.URL + "/api/migrations/" + job.ID
	ws := f.data.Workspace.URLKey
	refusal := authRequest[apiErrorBody](t, f.admin, http.MethodPost, url+"/execute", map[string]string{"target": "flow", "targetTeamId": f.data.Teams[0].ID}, ws, http.StatusRequestEntityTooLarge)
	checkImportSizeRefusal(t, http.StatusRequestEntityTooLarge, refusal, true)
	if got := authRequest[domain.MigrationJob](t, f.admin, http.MethodGet, url, nil, ws, http.StatusOK); got.Status != "mapping" {
		t.Fatalf("status %s", got.Status)
	}
}

func TestImportSizeMapping(t *testing.T) {
	f := importSizeFixture(t)
	ws := f.data.Workspace.URLKey
	for _, format := range []string{"csv", "json"} {
		t.Run(format, func(t *testing.T) {
			details := strings.Repeat("x", 600<<10)
			body := "title,notes,short\nA," + details + ",ok"
			if format == "json" {
				body = `[{"title":"A","notes":"` + details + `","short":"ok"}]`
			}
			w := sizePreview(t, t.Context(), f, "/api/imports/preview", "issues."+format, body, "")
			var job domain.ImportJob
			if w.Code != http.StatusCreated || json.Unmarshal(w.Body.Bytes(), &job) != nil {
				t.Fatalf("preview HTTP %d", w.Code)
			}
			url := f.host.URL + "/api/imports/" + job.ID
			input := importCommitInput{TeamID: f.data.Teams[0].ID, Mapping: map[string]string{"title": "title", "description": "notes"}}
			refusal := authRequest[apiErrorBody](t, f.admin, http.MethodPost, url+"/commit", input, ws, http.StatusRequestEntityTooLarge)
			checkImportSizeRefusal(t, http.StatusRequestEntityTooLarge, refusal, false)
			if refusal.Error != "This change exceeds the configured transaction limit. Nothing was changed. Shorten the row and upload it again." {
				t.Fatalf("single row: %s", refusal.Error)
			}
			if got := authRequest[domain.ImportJob](t, f.admin, http.MethodGet, url, nil, ws, http.StatusOK); got.Status != "mapping" {
				t.Fatalf("status %s", got.Status)
			}
			input.Mapping["description"] = strings.Repeat("d", importTestBytes)
			refusal = authRequest[apiErrorBody](t, f.admin, http.MethodPost, url+"/commit", input, ws, http.StatusRequestEntityTooLarge)
			checkImportSizeRefusal(t, http.StatusRequestEntityTooLarge, refusal, false)
			if refusal.Error != "This change exceeds the configured transaction limit. Nothing was changed. Simplify the column mapping and try again." {
				t.Fatalf("mapping: %s", refusal.Error)
			}
			input.Mapping["description"] = "short"
			authRequest[domain.ImportJob](t, f.admin, http.MethodPost, url+"/commit", input, ws, http.StatusAccepted)
			if got := waitSizeImport(t, f, job.ID); got.Status != "completed" || got.Imported != 1 {
				t.Fatalf("remapped status %s imported %d", got.Status, got.Imported)
			}
		})
	}
}

func waitSizeImport(t *testing.T, f scalePlatformFixture, id string) domain.ImportJob {
	t.Helper()
	return waitForImport(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.host.Config.Handler.ServeHTTP(w, draftRequest(r.Context(), f, f.admin, r.Method, r.URL.Path, ""))
	}), id)
}

func TestImportSizeCSVBoundary(t *testing.T) {
	f := importSizeFixture(t)
	ws := f.data.Workspace.URLKey
	input := importCommitInput{TeamID: f.data.Teams[0].ID, Mapping: map[string]string{"title": "title", "description": "body"}}
	for _, tc := range []struct {
		name              string
		rows, width, want int
	}{
		{"below", 1, 500 << 10, http.StatusAccepted},
		{"above", 40, 15000, http.StatusRequestEntityTooLarge},
		{"issue records", 160, 2000, http.StatusRequestEntityTooLarge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := "title,body\n" + strings.Repeat("A,"+strings.Repeat("x", tc.width)+"\n", tc.rows)
			w := sizePreview(t, t.Context(), f, "/api/imports/preview", "issues.csv", body, "")
			var job domain.ImportJob
			if w.Code != http.StatusCreated || json.Unmarshal(w.Body.Bytes(), &job) != nil {
				t.Fatalf("preview HTTP %d", w.Code)
			}
			url := f.host.URL + "/api/imports/" + job.ID + "/commit"
			if tc.want == http.StatusAccepted {
				authRequest[domain.ImportJob](t, f.admin, http.MethodPost, url, input, ws, tc.want)
				if got := waitSizeImport(t, f, job.ID); got.Status != "completed" || got.Imported != tc.rows {
					t.Fatalf("status %s imported %d", got.Status, got.Imported)
				}
			} else {
				checkImportSizeRefusal(t, tc.want, authRequest[apiErrorBody](t, f.admin, http.MethodPost, url, input, ws, tc.want), false)
			}
		})
	}
}

func TestImportSizeFailureReload(t *testing.T) {
	f := importSizeFixture(t)
	ws := f.data.Workspace.URLKey
	input := importCommitInput{TeamID: f.data.Teams[0].ID, Mapping: map[string]string{"title": "title", "description": "body", "sourceId": "id"}}
	var body strings.Builder
	body.WriteString("title,body,id\n")
	for i := range 40 {
		fmt.Fprintf(&body, "A,%s,%d\n", strings.Repeat("x", 15000), i)
	}
	w := sizePreview(t, t.Context(), f, "/api/imports/preview", "issues.csv", body.String(), "")
	var job domain.ImportJob
	if w.Code != http.StatusCreated || json.Unmarshal(w.Body.Bytes(), &job) != nil {
		t.Fatalf("preview HTTP %d", w.Code)
	}
	url := f.host.URL + "/api/imports/" + job.ID
	authRequest[domain.ImportJob](t, f.admin, http.MethodPost, url+"/commit", input, ws, http.StatusAccepted)
	if got := waitSizeImport(t, f, job.ID); got.Status != "failed" {
		t.Fatalf("status %s", got.Status)
	}
	if err := f.repository.ReloadWorkspace(workspaceFixtureContext(t.Context()), ws); err != nil {
		t.Fatal(err)
	}
	type result struct {
		Status, Error           string
		SuggestedRows, Imported int
	}
	got := authRequest[result](t, f.admin, http.MethodGet, url, nil, ws, http.StatusOK)
	if got.Status != "failed" || got.Error != "This import exceeds the transaction limit. No issues were imported. Upload a smaller file." || got.Imported != 0 || got.SuggestedRows != 0 {
		t.Fatalf("after reload: %+v", got)
	}
	list := authRequest[[]result](t, f.admin, http.MethodGet, f.host.URL+"/api/imports", nil, ws, http.StatusOK)
	if len(list) != 1 || list[0] != got {
		t.Fatalf("list after reload: %+v", list)
	}
	if retry := authRequest[result](t, f.admin, http.MethodPost, url+"/retry", nil, ws, http.StatusOK); retry.Error != "" || retry.SuggestedRows != 0 {
		t.Fatalf("stale guidance: %+v", retry)
	}
	input.Mapping["description"] = "ignored"
	authRequest[domain.ImportJob](t, f.admin, http.MethodPost, url+"/commit", input, ws, http.StatusAccepted)
	if done := waitSizeImport(t, f, job.ID); done.Imported != 40 {
		t.Fatalf("expected all source IDs available, imported %d", done.Imported)
	}
}

func TestImportSizeSourceRows(t *testing.T) {
	f := importSizeFixture(t)
	ws := f.data.Workspace.URLKey
	for _, tc := range []struct {
		name, rows, reason string
		width              int
	}{
		{"duplicates", strings.Repeat("A,dup,,body\n", 40), "", 15000},
		{"linked", "A,x,,body\nB,y,x,body\n", "This import exceeds the transaction limit. Upload a smaller file and keep related issues together.", 300000},
		{"single", "A,z,,body\n", "This one-row import exceeds the transaction limit. Shorten the row or simplify the mapping and try again.", 600000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows := "title,id,parent,notes\n" + strings.ReplaceAll(tc.rows, "body", strings.Repeat("x", tc.width))
			w := sizePreview(t, t.Context(), f, "/api/imports/preview", "issues.csv", rows, "")
			var job domain.ImportJob
			if w.Code != http.StatusCreated || json.Unmarshal(w.Body.Bytes(), &job) != nil {
				t.Fatalf("preview HTTP %d", w.Code)
			}
			input := importCommitInput{TeamID: f.data.Teams[0].ID, Mapping: map[string]string{"title": "title", "description": "notes", "sourceId": "id", "parentId": "parent"}}
			url := f.host.URL + "/api/imports/" + job.ID
			authRequest[domain.ImportJob](t, f.admin, http.MethodPost, url+"/commit", input, ws, http.StatusAccepted)
			result := waitSizeImport(t, f, job.ID)
			if tc.reason == "" {
				if result.Status != "completed" || result.Imported != 1 || len(result.Errors) != 39 {
					t.Fatalf("duplicate handling: %s, %d imported, %d warnings", result.Status, result.Imported, len(result.Errors))
				}
			} else if result.Status != "failed" || result.Error != tc.reason || result.SuggestedRows != 0 {
				t.Fatalf("status %s, guidance %q, %d rows", result.Status, result.Error, result.SuggestedRows)
			}
		})
	}
}

func TestImportSizeEstimate(t *testing.T) {
	var sizes importSizeCache
	job := domain.ImportJob{ID: "import_12345678901234567890", UserID: "user_12345678901234567890", Headers: []string{"name", "notes"}, RowsTotal: 5000}
	row := map[string]string{"name": "Work item", "notes": strings.Repeat("x", 2000)}
	for range job.RowsTotal {
		job.Rows = append(job.Rows, row)
	}
	input := importCommitInput{TeamID: "team_12345678901234567890", Mapping: map[string]string{"title": "name", "description": "notes"}}
	const limit = 32 << 20
	if sizes.exceeds(job, input, limit) {
		t.Fatal("a cache miss must defer to the worker")
	}
	sizes.remember(job, 20000)
	if !sizes.exceeds(job, input, limit) {
		t.Fatal("expected the mapped issue writes to exceed the limit")
	}
	for _, field := range []string{"sourceId", "parentId"} {
		input.Mapping[field] = "name"
		if sizes.exceeds(job, input, limit) {
			t.Fatalf("must defer %s to the worker", field)
		}
		delete(input.Mapping, field)
	}
	job.ID = "skipped"
	job.Rows[0] = map[string]string{"name": "", "notes": "skipped"}
	sizes.remember(job, 20000)
	if sizes.exceeds(job, input, limit) {
		t.Fatal("must defer skipped rows to the worker")
	}
	job.ID = "capped"
	job.Rows = []map[string]string{{"name": "title", "notes": strings.Repeat("字", 200000)}}
	job.RowsTotal = 1
	sizes.remember(job, 20000)
	if sizes.exceeds(job, input, importTestBytes) {
		t.Fatal("the capped index fits beside the multibyte description")
	}
}

func TestImportSizeUncertainRows(t *testing.T) {
	f := importSizeFixture(t)
	ws := f.data.Workspace.URLKey
	run := func(body string, mapping map[string]string) domain.ImportJob {
		t.Helper()
		w := sizePreview(t, t.Context(), f, "/api/imports/preview", "issues.csv", body, "")
		var job domain.ImportJob
		if w.Code != http.StatusCreated || json.Unmarshal(w.Body.Bytes(), &job) != nil {
			t.Fatalf("preview HTTP %d", w.Code)
		}
		url := f.host.URL + "/api/imports/" + job.ID
		input := importCommitInput{TeamID: f.data.Teams[0].ID, Mapping: mapping}
		authRequest[domain.ImportJob](t, f.admin, http.MethodPost, url+"/commit", input, ws, http.StatusAccepted)
		return waitSizeImport(t, f, job.ID)
	}
	check := func(job domain.ImportJob, reason string) {
		t.Helper()
		if job.Status != "failed" || job.Imported != 0 || job.Error != reason || job.SuggestedRows != 0 {
			t.Fatalf("status %s imported %d error %q suggested %d", job.Status, job.Imported, job.Error, job.SuggestedRows)
		}
	}
	const smaller = "This import exceeds the transaction limit. No issues were imported. Upload a smaller file."
	const skipped = "This import exceeds the transaction limit. Remove duplicates or correct skipped rows. Shorten long fields or split the file."
	ids := map[string]string{"title": "title", "sourceId": "id", "description": "notes"}
	t.Run("uneven descriptions", func(t *testing.T) {
		check(run("title,id,notes\nA,first,"+strings.Repeat("x", 600000)+"\nA,second,y\n", ids), smaller)
	})
	t.Run("long field and skipped duplicate", func(t *testing.T) {
		check(run("title,id,notes\nA,fresh,"+strings.Repeat("x", 600000)+"\nB,fresh,y\n", ids), skipped)
	})
	t.Run("embedded labels", func(t *testing.T) {
		labels := make([]string, 300)
		for i := range labels {
			labels[i] = fmt.Sprintf("L%03d", i+1)
		}
		check(run("title,labels\n"+strings.Repeat("A,"+strings.Join(labels, ";")+"\n", 40), map[string]string{"title": "title", "labels": "labels"}), smaller)
	})
	t.Run("duplicate warnings", func(t *testing.T) {
		line := "A," + strings.Repeat("x", 160) + "\n"
		body := "title,id\n" + strings.Repeat(line, 3500)
		check(run(body, ids), skipped)
		if job := run("title,id\n"+line, ids); job.Status != "completed" || job.Imported != 1 {
			t.Fatalf("single source status %s imported %d", job.Status, job.Imported)
		}
		check(run(body, ids), skipped)
	})
}

func TestImportSizeUploadLimit(t *testing.T) {
	f := importSizeFixture(t)
	const path = "/api/imports/preview"
	for _, key := range []string{"", "upload-size"} {
		for _, size := range []int{(20 << 20) + (1 << 19), 21 << 20} {
			const prefix = "title,notes\nA,"
			w := sizePreview(t, t.Context(), f, path, "issues.csv", prefix+strings.Repeat("x", size-len(prefix)), key)
			var refusal apiErrorBody
			if w.Code != http.StatusRequestEntityTooLarge || json.Unmarshal(w.Body.Bytes(), &refusal) != nil || refusal.Code != apiErrorInvalidInput || refusal.Type != apiErrorInvalidInput || refusal.Error != "Upload a file of 20 MiB or less." {
				t.Fatalf("size %d keyed %v HTTP %d: %s", size, key != "", w.Code, w.Body)
			}
		}
		r := draftRequest(t.Context(), f, f.admin, http.MethodPost, path, "--bad\r\ninvalid header\r\n")
		r.Header.Set("Content-Type", "multipart/form-data; boundary=bad")
		if key != "" {
			r.Header.Set("Idempotency-Key", key)
		}
		w := httptest.NewRecorder()
		f.host.Config.Handler.ServeHTTP(w, r)
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "invalid import file") {
			t.Fatalf("malformed keyed %v HTTP %d: %s", key != "", w.Code, w.Body)
		}
	}
}
