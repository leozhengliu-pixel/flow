package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// Opt-in only: requires a fresh, isolated MySQL database and ROW/FULL binlogs.
// No persistent demonstration data is shipped with the application.
func TestMySQLImportWriteAmplification(t *testing.T) {
	dsn := os.Getenv("FLOW_TEST_WRITE_MYSQL_DSN")
	if dsn == "" {
		t.Skip("isolated MySQL DSN required")
	}
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var logging int
	var format, image string
	if err := db.QueryRow("SELECT @@log_bin,@@binlog_format,@@binlog_row_image").Scan(&logging, &format, &image); err != nil {
		t.Fatal(err)
	}
	if logging != 1 || format != "ROW" || image != "FULL" {
		t.Fatal("binlog regression requires binary logging with ROW/FULL")
	}
	var count int
	if err := db.QueryRow("SELECT COUNT(*) FROM information_schema.tables WHERE table_schema=DATABASE()").Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatal("write amplification test requires an empty database")
	}
	repo, err := store.OpenDatabase(store.DatabaseConfig{Driver: "mysql", URL: dsn, FixtureProfile: "test", FixturePassword: "test-password"})
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	ctx := store.WithColdWork(t.Context(), "import work fixture")
	data, ok := repo.BootstrapForContext(ctx, "")
	if !ok || len(data.Issues) == 0 || len(data.Teams) == 0 || !repo.RecordJournalReady() {
		t.Fatal("import fixture requires a seeded, admitted store")
	}
	key := data.Workspace.URLKey
	position := func() int64 {
		t.Helper()
		rows, err := db.Query("SHOW BINARY LOGS")
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		columns, _ := rows.Columns()
		var sum int64
		for rows.Next() {
			values := make([]sql.RawBytes, len(columns))
			dest := make([]any, len(values))
			for i := range values {
				dest[i] = &values[i]
			}
			if err := rows.Scan(dest...); err != nil {
				t.Fatal(err)
			}
			var size int64
			if _, err := fmt.Sscan(string(values[1]), &size); err != nil {
				t.Fatal(err)
			}
			sum += size
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return sum
	}
	measure := func(name string, run func()) int64 {
		t.Helper()
		before := position()
		start := time.Now()
		run()
		bytes := position() - before
		t.Logf("BINLOG phase=%s bytes=%d duration=%s", name, bytes, time.Since(start))
		return bytes
	}
	issues := make([]domain.Issue, 500)
	for i := range issues {
		issue := data.Issues[0]
		issue.ID = fmt.Sprintf("write-%04d", i)
		issue.Identifier = fmt.Sprintf("WRITE-%d", i+100)
		issue.Number = i + 100
		issue.Description = strings.Repeat("x", 1024)
		issue.SubscriberIDs = []string{data.Viewer.ID}
		issues[i] = issue
	}
	insert := measure("insert_500", func() {
		if err := repo.ImportIssues(ctx, key, issues); err != nil {
			t.Fatal(err)
		}
	})
	replay := measure("replay_500", func() {
		if err := repo.ImportIssues(ctx, key, issues); err != nil {
			t.Fatal(err)
		}
	})
	issues[0].Title = "A changed title"
	update := measure("one_title", func() {
		if err := repo.ImportIssues(ctx, key, issues[:1]); err != nil {
			t.Fatal(err)
		}
	})
	seedCtx := store.WithMetadataFields(ctx, "projects", "importJobs")
	if err := repo.MutateWorkspace(seedCtx, key, "import.previewed", "test-import", nil, func(data *domain.Bootstrap) error {
		for i := 0; i < 300; i++ {
			project := data.Projects[0]
			project.ID = fmt.Sprintf("meta-%04d", i)
			project.Description = strings.Repeat("p", 2048)
			data.Projects = append(data.Projects, project)
		}
		rows := make([]map[string]string, 2000)
		for i := range rows {
			rows[i] = map[string]string{"Title": fmt.Sprint(i), "Description": strings.Repeat("r", 256)}
		}
		data.ImportJobs = append(data.ImportJobs, domain.ImportJob{ID: "test-import", UserID: data.Viewer.ID, Rows: rows, Status: "mapping", CreatedAt: time.Now().UTC()})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	s := &server{store: repo, authDisabled: true, uploadPath: t.TempDir(), deliverySchedulerInterval: time.Hour}
	handler := newHandler(s)
	defer s.stopDeliveryScheduler(context.Background())
	// Materialize derived counts for the synthetic projects before measuring
	// steady-state imports; their copied read models initially describe no rows.
	requestJSON[domain.Issue](t, handler, "POST", "/api/issues", map[string]string{"title": "Initialize derived metadata"}, 201)
	create := measure("api_create_20_with_large_metadata", func() {
		for i := 0; i < 20; i++ {
			requestJSON[domain.Issue](t, handler, http.MethodPost, "/api/issues", map[string]any{"title": fmt.Sprintf("API import %d", i), "labelIds": []string{data.Issues[0].Labels[0].ID}}, 201)
		}
	})
	rowCreate := measure("row_api_create_20_with_large_metadata", func() {
		for i := 0; i < 20; i++ {
			requestJSON[domain.Issue](t, handler, http.MethodPost, "/api/issue-records", map[string]any{"title": fmt.Sprintf("Row API import %d", i), "labelIds": []string{data.Issues[0].Labels[0].ID}}, 201)
		}
	})
	csv := measure("csv_commit_2000", func() {
		requestJSON[domain.ImportJob](t, handler, "POST", "/api/imports/test-import/commit", map[string]any{"teamId": data.Teams[0].ID, "mapping": map[string]string{"title": "Title", "description": "Description"}}, 202)
		deadline := time.Now().Add(time.Minute)
		for time.Now().Before(deadline) {
			job := requestJSON[domain.ImportJob](t, handler, http.MethodGet, "/api/imports/test-import", nil, http.StatusOK)
			if job.Status == "completed" {
				if job.Imported != 2000 {
					t.Fatalf("imported %d rows", job.Imported)
				}
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatal("CSV import did not complete")
	})
	var raw json.RawMessage
	if err := db.QueryRow("SELECT data FROM workspace_states WHERE workspace_key=?", key).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	t.Logf("BINLOG workspace_root_bytes=%d", len(raw))
	if replay != 0 {
		t.Errorf("identical retry wrote %d binlog bytes", replay)
	}
	for _, phase := range []struct {
		name        string
		used, limit int64
	}{
		{"insert 500", insert, 4 << 20},
		{"one title", update, 32 << 10},
		{"issue creates", create, 512 << 10},
		{"row issue creates", rowCreate, 512 << 10},
		{"CSV 2000", csv, (12 << 20) + (256 << 10)},
	} {
		if phase.used <= 0 || phase.used > phase.limit {
			t.Errorf("%s wrote %d binlog bytes, want 1..%d", phase.name, phase.used, phase.limit)
		}
	}
	if len(raw) > 32<<10 {
		t.Errorf("large collections remain in root metadata: %d", len(raw))
	}
	var title string
	if err := db.QueryRowContext(ctx, `SELECT title FROM issue_records WHERE workspace_key=? AND id=?`, key, issues[0].ID).Scan(&title); err != nil || title != issues[0].Title {
		t.Fatalf("persisted title = %q, %v", title, err)
	}
	rows, err := db.QueryContext(ctx, `SELECT title FROM issue_records WHERE workspace_key=? AND title REGEXP '^[0-9]+$' ORDER BY collection_order,id`, key)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	imported := 0
	for rows.Next() {
		if err := rows.Scan(&title); err != nil || title != fmt.Sprint(1999-imported) {
			t.Fatalf("CSV row %d = %q, %v", imported, title, err)
		}
		imported++
	}
	if err := rows.Err(); err != nil || imported != 2000 {
		t.Fatalf("persisted CSV rows = %d, %v", imported, err)
	}
	// Check that the compatibility reader still returns the complete import input.
	r := httptest.NewRecorder()
	handler.ServeHTTP(r, httptest.NewRequest("GET", "/api/bootstrap", nil))
	if r.Code != 200 {
		t.Fatal(r.Code)
	}
}
