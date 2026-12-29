package store

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// awaitRowLockWait returns once a transaction waits for another one's row
// lock, or when done closes first. The database itself is the barrier.
func awaitRowLockWait(t *testing.T, repo *SQLiteStore, done <-chan struct{}) bool {
	t.Helper()
	return awaitRowLockWaiters(t, repo, 1, done)
}

func awaitRowLockWaiters(t *testing.T, repo *SQLiteStore, count int, done <-chan struct{}) bool {
	t.Helper()
	// Use the current waiter count, available to ordinary database accounts.
	query := "SELECT CAST(VARIABLE_VALUE AS SIGNED) FROM performance_schema.global_status WHERE VARIABLE_NAME='Innodb_row_lock_current_waits'"
	if repo.dialect == "postgres" {
		query = "SELECT COUNT(*) FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock'"
	}
	return awaitLockCount(t, repo, query, count, done)
}

// Both writers share one fixture pool. Identify every connection before
// starting either transaction, then require a wait between two of them.
func fixtureLockWait(t *testing.T, ctx context.Context, repo *SQLiteStore) func(<-chan struct{}) bool {
	t.Helper()
	identity := "SELECT PS_CURRENT_THREAD_ID()"
	if repo.dialect == "postgres" {
		identity = "SELECT pg_backend_pid()"
	}
	var ids []string
	for range repo.db.Stats().MaxOpenConnections {
		conn, err := repo.db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		var id int64
		if err := conn.QueryRowContext(ctx, identity).Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, strconv.FormatInt(id, 10))
	}
	list := strings.Join(ids, ",")
	// Match the live wait directly. The transaction table can describe
	// a different instant from the two thread IDs on the wait.
	query := `SELECT COUNT(*) FROM performance_schema.data_lock_waits
		WHERE requesting_thread_id IN (` + list + `) AND blocking_thread_id IN (` + list + `)`
	if repo.dialect == "postgres" {
		query = `SELECT COUNT(*) FROM pg_stat_activity WHERE pid IN (` + list + `)
			AND pg_blocking_pids(pid) && ARRAY[` + list + `]`
	}
	return func(done <-chan struct{}) bool {
		t.Helper()
		return awaitLockCount(t, repo, query, 1, done)
	}
}

func awaitLockCount(t *testing.T, repo *SQLiteStore, query string, count int, done <-chan struct{}) bool {
	t.Helper()
	deadline := time.After(20 * time.Second)
	for {
		var waiting int
		if err := repo.db.QueryRowContext(t.Context(), query).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting >= count {
			return true
		}
		select {
		case <-done:
			return false
		case <-deadline:
			t.Fatal("no transaction reached the row lock")
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// crossRowLocks runs two transactions that each take a first and a second
// lock. The second one starts while the first holds only its first lock, and
// the first one goes on when the second has either finished its first step or
// waits. Transactions that follow one order always both finish.
func crossRowLocks(t *testing.T, repo *SQLiteStore, first, second [2]func(*sqlTx) error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	begin := func() *sqlTx {
		tx, err := repo.db.BeginTx(ctx, repo.recordTxOptions())
		if err != nil {
			t.Fatal(err)
		}
		return tx
	}
	a, b := begin(), begin()
	defer a.Rollback()
	defer b.Rollback()
	if err := first[0](a); err != nil {
		t.Fatalf("first step: %v", err)
	}
	entered, result := make(chan struct{}), make(chan error, 1)
	go func() {
		err := second[0](b)
		close(entered)
		if err == nil {
			err = second[1](b)
		}
		if err == nil {
			err = b.Commit()
		} else {
			_ = b.Rollback()
		}
		result <- err
	}()
	waiting := awaitRowLockWait(t, repo, entered)
	if !waiting {
		// Its first lock was free. Let it reach the one the first holds.
		finished := make(chan struct{})
		go func() {
			err := <-result
			result <- err
			close(finished)
		}()
		awaitRowLockWait(t, repo, finished)
	}
	err := first[1](a)
	if err == nil {
		err = a.Commit()
	} else {
		_ = a.Rollback()
	}
	if err = errors.Join(err, <-result); err != nil {
		t.Fatalf("the two lock orders form a cycle: %v", err)
	}
}

type rowLock struct {
	query string
	args  []any
}

// requireLockOrder holds one row while write runs. Once write waits for it,
// a row that comes later in the global order must still be free: the holder
// of the first row may be about to take it.
func requireLockOrder(t *testing.T, f scaleFixture, held, later rowLock, write func() error) {
	t.Helper()
	requireWhileRowLocked(t, f, held, func(peer *sqlTx) error {
		return lockRows(t.Context(), peer, later.query+" FOR UPDATE NOWAIT", later.args...)
	}, write)
}

func requireWhileRowLocked(t *testing.T, f scaleFixture, held rowLock, probe func(*sqlTx) error, write func() error) {
	t.Helper()
	if f.dialect == "sqlite" {
		t.Skip("SQLite has one writer")
	}
	peer := beginFenceTx(t, f.SQLiteStore)
	if err := lockRows(t.Context(), peer, held.query+" FOR UPDATE", held.args...); err != nil {
		t.Fatal(err)
	}
	done, result := make(chan struct{}), make(chan error, 1)
	go func() {
		defer close(done)
		result <- write()
	}()
	if !awaitRowLockWait(t, f.SQLiteStore, done) {
		t.Fatalf("the write did not wait for the held row: %v", <-result)
	}
	order := probe(peer)
	if err := peer.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(order, <-result); err != nil {
		t.Fatal(err)
	}
}

func epochRow(f scaleFixture) rowLock {
	return rowLock{"SELECT epoch FROM workspace_authz_epochs WHERE workspace_id=?", []any{f.data.Workspace.ID}}
}

// Materialize the epoch: NOWAIT cannot probe a row that does not exist.
func lockOrderFixture(t *testing.T) (scaleFixture, *SQLiteStore, string) {
	t.Helper()
	f, view, workspace := coldIncrementalFixture(t)
	if _, err := f.db.ExecContext(t.Context(), "INSERT INTO workspace_authz_epochs(workspace_id,epoch) VALUES(?,0) ON CONFLICT(workspace_id) DO NOTHING", f.data.Workspace.ID); err != nil {
		t.Fatal(err)
	}
	return f, view, workspace
}

func TestLockReferencedRecords(t *testing.T) {
	f, _, workspace := coldIncrementalFixture(t)
	a, b := RecordKey{"projects", "ci-project-00"}, RecordKey{"projects", "ci-project-01"}
	state, gone := RecordKey{"states", "ci-state-0"}, RecordKey{"labels", "ci-label-gone"}
	tx := beginFenceTx(t, f.SQLiteStore)
	missing, err := lockReferencedRecords(t.Context(), tx, workspace, []RecordKey{state, b, gone, a, b, gone})
	if err != nil || !slices.Equal(missing, []RecordKey{gone}) {
		t.Fatalf("missing %v: %v", missing, err)
	}
	if _, err := lockReferencedRecords(t.Context(), tx, workspace, []RecordKey{{"states", ""}, {"", "x"}}); !errors.Is(err, ErrMetadataRecordQuery) {
		t.Fatalf("invalid key: %v", err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if f.dialect == "sqlite" {
		return
	}
	// The caller's order does not matter: each transaction starts with the
	// smallest key it needs.
	lock := func(update bool, keys ...RecordKey) func(*sqlTx) error {
		return func(tx *sqlTx) error {
			_, err := lockRecordRows(t.Context(), tx, workspace, keys, update)
			return err
		}
	}
	crossRowLocks(t, f.SQLiteStore,
		[2]func(*sqlTx) error{lock(false, a), lock(false, state, b)},
		[2]func(*sqlTx) error{lock(true, state, b, a), lock(true, a)})
}

// An imported project can have an ID no row can hold. Its collection then
// stays in the workspace row. Deleting it must work, and must hold that row
// when it commits.
func TestDeleteProjectWithOverlongID(t *testing.T) {
	project := "imported-" + strings.Repeat("x", 192)
	remove := func(data *domain.Bootstrap) error {
		data.Projects = slices.DeleteFunc(data.Projects, func(v domain.Project) bool { return v.ID == project })
		return nil
	}
	for name, scope := range map[string]func(context.Context) context.Context{
		"full replace": func(ctx context.Context) context.Context { return ctx },
		"scope": func(ctx context.Context) context.Context {
			return WithMutationScope(ctx, MutationScope{ProjectIssues: []string{project}, Retires: []RecordKey{{"projects", project}}})
		},
		"project records": func(ctx context.Context) context.Context {
			ctx = WithMutationScope(ctx, MutationScope{ProjectIssues: []string{project}, Retires: []RecordKey{{"projects", project}}})
			return WithProjectRecordSelection(ctx, func(domain.Bootstrap) (MetadataRecordScope, bool) {
				return MetadataRecordScope{Write: []RecordKey{{"projects", project}}}, true
			})
		},
	} {
		t.Run(name, func(t *testing.T) {
			f, _, workspace := coldIncrementalFixture(t)
			ctx := WithColdWork(t.Context(), "overlong project")
			if err := f.MutateWorkspace(ctx, workspace, "project.created", project, nil, func(data *domain.Bootstrap) error {
				data.Projects = append(data.Projects, domain.Project{ID: project, Name: "Imported"})
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			deletions, held := 0, false
			f.db.commitHooks.Store(&commitHooks{beforeCommit: func(tx *sqlTx) {
				var events int
				if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM domain_events WHERE event_type='project.deleted' AND aggregate_id=?`, eventAggregateKey(project)).Scan(&events); err != nil {
					tx.writeErr = err
				}
				if events == 0 {
					return
				}
				// Later transactions, such as the event sequencer's, see the
				// committed event too.
				if deletions++; deletions == 1 && f.dialect != "sqlite" {
					var id string
					err := f.db.QueryRowContext(ctx, `SELECT workspace_id FROM workspace_states WHERE workspace_key=? FOR UPDATE NOWAIT`, workspace).Scan(&id)
					code := DatabaseErrorCode(err)
					held = code == "mysql_3572" || code == "postgres_55P03"
				}
			}})
			defer f.db.commitHooks.Store(nil)
			err := f.MutateWorkspace(scope(ctx), workspace, "project.deleted", project, nil, remove)
			f.db.commitHooks.Store(nil)
			if err != nil {
				t.Fatal(err)
			}
			if deletions == 0 || !held && f.dialect != "sqlite" {
				t.Fatalf("deletion commits=%d, workspace row locked=%t", deletions, held)
			}
			data, err := f.coldReceiver().loadWorkspaceState(ctx, workspace)
			if err != nil {
				t.Fatal(err)
			}
			if len(data.Projects) == 0 || slices.ContainsFunc(data.Projects, func(v domain.Project) bool { return v.ID == project }) {
				t.Fatalf("%d projects after the deletion", len(data.Projects))
			}
		})
	}
}

func TestLockRecordRowsKeyValidity(t *testing.T) {
	f, _, workspace := lockOrderFixture(t)
	overlong := RecordKey{"projects", strings.Repeat("x", 192)}
	for _, test := range []struct {
		key RecordKey
		err error
	}{
		{overlong, nil},
		{RecordKey{"projects", overlong.ID + "\x00"}, ErrMetadataRecordQuery},
		{RecordKey{"projects", "a\x00"}, ErrMetadataRecordQuery},
		{RecordKey{"", overlong.ID}, ErrMetadataRecordQuery},
	} {
		tx, err := f.db.BeginTx(t.Context(), f.recordTxOptions())
		if err != nil {
			t.Fatal(err)
		}
		present, err := lockRecordRows(t.Context(), tx, workspace, []RecordKey{test.key}, true)
		if !errors.Is(err, test.err) || present[test.key] {
			t.Errorf("key of %d bytes in %q: present=%t err=%v, want %v", len(test.key.ID), test.key.Kind, present[test.key], err, test.err)
		}
		if err := tx.Rollback(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestBatchRowLockOrder(t *testing.T) {
	f := journalScaleDatabase(t)
	tx := beginFenceTx(t, f.SQLiteStore)
	defer tx.Rollback()
	workspace := f.data.Workspace.URLKey
	keys := []string{"Z-key", "a-key"}
	var orders []string
	ctx := WithSQLStatementObserver(t.Context(), func(q string) {
		if strings.Contains(q, " FOR UPDATE") || strings.Contains(q, " FOR SHARE") {
			_, order, _ := strings.Cut(q, " ORDER BY ")
			orders = append(orders, order)
		}
	})
	if _, err := lockStoredMetadataRecords(ctx, tx, workspace, "projects", keys); err != nil {
		t.Fatal(err)
	}
	if _, err := oauthPolicyMetadata(ctx, tx, workspace, fenceLock(tx, false)); err != nil {
		t.Fatal(err)
	}
	if err := checkNewIssueLabelReferences(ctx, tx, workspace, slices.Clone(keys)); err != nil {
		t.Fatal(err)
	}
	if _, err := f.loadIssueRecordsByID(ctx, tx, workspace, keys, true); err != nil {
		t.Fatal(err)
	}
	if err := lockIssuePermissions(ctx, tx, workspace, keys); err != nil {
		t.Fatal(err)
	}
	if err := lockProgressJobsForMove(ctx, tx, workspace); err != nil {
		t.Fatal(err)
	}
	var want []string
	switch f.dialect {
	case "postgres":
		want = []string{
			`record_key COLLATE "C" FOR UPDATE`,
			`field COLLATE "C",record_key COLLATE "C" FOR SHARE`,
			`record_key COLLATE "C" FOR SHARE`,
			`label_id COLLATE "C" FOR SHARE`,
			`id COLLATE "C" FOR UPDATE`,
			`issue_id COLLATE "C",subject_type COLLATE "C",subject_id COLLATE "C" FOR UPDATE`,
			`id COLLATE "C" FOR UPDATE NOWAIT`,
		}
	case "mysql":
		want = []string{
			"record_key FOR UPDATE", "field,record_key FOR SHARE", "record_key FOR SHARE", "label_id FOR SHARE",
			"id FOR UPDATE", "issue_id,subject_type,subject_id FOR UPDATE", "id FOR UPDATE NOWAIT",
		}
	}
	if !slices.Equal(orders, want) {
		t.Errorf("row lock orders %q, want %q", orders, want)
	}
}

func TestLimitedRowLockOrder(t *testing.T) {
	f, parent, child, _ := issueFamilyFixture(t)
	ws := f.data.Workspace.URLKey
	tx := beginFenceTx(t, f.SQLiteStore)
	defer tx.Rollback()
	rows := f.newIssueMutationRows(tx, ws)
	defer rows.Close()
	var statements []string
	ctx := WithSQLStatementObserver(t.Context(), func(q string) { statements = append(statements, q) })
	ids, err := issueDeleteChildren(ctx, tx, ws, []string{parent.ID}, 1001, true)
	if err != nil || !slices.Contains(ids, child.ID) {
		t.Fatalf("child probe %v: %v", ids, err)
	}
	familyCtx := WithSQLStatementObserver(t.Context(), func(q string) {
		if strings.Contains(q, "parent_id=?") && strings.Contains(q, " LIMIT 1001") {
			statements = append(statements, q)
		}
	})
	_, _, order, err := f.loadIssueBatchRows(familyCtx, tx, ws, rows, []string{parent.ID}, domain.IssueUpdateInput{}, true, nil)
	if err != nil || !slices.Contains(order, child.ID) {
		t.Fatalf("child lock %v: %v", order, err)
	}
	if err := selectCommentHistory(ctx, tx, ws, parent.ID, nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := lockNativeDeliveries(ctx, rows, []domain.Notification{{ID: "missing-parent"}}); err != nil {
		t.Fatal(err)
	}
	if err := selectCommentHistory(ctx, tx, ws, parent.ID, map[string]bool{}, rows.owner); err != nil {
		t.Fatal(err)
	}
	if len(statements) != 5 {
		t.Fatalf("expected five probes, got %q", statements)
	}
	if f.dialect == "postgres" {
		for i, want := range []string{
			"ORDER BY parent_id,id LIMIT ? FOR UPDATE NOWAIT",
			`ORDER BY id LIMIT 1001) ORDER BY id COLLATE "C" FOR UPDATE OF issue_records`,
			"ORDER BY id LIMIT 65",
			`LIMIT 5) ORDER BY resource_id COLLATE "C",id COLLATE "C" FOR UPDATE OF workspace_content_records`,
			`ORDER BY id LIMIT 65) ORDER BY id COLLATE "C" FOR UPDATE OF workspace_content_records`,
		} {
			if !strings.HasSuffix(statements[i], want) || strings.Contains(strings.SplitN(statements[i], " LIMIT ", 2)[0], "COLLATE") {
				t.Errorf("unexpected statement %s", statements[i])
			}
		}
	}
}

// Inspect the first locking statement even on the SQLite suite. Stop at the
// observer, before database/sql sends dialect-specific SQL to the driver.
func firstMySQLLock(t *testing.T, f scaleFixture, run func(context.Context, *sqlTx) error) (string, []any) {
	t.Helper()
	tx := beginFenceTx(t, f.SQLiteStore)
	defer tx.Rollback()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var query string
	var args []any
	ctx = WithSQLStatementArgsObserverForTesting(ctx, func(q string, values []any) {
		query, args = q, values
		cancel()
	})
	if err := run(ctx, &sqlTx{Tx: tx.Tx, database: f.db, dialect: "mysql"}); !errors.Is(err, context.Canceled) || !strings.HasSuffix(query, " FOR UPDATE") {
		t.Fatalf("first locking read: %v", err)
	}
	return query, args
}

func TestMetadataFieldLockOrder(t *testing.T) {
	row := func(ws, field, key string) rowLock {
		return rowLock{"SELECT record_key FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND record_key=?", []any{ws, field, key}}
	}
	t.Run("personal settings", func(t *testing.T) {
		f, view, ws, actor, _ := settingsFenceFixture(t)
		read := func(ctx context.Context, tx *sqlTx) error {
			owner := &ResourceRead{store: view}
			defer owner.Close()
			a := newSmallRecordAttempt(view, tx, owner, ws, copyStamp{}, nil)
			_, err := a.lockPersonalSettings(ctx, actor.ID, &domain.Bootstrap{})
			return err
		}
		query, args := firstMySQLLock(t, f, read)
		if !strings.Contains(query, "field=?") || !slices.Contains(args, any("userSettings")) || slices.Contains(args, any("users")) {
			t.Error("first MySQL read must lock only userSettings")
		}
		count := 0
		ctx := WithSQLStatementObserver(t.Context(), func(string) { count++ })
		write := func() error {
			tx, err := f.db.BeginTx(ctx, f.recordTxOptions())
			if err != nil {
				return err
			}
			defer tx.Rollback()
			return read(ctx, tx)
		}
		want := 1
		if f.dialect == "mysql" {
			want = 2
		}
		if f.dialect == "sqlite" {
			if err := write(); err != nil {
				t.Fatal(err)
			}
		} else {
			requireLockOrder(t, f, row(ws, "userSettings", actor.ID), row(ws, "users", actor.ID), write)
		}
		if count != want {
			t.Fatalf("personal settings reads=%d want %d", count, want)
		}
	})
	t.Run("workspace rename", func(t *testing.T) {
		f, issue := scaleIssuePersistenceFixture(t, nil, nil)
		ws := f.data.Workspace.URLKey
		next := f.data.Workspace
		next.URLKey = ws + "-moved"
		rename := func() error {
			_, err := f.UpdateWorkspace(t.Context(), ws, next)
			return err
		}
		if f.dialect == "sqlite" {
			if err := rename(); err != nil {
				t.Fatal(err)
			}
		} else {
			requireLockOrder(t, f, row(ws, "teamSettings", issue.Team.ID), row(ws, "teams", issue.Team.ID), rename)
		}
		if _, err := f.UpdateWorkspace(t.Context(), next.URLKey, f.data.Workspace); err != nil {
			t.Fatal(err)
		}
	})
}

func TestReplacementMetadataLockOrder(t *testing.T) {
	const kept, retired = "p21-project", "p21-retired"
	projects := []domain.Project{{ID: kept, Name: "Selected", DependencyIDs: []string{retired}}, {ID: retired, Name: "Retired"}}
	f, issue := scaleIssuePersistenceFixture(t, projects, nil)
	ws := f.data.Workspace.URLKey
	remove := func(data *domain.Bootstrap) error {
		data.Projects = slices.DeleteFunc(data.Projects, func(p domain.Project) bool { return p.ID == retired })
		for i := range data.Projects {
			if data.Projects[i].ID == kept {
				data.Projects[i].DependencyIDs = []string{}
			}
		}
		return nil
	}
	query, _ := firstMySQLLock(t, f, func(ctx context.Context, tx *sqlTx) error {
		before := domain.Bootstrap{Workspace: f.data.Workspace, Projects: projects}
		after := domain.Bootstrap{Workspace: f.data.Workspace, Projects: slices.Clone(projects), Issues: []domain.Issue{issue}}
		if err := remove(&after); err != nil {
			return err
		}
		base := &recordBase{issues: map[string]recordFingerprint{issue.ID: {}}}
		return f.persistWorkspaceTx(ctx, tx, ws, &before, &after, nil, nil, base)
	})
	if !strings.Contains(query, "FROM workspace_states ") {
		t.Error("replacement must lock the workspace before its metadata rows")
	}
	write := func() error {
		return f.MutateWorkspace(WithColdWork(t.Context(), "project deletion"), ws, "project.deleted", retired, nil, remove)
	}
	if f.dialect == "sqlite" {
		if err := write(); err != nil {
			t.Fatal(err)
		}
		return
	}
	const projectRow = "SELECT record_key FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND record_key=?"
	requireWhileRowLocked(t, f, rowLock{projectRow, []any{ws, kept}}, func(peer *sqlTx) error {
		if err := lockRows(t.Context(), peer, projectRow+" FOR UPDATE NOWAIT", ws, retired); err != nil {
			return err
		}
		return lockRows(t.Context(), peer, "SELECT id FROM issue_records WHERE workspace_key=? AND id=? FOR UPDATE NOWAIT", ws, issue.ID)
	}, write)
}

// Hold a full cooldown rollover just before its issue scan. A second store's
// scoped tick must wait on the first cycle, before it can select any issues.
func TestSettingsRepairRolloverOrder(t *testing.T) {
	for _, mode := range []string{"two-stores", "expected-epoch", "unchanged-epoch", "lower-extra"} {
		t.Run(mode, func(t *testing.T) { settingsRepairRolloverOrder(t, mode) })
	}
}

func settingsRepairRolloverOrder(t *testing.T, mode string) {
	earlyExtra := "c-extra"
	if mode == "lower-extra" {
		earlyExtra = "0-extra"
	}
	f := journalScaleDatabase(t)
	ws, now := f.data.Workspace.URLKey, utcDay(time.Now().UTC())
	from, to := "a-source", "b-target"
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), ws, "test.seed", "", nil, func(d *domain.Bootstrap) error {
		team := d.Teams[0]
		d.CycleSettings = map[string]domain.CycleSettings{team.ID: {Enabled: true, AutoCreate: true, AutoMigrate: true, CooldownWeeks: 1, UpcomingCount: 1, DurationWeeks: 1}}
		d.Cycles = []domain.Cycle{
			{ID: from, TeamID: team.ID, Number: 1, Status: "current", StartsAt: now.AddDate(0, 0, -7), EndsAt: now.AddDate(0, 0, -1)},
			{ID: to, TeamID: team.ID, Number: 2, Status: "upcoming", StartsAt: now.AddDate(0, 0, 7), EndsAt: now.AddDate(0, 0, 13)},
		}
		d.Issues = []domain.Issue{{ID: "open", Identifier: "ROLL-1", Number: 1, Title: "Open", Version: 1, Team: team, State: d.States[0], Creator: d.Viewer, CycleID: &from, CreatedAt: now.AddDate(0, 0, -3), UpdatedAt: now}}
		if mode != "two-stores" {
			// Deliberately leave two destinations outside the declared scope.
			for i, id := range []string{"d-extra", earlyExtra, "d-extra"} {
				if i < 2 {
					d.Cycles = append(d.Cycles, domain.Cycle{ID: id, TeamID: team.ID, Number: 3 + i, Status: "upcoming"})
				}
				issue := d.Issues[0]
				issue.ID, issue.Identifier, issue.Number = "extra-"+strconv.Itoa(i), "ROLL-"+strconv.Itoa(i+2), i+2
				d.Issues = append(d.Issues, issue)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	full := scaleIssuePersistenceView(t, f, true, false)
	ctx, cancel := context.WithTimeout(ContextWithCycleScheduleMaintenance(scaleResourceOutputContext(t), now), 30*time.Second)
	defer cancel()
	ctx = WithMutationScope(ctx, MutationScope{Resolve: func(d domain.Bootstrap) MutationScope {
		return MutationScope{Retires: []RecordKey{{"cycles", to}, {"cycles", from}}, IssueColumns: []IssueColumnScope{{Column: "cycle_id", Values: []string{from, to}}}}
	}})
	move := func(d *domain.Bootstrap) (string, error) {
		if mode != "unchanged-epoch" {
			d.Cycles[0].Status = "completed"
			d.Cycles[0].UpdatedAt = now
		}
		for i := range d.Issues {
			id := to
			switch d.Issues[i].ID {
			case "extra-0", "extra-2":
				id = "d-extra"
			case "extra-1":
				id = earlyExtra
			}
			d.Issues[i].CycleID, d.Issues[i].UpdatedAt = &id, now
		}
		return "", nil
	}
	run := func(ctx context.Context) error {
		return full.mutateBoundedScopedImageFull(ctx, ws, "cycle.updated", nil, cycleScheduleImageProfile{}, move)
	}
	isBatch := func(q string, args []any) bool {
		return strings.HasPrefix(q, "SELECT record_key FROM workspace_metadata_records ") && strings.HasSuffix(q, " FOR UPDATE") && len(args) == 4 && args[1] == "cycles" && args[2] == from && args[3] == to
	}
	bad := WithSQLStatementArgsObserverForTesting(WithExpectedAuthzEpoch(ctx, "stale"), func(q string, args []any) {
		if (strings.Contains(q, "FROM workspace_metadata_records ") || strings.Contains(q, "FROM issue_records ")) && strings.HasSuffix(q, " FOR UPDATE") {
			t.Error("row locks before epoch check")
		}
	})
	if err := run(bad); !errors.Is(err, ErrResourceAccessChanged) {
		t.Fatalf("stale epoch: %v", err)
	}
	if mode != "two-stores" {
		if mode != "lower-extra" {
			epoch, err := f.AuthzEpoch(ctx, f.data.Workspace.ID)
			if err != nil {
				t.Fatal(err)
			}
			ctx = WithExpectedAuthzEpoch(ctx, epoch)
		}
		var fields, scans int
		var extra []string
		check := WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
			if strings.HasPrefix(q, "SELECT record_key FROM workspace_metadata_records ") && strings.HasSuffix(q, " FOR UPDATE") && len(args) >= 2 && args[1] == "cycles" {
				fields++
				valid := len(args) == 2
				if mode == "lower-extra" {
					valid = isBatch(q, args)
				}
				if !valid || scans != 0 {
					t.Error("unexpected cycle lock shape or order")
				}
			}
			if strings.Contains(q, "field='cycles' AND record_key=?") {
				if fields != 1 || scans != 0 || !strings.HasSuffix(q, " FOR UPDATE NOWAIT") {
					t.Error("unexpected target lock order or mode")
				}
				extra = append(extra, args[1].(string))
			}
			if strings.HasPrefix(q, "SELECT id FROM issue_records ") && strings.HasSuffix(q, " FOR UPDATE") {
				scans++
			}
		})
		if err := run(check); err != nil {
			t.Fatal(err)
		}
		if f.dialect != "sqlite" && (fields != 1 || scans != 1 || !slices.Equal(extra, []string{earlyExtra, "d-extra"})) {
			t.Fatalf("fields=%d scans=%d extras=%v", fields, scans, extra)
		}
	} else if f.dialect == "sqlite" {
		if err := run(ctx); err != nil {
			t.Fatal(err)
		}
	} else {
		peer := scaleIssuePersistenceView(t, f, true, false)
		wait := fixtureLockWait(t, ctx, full)
		held, release, done, other := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
		var firstErr, secondErr error
		var batches, scans int
		first := WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
			if isBatch(q, args) {
				batches++
			}
			if strings.HasPrefix(q, "SELECT id FROM issue_records ") && strings.HasSuffix(q, " FOR UPDATE") {
				scans++
				if batches != 1 {
					t.Errorf("issue scan after %d cycle batches", batches)
				}
				if scans == 1 {
					close(held)
					select {
					case <-release:
					case <-ctx.Done():
					}
				}
			}
		})
		go func() { defer close(done); firstErr = run(first) }()
		select {
		case <-held:
		case <-done:
			t.Fatalf("rollover returned before issue scan: %v", firstErr)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		waiting := make(chan struct{})
		var once sync.Once
		second := WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
			if isBatch(q, args) {
				once.Do(func() { close(waiting) })
			}
			if strings.Contains(q, "FROM issue_records ") {
				select {
				case <-release:
				default:
					t.Error("peer passed the cycle locks before release")
				}
			}
		})
		go func() {
			defer close(other)
			secondErr = peer.mutateBoundedScopedImage(second, ws, "cycle.updated", nil, cycleScheduleImageProfile{}, func(*domain.Bootstrap) (string, error) { return "", ErrNoMutation })
		}()
		func() {
			defer func() { close(release); <-done; <-other }()
			select {
			case <-waiting:
			case <-other:
				t.Fatalf("peer returned before cycle lock: %v", secondErr)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			if !wait(other) {
				t.Fatal("no wait between the two stores")
			}
		}()
		if firstErr != nil || secondErr != nil || batches != 1 || scans != 1 {
			t.Fatalf("full=%v scoped=%v batches=%d scans=%d", firstErr, secondErr, batches, scans)
		}
	}
	if mode != "two-stores" {
		if issue, err := full.IssueRecord(t.Context(), ws, "extra-1"); err != nil || optionalString(issue.CycleID) != earlyExtra {
			t.Fatalf("extra cycle=%q err=%v", optionalString(issue.CycleID), err)
		}
	}
	if issue, err := full.IssueRecord(t.Context(), ws, "open"); err != nil || optionalString(issue.CycleID) != to {
		t.Fatalf("cycle=%q err=%v", optionalString(issue.CycleID), err)
	}
}

func TestSettingsRepairRolloverWorkspace(t *testing.T) {
	f := journalScaleDatabase(t)
	first := f.data.Workspace.URLKey
	second := selectedExtraWorkspace(t, f, first+"-second").Workspace.URLKey
	seed := func(ws string, ids ...string) {
		t.Helper()
		if err := f.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), ws, "test.seed", "", nil, func(d *domain.Bootstrap) error {
			d.Cycles = make([]domain.Cycle, 0, len(ids))
			for i, id := range ids {
				d.Cycles = append(d.Cycles, domain.Cycle{ID: id, TeamID: d.Teams[0].ID, Number: i + 1, Status: "upcoming"})
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	seed(second, "shared", "second-only")
	keys := []RecordKey{{"cycles", "shared"}, {"cycles", "first-only"}, {"cycles", "second-only"}}
	for _, empty := range []bool{false, true} {
		if empty {
			seed(first)
		} else {
			seed(first, "shared", "first-only")
		}
		for _, update := range []bool{false, true} {
			t.Run("empty="+strconv.FormatBool(empty)+"/update="+strconv.FormatBool(update), func(t *testing.T) {
				tx := beginFenceTx(t, f.SQLiteStore)
				tx.rolloverAdded = []domain.Cycle{}
				localReads, suffix := 1, ""
				if f.dialect != "sqlite" {
					localReads, suffix = 0, " FOR SHARE"
					if update {
						suffix = " FOR UPDATE"
					}
					tx.expectedEpoch = &expectedAuthzEpoch{workspaceID: f.data.Workspace.ID}
					if err := lockMetadataFields(t.Context(), tx, first, []string{"cycles"}); err != nil {
						t.Fatal(err)
					}
					if tx.rolloverField == nil || (len(tx.rolloverField) == 0) != empty {
						t.Fatalf("unexpected cached cycles %v", tx.rolloverField)
					}
				}
				check := func(ws string, want [3]bool, reads int) {
					t.Helper()
					count := 0
					ctx := WithSQLStatementArgsObserverForTesting(t.Context(), func(q string, args []any) {
						count++
						if !strings.Contains(q, "record_key IN (") || len(args) < 2 || args[0] != ws || args[1] != "cycles" || !strings.HasSuffix(q, suffix) {
							t.Errorf("unexpected cycle lock for %s: %s", ws, q)
						}
					})
					present, err := lockRecordRows(ctx, tx, ws, keys, update)
					got := [3]bool{present[keys[0]], present[keys[1]], present[keys[2]]}
					if err != nil || got != want || count != reads {
						t.Errorf("%s present=%v reads=%d err=%v, want %v and %d reads", ws, got, count, err, want, reads)
					}
				}
				check(first, [3]bool{!empty, !empty, false}, localReads)
				check(second, [3]bool{true, false, true}, 1)
			})
		}
	}
}
