package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"github.com/jackc/pgx/v5/pgconn"
)

func TestSummaryFallbackSessionOrder(t *testing.T) {
	f, _, ws := coldIncrementalFixture(t)
	actor, _ := rotationMember(t, f, true)
	view := coldIncrementalReloadedView(t, f, ws)
	ctx := WithProjectResourceSession(summaryEditContext(t.Context(), actor), "absent", allowProjectFixtureMethod)
	ctx = context.WithValue(ctx, summaryFallbackKey{}, summaryFallback{project: summaryProjectID})
	var order []string
	ctx = WithSQLStatementObserver(ctx, func(q string) {
		switch {
		case strings.Contains(q, "email_verified_at,active,deleted_at FROM auth_users WHERE id="):
			order = append(order, "account")
		case strings.Contains(q, "SELECT expires_at FROM auth_sessions WHERE token_hash="):
			order = append(order, "session")
		case strings.Contains(q, "THEN data ELSE NULL END FROM workspace_states WHERE workspace_key="):
			order = append(order, "root")
		}
	})
	summary := "updated summary"
	err := view.MutateWorkspaceScopedWithAggregate(ctx, ws, "project.updated", domain.ProjectMutationInput{Summary: &summary}, MetadataRecordScope{Write: []RecordKey{{"projects", summaryProjectID}}}, func(data *domain.Bootstrap) (string, error) {
		t.Fatal("called mutation with missing session")
		return "", nil
	})
	if !errors.Is(err, ErrAuthForbidden) || strings.Join(order, ",") != "account,session" {
		t.Fatalf("order %v, error %v", order, err)
	}
}

func TestSessionEpochTriggerOrder(t *testing.T) {
	checked := false
	for _, spec := range recordJournalTriggerSpecs("postgres") {
		if spec.table == "auth_sessions" && spec.event == "DELETE" {
			checked = true
			before, _, ok := strings.Cut(spec.body, "ON CONFLICT(workspace_id)")
			if !ok || !strings.Contains(before, `ORDER BY workspace_id COLLATE "C"`) {
				t.Fatalf("epoch order in %s: %s", spec.name, spec.body)
			}
		}
	}
	if !checked {
		t.Fatal("missing session delete trigger")
	}
}

type logoutRetryConnector struct {
	accountReadConnector
	deletes int
}
type logoutRetryConnection struct {
	accountReadConnection
	owner *logoutRetryConnector
}

func (c *logoutRetryConnector) Connect(context.Context) (driver.Conn, error) {
	return &logoutRetryConnection{owner: c}, nil
}
func (c *logoutRetryConnection) QueryContext(context.Context, string, []driver.NamedValue) (driver.Rows, error) {
	return nil, sql.ErrNoRows
}
func (c *logoutRetryConnection) ExecContext(_ context.Context, q string, _ []driver.NamedValue) (driver.Result, error) {
	if !strings.Contains(q, "DELETE FROM auth_sessions") {
		return nil, errors.New("unexpected logout statement")
	}
	c.owner.deletes++
	if c.owner.deletes == 1 {
		return nil, &pgconn.PgError{Code: "40P01"}
	}
	return driver.RowsAffected(1), nil
}
func TestLogoutRetriesDeadlock(t *testing.T) {
	connector := new(logoutRetryConnector)
	db := sql.OpenDB(connector)
	defer db.Close()
	s := &SQLiteStore{db: &sqlDatabase{DB: db, dialect: "postgres"}}
	if err := s.Logout(t.Context(), "test"); err != nil || connector.deletes != 2 {
		t.Fatalf("deletes %d, error %v", connector.deletes, err)
	}
}
