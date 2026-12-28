package main

import (
	"context"
	"encoding/json"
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

type liveIssuePage struct {
	after  string
	teams  int
	change store.CommittedChange
}

func seedLiveIssuePages(t *testing.T, issues, projects, members int) (scalePlatformFixture, scaleDB, []liveIssuePage) {
	t.Helper()
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo := openScaleServerTestStore(t, config)
	f := resourceAccessScaleFixture(t, repo)
	db := replayLimitDB(t, &scaleDatabase{config: config})
	t.Cleanup(func() { db.Close() })
	ws := f.data.Workspace
	ctx := workspaceFixtureContext(store.ContextWithActor(t.Context(), f.data.Viewer))
	repo.SeedAgentBudgetMembersForTesting(t, ws.URLKey, ws.ID, members-1)
	people, err := repo.ListMembers(ctx, ws.ID)
	if err != nil || len(people) != members {
		t.Fatalf("members=%d: %v", len(people), err)
	}
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	teams := []domain.Team{f.data.Teams[0]}
	if err := repo.MutateWorkspace(ctx, ws.URLKey, "test.live_issues", "", nil, func(d *domain.Bootstrap) error {
		d.Users, d.Members = nil, people
		for _, m := range people {
			d.Users = append(d.Users, m.User)
		}
		for i := 1; i < 50; i++ {
			id := fmt.Sprintf("live-team-%02d", i)
			team := domain.Team{ID: id, Key: fmt.Sprintf("LT%02d", i), Name: id}
			teams = append(teams, team)
			d.Teams = append(d.Teams, team)
			d.TeamSettings[id] = domain.TeamSettings{TeamID: id, Access: "public"}
		}
		d.Projects = make([]domain.Project, projects)
		for i := range d.Projects {
			id := fmt.Sprintf("live-project-%04d", i)
			d.Projects[i] = domain.Project{ID: id, Name: id, TeamIDs: []string{teams[0].ID}, Status: d.ProjectStatuses[0], CreatedAt: at, UpdatedAt: at}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	number := 0
	seed := func(size, width int) {
		t.Helper()
		part := make([]domain.Issue, size)
		for i := range part {
			number++
			team := teams[i%width]
			id := fmt.Sprintf("live-issue-%05d", number)
			part[i] = domain.Issue{ID: id, Title: id, Number: number, Identifier: fmt.Sprintf("%s-%d", team.Key, number),
				Version: 1, Team: team, State: f.data.States[0], Creator: f.data.Viewer, CreatedAt: at, UpdatedAt: at}
		}
		if err := repo.ImportIssues(ctx, ws.URLKey, part); err != nil {
			t.Fatal(err)
		}
	}
	for number < issues-101 {
		seed(min(1000, issues-101-number), 50)
	}
	shapes := []struct{ size, width int }{{1, 1}, {50, 2}, {50, 50}}
	var pages []liveIssuePage
	for _, shape := range shapes {
		after, err := repo.RecordJournalHead(ctx, ws.ID)
		if err != nil {
			t.Fatal(err)
		}
		seed(shape.size, shape.width)
		pages = append(pages, liveIssuePage{after: after, teams: shape.width})
	}
	if report, err := repo.PrepareBoundedMetadata(ctx); err != nil || !report.Ready || !repo.RecordJournalReady() || !repo.BoundedMetadataEnabled() {
		t.Fatalf("live fixture not ready: %v", err)
	}
	if err := repo.RefreshInstalledMetadataSource(ctx, ws.URLKey); err != nil {
		t.Fatal(err)
	}
	if db.driver == "postgres" {
		if _, err := db.Exec("ANALYZE auth_users, workspace_memberships, team_memberships, workspace_metadata_records, issue_records, issue_permission_records, record_versions, record_journal, record_journal_dirty, record_journal_coverage"); err != nil {
			t.Fatal(err)
		}
	}
	for i := range pages {
		page, err := repo.ReadCommittedChanges(ctx, ws.ID, pages[i].after, 1, syncV2DeltaBytes)
		if err != nil || len(page.Transactions) != 1 {
			t.Fatalf("expected one change with %d issues: %v", shapes[i].size, err)
		}
		// The Projects feed reads history separately. Compare its upserts
		// with the issue records in journal order.
		change := page.Transactions[0]
		change.Records = slices.DeleteFunc(change.Records, func(d store.RecordDelta) bool { return d.Key.Kind == syncIssueHistoryKind })
		if len(change.Records) != shapes[i].size {
			t.Fatalf("expected %d issue records, got %d", shapes[i].size, len(change.Records))
		}
		pages[i].change = change
	}
	return f, db, pages
}

func liveIssueSQL(q string) string {
	switch {
	case strings.Contains(q, "FROM issue_records WHERE workspace_key=?") && strings.Contains(q, "LENGTH(data)") && strings.Contains(q, "record_versions"):
		return "bodies"
	case strings.Contains(q, "field IN ('teams','states','users','labels','projects')"):
		return "references"
	case strings.Contains(q, "LEFT JOIN issue_permission_records p ON p.workspace_key=i.workspace_key"):
		return "scopes"
	}
	return "other"
}

func serveLiveIssuePage(t *testing.T, f scalePlatformFixture, page liveIssuePage, ctx context.Context) time.Duration {
	t.Helper()
	size := len(page.change.Records)
	r := scaleSmallReadRequest(f, "/api/sync/changes?surface=projects-page&limit=1&after="+page.after)
	r = r.WithContext(ctx)
	w := httptest.NewRecorder()
	start := time.Now()
	f.host.Config.Handler.ServeHTTP(w, r)
	wall := time.Since(start)
	got := decodeRecorder[syncV2ChangesResponse](t, w, http.StatusOK)
	if got.ResyncRequired || got.Next != page.change.Seq || len(got.Transactions) != 1 || got.Transactions[0].TxID != page.change.TxID || len(got.Transactions[0].Upserts) != size {
		t.Fatalf("unexpected sync result for %d issues, teams=%d", size, page.teams)
	}
	for j, u := range got.Transactions[0].Upserts {
		want := page.change.Records[j]
		if u.Key.ID != want.Key.ID || u.Key.Kind != "issues" || u.Version != want.Version {
			t.Fatalf("upsert %d differs from journal", j)
		}
	}
	return wall
}

func traceLiveIssuePage(t *testing.T, f scalePlatformFixture, db scaleDB, rec *telemetry.Recorder, page liveIssuePage) map[string]int {
	t.Helper()
	type read struct {
		query string
		args  []any
	}
	var reads []read
	counts := map[string]int{}
	size := len(page.change.Records)
	ctx := rec.BeginRequest(t.Context(), "/api/sync/changes", http.MethodGet)
	stages := reflect.ValueOf(telemetry.Begin(ctx, telemetry.SQL)).FieldByName("request").Elem().FieldByName("stages")
	elapsed := func(s telemetry.Stage) time.Duration {
		return time.Duration(stages.Index(int(s)).FieldByName("total").Int())
	}
	ctx, _ = store.StartMutationTrace(ctx, time.Now())
	trace := reflect.ValueOf(ctx).Elem().FieldByName("val").Elem().Elem()
	var tx atomic.Int64
	var mu sync.Mutex
	sqlTimes := map[string]time.Duration{}
	group := "other"
	var last time.Duration
	split := func() {
		total := elapsed(telemetry.SQL)
		sqlTimes[group] += total - last
		last = total
	}
	ctx = store.WithSQLTransactionCountForTesting(ctx, &tx)
	ctx = store.WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
		mu.Lock()
		defer mu.Unlock()
		split()
		group = liveIssueSQL(q)
		counts[group]++
		if group != "other" {
			reads = append(reads, read{q, slices.Clone(args)})
		}
	})
	wall := serveLiveIssuePage(t, f, page, ctx)
	split()
	wait := elapsed(telemetry.WriteLockWait) + elapsed(telemetry.WriteWorkWait) + elapsed(telemetry.ColdSlotWait) + elapsed(telemetry.MetadataReadQueue)
	held := elapsed(telemetry.SQLWriteLockHold)
	workspaceHeld := time.Duration(trace.FieldByName("lockHeld").Int())
	rec.EndRequest(ctx, http.StatusOK, false, 0)
	// Replay only these SELECTs on the unchanged fixture to count returned
	// rows. Driver timings end before row iteration.
	rows := map[string]int{}
	for _, r := range reads {
		result, err := db.Query(r.query, r.args...)
		if err != nil {
			t.Fatal(err)
		}
		for result.Next() {
			rows[liveIssueSQL(r.query)]++
		}
		if err := result.Err(); err != nil {
			t.Fatal(err)
		}
		result.Close()
	}
	t.Logf("%s issues=%d teams=%d transactions=%d statements=%v rows=%v driverSQL=%v admissionWait=%s serverLessDriverSQLAndWait=%s observedWall=%s workspaceLockHeld=%s sqlLockHeld=%s", db.driver, size, page.teams, tx.Load(), counts, rows, sqlTimes, wait, wall-last-wait, wall, workspaceHeld, held)
	if rows["bodies"] != size || rows["references"] < page.teams || size > 1 && rows["scopes"] != size {
		t.Fatal("incomplete issue source reads")
	}
	return counts
}

func liveIssueRecorder(t *testing.T) *telemetry.Recorder {
	t.Helper()
	rec, err := telemetry.New(telemetry.Options{Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	rec.Start()
	t.Cleanup(func() { rec.Close(context.Background()) })
	return rec
}

func TestLiveIssueReadsCost(t *testing.T) {
	useProductionAggregateLookups(t)
	issues, projects, members, runs := 101, 2, 3, 0
	if flag.Lookup("test.run").Value.String() == "^"+t.Name()+"$" {
		issues, projects, members, runs = 20_000, 2_500, 800, 7
	}
	f, db, pages := seedLiveIssuePages(t, issues, projects, members)
	t.Logf("%s issues=%d projects=%d members=%d", db.driver, issues, projects, members)
	if runs > 0 {
		for _, page := range pages {
			walls := make([]time.Duration, runs)
			for i := range walls {
				walls[i] = serveLiveIssuePage(t, f, page, t.Context())
			}
			slices.Sort(walls)
			t.Logf("issues=%d teams=%d n=%d request p50=%s", len(page.change.Records), page.teams, runs, walls[runs/2])
		}
	}
	// Start the recorder only after all ordinary requests have finished.
	rec := liveIssueRecorder(t)
	for _, page := range pages {
		traceLiveIssuePage(t, f, db, rec, page)
	}
}

func TestLiveIssueReadsStatements(t *testing.T) {
	useProductionAggregateLookups(t)
	f, db, pages := seedLiveIssuePages(t, 101, 2, 3)
	rec := liveIssueRecorder(t)
	for _, page := range pages {
		counts := traceLiveIssuePage(t, f, db, rec, page)
		checkLiveIssueEvent(t, f, page)
		scopes := 1
		if len(page.change.Records) == 1 {
			scopes = 0
		}
		if counts["bodies"] != 1 || counts["references"] != 1 || counts["scopes"] != scopes {
			t.Errorf("issues=%d teams=%d: want one body and reference query and %d scope queries, got %v", len(page.change.Records), page.teams, scopes, counts)
		}
	}
}

func checkLiveIssueEvent(t *testing.T, f scalePlatformFixture, page liveIssuePage) {
	t.Helper()
	ws := f.data.Workspace.URLKey
	var ids []string
	for _, record := range page.change.Records {
		ids = append(ids, record.Key.ID)
	}
	slices.Reverse(ids)
	event := domain.RealtimeEvent{ID: page.change.TxID, Type: "issue.batch_updated", Payload: mustJSON(t, map[string]any{"issueIds": ids})}
	if len(ids) == 1 {
		event.Type, event.AggregateID = "issue.updated", ids[0]
	}
	counts := map[string]int{}
	ctx := store.WithSQLStatementObserver(t.Context(), func(q string) { counts[liveIssueSQL(q)]++ })
	source, err := f.service.BuildEventSource(ctx, ws, event)
	if err != nil {
		t.Fatal(err)
	}
	if counts["bodies"] != 1 || counts["references"] != 1 || len(ids) == 1 && counts["scopes"] != 0 {
		t.Errorf("live %d issues: statements %v", len(ids), counts)
	}
	access, err := f.repository.ResolveEventAccess(t.Context(), ws, f.data.Viewer.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	frame, err := ProjectEvent(t.Context(), source, access)
	if err != nil {
		t.Fatal(err)
	}
	defer frame.Close()
	if err := frame.Validate(t.Context()); err != nil {
		t.Fatal(err)
	}
	got, err := frame.Event()
	if err != nil || got.ID != event.ID || got.Type != event.Type {
		t.Fatalf("live event identity: %v", err)
	}
	if len(ids) > 1 {
		var body struct {
			IssueIDs []string
			Issues   []struct{ ID string }
		}
		if json.Unmarshal(got.Payload, &body) != nil || !slices.Equal(body.IssueIDs, ids) || len(body.Issues) != len(ids) {
			t.Fatal("live batch IDs or size changed")
		}
		for i, issue := range body.Issues {
			if issue.ID != ids[i] {
				t.Fatalf("live batch order changed at %d", i)
			}
		}
	}
}
