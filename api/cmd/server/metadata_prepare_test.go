package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

// metadataPrepareDatabase is the database the command test prepares: a
// SQLite file, or an empty scratch database next to the one
// FLOW_TEST_DATABASE_DRIVER/URL names (dropped when the test ends), created
// with the server's default character set and collation as an operator's
// database for the app is.
func metadataPrepareDatabase(t *testing.T) store.DatabaseConfig {
	t.Helper()
	driver, base := strings.ToLower(os.Getenv("FLOW_TEST_DATABASE_DRIVER")), os.Getenv("FLOW_TEST_DATABASE_URL")
	if driver == "" || base == "" {
		return store.DatabaseConfig{Driver: "sqlite", Path: filepath.Join(t.TempDir(), "prepare.db")}
	}
	if driver == "postgresql" {
		driver = "postgres"
	}
	parsed, err := url.Parse(base)
	if err != nil || parsed.Host == "" {
		t.Fatalf("FLOW_TEST_DATABASE_URL is not a URL: %v", err)
	}
	sqlDriver, adminDSN := "pgx", base
	if driver == "mysql" {
		sqlDriver, adminDSN = "mysql", parsed.User.String()+"@tcp("+parsed.Host+")/"
	}
	admin, err := sql.Open(sqlDriver, adminDSN)
	if err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("flow_prepare_cmd_%d", time.Now().UnixNano())
	if _, err := admin.Exec("CREATE DATABASE " + name); err != nil {
		admin.Close()
		t.Fatalf("create scratch database: %v", err)
	}
	t.Cleanup(func() {
		defer admin.Close()
		if driver == "postgres" {
			_, _ = admin.Exec(`SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname=$1 AND pid<>pg_backend_pid()`, name)
		}
		if _, err := admin.Exec("DROP DATABASE " + name); err != nil {
			t.Logf("drop scratch database %s: %v", name, err)
		}
	})
	parsed.Path = "/" + name
	return store.DatabaseConfig{Driver: driver, URL: parsed.String(), MaxOpenConns: 4, MaxIdleConns: 2}
}

func metadataPrepareWorkspaces(t *testing.T, repo *store.SQLiteStore, count int) []string {
	t.Helper()
	user, token, err := repo.Register(t.Context(), "Prepare owner", idgen.New("prepare-")+"@example.test", "prepare-fixture-password")
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.VerifyEmail(t.Context(), token); err != nil {
		t.Fatal(err)
	}
	user.EmailVerified = true
	keys := make([]string, 0, count)
	for i := range count {
		data, err := repo.CreateWorkspace(store.ContextWithActor(t.Context(), user), fmt.Sprintf("Prepare %d", i), idgen.New("prepare-"), "us")
		if err != nil {
			t.Fatal(err)
		}
		keys = append(keys, data.Workspace.URLKey)
	}
	return keys
}

// Three workspaces have an older writer's repair markers alongside two current
// workspaces. The command repairs and completes their catalog even when the
// process cannot admit a serving image. A second run has no journal work.
func TestMetadataPrepareCommandReadiesBoundedStart(t *testing.T) {
	config := metadataPrepareDatabase(t)
	repo, err := store.OpenDatabase(config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	keys := metadataPrepareWorkspaces(t, repo, 5)
	if err := repo.Close(); err != nil {
		t.Fatal(err)
	}
	db := rtSQL(t, config)
	defer db.Close()
	parameter := "?"
	if config.Driver == "postgres" {
		parameter = "$1"
	}
	for _, key := range keys[:3] {
		for _, statement := range []string{
			`INSERT INTO record_journal_coverage(workspace_key,phase,last_field,last_key) VALUES(` + parameter + `,0,'','')`,
			`UPDATE metadata_catalog_collections SET last_record_key='',started=0,phase=0,omissions=0,digest='',revision='' WHERE workspace_key=` + parameter,
		} {
			if _, err := db.ExecContext(t.Context(), statement, key); err != nil {
				t.Fatal(err)
			}
		}
	}
	t.Setenv("FLOW_DATABASE_DRIVER", config.Driver)
	t.Setenv("FLOW_DATABASE_PATH", config.Path)
	t.Setenv("FLOW_DATABASE_URL", config.URL)

	var stdout bytes.Buffer
	stderr := &lockedBuffer{}
	t.Setenv("FLOW_METADATA_SOURCE_BYTES", "1")
	inspection, err := store.OpenDatabaseForInspection(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	status, statusErr := inspection.RecordJournalCaptureStatus(t.Context())
	if err := inspection.Close(); err != nil {
		t.Fatal(err)
	}
	if statusErr != nil || !status.Enabled || status.UncoveredWorkspaces != 3 {
		t.Fatalf("inspection before repair = %+v, %v", status, statusErr)
	}
	for run := range 2 {
		stdout.Reset()
		done := make(chan int, 1)
		go func() { done <- metadataPrepare(nil, &stdout, stderr) }()
		var code int
		select {
		case code = <-done:
		case <-time.After(5 * time.Minute):
			t.Fatalf("run %d did not finish", run)
		}
		if code != 0 {
			t.Fatalf("run %d: exit %d, stderr %s, report %s", run, code, stderr.String(), stdout.String())
		}
		var report store.BoundedMetadataPreparation
		if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
			t.Fatalf("report %q: %v", stdout.String(), err)
		}
		if !report.Ready || report.Catalog.Collections == 0 || report.Catalog.Completed != report.Catalog.Collections || len(report.Catalog.Skipped) != 0 || len(report.Uncovered) != 0 {
			t.Fatalf("run %d report %+v", run, report)
		}
		if run == 0 && report.Journal.Repaired != 3 || run == 1 && report.Journal.Workspaces != 0 {
			t.Fatalf("run %d journal %+v", run, report.Journal)
		}
	}
	t.Setenv("FLOW_METADATA_SOURCE_BYTES", "")
	bounded, err := store.OpenDatabase(config)
	if err != nil {
		t.Fatalf("bounded start after metadata-prepare: %v", err)
	}
	defer bounded.Close()
	for _, key := range keys {
		if _, err := bounded.WorkspaceIDForKey(t.Context(), key); err != nil {
			t.Fatalf("repaired workspace unavailable: %v", err)
		}
	}
}
