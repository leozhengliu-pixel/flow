package store

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func projectCustomerScopeFixture(t *testing.T) (scaleFixture, IssueRecordQuery) {
	t.Helper()
	f := journalScaleDatabase(t)
	w := f.data.Workspace
	public := f.data.Teams[0]
	private := domain.Team{ID: "private", Key: "PRV", Private: true}
	parent := "shared-parent"
	project := &domain.ProjectSummary{ID: "page"}
	now := time.Now().UTC()
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), w.URLKey, "test.project_customer_scope", project.ID, nil, func(data *domain.Bootstrap) error {
		data.Teams = append(data.Teams, private)
		data.TeamSettings[private.ID] = domain.TeamSettings{TeamID: private.ID, Access: "private"}
		data.Projects = []domain.Project{{ID: project.ID, TeamIDs: []string{public.ID, private.ID}}, {ID: "other", TeamIDs: []string{private.ID}}}
		data.Issues = []domain.Issue{
			{ID: "old", Identifier: public.Key + "-1", Number: 1, Team: public, Project: project, ArchivedAt: &now},
			{ID: parent, Identifier: "PRV-2", Number: 2, Team: private, Project: &domain.ProjectSummary{ID: "other"}, Permissions: []domain.IssuePermission{{SubjectType: "user", SubjectID: f.data.Viewer.ID, Role: "viewer"}}},
			{ID: "child", Identifier: "PRV-3", Number: 3, Team: private, Project: project, ParentID: &parent},
			{ID: "hidden", Identifier: "PRV-4", Number: 4, Team: private, Project: project},
		}
		data.Customers = []domain.Customer{{ID: "direct"}, {ID: "archived-issue"}, {ID: "shared"}}
		data.CustomerRequests = []domain.CustomerRequest{
			{ID: "r1", ProjectID: project.ID, CustomerID: "direct"},
			{ID: "r2", IssueID: "old", CustomerID: "archived-issue"},
			{ID: "r3", IssueID: "child", CustomerID: "shared"},
			{ID: "r4", IssueID: "hidden"},
			{ID: "r5", IssueID: "old", ArchivedAt: &now},
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return f, IssueRecordQuery{Workspace: w.URLKey, Access: &IssueRecordAccess{WorkspaceID: w.ID, UserID: f.data.Viewer.ID, VisibleTeamIDs: []string{public.ID}}}
}

func TestProjectCustomerSummaryScope(t *testing.T) {
	f, q := projectCustomerScopeFixture(t)
	tx, err := f.db.BeginTx(t.Context(), metadataReadOptions(f.dialect))
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	ctx := context.WithValue(t.Context(), workspaceReadKey{}, workspaceRead{database: f.db, workspace: q.Workspace, reader: tx})
	for _, tc := range []struct {
		name              string
		allowed, archived []string
		want              []string
	}{
		{"member", nil, nil, []string{"direct", "archived-issue", "shared"}},
		{"selected public", q.Access.VisibleTeamIDs, nil, []string{"direct", "archived-issue"}},
		{"selected private", []string{"private"}, nil, []string{"direct", "shared"}},
		{"empty selection", []string{}, nil, []string{"direct"}},
		{"archived team", nil, []string{"private"}, []string{"direct", "archived-issue"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			query, access := q, *q.Access
			access.ArchivedTeamIDs = tc.archived
			query.Access, query.AllowedTeamIDs = &access, tc.allowed
			for _, projects := range [][]string{nil, {"page"}} {
				query.ProjectIDs = projects
				summaries, err := f.ScopedProjectCustomerSummaries(ctx, query)
				s := summaries["page"]
				if err != nil || len(summaries) != 1 || s == nil || s.UnknownCustomer {
					t.Fatalf("projects=%v summary=%+v err=%v", projects, s, err)
				}
				var got []string
				for _, customer := range s.Customers {
					got = append(got, customer.ID)
				}
				if !slices.Equal(got, tc.want) {
					t.Fatalf("projects=%v customers=%v want %v", projects, got, tc.want)
				}
			}
		})
	}
}

// Interpose a bounded wait in the actual projection so the client disconnects
// before MySQL writes its first row. A cancelled Go call alone cannot prove
// the server stopped executing the statement.
func TestProjectCustomerSummaryMySQLDisconnect(t *testing.T) {
	if journalScaleDatabaseConfig(t).Driver != "mysql" {
		t.Skip("requires MySQL")
	}
	f, q := projectCustomerScopeFixture(t)
	q.AllowedTeamIDs = []string{} // one direct request, no linked requests
	for _, tc := range []struct {
		name string
		ids  []string
	}{{"filter", nil}, {"page", []string{"page"}}} {
		t.Run(tc.name, func(t *testing.T) {
			query := q
			query.ProjectIDs = tc.ids
			var statement string
			var args []any
			observe := WithSQLStatementArgsObserverForTesting(t.Context(), func(sql string, values []any) {
				statement, args = sql, slices.Clone(values)
			})
			if _, err := f.ScopedProjectCustomerSummaries(observe, query); err != nil {
				t.Fatal(err)
			}
			const projection = "SELECT r.project_id,r.customer_id,r.important,"
			if !strings.HasPrefix(statement, projection) || !strings.Contains(statement, "WITH RECURSIVE shared_issues") {
				t.Fatal("customer query must start with a taggable SELECT and retain the sharing policy")
			}
			slow := "SELECT SLEEP(10)," + statement[len("SELECT "):]
			finished := make(chan error, 1)
			tag := make(chan string, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
				defer cancel()
				tx, err := f.db.BeginTx(ctx, metadataReadOptions(f.dialect))
				if err != nil {
					finished <- err
					return
				}
				defer tx.Rollback()
				tag <- tx.readTag
				rows, err := tx.QueryContext(ctx, slow, args...)
				if err == nil {
					rows.Next()
					err = rows.Err()
					rows.Close()
				}
				finished <- err
			}))
			defer server.Close()
			ctx, disconnect := context.WithCancel(t.Context())
			defer disconnect()
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL, nil)
			if err != nil {
				t.Fatal(err)
			}
			client := make(chan error, 1)
			go func() {
				response, err := server.Client().Do(req)
				if response != nil {
					response.Body.Close()
				}
				client <- err
			}()
			monitor, stop := context.WithTimeout(t.Context(), 5*time.Second)
			defer stop()
			var marker string
			select {
			case marker = <-tag:
			case err := <-finished:
				t.Fatal(err)
			case <-monitor.Done():
				t.Fatal("request did not start")
			}
			var thread uint64
			for {
				err := f.db.DB.QueryRowContext(monitor, `SELECT ID FROM information_schema.PROCESSLIST
					WHERE ID<>CONNECTION_ID() AND INFO LIKE 'SELECT /*+ MAX_EXECUTION_TIME(%'
					AND LOCATE(?,LEFT(INFO,512))>0 AND STATE='User sleep'`, marker).Scan(&thread)
				if err == nil {
					break
				}
				if !errors.Is(err, sql.ErrNoRows) {
					t.Fatalf("no tagged, deadline-bound customer query: %v", err)
				}
				time.Sleep(5 * time.Millisecond)
			}
			disconnect()
			deadline, cancel := context.WithTimeout(t.Context(), mysqlReadInterruptTimeout+time.Second)
			defer cancel()
			for _, result := range []chan error{client, finished} {
				select {
				case err := <-result:
					if !errors.Is(err, context.Canceled) {
						t.Fatalf("disconnect: %v", err)
					}
				case <-deadline.Done():
					t.Fatal("disconnect did not reach the client and SQL driver")
				}
			}
			for {
				var count int
				if err := f.db.DB.QueryRowContext(deadline, "SELECT COUNT(*) FROM information_schema.PROCESSLIST WHERE ID=? AND COMMAND='Query'", thread).Scan(&count); err != nil {
					t.Fatalf("MySQL retained the disconnected read: %v", err)
				}
				if count == 0 {
					break
				}
				time.Sleep(5 * time.Millisecond)
			}
		})
	}
}
