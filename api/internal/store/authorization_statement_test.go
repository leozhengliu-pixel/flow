package store

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"flow/api/internal/telemetry"

	"github.com/go-sql-driver/mysql"
)

func TestScaleMySQLAuthorizationCancellation(t *testing.T) {
	config := journalScaleDatabaseConfig(t)
	if config.Driver != "mysql" {
		t.Skip("requires MySQL")
	}
	config.AuthorizationStatementTimeout = 8 * time.Second
	repo, err := OpenDatabaseContext(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	db := repo.db
	const query = "SELECT 1 WHERE SLEEP(10)=0 /* authorization_cancel_fixture */"
	var value int

	t.Run("engine-deadline", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		start := time.Now()
		err := db.DB.QueryRowContext(ctx, "SELECT /*+ MAX_EXECUTION_TIME(100) */ "+query[len("SELECT "):]).Scan(&value)
		var interrupted *mysql.MySQLError
		if !errors.As(err, &interrupted) || interrupted.Number != 3024 {
			t.Fatalf("expected MySQL's statement timeout, got %v", err)
		}
		t.Logf("MySQL independently stopped the statement in %s", time.Since(start))
	})

	t.Run("client-disconnect", func(t *testing.T) {
		finished := make(chan error, 1)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var result int
			finished <- db.scanAuthorizationRow(r.Context(), db, telemetry.AuthorizationWorkspaceRole, telemetry.PresenceWorkspaceRole, query, nil, &result)
		}))
		defer server.Close()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		client := make(chan error, 1)
		go func() {
			response, err := server.Client().Do(request)
			if response != nil {
				response.Body.Close()
			}
			client <- err
		}()
		monitor, stop := context.WithTimeout(t.Context(), 4*time.Second)
		defer stop()
		var threadID uint64
		for {
			err := db.DB.QueryRowContext(monitor, `SELECT ID FROM information_schema.PROCESSLIST
				WHERE ID<>CONNECTION_ID() AND INFO LIKE 'SELECT /*+ MAX_EXECUTION_TIME(%authorization_cancel_fixture%'`).Scan(&threadID)
			if err == nil {
				break
			}
			if !errors.Is(err, sql.ErrNoRows) {
				t.Fatal(err)
			}
			time.Sleep(5 * time.Millisecond)
		}
		start := time.Now()
		cancel()
		deadline, stop := context.WithTimeout(t.Context(), time.Second)
		defer stop()
		select {
		case err := <-finished:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("request context did not reach SQL: %v", err)
			}
		case <-deadline.Done():
			t.Fatal("statement did not return promptly after disconnection")
		}
		for {
			var count int
			err := db.DB.QueryRowContext(deadline, `SELECT COUNT(*) FROM information_schema.PROCESSLIST WHERE ID=?`, threadID).Scan(&count)
			if err != nil {
				t.Fatalf("MySQL retained thread %d after disconnect: %v", threadID, err)
			}
			if count == 0 {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		if err := <-client; !errors.Is(err, context.Canceled) {
			t.Fatalf("client did not cancel: %v", err)
		}
		t.Logf("running MySQL thread %d disappeared in %s (statement bound %s)", threadID, time.Since(start), config.AuthorizationStatementTimeout)
	})
}
