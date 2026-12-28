package main

import (
	"cmp"
	"context"
	"flag"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
	"flow/api/internal/telemetry"
)

// Each removal cleans up the same issues in ordinary 500-issue transactions.
// Give each request its own subscriber so no reset runs between samples.
func TestJournalFlushCost(t *testing.T) {
	if flag.Lookup("test.run").Value.String() != "^"+t.Name()+"$" {
		t.Skip("measure with -run '^TestJournalFlushCost$'")
	}
	useProductionAggregateLookups(t)
	rec, err := telemetry.New(telemetry.Options{Enabled: true, Interval: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	rec.Start()
	defer rec.Close(context.Background())
	for _, size := range []struct{ issues, samples int }{{10, 20}, {20000, 7}} {
		t.Run(fmt.Sprint(size.issues), func(t *testing.T) {
			f, db, users := journalFlushFixture(t, size.issues, size.samples)
			key := f.data.Workspace.URLKey
			var samples []journalFlushSample
			previous := make(map[string]int64)
			readVersions := func() int {
				versions := db.query(t, "SELECT field,record_key,version FROM record_versions WHERE workspace_key=? AND field IN ('issues','issue_field_history') AND deleted=0 ORDER BY field,record_key", key)
				defer versions.Close()
				issues, changed := 0, 0
				for versions.Next() {
					var field, id string
					var version int64
					if err := versions.Scan(&field, &id, &version); err != nil {
						t.Fatal(err)
					}
					old := previous[field+id]
					if version > old {
						changed++
					}
					if field == "issues" {
						if id != fmt.Sprintf("jf%05d", issues) || version <= old {
							t.Fatalf("unexpected issue %s version %d (was %d)", id, version, old)
						}
						issues++
					}
					previous[field+id] = version
				}
				if err := versions.Err(); err != nil {
					t.Fatal(err)
				}
				if issues != size.issues {
					t.Fatalf("got %d issues", issues)
				}
				return changed
			}
			readVersions()
			for _, user := range users {
				path := "/api/teams/" + f.data.Teams[0].ID + "/members/" + user
				r := scaleSmallReadRequest(f, path)
				r.Method = http.MethodDelete
				s := measureJournalFlush(t, rec, f.host.Config.Handler, r)
				rows := db.query(t, "SELECT issue_id FROM issue_subscriber_records WHERE user_id=?", user)
				if rows.Next() || rows.Err() != nil {
					rows.Close()
					t.Fatal("subscriber cleanup incomplete")
				}
				rows.Close()
				s.rows = readVersions()
				samples = append(samples, s)
			}
			slices.SortFunc(samples, func(a, b journalFlushSample) int { return cmp.Compare(a.wall, b.wall) })
			median := (len(samples) - 1) / 2
			p := samples[median]
			slices.SortFunc(samples, func(a, b journalFlushSample) int { return cmp.Compare(a.held, b.held) })
			t.Logf("%s issues=%d issueAndHistoryRows=%d projects=2500 members=800 n=%d p50=%s writeMu=%s writeMuP50=%s tx=%d statements=%d dirtyReads=%d deletes(point/range/prefix/list)=%d/%d/%d/%d sqliteFlush=%d SQL(dirtyRead/delete/other)=%s/%s/%s begin=%s commit=%s wait=%s server=%s",
				db.config.Driver, size.issues, p.rows, len(samples), p.wall, p.held, samples[median].held, p.transactions, p.statements, p.pages, p.points, p.ranges, p.prefixes, p.lists, p.sqlite, p.readSQL, p.deleteSQL, p.otherSQL, p.begin, p.commit, p.wait, p.server)
		})
	}
}

func journalFlushFixture(t *testing.T, count, samples int) (scalePlatformFixture, *scaleDatabase, []string) {
	t.Helper()
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo := openScaleServerTestStore(t, config)
	f := resourceAccessScaleFixture(t, repo)
	db := &scaleDatabase{config: config}
	reader := db.sqlDB(t)
	t.Cleanup(func() { _ = reader.Close() })
	ws, team, state := f.data.Workspace, f.data.Teams[0], f.data.States[0]
	ctx := workspaceFixtureContext(store.ContextWithActor(t.Context(), f.data.Viewer))
	repo.SeedAgentBudgetMembersForTesting(t, ws.URLKey, ws.ID, 799)
	users := make([]string, samples)
	for i := range users {
		users[i] = fmt.Sprintf("%s-member%d", ws.URLKey, i)
	}
	query := `INSERT INTO team_memberships(workspace_id,team_id,user_id,role,joined_at,origin)
		SELECT workspace_id,?,user_id,'member',joined_at,'invitation' FROM workspace_memberships WHERE workspace_id=? AND role='member'`
	result, err := reader.ExecContext(ctx, pinnedRequestRebind(config.Driver, query), team.ID, ws.ID)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := result.RowsAffected(); err != nil || n != 799 {
		t.Fatalf("added members=%d: %v", n, err)
	}
	repairFixtureJournal(t, repo)
	if err := repo.MutateWorkspace(ctx, ws.URLKey, "test.journal_seed", "", nil, func(d *domain.Bootstrap) error {
		d.Projects = make([]domain.Project, 2500)
		for i := range d.Projects {
			id := fmt.Sprintf("project-%04d", i)
			d.Projects[i] = domain.Project{ID: id, Name: id, Status: d.ProjectStatuses[0], TeamIDs: []string{team.ID}, Position: float64(i + 1)}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	for start := 0; start < count; start += 1000 {
		issues := make([]domain.Issue, min(1000, count-start))
		for i := range issues {
			n := start + i
			id := fmt.Sprintf("jf%05d", n)
			issues[i] = domain.Issue{ID: id, Number: n + 1, Identifier: fmt.Sprintf("%s-%d", team.Key, n+1), Title: id, Version: 1,
				Team: domain.Team{ID: team.ID, Key: team.Key}, State: domain.WorkflowState{ID: state.ID, Type: state.Type},
				Creator: domain.User{ID: f.data.Viewer.ID}, SubscriberIDs: slices.Clone(users), CreatedAt: now, UpdatedAt: now}
		}
		if err := repo.ImportIssues(ctx, ws.URLKey, issues); err != nil {
			t.Fatal(err)
		}
	}
	if report, err := repo.PrepareBoundedMetadata(ctx); err != nil || !report.Ready || !repo.RecordJournalReady() {
		t.Fatalf("fixture coverage: %v, ready=%v", err, report.Ready)
	}
	if err := repo.RefreshInstalledMetadataSource(ctx, ws.URLKey); err != nil {
		t.Fatal(err)
	}
	if config.Driver == "postgres" || config.Driver == "postgresql" {
		if _, err := reader.ExecContext(ctx, "ANALYZE issue_records, issue_subscriber_records, workspace_content_records, workspace_metadata_records, record_versions, record_journal_dirty, workspace_memberships, team_memberships, auth_users"); err != nil {
			t.Fatal(err)
		}
	}
	return f, db, users
}

type journalFlushSample struct {
	wall, held, readSQL, deleteSQL, otherSQL, begin, commit, wait, server time.Duration
	rows, statements, pages, points, ranges, prefixes, lists, sqlite      int
	transactions                                                          int64
}

// As in the invite measurement, charge completed SQL to the preceding
// statement. Lock holds overlap SQL and are reported separately.
func measureJournalFlush(t *testing.T, rec *telemetry.Recorder, h http.Handler, r *http.Request) journalFlushSample {
	t.Helper()
	ctx := rec.BeginRequest(r.Context(), "/api/teams/{id}/members/{userId}", r.Method)
	stages := reflect.ValueOf(telemetry.Begin(ctx, telemetry.SQL)).FieldByName("request").Elem().FieldByName("stages")
	total := func(stage telemetry.Stage) time.Duration {
		return time.Duration(stages.Index(int(stage)).FieldByName("total").Int())
	}
	var s journalFlushSample
	var tx atomic.Int64
	ctx = store.WithSQLTransactionCountForTesting(ctx, &tx)
	var mu sync.Mutex
	group, previous := &s.otherSQL, time.Duration(0)
	account := func() {
		sql := total(telemetry.SQL)
		*group += sql - previous
		previous = sql
	}
	ctx = store.WithSQLStatementObserver(ctx, func(q string) {
		mu.Lock()
		defer mu.Unlock()
		account()
		group = &s.otherSQL
		s.statements++
		switch {
		case strings.HasPrefix(q, "INSERT INTO record_journal_commit_v3"):
			s.sqlite++
		case strings.HasPrefix(q, "SELECT d.workspace_key,d.field,d.record_key,d.source") && strings.Contains(q, "FROM record_journal_dirty d"):
			group = &s.readSQL
			s.pages++
		case strings.HasPrefix(q, "DELETE") && strings.Contains(q, "FROM record_journal_dirty"):
			group = &s.deleteSQL
			switch {
			case strings.Contains(q, "record_key=?"):
				s.points++
			case strings.Contains(q, "record_key>=?"):
				s.ranges++
			case strings.Contains(q, "record_key IN"):
				s.lists++
			default:
				s.prefixes++
			}
		}
	})
	before := store.WriteLockHoldsSnapshot()
	w := httptest.NewRecorder()
	start := time.Now()
	h.ServeHTTP(w, r.WithContext(ctx))
	wall := time.Since(start)
	after := store.WriteLockHoldsSnapshot()
	rec.EndRequest(ctx, w.Code, false, 0)
	mu.Lock()
	defer mu.Unlock()
	if w.Code != http.StatusOK {
		t.Fatalf("remove member: HTTP %d", w.Code)
	}
	account()
	s.wall, s.transactions = wall, tx.Load()
	for name, hold := range after {
		s.held += time.Duration(hold[1] - before[name][1])
	}
	s.begin, s.commit = total(telemetry.SQLBegin), total(telemetry.CommitSQL)
	s.wait = total(telemetry.WriteWorkWait) + total(telemetry.WriteLockWait) + total(telemetry.ColdSlotWait)
	s.server = wall - previous - s.begin - s.commit - s.wait
	return s
}
