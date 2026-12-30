package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"runtime"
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

type referenceFixture struct {
	scalePlatformFixture
	db     scaleDB
	owner  *http.Client
	viewer domain.User
	people []string
	config store.DatabaseConfig
}

func referenceIssue(i int) string { return fmt.Sprintf("reference-%05d", i) }

type referenceSeedOptions struct {
	config        *store.DatabaseConfig
	deadline      time.Time
	beforeServe   func(*store.SQLiteStore)
	issueID       func(int) string
	editIssue     func(int, *domain.Issue, []domain.User)
	seedWorkspace func(*domain.Bootstrap, domain.User, []string)
	afterProjects func(*domain.Bootstrap)
}

func seedReferenceLists(t *testing.T, issues, projects, people int) referenceFixture {
	t.Helper()
	return seedReferenceRows(t, issues, projects, people, referenceSeedOptions{})
}

func seedReferenceRows(t *testing.T, issues, projects, people int, opts referenceSeedOptions) referenceFixture {
	t.Helper()
	var cfg store.DatabaseConfig
	if opts.config != nil {
		cfg = *opts.config
	} else {
		enableLocalStoreShadowTest(t)
		cfg = platformDatabaseFixtureScaleDatabaseConfig(t)
	}
	if opts.issueID == nil {
		opts.issueID = referenceIssue
	}
	repo := openScaleServerTestStore(t, cfg)
	if opts.beforeServe != nil {
		opts.beforeServe(repo)
	}
	f := resourceAccessScaleFixture(t, repo)
	ws, team := f.data.Workspace, f.data.Teams[0]
	client, viewer := resourceAccessScaleJoin(t, f, "Editor", idgen.New("editor-")+"@example.test", "member", team.ID)
	owner := f.admin
	f.admin = client
	db := replayLimitDB(t, &scaleDatabase{config: cfg})
	t.Cleanup(func() { db.Close() })
	ctx := workspaceFixtureContext(store.ContextWithActor(t.Context(), f.data.Viewer))
	if !opts.deadline.IsZero() {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, opts.deadline)
		defer cancel()
	}
	repo.SeedAgentBudgetMembersForTesting(t, ws.URLKey, ws.ID, people-2)
	members, err := repo.ListMembers(ctx, ws.ID)
	if err != nil || len(members) != people {
		t.Fatalf("directory size %d: %v", len(members), err)
	}
	ids := make([]string, people)
	users := make([]domain.User, people)
	for i, m := range members {
		if m.Status != "active" {
			t.Fatal("expected active directory")
		}
		ids[i], users[i] = m.User.ID, m.User
	}
	at := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := repo.MutateWorkspace(ctx, ws.URLKey, "test.references", "", nil, func(d *domain.Bootstrap) error {
		d.Users, d.Members = users, members
		if opts.seedWorkspace != nil {
			opts.seedWorkspace(d, viewer, ids)
		}
		d.Projects = make([]domain.Project, projects)
		for i := range d.Projects {
			id := fmt.Sprintf("reference-project-%04d", i)
			d.Projects[i] = domain.Project{ID: id, Name: id, TeamIDs: []string{team.ID}, Status: d.ProjectStatuses[0], CreatedAt: at, UpdatedAt: at}
		}
		if opts.afterProjects != nil {
			opts.afterProjects(d)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for start := 0; start < issues; start += 1000 {
		part := make([]domain.Issue, min(1000, issues-start))
		for i := range part {
			n := start + i
			when := at.Add(time.Duration(n) * time.Second)
			part[i] = domain.Issue{ID: opts.issueID(n), Title: referenceIssue(n), Number: n + 1, Identifier: fmt.Sprintf("%s-%d", team.Key, n+1),
				Version: 1, Team: team, State: f.data.States[0], Creator: f.data.Viewer, CreatedAt: when, UpdatedAt: when}
			if opts.editIssue != nil {
				opts.editIssue(n, &part[i], users)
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
		if _, err := db.ExecContext(ctx, "ANALYZE auth_users, workspace_memberships, team_memberships, workspace_metadata_records, issue_records, record_versions, record_journal_dirty, record_journal_coverage"); err != nil {
			t.Fatal(err)
		}
	}
	return referenceFixture{scalePlatformFixture: f, db: db, owner: owner, viewer: viewer, people: ids, config: cfg}
}

func (f referenceFixture) request(t *testing.T, method, path string, input any) *http.Request {
	t.Helper()
	var body []byte
	if input != nil {
		body = mustJSON(t, input)
	}
	r := httptest.NewRequest(method, path, bytes.NewReader(body))
	r.Header = scaleSmallReadRequest(f.scalePlatformFixture, path).Header
	r.Header.Set("Content-Type", "application/json")
	if strings.HasPrefix(path, "/api/sync/") {
		id, epoch, _, err := f.repository.ReadMemberJournalStamp(t.Context(), f.data.Workspace.URLKey, f.viewer.ID)
		if err != nil {
			t.Fatal(err)
		}
		q := r.URL.Query()
		q.Set("surface", "local-store")
		q.Set("workspaceId", id)
		q.Set("authzEpoch", epoch)
		r.URL.RawQuery = q.Encode()
		r.Header.Set(localStoreHeader, f.viewer.ID)
	}
	return r
}

// Exclude directory and journal queries from other stages of the same request.
func referenceSQLGroup(q string) string {
	group, caller := "", ""
	switch {
	case strings.HasSuffix(q, " ORDER BY lower(u.display_name),u.id") && strings.Contains(q, "workspace_memberships"):
		group, caller = "directory", ".boundedProjectMutationAllowed"
	case strings.HasPrefix(q, "SELECT CASE WHEN EXISTS(SELECT 1 FROM record_journal_coverage"):
		group, caller = "coverage", ".localStoreIssueRecords"
	case strings.HasPrefix(q, "SELECT ") && strings.Contains(q, " FROM record_versions WHERE "):
		group, caller = "versions", ".localStoreIssueRecords"
	default:
		return "other"
	}
	var pcs [48]uintptr
	frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs[:])])
	for {
		frame, more := frames.Next()
		if strings.HasSuffix(frame.Function, caller) {
			return group
		}
		if !more {
			return "other"
		}
	}
}

func (f referenceFixture) measure(t *testing.T, rec *telemetry.Recorder, r *http.Request, observe bool, size int) (*httptest.ResponseRecorder, time.Duration, time.Duration, time.Duration) {
	t.Helper()
	ctx := rec.BeginRequest(t.Context(), r.URL.Path, r.Method)
	// Read the existing request and workspace mutation timers without adding
	// instrumentation to the paths under test.
	stages := reflect.ValueOf(telemetry.Begin(ctx, telemetry.SQL)).FieldByName("request").Elem().FieldByName("stages")
	elapsed := func(stage telemetry.Stage) time.Duration {
		return time.Duration(stages.Index(int(stage)).FieldByName("total").Int())
	}
	ctx, _ = store.StartMutationTrace(ctx, time.Now())
	trace := reflect.ValueOf(ctx).Elem().FieldByName("val").Elem().Elem()
	var tx atomic.Int64
	counts := map[string]int{}
	driver := map[string]time.Duration{}
	var mu sync.Mutex
	type versionRead struct {
		query string
		args  []any
	}
	var reads []versionRead
	var last time.Duration
	group := "other"
	split := func() {
		next := elapsed(telemetry.SQL)
		driver[group] += next - last
		last = next
	}
	if observe {
		ctx = store.WithSQLTransactionCountForTesting(ctx, &tx)
		ctx = store.WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
			mu.Lock()
			defer mu.Unlock()
			split()
			group = referenceSQLGroup(q)
			counts[group]++
			if group == "versions" {
				reads = append(reads, versionRead{q, slices.Clone(args)})
			}
		})
	}
	w := httptest.NewRecorder()
	start := time.Now()
	f.host.Config.Handler.ServeHTTP(w, r.WithContext(ctx))
	wall := time.Since(start)
	rec.EndRequest(ctx, w.Code, false, 0)
	held := time.Duration(trace.FieldByName("lockHeld").Int())
	if observe {
		mu.Lock()
		defer mu.Unlock()
		split()
		// Coverage is a scalar. Count the rows of the actual version
		// statements on the unchanged fixture outside the timed interval.
		var versions int
		for _, read := range reads {
			var n int
			if err := f.db.QueryRow("SELECT COUNT(*) FROM ("+read.query+") AS version_rows", read.args...).Scan(&n); err != nil {
				t.Fatal(err)
			}
			versions += n
		}
		wait := elapsed(telemetry.WriteLockWait) + elapsed(telemetry.WriteWorkWait) + elapsed(telemetry.ColdSlotWait) + elapsed(telemetry.MetadataReadQueue)
		t.Logf("%s %s size=%d tx=%d statements=%v rows(directory/coverage/versions)=%d/%d/%d driverSQL=%v admissionWait=%s serverLessSQLAndWait=%s observedWall=%s", r.Method, r.URL.Path, size, tx.Load(), counts, counts["directory"]*len(f.people), counts["coverage"], versions, driver, wait, wall-last-wait, wall)
		if strings.HasPrefix(r.URL.Path, "/api/sync/") {
			if counts["coverage"] != 1 || counts["versions"] != 1 || versions != size {
				t.Errorf("want one coverage row and one version query for %d issues", size)
			}
		} else if counts["directory"] != 1 {
			t.Errorf("want one directory of %d people", len(f.people))
		}
	}
	return w, wall, held, elapsed(telemetry.SQLWriteLockHold)
}

// Only -run '^TestListReferenceReads$' adds seven timed requests per size.
// Keep the statement observer out of the timed requests.
func TestListReferenceReads(t *testing.T) {
	useProductionAggregateLookups(t)
	issues, projects, runs := 101, 2, 0
	if flag.Lookup("test.run").Value.String() == "^"+t.Name()+"$" {
		issues, projects, runs = 20_000, 2_500, 7
	}
	f := seedReferenceLists(t, issues, projects, 800)
	rec, err := telemetry.New(telemetry.Options{Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	rec.Start()
	t.Cleanup(func() { rec.Close(context.Background()) })
	t.Logf("%s issues=%d projects=%d members=%d", f.db.driver, issues, projects, len(f.people))
	project := 0
	for _, test := range []struct {
		op    string
		sizes []int
	}{
		{"page", []int{5, 100}}, {"batch", []int{5, 50}}, {"edit", []int{2, 800}}, {"create", []int{2, 800}},
	} {
		for _, n := range test.sizes {
			var walls, locks, sqlLocks []time.Duration
			for i := 0; i <= runs; i++ {
				var r *http.Request
				keys := make([]store.RecordKey, n)
				for j := range keys {
					keys[j] = store.RecordKey{Kind: "issues", ID: referenceIssue(j)}
				}
				want := http.StatusOK
				switch test.op {
				case "page":
					q := url.Values{"kind": {"issues"}, "limit": {fmt.Sprint(n)}}
					r = f.request(t, "GET", "/api/sync/records?"+q.Encode(), nil)
				case "batch":
					slices.Reverse(keys)
					r = f.request(t, "POST", "/api/sync/batch", map[string]any{"projection": "summary", "keys": keys})
				case "edit":
					r = f.request(t, "PATCH", fmt.Sprintf("/api/projects/reference-project-%04d", project), map[string]any{"memberIds": f.people[:n]})
					project++
				case "create":
					r = f.request(t, "POST", "/api/projects", map[string]any{"name": fmt.Sprintf("New %d %d", n, i), "teamIds": []string{f.data.Teams[0].ID}, "memberIds": f.people[:n]})
					want = http.StatusCreated
				}
				w, wall, held, sqlHeld := f.measure(t, rec, r, i == 0, n)
				if w.Code != want {
					t.Fatalf("%s %d HTTP %d", test.op, n, w.Code)
				}
				if test.op == "edit" || test.op == "create" {
					var p domain.Project
					if json.Unmarshal(w.Body.Bytes(), &p) != nil || p.ID == "" || test.op == "edit" && r.URL.Path != "/api/projects/"+p.ID || !slices.Equal(p.MemberIDs, f.people[:n]) {
						t.Fatalf("%s %d unexpected project or members", test.op, n)
					}
				} else {
					var page store.RecordPage
					if json.Unmarshal(w.Body.Bytes(), &page) != nil || len(page.Items) != n {
						t.Fatalf("%s %d returned %d issues", test.op, n, len(page.Items))
					}
					for j, item := range page.Items {
						if item.Key != keys[j] || item.Missing || item.Version == "" {
							t.Fatalf("%s %d item %d: %v", test.op, n, j, item.Key)
						}
					}
				}
				if i > 0 {
					walls = append(walls, wall)
					locks = append(locks, held)
					sqlLocks = append(sqlLocks, sqlHeld)
				}
			}
			if runs > 0 {
				slices.Sort(walls)
				slices.Sort(locks)
				slices.Sort(sqlLocks)
				t.Logf("%s size=%d n=%d request p50=%s workspace lock held p50=%s instrumented SQL locks held p50=%s", test.op, n, runs, walls[runs/2], locks[runs/2], sqlLocks[runs/2])
			}
		}
	}
}
