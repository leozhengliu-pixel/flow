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
	actor, token := rotationMember(t, f, true)
	view := coldIncrementalReloadedView(t, f, ws)
	if valid, err := f.SessionValid(t.Context(), token, actor.ID); err != nil || !valid {
		t.Fatalf("initial session valid=%v err=%v", valid, err)
	}
	ctx := WithProjectResourceSession(summaryEditContext(t.Context(), actor), token, allowProjectFixtureMethod)
	if err := f.Logout(t.Context(), token); err != nil {
		t.Fatal(err)
	}
	ctx = context.WithValue(ctx, summaryFallbackKey{}, summaryFallback{project: summaryProjectID})
	var order []string
	ctx = WithSQLStatementObserver(ctx, func(q string) {
		switch {
		case strings.Contains(q, "email_verified_at,active,deleted_at FROM auth_users WHERE id="):
			order = append(order, "account")
		case strings.Contains(q, "SELECT created_at,expires_at FROM auth_sessions WHERE token_hash="):
			order = append(order, "session")
		case strings.Contains(q, "THEN data ELSE NULL END FROM workspace_states WHERE workspace_key="):
			order = append(order, "root")
			return
		default:
			return
		}
		if f.dialect != "sqlite" && !strings.HasSuffix(q, " FOR SHARE") {
			t.Errorf("missing shared lock on %s", order[len(order)-1])
		}
	})
	summary := "updated summary"
	err := view.MutateWorkspaceScopedWithAggregate(ctx, ws, "project.updated", domain.ProjectMutationInput{Summary: &summary}, MetadataRecordScope{Write: []RecordKey{{"projects", summaryProjectID}}}, func(data *domain.Bootstrap) (string, error) {
		// The resident reader may prepare a private copy before the write transaction.
		if len(order) != 0 || len(data.Projects) != 1 || data.Projects[0].ID != summaryProjectID {
			t.Fatalf("unexpected summary callback after %v", order)
		}
		data.Projects[0].Summary = summary
		return summaryProjectID, nil
	})
	if !errors.Is(err, ErrAuthForbidden) || strings.Join(order, ",") != "account,session" {
		t.Fatalf("order %v, error %v", order, err)
	}
	var events int
	if err := f.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND event_type='project.updated' AND aggregate_id=?", f.data.Workspace.ID, summaryProjectID).Scan(&events); err != nil {
		t.Fatal(err)
	}
	if events != 0 || documentPointStoredProject(t, f, summaryProjectID).Summary != "" {
		t.Fatal("refused summary changed the project or event log")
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

func (c *logoutRetryConnection) Begin() (driver.Tx, error) { return c, nil }
func (*logoutRetryConnection) Commit() error               { return nil }
func (*logoutRetryConnection) Rollback() error             { return nil }

func TestSCIMDeprovisionAccountBeforeSuspension(t *testing.T) {
	f := journalScaleDatabase(t)
	ws := f.data.Workspace.ID
	user, err := f.ProvisionSCIMUser(t.Context(), ws, "account-order", "order-"+ws, "Order", "account-order-"+ws+"@example.test", "", "member", true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx := context.Background()
		if err := f.ErasePersonFromWorkspace(ctx, f.data.Workspace.URLKey, user.User.ID); err != nil {
			t.Errorf("clean up suspended membership: %v", err)
		}
		if err := f.EraseAccount(ctx, user.User.ID); err != nil {
			t.Errorf("clean up directory account: %v", err)
		}
	})
	createScopedTeam(t, f.SQLiteStore, f.data.Workspace.URLKey, "account-order")
	if _, err := f.db.ExecContext(t.Context(), `INSERT INTO team_memberships(workspace_id,team_id,user_id,role,joined_at,origin) VALUES(?,?,?,'member','2026-01-01','manual')`, ws, "account-order", user.User.ID); err != nil {
		t.Fatal(err)
	}
	account, suspended := false, false
	var sessions, membership, teams, workspace bool
	ctx := WithSQLStatementObserver(t.Context(), func(q string) {
		if strings.Contains(q, "FOR UPDATE") {
			switch {
			case strings.Contains(q, "FROM auth_sessions"):
				sessions = true
			case strings.Contains(q, "FROM workspace_memberships"):
				membership = sessions
			case strings.Contains(q, "FROM team_memberships"):
				teams = membership
			case strings.Contains(q, "FROM workspace_states"):
				workspace = teams
			}
		}
		if strings.Contains(q, "SELECT epoch FROM workspace_authz_epochs") && strings.Contains(q, "FOR UPDATE") && !workspace {
			t.Error("epoch lock before workspace locks")
		}
		if strings.Contains(q, "UPDATE auth_users SET active=0") {
			if account || f.dialect != "sqlite" && !workspace {
				t.Error("expected one account change after session, membership, team and workspace locks")
			}
			account = true
		}
		if strings.Contains(q, "UPDATE workspace_memberships SET status='suspended'") {
			suspended = true
			if !account {
				t.Error("suspended before account epochs")
			}
		}
	})
	if _, err := f.DeprovisionSCIMUser(ctx, ws, user.User.ID); err != nil || !suspended {
		t.Fatalf("suspended=%v err=%v", suspended, err)
	}
}
