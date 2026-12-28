package store

import (
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"
)

// freshExternalDatabase creates an empty database next to the one named by
// FLOW_TEST_DATABASE_URL (the URL's user needs CREATE DATABASE) and returns
// its URL. The database is dropped when the test ends.
func freshExternalDatabase(t *testing.T) (driver, databaseURL string) {
	t.Helper()
	driver, base := strings.ToLower(os.Getenv("FLOW_TEST_DATABASE_DRIVER")), os.Getenv("FLOW_TEST_DATABASE_URL")
	if driver == "" || base == "" {
		t.Skip("external database configuration is not set")
	}
	if driver == "postgresql" {
		driver = "postgres"
	}
	parsed, err := url.Parse(base)
	if err != nil || parsed.Host == "" {
		t.Skip("FLOW_TEST_DATABASE_URL is not a URL")
	}
	sqlDriver, adminDSN := "pgx", base
	if driver == "mysql" {
		sqlDriver = "mysql"
		if adminDSN, err = mysqlDSN(base); err != nil {
			t.Fatal(err)
		}
	}
	admin, err := sql.Open(sqlDriver, adminDSN)
	if err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("flow_startup_%d", time.Now().UnixNano())
	if _, err := admin.Exec("CREATE DATABASE " + name); err != nil {
		admin.Close()
		t.Skipf("cannot create a scratch database: %v", err)
	}
	t.Cleanup(func() {
		defer admin.Close()
		if driver == "postgres" {
			_, _ = admin.Exec(`SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = $1 AND pid <> pg_backend_pid()`, name)
		}
		if _, err := admin.Exec("DROP DATABASE " + name); err != nil {
			t.Logf("drop scratch database %s: %v", name, err)
		}
	})
	parsed.Path = "/" + name
	return driver, parsed.String()
}
