package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
	"flow/api/internal/telemetry"
)

type recoveryFixture struct {
	s     *server
	db    scaleDB
	ws    domain.Workspace
	at    time.Time
	teams []domain.Team
}

type recoveryPopulation int

const (
	recoveryMixed recoveryPopulation = iota
	recoveryExtraPages
	recoveryFresh
	recoveryLateHit
)

func seedRecovery(t *testing.T, issues, projects, people int, population recoveryPopulation) recoveryFixture {
	t.Helper()
	useProductionAggregateLookups(t)
	enableLocalStoreShadowTest(t)
	cfg := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo := openScaleServerTestStore(t, cfg)
	f := resourceAccessScaleFixture(t, repo)
	db := replayLimitDB(t, &scaleDatabase{config: cfg})
	t.Cleanup(func() { db.Close() })
	ws := f.data.Workspace
	ctx := workspaceFixtureContext(store.ContextWithActor(t.Context(), f.data.Viewer))
	repo.SeedAgentBudgetMembersForTesting(t, ws.URLKey, ws.ID, people-1)
	members, err := repo.ListMembers(ctx, ws.ID)
	if err != nil || len(members) != people {
		t.Fatalf("directory size %d: %v", len(members), err)
	}
	at := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	teams := make([]domain.Team, 500)
	for i := range teams {
		key := fmt.Sprintf("R%03d", i)
		teams[i] = domain.Team{ID: "recovery-" + key, Key: key, Name: key}
	}
	if err := repo.MutateWorkspace(ctx, ws.URLKey, "test.triage_recovery", "", nil, func(d *domain.Bootstrap) error {
		d.Members, d.Users = members, nil
		for _, m := range members {
			d.Users = append(d.Users, m.User)
		}
		if d.WorkspaceSettings.FeatureFlags == nil {
			d.WorkspaceSettings.FeatureFlags = make(map[string]bool)
		}
		d.WorkspaceSettings.FeatureFlags["triage-intelligence"] = true
		d.WorkspaceSettings.FeatureFlags["ai-agent"] = true
		d.Teams = append(d.Teams, teams...)
		if d.TeamSettings == nil {
			d.TeamSettings = make(map[string]domain.TeamSettings)
		}
		for _, team := range teams {
			d.TeamSettings[team.ID] = domain.TeamSettings{TeamID: team.ID, TriageEnabled: true}
		}
		d.Projects = make([]domain.Project, projects)
		for i := range d.Projects {
			id := fmt.Sprintf("recovery-project-%04d", i)
			d.Projects[i] = domain.Project{ID: id, Name: id, TeamIDs: []string{teams[i%len(teams)].ID}, Status: d.ProjectStatuses[0], CreatedAt: at, UpdatedAt: at}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for start := 0; start < issues; start += 1000 {
		part := make([]domain.Issue, min(1000, issues-start))
		for i := range part {
			n := start + i
			owner := n % len(teams)
			backlog := n < 20
			updated := at
			if population == recoveryFresh || population == recoveryLateHit {
				owner, backlog = 0, true
				if population == recoveryLateHit && n == issues-1 {
					// The last field reaches the pending cutoff a minute earlier.
					owner, updated = 4, at.Add(-time.Minute)
				}
			}
			if population == recoveryExtraPages && n >= 20 && n < 36 {
				// Give two teams a ninth item with the same sort timestamp.
				owner, backlog = n%2, true
			}
			team := teams[owner]
			id := fmt.Sprintf("recovery-%05d", n)
			state := domain.WorkflowState{ID: "started", Type: "started"}
			if backlog {
				state = domain.WorkflowState{ID: "backlog", Type: "backlog"}
			}
			part[i] = domain.Issue{ID: id, Number: n + 1, Identifier: fmt.Sprintf("%s-%d", team.Key, n+1), Title: id, Version: 1, Team: team, State: state, Creator: f.data.Viewer, CreatedAt: updated, UpdatedAt: updated}
			if population == recoveryFresh || population == recoveryLateHit {
				// An unrelated attribute sorts before the recovery range.
				date := "2025-01-01"
				part[i].DueDate = &date
			} else if backlog && n%2 == 1 {
				part[i].SuggestionsGeneratedAt, part[i].SuggestionsSource = &at, triageSourceHeuristic
			}
		}
		if err := repo.ImportIssues(ctx, ws.URLKey, part); err != nil {
			t.Fatal(err)
		}
	}
	if report, err := repo.PrepareBoundedMetadata(ctx); err != nil || !report.Ready || !repo.BoundedMetadataEnabled() || !repo.RecordJournalReady() {
		t.Fatalf("fixture not ready: %v", err)
	}
	if err := repo.RefreshInstalledMetadataSource(ctx, ws.URLKey); err != nil {
		t.Fatal(err)
	}
	if db.driver == "postgres" {
		if _, err := db.Exec("ANALYZE issue_attribute_records, issue_records, post_commit_jobs, workspace_metadata_records, workspace_memberships, auth_users, record_versions"); err != nil {
			t.Fatal(err)
		}
	}
	s := &server{store: repo}
	s.agent.Enabled = true
	fixture := recoveryFixture{s, db, ws, at, teams}
	t.Cleanup(func() { fixture.clearJobs(t) })
	return fixture
}

func (f recoveryFixture) enabled(n int) map[string]domain.TeamSettings {
	settings := map[string]domain.TeamSettings{}
	for _, team := range f.teams[:n] {
		settings[team.ID] = domain.TeamSettings{TeamID: team.ID, TriageEnabled: true}
	}
	return settings
}

func (f recoveryFixture) clearJobs(t *testing.T) {
	t.Helper()
	if _, err := f.db.Exec("DELETE FROM post_commit_jobs WHERE workspace_key=? AND kind=?", f.ws.URLKey, store.PostCommitTriage); err != nil {
		t.Fatal(err)
	}
}

func (f recoveryFixture) checkJobs(t *testing.T, want int) {
	t.Helper()
	rows, err := f.db.Query("SELECT data FROM post_commit_jobs WHERE workspace_key=? AND kind=?", f.ws.URLKey, store.PostCommitTriage)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	got := map[string]string{}
	for rows.Next() {
		var data []byte
		var job store.PostCommitJob
		if err := rows.Scan(&data); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(data, &job); err != nil {
			t.Fatal(err)
		}
		if _, ok := got[job.Subject]; ok {
			t.Fatalf("duplicate job %s", job.Subject)
		}
		got[job.Subject] = job.RecoveryTeamID
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(got) != want {
		t.Fatalf("jobs=%d want %d", len(got), want)
	}
	for i := range want {
		if got[fmt.Sprintf("recovery-%05d", i)] != f.teams[i].ID {
			t.Fatalf("wrong job for team %d", i)
		}
	}
}

type recoverySample struct {
	wall, held, sqlHeld time.Duration
	counts              map[string]int
	rows                map[string]int
	probeSQL            string
	probeArgs           []any
	probeEntries        int
}

func (f recoveryFixture) sweep(t *testing.T, rec *telemetry.Recorder, n int, busy, observe bool) recoverySample {
	t.Helper()
	f.clearJobs(t)
	settings, now, want := f.enabled(n), f.at, 0
	if busy {
		now, want = now.Add(time.Hour), min(n, 20)
	}
	ctx := rec.BeginRequest(store.WithColdWork(t.Context(), "delivery-scheduler"), "triage-recovery", "JOB")
	stages := reflect.ValueOf(telemetry.Begin(ctx, telemetry.SQL)).FieldByName("request").Elem().FieldByName("stages")
	elapsed := func(stage telemetry.Stage) time.Duration {
		return time.Duration(stages.Index(int(stage)).FieldByName("total").Int())
	}
	ctx, _ = store.StartMutationTrace(ctx, time.Now())
	trace := reflect.ValueOf(ctx).Elem().FieldByName("val").Elem().Elem()
	m := recoverySample{counts: map[string]int{}, rows: map[string]int{}}
	var tx atomic.Int64
	var last time.Duration
	driver, group := map[string]time.Duration{}, "other"
	split := func() {
		total := elapsed(telemetry.SQL)
		driver[group] += total - last
		last = total
	}
	// Replay only the indexed reads after timing. Recovery never edits the
	// source rows, so this counts returned rows without a driver change.
	type read struct {
		group, q string
		args     []any
	}
	var reads []read
	if observe {
		ctx = store.WithSQLTransactionCountForTesting(ctx, &tx)
		ctx = store.WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
			split()
			group = "other"
			switch {
			case strings.Contains(q, "FROM issue_attribute_records"):
				group = "probe"
				if strings.Contains(q, "JOIN issue_records") {
					group = "page"
				} else {
					m.probeSQL, m.probeArgs = q, slices.Clone(args)
				}
				reads = append(reads, read{group, q, slices.Clone(args)})
			case strings.HasPrefix(q, "INSERT INTO post_commit_jobs"):
				group = "insert"
				m.rows[group] += len(args) / 5
			}
			m.counts[group]++
		})
	}
	start := time.Now()
	err := f.s.queueTriageRecovery(ctx, f.ws.URLKey, settings, now)
	m.wall = time.Since(start)
	split()
	m.held, m.sqlHeld = time.Duration(trace.FieldByName("lockHeld").Int()), elapsed(telemetry.SQLWriteLockHold)
	wait := elapsed(telemetry.WriteLockWait) + elapsed(telemetry.WriteWorkWait) + elapsed(telemetry.ColdSlotWait) + elapsed(telemetry.MetadataReadQueue)
	rec.EndRequest(ctx, 200, false, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.checkJobs(t, want)
	if observe {
		for _, r := range reads {
			rows, err := f.db.Query(r.q, r.args...)
			if err != nil {
				t.Fatal(err)
			}
			for rows.Next() {
				m.rows[r.group]++
				if r.group == "probe" {
					if err := rows.Scan(&m.probeEntries); err != nil {
						t.Fatal(err)
					}
				}
			}
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
			if err := rows.Close(); err != nil {
				t.Fatal(err)
			}
		}
		t.Logf("teams=%d busy=%t tx=%d statements=%v rows=%v probeCountWhenRunningPages=%d driverSQL=%v admissionWait=%s serverLessSQLAndWait=%s observedWall=%s", n, busy, tx.Load(), m.counts, m.rows, m.probeEntries, driver, wait, m.wall-last-wait, m.wall)
		if len(reads) == 0 || m.rows["page"] != want || m.rows["insert"] != want || m.counts["insert"] != want {
			t.Fatalf("unexpected recovery reads or inserts for %d eligible issues", want)
		}
	}
	return m
}

func recoveryRecorder(t *testing.T) *telemetry.Recorder {
	t.Helper()
	rec, err := telemetry.New(telemetry.Options{Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	rec.Start()
	t.Cleanup(func() { rec.Close(context.Background()) })
	return rec
}

// Delivery ticks default to five seconds. processDueDeliveries sweeps on the
// first tick per Unix minute per server, including startup (normally 60 per
// workspace per hour standalone). WithLeaderLock covers one tick, so each
// replica can sweep in the same minute if it wins a tick. Missed minutes
// aren't replayed. Measure just the recovery operation of maintainTeamSettings.
func TestTriageRecoveryCost(t *testing.T) {
	issues, projects, people, runs := 100, 5, 2, 0
	if flag.Lookup("test.run").Value.String() == "^"+t.Name()+"$" {
		issues, projects, people, runs = 20_000, 2500, 800, 7
	}
	t.Run("mixed", func(t *testing.T) {
		measureRecovery(t, issues, projects, people, runs, recoveryMixed)
	})
	if runs > 0 {
		t.Run("fresh", func(t *testing.T) {
			measureRecovery(t, issues, projects, people, runs, recoveryFresh)
		})
	}
}

func measureRecovery(t *testing.T, issues, projects, people, runs int, population recoveryPopulation) {
	f := seedRecovery(t, issues, projects, people, population)
	rec := recoveryRecorder(t)
	t.Logf("%s issues=%d projects=%d members=%d", f.db.driver, issues, projects, people)
	sizes := []int{5, 500}
	if population == recoveryFresh {
		sizes = []int{1, 5, 500}
	}
	for _, n := range sizes {
		for _, busy := range []bool{false, true} {
			if population == recoveryFresh && busy {
				continue
			}
			f.sweep(t, rec, n, busy, true)
			if runs == 0 {
				continue
			}
			var wall, held, sqlHeld []time.Duration
			for range runs {
				m := f.sweep(t, rec, n, busy, false)
				wall, held, sqlHeld = append(wall, m.wall), append(held, m.held), append(sqlHeld, m.sqlHeld)
			}
			slices.Sort(wall)
			slices.Sort(held)
			slices.Sort(sqlHeld)
			t.Logf("teams=%d busy=%t n=%d p50 wall=%s workspaceLockHeld=%s sqlWriteLockHeld=%s", n, busy, runs, wall[runs/2], held[runs/2], sqlHeld[runs/2])
		}
	}
}
