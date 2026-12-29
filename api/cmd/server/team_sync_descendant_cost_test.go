package main

import (
	"cmp"
	"context"
	"encoding/json"
	"flag"
	"fmt"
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

type teamSyncFixture struct {
	scalePlatformFixture
	config store.DatabaseConfig
	db     scaleDB
	users  []string
}

func newTeamSyncFixture(t *testing.T, people int) teamSyncFixture {
	t.Helper()
	useProductionAggregateLookups(t)
	cfg := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo := openScaleServerTestStore(t, cfg)
	f := teamSyncFixture{scalePlatformFixture: resourceAccessScaleFixture(t, repo), config: cfg}
	f.db = replayLimitDB(t, &scaleDatabase{config: cfg, repo: repo})
	t.Cleanup(func() { _ = f.db.Close() })
	ws := f.data.Workspace
	repo.SeedAgentBudgetMembersForTesting(t, ws.URLKey, ws.ID, people-1)
	f.prepare(t)
	members, err := repo.ListMembers(t.Context(), ws.ID)
	personalCheck(t, err)
	if len(members) != people {
		t.Fatalf("directory has %d members, want %d", len(members), people)
	}
	for _, m := range members {
		f.users = append(f.users, m.User.ID)
	}
	slices.Sort(f.users)
	personalCheck(t, repo.MutateWorkspace(workspaceFixtureContext(t.Context()), ws.URLKey, "test.directory", "", nil, func(d *domain.Bootstrap) error {
		d.Members, d.Users = members, nil
		for _, m := range members {
			d.Users = append(d.Users, m.User)
		}
		return nil
	}))
	return f
}

func (f teamSyncFixture) prepare(t *testing.T) {
	t.Helper()
	report, err := f.repository.PrepareBoundedMetadata(t.Context())
	personalCheck(t, err)
	if !report.Ready || !f.repository.RecordJournalReady() {
		t.Fatal("incomplete membership fixture")
	}
	personalCheck(t, f.repository.RefreshInstalledMetadataSource(t.Context(), f.data.Workspace.URLKey))
}

func teamSyncRoot(n int) string { return fmt.Sprintf("sync-root-%d", n) }

func seedSyncTree(d *domain.Bootstrap, n int) {
	root := teamSyncRoot(n)
	d.Teams = append(d.Teams, domain.Team{ID: root, Key: fmt.Sprintf("R%d", n), Name: root})
	d.TeamSettings[root] = domain.TeamSettings{TeamID: root, Access: "public"}
	for i := range n {
		id := fmt.Sprintf("%s-%03d", root, i)
		d.Teams = append(d.Teams, domain.Team{ID: id, Key: fmt.Sprintf("C%dX%d", n, i), Name: id})
		d.TeamSettings[id] = domain.TeamSettings{TeamID: id, ParentTeamID: root, Access: "public"}
	}
}

func (f teamSyncFixture) seedRoster(t *testing.T, root string, ids []string) {
	links := scaleInserter{t: t, db: f.db, prefix: "INSERT INTO team_memberships(workspace_id,team_id,user_id,role,joined_at,origin)", columns: 6}
	for _, id := range ids {
		links.add(f.data.Workspace.ID, root, id, "member", "2025-01-01T00:00:00Z", domain.TeamMemberOriginSync)
	}
	links.flush()
	f.prepare(t)
	if f.db.driver == "postgres" {
		_, err := f.db.Exec("ANALYZE team_memberships")
		personalCheck(t, err)
	}
}

func (f teamSyncFixture) seedCost(t *testing.T, widths []int) {
	ws, team, at := f.data.Workspace, f.data.Teams[0], time.Now().UTC()
	personalCheck(t, f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), ws.URLKey, "test.teams", "", nil, func(d *domain.Bootstrap) error {
		for _, n := range widths {
			seedSyncTree(d, n)
		}
		for i := range 2500 {
			id := fmt.Sprintf("sync-project-%04d", i)
			d.Projects = append(d.Projects, domain.Project{ID: id, SlugID: id, Name: id, TeamIDs: []string{team.ID}, Status: d.ProjectStatuses[0], CreatedAt: at, UpdatedAt: at})
		}
		return nil
	}))
	f.prepare(t)
	state := statesForTeam(&f.data, team.ID)[0]
	for offset := 0; offset < 20000; offset += 1000 {
		batch := make([]domain.Issue, 1000)
		for i := range batch {
			n := offset + i + 1
			id := fmt.Sprintf("sync-issue-%05d", n)
			batch[i] = domain.Issue{ID: id, Identifier: fmt.Sprintf("%s-%d", team.Key, n), Number: n, Title: id, Team: team, State: state, Creator: f.data.Viewer, Version: 1, CreatedAt: at, UpdatedAt: at}
		}
		personalCheck(t, f.repository.ImportIssues(store.WithColdTool(t.Context()), ws.URLKey, batch))
	}
	f.prepare(t)
	for _, check := range []struct {
		query string
		want  int
	}{
		{"SELECT COUNT(*) FROM issue_records WHERE workspace_key=?", 20000},
		{"SELECT COUNT(*) FROM workspace_metadata_records WHERE workspace_key=? AND field='projects'", 2500},
	} {
		var count int
		personalCheck(t, f.db.QueryRow(check.query, ws.URLKey).Scan(&count))
		if count != check.want {
			t.Fatalf("fixture has %d rows, want %d", count, check.want)
		}
	}
	if f.db.driver == "postgres" {
		for _, table := range []string{"workspace_memberships", "auth_users", "workspace_metadata_records", "issue_records", "issue_subscriber_records"} {
			_, err := f.db.Exec("ANALYZE " + table)
			personalCheck(t, err)
		}
	}
}

type teamSyncSample struct {
	wall, hold, sql, wait, begin, commit                             time.Duration
	counts                                                           map[string]int
	times                                                            map[string]time.Duration
	total, targetRows, descendantKeys, largestPage, deleted, windows int
	transactions                                                     int64
	pageSQL                                                          string
	pageArgs                                                         []any
	residualPages                                                    int
}

func (f teamSyncFixture) measure(t *testing.T, rec *telemetry.Recorder, n int, ids []string, preview bool, width int) teamSyncSample {
	t.Helper()
	root := teamSyncRoot(n)
	var txs atomic.Int64
	ctx := store.WithSQLTransactionCountForTesting(t.Context(), &txs)
	stage := func(telemetry.Stage) time.Duration { return 0 }
	if rec != nil {
		ctx = rec.BeginRequest(ctx, "/api/teams/{id}/members/sync", "POST")
		stages := reflect.ValueOf(telemetry.Begin(ctx, telemetry.SQL)).FieldByName("request").Elem().FieldByName("stages")
		stage = func(s telemetry.Stage) time.Duration {
			return time.Duration(stages.Index(int(s)).FieldByName("total").Int())
		}
	}
	m := teamSyncSample{counts: map[string]int{}, times: map[string]time.Duration{}}
	var mu sync.Mutex
	var locked time.Time
	measureLocks := rec != nil && !preview && f.db.driver != "sqlite"
	if measureLocks {
		// Observe the driver reply before post-commit event numbering.
		// Leave SQLite's commit path and late journal flush untouched.
		restore := f.repository.SetObservedCommitAnswerForTesting(func() error {
			mu.Lock()
			defer mu.Unlock()
			if !locked.IsZero() {
				m.hold += time.Since(locked)
				m.windows++
				locked = time.Time{}
			}
			return nil
		})
		defer restore()
	}
	reads := syncDescendantReads{}
	group := "other"
	finish := func() {
		total := stage(telemetry.SQL)
		m.times[group] += total - m.sql
		m.sql = total
	}
	ctx = store.WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
		mu.Lock()
		defer mu.Unlock()
		finish()
		m.total++
		group = "other"
		switch {
		case reads.observe(t, root, q, args):
			if strings.HasPrefix(q, syncPagePrefix+"CASE WHEN ") {
				m.residualPages++
			}
			if rec == nil {
				checkSyncPage(t, f.data.Workspace.ID, q, args, f.db.driver == "mysql")
				if m.pageSQL == "" {
					m.pageSQL, m.pageArgs = q, slices.Clone(args)
				}
			}
			group = "descendants"
			m.descendantKeys += len(args) - 2
			m.largestPage = max(m.largestPage, len(args)-2)
		case q == "SELECT role,origin FROM team_memberships WHERE workspace_id=? AND team_id=? AND user_id=?" && args[1] == root:
			group = "target"
			m.targetRows++
			// The target read follows the completed membership locks.
			if measureLocks {
				locked = time.Now()
			}
		case q == "DELETE FROM team_memberships WHERE workspace_id=? AND team_id=? AND user_id=?" && args[1] == root:
			group = "delete"
			m.deleted++
		case strings.Contains(q, "FOR SHARE") || strings.Contains(q, "FOR UPDATE"):
			group = "locking"
		case strings.Contains(q, "record_journal"):
			group = "journal"
		case strings.Contains(q, "memberships"):
			group = "membership"
		case strings.Contains(q, "issue_records"):
			group = "issues"
		}
		m.counts[group]++
	})
	r := draftRequest(ctx, f.scalePlatformFixture, f.admin, "POST", "/api/teams/"+root+"/members/sync", fmt.Sprintf(`{"members":[],"dryRun":%t}`, preview))
	w := httptest.NewRecorder()
	start := time.Now()
	f.host.Config.Handler.ServeHTTP(w, r)
	m.wall = time.Since(start)
	finish()
	m.transactions = txs.Load()
	if rec != nil {
		rec.EndRequest(ctx, w.Code, false, 0)
		m.wait = stage(telemetry.WriteLockWait) + stage(telemetry.ColdSlotWait) + stage(telemetry.WriteWorkWait)
		m.begin, m.commit = stage(telemetry.SQLBegin), stage(telemetry.CommitSQL)
	}
	var result domain.TeamMemberSyncResult
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil || result.DryRun != preview || len(result.Removed) != len(ids) || len(result.Kept)+len(result.Added)+len(result.Skipped) != 0 {
		t.Fatalf("people=%d descendants=%d preview=%t HTTP=%d removed=%d kept=%d statements=%v", len(ids), n, preview, w.Code, len(result.Removed), len(result.Kept), m.counts)
	}
	for i, c := range result.Removed {
		if c.UserID != ids[i] || c.TeamID != root || c.RoleBefore != "member" || c.Origin != domain.TeamMemberOriginSync {
			t.Fatalf("unexpected removal at %d", i)
		}
	}
	roles, err := f.repository.TeamMemberRoles(t.Context(), f.data.Workspace.ID, root)
	personalCheck(t, err)
	wantDeletes := len(ids)
	if preview {
		wantDeletes = 0
	}
	for _, id := range ids {
		if (roles[id] == "member") != preview {
			t.Fatal("membership disagrees with response")
		}
	}
	if len(roles) != len(ids)-wantDeletes || m.deleted != wantDeletes || m.targetRows != len(ids) || m.transactions < int64(len(ids)) || m.descendantKeys != n*len(ids) || measureLocks && m.windows != wantDeletes {
		t.Fatalf("rows remaining=%d sample=%+v", len(roles), m)
	}
	data, ok := f.repository.IssueAccessMetadata(t.Context(), f.data.Workspace.URLKey)
	children := oldSyncDescendants(&data, root)
	if !ok || len(children) != n {
		t.Fatalf("got %d descendants, want %d", len(children), n)
	}
	want := syncDescendantReads{}
	if n > 0 {
		pages := slices.Collect(slices.Chunk(children, width))
		for _, id := range ids {
			want[id] = pages
		}
	}
	reads.check(t, want)
	return m
}

func TestTeamSyncDescendantCost(t *testing.T) {
	if run := flag.Lookup("test.run").Value.String(); run != "^"+t.Name()+"$" && run != t.Name() {
		t.Skip("select TestTeamSyncDescendantCost by exact name")
	}
	widths := []int{0, 5, 100}
	f := newTeamSyncFixture(t, 800)
	f.seedCost(t, widths)
	rec, err := telemetry.New(telemetry.Options{Enabled: true})
	personalCheck(t, err)
	rec.Start()
	t.Cleanup(func() { rec.Close(context.Background()) })
	for _, people := range []int{10, 800} {
		ids := f.users[:people]
		for _, n := range widths {
			f.seedRoster(t, teamSyncRoot(n), ids)
			for _, preview := range []bool{true, false} {
				var samples []teamSyncSample
				var holds []time.Duration
				for i := range 7 {
					if !preview && i > 0 {
						f.seedRoster(t, teamSyncRoot(n), ids)
					}
					m := f.measure(t, rec, n, ids, preview, 100)
					samples = append(samples, m)
					holds = append(holds, m.hold)
				}
				slices.SortFunc(samples, func(a, b teamSyncSample) int { return cmp.Compare(a.wall, b.wall) })
				slices.Sort(holds)
				m := samples[3]
				lockHold := "no-row-locks"
				if m.windows > 0 {
					lockHold = holds[3].String()
				}
				t.Logf("people=%d descendants=%d preview=%t n=7 p50=%s statements=%d descendantSELECTs=%d keys=%d rows(target/deleted)=%d/%d transactions=%d p50TeamLockHold=%s counts=%v SQL=%v begin=%s commit=%s admissionWait=%s serverRemainder=%s",
					people, n, preview, m.wall, m.total, m.counts["descendants"], m.descendantKeys, m.targetRows, m.deleted, m.transactions, lockHold, m.counts, m.times, m.begin, m.commit, m.wait, m.wall-m.sql-m.begin-m.commit-m.wait)
				// Keep the breakdown intact in logs that truncate long lines.
				t.Logf("people=%d descendants=%d preview=%t residualPages=%d SQL=%v begin=%s commit=%s admissionWait=%s serverRemainder=%s",
					people, n, preview, m.residualPages, m.times, m.begin, m.commit, m.wait, m.wall-m.sql-m.begin-m.commit-m.wait)
			}
		}
	}
}
