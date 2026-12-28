package main

import (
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
	"flow/api/internal/idgen"
	"flow/api/internal/store"
	"flow/api/internal/telemetry"
)

type staleSweepFixture struct {
	scalePlatformFixture
	db       scaleDB
	now      time.Time
	n, teams int
	archive  bool
}

// Each clock step admits a fresh set of issues. No resets, retries or
// fixture writes are needed between the measured scheduler calls.
func seedStaleSweep(t *testing.T, n, teams, rounds int, archive bool, firstBody string) staleSweepFixture {
	t.Helper()
	cfg := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo := openScaleServerTestStore(t, cfg)
	f := resourceAccessScaleFixture(t, repo)
	db := replayLimitDB(t, &scaleDatabase{config: cfg})
	t.Cleanup(func() { db.Close() })
	ws, first := f.data.Workspace, f.data.Teams[0]
	f.admin, _ = resourceAccessScaleJoin(t, f, "Editor", idgen.New("editor-")+"@example.test", "member", first.ID)
	ctx := workspaceFixtureContext(store.ContextWithActor(t.Context(), f.data.Viewer))
	issues, projects, people := rounds*n+1, 2, 2
	if rounds > 1 {
		issues, projects, people = 20_000, 2_500, 800
	}
	repo.SeedAgentBudgetMembersForTesting(t, ws.URLKey, ws.ID, people-2)
	members, err := repo.ListMembers(ctx, ws.ID)
	if err != nil || len(members) != people {
		t.Fatalf("members=%d err=%v", len(members), err)
	}
	now := time.Date(2026, 10, 5, 12, 0, 0, 0, time.UTC)
	active := []domain.Team{first}
	states := make([]domain.WorkflowState, teams)
	err = repo.MutateWorkspace(ctx, ws.URLKey, "test.stale_sweep", "", nil, func(d *domain.Bootstrap) error {
		d.Members, d.Users = members, nil
		for _, m := range members {
			d.Users = append(d.Users, m.User)
		}
		for i := 1; i < teams; i++ {
			id := fmt.Sprintf("sweep-team-%02d", i)
			team := domain.Team{ID: id, Name: id, Key: fmt.Sprintf("SW%d", i)}
			active = append(active, team)
			d.Teams = append(d.Teams, team)
		}
		d.States = nil
		for i, team := range active {
			open := domain.WorkflowState{ID: team.ID + "-open", TeamID: team.ID, Type: "unstarted", Name: "Todo", Default: true}
			done := domain.WorkflowState{ID: team.ID + "-done", TeamID: team.ID, Type: "completed", Name: "Done"}
			cancel := domain.WorkflowState{ID: team.ID + "-cancel", TeamID: team.ID, Type: "canceled", Name: "Canceled"}
			d.States = append(d.States, open, done, cancel)
			settings := d.TeamSettings[team.ID]
			settings.TeamID, settings.ProgressOrder = team.ID, "noAction"
			settings.AutoCloseStale, settings.StaleMonths, settings.StaleStatusID = !archive, 2, cancel.ID
			settings.AutoArchiveMonths = -1
			states[i] = open
			if archive {
				settings.AutoArchiveMonths = 2
				states[i] = done
			}
			d.TeamSettings[team.ID] = settings
		}
		d.Projects = make([]domain.Project, projects)
		for i := range d.Projects {
			id := fmt.Sprintf("sweep-project-%04d", i)
			d.Projects[i] = domain.Project{ID: id, Name: id, TeamIDs: []string{active[i%teams].ID}, Status: d.ProjectStatuses[0], CreatedAt: now, UpdatedAt: now}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for start := 0; start < issues; start += 1000 {
		part := make([]domain.Issue, min(1000, issues-start))
		for j := range part {
			i := start + j
			teamIndex := i % teams
			when := now
			if i < n*rounds {
				when = now.AddDate(0, -2, i/n).Add(-time.Hour).Add(time.Duration(i%n) * time.Second)
			}
			id := fmt.Sprintf("sweep-%05d", i)
			if i == issues-1 {
				id = "sweep-editor"
				teamIndex = 0
			}
			team := active[teamIndex]
			part[j] = domain.Issue{ID: id, Identifier: fmt.Sprintf("%s-%d", team.Key, i+1), Number: i + 1, Title: id, Version: 1, Team: team, State: states[teamIndex], Creator: f.data.Viewer, CreatedAt: when, UpdatedAt: when}
			if i == 0 {
				part[j].Description = firstBody
			}
			if archive {
				part[j].CompletedAt = &when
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
		if _, err := db.Exec("ANALYZE auth_users, workspace_memberships, team_memberships, workspace_metadata_records, issue_records, workspace_content_records, record_versions, record_journal_dirty, record_journal_coverage"); err != nil {
			t.Fatal(err)
		}
	}
	return staleSweepFixture{f, db, now, n, teams, archive}
}

func staleSweepSQL(q string) string {
	switch {
	case strings.Contains(q, "SELECT COALESCE(i.list_data,i.data),i.updated_at,") && strings.Contains(q, "ORDER BY i.updated_at ASC"):
		return "candidates"
	case strings.HasPrefix(q, "SELECT data FROM issue_records WHERE workspace_key=? AND id=?"):
		return "issueBody"
	case strings.HasPrefix(q, "SELECT id FROM issue_records WHERE workspace_key=? AND parent_id"):
		return "family"
	case strings.HasPrefix(q, "INSERT INTO issue_records("):
		return "issueWrite"
	case strings.Contains(q, "workspace_content_records"):
		return "content"
	case strings.Contains(q, "workspace_metadata_records"):
		return "metadata"
	case strings.Contains(q, "domain_events"):
		return "events"
	case strings.Contains(q, "record_journal") || strings.Contains(q, "record_versions"):
		return "journal"
	}
	return "other"
}

func (f staleSweepFixture) changedRows(t *testing.T, round int) int {
	t.Helper()
	first, last := fmt.Sprintf("sweep-%05d", round*f.n), fmt.Sprintf("sweep-%05d", (round+1)*f.n)
	var changed int
	status, archived := "canceled", 0
	if f.archive {
		status, archived = "completed", 1
	}
	err := f.db.QueryRow("SELECT COUNT(*) FROM issue_records WHERE workspace_key=? AND id>=? AND id<? AND version=2 AND state_type=? AND archived=?", f.data.Workspace.URLKey, first, last, status, archived).Scan(&changed)
	if err != nil || changed != f.n {
		t.Fatalf("changed rows=%d want=%d err=%v", changed, f.n, err)
	}
	return changed
}

func (f staleSweepFixture) diagnose(t *testing.T, rec *telemetry.Recorder, edit bool) (map[string]int, time.Duration) {
	t.Helper()
	ctx := rec.BeginRequest(store.WithColdWork(t.Context(), "delivery-scheduler"), "team maintenance", "POST")
	stages := reflect.ValueOf(telemetry.Begin(ctx, telemetry.SQL)).FieldByName("request").Elem().FieldByName("stages")
	elapsed := func(stage telemetry.Stage) time.Duration {
		return time.Duration(stages.Index(int(stage)).FieldByName("total").Int())
	}
	counts := map[string]int{}
	var start time.Time
	var firstBody, save, saveWait time.Duration
	var tx atomic.Int64
	var mu sync.Mutex
	var teammate sync.WaitGroup
	var started bool
	group := "other"
	sqlTime := map[string]time.Duration{}
	var last time.Duration
	split := func() {
		total := elapsed(telemetry.SQL)
		sqlTime[group] += total - last
		last = total
	}
	ctx = store.WithSQLTransactionCountForTesting(ctx, &tx)
	ctx = store.WithSQLStatementObserver(ctx, func(q string) {
		mu.Lock()
		defer mu.Unlock()
		split()
		group = staleSweepSQL(q)
		counts[group]++
		// Start a save on an unrelated issue during the first write.
		if edit && !started && group == "issueBody" {
			started = true
			firstBody = time.Since(start)
			ready := make(chan struct{})
			teammate.Go(func() {
				var lock, queue time.Duration
				save, lock, queue = inviteCostPatch(t, t.Context(), f.scalePlatformFixture, rec, "/api/issue-records/sweep-editor", 1, func() { close(ready) })
				saveWait = lock + queue
			})
			<-ready
		}
	})
	finish := store.MeasureWriterHoldsForTesting("UpdateIssueRecord")
	start = time.Now()
	err := f.service.maintainTeamSettings(ctx, f.data.Workspace.URLKey, f.now)
	wall := time.Since(start)
	holds, total, longest := finish()
	teammate.Wait()
	mu.Lock()
	defer mu.Unlock()
	split()
	rec.EndRequest(ctx, 200, false, 0)
	wait := elapsed(telemetry.WriteLockWait) + elapsed(telemetry.WriteWorkWait) + elapsed(telemetry.ColdSlotWait) + elapsed(telemetry.MetadataReadQueue)
	if err != nil || edit && !started {
		t.Fatalf("sweep err=%v teammate started=%t", err, started)
	}
	if !f.archive && holds == 0 {
		t.Fatalf("recorded %d stale writer holds for %d issues", holds, f.n)
	}
	begin, commit := elapsed(telemetry.SQLBegin), elapsed(telemetry.CommitSQL)
	residual := wall - last - begin - commit - wait
	t.Logf("diagnostic changedRows=%d tx=%d statements=%v driverSQL=%v begin=%s commit=%s admissionWait=%s residual=%s wall=%s holds=%d total=%s longest=%s save=%s saveWaitIncludingLockSQL=%s firstBody=%s", f.changedRows(t, 0), tx.Load(), counts, sqlTime, begin, commit, wait, residual, wall, holds, total, longest, save, saveWait, firstBody)
	// Cap a slow first read so the save still starts early in a clean sweep.
	return counts, min(firstBody, wall/4)
}

func staleSweepRecorder(t *testing.T) *telemetry.Recorder {
	t.Helper()
	rec, err := telemetry.New(telemetry.Options{Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	rec.Start()
	t.Cleanup(func() { rec.Close(context.Background()) })
	return rec
}

func (f staleSweepFixture) timeRound(t *testing.T, round int, offset time.Duration) (time.Duration, time.Duration) {
	t.Helper()
	const path = "/api/issue-records/sweep-editor"
	priority := 1 + round%2
	r := httptest.NewRequest("PATCH", path, strings.NewReader(fmt.Sprintf(`{"priority":%d}`, priority)))
	r.Header = scaleSmallReadRequest(f.scalePlatformFixture, path).Header
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	ctx := store.WithColdWork(t.Context(), "delivery-scheduler")
	now := f.now.AddDate(0, 0, round)

	var saveStart, saveEnd time.Time
	done := make(chan struct{})
	time.AfterFunc(offset, func() {
		defer close(done)
		admission, _ := store.WithInteractiveWrite(t.Context(), time.Time{}, f.repository)
		request := r.WithContext(admission)
		saveStart = time.Now()
		f.host.Config.Handler.ServeHTTP(w, request)
		saveEnd = time.Now()
	})
	start := time.Now()
	err := f.service.maintainTeamSettings(ctx, f.data.Workspace.URLKey, now)
	end := time.Now()
	<-done
	if err != nil {
		t.Fatal(err)
	}
	var saved struct {
		ID       string
		Priority int
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &saved) != nil || saved.ID != "sweep-editor" || saved.Priority != priority {
		t.Fatalf("round=%d PATCH HTTP %d, want sweep-editor priority %d", round, w.Code, priority)
	}
	wall, save := end.Sub(start), saveEnd.Sub(saveStart)
	t.Logf("round=%d changedRows=%d offset=%s sweep=[0,%s] save=[%s,%s] saveWall=%s", round, f.changedRows(t, round), offset, wall, saveStart.Sub(start), saveEnd.Sub(start), save)
	if !saveStart.Before(end) || !start.Before(saveEnd) {
		t.Fatalf("round=%d save and sweep did not overlap", round)
	}
	return wall, save
}

func TestStaleSweepCost(t *testing.T) {
	if flag.Lookup("test.run").Value.String() != "^"+t.Name()+"$" {
		t.Skip("opt in by exact name")
	}
	useProductionAggregateLookups(t)
	for _, archive := range []bool{false, true} {
		for _, size := range [][2]int{{5, 1}, {1000, 20}} {
			t.Run(fmt.Sprintf("archive=%t/candidates=%d/teams=%d", archive, size[0], size[1]), func(t *testing.T) {
				const rounds = 7
				var offset time.Duration
				if !t.Run("diagnostic", func(t *testing.T) {
					f := seedStaleSweep(t, size[0], size[1], rounds, archive, "")
					_, offset = f.diagnose(t, staleSweepRecorder(t), true)
				}) {
					return
				}
				f := seedStaleSweep(t, size[0], size[1], rounds, archive, "")
				var wall, save []time.Duration
				for round := range rounds {
					sweepTime, saveTime := f.timeRound(t, round, offset)
					wall = append(wall, sweepTime)
					save = append(save, saveTime)
				}
				p50 := func(v []time.Duration) time.Duration { slices.Sort(v); return v[len(v)/2] }
				t.Logf("%s issues=20000 projects=2500 members=800 n=%d p50 wall=%s save=%s", f.db.driver, rounds, p50(wall), p50(save))
			})
		}
	}
}

func TestStaleSweepStatements(t *testing.T) {
	useProductionAggregateLookups(t)
	rec := staleSweepRecorder(t)
	for _, archive := range []bool{false, true} {
		for _, size := range [][2]int{{5, 1}, {120, 6}} {
			t.Run(fmt.Sprintf("archive=%t/issues=%d", archive, size[0]), func(t *testing.T) {
				f := seedStaleSweep(t, size[0], size[1], 1, archive, "")
				counts, _ := f.diagnose(t, rec, false)
				if counts["candidates"] != (f.teams+4)/5 || counts["issueBody"] != f.n || counts["issueWrite"] != f.n {
					t.Fatalf("want one page per five teams and one locked body and write per issue, got %v", counts)
				}
			})
		}
		t.Run(fmt.Sprintf("archive=%t/large-then-small", archive), func(t *testing.T) {
			body := strings.Repeat("x", 64<<10)
			f := seedStaleSweep(t, 2, 1, 1, archive, body)
			counts, _ := f.diagnose(t, rec, false)
			if counts["issueBody"] != 3 || counts["issueWrite"] != 2 {
				t.Fatalf("want a reread for the large issue only, got %v", counts)
			}
			row, err := f.repository.IssueRecord(t.Context(), f.data.Workspace.URLKey, "sweep-00000")
			if err != nil || row.Description != body {
				t.Fatalf("large description changed, err=%v", err)
			}
		})
	}
}
