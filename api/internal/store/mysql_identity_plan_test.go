package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

type identitySQL struct {
	text string
	args []any
}

type identityProbe struct {
	name, match string
	background  bool
	run         func(context.Context) error
	main        func([]any) identitySQL
}

// A path can include auxiliary reads, or finish on a different pool. Capture
// its actual statement and bindings, then isolate the statement on one
// session. No arguments are included in the log.
func TestMySQLIdentityPlans(t *testing.T) {
	config := journalScaleDatabaseConfig(t)
	if config.Driver != "mysql" {
		t.Skip("MySQL session handler counters")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	base, issue := scaleIssuePersistenceFixture(t, []domain.Project{{ID: "p21-project", Name: "Selected"}}, nil)
	lookup := seedIdentityRegistry(t, ctx, base)
	view := scaleIssuePersistenceView(t, base, true, false)
	s := base.SQLiteStore
	registry := scaleIssuePersistenceView(t, base, true, false)
	// Capture before seeding. The test store admits fewer resident
	// descriptors than the SQL plan fixture contains.
	marked := make(map[string]bool)
	keys := []string{base.data.Workspace.URLKey}
	for range 3 {
		extra := selectedExtraWorkspace(t, base, idgen.New("catalog-plan-"))
		keys = append(keys, extra.Workspace.URLKey)
		marked[extra.Workspace.ID] = true
	}
	catalog, err := base.BoundedMetadataViewForWorkspacesForTesting(ctx, keys...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(catalog.releaseMetadataLogicalSources)
	if err := catalog.RefreshWorkspaceCatalog(ctx); err != nil {
		t.Fatal(err)
	}
	catalog.MarkSubscriptionGap()
	for _, key := range catalog.WorkspaceKeys() {
		if !marked[catalog.MustWorkspaceID(key)] {
			catalog.markUnpublished(key)
		}
	}
	var reconnect []identitySQL
	capture := WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
		reconnect = append(reconnect, identitySQL{q, append([]any(nil), args...)})
	})
	if err := catalog.RefreshWorkspaceCatalog(capture); err != nil {
		t.Fatal(err)
	}
	if len(reconnect) != 7 {
		t.Fatalf("captured %d reconnect statements, want 7", len(reconnect))
	}
	batch := reconnect[6]
	if !strings.Contains(batch.text, "FROM record_journal WHERE workspace_id IN (?,?,?) AND seq IS NULL") || len(batch.args) != len(marked) {
		t.Fatalf("expected one journal batch for three marked workspaces, got %s", batch.text)
	}
	for _, arg := range batch.args {
		id, ok := arg.(string)
		if !ok || !marked[id] {
			t.Fatal("unexpected workspace in journal batch")
		}
		delete(marked, id)
	}
	f := seedIdentityPlans(t, ctx, s, false)
	t.Run("reconnect", func(t *testing.T) { f.checkReconnectPlan(t, ctx, reconnect) })
	installRegistryPlanKeys(t, registry, strings.TrimSuffix(f.key, "4999"), 5000, domain.Bootstrap{})
	// Pending key activity keeps the ordinary home lookup.
	for key, source := range registry.metadataResidency.logical {
		registry.markSaveUnpublished(key, source.Stamp().workspaceID, false)
	}
	probes := f.identityProbes(t, ctx)
	probes = append(probes, identityProbe{name: "application-registry", match: registryPlanMatch, run: func(ctx context.Context) error {
		app, err := registry.BeginApplicationAccessRead(WithLiveApplicationPolicy(ctx), lookup, "user")
		if err != nil {
			return err
		}
		defer app.Close()
		if !app.User.Active || app.User.Name != "Registry" || len(app.User.AppScopes) != 1 || app.User.AppScopes[0] != "read" {
			return fmt.Errorf("expected the registered name and read scope")
		}
		return nil
	}})
	probes = append(probes, identityDiscussion(base, view, issue))
	probes = append(probes, f.identityDisplayProbes(base, issue)...)
	bounded := &SQLiteStore{db: s.db, dialect: s.dialect, metadataResidency: newMetadataResidency(), startupLock: s.startupLock}
	probes = append(probes, f.identityRepairProbes(bounded, false)...)
	f.measureIdentityProbes(t, ctx, probes, false)
	t.Run("exact-case", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		f.checkIdentityCase(t, ctx)
	})
	t.Run("settled", func(t *testing.T) {
		f.settleIdentityPlans(t, ctx)
		f.measureIdentityProbes(t, ctx, f.identityRepairProbes(bounded, true), false)
		t.Run("empty-queue", func(t *testing.T) {
			ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
			defer cancel()
			f.checkEmptyQueue(t, ctx)
		})
	})
}

func (f identityPlanFixture) checkReconnectPlan(t *testing.T, ctx context.Context, queries []identitySQL) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	tx, err := f.db.DB.BeginTx(ctx, metadataReadOptions("mysql"))
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	first := identityHandlers(t, ctx, tx)
	before := identityHandlers(t, ctx, tx)
	const workspaces = 5000
	for i, stmt := range queries {
		n, err := identityExecute(ctx, tx, rewriteSQL(stmt.text, "mysql"), textArgs("mysql", stmt.args))
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 && n < workspaces {
			t.Fatalf("catalog rows %d", n)
		}
	}
	var reads int64
	for k, n := range identityHandlers(t, ctx, tx) {
		delta := n - before[k] - (before[k] - first[k])
		if delta < 0 {
			t.Fatalf("unstable counter %s: %d", k, delta)
		}
		reads += delta
	}
	t.Logf("reconnect statements=%d handler reads=%d", len(queries), reads)
	if reads > 40*workspaces {
		t.Fatalf("expected at most %d reads", 40*workspaces)
	}
	for _, stmt := range queries {
		var plan string
		if err := tx.QueryRowContext(ctx, "EXPLAIN ANALYZE FORMAT=TREE "+rewriteSQL(stmt.text, "mysql"), textArgs("mysql", stmt.args)...).Scan(&plan); err != nil {
			t.Fatal(err)
		}
		t.Log(plan)
		journal := strings.Contains(stmt.text, "FROM record_journal WHERE")
		if journal && !strings.Contains(plan, "record_journal_workspace_idx") {
			t.Errorf("expected the workspace and sequence index")
		}
		for _, line := range strings.Split(plan, "\n") {
			line = strings.ToLower(line)
			full := strings.Contains(line, "table scan on ") || strings.Contains(line, "index scan on ")
			if journal && full {
				t.Errorf("full journal scan: %s", line)
			}
			if _, loops, ok := strings.Cut(line, "loops="); ok && full && !strings.HasPrefix(loops, "1)") {
				t.Errorf("repeated scan: %s", line)
			}
		}
	}
}

func TestMySQLDocumentSaveIdentityPlans(t *testing.T) {
	config := journalScaleDatabaseConfig(t)
	if config.Driver != "mysql" {
		t.Skip("MySQL session handler counters")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	s, err := OpenDatabaseContext(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	f := seedIdentityPlans(t, ctx, s, true)
	var workspaces, events, journal int
	if err := s.db.DB.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM workspace_states),(SELECT COUNT(*) FROM domain_events),(SELECT COUNT(*) FROM record_journal)`).Scan(&workspaces, &events, &journal); err != nil {
		t.Fatal(err)
	}
	t.Logf("database totals: %d workspaces, %d events, %d journal rows", workspaces, events, journal)
	var probes []identityProbe
	for _, p := range f.identityProbes(t, ctx) {
		switch p.name {
		case "access", "access-coverage", "write-access", "save-access", "save-split":
			probes = append(probes, p)
		}
	}
	if len(probes) != 5 {
		t.Fatalf("got %d save stamp probes", len(probes))
	}
	f.measureIdentityProbes(t, ctx, probes, true)
}

func (f identityPlanFixture) measureIdentityProbes(t *testing.T, ctx context.Context, probes []identityProbe, compareSave bool) {
	for _, p := range probes {
		if err := ctx.Err(); err != nil {
			t.Fatal(err)
		}
		t.Run(p.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
			defer cancel()
			defer func() {
				if ctx.Err() == context.DeadlineExceeded {
					t.Errorf("%s exceeded its 20s probe deadline", p.name)
				}
			}()
			var observed identitySQL
			for _, phase := range []string{"warm", "capture"} {
				count := 0
				path := WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
					if strings.Contains(q, p.match) {
						if phase == "capture" && observed.text != q {
							t.Errorf("%s: statement changed after warm-up", p.name)
						}
						count++
						observed = identitySQL{q, append([]any(nil), args...)}
					}
				})
				if err := p.run(path); err != nil {
					t.Errorf("%s: %v", phase, err)
				}
				if count != 1 {
					t.Fatalf("%s: expected one %q statement, got %d", phase, p.match, count)
				}
			}
			// A timeout can close the session. Give the next probe its own.
			conn, err := f.db.DB.Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			// Account for any reads SHOW SESSION STATUS itself causes.
			first := identityHandlers(t, ctx, conn)
			overhead := identityHandlers(t, ctx, conn)
			for k := range overhead {
				overhead[k] -= first[k]
			}

			repair := p.name == "repair-count" || p.name == "readiness-list" || p.name == "repair-page"
			measure := func(label string, stmt identitySQL) (int64, int64) {
				t.Helper()
				q := rewriteSQL(stmt.text, "mysql")
				args := textArgs("mysql", stmt.args)
				if strings.Count(q, "?") != len(args) {
					t.Fatalf("%s: %d bindings for %s", label, len(args), q)
				}
				tx, err := conn.BeginTx(ctx, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Rollback()
				before := identityHandlers(t, ctx, tx)
				start := time.Now()
				n, err := identityExecute(ctx, tx, q, args)
				elapsed := time.Since(start)
				if err != nil {
					t.Fatalf("%s: %s: %v", label, q, err)
				}
				if label == "branch" && repair && elapsed >= 2*time.Second {
					t.Errorf("%s took %s, want under 2s", p.name, elapsed)
				}
				delta := identityHandlers(t, ctx, tx)
				var total int64
				for k := range delta {
					delta[k] -= before[k] + overhead[k]
					if delta[k] < 0 {
						t.Fatalf("unstable counter %s: %d", k, delta[k])
					}
					total += delta[k]
				}
				// Roll back before EXPLAIN, which itself executes the read.
				if err := tx.Rollback(); err != nil {
					t.Fatal(err)
				}
				explain := "EXPLAIN ANALYZE FORMAT=TREE "
				if !strings.HasPrefix(q, "SELECT") {
					// MySQL cannot analyze INSERT or single-table UPDATE/DELETE.
					explain = "EXPLAIN FORMAT=JSON "
				}
				var plan string
				if err := conn.QueryRowContext(ctx, explain+q, args...).Scan(&plan); err != nil {
					t.Fatalf("%s %s%s: %v", label, explain, q, err)
				}
				plan = strings.ReplaceAll(plan, tokenHash(f.token), "[session]")
				t.Logf("%s reads=%d result=%d elapsed=%s %v\n%s%s\n%s", label, total, n, elapsed, delta, explain, q, plan)
				return total, n
			}
			reads, n := measure("branch", observed)
			if p.name == "application-registry" && (n != 1 || reads > 50) {
				t.Errorf("registry returned %d rows in %d handler reads, want one row in at most 50", n, reads)
			}
			if (!p.background || p.name == "reload-queued") && reads > n+50 {
				t.Errorf("%s: %d handler reads for %d rows, maximum excess 50\n%s", p.name, reads, n, observed.text)
			}
			if (p.name == "progress-page" || p.name == "progress-mapping") && reads > 10*n+10 {
				t.Errorf("%s: %d reads for %d jobs", p.name, reads, n)
			}
			if compareSave {
				// Restore the two predicates from edcb4b3aa, including the
				// original single workspace binding at the end of the stamp.
				const seek = "workspace_key=? AND workspace_key=CAST(? AS BINARY)"
				if !strings.Contains(observed.text, seek) {
					t.Fatal("save stamp changed, review the edcb4b3aa control")
				}
				q := strings.Replace(observed.text, seek, "workspace_key=CAST(? AS BINARY)", 1)
				q = strings.Replace(q, "q.workspace_id=CAST(workspace_states.workspace_id AS BINARY)", "q.workspace_id=CAST(j.workspace_id AS BINARY)", 1)
				old, count := measure("edcb4b3aa", identitySQL{q, observed.args[:len(observed.args)-1]})
				if count != n || n != 1 {
					t.Errorf("stamp rows %d, old %d", n, count)
				}
				t.Logf("%s branch minus edcb4b3aa: %+d handler reads", p.name, reads-old)
			}
			if p.main != nil {
				old, _ := measure("b92134246", p.main(observed.args))
				limit := old
				switch {
				case repair || p.name == "startup":
					const workspaces = 5000
					limit += 3 * workspaces
				case p.name == "due" || p.name == "due-bounded":
					// Each returned delivery retains one workspace ownership lookup.
					limit += n
				case p.name == "reload-queued":
					// One probe for a journal entry that still awaits its number.
					limit++
				case p.name == "search-repair":
					// The ordered page may read one row past the end of its range.
					limit++
				}
				if p.background && reads > limit {
					t.Errorf("%s: %d reads, main %d, limit %d", p.name, reads, old, limit)
				}
				t.Logf("%s branch minus main: %+d handler reads", p.name, reads-old)
			}
		})
	}
}

func identityHandlers(t *testing.T, ctx context.Context, reader interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}) map[string]int64 {
	t.Helper()
	rows, err := reader.QueryContext(ctx, "SHOW SESSION STATUS LIKE 'Handler_read_%'")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	counters := map[string]int64{}
	for rows.Next() {
		var name string
		var value int64
		if err := rows.Scan(&name, &value); err != nil {
			t.Fatal(err)
		}
		counters[name] = value
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if _, ok := counters["Handler_read_key"]; !ok {
		t.Fatal("missing handler counters")
	}
	return counters
}

func identityExecute(ctx context.Context, tx *sql.Tx, q string, args []any) (int64, error) {
	if strings.HasPrefix(q, "INSERT") || strings.HasPrefix(q, "DELETE") || strings.HasPrefix(q, "UPDATE") {
		result, err := tx.ExecContext(ctx, q, args...)
		if err != nil {
			return 0, err
		}
		return result.RowsAffected()
	}
	if !strings.HasPrefix(q, "SELECT") {
		return 0, fmt.Errorf("unexpected statement")
	}
	rows, err := tx.QueryContext(ctx, q, args...)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	var n int64
	for rows.Next() {
		n++
	}
	return n, rows.Err()
}
