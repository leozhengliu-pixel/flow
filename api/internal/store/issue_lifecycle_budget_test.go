package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"

	"flow/api/internal/domain"
)

// Measure rows returned to the driver, including streaming fallback pages
// and version scans. No production instrumentation or argument logging.
type lifecycleCost struct {
	statements, rows, bytes int64
}

type lifecycleProbe struct {
	statements, rows, bytes atomic.Int64
}

func (p *lifecycleProbe) reset() lifecycleCost {
	return lifecycleCost{p.statements.Swap(0), p.rows.Swap(0), p.bytes.Swap(0)}
}

type lifecycleConnector struct {
	base  driver.Driver
	dsn   string
	probe *lifecycleProbe
}

func (c lifecycleConnector) Driver() driver.Driver { return c.base }

func (c lifecycleConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := c.base.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	return &lifecycleConn{conn, c.probe}, nil
}

type lifecycleConn struct {
	driver.Conn
	probe *lifecycleProbe
}

func (c *lifecycleConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	return c.Conn.(driver.ConnBeginTx).BeginTx(ctx, opts)
}

func (c *lifecycleConn) ExecContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	c.probe.statements.Add(1)
	return c.Conn.(driver.ExecerContext).ExecContext(ctx, q, args)
}

func (c *lifecycleConn) QueryContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	c.probe.statements.Add(1)
	rows, err := c.Conn.(driver.QueryerContext).QueryContext(ctx, q, args)
	if err != nil {
		return nil, err
	}
	return lifecycleRows{rows, c.probe}, nil
}

type lifecycleRows struct {
	driver.Rows
	probe *lifecycleProbe
}

func (r lifecycleRows) Next(dest []driver.Value) error {
	if err := r.Rows.Next(dest); err != nil {
		return err
	}
	r.probe.rows.Add(1)
	for _, v := range dest {
		switch x := v.(type) {
		case []byte:
			r.probe.bytes.Add(int64(len(x)))
		case string:
			r.probe.bytes.Add(int64(len(x)))
		case nil:
		default:
			r.probe.bytes.Add(8)
		}
	}
	return nil
}

func lifecycleBudgetProbe(t *testing.T, s *SQLiteStore, config DatabaseConfig) *lifecycleProbe {
	t.Helper()
	dsn := config.URL
	switch config.Driver {
	case "sqlite":
		dsn = sqliteDSN(config.Path)
	case "mysql":
		var err error
		if dsn, err = mysqlDSN(dsn); err != nil {
			t.Fatal(err)
		}
	}
	probe := &lifecycleProbe{}
	replace := func(base **sql.DB) {
		old := *base
		if old == nil {
			return
		}
		pool := sql.OpenDB(lifecycleConnector{old.Driver(), dsn, probe})
		pool.SetMaxOpenConns(old.Stats().MaxOpenConnections)
		*base = pool
		t.Cleanup(func() {
			*base = old
			_ = pool.Close()
		})
	}
	replace(&s.db.DB)
	replace(&s.db.snapshots)
	replace(&s.db.sqliteReads)
	replace(&s.db.critical)
	if old := s.db.journalSQLFlush; old != nil {
		previous := s.db.journalWrites
		t.Cleanup(func() { s.db.journalSQLFlush, s.db.journalWrites = old, previous })
		s.db.journalSQLFlush, s.db.journalWrites = nil, nil
		if err := s.ensureSQLiteRecordJournalCommit(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	return probe
}

func seedLifecycleRows(t *testing.T, f scaleFixture, start, end int) {
	t.Helper()
	tx, err := f.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	team := f.data.Teams[0].ID
	for i := start; i < end; i++ {
		id := fmt.Sprintf("budget-%04d", i)
		put := func(field string, value any) {
			raw, err := json.Marshal(value)
			if err != nil {
				t.Fatal(err)
			}
			key := metadataRecordKey{field, id}
			if err := writeMetadataRecordRow(t.Context(), tx, f.data.Workspace.URLKey, key, metadataRecord{raw, 1000 + i}, nil); err != nil {
				t.Fatal(err)
			}
		}
		put("users", domain.User{ID: id, Name: id, Email: id + "@example.test", Active: true})
		put("projects", domain.Project{ID: id, Name: id, TeamIDs: []string{team}})
		put("labels", domain.IssueLabel{ID: id, Name: id, Scope: team})
		put("cycles", domain.Cycle{ID: id, Name: id, TeamID: team, Status: "completed"})
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func lifecycleBudget(t *testing.T, size int) map[string]lifecycleCost {
	t.Helper()
	config := journalScaleDatabaseConfig(t)
	f := openJournalScaleDatabase(t, config)
	ws, team, actor := f.data.Workspace.URLKey, f.data.Teams[0], f.data.Viewer
	var ids []string
	err := f.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), ws, "test.lifecycle_budget", "", nil, func(data *domain.Bootstrap) error {
		for i := range 10 {
			id := fmt.Sprintf("issue-budget-%d", i)
			ids = append(ids, id)
			data.Issues = append(data.Issues, domain.Issue{ID: id, Identifier: fmt.Sprintf("%s-%d", team.Key, 100+i), Title: id, Team: team, Number: 100 + i, State: data.States[0], Creator: actor, Version: 1})
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	_, token, err := f.createSession(t.Context(), actor)
	if err != nil {
		t.Fatal(err)
	}
	s := documentPointView(t, f)
	// Populate the peer after loading this replica. A single import of
	// 20,000 records can defer journal maintenance to startup repair.
	for start := 0; start < size; start += 100 {
		seedLifecycleRows(t, f, start, min(start+100, size))
	}
	if err := checkRecordJournalCoverage(t.Context(), s.db, ws); err != nil {
		t.Fatal(size, "fixture coverage", err)
	}
	p := &issueCreateFixture{store: s, token: token, data: f.data, input: domain.IssueCreateInput{TeamID: team.ID, Title: "Budget"}}
	probe := lifecycleBudgetProbe(t, s, config)
	result := map[string]lifecycleCost{}
	probe.reset()
	for _, name := range []string{"create", "linked"} {
		project := "budget-0001"
		targets := IssueLifecycleTargets{}
		if name == "linked" {
			p.input.ProjectID, p.input.LabelIDs = &project, []string{"budget-0002"}
			targets.Project, targets.Assignee, targets.Cycle = project, actor.ID, "budget-0003"
		}
		snapshot, err := s.BeginIssueReadSnapshot(t.Context(), ws)
		if err != nil {
			t.Fatal(err)
		}
		_, scope, err := s.IssueQueryAccess(snapshot.Context(), ws, actor.ID)
		if err != nil {
			t.Fatal(err)
		}
		read, err := s.IssueLifecycleAccess(snapshot.Context(), actor.ID, nil, IssueRecordQuery{Workspace: ws, Access: &scope}, targets)
		if err != nil {
			t.Fatal(err)
		}
		if name == "linked" && (len(read.Data.Projects) != 1 || len(read.Data.Cycles) != 1 || len(read.Data.Users) != 1) {
			t.Fatal("admission did not select exactly the referenced records")
		}
		read.Close()
		snapshot.Close()
		_, err = p.create(p.lifecycle(t, "issue.created"), func(data *domain.Bootstrap) error {
			if name == "linked" {
				if len(data.Projects) != 1 || len(data.Labels) != 1 {
					return errors.New("missing project or label")
				}
				data.Issues[0].Project = &domain.ProjectSummary{ID: project, Name: project}
				data.Issues[0].Labels = data.Labels
			}
			return nil
		})
		if err != nil {
			t.Fatal(size, name, err)
		}
		result[name] = probe.reset()
	}
	owned := func(event string) context.Context {
		return WithMetadataOutputOwner(p.lifecycle(t, event), func(close func()) bool { t.Cleanup(close); return true })
	}
	relation := domain.RelationCreateInput{Type: "blocks", RelatedIssueID: ids[1]}
	err = s.MutateWorkspace(owned("issue.relation_added"), ws, "issue.relation_added", ids[0], relation, func(data *domain.Bootstrap) error {
		if len(data.Issues) != 2 {
			return errors.New("missing relation endpoints")
		}
		for i := range data.Issues {
			issue := &data.Issues[i]
			issue.Relations = []domain.IssueRelation{{ID: "budget-relation", IssueID: issue.ID, RelatedIssueID: data.Issues[1-i].ID, Type: "blocks"}}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	result["relation"] = probe.reset()
	priority := 2
	batch := domain.BatchIssueUpdateInput{IssueIDs: ids, Update: domain.IssueUpdateInput{Priority: &priority}}
	ctx := ContextWithIssueBatchUpdate(WithIssueRecordMutations(owned("issue.batch_updated"), ids...), batch.Update)
	err = s.MutateWorkspace(ctx, ws, "issue.batch_updated", "budget-batch", batch, func(data *domain.Bootstrap) error {
		if len(data.Issues) != 10 {
			return errors.New("missing batch rows")
		}
		for i := range data.Issues {
			data.Issues[i].Priority = priority
			data.Issues[i].Version++
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	result["batch"] = probe.reset()
	deletion := &issueDeleteFixture{issueCreateFixture: p, selection: IssueDeleteSelection{ID: ids[9], Principal: actor.ID}}
	if err := deletion.remove(WithIssueRecordMutations(p.lifecycle(t, "issue.deleted"), ids[9]), nil); err != nil {
		t.Fatal(err)
	}
	result["delete"] = probe.reset()
	return result
}

func TestIssueLifecycleSQLBudget(t *testing.T) {
	small, large := lifecycleBudget(t, 50), lifecycleBudget(t, 5000)
	for _, name := range []string{"create", "linked", "relation", "batch", "delete"} {
		a, b := small[name], large[name]
		t.Logf("%s 50 -> 5000, statements %d -> %d, rows %d -> %d, bytes %d -> %d", name, a.statements, b.statements, a.rows, b.rows, a.bytes, b.bytes)
		if a.rows == 0 || b.rows == 0 || b.statements > a.statements+4 || b.rows > a.rows+8 || b.bytes > a.bytes+4096 {
			t.Errorf("%s SQL grew with unrelated records", name)
		}
	}
}
