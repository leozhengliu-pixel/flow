package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// Wrap the fixture driver so only the first point read of the parent fails.
type issueParentConnector struct {
	sqlConnector
	parent string
	failed atomic.Bool
}

func (c *issueParentConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.sqlConnector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return issueParentConn{conn.(sqlConn), c}, nil
}

type issueParentConn struct {
	sqlConn
	fixture *issueParentConnector
}

func (c issueParentConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if len(args) == 2 && args[1].Value == c.fixture.parent && strings.Contains(query, "FROM issue_records i WHERE i.workspace_key=") && c.fixture.failed.CompareAndSwap(false, true) {
		return nil, syscall.ECONNRESET
	}
	return c.sqlConn.QueryContext(ctx, query, args)
}

func TestIssueAuthorizationParentReadFailure(t *testing.T) {
	config := journalScaleDatabaseConfig(t)
	f := openJournalScaleDatabase(t, config)
	ws := f.data.Workspace.URLKey
	now := time.Now().UTC()
	parent := domain.Issue{ID: "auth-parent", Identifier: "AUTH-1", Number: 1, Version: 1, Team: f.data.Teams[0], State: f.data.States[0], Creator: f.data.Viewer, CreatedAt: now, UpdatedAt: now}
	child := parent
	child.ID, child.Identifier, child.Number, child.ParentID = "auth-child", "AUTH-2", 2, &parent.ID
	if err := f.ImportIssues(t.Context(), ws, []domain.Issue{parent, child}); err != nil {
		t.Fatal(err)
	}
	view := scaleIssueAuthorizationView(t, f, false)
	_, dsn, _, err := databaseConnection(config, f.dialect)
	if err != nil {
		t.Fatal(err)
	}
	connector := &issueParentConnector{sqlConnector: sqlConnector{f.db.Driver(), dsn, new(atomic.Int64)}, parent: parent.ID}
	pool := sql.OpenDB(connector)
	defer pool.Close()
	view.db = &sqlDatabase{DB: pool, dialect: f.dialect}
	view.db.journalReady.Store(f.db.journalReady.Load())
	request := IssueWriteAuthorizationRequest{Query: IssueRecordQuery{Workspace: ws}, IDs: []string{child.ID}}
	read, err := view.BeginIssueWriteAuthorizationRead(t.Context(), f.data.Viewer.ID, nil, request)
	if !connector.failed.Load() || !errors.Is(err, syscall.ECONNRESET) || read != nil {
		read.Close()
		t.Fatalf("expected parent SQL failure without an authorization result, got %v", err)
	}
	read, err = view.BeginIssueWriteAuthorizationRead(t.Context(), f.data.Viewer.ID, nil, request)
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	if len(read.Data.Issues) != 2 || read.Data.Issues[0].ID != child.ID || read.Data.Issues[1].ID != parent.ID {
		t.Fatal("expected the child and parent on the next authorization read")
	}
}
